package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/restart"
	"github.com/Molten-Bot/agent_00/internal/web"
)

var (
	errTaskExecutionTimeout = errors.New(localruntime.TaskExecutionTimeout)
	errTaskFailureTimeout   = errors.New(localruntime.TaskFailureTimeout)
)

func taskTimedOut(err error) bool {
	return errors.Is(err, errTaskExecutionTimeout) || errors.Is(err, errTaskFailureTimeout)
}

// Govern the attempt independently of task logs and the step watchdog. The
// retry clock also runs during admission and backoff.
type taskLimits struct {
	now             func() time.Time
	timer           *time.Timer
	runningSince    time.Time
	executed        time.Duration
	failureDeadline time.Time
}

func (h *localTaskHandle) configureLimits(now func() time.Time, failureDeadline time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limits = &taskLimits{now: now, failureDeadline: failureDeadline}
	h.updateLimitsLocked()
}

func (h *localTaskHandle) setFailureDeadline(deadline time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limits.failureDeadline = deadline
	h.updateLimitsLocked()
}

func (h *localTaskHandle) updateLimitsLocked() {
	l := h.limits
	if l == nil {
		return
	}
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if h.finalizing || h.stopped {
		return
	}
	now := l.now()
	if !l.runningSince.IsZero() {
		l.executed += now.Sub(l.runningSince)
		l.runningSince = time.Time{}
	}
	var deadline time.Time
	cause := errTaskFailureTimeout
	// Pause requests take effect at the next runnable wait. Until then the
	// worker may still be executing, including inside an agent subprocess.
	// A pause or workspace yield can win the lock ahead of an expired
	// timer. Enforce the elapsed budget even if execution is now suspended.
	if l.executed >= localruntime.TaskExecutionLimit || (h.running && h.pauseWaiters == 0) {
		l.runningSince = now
		deadline = now.Add(localruntime.TaskExecutionLimit - l.executed)
		cause = errTaskExecutionTimeout
	}
	if !l.failureDeadline.IsZero() && (deadline.IsZero() || !l.failureDeadline.After(deadline)) {
		deadline, cause = l.failureDeadline, errTaskFailureTimeout
	}
	if deadline.IsZero() {
		return
	}
	delay := deadline.Sub(now)
	if delay <= 0 {
		h.cancel(cause)
		return
	}
	l.timer = time.AfterFunc(delay, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.updateLimitsLocked()
	})
}

const taskLimitFile = "task-limit.json"

// Standalone tasks keep their deadline and timeout receipt alongside task logs.
// Issue tasks keep the same information in the issue claim journal.
type standaloneTaskLimit struct {
	RequestID      string
	FirstFailureAt time.Time         `json:",omitzero"`
	AttemptStarted bool              `json:",omitempty"`
	StartedAt      time.Time         `json:",omitzero"`
	StoppedAt      time.Time         `json:",omitzero"`
	Status         string            `json:",omitempty"`
	Reason         string            `json:",omitempty"`
	PRURL          string            `json:",omitempty"`
	Source         string            `json:",omitempty"`
	Submission     string            `json:",omitempty"`
	Run            json.RawMessage   `json:",omitempty"`
	TimeoutEvents  diagnostic.Events `json:",omitempty"`
}

func saveStandaloneOutcome(ctx context.Context, drain *restart.Drain, path string, receipt standaloneTaskLimit, logf func(string, ...any)) {
	err := saveRuntimeJSON(path, receipt)
	if err == nil {
		return
	}
	// Keep task controls until the terminal receipt replaces any pending retry.
	saved := drain.Continue("standalone_task_receipt")
	logf("task_limit status=warn action=save_outcome request_id=%s err=%q", receipt.RequestID, err)
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
			if saveRuntimeJSON(path, receipt) == nil {
				saved()
				return
			}
		}
	}
}

func (r standaloneTaskLimit) restore(broker *web.Broker) {
	if !r.StoppedAt.IsZero() {
		status := r.Status
		if status == "" {
			// Timeout receipts from earlier builds did not include a status.
			status = "stopped"
		}
		if !broker.RestoreTaskOutcome(r.RequestID, status, r.PRURL, r.Reason, r.StartedAt, r.StoppedAt) {
			return
		}
	}
	if len(r.Run) != 0 {
		broker.RecordTaskRunConfigWithSource(r.RequestID, r.Run, r.Source)
	}
	if r.StoppedAt.IsZero() {
		broker.IngestLog(fmt.Sprintf("task status=queued request_id=%s", r.RequestID))
	}
}

func (r standaloneTaskLimit) timedOut() bool {
	return r.Reason == localruntime.TaskExecutionTimeout || r.Reason == localruntime.TaskFailureTimeout
}

