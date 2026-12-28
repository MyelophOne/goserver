package goserver

import (
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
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
	defer first.Close()
	defer peer.Close()
	callback(first, http.StateNew)
	for range 3 {
		conn, remote := net.Pipe()
		_ = remote.SetWriteDeadline(time.Now().Add(time.Second))
		callback(conn, http.StateNew)
		if _, err := remote.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
			t.Fatalf("excess connection was not closed: %v", err)
		}
		callback(conn, http.StateClosed)
		remote.Close()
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
	defer one.Close()
	defer two.Close()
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
