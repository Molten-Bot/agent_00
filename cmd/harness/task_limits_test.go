package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/restart"
	"github.com/Molten-Bot/agent_00/internal/web"
)

func TestTaskExecutionDeadlineIgnoresProgressAndExcludesPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		controller := newLocalTaskController()
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		h := controller.Register("task", cancel)
		h.configureLimits(time.Now, time.Time{})
		broker := web.NewBroker()
		broker.IngestLog("task status=queued request_id=task")

		time.Sleep(7 * time.Hour)
		if ctx.Err() != nil {
			t.Fatal("queue wait consumed execution budget")
		}
		h.SetRunning(true)
		broker.IngestLog("task status=start request_id=task")
		time.Sleep(3 * time.Hour)
		if err := h.Pause(); err != nil {
			t.Fatal(err)
		}
		h.SetRunning(false)
		time.Sleep(7 * time.Hour)
		if err := h.Run(); err != nil {
			t.Fatal(err)
		}
		h.SetRunning(true)
		for range 179 {
			time.Sleep(time.Minute)
			broker.IngestLog("task request_id=task cmd stream=stdout text=progress")
		}
		if ctx.Err() != nil {
			t.Fatal("task canceled before 5h59m of execution")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), errTaskExecutionTimeout) {
			t.Fatalf("worker cancellation cause = %v", context.Cause(ctx))
		}
		controller.Complete("task")
		if err := controller.waitForCompletion(t.Context(), "task"); err != nil {
			t.Fatal(err)
		}
		if _, err := controller.handleFor("task"); !errors.Is(err, web.ErrTaskNotFound) {
			t.Fatal("timed-out worker still owns task controls")
		}
	})
}

func TestTaskExecutionDeadlineSuspendsWhenPollingActuallyPauses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		controller := newLocalTaskController()
		h := controller.Register("polling", cancel)
		defer controller.Complete("polling")
		h.configureLimits(time.Now, time.Time{})
		h.SetRunning(true)
		time.Sleep(5 * time.Hour)
		if err := h.Pause(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(30 * time.Minute)
		done := make(chan error, 1)
		go func() { done <- h.WaitUntilRunnable(ctx) }()
		synctest.Wait()
		if controller.ActiveTasks() != 0 {
			t.Fatal("paused poller counted as executing")
		}
		time.Sleep(7 * time.Hour)
		if ctx.Err() != nil {
			t.Fatal("polling pause consumed execution budget")
		}
		if err := h.Run(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if controller.ActiveTasks() != 1 {
			t.Fatal("resumed poller missing from active count")
		}
		time.Sleep(29 * time.Minute)
		if ctx.Err() != nil {
			t.Fatal("task canceled before six hours of execution")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), errTaskExecutionTimeout) {
			t.Fatalf("worker cancellation cause = %v", context.Cause(ctx))
		}
	})
}

func TestRetryLimitWhileRunningAndCompletedBeforeExpiry(t *testing.T) {
	for _, finish := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			controller := newLocalTaskController()
			h := controller.Register("retry", cancel)
			h.configureLimits(time.Now, time.Now().Add(time.Minute))
			h.SetRunning(true)
			if finish {
				h.BeginFinalization()
			}
			time.Sleep(time.Minute)
			synctest.Wait()
			if finish && ctx.Err() != nil || !finish && !errors.Is(context.Cause(ctx), errTaskFailureTimeout) {
				t.Fatalf("completion before expiry = %t, cancellation cause = %v", finish, context.Cause(ctx))
			}
			controller.Complete("retry")
		})
	}
}

