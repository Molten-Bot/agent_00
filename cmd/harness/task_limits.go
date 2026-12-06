package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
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
	if h.running {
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
	FirstFailureAt time.Time `json:",omitzero"`
	StoppedAt      time.Time `json:",omitzero"`
	Reason         string    `json:",omitempty"`
	PRURL          string    `json:",omitempty"`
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

func restoreStandaloneTaskTimeouts(root string, broker *web.Broker, diagnose func(string) error) error {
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
		if record.RequestID != "" && !record.StoppedAt.IsZero() {
			broker.IngestLog(taskTimeoutLog(record.RequestID, record.PRURL, record.Reason))
			problems = append(problems, diagnose(record.RequestID))
		}
		return nil
	})
	return errors.Join(append(problems, err)...)
}

func taskTimeoutLog(requestID, prURL, reason string) string {
	return fmt.Sprintf("task status=stopped request_id=%s pr_url=%s err=%q", requestID, prURL, reason)
}
