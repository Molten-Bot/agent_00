package web

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/restart"
)

const (
	issueStartTimeout     = 5 * time.Minute
	issueStartReceiptTTL  = 15 * time.Minute
	maxPendingIssueStarts = 8
	maxIssueStartReceipts = 128
)

type issueStarts struct {
	drain *restart.Drain
	ctx   context.Context
	mu    sync.Mutex
	jobs  map[string]issueStart
}

type issueStart struct {
	key        string
	configHash [sha256.Size]byte
	status     int
	result     map[string]any
	expiresAt  time.Time
}

var errConflictingIssueStart = errors.New("this issue already has a pending start with different settings")

func (s Server) handleBackgroundIssueStart(w http.ResponseWriter, body []byte, submit func(context.Context, []byte) (string, error)) {
	w.Header().Set("Cache-Control", "no-store")
	run, err := localruntime.ParseRunConfigJSON(body)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	if run.GitHubIssue == nil {
		writeJSONError(w, http.StatusBadRequest, fmt.Errorf("issue is required"))
		return
	}
	key := localruntime.IssueExecutionKey(run.GitHubIssue)
	normalized, err := json.Marshal(run)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, err)
		return
	}
	id, err := s.issueStarts.start(key, sha256.Sum256(normalized), func(ctx context.Context) (int, map[string]any) {
		return s.submitPrompt(ctx, body, "github_issues", submit)
	})
	if errors.Is(err, errConflictingIssueStart) {
		writeJSONError(w, http.StatusConflict, err)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, err)
		return
	}
	w.Header().Set("Preference-Applied", "respond-async")
	w.Header().Set("Location", "/api/github/issue-starts/"+id)
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "submission_id": id})
}

func (starts *issueStarts) start(key string, configHash [sha256.Size]byte, submit func(context.Context) (int, map[string]any)) (string, error) {
	starts.mu.Lock()
	defer starts.mu.Unlock()
	if starts.ctx.Err() != nil {
		return "", fmt.Errorf("service is shutting down")
	}
	now := time.Now()
	pending := 0
	var oldestID string
	var oldest time.Time
	for id, job := range starts.jobs {
		switch {
		case job.status == 0:
			if job.key == key {
				if job.configHash != configHash {
					return "", errConflictingIssueStart
				}
				return id, nil
			}
			pending++
		case !now.Before(job.expiresAt):
			delete(starts.jobs, id)
		case oldestID == "" || job.expiresAt.Before(oldest):
			oldestID, oldest = id, job.expiresAt
		}
	}
	if pending >= maxPendingIssueStarts {
		return "", fmt.Errorf("too many issue starts are pending. Try again shortly")
	}
	if len(starts.jobs) >= maxIssueStartReceipts {
		delete(starts.jobs, oldestID)
	}
	id := rand.Text()
	starts.jobs[id] = issueStart{key: key, configHash: configHash}
	done := starts.drain.Continue("issue_start")
	go func() {
		defer done()
		ctx, cancel := context.WithTimeout(starts.ctx, issueStartTimeout)
		defer cancel()
		status, result := submit(ctx)
		starts.mu.Lock()
		starts.jobs[id] = issueStart{status: status, result: result, expiresAt: time.Now().Add(issueStartReceiptTTL)}
		starts.mu.Unlock()
	}()
	return id, nil
}

func (s Server) handleIssueStartStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	starts := s.issueStarts
	id := r.PathValue("id")
	starts.mu.Lock()
	job, found := starts.jobs[id]
	if found && job.status != 0 && !time.Now().Before(job.expiresAt) {
		delete(starts.jobs, id)
		found = false
	}
	starts.mu.Unlock()
	switch {
	case !found:
		writeJSONError(w, http.StatusNotFound, fmt.Errorf("issue start receipt is unavailable"))
	case job.status == 0:
		writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "submission_id": id})
	default:
		writeJSON(w, job.status, job.result)
	}
}
