package web

import (
	"errors"
	"net/http"
)

func (s Server) restartHandler(next http.Handler) http.Handler {
	control := http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch r.Method {
		case http.MethodGet:
		case http.MethodPost:
			s.Drain.Set(true)
		case http.MethodDelete:
			s.Drain.Set(false)
			if s.Workflows != nil {
				s.Workflows.RequestScan()
			}
			s.WakeIssueRecovery()
		default:
			w.Header().Set("Allow", "GET, POST, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, http.StatusOK, s.Drain.Status())
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/restart/drain" {
			control.ServeHTTP(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
			done := s.Drain.Begin("request")
			if done == nil {
				w.Header().Set("Retry-After", "30")
				writeJSONError(w, http.StatusServiceUnavailable, errors.New("restart drain active, retry after restart or cancellation"))
				return
			}
			defer done()
		}
		next.ServeHTTP(w, r)
	})
}
