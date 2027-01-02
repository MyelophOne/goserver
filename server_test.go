package goserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNewServerNormalizesPortAddress(t *testing.T) {
	tests := []struct {
		name string
		addr string
		want string
	}{
		{name: "port", addr: "8080", want: ":8080"},
		{name: "port with colon", addr: ":8080", want: ":8080"},
		{name: "port with repeated colons", addr: "::8080", want: ":8080"},
		{name: "automatic port", addr: "0", want: ":0"},
		{name: "ipv4", addr: "127.0.0.1:8080", want: "127.0.0.1:8080"},
		{name: "hostname", addr: "localhost:8080", want: "localhost:8080"},
		{name: "ipv6", addr: "[::1]:8080", want: "[::1]:8080"},
		{name: "empty", addr: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(tt.addr)
			if s.addr != tt.want {
				t.Fatalf("Server.addr = %q, want %q", s.addr, tt.want)
			}
			if s.srv.Addr != tt.want {
				t.Fatalf("http.Server.Addr = %q, want %q", s.srv.Addr, tt.want)
			}
		})
	}
}

func TestServerHTTPProtocols(t *testing.T) {
	for _, tt := range []struct {
		name  string
		tls   bool
		major int
	}{
		{name: "HTTP1", major: 1},
		{name: "HTTP2", tls: true, major: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := NewServer(":0")
			s.srv.Handler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			})
			fixture := httptest.NewUnstartedServer(nil)
			fixture.Config = s.srv
			t.Cleanup(fixture.Close)
			if tt.tls {
				fixture.EnableHTTP2 = true
				fixture.StartTLS()
			} else {
				fixture.Start()
			}
			resp, err := fixture.Client().Get(fixture.URL)
			if err != nil {
				t.Fatal(err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != http.StatusNoContent || resp.ProtoMajor != tt.major {
				t.Fatalf("got %s %s, want HTTP/%d status %d", resp.Proto, resp.Status, tt.major, http.StatusNoContent)
			}
		})
	}
}
