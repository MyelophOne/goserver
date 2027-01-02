package goserver

import (
	"context"
	"errors"
	"net/http"
)

func (s *Server) beginWork() bool {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	if s.stopping {
		return false
	}
	s.backgroundWg.Add(1)
	return true
}

func (s *Server) isStopping() bool {
	s.workMu.Lock()
	defer s.workMu.Unlock()
	return s.stopping
}

func (s *Server) shutdown(ctx context.Context, srv *http.Server, closeDependencies func()) error {
	s.workMu.Lock()
	s.stopping = true
	ownedCache := s.ownedCache
	s.workMu.Unlock()
	done := make(chan error, 1)
	go func() {
		defer func() {
			if value := recover(); value != nil {
				failure := capturePanic(value)
				reportPanic(s.Logger, "shutdown", failure)
				done <- failure
			}
		}()
		cronDone := make(chan error, 1)
		go func() {
			if failure := catchPanic(func() {
				if s.Cron != nil {
					s.Cron.Stop()
				}
			}); failure != nil {
				cronDone <- failure
				return
			}
			cronDone <- nil
		}()
		err := srv.Shutdown(ctx)
		if err != nil {
			_ = srv.Close()
		}
		err = errors.Join(err, <-cronDone)
		s.backgroundWg.Wait()
		if ownedCache != nil {
			err = errors.Join(err, ownedCache.Close())
		}
		closeDependencies()
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		_ = srv.Close()
		return ctx.Err()
	}
}
