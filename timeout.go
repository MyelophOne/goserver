package goserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

type timeoutWriter struct {
	w           http.ResponseWriter
	header      http.Header
	mu          sync.Mutex
	timedOut    bool
	wroteHeader bool
	code        int
}

func (tw *timeoutWriter) Header() http.Header {
	return tw.header
}

func newTimeoutWriter(w http.ResponseWriter) *timeoutWriter {
	return &timeoutWriter{
		w:      w,
		header: w.Header().Clone(),
	}
}

func (tw *timeoutWriter) syncHeader() {
	dst := tw.w.Header()
	for key := range dst {
		delete(dst, key)
	}
	for key, values := range tw.header {
		dst[key] = append([]string(nil), values...)
	}
}

func (tw *timeoutWriter) Write(p []byte) (int, error) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut {
		return 0, http.ErrHandlerTimeout
	}

	tw.syncHeader()
	tw.wroteHeader = true
	return tw.w.Write(p)
}

func (tw *timeoutWriter) WriteHeader(statusCode int) {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if statusCode >= 100 && statusCode < 200 {
		if tw.timedOut {
			return
		}
		tw.syncHeader()
		tw.w.WriteHeader(statusCode)
		return
	}

	if tw.timedOut || tw.wroteHeader {
		return
	}

	tw.syncHeader()
	tw.w.WriteHeader(statusCode)
	tw.wroteHeader = true
	tw.code = statusCode
}

func (tw *timeoutWriter) Flush() {
	tw.mu.Lock()
	defer tw.mu.Unlock()

	if tw.timedOut {
		return
	}

	tw.syncHeader()
	tw.wroteHeader = true
	if flusher, ok := tw.w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (tw *timeoutWriter) Unwrap() http.ResponseWriter {
	return tw.w
}

func (s *Server) TimeoutMiddleware(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/debug/pprof/") {
				next.ServeHTTP(w, r)
				return
			}

			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			defer cancel()

			r = r.WithContext(ctx)

			tw := newTimeoutWriter(w)

			done := make(chan struct{})
			panicChan := make(chan *panicFailure, 1)
			if !s.beginWork() {
				http.Error(w, "Server shutting down", http.StatusServiceUnavailable)
				return
			}
			lease, _ := r.Context().Value(workLeaseKey{}).(*workLease)
			if lease != nil {
				lease.refs.Add(1)
			}

			go func() {
				defer s.backgroundWg.Done()
				defer func() {
					value := recover()
					if value == nil {
						close(done)
						return
					}
					failure := capturePanic(value)
					tw.mu.Lock()
					if !tw.timedOut {
						panicChan <- failure
						tw.mu.Unlock()
						return
					}
					tw.mu.Unlock()
					s.reportLateTimeoutPanic(failure)
				}()
				if lease != nil {
					defer lease.done()
				}
				next.ServeHTTP(tw, r)
			}()

			select {
			case p := <-panicChan:
				if p.value == http.ErrAbortHandler {
					panic(http.ErrAbortHandler)
				}
				panic(p)

			case <-done:
				if ctx.Err() == nil {
					return
				}

			case <-ctx.Done():
			}
			tw.mu.Lock()
			tw.timedOut = true
			committed := tw.wroteHeader
			tw.mu.Unlock()
			select {
			case p := <-panicChan:
				defer s.reportLateTimeoutPanic(p)
			default:
			}

			if !committed {
				if errors.Is(ctx.Err(), context.Canceled) {
					s.renderOperationalError(w, r, 499, "Client Closed Request")
				} else {
					s.renderOperationalError(w, r, http.StatusGatewayTimeout, http.StatusText(http.StatusGatewayTimeout))
				}
			}
		})
	}
}

func (s *Server) reportLateTimeoutPanic(failure *panicFailure) {
	if failure.value != http.ErrAbortHandler {
		reportPanic(s.Logger, "HTTP handler after timeout", failure)
	}
}
