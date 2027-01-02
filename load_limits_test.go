package goserver

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLoadSheddingIsPerServerAndSharedAcrossHandlers(t *testing.T) {
	a, b := NewServer("0"), NewServer("0")
	for _, s := range []*Server{a, b} {
		s.Config.ConcurrencyLimit = 1
		s.ResponseMode = "json"
		s.Logger = log.New(io.Discard, "", 0)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	blocked := a.LoadSheddingMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	}))
	go func() {
		defer close(done)
		blocked.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
	}()
	defer func() { close(release); <-done }()
	<-entered
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	for _, tc := range []struct {
		server *Server
		want   int
	}{{a, http.StatusServiceUnavailable}, {b, http.StatusNoContent}} {
		w := httptest.NewRecorder()
		tc.server.LoadSheddingMiddleware(ok).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != tc.want {
			t.Fatalf("status=%d, want %d", w.Code, tc.want)
		}
		if tc.want == http.StatusServiceUnavailable && w.Header().Get("Retry-After") == "" {
			t.Fatal("missing Retry-After")
		}
	}
}

func TestConnectionLimitCountsRejectedConnectionsOnce(t *testing.T) {
	s := NewServer("0")
	callback := s.newConnStateCallback(Config{MaxConnections: 1})
	first, peer := net.Pipe()
	defer func() { _ = first.Close() }()
	defer func() { _ = peer.Close() }()
	callback(first, http.StateNew)
	for range 3 {
		conn, remote := net.Pipe()
		_ = remote.SetWriteDeadline(time.Now().Add(time.Second))
		callback(conn, http.StateNew)
		if _, err := remote.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("excess connection was not closed: %v", err)
		}
		callback(conn, http.StateClosed)
		_ = remote.Close()
		if got := s.GetStats().ActiveConnections; got != 1 {
			t.Fatalf("active=%d, want 1", got)
		}
	}
	callback(first, http.StateClosed)
	if got := s.GetStats().ActiveConnections; got != 0 {
		t.Fatalf("active=%d, want 0", got)
	}
}

func TestConnectionStatsAggregateOverlappingListeners(t *testing.T) {
	s := NewServer("0")
	a := s.newConnStateCallback(Config{MaxConnections: 2})
	b := s.newConnStateCallback(Config{MaxConnections: 2})
	one, two := net.Pipe()
	defer func() { _ = one.Close() }()
	defer func() { _ = two.Close() }()
	a(one, http.StateNew)
	b(two, http.StateNew)
	if got := s.GetStats().ActiveConnections; got != 2 {
		t.Fatalf("active=%d, want 2", got)
	}
	a(one, http.StateClosed)
	b(two, http.StateHijacked)
	if got := s.GetStats().ActiveConnections; got != 0 {
		t.Fatalf("active=%d, want 0", got)
	}
}

func TestLoadSheddingKeepsTimedOutWorkAdmitted(t *testing.T) {
	s := NewServer("0")
	s.Config.ConcurrencyLimit = 1
	s.ResponseMode = "json"
	release := make(chan struct{})
	h := s.LoadSheddingMiddleware(s.TimeoutMiddleware(10 * time.Millisecond)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	})))
	defer func() { close(release); s.backgroundWg.Wait() }()
	for _, want := range []int{http.StatusGatewayTimeout, http.StatusServiceUnavailable} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		if w.Code != want {
			t.Fatalf("status=%d, want %d", w.Code, want)
		}
	}
}

func TestLoadSheddingRejectionAndRecovery(t *testing.T) {
	s := NewServer("0")
	s.Config.ConcurrencyLimit = 1
	s.ResponseMode = "json"
	s.Config.AccessLogLevel = "error"
	s.Config.LogLevel = "error"
	var logs bytes.Buffer
	s.SetLogger(log.New(&logs, "", 0))
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s.Use(s.ProdAccessLogger)
	s.Use(s.LoadSheddingMiddleware)
	s.Use(s.TimeoutMiddleware(5 * time.Second))
	s.GET("/panic", func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
		panic("handler failed")
	})
	s.GET("/ok", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	h := s.buildHandler(s.Config)
	failed := httptest.NewRecorder()
	go func() {
		defer close(done)
		h.ServeHTTP(failed, httptest.NewRequest(http.MethodGet, "/panic", nil))
	}()
	<-entered
	rejected := httptest.NewRecorder()
	h.ServeHTTP(rejected, httptest.NewRequest(http.MethodGet, "/ok", nil))
	close(release)
	<-done
	if rejected.Code != 503 || rejected.Header().Get("Retry-After") != "5" ||
		rejected.Header().Get("X-RateLimit-Error") != "Server Overload" ||
		!strings.Contains(rejected.Body.String(), "Server is currently overloaded") {
		t.Fatalf("overload: %d %v %q", rejected.Code, rejected.Header(), rejected.Body)
	}
	if text := logs.String(); strings.Count(text, "503 Service Unavailable") != 1 ||
		strings.Contains(text, "LOAD SHEDDING") || strings.Contains(text, "Error Details: Server is currently overloaded") {
		t.Fatalf("unexpected overload logging: %q", text)
	}
	if failed.Code != 500 {
		t.Fatalf("panic status = %d, want 500", failed.Code)
	}
	after := httptest.NewRecorder()
	h.ServeHTTP(after, httptest.NewRequest(http.MethodGet, "/ok", nil))
	if after.Code != http.StatusNoContent {
		t.Fatalf("admission after panic = %d, want 204", after.Code)
	}
}

func TestTimeoutCancelOnHandlerReturn(t *testing.T) {
	s := NewServer("0")
	s.ResponseMode = "json"
	var logs bytes.Buffer
	s.SetLogger(log.New(&logs, "", 0))
	for range 20 {
		ctx, cancel := context.WithCancel(t.Context())
		h := s.TimeoutMiddleware(time.Second)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			cancel()
		}))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))
		cancel()
		if w.Code != 499 || !strings.Contains(w.Body.String(), "Client Closed Request") {
			t.Fatalf("canceled response: %d %q", w.Code, w.Body)
		}
	}
	s.backgroundWg.Wait()
	if logs.Len() != 0 {
		t.Fatalf("unexpected cancellation logging: %q", logs.String())
	}
}

func BenchmarkLoadSheddingRejection(b *testing.B) {
	for _, mode := range []string{"html", "json"} {
		b.Run(mode, func(b *testing.B) {
			s := NewServer("0")
			s.ResponseMode = mode
			s.Config.ConcurrencyLimit = 1
			s.Config.AccessLogLevel = "error"
			s.Config.LogLevel = "error"
			s.SetLogger(log.New(io.Discard, "", 0))
			if err := s.loadTemplates(); err != nil {
				b.Fatal(err)
			}
			h := s.ProdAccessLogger(s.LoadSheddingMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				b.Fatal("request admitted")
			})))
			s.shedderSemaphore <- struct{}{}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(httptest.NewRecorder(), r)
			}
		})
	}
}
