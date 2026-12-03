package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

func TestIssueWorkspaceAdmissionRejectsSymlinkAndRecovers(t *testing.T) {
	t.Parallel()
	store, record := lifecycleRecord(t)
	root := filepath.Join(filepath.Dir(store.Root), "issue-workspaces")
	target := t.TempDir()
	if err := os.Symlink(target, root); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	work, _, err := prepareIssueExecution(store, record.Run, localruntime.IssueRecoveryConfig{})
	if err != nil || work == nil {
		t.Fatalf("prepare issue: %v, %v", work, err)
	}
	defer work.lock.Close()
	history, err := localruntime.OpenTaskDiskHistory("")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ctx = context.WithValue(ctx, issueExecutionContextKey{}, work)
	disk := localTaskDiskRequest(ctx, history, "repo")
	var line string
	logIssueWorkspaceStorage(root, disk.ExistingDir, record.RequestID, func(format string, args ...any) {
		line = fmt.Sprintf(format, args...)
	})
	if !strings.Contains(line, "workspace_storage status=error") || !strings.Contains(line, root+" is a symlink") {
		t.Fatalf("storage diagnosis = %s", line)
	}
	prepares := 0
	disk.Workspace.MkdirAll = func(path string, mode os.FileMode) error {
		prepares++
		return os.MkdirAll(path, mode)
	}
	scheduler := localruntime.NewAdaptiveScheduler(localruntime.SchedulerConfig{MaxParallel: 1}, t.Logf,
		localruntime.WithSchedulerDiskSpace(func(string) (string, uint64, uint64, error) {
			return "disk", 2 * workspace.MinimumFreeBytes, 2 * workspace.MinimumFreeBytes, nil
		}))
	acquire := func(force bool) error {
		t.Helper()
		got, release, err := scheduler.AcquireWorkspace(ctx, record.RequestID, disk, force)
		if release != nil {
			defer release()
			if got != root {
				t.Fatalf("admitted root = %q, want %q", got, root)
			}
		}
		return err
	}
	for _, force := range []bool{false, true} {
		err = acquire(force)
		if !errors.Is(err, workspace.ErrUnsuitableStorage) || !strings.Contains(err.Error(), root+" is a symlink") || prepares != 0 {
			t.Fatalf("force=%t: admission error = %v, root preparations = %d", force, err, prepares)
		}
	}
	if err := work.finish(ctx, "error", app.Result{ExitCode: app.ExitPreflight, Err: fmt.Errorf("task acquire: %w", err)}, nil); err != nil {
		t.Fatal(err)
	}
	blocked, err := store.Load(record.ID)
	if err != nil || blocked.State != "blocked" || blocked.Incident != localruntime.IssueIncidentWorkspaceStorage ||
		blocked.AgentAttempts != record.AgentAttempts || !blocked.NextAttemptAt.IsZero() {
		t.Fatalf("storage hold = %+v, error = %v", blocked, err)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(root, 0700); err != nil {
		t.Fatal(err)
	}
	if err := acquire(false); err != nil {
		t.Fatalf("admission after installing a real directory: %v", err)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("symlink target changed during admission and recovery: entries=%v, err=%v", entries, err)
	}
}

func TestWorkspaceAdmissionPausesDraftVerificationWatchdog(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	const timeout = 50 * time.Millisecond
	watchdog := localruntime.NewStepWatchdog(timeout, cancel)
	defer watchdog.Close()
	h := app.Harness{
		AcquireWorkspace: func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(2 * timeout):
				return nil
			}
		},
	}
	pauseWatchdogDuringTaskWaits(&h, watchdog)
	watchdog.Advance("pr_verification")
	if err := h.AcquireWorkspace(ctx); err != nil {
		t.Fatalf("draft verification timed out in admission: %v", err)
	}
	select {
	case <-ctx.Done():
		var timeoutErr *localruntime.StepTimeoutError
		if !errors.As(context.Cause(ctx), &timeoutErr) || timeoutErr.Step != "pr_verification" {
			t.Fatalf("unexpected watchdog error: %v", context.Cause(ctx))
		}
	case <-time.After(time.Second):
		t.Fatal("draft verification watchdog did not resume")
	}
}

func TestDraftPollWaitsForOperatorWithoutTimingOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		watchdog := localruntime.NewStepWatchdog(time.Second, cancel)
		defer watchdog.Close()
		handle := &localTaskHandle{running: true, cancel: cancel}
		h := app.Harness{WaitForGitHubPoll: handle.WaitUntilRunnable}
		pauseWatchdogDuringTaskWaits(&h, watchdog)
		watchdog.Advance("pr_verification")
		if err := handle.Pause(); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- h.WaitForGitHubPoll(ctx) }()
		synctest.Wait()
		time.Sleep(2 * time.Second)
		select {
		case err := <-done:
			t.Fatalf("draft poll returned while paused: %v", err)
		default:
		}
		if err := handle.Run(); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		<-ctx.Done()
		var timeoutErr *localruntime.StepTimeoutError
		if !errors.As(context.Cause(ctx), &timeoutErr) || timeoutErr.Step != "pr_verification" {
			t.Fatalf("draft verification watchdog did not resume: %v", context.Cause(ctx))
		}
	})
}