func TestStandaloneTaskFailureDeadlineAndTimeoutSurviveRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		root := t.TempDir()
		const requestID = "local-123-000001"
		dir, _ := taskLogDir(root, requestID)
		path := filepath.Join(dir, taskLimitFile)
		firstFailure := time.Now()
		record := standaloneTaskLimit{RequestID: requestID, FirstFailureAt: firstFailure}
		if err := saveRuntimeJSON(path, record); err != nil {
			t.Fatal(err)
		}
		time.Sleep(localruntime.TaskExecutionLimit - time.Minute)
		restarted, err := readStandaloneTaskLimit(path)
		if err != nil || !restarted.FirstFailureAt.Equal(firstFailure) {
			t.Fatalf("restarted task limit = %+v, %v", restarted, err)
		}
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		controller := newLocalTaskController()
		h := controller.Register(requestID, cancel)
		defer controller.Complete(requestID)
		h.configureLimits(time.Now, restarted.failureDeadline())
		h.SetRunning(true)
		time.Sleep(59 * time.Second)
		if ctx.Err() != nil {
			t.Fatal("restarted task stopped before its original deadline")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if !errors.Is(context.Cause(ctx), errTaskFailureTimeout) {
			t.Fatalf("restarted task cancellation cause = %v", context.Cause(ctx))
		}
		restarted.StoppedAt, restarted.Reason = time.Now(), context.Cause(ctx).Error()
		if err := saveRuntimeJSON(path, restarted); err != nil {
			t.Fatal(err)
		}

		time.Sleep(time.Minute)
		broker := web.NewBroker()
		diagnostics := diagnosticWorker{root: filepath.Join(t.TempDir(), "diagnostics")}
		for range 2 {
			if pending, err := restoreStandaloneTasks(root, broker, func(record standaloneTaskLimit) error {
				return diagnostics.recordTimeout("timeout/task/"+record.RequestID, localruntime.IssueClaimRecord{}, record.TimeoutEvents)
			}); err != nil || len(pending) != 0 {
				t.Fatalf("restore terminal task: pending=%v, err=%v", pending, err)
			}
		}
		broker.IngestLog("task status=start request_id=" + requestID)
		req := httptest.NewRequest(http.MethodGet, "/api/state", nil)
		res := httptest.NewRecorder()
		(web.Server{Broker: broker}).Handler().ServeHTTP(res, req)
		var snapshot web.Snapshot
		if err := json.Unmarshal(res.Body.Bytes(), &snapshot); err != nil || res.Code != http.StatusOK {
			t.Fatalf("state response = %d, %v", res.Code, err)
		}
		if snapshot.Stats.ActiveTasks != 0 || len(snapshot.Tasks) != 1 ||
			snapshot.Tasks[0].RequestID != requestID || snapshot.Tasks[0].Status != "stopped" ||
			snapshot.Tasks[0].Error != localruntime.TaskFailureTimeout {
			t.Fatalf("restored API state = %+v, tasks = %+v", snapshot.Stats, snapshot.Tasks)
		}
		jobs, err := os.ReadDir(filepath.Join(diagnostics.root, "pending"))
		if err != nil || len(jobs) != 1 {
			t.Fatalf("diagnostic jobs = %v, %v", jobs, err)
		}
	})
}

func TestStandaloneRestartRestoresOrdinaryTerminalTasks(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	broker := web.NewBroker()
	for id, status := range map[string]string{"local-123-000002": "completed", "local-123-000003": "error"} {
		dir, _ := taskLogDir(root, id)
		record := standaloneTaskLimit{RequestID: id, Status: status, StartedAt: time.Now().Add(-time.Minute), StoppedAt: time.Now()}
		if err := saveRuntimeJSON(filepath.Join(dir, taskLimitFile), record); err != nil {
			t.Fatal(err)
		}
	}
	const expiredID = "local-123-000005"
	dir, _ := taskLogDir(root, expiredID)
	if err := saveRuntimeJSON(filepath.Join(dir, taskLimitFile), standaloneTaskLimit{
		RequestID: expiredID, Status: "completed", StoppedAt: time.Now().Add(-time.Hour),
		Run: json.RawMessage(`{"prompt":"old work"}`),
	}); err != nil {
		t.Fatal(err)
	}
	pending, err := restoreStandaloneTasks(root, broker, func(standaloneTaskLimit) error {
		t.Error("ordinary terminal task requested timeout diagnosis")
		return nil
	})
	if err != nil || len(pending) != 0 {
		t.Fatalf("restore terminal tasks: pending=%v, err=%v", pending, err)
	}
	for id, status := range map[string]string{"local-123-000002": "completed", "local-123-000003": "error"} {
		if task, ok := broker.Task(id); !ok || task.Status != status {
			t.Fatalf("restored task %s = %+v, present = %t", id, task, ok)
		}
	}
	broker.IngestLog("task status=start request_id=" + expiredID)
	if _, ok := broker.Task(expiredID); ok {
		t.Fatal("expired terminal task resurfaced")
	}
	if stats := broker.Snapshot().Stats; stats.ActiveTasks != 0 {
		t.Fatalf("terminal history is active: %+v", stats)
	}
	broker.IngestLog("task status=start request_id=local-123-000004")
	if stats := broker.Snapshot().Stats; stats.ActiveTasks != 1 {
		t.Fatalf("new task did not count as the only active task: %+v", stats)
	}
}

