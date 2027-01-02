package goserver

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
)

type workLeaseKey struct{}

type workLease struct {
	release func()
	refs    atomic.Int32
}

func (l *workLease) done() {
	if l.refs.Add(-1) == 0 {
		l.release()
	}
}

func (s *Server) LoadSheddingMiddleware(next http.Handler) http.Handler {
	s.shedderOnce.Do(func() {
		limit := s.Config.ConcurrencyLimit
		if limit <= 0 {
			limit = 1000
		}
		s.shedderSemaphore = make(chan struct{}, limit)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/debug/pprof/") {
			next.ServeHTTP(w, r)
			return
		}

		select {
		case s.shedderSemaphore <- struct{}{}:
			lease := &workLease{release: func() { <-s.shedderSemaphore }}
			lease.refs.Store(1)
			defer lease.done()
			r = r.WithContext(context.WithValue(r.Context(), workLeaseKey{}, lease))

			next.ServeHTTP(w, r)

		default:
			w.Header().Set("Retry-After", "5")
			w.Header().Set("X-RateLimit-Error", "Server Overload")
			s.renderOperationalError(w, r, http.StatusServiceUnavailable, "Server is currently overloaded. Please try again later.")
		}
	})
}
