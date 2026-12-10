package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

type issueExecutionContextKey struct{}

type issueExecution struct {
	store    *localruntime.IssueClaimStore
	record   localruntime.IssueClaimRecord
	lock     *os.File
	policy   localruntime.IssueRecoveryConfig
	cooldown *githubutil.Cooldown
	wake     func()
}

func checkLocalIssueOwnership(ctx context.Context, run config.Config, requestID string, task *localTaskHandle, verify func(context.Context, config.Config) error, logf func(string, ...any)) localTaskOutcome {
	if verify == nil {
		return localTaskOutcome{}
	}
	// Ownership verification is active work after admission.
	logf("task request_id=%s task_state=running", requestID)
	err := verify(ctx, run)
	if err == nil {
		return localTaskOutcome{}
	}
	result := app.Result{ExitCode: app.ExitPreflight, Err: err}
	if task.IsStopped() {
		logf("task status=stopped request_id=%s err=%q", requestID, errTaskStoppedByOperator)
		return localTaskOutcome{State: "stopped", Result: result}
	}
	if ctx.Err() == nil && errors.Is(err, app.ErrChecksUnavailable) {
		logf("task status=queued request_id=%s action=wait_for_github_checks", requestID)
		return localTaskOutcome{State: localruntime.IssueChecksPending, Result: result}
	}
	if !taskTimedOut(context.Cause(ctx)) {
		logf("task status=error request_id=%s err=%q", requestID, err)
	}
	return localTaskOutcome{State: "error", Result: result}
}

func prepareIssueExecution(store *localruntime.IssueClaimStore, run config.Config, policy localruntime.IssueRecoveryConfig) (*issueExecution, string, error) {
	return prepareIssueExecutionWithLock(store, run, policy, store.TryLock)
}

func prepareIssueExecutionWithLock(store *localruntime.IssueClaimStore, run config.Config, policy localruntime.IssueRecoveryConfig, tryLock func(string) (*os.File, error)) (*issueExecution, string, error) {
	if run.GitHubIssue == nil || run.GitHubIssue.Claim == nil {
		return nil, "", nil
	}
	record, err := store.Load(run.GitHubIssue.Claim.ID)
	if err != nil {
		return nil, "", err
	}
	if record.Version != 2 {
		return nil, "", nil
	}
	if err := store.CheckOwner(record.InstanceID); err != nil {
		return nil, "", err
	}
	if record.RequestID == "" {
		return nil, "", fmt.Errorf("issue dispatch intent has no request ID")
	}
	lock, err := tryLock(localruntime.IssueExecutionKey(run.GitHubIssue))
	if err != nil {
		return nil, "", err
	}
	if lock == nil {
		return nil, record.RequestID, nil
	}
	prepared := false
	defer func() {
		if !prepared {
			localruntime.ReleaseUnhandedIssueLock(lock)
		}
	}()
	// The previous worker may have recorded its outcome before releasing the lock.
	record, err = store.Load(record.ID)
	if err != nil {
		return nil, "", err
	}
	if record.PRMerged() {
		return nil, record.RequestID, nil
	}
	if record.Control != "" {
		return nil, "", fmt.Errorf("issue is %s; explicit resume required", record.Control)
	}
	if record.Outcome != "" && (record.Outcome != localruntime.IssueChecksPending || time.Now().Before(record.NextAttemptAt)) {
		return nil, record.RequestID, nil
	}
	// A partial clone can have a .git directory and a configured origin.
	// Preserve it as evidence and give the next attempt a fresh directory.
	if record.WorkspaceDir == "" || !record.CheckoutComplete {
		record.WorkspaceDir = filepath.Join(filepath.Dir(store.Root), "issue-workspaces", record.ID)
		record.CheckoutComplete = false
		record.PublicationReady = false
	}
	record.State = "queued"
	if record.Run.Workflow == nil {
		record.Run.Workflow = run.Workflow
	}
	record.Error = ""
	record.NextAttemptAt = time.Time{}
	if err := store.BeginExecution(record); err != nil {
		if errors.Is(err, localruntime.ErrIssuePRMerged) {
			return nil, record.RequestID, nil
		}
		return nil, "", err
	}
	prepared = true
	return &issueExecution{store: store, record: record, lock: lock, policy: policy.Defaults()}, "", nil
}

