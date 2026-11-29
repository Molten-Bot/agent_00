package web

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestIssueTaskHistoryRetentionAfterRestart(t *testing.T) {
	t.Parallel()

	now := time.Now()
	s := NewServer("", NewBroker())
	s.Broker.now = func() time.Time { return now }
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	s.IssueRecovery = &localruntime.IssueRecoveryConfig{}

	cases := []struct {
		state, outcome, status string
		expired                bool
	}{
		{"running", "", "running", false},
		{"queued", "", "queued", false},
		{"blocked", "error", "error", false},
		{"retry_wait", "error", "queued", false},
		{"verifying", workflow.OutcomeReviewPending, "queued", false},
		{"fulfilled", workflow.OutcomeReviewPending, "completed", true},
		{localruntime.IssueStateMergedUnverified, workflow.OutcomeReviewPending, "merged", true},
		{localruntime.IssueStateMerged, "", "merged", true},
		{"verifying", "stopped", "stopped", true},
	}
	records := make(map[string]localruntime.IssueClaimRecord, len(cases))
	for i, tc := range cases {
		id := fmt.Sprintf("%032x", i+1)
		record := localruntime.IssueClaimRecord{
			Version: 2, ID: id, RequestID: fmt.Sprintf("request-%d", i+1),
			State: tc.state, Outcome: tc.outcome, RunError: "saved attempt evidence",
			Run: config.Config{
				GitHubIssue: &config.GitHubIssueConfig{
					Repository: "acme/repo", Number: i + 1,
					Claim: &config.GitHubIssueClaim{ID: id, Attempt: 1},
				},
			},
		}
		if tc.state == localruntime.IssueStateMergedUnverified {
			record.PRMergedAt = now.Add(-2 * time.Minute)
			record.UnlockPending = true
		}
		if err := s.IssueClaims.Save(record); err != nil {
			t.Fatal(err)
		}
		record, err := s.IssueClaims.Load(id)
		if err != nil {
			t.Fatal(err)
		}
		records[record.RequestID] = record
	}

	readTasks := func() map[string]Task {
		t.Helper()
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var snapshot Snapshot
		if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); resp.Code != http.StatusOK || err != nil {
			t.Fatalf("status = %d, decode error = %v", resp.Code, err)
		}
		tasks := make(map[string]Task, len(snapshot.Tasks))
		for _, task := range snapshot.Tasks {
			tasks[task.RequestID] = task
		}
		return tasks
	}
	fresh := readTasks()
	for _, record := range records {
		if !record.PRMerged() {
			continue
		}
		now = record.MergeHistoryTime().Add(defaultClosedTaskRetention)
		if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
			current.UnlockError = "label cleanup failed"
			current.UnlockFailures++
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		s.Broker = NewBroker()
		s.Broker.now = func() time.Time { return now }
		if task, ok := readTasks()[record.RequestID]; ok {
			t.Errorf("label cleanup extended merged history past the retention window: %+v", task)
		}
	}
	now = time.Now().Add(defaultClosedTaskRetention + time.Minute)
	retained := readTasks()
	for i, tc := range cases {
		requestID := fmt.Sprintf("request-%d", i+1)
		task := fresh[requestID]
		record := records[requestID]
		if task.Status != tc.status || len(task.IssueAttempts) != 1 ||
			task.IssueAttempts[0].Error != record.RunError {
			t.Errorf("restored %s = %+v, want %s with attempt evidence", tc.state, task, tc.status)
		}
		if task.Status == "merged" && (task.IssueState != localruntime.IssueStateMerged || task.Controls != (TaskControls{})) {
			t.Errorf("merged task retained active state: %+v", task)
		}
		if record.PRMerged() && (record.MergeHistoryTime().IsZero() ||
			task.HistoryCompletedAt != formatTimeOrEmpty(record.MergeHistoryTime())) {
			t.Errorf("history completion = %q, want merge history time %s", task.HistoryCompletedAt, record.MergeHistoryTime())
		}
		if task, ok := retained[requestID]; ok == tc.expired {
			t.Errorf("%s after retention: exists = %v, task = %+v", tc.state, ok, task)
		} else if ok && (tc.state == "queued" || tc.state == "retry_wait") && !task.Controls.Stop {
			t.Errorf("%s lost its stop control: %+v", tc.state, task)
		}
		if saved, err := s.IssueClaims.Load(record.ID); err != nil || saved.RunError != record.RunError {
			t.Errorf("%s claim lost recovery evidence: %v", tc.state, err)
		}
	}
}

