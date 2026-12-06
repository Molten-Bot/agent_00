package main

import (
	"errors"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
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

func (h *localTaskHandle) recordRetryFailure() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.limits != nil && h.limits.failureDeadline.IsZero() {
		h.limits.failureDeadline = h.limits.now().Add(localruntime.TaskExecutionLimit)
		h.updateLimitsLocked()
	}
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
	if h.running && !h.paused {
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