func (r standaloneTaskLimit) failureDeadline() time.Time {
	if r.FirstFailureAt.IsZero() || !r.StoppedAt.IsZero() {
		return time.Time{}
	}
	return r.FirstFailureAt.Add(localruntime.TaskExecutionLimit)
}

func readStandaloneTaskLimit(path string) (standaloneTaskLimit, error) {
	var record standaloneTaskLimit
	data, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(data, &record)
	}
	return record, err
}

func removeStandaloneTaskLimit(path string) error {
	if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

type standaloneTaskRecovery struct {
	drain  *restart.Drain
	path   string
	record standaloneTaskLimit
}

func restoreStandaloneTasks(root string, broker *web.Broker, diagnose func(standaloneTaskLimit) error) ([]standaloneTaskRecovery, error) {
	var pending []standaloneTaskRecovery
	var problems []error
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			problems = append(problems, err)
			return nil
		}
		if !entry.Type().IsRegular() || entry.Name() != taskLimitFile {
			return nil
		}
		record, err := readStandaloneTaskLimit(path)
		if err != nil {
			problems = append(problems, fmt.Errorf("read task limit: %w", err))
			return nil
		}
		// Repair reconciliation owns replay. Its worker reads this deadline on admission.
		if record.Submission == issueRepairSource {
			return nil
		}
		dir, ok := taskLogDir(root, record.RequestID)
		if !ok || filepath.Join(dir, taskLimitFile) != path {
			return nil
		}
		if !record.StoppedAt.IsZero() {
			record.restore(broker)
			if record.timedOut() {
				problems = append(problems, diagnose(record))
			}
		} else if deadline := record.failureDeadline(); !deadline.IsZero() {
			recovery := standaloneTaskRecovery{path: path, record: record}
			if !time.Now().Before(deadline) {
				record, err = recovery.expire()
				if err == nil {
					record.restore(broker)
					problems = append(problems, diagnose(record))
					return nil
				}
				problems = append(problems, fmt.Errorf("save expired task: %w", err))
			} else {
				record.restore(broker)
			}
			pending = append(pending, recovery)
		}
		return nil
	})
	return pending, errors.Join(append(problems, err)...)
}

func (r standaloneTaskRecovery) expire() (standaloneTaskLimit, error) {
	record := r.record
	record.StoppedAt = record.failureDeadline()
	record.Status, record.Reason = "stopped", localruntime.TaskFailureTimeout
	return record, saveRuntimeJSON(r.path, record)
}

// Retry interrupted admissions with the original request ID and failure
// deadline. A legacy receipt without a run config can still expire on schedule.
func (r standaloneTaskRecovery) run(ctx context.Context, broker *web.Broker, enqueue func(context.Context, config.Config, string, bool) (string, error), diagnose func(standaloneTaskLimit) error, logf func(string, ...any)) {
	record := r.record
	var run config.Config
	// Resume only from a workspace retry receipt that was still queued. An
	// interrupted worker may have published changes before it exited.
	hasRun := !record.AttemptStarted && len(record.Run) != 0 && json.Unmarshal(record.Run, &run) == nil
	retryCtx := context.WithValue(ctx, sameTaskRetryKey{}, sameTaskRetry{requestID: record.RequestID, resumeWorkspace: true})
	retryCtx = context.WithValue(retryCtx, workflowInputSubmission{}, workflowInputSubmission{source: record.Source})
	deadline := record.failureDeadline()
	for ctx.Err() == nil {
		done := r.drain.Begin("workspace_recovery")
		if done == nil {
			if r.drain.Wait(ctx) != nil {
				return
			}
			continue
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			expired, err := r.expire()
			if err != nil {
				logf("task_limit status=warn action=save_timeout request_id=%s err=%q", record.RequestID, err)
			} else {
				expired.restore(broker)
				if err := diagnose(expired); err != nil {
					logf("diagnostic status=error operation=enqueue_timeout")
				}
				done()
				return
			}
			remaining = 30 * time.Second
		} else if hasRun {
			admitCtx, cancel := context.WithDeadline(retryCtx, deadline)
			_, err := enqueue(admitCtx, run, record.Submission, true)
			cancel()
			if err == nil {
				done()
				return
			}
			logf("task_limit status=warn action=resume request_id=%s err=%q", record.RequestID, err)
			remaining = max(0, time.Until(deadline))
		}
		done()
		timer := time.NewTimer(min(remaining, 30*time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func taskTimeoutLog(requestID, prURL, reason string) string {
	return fmt.Sprintf("task status=stopped request_id=%s pr_url=%s err=%q", requestID, prURL, reason)
}