func TestTaskWorkspaceLeaseCreditsCheckoutGrowthOnReadmission(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dir := filepath.Join(root, "retained")
	history, err := localruntime.OpenTaskDiskHistory("")
	if err != nil {
		t.Fatal(err)
	}
	const estimate = workspace.MinimumFreeBytes + 4096
	if err := history.Record("repo", estimate); err != nil {
		t.Fatal(err)
	}
	disk := localruntime.TaskDiskRequest{
		Workspace: workspace.Manager{Root: root}, ExistingDir: dir,
	}
	disk.RequiredBytes = localTaskDiskRequirement(history, "repo", disk)
	free := uint64(estimate)
	logf := func(string, ...any) {}
	scheduler := localruntime.NewAdaptiveScheduler(localruntime.SchedulerConfig{MaxParallel: 1}, logf,
		localruntime.WithSchedulerDiskSpace(func(string) (string, uint64, uint64, error) {
			return "disk", free, 4 * workspace.MinimumFreeBytes, nil
		}))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, release, err := scheduler.AcquireWorkspace(ctx, "retained-task", disk, false)
	if err != nil {
		t.Fatal(err)
	}
	lease := taskWorkspaceLease{
		scheduler: scheduler, requestID: "retained-task", disk: disk,
		history: history, diskKey: "repo", handle: &localTaskHandle{running: true}, logf: logf, release: release,
	}
	defer lease.suspend()
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture"), make([]byte, 64*1024), 0600); err != nil {
		t.Fatal(err)
	}
	lease.suspend()
	free = workspace.MinimumFreeBytes
	if err := lease.acquire(ctx); err != nil {
		t.Fatalf("retained workspace could not readmit after checkout growth: %v", err)
	}
}

func TestTaskWorkspaceLeaseReleasesAndReadmitsAfterRemoteWait(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	store, record := lifecycleRecord(t)
	issue := issueExecution{store: store, record: record, policy: (localruntime.IssueRecoveryConfig{}).Defaults()}
	h := app.Harness{}
	ctx, finish := issue.configure(ctx, &h)
	defer finish()
	h.OnStep("review")
	broker := web.NewBroker()
	assertState := func(state, status string) {
		t.Helper()
		claim, err := store.Load(record.ID)
		if err != nil {
			t.Fatal(err)
		}
		if claim.State != state || claim.Step != "review" {
			t.Fatalf("claim state/step = %q/%q, want %q/review", claim.State, claim.Step, state)
		}
		task, ok := broker.Task(record.RequestID)
		if !ok || task.Status != status || task.ExecutionState != state {
			t.Fatalf("broker task found = %v, status/state = %q/%q, want %q/%q", ok, task.Status, task.ExecutionState, status, state)
		}
	}

	const unit = workspace.MinimumFreeBytes
	var free atomic.Uint64
	free.Store(unit)
	logs := make(chan string, 16)
	logf := func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		broker.IngestLog(line)
		logs <- line
	}
	scheduler := localruntime.NewAdaptiveScheduler(localruntime.SchedulerConfig{MaxParallel: 1}, logf,
		localruntime.WithSchedulerDiskSpace(func(string) (string, uint64, uint64, error) {
			return "disk", free.Load(), 4 * unit, nil
		}))
	disk := localruntime.TaskDiskRequest{Workspace: workspace.Manager{Root: t.TempDir()}}
	_, release, err := scheduler.AcquireWorkspace(ctx, record.RequestID, disk, false)
	if err != nil {
		t.Fatalf("initial admission: %v (context cause: %v)", err, context.Cause(ctx))
	}
	lease := taskWorkspaceLease{
		scheduler: scheduler, requestID: record.RequestID, disk: disk,
		handle: &localTaskHandle{running: true}, logf: logf, release: release, onState: h.OnTaskState,
	}
	lease.disk.Review = true
	lease.reportState("running")
	lease.pollGitHub()
	assertState("polling_github", "running")
	if controls := lease.handle.Controls(); controls != (web.TaskControls{Pause: true, Stop: true}) {
		t.Fatalf("controls while polling GitHub = %+v", controls)
	}
	if err := lease.handle.ForceRun(); err == nil {
		t.Fatal("force start accepted while polling GitHub")
	}
	if lease.release != nil {
		t.Fatal("GitHub polling kept its workspace reservation")
	}
	lease.yield("waiting_for_codex_session")
	assertState("waiting_for_codex_session", "pending")

	_, releaseOther, err := scheduler.AcquireWorkspace(ctx, "other-task", disk, false)
	if err != nil {
		t.Fatalf("scheduler could not use released reservation: %v", err)
	}
	free.Store(0)
	releaseOther()

	done := make(chan error, 1)
	go func() { done <- lease.acquire(ctx) }()
	for {
		select {
		case line := <-logs:
			if !strings.Contains(line, "request_id="+record.RequestID) || !strings.Contains(line, "reason=disk_space") {
				continue
			}
			assertState("queued", "pending")
			free.Store(unit)
			scheduler.RecheckQueue()
		case err := <-done:
			defer lease.suspend()
			if err != nil {
				t.Fatal(err)
			}
			if free.Load() != unit || lease.release == nil {
				t.Fatal("retained task resumed without passing disk admission")
			}
			assertState("running", "running")
			return
		case <-ctx.Done():
			t.Fatal("retained task did not resume")
		}
	}
}
