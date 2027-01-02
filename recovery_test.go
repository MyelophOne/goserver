package goserver

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"
)

func recoveryTestServer(t *testing.T) *Server {
	t.Helper()
	s := NewServer("127.0.0.1:0")
	s.SetLogger(log.New(io.Discard, "", 0))
	s.ResponseMode = "json"
	s.GET("/ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return s
}

func TestRecoveryAcrossHTTPStack(t *testing.T) {
	before, after, onError := beforeHooks, afterHooks, errorHooks
	t.Cleanup(func() { beforeHooks, afterHooks, errorHooks = before, after, onError })
	beforeHooks, afterHooks, errorHooks = nil, nil, nil
	RegisterBeforeRequest(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/before" {
			panic("before hook")
		}
	})
	RegisterAfterRequest(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/after" {
			panic("after hook")
		}
	})
	RegisterOnError(func(http.ResponseWriter, *http.Request, error) { panic("broken hook") })
	var hooks, notifications int
	RegisterOnError(func(http.ResponseWriter, *http.Request, error) { hooks++ })
	s := recoveryTestServer(t)
	s.ErrorNotifier = func(int, *http.Request, string) { notifications++; panic("broken notifier") }
	s.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/middleware" {
				panic("outer middleware")
			}
			next.ServeHTTP(w, r)
		})
	})
	s.Use(s.TimeoutMiddleware(time.Second))
	s.Use(s.GzipMiddleware)
	s.GET("/route", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "buffered partial response")
		panic("private route failure")
	})
	s.GET("/after", func(http.ResponseWriter, *http.Request) {})
	h := s.buildHandler(s.Config) // No Defaults or explicit recovery middleware.
	for _, path := range []string{"/before", "/after", "/middleware", "/route"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Accept-Encoding", "gzip")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), `"statusCode":500`) ||
			strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "partial") {
			t.Fatalf("%s: status=%d body=%q", path, w.Code, w.Body)
		}
	}
	if hooks != 4 || notifications != 4 || s.GetStats().Errors5xx != 4 {
		t.Fatalf("hooks=%d notifications=%d stats=%+v", hooks, notifications, s.GetStats())
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("next request: %d", w.Code)
	}
}

func TestRecoveryFallsBackWhenErrorHandlerPanics(t *testing.T) {
	s := recoveryTestServer(t)
	s.SetErrorHandler(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", "9999")
		panic("error renderer failed")
	})
	s.GET("/panic", func(http.ResponseWriter, *http.Request) { panic("original failure") })
	w := httptest.NewRecorder()
	s.buildHandler(s.Config).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/panic", nil))
	if w.Code != 500 || w.Body.String() != "Internal Server Error\n" ||
		w.Header().Get("Content-Encoding") != "" || w.Header().Get("Content-Length") != "" {
		t.Fatalf("fallback: %d %v %q", w.Code, w.Header(), w.Body)
	}
}

func TestRecoveryAbortsCommittedResponseAndKeepsServing(t *testing.T) {
	s := recoveryTestServer(t)
	s.GET("/partial", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		panic("stream failed")
	})
	ts := httptest.NewServer(s.buildHandler(s.Config))
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 5 * time.Second
	resp, err := client.Get(ts.URL + "/partial")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != "partial" || err != io.ErrUnexpectedEOF {
		t.Fatalf("partial response: status=%d body=%q error=%v", resp.StatusCode, body, err)
	}
	resp, err = client.Get(ts.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("next request: %d", resp.StatusCode)
	}
}

func TestRecoveryAfterTimeout(t *testing.T) {
	s := recoveryTestServer(t)
	var logs strings.Builder
	s.SetLogger(log.New(&logs, "", 0))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	release := make(chan struct{})
	h := s.RecoveryMiddleware(nil)(s.TimeoutMiddleware(time.Minute)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		<-release
		_, _ = io.WriteString(w, "late body")
		panic("late failure")
	})))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
	close(release)
	s.backgroundWg.Wait()
	if w.Code != 499 || strings.Contains(w.Body.String(), "late body") || !strings.Contains(logs.String(), "late failure") {
		t.Fatalf("timeout: %d %q logs=%q", w.Code, w.Body, logs.String())
	}
}

type panicLogWriter struct{}

func (panicLogWriter) Write([]byte) (int, error) { panic("broken log writer") }

func TestRecoveryBackgroundNotifierAndLogger(t *testing.T) {
	s := recoveryTestServer(t)
	s.SetLogger(log.New(panicLogWriter{}, "", 0))
	var notified atomic.Int32
	s.ErrorNotifier = func(int, *http.Request, string) { notified.Add(1); panic("broken notifier") }
	s.RunAsync(func() { panic("async failure") })
	s.Go(func() { panic("detached failure") })
	good := make(chan struct{})
	s.RunAsync(func() { close(good) })
	s.backgroundWg.Wait()
	if notified.Load() != 1 {
		t.Fatalf("notifications: %d", notified.Load())
	}
	select {
	case <-good:
	default:
		t.Fatal("next task did not run")
	}
}

