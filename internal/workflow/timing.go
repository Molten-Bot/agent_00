package workflow

import (
	"crypto/rand"
	"time"

	"github.com/Molten-Bot/agent_00/internal/tasktiming"
)

func (r Run) timingAttempt() string {
	if r.Outcome != nil && r.Outcome.TimingAttempt != "" {
		return r.Outcome.TimingAttempt
	}
	return r.ID
}

func (r Run) waitStage() tasktiming.Stage {
	if terminal(r.Status) {
		return ""
	}
	if r.MergeRequested || (r.AppMerge != nil && r.AppMerge.PendingVerification) {
		return tasktiming.MergeWait
	}
	if r.Status != "waiting" && r.Status != awaitingReview && r.Status != OutcomeChecksPending {
		return ""
	}
	if r.Status == OutcomeChecksPending {
		if r.TimingChecksResumed {
			// The retry is active while its predecessor's outcome is still in the journal.
			return ""
		}
		if r.TimingWait != nil && r.TimingWait.Stage == tasktiming.GitHub && r.TimingWait.Attempt == r.timingAttempt() {
			// Older journals can already have a GitHub quota wait for this attempt.
			return tasktiming.GitHub
		}
		// PR inspection can hit quota while the worker is resuming checks.
		// Keep the CI wait open so acceptance can close it at the queue boundary.
		return tasktiming.Checks
	}
	if !r.GitHubRetryAt.IsZero() {
		return tasktiming.GitHub
	}
	switch r.Reason {
	case "Waiting for successful checks", "Waiting for the trusted review policy check on the current pull request head":
		return tasktiming.Checks
	case "Waiting for pull request to leave draft", "Waiting for requested changes", "Waiting for unresolved review threads",
		"Waiting for human approval", "Waiting for pull request head commit":
		return tasktiming.GitHub
	default:
		return tasktiming.WorkflowWait
	}
}

// Keep the wait's start in the workflow journal across polls and restarts.
func (e *Engine) updateTimingWait(r *Run, waitEnd time.Time) (closed, opened *tasktiming.Span) {
	if e.TimingLog == nil || r.RequestID == "" {
		return nil, nil
	}
	stage := r.waitStage()
	prior := r.TimingWait
	if prior != nil && r.RetryOf != "" && r.Status == "running" && r.Outcome == nil {
		// A poll can see the retry before the worker provides its acceptance time.
		return nil, nil
	}
	if prior != nil && prior.Stage == stage && prior.Attempt == r.timingAttempt() && waitEnd.IsZero() {
		return nil, nil
	}
	if prior != nil {
		end := r.UpdatedAt
		if !waitEnd.IsZero() {
			end = waitEnd
		}
		if acceptedAt := r.timingWaitAcceptedAt(r.Outcome); !acceptedAt.IsZero() &&
			(r.Status != "merged" || acceptedAt.Before(end)) {
			end = acceptedAt
		}
		span := prior.End(end)
		closed = &span
		r.TimingWait = nil
	}
	if stage != "" {
		var span tasktiming.Span
		if stage == tasktiming.Checks && prior == nil && r.Status == OutcomeChecksPending && r.Outcome != nil {
			span = r.pendingChecksWait(r.UpdatedAt)
		} else {
			span = tasktiming.Start(r.timingAttempt(), "wait-"+rand.Text(), stage, r.UpdatedAt)
		}
		r.TimingWait, opened = &span, &span
	}
	return closed, opened
}

func (r Run) timingWaitAcceptedAt(outcome *Outcome) time.Time {
	if r.TimingWait != nil && outcome != nil && outcome.TimingAttempt != "" && outcome.TimingAttempt != r.TimingWait.Attempt {
		return outcome.TimingAcceptedAt
	}
	return time.Time{}
}

// AcceptTimingAttempt ends a coordinator wait when the same task resumes.
// The new worker records its own queue and work spans.
func (e *Engine) AcceptTimingAttempt(id, requestID, attempt string, acceptedAt time.Time) error {
	if e.TimingLog == nil || id == "" || requestID == "" || attempt == "" || acceptedAt.IsZero() {
		return nil
	}
	return e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil {
			return errJournalUnchanged
		}
		waiting := r
		if r.RetryOf != "" && r.RequestID == "" {
			waiting = s.run(r.RetryOf)
		}
		if waiting == nil || waiting.Workflow.ID != r.Workflow.ID || waiting.RequestID != requestID ||
			!waiting.resumeTimingWait(e.TimingLog, attempt, acceptedAt) {
			return errJournalUnchanged
		}
		return nil
	})
}

func (r Run) pendingChecksWait(observedAt time.Time) tasktiming.Span {
	handoff := r.Outcome.CompletedAt
	// Replay after a failed journal write must close the same span, even
	// when a tick supplies a start time for a legacy outcome.
	id := "checks-wait-" + handoff.UTC().Format(time.RFC3339Nano)
	if handoff.IsZero() {
		// Older outcomes have no worker handoff timestamp.
		handoff = observedAt
	}
	return tasktiming.Start(r.timingAttempt(), id, tasktiming.Checks, handoff)
}

func (r *Run) resumeTimingWait(logf tasktiming.Logf, attempt string, acceptedAt time.Time) bool {
	if logf == nil || r.RequestID == "" || attempt == "" || acceptedAt.IsZero() {
		return false
	}
	if r.Status == "merged" {
		return false
	}
	if r.ObservedMerge != nil && (r.ObservedMerge.MergedAt.IsZero() || !acceptedAt.Before(r.ObservedMerge.MergedAt)) {
		// The coordinator owns the wait finish once it checkpoints an operator merge.
		return false
	}
	checksPending := r.Outcome != nil && r.Outcome.Status == OutcomeChecksPending && r.timingAttempt() != attempt
	if r.TimingWait == nil && checksPending && !r.TimingChecksResumed {
		// Acceptance can beat the first tick, leaving legacy outcomes without a known start.
		wait := r.pendingChecksWait(time.Time{})
		r.TimingWait = &wait
	}
	if r.TimingWait == nil || r.TimingWait.Attempt == attempt {
		return false
	}
	if checksPending && r.Outcome.CompletedAt.IsZero() && r.TimingWait.Stage == tasktiming.Checks &&
		r.TimingWait.StartedAt != nil && acceptedAt.Before(*r.TimingWait.StartedAt) {
		// A tick observed this legacy wait after the worker captured acceptance.
		// Keep the span ID so its finish replaces the observation in history.
		r.TimingWait.StartedAt = nil
	}
	r.closeTimingWait(logf, acceptedAt)
	if checksPending {
		r.TimingChecksResumed = true
	}
	return true
}

func (r *Run) closeTimingWait(logf tasktiming.Logf, end time.Time) {
	if r.TimingWait != nil {
		// A saved transition can clear or retire the wait. Persist the finish
		// first so replay after a failed journal write can fold it by span ID.
		r.TimingWait.End(end).Write(logf, r.RequestID)
		r.TimingWait = nil
	}
}

func (e *Engine) writeTimingWait(requestID string, closed, opened *tasktiming.Span) {
	if closed != nil {
		closed.Write(e.TimingLog, requestID)
	}
	if opened != nil {
		opened.Write(e.TimingLog, requestID)
	}
}
