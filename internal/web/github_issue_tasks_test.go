package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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
	s.Broker.BeginTaskRetry("task status=queued request_id=" + record.RequestID + " action=resume_draft_verification")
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

func TestMergedIssueTaskSnapshotFreezesTimingAndCountsOnce(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"claim", "queued default execution", "workflow callback", "PR monitor", "issue recovery"} {
		t.Run(source, func(t *testing.T) {
			t.Parallel()

			start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
			retryStart, completed := start.Add(time.Minute), start.Add(3*time.Minute)
			var clock atomic.Int64
			setNow := func(now time.Time) { clock.Store(now.UnixNano()) }
			newBroker := func() *Broker {
				b := NewBroker()
				b.now = func() time.Time { return time.Unix(0, clock.Load()).UTC() }
				return b
			}
			setNow(start)
			s := NewServer("", newBroker())
			claimRoot := t.TempDir()
			s.IssueClaims = &localruntime.IssueClaimStore{Root: claimRoot}
			statePath := filepath.Join(t.TempDir(), "workflow-state.json")
			s.Workflows = &workflow.Engine{StatePath: statePath}

			const prURL = "https://github.com/acme/repo/pull/1"
			defaultExecution := source == "queued default execution"
			claim := localruntime.IssueClaimRecord{
				Version: 2, ID: strings.Repeat("a", 32), RequestID: "first",
				State: "retry_wait", Outcome: "error", StartedAt: start,
				Run: config.Config{
					RepoURL: "https://github.com/acme/repo",
					GitHubIssue: &config.GitHubIssueConfig{
						Repository: "acme/repo", Number: 1,
						Claim: &config.GitHubIssueClaim{ID: strings.Repeat("a", 32), Attempt: 1},
					},
					Workflow: &config.WorkflowRunConfig{ID: "delivery", EventID: "first-run"},
				},
			}
			wantSaved := float64(180)
			if defaultExecution {
				wantSaved = 120
			} else {
				if err := s.IssueClaims.Save(claim); err != nil {
					t.Fatal(err)
				}
				s.Broker.IngestLog("task status=error request_id=first")
			}
			claim.ID, claim.RequestID = strings.Repeat("b", 32), "retry"
			claim.State, claim.Outcome, claim.PRURL, claim.StartedAt = "queued", "", prURL, retryStart
			claim.Run.GitHubIssue.Claim = &config.GitHubIssueClaim{ID: claim.ID, Attempt: 2}
			claim.Run.Workflow = &config.WorkflowRunConfig{ID: "delivery", EventID: "retry-run"}
			if defaultExecution {
				claim.Run.Workflow.ID = config.DefaultExecutionWorkflowID
				claim.StartedAt, claim.PRMergedAt, claim.PRAlreadyMerged = time.Time{}, completed, true
			}
			setNow(retryStart)
			s.Broker.IngestLog("task status=queued request_id=retry")
			if source == "claim" {
				claim.State, claim.PRMergedAt = localruntime.IssueStateMerged, completed
			}
			if err := s.IssueClaims.Save(claim); err != nil {
				t.Fatal(err)
			}
			var run workflow.Run
			checkpoint := source != "claim" && !defaultExecution
			if checkpoint {
				run = workflow.Run{
					ID: "retry-run", RequestID: claim.RequestID, PRURL: prURL,
					Status: "waiting", UpdatedAt: retryStart, StartedAt: &retryStart, MergeCompletedAt: completed,
				}
				if err := json.Unmarshal([]byte(`{"appMerge":{"title":"Published PR"}}`), &run); err != nil {
					t.Fatal(err)
				}
				body, err := json.Marshal(map[string]any{
					"version": 2, "observations": map[string]any{}, "baselines": map[string]bool{},
					"runs": []workflow.Run{run},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, body, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if task, _ := s.Broker.Task(claim.RequestID); !isPendingTaskStatus(task.Status) {
				t.Fatalf("worker status = %q, want pending", task.Status)
			}

			checkEndpoints := func(server Server, restored bool) {
				t.Helper()
				ts := httptest.NewServer(server.Handler())
				defer ts.Close()
				for _, endpoint := range []string{"/api/status", "/api/stream"} {
					got := readTaskSnapshot(t, ts, endpoint)
					if len(got.Tasks) != 1 {
						t.Fatalf("%s tasks = %+v, want one logical task", endpoint, got.Tasks)
					}
					task := got.Tasks[0]
					if task.Status != "merged" || task.TaskID != issueTaskID(claim.Run.GitHubIssue, claim.Run.Workflow) ||
						task.HistoryOnly != restored || task.DurationSeconds != 120 {
						t.Fatalf("%s merged task = %+v, want 120 seconds", endpoint, task)
					}
					stats := got.Stats
					if stats.TotalTasks != 1 || stats.CompletedTasks != 1 || stats.ActiveTasks != 0 ||
						stats.PendingTasks != 0 || stats.FailedTasks != 0 || stats.TotalSavedSeconds != wantSaved ||
						stats.AverageDurationSeconds != 120 || stats.SuccessRate != 1 {
						t.Fatalf("%s dashboard stats = %+v", endpoint, stats)
					}
				}
			}

			setNow(completed.Add(time.Minute))
			checkEndpoints(s, false)
			if defaultExecution {
				if err := s.recordMergedIssuePR(t.Context(), claim, issuePullRequest{URL: prURL, MergedAt: completed}); err != nil {
					t.Fatal(err)
				}
			}
			setNow(completed.Add(time.Hour))
			checkEndpoints(s, false)
			restarted := NewServer("", newBroker())
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: claimRoot}
			restarted.Workflows = &workflow.Engine{StatePath: statePath}
			checkEndpoints(restarted, true)
			if checkpoint {
				// A later GitHub timestamp may enrich history. It must not move the
				// completion time already exposed by the workflow checkpoint.
				pr := workflow.Item{URL: prURL, MergedAt: completed.Add(-30 * time.Second)}
				var err error
				switch source {
				case "workflow callback":
					err = restarted.RecordIssueMerge(run, pr, true)
				case "PR monitor":
					worker, _ := s.Broker.Task(claim.RequestID)
					worker.PRURL = pr.URL
					_, err = s.RecordMonitoredIssueMerge(t.Context(), worker, pr.Title, pr.MergedAt)
				case "issue recovery":
					err = restarted.recordMergedIssuePR(t.Context(), claim, issuePullRequest{URL: pr.URL, MergedAt: pr.MergedAt})
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(statePath); err != nil {
					t.Fatal(err)
				}
				checkEndpoints(restarted, true)
			}
		})
	}
}

func readTaskSnapshot(t *testing.T, ts *httptest.Server, endpoint string) Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+endpoint, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s status = %d", endpoint, resp.StatusCode)
	}
	decoder := json.NewDecoder(resp.Body)
	if endpoint == "/api/stream" {
		line, err := bufio.NewReader(resp.Body).ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "data: ") {
			t.Fatalf("initial stream snapshot = %q, error = %v", line, err)
		}
		decoder = json.NewDecoder(strings.NewReader(strings.TrimPrefix(line, "data: ")))
	}
	var snapshot Snapshot
	if err := decoder.Decode(&snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func TestRetainedIssueTaskSnapshotsReconcileDashboardStats(t *testing.T) {
	t.Parallel()

	now := time.Now().UTC()
	claimStartedAt := now.Add(-time.Minute)
	activationStartedAt := claimStartedAt.Add(-30 * time.Second)
	workflowCompletedAt := claimStartedAt.Add(40 * time.Second)
	workflowSavedSeconds := workflowCompletedAt.Sub(activationStartedAt).Seconds()
	newBroker := func() *Broker {
		b := NewBroker()
		b.now = func() time.Time { return now }
		return b
	}
	s := NewServer("", newBroker())
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}

	const terminalDuration = 20 * time.Second
	save := func(issue, attempt int, request, workflowID, template, state, outcome string) {
		t.Helper()
		id := fmt.Sprintf("%016x%016x", issue, attempt)
		record := localruntime.IssueClaimRecord{
			Version: 2, ID: id, RequestID: request, State: state, Outcome: outcome,
			StartedAt: claimStartedAt,
			Run: config.Config{
				RepoURL: "https://github.com/acme/repo", AgentHarness: "codex", LibraryTaskName: template,
				GitHubIssue: &config.GitHubIssueConfig{
					Repository: "acme/repo", Number: issue,
					Claim: &config.GitHubIssueClaim{ID: id, Attempt: attempt},
				},
				Workflow: &config.WorkflowRunConfig{
					ID: workflowID, Name: "Delivery", EventID: request,
				},
			},
		}
		if isCompletedTaskStatus(outcome) {
			// Saving the claim updates UpdatedAt after the worker stopped.
			record.StoppedAt = record.StartedAt.Add(terminalDuration)
		}
		if request == "unstarted" || request == "stopped-before-start" || request == "admission-error" {
			record.StartedAt = time.Time{}
		}
		if request == "stopped-before-start" || request == "admission-error" {
			record.StoppedAt = now.Add(10 * time.Second)
		}
		if request == "admission-error" {
			record.Step, record.RunError = "task acquire", "task acquire: workspace acquisition failed"
		}
		if err := s.IssueClaims.Save(record); err != nil {
			t.Fatal(err)
		}
	}

	save(1, 1, "first-attempt", "delivery-a", "", "retry_wait", "error")
	save(1, 2, "retry-attempt", "delivery-a", "", "retry_wait", "error")
	save(2, 1, "active-worker", "delivery-b", "code-review", "running", "")
	save(3, 1, "retained-stop", "delivery-a", "code-review", "verifying", "stopped")
	save(4, 1, "retained-error", "delivery-a", "", "blocked", "error")
	save(5, 1, "retained-completion", "delivery-b", "", "fulfilled", "completed")
	save(6, 1, "unstarted", "delivery-a", "", "queued", "")
	save(7, 1, "stopped-before-start", "delivery-a", "", "queued", "stopped")
	save(8, 1, "admission-error", "delivery-a", "", "verifying", "error")
	s.Broker.IngestLog("task status=queued request_id=unstarted")
	s.Broker.IngestLog("task status=queued request_id=stopped-before-start")
	s.Broker.IngestLog("task status=queued request_id=admission-error")
	s.Broker.IngestLog("task status=start request_id=first-attempt")
	s.Broker.IngestLog("task status=error request_id=retry-attempt")
	s.Broker.IngestLog("task status=start request_id=active-worker skill=code-review")
	s.Broker.IngestLog("task status=error request_id=retained-completion")
	startedAt := claimStartedAt.Format(time.RFC3339Nano)
	s.Broker.IngestLog("workflow event=submission workflow_id=delivery-a request_id=retained-stop status=running started_at=" + startedAt)
	s.Broker.IngestLog("workflow event=submission workflow_id=delivery-b request_id=active-worker status=running started_at=" + startedAt)
	s.Broker.IngestLog("workflow event=transition workflow_id=delivery-b request_id=retained-completion status=succeeded duration_ms=70000 started_at=" +
		activationStartedAt.Format(time.RFC3339Nano))
	now = now.Add(10 * time.Second)
	s.Broker.IngestLog("task status=stopped request_id=stopped-before-start")
	s.Broker.IngestLog("task status=error request_id=admission-error err=\"workspace acquisition failed\"")

	restarted := NewServer("", newBroker())
	restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	restarted.Workflows = &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "workflow-state.json")}
	body, err := json.Marshal(map[string]any{
		"version": 2, "observations": map[string]any{}, "baselines": map[string]bool{},
		"retryStarts": map[string]time.Time{
			"retained-completion":               activationStartedAt,
			"issue-success:retained-completion": workflowCompletedAt,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(restarted.Workflows.StatePath, body, 0600); err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []struct {
		name                             string
		server                           Server
		expired                          bool
		tasks, total, completed, stopped int
		unstartedStops, failed           int
	}{
		{name: "with workers", server: s, tasks: 8, total: 8, completed: 1, stopped: 1, unstartedStops: 1, failed: 2},
		{name: "after restart", server: restarted, tasks: 8, total: 8, completed: 1, stopped: 1, unstartedStops: 1, failed: 2},
		{name: "session history after retention", server: s, expired: true, tasks: 4, total: 7, completed: 1, unstartedStops: 1, failed: 2},
		{name: "fresh session after retention", server: restarted, expired: true, tasks: 4, total: 4, failed: 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			if scenario.expired {
				now = time.Now().UTC().Add(defaultClosedTaskRetention + time.Minute)
			}
			ts := httptest.NewServer(scenario.server.Handler())
			defer ts.Close()
			unstartedStatus := "queued"
			if scenario.server.Broker == s.Broker {
				unstartedStatus = "pending"
			}
			for _, endpoint := range []string{"/api/status", "/api/stream"} {
				got := readTaskSnapshot(t, ts, endpoint)
				if len(got.Tasks) != scenario.tasks {
					t.Fatalf("%s task count = %d, want %d", endpoint, len(got.Tasks), scenario.tasks)
				}
				statuses := map[string]string{}
				activeReviewSeconds := now.Sub(claimStartedAt).Seconds()
				for _, task := range got.Tasks {
					statuses[task.RequestID] = task.Status
					if task.RequestID == "unstarted" || task.RequestID == "stopped-before-start" || task.RequestID == "admission-error" {
						if task.StartedAt != "" || task.DurationSeconds != 0 {
							t.Fatalf("%s %s has start %q and duration %v", endpoint, task.RequestID, task.StartedAt, task.DurationSeconds)
						}
					} else if isCompletedTaskStatus(task.Status) && task.DurationSeconds != terminalDuration.Seconds() {
						t.Fatalf("%s %s duration = %v, want %v", endpoint, task.RequestID, task.DurationSeconds, terminalDuration.Seconds())
					}
					if task.RequestID == "active-worker" && (task.StartedAt != startedAt || task.DurationSeconds != activeReviewSeconds) {
						t.Fatalf("%s active worker start and duration = %s, %v, want %s, %v", endpoint,
							task.StartedAt, task.DurationSeconds, startedAt, activeReviewSeconds)
					}
				}
				if statuses["active-worker"] != "running" || statuses["retry-attempt"] != "queued" ||
					statuses["unstarted"] != unstartedStatus ||
					statuses["retained-error"] != "error" || (!scenario.expired && (statuses["admission-error"] != "error" ||
					(statuses["retained-stop"] != "stopped" || statuses["stopped-before-start"] != "stopped" ||
						statuses["retained-completion"] != "completed"))) {
					t.Fatalf("%s task statuses = %v", endpoint, statuses)
				}

				stats := got.Stats
				stopped := scenario.stopped + scenario.unstartedStops
				successRate := float64(scenario.completed) / float64(scenario.completed+stopped+scenario.failed)
				if stats.TotalTasks != scenario.total || stats.CompletedTasks != scenario.completed ||
					stats.FailedTasks != scenario.failed || stats.StoppedTasks != stopped || stats.ActiveTasks != 3 ||
					stats.RunningTasks != 1 || stats.PendingTasks != 2 || stats.PausedTasks != 0 || stats.SuccessRate != successRate {
					t.Fatalf("%s dashboard stats = %+v", endpoint, stats)
				}
				stoppedReviewSeconds := float64(scenario.stopped) * terminalDuration.Seconds()
				wantSaved := activeReviewSeconds + float64(scenario.completed)*workflowSavedSeconds
				if stats.TotalSavedSeconds != wantSaved+stoppedReviewSeconds {
					t.Fatalf("%s saved time = %v, want %v", endpoint, stats.TotalSavedSeconds, wantSaved+stoppedReviewSeconds)
				}
				if stats.ReviewTasks != 1+scenario.stopped || stats.ReviewActiveTasks != 1 ||
					stats.ReviewSavedSeconds != activeReviewSeconds+stoppedReviewSeconds {
					t.Fatalf("%s review stats = %+v", endpoint, stats)
				}
				groups := map[string]TimeStatsGroup{}
				for _, group := range stats.WorkflowTimes {
					groups[group.WorkflowID] = group
				}
				if a, b := groups["delivery-a"], groups["delivery-b"]; len(stats.WorkflowTimes) != 2 ||
					a.Name != "Delivery" || b.Name != "Delivery" || a.TotalSavedSeconds != stoppedReviewSeconds ||
					a.ActiveTasks != 2 || a.Tasks != 2+scenario.failed+stopped ||
					a.TotalDurationSeconds != activeReviewSeconds+terminalDuration.Seconds()+stoppedReviewSeconds ||
					b.ActiveTasks != 1 || b.Tasks != 1+scenario.completed || b.CompletedTasks != scenario.completed ||
					b.TotalSavedSeconds != wantSaved {
					t.Fatalf("%s workflow timing groups = %+v", endpoint, groups)
				}
			}
		})
	}
}

func TestStateSettledTasksStayInactiveAcrossRestartAndLateLogs(t *testing.T) {
	t.Parallel()
	s := NewServer("", NewBroker())
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	for i, outcome := range []string{"completed", "error"} {
		id, request := fmt.Sprintf("%032x", i+1), "settled-"+outcome
		claim := localruntime.IssueClaimRecord{
			Version: 2, ID: id, RequestID: request, State: "verifying", Outcome: outcome, StoppedAt: time.Now(), Control: "paused",
			Run: config.Config{GitHubIssue: &config.GitHubIssueConfig{
				Repository: "acme/repo", Number: i + 1, Claim: &config.GitHubIssueClaim{ID: id, Attempt: 1},
			}},
		}
		if err := s.IssueClaims.Save(claim); err != nil {
			t.Fatal(err)
		}
		s.Broker.IngestLog("task status=start request_id=" + request)
		s.Broker.IngestLog("task status=" + outcome + " request_id=" + request)
	}
	check := func(active int) {
		t.Helper()
		server := httptest.NewServer(s.Handler())
		defer server.Close()
		resp, err := server.Client().Get(server.URL + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var snapshot Snapshot
		if err := json.NewDecoder(resp.Body).Decode(&snapshot); err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("state status = %d, decode = %v", resp.StatusCode, err)
		}
		if got := snapshot.Stats.ActiveTasks; got != active {
			t.Fatalf("active_tasks = %d, want %d (tasks: %+v)", got, active, snapshot.Tasks)
		}
		statuses := make(map[string]string)
		for _, task := range snapshot.Tasks {
			statuses[task.RequestID] = task.Status
		}
		if statuses["settled-error"] != "error" || statuses["settled-completed"] != "completed" {
			t.Fatalf("terminal history changed: %v", statuses)
		}
	}
	check(0)
	for _, line := range []string{
		"task status=start request_id=settled-completed",
		"task status=stopped request_id=settled-completed err=timeout",
		"task status=queued request_id=settled-completed action=retry_task",
		"task status=start request_id=settled-error",
		"event=issue_finish status=warn request_id=orphaned-attempt",
	} {
		s.Broker.IngestLog(line)
	}
	check(0)
	s.Broker = NewBroker()
	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	check(0)
	s.Broker.IngestLog("task status=start request_id=settled-error")
	s.Broker.IngestLog("task status=start request_id=settled-completed")
	check(0)
	s.Broker.IngestLog("task status=start request_id=new")
	check(1)
}