func persistIssueControl(store *localruntime.IssueClaimStore, requestID, control string) error {
	records, err := store.List()
	if err != nil {
		return err
	}
	record := latestClaimForTask(records, requestID)
	if record.Version == 2 {
		return store.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
			if r.Control == "stopped" && control != "stopped" {
				return errTaskStoppedByOperator
			}
			r.Control = control
			return nil
		})
	}
	return nil
}

func latestClaimForTask(records []localruntime.IssueClaimRecord, requestID string) localruntime.IssueClaimRecord {
	var latest localruntime.IssueClaimRecord
	for _, record := range records {
		if record.RequestID == requestID && (latest.ID == "" ||
			record.Run.GitHubIssue.Claim.Attempt > latest.Run.GitHubIssue.Claim.Attempt) {
			latest = record
		}
	}
	return latest
}

func retainMergedIssueLogs(record localruntime.IssueClaimRecord) bool {
	return record.Outcome == "merged" && (record.PRVerification != "" || record.FailureDetail() != "")
}

func (e *issueExecution) finish(ctx context.Context, state string, result app.Result, waitForStorage func() bool) error {
	return e.finishWithClaimUpdate(ctx, state, result, waitForStorage, e.store.Update)
}

func (e *issueExecution) finishWithClaimUpdate(ctx context.Context, state string, result app.Result, waitForStorage func() bool, updateClaim func(string, func(*localruntime.IssueClaimRecord) error) error) error {
	defer e.lock.Close()
	if state == "" {
		state = "interrupted"
	}
	if result.NoChanges && !resultHasPR(result) && state != "stopped" {
		state = "no_changes"
	}
	if ctx.Err() != nil && state != "stopped" && state != "completed" && state != "no_changes" {
		state = "interrupted"
	}
	stoppedAt := time.Now().UTC()
	var journalErr error
	holdPersisted := false
	update := func(record *localruntime.IssueClaimRecord) error {
		if record.PRMerged() {
			if result.Err != nil {
				record.RunError = result.Err.Error()
			}
			// The workflow can publish its merge receipt before this worker
			// saves the draft verification that authorized delivery.
			if record.State == localruntime.IssueStateMergedUnverified && state == "completed" &&
				result.PRVerificationPassed && result.PRURL != "" && strings.EqualFold(record.PRURL, result.PRURL) {
				record.State = localruntime.IssueStateMerged
				record.PRVerification = ""
				record.VerifiedAt = stoppedAt
				record.Error = ""
			}
			record.StoppedAt = stoppedAt
			record.ExecutionAgentAttempts = nil
			return nil
		}
		if state == "stopped" && taskTimedOut(result.Err) {
			if result.PRURL != "" {
				record.PRURL = result.PRURL
			}
			reason := localruntime.TaskExecutionTimeout
			if errors.Is(result.Err, errTaskFailureTimeout) {
				reason = localruntime.TaskFailureTimeout
			}
			record.RecordTaskTimeout(reason, stoppedAt)
			record.TimeoutEvents = diagnostic.Snapshot(ctx)
			record.ExecutionAgentAttempts = nil
			return nil
		}
		reviewBlocked := state == "error" && (result.PRURL != "" || record.PRURL != "") &&
			errors.Is(result.Err, app.ErrReviewFixBudgetExhausted)
		switch {
		case state == "error" && !reviewBlocked:
			record.RecordTaskFailure(stoppedAt)
		case state == "completed" || state == "no_changes":
			record.FirstFailureAt, record.FailureChainID = time.Time{}, ""
		}
		record.Outcome = state
		record.DraftReviewRefresh = false
		record.ExitCode = result.ExitCode
		record.State = "verifying"
		record.StoppedAt = stoppedAt
		record.UnlockPending = record.LabelAdded
		if result.WorkspaceDir != "" {
			record.WorkspaceDir = result.WorkspaceDir
		}
		record.RunError = ""
		if result.Err != nil {
			record.RunError = result.Err.Error()
			record.Error = record.RunError
			stage, _, _ := strings.Cut(record.RunError, ":")
			switch stage {
			case "task acquire", "task signing", "pr_verification", "review", "checks":
				record.Step = stage
			}
		}
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			record.Error = cause.Error()
		}
		if state != "completed" {
			record.Incident = "missing_pr"
		} else if result.PRVerificationPassed {
			record.CompletedPRVerification = record.PRVerification
			record.PRVerification = ""
		}
		if result.PRURL != "" {
			record.PRURL = result.PRURL
		}
		record.ReviewRequired = result.ReviewRequired || (record.Run.Workflow != nil && record.Run.Workflow.ReviewCycles > 0)
		record.ReviewHead = ""
		if result.ReviewReceipt != nil && !result.ReviewInterrupted {
			record.ReviewHead = result.ReviewReceipt.Head
		}
		if result.ReviewInterrupted && state == "completed" {
			record.Outcome = "error"
		}
		record.NoChangeEvidence = result.NoChangeEvidence
		if result.PRAlreadyMerged {
			record.PRAlreadyMerged = true
			record.State = "fulfilled"
			record.VerifiedAt = stoppedAt
			record.Error = ""
			record.Incident = ""
			record.NextAttemptAt = time.Time{}
		}
		if state == "interrupted" && errors.Is(context.Cause(ctx), context.Canceled) {
			record.Incident = "service_shutdown"
		}
		if reviewBlocked {
			record.State, record.Outcome = "blocked", workflow.OutcomeReviewPending
			record.Incident = localruntime.IssueIncidentReviewFixBudget
			record.Error = record.RunError
			record.NextAttemptAt = time.Time{}
		} else if state == "error" && (errors.Is(result.Err, app.ErrReviewPending) || errors.Is(result.Err, app.ErrReviewHeadChanged)) {
			record.DraftReviewRefresh = errors.Is(result.Err, app.ErrReviewHeadChanged) || errors.Is(result.Err, app.ErrDraftBaseChanged) ||
				errors.Is(result.Err, app.ErrDraftBaseMetadataPending) || errors.Is(result.Err, app.ErrDraftConflictPending)
			if record.DraftReviewRefresh {
				record.NextAttemptAt = stoppedAt.Add(10 * time.Second)
			}
			record.Outcome = workflow.OutcomeReviewPending
			record.PRURL = result.PRURL
		}
		if errors.Is(result.Err, app.ErrWorkflowPRMetadata) {
			record.PRURL = result.PRURL
		}
		if errors.Is(result.Err, app.ErrIssueBranchRecovery) {
			record.Incident = localruntime.IssueIncidentBranchRecovery
		}
		waiting := state == localruntime.IssueChecksPending ||
			(state == "interrupted" && e.record.Outcome == localruntime.IssueChecksPending)
		if waiting {
			record.Outcome, record.State = localruntime.IssueChecksPending, localruntime.IssueChecksPending
			recordIssueStage(record, localruntime.IssueChecksPending)
			if errors.Is(result.Err, app.ErrCheckAccessRetry) {
				record.CheckAccessRetryUsed = true
			}
			record.Incident = ""
			record.UnlockPending = false
			if result.PRURL != "" {
				record.PRURL = result.PRURL
			}
			var rate *githubutil.RateLimitError
			var watched *app.WatchedChecksWait
			if errors.Is(result.Err, app.ErrWatchedChecksHeadChanged) {
				record.WatchedChecks = nil
			}
			if errors.As(result.Err, &watched) {
				record.WatchedChecks = &watched.Scope
			}
			if errors.As(result.Err, &rate) {
				record.NextAttemptAt = rate.RetryAt
				record.Error = fmt.Sprintf("Waiting for GitHub quota. Retry after %s.", rate.RetryAt.UTC().Format(time.RFC3339))
				if state == localruntime.IssueChecksPending {
					record.RecordTaskFailure(stoppedAt)
				}
				record.RecordRecoveryFailure(result.Err, stoppedAt, record.NextAttemptAt)
			} else if state == localruntime.IssueChecksPending && watched != nil && watched.Missing == "" && watched.Cause == nil {
				record.NextAttemptAt = stoppedAt.Add(localruntime.WatchedChecksRetryDelay)
				record.Error = fmt.Sprintf("Waiting for watched GitHub checks. Retry after %s.", record.NextAttemptAt.UTC().Format(time.RFC3339))
			} else {
				record.Failures++
				record.NextAttemptAt = e.policy.RetryDeadline(stoppedAt, record.ID, record.Failures, result.Err)
				record.Error = fmt.Sprintf("Waiting for GitHub check verification. Retry after %s.", record.NextAttemptAt.UTC().Format(time.RFC3339))
				if state == localruntime.IssueChecksPending && result.Err != nil {
					record.RecordTaskFailure(stoppedAt)
					record.RecordRecoveryFailure(result.Err, stoppedAt, record.NextAttemptAt)
				}
			}
		} else {
			record.WatchedChecks = nil
		}
		if result.ReviewInterrupted && record.PRURL != "" {
			record.State = localruntime.IssueStateMerged
			record.NextAttemptAt = time.Time{}
			record.UnlockPending = record.LabelAdded
		} else if journalErr != nil || ((state == "error" || state == "interrupted") &&
			(workspace.IsDiskFull(result.Err) || errors.Is(result.Err, workspace.ErrUnsuitableStorage))) {
			record.Incident = localruntime.IssueIncidentWorkspaceStorage
			record.State = "blocked"
			record.NextAttemptAt = time.Time{}
			if journalErr != nil {
				record.RunError = errors.Join(result.Err, journalErr).Error()
				record.Error = record.RunError
			}
			// This execution can charge at most one agent attempt. Restore the
			// prior count even if a previous write committed before Sync failed.
			record.AgentAttempts = e.record.AgentAttempts
		}
		record.ExecutionAgentAttempts = nil
		return nil
	}
	for {
		err := updateClaim(e.record.ID, update)
		if err == nil {
			return e.store.ReleaseExecutionReserve(e.record.ID)
		}
		if !workspace.IsDiskFull(err) {
			return err
		}
		if journalErr == nil {
			journalErr = fmt.Errorf("persist issue outcome: %w", err)
		}
		if !holdPersisted {
			if holdErr := e.store.ReleaseExecutionReserve(e.record.ID); holdErr != nil {
				err = errors.Join(err, fmt.Errorf("persist workspace storage retry hold: %w", holdErr))
			} else {
				holdPersisted = true
			}
		}
		if waitForStorage == nil || !waitForStorage() {
			return err
		}
	}
}