func TestStandaloneRestartRequeuesWorkspaceFailureWithOriginalDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const requestID = "local-123-000002"
		root := t.TempDir()
		dir, _ := taskLogDir(root, requestID)
		path := filepath.Join(dir, taskLimitFile)
		firstFailure := time.Now().Add(-localruntime.TaskExecutionLimit + time.Minute)
		record := standaloneTaskLimit{
			RequestID: requestID, FirstFailureAt: firstFailure, Source: "prompt",
			Submission: localSubmitSource, Run: json.RawMessage(`{"prompt":"workspace retry"}`),
		}
		if err := saveRuntimeJSON(path, record); err != nil {
			t.Fatal(err)
		}
		broker := web.NewBroker()
		var diagnosed []standaloneTaskLimit
		diagnose := func(got standaloneTaskLimit) error {
			diagnosed = append(diagnosed, got)
			return nil
		}
		pending, err := restoreStandaloneTasks(root, broker, diagnose)
		if err != nil || len(pending) != 1 || len(diagnosed) != 0 {
			t.Fatalf("restore workspace retry: pending=%v, err=%v, diagnosed=%v", pending, err, diagnosed)
		}
		if task, ok := broker.Task(requestID); !ok || task.Status != "pending" {
			t.Fatalf("workspace retry restored as %+v, present=%t", task, ok)
		}
		submissions := 0
		pending[0].run(t.Context(), broker, func(ctx context.Context, run config.Config, source string, force bool) (string, error) {
			submissions++
			retry := ctx.Value(sameTaskRetryKey{}).(sameTaskRetry)
			if retry.requestID != requestID || run.Prompt != "workspace retry" || source != localSubmitSource {
				t.Fatalf("retry changed original submission: %+v, %q, %q", retry, run.Prompt, source)
			}
			return "", errors.New("workspace still unavailable")
		}, diagnose, func(string, ...any) {})
		restored, err := readStandaloneTaskLimit(path)
		if err != nil || submissions == 0 || len(diagnosed) != 1 ||
			!restored.StoppedAt.Equal(firstFailure.Add(localruntime.TaskExecutionLimit)) ||
			restored.Reason != localruntime.TaskFailureTimeout {
			t.Fatalf("workspace retry after expiry: %+v, submissions=%d, diagnosed=%v, err=%v", restored, submissions, diagnosed, err)
		}
	})
}

func TestStandaloneRestartDoesNotQueueAlreadyExpiredWorkspaceRetry(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	const requestID = "local-123-000006"
	dir, _ := taskLogDir(root, requestID)
	path := filepath.Join(dir, taskLimitFile)
	deadline := time.Now().Add(-time.Hour)
	record := standaloneTaskLimit{
		RequestID: requestID, FirstFailureAt: deadline.Add(-localruntime.TaskExecutionLimit),
		Run: json.RawMessage(`{"prompt":"interrupted retry"}`),
	}
	if err := saveRuntimeJSON(path, record); err != nil {
		t.Fatal(err)
	}
	broker := web.NewBroker()
	diagnostics := 0
	pending, err := restoreStandaloneTasks(root, broker, func(expired standaloneTaskLimit) error {
		diagnostics++
		if !expired.StoppedAt.Equal(deadline) || expired.Reason != localruntime.TaskFailureTimeout {
			t.Fatalf("expired retry = %+v", expired)
		}
		return nil
	})
	if err != nil || len(pending) != 0 || diagnostics != 1 {
		t.Fatalf("restore expired retry: pending=%v, diagnoses=%d, err=%v", pending, diagnostics, err)
	}
	broker.IngestLog("task status=start request_id=" + requestID)
	if _, ok := broker.Task(requestID); ok || broker.Snapshot().Stats.ActiveTasks != 0 {
		t.Fatal("expired workspace retry resurfaced as active")
	}
	persisted, err := readStandaloneTaskLimit(path)
	if err != nil || !persisted.StoppedAt.Equal(deadline) || persisted.Reason != localruntime.TaskFailureTimeout {
		t.Fatalf("expired retry was not persisted: %+v, err=%v", persisted, err)
	}
}

