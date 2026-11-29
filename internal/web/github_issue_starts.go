package web

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"sync"
	"time"
)

// Issue starts use short-lived receipts while the existing claim flow runs.
// Once dispatched, the task and its claim have their usual durable records.
type issueStarts struct {
	ctx     context.Context
	mu      sync.Mutex
	entries map[string]issueStart
}

type issueStart struct {
	status    int
	result    map[string]any
	expiresAt time.Time
}

func (s *issueStarts) accept(w http.ResponseWriter, submit func(context.Context) (int, map[string]any)) {
	id := rand.Text()
	s.mu.Lock()
	pending := 0
	now := time.Now()
	for key, entry := range s.entries {
		if entry.status == 0 {
			pending++
		} else if !now.Before(entry.expiresAt) {
			delete(s.entries, key)
		}
	}
	if pending >= 8 || len(s.entries) >= 128 {
		s.mu.Unlock()
		writeJSONError(w, http.StatusTooManyRequests, errors.New("too many recent issue starts; try again shortly"))
		return
	}
	s.entries[id] = issueStart{}
	s.mu.Unlock()

	go func() {
		status, result := submit(s.ctx)
		if status == http.StatusAccepted {
			status = http.StatusOK
		}
		s.mu.Lock()
		s.entries[id] = issueStart{status: status, result: result, expiresAt: time.Now().Add(15 * time.Minute)}
		s.mu.Unlock()
	}()

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Preference-Applied", "respond-async")
	w.Header().Set("Location", "/api/github/issue-starts/"+id)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "submission_id": id})
}

func (s *issueStarts) handleStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	s.mu.Lock()
	entry, ok := s.entries[id]
	if ok && entry.status != 0 && !time.Now().Before(entry.expiresAt) {
		delete(s.entries, id)
		ok = false
	}
	s.mu.Unlock()
	switch {
	case !ok:
		writeJSONError(w, http.StatusNotFound, errors.New("issue start receipt is unavailable; check Current Work for the result"))
	case entry.status == 0:
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "pending": true})
	default:
		writeJSON(w, entry.status, entry.result)
	}
}
