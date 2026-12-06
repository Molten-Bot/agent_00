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
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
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

		time.Sleep(time.Hour)
		broker := web.NewBroker()
		diagnostics := diagnosticWorker{root: filepath.Join(t.TempDir(), "diagnostics")}
		for range 2 {
			if err := restoreStandaloneTaskTimeouts(root, broker, func(id string) error {
				return diagnostics.recordTimeout("timeout/task/"+id, localruntime.IssueClaimRecord{}, nil)
			}); err != nil {
				t.Fatal(err)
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

func TestTimeoutDiagnosisSurvivesRepeatedCleanup(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	claim := localruntime.IssueClaimRecord{ID: "retry", FailureChainID: "first"}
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