func TestIssueTaskDeleteGenerationSurvivesBrokerRestart(t *testing.T) {
	t.Parallel()

	s := NewServer("", NewBroker())
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	cleanups := 0
	s.CloseTask = func(_ context.Context, id string) error {
		cleanups++
		s.Broker.IngestLog("task status=ok action=task_close_cleanup request_id=" + id)
		return nil
	}
	record := localruntime.IssueClaimRecord{
		Version: 2, ID: "11111111111111111111111111111111", RequestID: "issue-task",
		Phase: "submitted", State: "fulfilled", Outcome: "completed",
		Run: config.Config{
			RepoURL: "https://github.com/acme/repo",
			GitHubIssue: &config.GitHubIssueConfig{
				Repository: "acme/repo", Number: 1,
				Claim: &config.GitHubIssueClaim{ID: "11111111111111111111111111111111", Attempt: 1},
			},
		},
	}
	publishResult := func() {
		t.Helper()
		if err := s.IssueClaims.Save(record); err != nil {
			t.Fatal(err)
		}
		run, err := json.Marshal(record.Run)
		if err != nil {
			t.Fatal(err)
		}
		s.Broker.RecordTaskRunConfig(record.RequestID, run)
		s.Broker.IngestLog("task status=completed request_id=" + record.RequestID)
	}
	readTasks := func() []Task {
		t.Helper()
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var snapshot Snapshot
		if resp.Code != http.StatusOK {
			t.Fatalf("status = %d: %s", resp.Code, resp.Body.String())
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); err != nil {
			t.Fatal(err)
		}
		return snapshot.Tasks
	}
	readTask := func() Task {
		t.Helper()
		tasks := readTasks()
		if len(tasks) != 1 || tasks[0].RequestID != record.RequestID {
			t.Fatalf("expected one issue task, got %+v", tasks)
		}
		return tasks[0]
	}
	deleteTask := func(generations map[string]string, want int) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"attempt_generations": generations})
		if err != nil {
			t.Fatal(err)
		}
		resp := httptest.NewRecorder()
		s.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/tasks/"+record.RequestID+"/delete", strings.NewReader(string(body))))
		if resp.Code != want {
			t.Fatalf("delete status = %d, want %d: %s", resp.Code, want, resp.Body.String())
		}
	}

	publishResult()
	before := readTask()
	generation := before.DeleteScope[record.RequestID]
	if generation == "" {
		t.Fatal("live result has no deletion generation")
	}
	liveBroker := s.Broker
	s.Broker = NewBroker()
	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	restored := readTask()
	if got := restored.DeleteScope[record.RequestID]; !restored.HistoryOnly || got != generation {
		t.Fatalf("restored history-only = %v, generation = %q, want history-only and generation %q", restored.HistoryOnly, got, generation)
	}
	deleteTask(map[string]string{record.RequestID: "stale"}, http.StatusNotFound)
	readTask()
	deleteTask(restored.DeleteScope, http.StatusOK)
	if tasks := readTasks(); len(tasks) != 0 {
		t.Fatalf("deleted issue task still appears in status: %+v", tasks)
	}
	deleteTask(restored.DeleteScope, http.StatusNotFound)
	restartedBroker := s.Broker

	// Draft verification can use a new claim with the original request ID.
	s.Broker = liveBroker
	s.Broker.IngestLog("task status=queued request_id=" + record.RequestID + " action=resume_draft_verification")
	record.ID = "22222222222222222222222222222222"
	record.Run.GitHubIssue.Claim = &config.GitHubIssueClaim{ID: record.ID, Attempt: 2}
	publishResult()
	if got := readTask().DeleteScope[record.RequestID]; got == "" || got == generation {
		t.Fatalf("new claim generation = %q, previous generation = %q", got, generation)
	}
	deleteTask(before.DeleteScope, http.StatusNotFound)
	readTask()
	s.Broker = restartedBroker
	deleteTask(before.DeleteScope, http.StatusNotFound)
	readTask()
	if cleanups != 1 {
		t.Fatalf("expected cleanup for only the matching result, got %d calls", cleanups)
	}
}
