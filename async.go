package goserver

import "net/http"

func (s *Server) Go(fn func()) {
	s.runBackground(fn, false)
}

func (s *Server) runBackground(fn func(), notify bool) {
	if !s.beginWork() {
		return
	}
	go func() {
		defer s.backgroundWg.Done()
		if failure := catchPanic(fn); failure != nil {
			reportPanic(s.Logger, "background task", failure)
			if notify {
				s.notifyError(http.StatusInternalServerError, nil, failure.Error())
			}
		}
	}()
}