func (e *issueExecution) configure(ctx context.Context, h *app.Harness) (context.Context, func()) {
	runCtx, cancel := context.WithCancelCause(ctx)
	watchdog := localruntime.NewStepWatchdog(time.Duration(e.policy.StepTimeoutSeconds)*time.Second, cancel)
	pauseWatchdogDuringTaskWaits(h, watchdog)
	h.Workspace.Root = filepath.Dir(e.record.WorkspaceDir)
	h.Workspace.NewGUID = func() string { return filepath.Base(e.record.WorkspaceDir) }
	h.ResumeIssueWorkspace = true
	h.IssueWorkspaceDir = e.record.WorkspaceDir
	h.IssueCheckoutComplete = e.record.CheckoutComplete
	h.IssuePublicationReady = e.record.PublicationReady
	h.IssuePRVerification = e.record.PRVerification
	h.IssuePublishedPRURL = e.record.PRURL
	h.IssuePostMergeFollowUpMissing = e.record.PostMergeFollowUpMissing
	h.IssuePostMergeFollowUp = e.record.PostMergeFollowUp
	h.GitHubCooldown = e.cooldown
	if e.record.Outcome == localruntime.IssueChecksPending {
		h.IssueChecksPRURL = e.record.PRURL
		h.IssueWatchedChecks = e.record.WatchedChecks
		h.CheckAccessRetryUsed = e.record.CheckAccessRetryUsed
	}
	onCheckout := h.OnCheckout
	h.OnCheckout = func() {
		if onCheckout != nil {
			onCheckout()
		}
		if e.record.CheckoutComplete {
			return
		}
		if err := e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			record.CheckoutComplete = true
			return nil
		}); err != nil {
			cancel(fmt.Errorf("persist completed checkout: %w", err))
		}
	}
	h.MarkIssuePostMergeFollowUpMissing = func() error {
		return e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			record.PublicationReady = false
			record.PostMergeFollowUpMissing = true
			return nil
		})
	}
	h.SaveIssuePublicationReady = func(ready bool, verification string, followUp *githubutil.PostMergeFollowUp) error {
		return e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			record.PublicationReady = ready
			if verification != "" {
				record.PRVerification = verification
				record.PostMergeFollowUp = followUp
				if followUp != nil {
					record.PostMergeFollowUpMissing = false
				}
			}
			return nil
		})
	}
	h.OnIssuePRPublished = func(url string) error {
		err := e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			record.PRURL = url
			return nil
		})
		if err == nil && e.wake != nil {
			e.wake()
		}
		return err
	}
	saveResume := h.SaveWorkflowPRResume
	h.SaveWorkflowPRResume = func(url string) error {
		if err := e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			policy := *record.Run.Workflow
			policy.ResumePRURL = url
			record.Run.Workflow = &policy
			record.PRURL = url
			return nil
		}); err != nil {
			return err
		}
		if saveResume != nil {
			return saveResume(url)
		}
		return nil
	}
	startedAgent := false
	currentState, currentStep := "", ""
	h.OnTaskState = func(state string) {
		if state == currentState {
			return
		}
		err := e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			if record.PRMerged() {
				return localruntime.ErrIssuePRMerged
			}
			record.State = state
			if state == "running_agent" && currentStep == "agent" && !startedAgent {
				record.AgentAttempts++
				startedAgent = true
			}
			return nil
		})
		if err != nil {
			cancel(fmt.Errorf("persist task state: %w", err))
			return
		}
		currentState = state
	}
	h.OnStep = func(step string) {
		if !watchdog.Advance(step) {
			return
		}
		currentStep = step
		err := e.store.Update(e.record.ID, func(record *localruntime.IssueClaimRecord) error {
			if record.PRMerged() {
				return localruntime.ErrIssuePRMerged
			}
			record.Step = step
			recordIssueStage(record, step)
			record.StepStartedAt = time.Now().UTC()
			if record.StartedAt.IsZero() {
				record.StartedAt = record.StepStartedAt
			}
			return nil
		})
		if err != nil {
			cancel(fmt.Errorf("persist workflow progress: %w", err))
		}
	}
	return runCtx, func() { watchdog.Close(); cancel(nil) }
}

func recordIssueStage(record *localruntime.IssueClaimRecord, stage string) {
	if n := len(record.Stages); n > 0 && record.Stages[n-1] == stage {
		return
	}
	if len(record.Stages) >= 50 {
		record.Stages = record.Stages[1:]
	}
	record.Stages = append(record.Stages, stage)
}