func TestTimeoutDiagnosisSurvivesRepeatedCleanup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	claim := localruntime.IssueClaimRecord{
		ID: "retry", FailureChainID: "first",
		TimeoutEvents: diagnostic.Events{{Attempt: 1, Stage: "checks", Operation: "run_checks", Outcome: "started"}},
	}
	for range 2 {
		if err := (diagnosticWorker{root: root}).recordTimeout(claim.TimeoutDiagnosticID(), claim, nil); err != nil {
			t.Fatal(err)
		}
	}
	pending := filepath.Join(root, "pending")
	jobs, err := os.ReadDir(pending)
	if err != nil || len(jobs) != 1 {
		t.Fatalf("pending diagnostics = %v, err = %v", jobs, err)
	}
	data, err := os.ReadFile(filepath.Join(pending, jobs[0].Name()))
	var job diagnosticJob
	if err != nil || json.Unmarshal(data, &job) != nil || len(job.Events) != 2 || job.Events[0].Operation != "run_checks" {
		t.Fatalf("recovered diagnosis did not preserve worker evidence: %+v, err = %v", job.Events, err)
	}
	finished := filepath.Join(root, "finished")
	if err := os.Mkdir(finished, 0700); err != nil {
		t.Fatal(err)
	}
	name := jobs[0].Name()
	if err := os.Rename(filepath.Join(pending, name), filepath.Join(finished, name)); err != nil {
		t.Fatal(err)
	}
	if err := (diagnosticWorker{root: root}).recordTimeout(claim.TimeoutDiagnosticID(), claim, nil); err != nil {
		t.Fatal(err)
	}
	if jobs, err := os.ReadDir(pending); err != nil || len(jobs) != 0 {
		t.Fatalf("finished diagnosis was re-enqueued: %v, err = %v", jobs, err)
	}
}

func TestTaskDeadlineTerminatesRunningProcess(t *testing.T) {
	if os.Getenv("HARNESS_TEST_DEADLINE_CHILD") == "1" {
		fmt.Println("progress")
		time.Sleep(time.Hour)
		return
	}
	t.Parallel()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	testCtx, stop := context.WithTimeout(t.Context(), 10*time.Second)
	defer stop()
	ctx, cancel := context.WithCancelCause(testCtx)
	defer cancel(nil)
	controller := newLocalTaskController()
	h := controller.Register("subprocess", cancel)
	defer controller.Complete("subprocess")
	now := time.Now()
	h.configureLimits(func() time.Time { return now }, time.Time{})
	h.SetRunning(true)
	progress := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := (execx.OSRunner{}).RunStream(ctx, execx.Command{
			Name: binary, Args: []string{"-test.run=^TestTaskDeadlineTerminatesRunningProcess$"},
			Env: append(os.Environ(), "HARNESS_TEST_DEADLINE_CHILD=1"),
		}, func(_ string, line string) {
			if line == "progress" {
				close(progress)
			}
		})
		done <- err
	}()
	select {
	case <-progress:
	case err := <-done:
		t.Fatalf("process exited during start: %v", err)
	case <-testCtx.Done():
		t.Fatal(testCtx.Err())
	}
	if err := h.Pause(); err != nil {
		t.Fatal(err)
	}
	advance := func(d time.Duration) {
		h.mu.Lock()
		defer h.mu.Unlock()
		now = now.Add(d)
		h.updateLimitsLocked()
	}
	advance(5*time.Hour + 59*time.Minute)
	if ctx.Err() != nil {
		t.Fatal("process canceled before deadline")
	}
	advance(time.Minute)
	select {
	case err := <-done:
		if err == nil || !errors.Is(context.Cause(ctx), errTaskExecutionTimeout) {
			t.Fatalf("process error = %v, cancellation cause = %v", err, context.Cause(ctx))
		}
	case <-testCtx.Done():
		t.Fatal("timed-out process did not exit")
	}
}