func TestRecoveryCronKeepsSchedulingAfterPanic(t *testing.T) {
	cron := NewCronManager(log.New(io.Discard, "", 0))
	cron.AddIntervalJob("invalid", 0, func(context.Context) error { panic("invalid job ran") })
	var attempts int
	continued := make(chan struct{})
	cron.AddIntervalJob("retry", time.Millisecond, func(context.Context) error {
		attempts++
		if attempts == 1 {
			panic("cron failure")
		}
		if attempts == 2 {
			close(continued)
		}
		return nil
	})
	cron.Start()
	defer cron.Stop()
	select {
	case <-continued:
	case <-time.After(5 * time.Second):
		t.Fatal("cron stopped scheduling after panic")
	}
}

type recoveryProxyProvider func(context.Context) ([]*url.URL, error)

func (fn recoveryProxyProvider) FetchProxies(ctx context.Context) ([]*url.URL, error) { return fn(ctx) }

func TestRecoveryProxyProviderPanicReturnsError(t *testing.T) {
	proxy := &url.URL{Scheme: "http", Host: "proxy.test"}
	m := NewProxyManager(time.Minute,
		recoveryProxyProvider(func(context.Context) ([]*url.URL, error) { panic("provider failure") }),
		recoveryProxyProvider(func(context.Context) ([]*url.URL, error) { return []*url.URL{proxy}, nil }),
	)
	if err := m.UpdateSynchronously(t.Context()); err == nil || !strings.Contains(err.Error(), "provider failure") {
		t.Fatalf("update error: %v", err)
	}
	if got := m.GetRandomProxy(); got != proxy {
		t.Fatalf("healthy proxy not retained: %v", got)
	}
}

func TestRecoveryWebSocketAuthorizerPanic(t *testing.T) {
	s := recoveryTestServer(t)
	s.SetWebSocketHub(NewWebSocketHub())
	s.SetWebSocketAuthorizer(func(r *http.Request) error {
		if r.URL.Query().Get("panic") == "1" {
			panic("authorizer failure")
		}
		return nil
	})
	srv, ln, err := s.bootServer(s.Config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	client := &http.Client{Timeout: 5 * time.Second}
	for _, tc := range []struct {
		path   string
		status int
	}{{"/ws?panic=1", 500}, {"/ok", 204}} {
		resp, err := client.Get("http://" + ln.Addr().String() + tc.path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status {
			t.Fatalf("%s: status=%d, want %d", tc.path, resp.StatusCode, tc.status)
		}
	}
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial("ws://"+ln.Addr().String()+"/ws", nil)
	if err != nil {
		t.Fatalf("WebSocket upgrade after panic: %v", err)
	}
	_ = conn.Close()
}

func TestRecoveryShutdownHookDoesNotSkipOtherHooks(t *testing.T) {
	previous := shutdownHooks
	t.Cleanup(func() { shutdownHooks = previous })
	shutdownHooks = nil
	RegisterOnShutdown(func() { panic("shutdown hook failure") })
	next := make(chan struct{})
	RegisterOnShutdown(func() { close(next) })
	s := recoveryTestServer(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := s.shutdown(ctx, &http.Server{}, applyShutdownHooks); err != nil {
		t.Fatal(err)
	}
	select {
	case <-next:
	default:
		t.Fatal("next shutdown hook was skipped")
	}
}

func TestRecoveryCacheRefreshReleasesKey(t *testing.T) {
	synctest.Test(t, testRecoveryCacheRefreshReleasesKey)
}

func testRecoveryCacheRefreshReleasesKey(t *testing.T) {
	c := NewCache(16, "")
	t.Cleanup(func() { _ = c.Close() })
	c.memoryCache.Add("stale", cacheItem{Value: []byte("old"), Expiration: time.Now().Add(-time.Second).UnixNano()})
	value, err := c.GetOrSetSWR(t.Context(), "stale", time.Minute, func(context.Context) ([]byte, error) {
		panic("background cache failure")
	})
	if err != nil || string(value) != "old" {
		t.Fatalf("stale value=%q, err=%v", value, err)
	}
	synctest.Wait()
	_, err = c.GetOrSetSWR(t.Context(), "stale", time.Minute, func(context.Context) ([]byte, error) {
		return []byte("fresh"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	synctest.Wait()
	value, err = c.GetOrSetSWR(t.Context(), "stale", time.Minute, nil)
	if err != nil || string(value) != "fresh" {
		t.Fatalf("fresh value=%q, err=%v", value, err)
	}
}
