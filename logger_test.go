package goserver

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLogRequestIncludesResponseStatus(t *testing.T) {
	var output bytes.Buffer
	server := NewServer("0")
	server.SetLogger(log.New(&output, "", 0))
	handler := server.LogRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "missing", http.StatusNotFound)
	}))

	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "http://example.test/demo", nil))
	if !strings.Contains(output.String(), "GET 404 /demo -") {
		t.Fatalf("access log must include method, response status and path: %q", output.String())
	}
}

func TestProdAccessLoggerOnlyLogsClientIPWhenExplicitlyEnabled(t *testing.T) {
	var output bytes.Buffer
	server := NewServer("0")
	server.Config.AccessLogLevel = "info"
	server.SetLogger(log.New(&output, "", 0))
	handler := server.ProdAccessLogger(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	request := httptest.NewRequest(http.MethodGet, "http://example.test/demo", nil)
	request.RemoteAddr = "198.51.100.42:12345"
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if strings.Contains(output.String(), "198.51.100.42") || strings.Contains(output.String(), "client=") {
		t.Fatalf("client IP must be absent by default: %q", output.String())
	}

	output.Reset()
	server.Config.LogClientIP = "masked"
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if strings.Contains(output.String(), "198.51.100.42") || !strings.Contains(output.String(), "client=198.51.100.x") {
		t.Fatalf("client IP must be masked: %q", output.String())
	}

	output.Reset()
	server.Config.LogClientIP = "full"
	handler.ServeHTTP(httptest.NewRecorder(), request)
	if !strings.Contains(output.String(), "client=198.51.100.42") {
		t.Fatalf("explicit client IP logging was not applied: %q", output.String())
	}
}

func TestAccessLogLevels(t *testing.T) {
	for _, tc := range []struct {
		name       string
		production bool
		level      string
		global     string
		status     int
		slow       bool
		stream     bool
		want       string
	}{
		{name: "dev success", status: 200, want: "INFO:"},
		{name: "dev redirect", status: 302, want: "INFO:"},
		{name: "prod success", production: true, status: 200},
		{name: "prod auto", production: true, level: "auto", status: 200},
		{name: "dev auto", level: "auto", status: 200, want: "INFO:"},
		{name: "prod redirect", production: true, status: 302},
		{name: "prod client error", production: true, status: 404, want: "WARN:"},
		{name: "prod server error", production: true, status: 503, want: "ERROR:"},
		{name: "prod slow", production: true, status: 200, slow: true, want: "WARN: SLOW:"},
		{name: "prod streaming", production: true, status: 200, slow: true, stream: true},
		{name: "prod streaming error", production: true, status: 500, slow: true, stream: true, want: "ERROR:"},
		{name: "prod explicit info", production: true, level: "info", status: 200, want: "INFO:"},
		{name: "prod explicit debug", production: true, level: "debug", status: 200, want: "INFO:"},
		{name: "dev warn", level: "warn", status: 200},
		{name: "error skips 404", level: "error", status: 404},
		{name: "error skips slow", level: "error", status: 200, slow: true},
		{name: "error includes 500", level: "error", status: 500, want: "ERROR:"},
		{name: "off", level: "off", status: 500},
		{name: "global off", global: "off", status: 500},
		{name: "global error", global: "error", level: "info", status: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			s := &Server{Logger: log.New(&output, "", 0), Config: Config{
				AccessLogLevel: tc.level, LogLevel: tc.global, SlowRequestThreshold: time.Hour,
			}}
			if tc.slow {
				s.Config.SlowRequestThreshold = time.Nanosecond
			}
			next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.slow {
					time.Sleep(time.Millisecond)
				}
				if tc.stream {
					w.Header().Set("Content-Type", "text/event-stream")
				}
				w.WriteHeader(tc.status)
			})
			var handler http.Handler
			if tc.production {
				handler = s.ProdAccessLogger(next)
			} else {
				handler = s.LogRequest(next)
			}
			for _, path := range []string{"/", "/healthz", "/favicon.ico", "/.well-known/test"} {
				output.Reset()
				handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", path, nil))
				got := output.String()
				if tc.want == "" {
					if got != "" {
						t.Fatalf("%s: unexpected log %q", path, got)
					}
				} else if !strings.HasPrefix(got, tc.want) || !strings.Contains(got, path) {
					t.Fatalf("%s: log=%q, want %q", path, got, tc.want)
				}
			}
		})
	}
}

func TestAccessLoggerRecordsFinalStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{"early hints", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusEarlyHints)
			w.WriteHeader(http.StatusServiceUnavailable)
			w.WriteHeader(http.StatusOK)
		}, "503"},
		{"implicit success", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("ok"))
			w.WriteHeader(http.StatusInternalServerError)
		}, "200"},
		{"flush success", func(w http.ResponseWriter, _ *http.Request) {
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			w.WriteHeader(http.StatusInternalServerError)
		}, "200"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var output bytes.Buffer
			s := &Server{Logger: log.New(&output, "", 0), Config: Config{AccessLogLevel: "info", SlowRequestThreshold: time.Hour}}
			s.ProdAccessLogger(tc.handler).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
			if !strings.Contains(output.String(), "| "+tc.want+" ") {
				t.Fatalf("incorrect final status: %q", output.String())
			}
		})
	}
}

func TestDefaultsLogsSlowRequestOnce(t *testing.T) {
	var output bytes.Buffer
	s := NewServer("0")
	s.Config.AccessLogLevel = "warn"
	s.Config.SlowRequestThreshold = time.Nanosecond
	s.SetLogger(log.New(&output, "", 0))
	s.Defaults()
	h := s.compileMiddlewareChain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(time.Millisecond)
		w.WriteHeader(204)
	}))
	r := httptest.NewRequest("GET", "http://localhost/logging-test", nil)
	r.Header.Set("User-Agent", "Mozilla/5.0")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 204 {
		t.Fatalf("status=%d, log=%s", w.Code, output.String())
	}
	if strings.Count(output.String(), "SLOW:") != 1 || strings.Contains(output.String(), "Slow request:") {
		t.Fatalf("expected one slow access log: %s", output.String())
	}
}

func TestStandaloneSlowLoggerRespectsAccessLevel(t *testing.T) {
	for _, level := range []string{"warn", "error", "off"} {
		t.Run(level, func(t *testing.T) {
			var output bytes.Buffer
			s := &Server{Logger: log.New(&output, "", 0), Config: Config{
				AccessLogLevel: level, SlowRequestThreshold: time.Nanosecond,
			}}
			h := s.MetricsMiddleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				time.Sleep(time.Millisecond)
			}))
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
			if level == "warn" {
				if !strings.Contains(output.String(), "WARN:") || !strings.Contains(output.String(), "Slow request:") {
					t.Fatalf("missing slow warning: %q", output.String())
				}
			} else if output.Len() != 0 {
				t.Fatalf("unexpected slow warning: %q", output.String())
			}
		})
	}
}