func TestRestartActivityAPI(t *testing.T) {
	t.Parallel()
	controller := newLocalTaskController()
	broker := web.NewBroker()
	for _, status := range []string{"completed", "error", "failed", "paused", "queued", "start"} {
		broker.IngestLog("task status=" + status + " request_id=history-" + status)
	}
	server := web.NewServer("", broker)
	server.ActiveTasks = controller.ActiveTasks
	handler := server.Handler()
	check := func(want int) {
		t.Helper()
		for _, path := range []string{"/api/status", "/api/state"} {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
			var body struct {
				Stats struct {
					Active *int `json:"active_tasks"`
				} `json:"stats"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != 200 || body.Stats.Active == nil || *body.Stats.Active != want {
				t.Fatalf("%s want active_tasks=%d, got %d %s", path, want, w.Code, w.Body.String())
			}
		}
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	h := controller.Register("worker", cancel)
	now := time.Now()
	h.configureLimits(func() time.Time { return now }, time.Time{})
	check(0)
	h.SetRunning(true)
	h.SetRunning(true)
	check(1)
	second := controller.Register("second", func(error) {})
	second.SetRunning(true)
	check(2)
	second.SetRunning(false)
	check(1)
	controller.Complete("second")
	if err := h.Pause(); err != nil {
		t.Fatal(err)
	}
	check(1)
	h.mu.Lock()
	now = now.Add(localruntime.TaskExecutionLimit)
	h.mu.Unlock()
	h.SetRunning(true)
	if !errors.Is(context.Cause(ctx), errTaskExecutionTimeout) {
		t.Fatal(context.Cause(ctx))
	}
	check(1)
	h.BeginFinalization()
	check(1)
	retry := controller.Register("worker", func(error) {})
	retry.SetRunning(true)
	check(2)
	controller.releaseControls("worker", h)
	check(2)
	h.SetRunning(false)
	check(1)
	controller.Complete("worker")
	check(0)
}

func TestExecutionDeadlineAtWorkspaceYield(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	controller := newLocalTaskController()
	h := controller.Register("worker", cancel)
	defer controller.Complete("worker")
	now := time.Now()
	h.configureLimits(func() time.Time { return now }, time.Time{})
	h.SetRunning(true)
	h.mu.Lock()
	now = now.Add(localruntime.TaskExecutionLimit)
	h.mu.Unlock()
	h.SetRunning(false)
	if !errors.Is(context.Cause(ctx), errTaskExecutionTimeout) {
		t.Fatalf("yield lost execution timeout: %v", context.Cause(ctx))
	}
}

func TestStandaloneRestartLeavesWorkspaceRetryToRepairQueue(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	record := standaloneTaskLimit{RequestID: "repair-" + strings.Repeat("a", 32), Submission: issueRepairSource, FirstFailureAt: time.Now()}
	dir, ok := taskLogDir(root, record.RequestID)
	if !ok {
		t.Fatal("invalid repair request ID")
	}
	if err := saveRuntimeJSON(filepath.Join(dir, taskLimitFile), record); err != nil {
		t.Fatal(err)
	}
	pending, err := restoreStandaloneTasks(root, web.NewBroker(), nil)
	if err != nil || len(pending) != 0 {
		t.Fatalf("standalone repair replay: %v, %v", pending, err)
	}
}

func TestStandaloneOutcomeBlocksDrainUntilSaved(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		drain := &restart.Drain{}
		drain.Set(true)
		path := filepath.Join(t.TempDir(), taskLimitFile)
		if err := os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		receipt := standaloneTaskLimit{RequestID: "task", Status: "completed", StoppedAt: time.Now(), PRURL: "https://github.com/example/repo/pull/1"}
		go saveStandaloneOutcome(t.Context(), drain, path, receipt, t.Logf)
		synctest.Wait()
		if status := drain.Status(); status.Safe || status.Blockers["standalone_task_receipt"] != 1 {
			t.Fatalf("failed save: %+v", status)
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		got, err := readStandaloneTaskLimit(path)
		if err != nil || got.PRURL != receipt.PRURL || got.Status != receipt.Status || !got.StoppedAt.Equal(receipt.StoppedAt) || !drain.Status().Safe {
			t.Fatalf("receipt after retry: %+v, %v, %+v", got, err, drain.Status())
		}
	})
}
