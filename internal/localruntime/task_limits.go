package localruntime

import "time"

const TaskExecutionLimit = 6 * time.Hour

const (
	TaskExecutionTimeout = "task exceeded six hours of execution"
	TaskFailureTimeout   = "task exceeded six hours of unresolved failures"
)

// RecordTaskFailure starts the retry window once per automatic retry chain.
func (r *IssueClaimRecord) RecordTaskFailure(at time.Time) {
	if r.FirstFailureAt.IsZero() {
		r.FirstFailureAt = at
		r.FailureChainID = r.ID
	}
}

func (r IssueClaimRecord) TaskFailureDeadline() time.Time {
	if r.FirstFailureAt.IsZero() || r.TimeoutReason != "" || r.Fulfilled() || r.PRAlreadyMerged ||
		r.Outcome == "completed" || r.Outcome == "no_changes" || r.Outcome == "stopped" || r.State == "blocked" {
		return time.Time{}
	}
	return r.FirstFailureAt.Add(TaskExecutionLimit)
}

func (r *IssueClaimRecord) RecordTaskTimeout(reason string, at time.Time) {
	r.TimeoutReason = reason
	r.State, r.Outcome, r.Control = "blocked", "stopped", ""
	r.Error = reason
	r.StoppedAt = at
	r.NextAttemptAt = time.Time{}
	r.UnlockPending = r.LabelAdded
}

func (r IssueClaimRecord) TimeoutDiagnosticID() string {
	id := r.FailureChainID
	if id == "" {
		id = r.ID
	}
	return "timeout/issue/" + id
}
