package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestClaimedIssueReviewRecoveryVisibility(t *testing.T) {
	s := NewServer("", NewBroker())
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	wantStatuses := []string{"running", "running", "queued", "running", "merged"}
	var mu sync.Mutex
	var snapshots []Snapshot
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var event struct {
			StatePath string
			Record    localruntime.IssueClaimRecord
			Line      string
		}
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := len(snapshots)
		s.Workflows = &workflow.Engine{StatePath: event.StatePath}
		var err error
		switch {
		case step == 1:
			// Only the broker moves at the barrier.
		case event.Record.State == "running":
			err = s.IssueClaims.BeginExecution(event.Record)
		default:
			err = s.IssueClaims.Save(event.Record)
		}
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if event.Line != "" {
			if step == 3 {
				s.Broker.IngestLog("task status=queued action=resume_draft_verification request_id=" + event.Record.RequestID)
			}
			s.Broker.IngestLog(event.Line)
		}
		if step == 0 {
			s.Broker.IngestLog(fmt.Sprintf("task request_id=%s cmd phase=codex name=codex stream=stdout text=%q",
				event.Record.RequestID, "Original task output"))
		}
		if step == 1 {
			task, ok := s.Broker.Task(event.Record.RequestID)
			if !ok || task.Status != "error" {
				t.Errorf("worker error did not reach the broker before the snapshot: %+v", task)
			}
		}
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var snapshot Snapshot
		if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); resp.Code != http.StatusOK || err != nil {
			t.Errorf("snapshot HTTP %d, decode error %v", resp.Code, err)
		}
		snapshots = append(snapshots, snapshot)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer probe.Close()

	result, err := (execx.OSRunner{}).Run(t.Context(), execx.Command{
		Name: "go", Args: []string{"test", "-count=1", "../app",
			"-run", "^TestClaimedIssueDraftHandoff$/^deliver_after_base_metadata_recovery$",
			"-args", "-draft-handoff-snapshot-probe=" + probe.URL},
	})
	if err != nil {
		t.Fatalf("offline issue handoff: %v\n%s\n%s", err, result.Stdout, result.Stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(snapshots) != len(wantStatuses) {
		t.Fatalf("received %d snapshots, want %d", len(snapshots), len(wantStatuses))
	}
	const prURL = "https://github.com/acme/repo/pull/42"
	var taskID, requestID string
	for i, snapshot := range snapshots {
		if len(snapshot.Tasks) != 1 {
			t.Fatalf("snapshot %d has %d tasks, want one", i, len(snapshot.Tasks))
		}
		task := snapshot.Tasks[0]
		if i == 0 {
			taskID, requestID = task.TaskID, task.RequestID
		}
		if taskID == "" || requestID == "" || task.TaskID != taskID || task.RequestID != requestID ||
			task.PRURL != prURL || task.Status != wantStatuses[i] {
			t.Errorf("snapshot %d did not retain task %q, PR, and status %q: %+v", i, taskID, wantStatuses[i], task)
		}
	}
	barrier := snapshots[1].Tasks[0]
	if barrier.Error != "" || barrier.CanRerun || len(barrier.IssueAttempts) != 1 || barrier.IssueAttempts[0].Status != "error" ||
		!strings.Contains(barrier.IssueAttempts[0].Error, "waiting for pull request metadata") {
		t.Fatalf("barrier did not keep the worker error in attempt history: %+v", barrier)
	}
	if waiting := snapshots[2].Tasks[0]; waiting.IssueState != "awaiting_review" {
		t.Errorf("waiting snapshot = %+v", waiting)
	}

	t.Run("Browser", func(t *testing.T) {
		requireBrowserTooling(t, "issue recovery visibility checks")
		path := filepath.Join(t.TempDir(), "snapshots.json")
		body, err := json.Marshal(snapshots)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(s.Handler())
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		cmd := browserSuiteCommand(ctx, server.URL, "--test-name-pattern=keeps Current Work visible during review recovery", "tests/mobile_navigation.cjs")
		cmd.Env = append(cmd.Env, "HARNESS_TEST_RECOVERY_SNAPSHOTS="+path)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("browser recovery flow: %v\n%s", err, output)
		}
	})
}
