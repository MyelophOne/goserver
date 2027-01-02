package goserver

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"runtime/debug"
)

type panicFailure struct {
	value any
	stack []byte
}

func (p *panicFailure) Error() string { return fmt.Sprintf("panic: %v\n%s", p.value, p.stack) }

func capturePanic(value any) *panicFailure {
	if p, ok := value.(*panicFailure); ok && p != nil {
		return p
	}
	return &panicFailure{value: value, stack: debug.Stack()}
}

func catchPanic(fn func()) (failure *panicFailure) {
	defer func() {
		if value := recover(); value != nil {
			failure = capturePanic(value)
		}
	}()
	fn()
	return nil
}

func reportPanic(logger *log.Logger, operation string, failure *panicFailure) {
	if logger == nil {
		logger = log.Default()
	}
	if catchPanic(func() { logger.Printf("[%s] %v", operation, failure) }) != nil {
		_, _ = fmt.Fprintf(os.Stderr, "[%s] %v\n", operation, failure)
	}
}

func guardPanic(logger *log.Logger, operation string, fn func()) {
	if failure := catchPanic(fn); failure != nil {
		reportPanic(logger, operation, failure)
	}
}

type recoveryNotificationKey struct{}

func (s *Server) notifyError(status int, r *http.Request, message string) {
	if s.ErrorNotifier != nil && (r == nil || r.Context().Value(recoveryNotificationKey{}) == nil) {
		guardPanic(s.Logger, "error notifier", func() { s.ErrorNotifier(status, r, message) })
	}
}

func (s *Server) RecoveryMiddleware(errorHandler http.HandlerFunc) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			response, ok := w.(*statusWriter)
			if !ok {
				response = newStatusWriter(w)
			}
			defer s.recoverRequest(response, r, errorHandler)
			next.ServeHTTP(response, r)
		})
	}
}

func (s *Server) recoverRequest(w *statusWriter, r *http.Request, errorHandler http.HandlerFunc) {
	value := recover()
	if value == nil {
		return
	}
	if value == http.ErrAbortHandler {
		panic(value)
	}
	p := capturePanic(value)
	reportPanic(s.Logger, "HTTP recovery", p)
	s.notifyError(http.StatusInternalServerError, r, p.Error())
	r = r.WithContext(context.WithValue(r.Context(), recoveryNotificationKey{}, true))
	for _, hook := range errorHooks {
		if w.wroteHeader || w.hijacked != nil {
			break
		}
		if failure := catchPanic(func() { hook(w, r, p) }); failure != nil {
			reportPanic(s.Logger, "error hook", failure)
		} else if w.wroteHeader {
			return
		}
	}
	if w.hijacked != nil {
		guardPanic(s.Logger, "HTTP hijacked connection close", func() { _ = w.hijacked.Close() })
		return
	}
	if w.wroteHeader {
		panic(http.ErrAbortHandler)
	}
	clearRecoveryHeaders(w.Header())
	if errorHandler != nil {
		failure := catchPanic(func() { errorHandler(w, r) })
		if failure == nil && (w.wroteHeader || w.hijacked != nil) {
			return
		}
		if failure != nil {
			reportPanic(s.Logger, "HTTP error handler", failure)
			if w.hijacked != nil {
				guardPanic(s.Logger, "HTTP hijacked connection close", func() { _ = w.hijacked.Close() })
				return
			}
			if w.wroteHeader {
				panic(http.ErrAbortHandler)
			}
		}
	}
	clearRecoveryHeaders(w.Header())
	http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
}

func clearRecoveryHeaders(header http.Header) {
	for _, key := range []string{"Content-Length", "Content-Encoding", "Content-Type", "Trailer", "Transfer-Encoding"} {
		header.Del(key)
	}
}
