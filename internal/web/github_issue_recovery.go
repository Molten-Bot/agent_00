package web

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/failurefollowup"
	"github.com/Molten-Bot/agent_00/internal/githubassets"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

const invalidIssueRetryIncident = "invalid_issue_retry"

var (
	errIssueRetryMissingPrompt = errors.New("saved issue task has no prompt")
	errIssueRetryClosed        = errors.New("closed issues cannot be retried")
)

func (s Server) fetchOpenIssueForRetry(ctx context.Context, repository string, number int) (GitHubIssue, error) {
	issue, err := s.fetchGitHubIssueMetadata(ctx, repository, number)
	if err != nil {
		return GitHubIssue{}, err
	}
	switch strings.ToLower(issue.State) {
	case "open":
		return issue, nil
	case "closed":
		return GitHubIssue{}, errIssueRetryClosed
	default:
		return GitHubIssue{}, errors.New("GitHub did not return a valid issue state")
	}
}

func issueExplicitRetryError(incident string) string {
	switch incident {
	case localruntime.IssueIncidentWorkspaceStorage:
		return "issue workspace storage unavailable; free space or restore a disk-backed mount, then select Retry"
	case localruntime.IssueIncidentUnmergedDependency:
		return failurefollowup.UnmergedDependencyReason + "; explicit retry required after merge"
	case localruntime.IssueIncidentOpenDependency:
		return failurefollowup.OpenDependencyReason + "; explicit retry required after resolution"
	case localruntime.IssueIncidentExternalRollout:
		return failurefollowup.ExternalRolloutPrerequisitesReason + "; explicit retry required after provisioning"
	case localruntime.IssueIncidentHumanAction:
		return failurefollowup.HumanActionRequiredReason + "; explicit retry required after the handoff"
	case localruntime.IssueIncidentLiveVerification:
		return failurefollowup.LiveVerificationEnvironmentReason + "; explicit retry required after provisioning"
	case localruntime.IssueIncidentExternalEvidence:
		return failurefollowup.ExternalEvidencePrerequisitesReason + "; explicit retry required after evidence and access are available"
	default:
		return ""
	}
}

func (s Server) WakeIssueRecovery() {
	select {
	case s.issueRecoveryWake <- struct{}{}:
	default:
	}
}

var errIssueRecoveryDeferred = errors.New("issue recovery deferred during memory pressure")
var errTerminalIssueCheckObservation = errors.New("GitHub check observation failed")

const issueCheckObservationIncident = "check_observation_failed"

const issueAlreadyMergedError = "issue already has a merged PR"
const mergedUnverifiedIssueError = "pull request merged before draft verification passed"

// Retained claims share the GitHub quota with active delivery and review.
const retainedIssuePRPollInterval = 5 * time.Minute

func (s Server) runIssueRecovery(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	deadlinesOnly := false
	attempted := make(map[string]issueDeadlineAttempts)
	for ctx.Err() == nil {
		if !deadlinesOnly {
			clear(attempted)
		}
		done := s.Drain.Begin("issue_recovery")
		if done == nil {
			if s.Drain.Wait(ctx) != nil {
				return
			}
			continue
		}
		err := s.reconcileIssueWork(ctx, deadlinesOnly, attempted)
		if !deadlinesOnly && s.MaintainIssueWorkspaces != nil && s.issueAutomation.lockAdmission(ctx) == nil {
			s.MaintainIssueWorkspaces(ctx)
			s.issueAutomation.unlockAdmission()
		}
		var status issueAutomationStatus
		if err != nil && !errors.Is(err, errIssueRecoveryDeferred) && ctx.Err() == nil {
			status.addError(err)
			if retryAt := issueGitHubRetryAt(err); !retryAt.IsZero() {
				s.logf("localruntime.ui status=waiting event=github_issue_recovery retry_at=%s", retryAt.UTC().Format(time.RFC3339))
			} else {
				s.logf("localruntime.ui status=warn event=github_issue_recovery err=%q", status.Error)
			}
		}
		s.issueAutomation.mu.Lock()
		if !errors.Is(err, errIssueRecoveryDeferred) {
			s.issueAutomation.status = status
		}
		s.issueAutomation.mu.Unlock()
		done()
		deadlinesOnly = s.waitForIssueRecovery(ctx, ticker.C, deadlinesOnly, attempted)
	}
}

func (s Server) wakeIssueRecoveryDeadlines() {
	select {
	case s.issueRecoveryDeadlineWake <- struct{}{}:
	default:
	}
}

func (s Server) waitForIssueRecovery(ctx context.Context, tick <-chan time.Time, lastDeadlinesOnly bool, attempted map[string]issueDeadlineAttempts) bool {
	for {
		var timer *time.Timer
		var deadline <-chan time.Time
		if next := s.nextIssueRecoveryDeadline(attempted); !next.IsZero() {
			delay := time.Until(next)
			if delay <= 0 {
				// Give a pending full scan a turn between overdue deadline scans.
				if lastDeadlinesOnly {
					select {
					case <-ctx.Done():
						return false
					case <-tick:
						return false
					case <-s.issueRecoveryWake:
						return false
					default:
					}
				}
				return true
			}
			timer = time.NewTimer(delay)
			deadline = timer.C
		}
		var deadlinesOnly, rearm bool
		select {
		case <-ctx.Done():
		case <-tick:
		case <-s.issueRecoveryWake:
		case <-s.issueRecoveryDeadlineWake:
			rearm = true
		case <-deadline:
			deadlinesOnly = true
		}
		if timer != nil {
			timer.Stop()
		}
		if !rearm {
			return deadlinesOnly
		}
	}
}

func hasScheduledWatchedChecks(record localruntime.IssueClaimRecord) bool {
	return record.Version == 2 && record.Outcome == localruntime.IssueChecksPending &&
		record.State == localruntime.IssueChecksPending && record.WatchedChecks != nil &&
		record.Control == "" && record.PRRecoveryBlocker == "" && !record.UnlockPending
}

// Keep separate receipts so one unchanged deadline cannot mask the other.
// Local pacing can report another short fallback while a write permit is busy.
const issueRecoveryRetryInterval = time.Second

type issueDeadlineAttempt struct {
	deadline time.Time
	at       time.Time
}

type issueDeadlineAttempts [3]issueDeadlineAttempt

func issueRecoveryDeadlines(record localruntime.IssueClaimRecord) (deadlines [3]time.Time) {
	if record.Version != 2 {
		return deadlines
	}
	if hasScheduledWatchedChecks(record) {
		deadlines[0] = record.NextAttemptAt
		if deadlines[0].IsZero() {
			// Give an immediate watch a stable deadline for deduplication.
			deadlines[0] = time.Unix(0, 0)
		}
	} else if record.State == "retry_wait" && record.Control == "" && !record.Fulfilled() && !record.PRMerged() {
		deadlines[0] = record.NextAttemptAt
		if record.UnlockPending && deadlines[0].Before(record.NextUnlockAt) && !deadlines[0].IsZero() {
			deadlines[0] = record.NextUnlockAt
		}
	}
	if record.UnlockPending {
		deadlines[1] = record.NextUnlockAt
	}
	deadlines[2] = record.TaskFailureDeadline()
	return deadlines
}

func issueRecoveryDeadline(record localruntime.IssueClaimRecord, attempts issueDeadlineAttempts) time.Time {
	var next time.Time
	for index, deadline := range issueRecoveryDeadlines(record) {
		last := attempts[index]
		if deadline.IsZero() || deadline.Equal(last.deadline) {
			continue
		}
		if (!hasScheduledWatchedChecks(record) || last.deadline.IsZero()) && deadline.Before(last.at.Add(issueRecoveryRetryInterval)) {
			deadline = last.at.Add(issueRecoveryRetryInterval)
		}
		if next.IsZero() || deadline.Before(next) {
			next = deadline
		}
	}
	return next
}

func (s Server) nextIssueRecoveryDeadline(attempted map[string]issueDeadlineAttempts) time.Time {
	if s.IssueRecovery == nil || s.IssueClaims == nil || (s.MemoryPressure != nil && s.MemoryPressure()) {
		return time.Time{}
	}
	records, _ := s.IssueClaims.List() // ReconcileIssueWork reports scan errors.
	var next time.Time
	for _, record := range latestIssueRecords(records) {
		deadline := issueRecoveryDeadline(record, attempted[record.ID])
		if !deadline.IsZero() && (next.IsZero() || deadline.Before(next)) {
			next = deadline
		}
	}
	return next
}

func issueRecoveryDue(record localruntime.IssueClaimRecord, attempts issueDeadlineAttempts) bool {
	deadline := issueRecoveryDeadline(record, attempts)
	return !deadline.IsZero() && !time.Now().Before(deadline)
}

func (s Server) admitDurableIssue(ctx context.Context, run config.Config, settings ReviewSettingsState, login string, submit func(context.Context, []byte) (string, error)) (string, error) {
	claim := &config.GitHubIssueClaim{ID: newIssueClaimID(), Branch: fmt.Sprintf("agent00-issue-%d", run.GitHubIssue.Number), BaseBranch: run.BaseBranch, ExclusionLabel: issueExclusionLabel(settings), Attempt: 1}
	run.GitHubIssue.Claim = claim
	record := localruntime.IssueClaimRecord{Version: 2, ID: claim.ID, InstanceID: s.instanceID(), Phase: "observed", State: "observed", Run: run}
	if record.InstanceID == "" {
		return "", fmt.Errorf("persistent instance identity is unavailable")
	}
	if err := s.IssueClaims.Save(record); err != nil {
		return "", err
	}
	prepared, err := s.prepareObservedIssue(ctx, record, settings, login)
	if err != nil {
		return "", s.blockIssueClaim(record, err)
	}
	return s.resumeIssueAdmission(ctx, prepared, submit)
}

func (s Server) prepareObservedIssue(ctx context.Context, record localruntime.IssueClaimRecord, settings ReviewSettingsState, login string) (localruntime.IssueClaimRecord, error) {
	issue := record.Run.GitHubIssue
	fresh, err := s.fetchGitHubIssue(ctx, issue.Repository, issue.Number)
	if err != nil {
		return record, err
	}
	if reason := issueEligibilityReason(fresh, settings, login); reason != "" {
		if record.Run.Workflow != nil && reason == "claimed elsewhere or excluded" {
			if err := s.checkObservedIssueOwnership(ctx, record); err != nil {
				return record, err
			}
		}
		return record, fmt.Errorf("issue is ineligible: %s", reason)
	}
	target, err := s.issueClaimTarget(ctx, issue.Repository, issue.Number)
	if err != nil {
		return record, err
	}
	if target.Linked > 0 || target.ClosingPRs > 0 {
		if record.Run.Workflow != nil {
			if err := s.checkObservedIssueOwnership(ctx, record); err != nil {
				return record, err
			}
		}
		return record, fmt.Errorf("issue has an associated branch or closing PR; ownership requires inspection")
	}
	if target.BlockedBy > 0 {
		return record, fmt.Errorf("issue has open dependencies")
	}
	base := record.Run.BaseBranch
	if base == "" {
		base = target.BaseBranch
	}
	sha := target.SHA
	if base != target.BaseBranch {
		sha, err = s.issueBranchSHA(ctx, issue.Repository, base)
		if err != nil {
			return record, err
		}
	}
	record.Run.BaseBranch = base
	issue.Claim.BaseBranch = base
	setGitHubIssuePrompt(&record.Run, fresh)
	if err := githubassets.Validate(record.Run.Assets); err != nil {
		return record, err
	}
	record.PlanningStatus, err = s.prepareIssuePlanning(ctx, issue, target, false)
	if err != nil {
		return record, err
	}
	record.IssueNodeID = target.ID
	record.ReservationSHA = sha
	record.Phase = "reserving"
	record.State = "reserving"
	return record, s.IssueClaims.Save(record)
}

func (s Server) checkObservedIssueOwnership(ctx context.Context, record localruntime.IssueClaimRecord) error {
	issue := record.Run.GitHubIssue
	remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
	if err == nil && remote.Claim.ID != "" && remote.Claim.ID != record.ID {
		return errWorkflowIssueRecovery
	}
	return err
}

const workflowIssueRecoveryIncident = "workflow_issue_recovery"

var errWorkflowIssueRecovery = errors.New("issue is reserved by a previous attempt; stop its worker on every instance, then use Recover / retry to resume through the workflow")

// An observation has captured workflow settings but has never owned a worker or ref.
func isUnadmittedWorkflowIssue(record localruntime.IssueClaimRecord) bool {
	return record.Version == 2 && record.Run.Workflow != nil && record.Run.GitHubIssue.Claim.Attempt == 1 && !record.RemoteRecorded &&
		!record.BranchReserved && record.RequestID == "" && record.WorkspaceDir == "" &&
		record.StartedAt.IsZero() && record.Outcome == "" &&
		(record.Phase == "observed" || record.Phase == "blocked")
}

func blockObservedWorkflowIssue(record *localruntime.IssueClaimRecord) {
	record.Phase = "blocked"
	record.State = "blocked"
	record.Incident = workflowIssueRecoveryIncident
	record.Error = errWorkflowIssueRecovery.Error()
	record.NextAttemptAt = time.Time{}
}

func issueAdmissionWriteScope(id string) string {
	return "issue-admission:" + id
}

func issueUnlockWriteScope(id string) string {
	return "issue-unlock:" + id
}

func (s Server) releaseIssueWritesAfterOwnershipLoss(id string) {
	s.GitHubCooldown.CancelParkedWrites(issueAdmissionWriteScope(id))
	s.GitHubCooldown.CancelParkedWrites(issueUnlockWriteScope(id))
}

// Resume only effects whose unique remote identity matches this durable intent.
// Ownership tags precede linked-branch creation in protocol version two.
func (s Server) resumeIssueAdmission(ctx context.Context, record localruntime.IssueClaimRecord, submit func(context.Context, []byte) (string, error)) (_ string, admissionErr error) {
	scope := issueAdmissionWriteScope(record.ID)
	ctx = githubutil.WithWriteRetryScope(ctx, scope)
	defer func() {
		if issueGitHubRetryAt(admissionErr).IsZero() {
			s.GitHubCooldown.CancelParkedWrites(scope)
		}
	}()
	if err := s.IssueClaims.CheckOwner(record.InstanceID); err != nil {
		return "", s.blockIssueClaim(record, err)
	}
	if s.issueAutomation != nil && s.setIssueClaimSetup(record.ID) {
		defer s.setIssueClaimSetup("")
	}
	issue := record.Run.GitHubIssue
	remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
	if err != nil {
		return "", s.blockIssueClaim(record, err)
	}
	if remote.Claim.ID != record.ID {
		if remote.Claim.Attempt >= issue.Claim.Attempt {
			if record.Run.Workflow != nil && !record.RemoteRecorded && issue.Claim.Attempt == 1 {
				return "", s.blockIssueClaim(record, errWorkflowIssueRecovery)
			}
			return "", s.blockIssueClaim(record, fmt.Errorf("claim belongs to another attempt: %w", localruntime.ErrIssueOwnershipChanged))
		}
		if record.AttemptTagSHA == "" {
			record.AttemptTagSHA, err = s.createIssueAttemptTag(ctx, issue, record.ReservationSHA, record.InstanceID)
			if err != nil {
				return "", s.blockIssueClaim(record, err)
			}
			if err := s.IssueClaims.Save(record); err != nil {
				return "", err
			}
		}
		if err := s.publishIssueAttemptRef(ctx, issue, record.AttemptTagSHA); err != nil {
			var pacing *githubutil.WritePacingError
			if errors.As(err, &pacing) {
				return "", s.blockIssueClaim(record, err)
			}
			// An accepted mutation can lose its response. Confirm the exact tag.
			check, checkErr := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
			if checkErr != nil || check.Claim.ID != record.ID || check.InstanceID != record.InstanceID {
				return "", s.blockIssueClaim(record, issueMutationConfirmationError(err, checkErr))
			}
		}
	} else if remote.InstanceID != record.InstanceID {
		return "", s.blockIssueClaim(record, fmt.Errorf("claim owner mismatch: %w", localruntime.ErrIssueOwnershipChanged))
	}
	record.RemoteRecorded = true
	if err := s.IssueClaims.Save(record); err != nil {
		return "", err
	}
	if !record.BranchReserved {
		if err := s.reserveIssueBranch(ctx, record.IssueNodeID, issue.Claim.Branch, record.ReservationSHA); err != nil {
			var pacing *githubutil.WritePacingError
			if errors.As(err, &pacing) {
				return "", s.blockIssueClaim(record, err)
			}
			target, checkErr := s.issueClaimTarget(ctx, issue.Repository, issue.Number)
			sha, shaErr := s.issueBranchSHA(ctx, issue.Repository, issue.Claim.Branch)
			if checkErr != nil || shaErr != nil || target.Linked != 1 || len(target.Branches) != 1 || target.Branches[0] != issue.Claim.Branch || sha != record.ReservationSHA {
				return "", s.blockIssueClaim(record, issueMutationConfirmationError(err, checkErr, shaErr))
			}
		}
		record.BranchReserved = true
		if err := s.IssueClaims.Save(record); err != nil {
			return "", err
		}
	}
	return s.finishIssueAdmission(ctx, record, submit)
}

func issueMutationConfirmationError(mutationErr error, readErrs ...error) error {
	confirmationErr := errors.Join(readErrs...)
	var pacing *githubutil.ReadPacingError
	if errors.As(confirmationErr, &pacing) {
		// Keep the confirmation detail without letting local read pacing replace
		// the retry policy of the mutation whose outcome is still unknown.
		return fmt.Errorf("%w\n%s", mutationErr, confirmationErr)
	}
	return errors.Join(mutationErr, confirmationErr)
}

// ReconcileIssueWork checks existing claims after startup and worker teardown. It does not rely on
// broker terminal status, labels, or elapsed time to establish worker liveness.
func (s Server) ReconcileIssueWork(ctx context.Context) error {
	return s.reconcileIssueWork(ctx, false, nil)
}

func latestIssueRecords(records []localruntime.IssueClaimRecord) map[string]localruntime.IssueClaimRecord {
	latest := make(map[string]localruntime.IssueClaimRecord)
	for _, record := range records {
		key := localruntime.IssueExecutionKey(record.Run.GitHubIssue)
		old, ok := latest[key]
		if !ok || compareIssueTaskAttempts(record, old) > 0 {
			latest[key] = record
		}
	}
	return latest
}

func (s Server) reconcileIssueWork(ctx context.Context, deadlinesOnly bool, attempted map[string]issueDeadlineAttempts) error {
	if s.IssueRecovery == nil || s.IssueClaims == nil || s.issueAutomation == nil {
		return nil
	}
	if err := s.issueAutomation.lockAdmission(ctx); err != nil {
		return err
	}
	admissionHeld := true
	defer func() {
		if admissionHeld {
			s.issueAutomation.unlockAdmission()
		}
	}()
	if s.MemoryPressure != nil && s.MemoryPressure() {
		return errIssueRecoveryDeferred
	}
	now := s.Broker.now()
	s.issueAutomation.mu.Lock()
	maps.DeleteFunc(s.issueAutomation.linkedPRPollAfter, func(_ string, next time.Time) bool {
		return !now.Before(next)
	})
	s.issueAutomation.mu.Unlock()
	ctx = githubutil.WithCaller(ctx, "issue_recovery")
	// Bound each scan between claims. Finishing one claim can require five
	// paced writes, each with its own command timeout.
	scanUntil := time.Now().Add(30 * time.Second)
	records, listErr := s.IssueClaims.List()
	latest := latestIssueRecords(records)
	var problems []error
	if listErr != nil {
		problems = append(problems, listErr)
	}
	observeChecks := func(ctx context.Context, record *localruntime.IssueClaimRecord, pr issuePullRequest) (bool, error) {
		// The caller still holds this issue's control lock. Let unrelated
		// admissions and task controls proceed during the GitHub reads.
		s.issueAutomation.unlockAdmission()
		admissionHeld = false
		ready, err := s.observeIssueChecks(ctx, record, pr)
		if lockErr := s.issueAutomation.lockAdmission(ctx); lockErr != nil {
			return false, errors.Join(err, lockErr)
		}
		admissionHeld = true
		// An unrelated issue may now have a newer attempt.
		latest = nil
		return ready, err
	}
	keys := make([]string, 0, len(latest))
	for key, record := range latest {
		if deadlinesOnly && !issueRecoveryDue(record, attempted[record.ID]) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		defer s.Broker.notifyIssueTaskUpdate()
	}
	cursor := 1
	if !deadlinesOnly {
		var err error
		cursor, err = s.IssueClaims.ScanPage("@reconcile", 0)
		if err != nil {
			return errors.Join(listErr, err)
		}
	}
	for offset := range keys {
		if s.MemoryPressure != nil && s.MemoryPressure() {
			break
		}
		if ctx.Err() != nil {
			return errors.Join(append(problems, ctx.Err())...)
		}
		if s.Drain.Closed() || offset > 0 && !time.Now().Before(scanUntil) {
			break
		}
		if latest == nil {
			records, err := s.IssueClaims.List()
			if listErr == nil && err != nil {
				problems = append(problems, err)
				listErr = err
			}
			latest = latestIssueRecords(records)
		}
		index := (cursor - 1 + offset) % len(keys)
		record := latest[keys[index]]
		if record.Version != 2 || (deadlinesOnly && !issueRecoveryDue(record, attempted[record.ID])) {
			continue
		}
		if !deadlinesOnly {
			if err := s.syncIssuePlanning(ctx, record); err != nil {
				problems = append(problems, fmt.Errorf("sync issue planning status: %w", err))
			}
		}
		attempts := attempted[record.ID]
		if err := s.reconcileIssueRecordWithObserver(ctx, record, observeChecks, &attempts); err != nil {
			problems = append(problems, fmt.Errorf("issue attempt %s: %w", record.ID, err))
		}
		if attempted != nil {
			attempted[record.ID] = attempts
		}
		if !admissionHeld {
			return errors.Join(problems...)
		}
		if !deadlinesOnly {
			if _, err := s.IssueClaims.ScanPage("@reconcile", (index+1)%len(keys)+1); err != nil {
				return errors.Join(append(problems, err)...)
			}
		}
	}
	return errors.Join(problems...)
}

func (s Server) reconcileIssueRecord(ctx context.Context, record localruntime.IssueClaimRecord) error {
	return s.reconcileIssueRecordWithObserver(ctx, record, s.observeIssueChecks, nil)
}

func (s Server) reconcileIssueRecordWithObserver(ctx context.Context, record localruntime.IssueClaimRecord, observeChecks func(context.Context, *localruntime.IssueClaimRecord, issuePullRequest) (bool, error), attempts *issueDeadlineAttempts) error {
	lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
	if attempts != nil {
		now := time.Now()
		for index, deadline := range issueRecoveryDeadlines(record) {
			if deadline.IsZero() || now.Before(deadline) {
				continue
			}
			if lock != nil {
				attempts[index] = issueDeadlineAttempt{deadline: deadline, at: now}
			} else if !deadline.Equal(attempts[index].deadline) {
				// Delay the next lock probe without consuming the deadline.
				attempts[index] = issueDeadlineAttempt{at: now}
			}
		}
	}
	if err != nil {
		return err
	}
	if lock == nil {
		// A continuation can own the worker lock while its worker slot is yielded.
		// Check its known PR, but leave cleanup to the lock owner and a later pass.
		if record.RequestID == "" {
			return nil
		}
		if record.PRMerged() {
			s.cancelMergedIssueWorker(record.RequestID)
			return nil
		}
		switch record.State {
		case "queued", "waiting_for_codex_session", "waiting_for_github", "polling_github":
		default:
			return nil
		}
		knownPR, err := s.resolveIssuePR(record)
		if err != nil || knownPR == "" {
			return err
		}
		allowed, err := s.RepositoryAllowed(ctx, record.Run.GitHubIssue.Repository)
		if err != nil || !allowed {
			return err
		}
		pr, err := s.linkedIssuePR(ctx, record.Run.GitHubIssue.Repository, knownPR)
		if err != nil || !pr.Merged {
			return err
		}
		if err := s.saveObservedIssueMerge(record, pr); err != nil {
			return err
		}
		s.cancelMergedIssueWorker(record.RequestID)
		return nil
	}
	// Retain the lock through verification/unlock. Release before dispatch;
	// admission serialization and the instance lock prevent local races.
	defer func() {
		if lock != nil {
			lock.Close()
		}
	}()
	record, err = s.IssueClaims.Load(record.ID)
	if err != nil {
		return err
	}
	record, err = s.restoreDraftVerification(record)
	if err != nil {
		return err
	}
	if record.PRAlreadyMerged && !record.PRMerged() && record.PRURL != "" {
		return s.recordMergedIssuePR(ctx, record, issuePullRequest{URL: record.PRURL, Title: record.PRTitle})
	}
	if record.PRMerged() {
		return s.finishMergedIssue(ctx, record)
	}
	// Older workers sent exhausted reviews through missing-PR recovery.
	// Restore the terminal reason before checking any retry deadlines.
	lostReviewHold := record.Incident == localruntime.IssueIncidentReviewFixBudget && record.State == "waiting_for_worker"
	if (record.Incident == "missing_pr" || lostReviewHold) && record.Control == "" && record.TimeoutReason == "" &&
		(record.Outcome == "error" || record.Outcome == workflow.OutcomeReviewPending) &&
		app.IsReviewFixBudgetFailure(record.FailureDetail()) {
		if prURL := s.knownIssuePR(record); prURL != "" {
			record.PRURL = prURL
			record.RunError = record.FailureDetail()
			record.Error = record.RunError
			record.State, record.Outcome = "blocked", workflow.OutcomeReviewPending
			record.Incident = localruntime.IssueIncidentReviewFixBudget
			record.DraftReviewRefresh = false
			record.NextAttemptAt = time.Time{}
			record.UnlockPending = record.UnlockPending || record.LabelAdded
			if err := s.IssueClaims.Save(record); err != nil {
				return err
			}
		}
	}
	now := s.Broker.now()
	if deadline := record.TaskFailureDeadline(); !deadline.IsZero() && !now.Before(deadline) {
		// Merge receipts can be written independently of the claim worker lock.
		if task, ok := s.Broker.Task(record.RequestID); ok && task.Status == "merged" && task.PRURL != "" {
			return s.recordMergedIssuePR(ctx, record, issuePullRequest{URL: task.PRURL, Title: task.PRTitle})
		}
		if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
			if deadline := current.TaskFailureDeadline(); !deadline.IsZero() && !now.Before(deadline) {
				current.RecordTaskTimeout(localruntime.TaskFailureTimeout, now)
			}
			return nil
		}); err != nil {
			return err
		}
		record, err = s.IssueClaims.Load(record.ID)
		if err != nil {
			return err
		}
	}
	if record.TimeoutReason != "" && !record.PRMerged() {
		return s.finishTimedOutIssue(ctx, record)
	}
	workerRecorded := record.Phase == "submitted" || record.Outcome != "" || !record.StartedAt.IsZero()
	cleanupPending := record.UnlockPending ||
		(record.LabelAdded && workerRecorded && record.Outcome != localruntime.IssueChecksPending)
	invalidRetry := record.Incident == invalidIssueRetryIncident
	checkLinkedPR := true
	if (record.Fulfilled() || record.State == "blocked") && s.issueTaskHistoryHidden(record, record.RequestID) {
		_, checkLinkedPR = s.Broker.Task(record.RequestID)
	}
	if !checkLinkedPR && !cleanupPending {
		return nil
	}
	allowed, err := s.RepositoryAllowed(ctx, record.Run.GitHubIssue.Repository)
	if err != nil {
		if record.Outcome == localruntime.IssueChecksPending && record.State != "blocked" && record.Control == "" &&
			!time.Now().Before(record.NextAttemptAt) {
			return s.deferIssueRecord(record, err)
		}
		return err
	}
	if !allowed {
		s.GitHubCooldown.CancelParkedWrites(issueAdmissionWriteScope(record.ID))
		if !record.LabelAdded && !record.UnlockPending {
			return nil
		}
	}
	// Check the linked PR before resuming checks, waiting for retry, or
	// applying recovery holds. A sibling PR on the branch cannot settle it.
	var linkedPR issuePullRequest
	var linkedPRErr error
	var knownPR string
	linkedPRDeferred := !checkLinkedPR
	if allowed && checkLinkedPR {
		knownPR, linkedPRErr = s.resolveIssuePR(record)
		if knownPR != "" && !isDraftReviewRefresh(record) {
			linkedPRDeferred = s.linkedIssuePRDeferred(record.ID, knownPR)
		}
	}
	if allowed && knownPR != "" && !linkedPRDeferred {
		linkedPR, linkedPRErr = s.linkedIssuePR(ctx, record.Run.GitHubIssue.Repository, knownPR)
		if linkedPRErr == nil {
			if linkedPR.Merged {
				return s.recordMergedIssuePR(ctx, record, linkedPR)
			}
			if record.PRURL == "" && strings.EqualFold(linkedPR.URL, knownPR) {
				record.PRURL = linkedPR.URL
			}
			if err := s.recordIssuePRBlocker(&record, linkedPR, linkedPR.recoveryBlocker(record.Run.GitHubIssue)); err != nil {
				return err
			}
		}
		if record.Fulfilled() || record.State == "blocked" || record.PRRecoveryBlocker != "" {
			s.deferLinkedIssuePRPoll(record.ID, knownPR)
		}
	}
	missingRetryPrompt := record.Control == "" && strings.TrimSpace(record.Run.Prompt) == "" &&
		(record.State == localruntime.IssueChecksPending || record.State == "retry_wait")
	// A worker may have published before saving its PR URL. Keep looking for
	// a merge on the owned branch even when the claim cannot retry.
	if allowed && checkLinkedPR && knownPR == "" && linkedPRErr == nil && record.BranchReserved &&
		(missingRetryPrompt || invalidRetry) {
		issue := record.Run.GitHubIssue
		pollKey := "branch:" + issue.Claim.Branch
		if !s.linkedIssuePRDeferred(record.ID, pollKey) {
			s.deferLinkedIssuePRPoll(record.ID, pollKey)
			remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
			if err == nil && remote.Claim.ID == record.ID && remote.InstanceID == record.InstanceID {
				pr, lookupErr := s.findIssuePR(ctx, issue)
				if lookupErr == nil && pr.Merged {
					return s.recordMergedIssuePR(ctx, record, pr)
				}
				err = lookupErr
			}
			linkedPRErr = err
		}
	}
	if record.State == "blocked" && (record.Incident == issueCheckObservationIncident ||
		(invalidRetry && record.Outcome == localruntime.IssueChecksPending && !cleanupPending)) {
		return errors.Join(linkedPRErr, s.publishIssueCheckFailure(record))
	}
	if missingRetryPrompt {
		return s.deferIssueRecord(record, errIssueRetryMissingPrompt)
	}
	if invalidRetry && record.State == "blocked" && record.Outcome == workflow.OutcomeReviewPending {
		if err := s.publishIssueReviewRetryFailure(record); err != nil {
			return err
		}
	}
	// Older reconciliation could overwrite an invalid retry block during cleanup.
	if invalidRetry && record.State == "waiting_for_worker" {
		cause := errIssueRetryClosed
		if strings.TrimSpace(record.Run.Prompt) == "" {
			cause = errIssueRetryMissingPrompt
		}
		return s.deferIssueRecord(record, cause)
	}
	if linkedPRErr != nil && !cleanupPending {
		if knownPR != "" {
			if time.Now().Before(record.NextAttemptAt) {
				return nil
			}
			if record.Outcome == localruntime.IssueChecksPending {
				return s.deferIssueRecord(record, linkedPRErr)
			}
		}
		return linkedPRErr
	}
	if record.Fulfilled() && !cleanupPending {
		s.publishVerifiedIssuePR(record)
		return nil
	}
	requiresExplicitRecovery := record.Incident == workflowIssueRecoveryIncident || invalidRetry ||
		record.Incident == localruntime.IssueIncidentReviewFixBudget ||
		(record.State == "blocked" && record.Incident == localruntime.IssueIncidentBranchRecovery)
	if !cleanupPending && (linkedPRDeferred || requiresExplicitRecovery) {
		return nil
	}

	staleOwner := isStaleIssueClaim(record)
	if err := s.IssueClaims.CheckOwner(record.InstanceID); err != nil {
		ownershipChanged := errors.Is(err, localruntime.ErrIssueOwnershipChanged)
		if ownershipChanged {
			s.releaseIssueWritesAfterOwnershipLoss(record.ID)
		}
		if record.Control == "stopped" || record.Outcome == "stopped" {
			if ownershipChanged {
				return nil
			}
			return err
		}
		if !ownershipChanged {
			if record.State == "blocked" || record.PRRecoveryBlocker != "" || requiresExplicitRecovery {
				if !cleanupPending {
					return err
				}
				if time.Now().Before(record.NextUnlockAt) {
					return nil
				}
				return s.deferIssueUnlock(record.ID, err)
			}
			// Replace stale quota evidence as soon as this blocker appears.
			// Repeated scans must leave the scheduled retry deadline intact.
			if failure := record.LastRecoveryFailure; failure != nil && failure.Error == err.Error() &&
				time.Now().Before(record.NextAttemptAt) {
				return nil
			}
			return s.deferIssueRecord(record, err)
		}
		if staleOwner && record.NextAttemptAt.IsZero() {
			return nil
		}
		blockStaleIssueClaim(&record)
		record.RecordRecoveryFailure(err, time.Now().UTC(), time.Time{})
		return s.IssueClaims.Save(record)
	}
	if !invalidRetry && record.Outcome == "error" && record.Incident != localruntime.IssueIncidentBranchRecovery &&
		strings.HasSuffix(record.FailureDetail(), legacyIssueBranchRenameFailure) {
		record.RunError = record.FailureDetail()
		record.Incident = localruntime.IssueIncidentBranchRecovery
		record.NextAttemptAt = time.Time{}
		if err := s.IssueClaims.Save(record); err != nil {
			return err
		}
	}
	// Reclassify stored rollout incidents because older classifiers accepted
	// ambiguous provisioning reports. Preserve the evidence before recovery
	// checks can replace the last error.
	if !invalidRetry && record.Outcome == "error" && record.Incident != localruntime.IssueIncidentBranchRecovery &&
		(issueExplicitRetryError(record.Incident) == "" || record.Incident == localruntime.IssueIncidentExternalRollout) {
		failure := record.FailureDetail()
		reason := failurefollowup.NonRemediableFailureReason(errors.New(failure))
		previousIncident := record.Incident
		truncated := failurefollowup.HasTruncatedErrorDetails(failure)
		var matchedLogs bool
		if truncated && s.IssueExternalPrerequisiteFromLogs != nil {
			var logReason string
			logReason, matchedLogs = s.IssueExternalPrerequisiteFromLogs(record.RequestID, failure)
			if logReason != "" {
				reason = logReason
			}
		}
		// Legacy records used Error for both terminal reports and mutable
		// recovery status. Only the terminal report can disprove a blocker.
		lowerFailure := strings.ToLower(failure)
		// Older harnesses wrapped confirmed storage errors in this diagnosis.
		// Ordinary agent reports can quote disk errors from earlier commands.
		_, reported, agentReport := strings.Cut(lowerFailure, " reported failure: ")
		legacyDiskFull := workspace.DiskFullDiagnostic(failure) &&
			(!agentReport || strings.HasPrefix(reported, "workspace storage ran out of space"))
		terminalEvidence := failure != "" && failure != issueExplicitRetryError(previousIncident) &&
			(record.RunError != "" ||
				strings.HasPrefix(lowerFailure, "codex: codex reported failure: failure:") ||
				strings.HasPrefix(lowerFailure, "claude: claude reported failure: failure:"))
		switch {
		case legacyDiskFull:
			record.Incident = localruntime.IssueIncidentWorkspaceStorage
		case reason == failurefollowup.UnmergedDependencyReason:
			record.Incident = localruntime.IssueIncidentUnmergedDependency
		case reason == failurefollowup.OpenDependencyReason:
			record.Incident = localruntime.IssueIncidentOpenDependency
		case reason == failurefollowup.HumanActionRequiredReason:
			record.Incident = localruntime.IssueIncidentHumanAction
		case reason == failurefollowup.LiveVerificationEnvironmentReason:
			record.Incident = localruntime.IssueIncidentLiveVerification
		case reason == failurefollowup.ExternalEvidencePrerequisitesReason:
			record.Incident = localruntime.IssueIncidentExternalEvidence
		case reason == failurefollowup.ExternalRolloutPrerequisitesReason:
			record.Incident = localruntime.IssueIncidentExternalRollout
		case previousIncident == localruntime.IssueIncidentExternalRollout && (matchedLogs || (!truncated && terminalEvidence)):
			record.Incident = "missing_pr"
			if record.Error == issueExplicitRetryError(previousIncident) {
				record.Error = ""
			}
		}
		if record.Incident != previousIncident ||
			(record.Incident == localruntime.IssueIncidentExternalRollout && record.RunError == "" && terminalEvidence) {
			record.RunError = failure
			if issueExplicitRetryError(record.Incident) != "" {
				record.NextAttemptAt = time.Time{}
			}
			if err := s.IssueClaims.Save(record); err != nil {
				return err
			}
		}
	}
	if stopped, err := localruntime.IssueProcessesStopped(record); err != nil || !stopped {
		if staleOwner || record.Outcome == "merged" {
			return err
		}
		if invalidRetry || record.Control == "stopped" || record.Outcome == "stopped" {
			return nil
		}
		if err == nil {
			err = errors.New("worker descendants may still be running; issue remains locked")
		}
		if record.Incident != localruntime.IssueIncidentReviewFixBudget {
			record.State = "waiting_for_worker"
			record.Error = err.Error()
		}
		record.RecordRecoveryFailure(err, time.Now().UTC(), time.Time{})
		return s.IssueClaims.Save(record)
	}
	record.ProcessGroups = nil
	record.ProcessSandboxes = nil
	record.ProcessPIDNamespace = ""
	record.ProcessUncertain = false
	now = time.Now()
	if record.UnlockPending && now.Before(record.NextUnlockAt) {
		return nil
	}
	if !allowed {
		// Clean up the owned label while preserving the recorded outcome.
		if !record.LabelAdded {
			return nil
		}
		issue := record.Run.GitHubIssue
		cleanupCtx := githubutil.WithCaller(ctx, "issue_cleanup")
		remote, err := s.latestIssueAttempt(cleanupCtx, issue.Repository, issue.Number)
		if err != nil {
			return s.deferIssueUnlock(record.ID, err)
		}
		if remote.Claim.ID != record.ID || remote.InstanceID != record.InstanceID {
			// Another owner controls the label. Drop only our cleanup intent.
			s.GitHubCooldown.CancelParkedWrites(issueUnlockWriteScope(record.ID))
			record.LabelAdded, record.UnlockPending = false, false
			return s.IssueClaims.Save(record)
		}
		if err := s.unlockIssue(cleanupCtx, &record); err != nil {
			return s.deferIssueUnlock(record.ID, err)
		}
		return nil
	}

	cooling := now.Before(record.NextAttemptAt)
	// A pending label removal has its own deadline, independent of dispatch.
	if cooling && !record.UnlockPending && !(linkedPRErr != nil && cleanupPending) {
		return nil
	}
	if !cooling && record.Outcome == localruntime.IssueChecksPending && linkedPRErr == nil && !linkedPRDeferred && !invalidRetry {
		if staleOwner || record.Control != "" || record.State == "blocked" || record.PRRecoveryBlocker != "" {
			return nil
		}
		if err := s.validateIssueCheckContinuation(ctx, record); err != nil {
			return s.deferIssueRecord(record, err)
		}
		if record.WatchedChecks != nil {
			var ready bool
			ready, err = observeChecks(ctx, &record, linkedPR)
			if err != nil || !ready {
				return err
			}
			record, err = s.IssueClaims.Load(record.ID)
			if err != nil || record.PRMerged() {
				return err
			}
		}
		lock.Close()
		lock = nil
		return s.submitIssueCheckContinuation(ctx, record)
	}
	// Recovery starts admission work with the ownership lookup, before
	// resumeIssueAdmission takes over the reservation.
	if !cooling && !workerRecorded && (record.State == "reserving" || record.State == "retry_wait") &&
		record.Control == "" && record.ExecutionAgentAttempts == nil && s.setIssueClaimSetup(record.ID) {
		defer s.setIssueClaimSetup("")
	}
	issue := record.Run.GitHubIssue
	remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
	if err != nil {
		if record.UnlockPending {
			return s.deferIssueUnlock(record.ID, err)
		}
		return s.deferIssueRecord(record, err)
	}
	if staleOwner && (remote.Claim.ID != record.ID || remote.InstanceID != record.InstanceID) {
		return nil
	}
	resumingNewIntent := record.Outcome == "" && !record.RemoteRecorded && remote.Claim.Attempt < issue.Claim.Attempt
	if remote.Claim.ID != "" && !resumingNewIntent && (remote.Claim.ID != record.ID || remote.InstanceID != record.InstanceID) {
		s.releaseIssueWritesAfterOwnershipLoss(record.ID)
		if isUnadmittedWorkflowIssue(record) {
			blockObservedWorkflowIssue(&record)
			return s.IssueClaims.Save(record)
		}
		record.State = "blocked"
		record.Error = "ownership changed; explicit recovery required"
		return s.IssueClaims.Save(record)
	}
	if record.RemoteRecorded && remote.Claim.ID == "" {
		s.releaseIssueWritesAfterOwnershipLoss(record.ID)
		record.State = "blocked"
		record.Error = "remote ownership record is missing; explicit recovery required"
		return s.IssueClaims.Save(record)
	}
	if workerRecorded {
		if record.StoppedAt.IsZero() {
			record.StoppedAt = time.Now().UTC()
			record.Outcome = "interrupted"
			if !invalidRetry {
				record.Incident = "interrupted"
				if !staleOwner {
					record.Error = "worker exited before recording its outcome"
				}
			}
		}
		record.UnlockPending = record.LabelAdded
	}
	if (record.Outcome == "interrupted" || record.Outcome == "stopped") && record.ExecutionAgentAttempts != nil {
		// Persist the outcome before removing the reserve. A missing
		// reserve on an unfinished execution signals journal exhaustion.
		if err := s.IssueClaims.Save(record); err != nil {
			return fmt.Errorf("persist issue outcome before releasing execution reserve: %w", err)
		}
		if err := s.IssueClaims.ReleaseExecutionReserve(record.ID); err != nil {
			return fmt.Errorf("release issue execution reserve: %w", err)
		}
		record.ExecutionAgentAttempts = nil
	}
	// Unlock must remain possible even if PR lookup or settings are unavailable.
	if record.UnlockPending && remote.Claim.ID == record.ID {
		if err := s.unlockIssue(ctx, &record); err != nil {
			return s.deferIssueUnlock(record.ID, err)
		}
		if record.Incident == invalidIssueRetryIncident {
			return linkedPRErr
		}
	}
	if linkedPRErr != nil {
		return linkedPRErr
	}
	if linkedPRDeferred || cooling || record.Fulfilled() || record.PRRecoveryBlocker != "" || requiresExplicitRecovery {
		return nil
	}
	if app.IsWorkflowPRMetadataFailure(record.FailureDetail()) ||
		(record.PRVerification == "" && record.Outcome != "" && record.Outcome != "completed" && record.Outcome != workflow.OutcomeReviewPending &&
			record.Run.Workflow != nil && record.Run.Workflow.ResumePRURL != "") {
		failure := record.FailureDetail()
		record.State = "blocked"
		record.Error = failure
		record.NextAttemptAt = time.Time{}
		return s.IssueClaims.Save(record)
	}
	// Branch conflicts need explicit recovery with evidence from the saved
	// workspace before a matching PR can fulfill the claim.
	ownsBranch := remote.Claim.ID == record.ID && record.BranchReserved
	if (ownsBranch || record.Outcome == "") && !requiresIssueBranchRecovery(record) {
		pr := linkedPR
		if knownPR == "" {
			pr, err = s.findIssuePR(ctx, issue)
			if err != nil {
				return s.deferIssueRecord(record, err)
			}
		}
		if err := pr.recoveryBlocker(issue); err != nil {
			if record.Outcome == "" {
				return s.deferIssueRecord(record, err)
			}
			if err := s.recordIssuePRBlocker(&record, pr, err); err != nil {
				return err
			}
			s.deferLinkedIssuePRPoll(record.ID, pr.URL)
			return nil
		}
		if ownsBranch && pr.URL != "" && !pr.Closed && pr.BaseBranch == issue.Claim.BaseBranch && !pr.resumesVerification(record) {
			if pr.Merged {
				return s.recordMergedIssuePR(ctx, record, pr)
			}
			if record.Outcome == "interrupted" {
				if err := s.verifyRecoveredIssuePR(ctx, record, pr); err != nil {
					return s.deferIssueRecord(record, err)
				}
			}
			return s.recordVerifiedIssuePR(&record, pr)
		}
	}
	if record.State == localruntime.IssueStateMergedUnverified {
		return nil
	}
	// A restored owner can finalize a stopped attempt. Dispatch still requires
	// an explicit retry.
	if staleOwner {
		return s.IssueClaims.Save(record)
	}
	if record.Incident == localruntime.IssueIncidentBranchRecovery {
		action := record.FailureDetail()
		if strings.HasSuffix(action, legacyIssueBranchRenameFailure) {
			action = fmt.Sprintf("%s: reconcile %q and its existing pull request, then use Recover / retry",
				app.ErrIssueBranchRecovery, issue.Claim.Branch)
		}
		blockIssueBranchRecovery(&record, action)
		return s.IssueClaims.Save(record)
	}
	if record.Outcome != "" && record.Incident == "" {
		record.Incident = "missing_pr"
	}
	policy := s.IssueRecovery.Defaults()
	explicitRetryError := issueExplicitRetryError(record.Incident)
	if record.Control != "" || record.Outcome == "stopped" || record.Outcome == "no_changes" ||
		explicitRetryError != "" || record.AgentAttempts >= policy.MaxAttempts || issueRunFailures(record) >= policy.MaxAttempts {
		record.State = "blocked"
		switch {
		case record.Outcome == "stopped":
			record.Error = "stopped by operator; explicit resume required"
		case record.Outcome == "no_changes":
			record.Error = "no PR produced; review no-change evidence before retrying"
		case explicitRetryError != "":
			record.Error = explicitRetryError
			record.NextAttemptAt = time.Time{}
		case issueRunFailures(record) >= policy.MaxAttempts:
			record.Error = "workflow retry budget exhausted; explicit retry or deployed fix required"
		default:
			record.Error = "agent retry budget exhausted; explicit retry or deployed fix required"
		}
		if record.Control != "" {
			record.Error = "operator " + record.Control + "; explicit resume required"
		}
		return s.IssueClaims.Save(record)
	}
	settings, enabled, err := s.workflowIssueSettings(record.Run)
	if err != nil {
		return s.deferIssueRecord(record, err)
	}
	if !enabled {
		s.GitHubCooldown.CancelParkedWrites(issueAdmissionWriteScope(record.ID))
		record.State = "blocked"
		record.Error = "automatic issue retry requires an enabled workflow"
		record.NextAttemptAt = time.Time{}
		return s.IssueClaims.Save(record)
	}
	if strings.TrimSpace(record.Run.Prompt) == "" {
		return s.deferIssueRecord(record, errIssueRetryMissingPrompt)
	}
	if record.Outcome != "" && record.NextAttemptAt.IsZero() {
		record.RecordTaskFailure(now)
		record.State = "retry_wait"
		record.NextAttemptAt = time.Now().Add(policy.RetryDelay(record.ID, issueRetryFailures(record)))
		return s.IssueClaims.Save(record)
	}
	if s.IssueReady != nil {
		if err := s.IssueReady(ctx); err != nil {
			return s.deferIssueRecord(record, err)
		}
	}
	if record.Outcome == "" && s.CheckIssueApprovalPolicy != nil {
		if err := s.CheckIssueApprovalPolicy(ctx, record.Run); err != nil {
			return s.deferIssueRecord(record, err)
		}
	}
	lock.Close()
	lock = nil
	if record.Outcome == "" {
		if record.BranchReserved {
			exists, err := s.issueBranchExists(ctx, issue.Repository, issue.Claim.Branch)
			if err != nil {
				return s.deferIssueRecord(record, err)
			}
			if !exists {
				return s.deferIssueRecord(record, missingReservedIssueRef(issue.Claim.Branch))
			}
		}
		var fresh GitHubIssue
		fresh, err = s.fetchOpenIssueForRetry(ctx, issue.Repository, issue.Number)
		if err != nil {
			return s.deferIssueRecord(record, err)
		}
		var login string
		login, err = s.issueGitHubLogin(ctx)
		if err != nil {
			return s.deferIssueRecord(record, err)
		}
		// Our durable claim may already have applied its own exclusion label.
		// Only ignore that label, never a newly configured exclusion label.
		if record.LabelAdded {
			labels := make([]GitHubIssueLabel, 0, len(fresh.Labels))
			for _, label := range fresh.Labels {
				if !strings.EqualFold(label.Name, issue.Claim.ExclusionLabel) {
					labels = append(labels, label)
				}
			}
			fresh.Labels = labels
		}
		if reason := issueEligibilityReason(fresh, settings, login); reason != "" {
			return s.deferIssueRecord(record, fmt.Errorf("issue is ineligible: %s", reason))
		}
		if record.IssueNodeID == "" {
			record, err = s.prepareObservedIssue(ctx, record, settings, login)
			if err != nil {
				return s.deferIssueRecord(record, err)
			}
		}
		if record.ReservationSHA == "" {
			ref := issue.Claim.BaseBranch
			if record.BranchReserved {
				ref = issue.Claim.Branch
			}
			record.ReservationSHA, err = s.issueBranchSHA(ctx, issue.Repository, ref)
			if errors.Is(err, errIssueBranchNotFound) {
				if record.BranchReserved {
					return s.deferIssueRecord(record, missingReservedIssueRef(ref))
				}
				return s.deferIssueRecord(record, fmt.Errorf("%w: base branch %q not found; restore it before retrying", app.ErrIssueBranchRecovery, ref))
			}
			if err != nil {
				return s.deferIssueRecord(record, err)
			}
			if err := s.IssueClaims.Save(record); err != nil {
				return err
			}
		}
		if policy := record.Run.Workflow; policy != nil && !policy.IsDefaultExecution() {
			err := s.Workflows.ReserveIssueAdmission(policy.EventID, policy.ID)
			if errors.Is(err, workflow.ErrActivationNotFound) {
				err = s.prepareWorkflowIssueRecovery(record.Run, "")
			}
			if err != nil {
				if errors.Is(err, workflow.ErrTaskCapReached) {
					return nil
				}
				return s.deferIssueRecord(record, err)
			}
		}
		_, err = s.resumeIssueAdmission(ctx, record, s.issueRetrySubmitter())
	} else {
		_, _, err = s.recoverIssueClaimWithRun(ctx, issue.Repository, issue.Number, remote, s.issueRetrySubmitter(), true, nil)
	}
	if err != nil {
		if errors.Is(err, workflow.ErrTaskCapReached) {
			// The claim is already due. Leave its retry budget and deadline
			// intact so the next recovery pass can use a newly freed slot.
			return nil
		}
		var deferred *issueAdmissionDeferredError
		if errors.As(err, &deferred) {
			return err
		}
		return s.deferIssueRecord(record, err)
	}
	return nil
}

func (s Server) finishTimedOutIssue(ctx context.Context, record localruntime.IssueClaimRecord) error {
	var lookupErr error
	if prURL, err := s.resolveIssuePR(record); err != nil {
		lookupErr = err
	} else if prURL != "" && !s.linkedIssuePRDeferred(record.ID, prURL) {
		s.deferLinkedIssuePRPoll(record.ID, prURL)
		if allowed, err := s.RepositoryAllowed(ctx, record.Run.GitHubIssue.Repository); err != nil {
			lookupErr = err
		} else if allowed {
			pr, err := s.linkedIssuePR(ctx, record.Run.GitHubIssue.Repository, prURL)
			if err == nil && pr.Merged {
				return s.recordMergedIssuePR(ctx, record, pr)
			}
			lookupErr = err
		}
	}
	if task, ok := s.Broker.Task(record.RequestID); ok && task.Status != "stopped" {
		s.Broker.recordRetainedIssueStop(record.RequestID, record.PRURL, record.TimeoutReason)
	}
	if policy := record.Run.Workflow; s.Workflows != nil && policy != nil && !policy.IsDefaultExecution() && !policy.DetachedReview {
		lookupErr = errors.Join(lookupErr, s.Workflows.ExpireTask(policy.EventID, record.RequestID, record.TimeoutReason, record.StoppedAt))
	}
	var diagnosisErr error
	if s.DiagnoseIssueTimeout != nil {
		diagnosisErr = s.DiagnoseIssueTimeout(record)
	}
	diagnosisErr = errors.Join(lookupErr, diagnosisErr)
	if stopped, err := localruntime.IssueProcessesStopped(record); !stopped || err != nil {
		return errors.Join(diagnosisErr, err)
	}
	if record.ExecutionAgentAttempts != nil {
		if err := s.IssueClaims.ReleaseExecutionReserve(record.ID); err != nil {
			return errors.Join(diagnosisErr, err)
		}
		if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
			current.ExecutionAgentAttempts = nil
			return nil
		}); err != nil {
			return errors.Join(diagnosisErr, err)
		}
		record.ExecutionAgentAttempts = nil
	}
	if !record.UnlockPending || s.Broker.now().Before(record.NextUnlockAt) {
		return diagnosisErr
	}
	if err := s.IssueClaims.CheckOwner(record.InstanceID); err != nil {
		return errors.Join(diagnosisErr, err)
	}
	issue := record.Run.GitHubIssue
	remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
	if err == nil {
		if remote.Claim.ID == record.ID && remote.InstanceID == record.InstanceID {
			err = s.unlockIssue(ctx, &record)
		} else {
			record.LabelAdded, record.UnlockPending = false, false
			err = s.IssueClaims.Save(record)
		}
	}
	if err != nil {
		return errors.Join(diagnosisErr, s.deferIssueUnlock(record.ID, err))
	}
	return diagnosisErr
}

// restoreDraftVerification consumes the coordinator's durable refresh request
// under the issue control lock, after the worker has saved its outcome.
func (s Server) restoreDraftVerification(record localruntime.IssueClaimRecord) (localruntime.IssueClaimRecord, error) {
	policy := record.Run.Workflow
	if s.Workflows == nil || policy == nil || policy.IsDefaultExecution() || record.Outcome != "completed" ||
		record.PRURL == "" || record.PRMerged() || record.PRAlreadyMerged || record.Control != "" {
		return record, nil
	}
	runs, err := s.Workflows.Runs()
	if err != nil {
		return record, err
	}
	for _, run := range runs {
		if run.ID != policy.EventID || run.RequestID != record.RequestID || run.LinkedPRURL() != record.PRURL ||
			run.Outcome == nil || !run.Outcome.DraftReviewRefresh {
			continue
		}
		err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
			if !current.PRMerged() && !current.PRAlreadyMerged && current.Control == "" && current.Outcome == "completed" {
				verification := stringsx.FirstNonEmpty(current.PRVerification, current.CompletedPRVerification)
				if verification == "" {
					// Older claims cleared their verifier instructions after success.
					verification = "Verify the submitted clean review and configured PR checks on the published head. " +
						"Re-evaluate the issue's acceptance criteria and any base-sensitive evidence for this patch against the current base.\n\n" + current.Run.Prompt
				}
				current.PRVerification, current.CompletedPRVerification = verification, verification
				current.State, current.Outcome = "retry_wait", workflow.OutcomeReviewPending
				current.ReviewHead = ""
				current.VerifiedAt = time.Time{}
				current.NextAttemptAt = time.Now().UTC()
				current.RunError, current.Error = run.Outcome.Reason, run.Outcome.Reason
			}
			record = *current
			return nil
		})
		return record, err
	}
	return record, nil
}

func (s Server) validateIssueCheckContinuation(ctx context.Context, record localruntime.IssueClaimRecord) error {
	if record.Run.Workflow != nil {
		_, enabled, err := s.workflowIssueSettings(record.Run)
		if err != nil {
			return err
		}
		if !enabled {
			return fmt.Errorf("check verification paused until the originating workflow is enabled with its original policy")
		}
	}
	if err := s.ValidateIssueOwnership(ctx, record.Run); err != nil {
		return err
	}
	if strings.TrimSpace(record.Run.Prompt) == "" {
		return errIssueRetryMissingPrompt
	}
	issue := record.Run.GitHubIssue
	_, err := s.fetchOpenIssueForRetry(ctx, issue.Repository, issue.Number)
	return err
}

func (s Server) issueCheckTimingAttempt(ctx context.Context, requestID string) string {
	if task, ok := s.Broker.Task(requestID); ok && task.TimingAttempt != "" {
		return task.TimingAttempt
	}
	// The worker's timing history survives a daemon restart.
	if s.LoadTaskTiming != nil {
		spans, _ := s.LoadTaskTiming(ctx, requestID)
		for i := len(spans) - 1; i >= 0; i-- {
			if spans[i].Stage == tasktiming.Queue {
				return spans[i].Attempt
			}
		}
	}
	return "retained-checks"
}

func (s Server) observeIssueChecks(ctx context.Context, record *localruntime.IssueClaimRecord, pr issuePullRequest) (bool, error) {
	if pr.URL == "" || pr.HeadSHA == "" {
		return false, s.deferIssueRecord(*record, fmt.Errorf("%w: linked pull request head was missing", app.ErrChecksUnavailable))
	}
	scope := *record.WatchedChecks
	if scope.Head != pr.HeadSHA {
		// Check names from the previous commit are not evidence on this head.
		scope = githubutil.WatchedChecks{Head: pr.HeadSHA}
	}
	h := app.New(s.GitHubIssueRunner)
	h.GitHubCooldown = s.GitHubCooldown
	h.ResumeIssueWorkspace = true
	h.CheckAccessRetryUsed = record.CheckAccessRetryUsed
	attempt := s.issueCheckTimingAttempt(ctx, record.RequestID)
	span := tasktiming.Start(attempt, rand.Text(), tasktiming.Checks, time.Now())
	scope, merged, err := h.ObserveIssueChecks(ctx, pr.URL, scope)
	now := time.Now().UTC()
	span.End(now).Write(s.logf, record.RequestID)
	if merged {
		// Read the merge receipt before settling the claim.
		pr, err := s.linkedIssuePR(ctx, record.Run.GitHubIssue.Repository, pr.URL)
		if err != nil {
			return false, s.deferIssueRecord(*record, err)
		}
		if !pr.Merged {
			return false, s.deferIssueRecord(*record, fmt.Errorf("%w: waiting for the pull request merge receipt", app.ErrChecksUnavailable))
		}
		return false, s.recordMergedIssuePR(ctx, *record, pr)
	}
	var wait *app.WatchedChecksWait
	if errors.As(err, &wait) && wait.Cause == nil && wait.Missing == "" {
		record.WatchedChecks = &wait.Scope
		record.NextAttemptAt = now.Add(localruntime.WatchedChecksRetryDelay)
		record.Error = fmt.Sprintf("Waiting for watched GitHub checks. Retry after %s.", record.NextAttemptAt.Format(time.RFC3339))
		if err := s.IssueClaims.Save(*record); err != nil {
			return false, err
		}
		s.logf("task request_id=%s stage=checks status=waiting action=wait_for_github_checks reviewed_head=%q pending_checks=%q last_github_refresh=%q next_poll_s=%d",
			record.RequestID, scope.Head, strings.Join(wait.Pending, ", "), now.Format(time.RFC3339), int(localruntime.WatchedChecksRetryDelay/time.Second))
		return false, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !errors.Is(err, app.ErrChecksUnavailable) && issueGitHubRetryAt(err).IsZero() {
			return false, s.deferIssueRecord(*record, fmt.Errorf("%w: %w", errTerminalIssueCheckObservation, err))
		}
		s.logf("task request_id=%s stage=checks status=waiting action=check_observation_deferred reviewed_head=%q",
			record.RequestID, scope.Head)
		return false, s.deferIssueRecord(*record, err)
	}
	s.logf("task request_id=%s stage=checks status=waiting action=continue_after_github_checks reviewed_head=%q last_github_refresh=%q",
		record.RequestID, scope.Head, now.Format(time.RFC3339))
	record.WatchedChecks = &scope
	if err := s.IssueClaims.Save(*record); err != nil {
		return false, err
	}
	return true, nil
}

func (s Server) submitIssueCheckContinuation(ctx context.Context, record localruntime.IssueClaimRecord) error {
	submit := s.issueRetrySubmitter()
	if submit == nil {
		return s.deferIssueRecord(record, fmt.Errorf("issue submission is unavailable"))
	}
	body, err := json.Marshal(record.Run)
	if err == nil {
		_, err = submit(ctx, body)
	}
	if err != nil {
		return s.deferIssueRecord(record, err)
	}
	return nil
}

// RecordWorkflowMerge records the duration after the durable issue receipt is saved.
func (s *Server) RecordWorkflowMerge(run workflow.Run, mergedAt time.Time) error {
	if s.Broker == nil || run.Item.Kind != "issue" || run.RequestID == "" || mergedAt.IsZero() {
		return nil
	}
	var startedAt time.Time
	if run.StartedAt != nil {
		startedAt = *run.StartedAt
	}
	s.Broker.recordRecoveredIssueMerge(run.RequestID, startedAt, mergedAt)
	return nil
}

func (s Server) recordVerifiedIssuePR(record *localruntime.IssueClaimRecord, pr issuePullRequest) error {
	record.PRURL = pr.URL
	record.PRTitle = strings.TrimSpace(pr.Title)
	record.VerifiedAt = time.Now().UTC()
	record.State = "fulfilled"
	record.Error = ""
	record.NextAttemptAt = time.Time{}
	if err := s.IssueClaims.Save(*record); err != nil {
		return err
	}
	s.publishVerifiedIssuePR(*record)
	return nil
}

func (s Server) recordMergedIssuePR(ctx context.Context, record localruntime.IssueClaimRecord, pr issuePullRequest) error {
	if err := s.saveObservedIssueMerge(record, pr); err != nil {
		return err
	}
	record, err := s.IssueClaims.Load(record.ID)
	if err != nil {
		return err
	}
	if err := s.recordIssueMergeTiming(record); err != nil {
		return err
	}
	return s.finishMergedIssue(ctx, record)
}

func (s Server) recordIssueMergeTiming(record localruntime.IssueClaimRecord) error {
	if s.Broker == nil || record.RequestID == "" {
		return nil
	}
	startedAt := record.WorkflowStartedAt
	if policy := record.Run.Workflow; startedAt.IsZero() && policy != nil && !policy.IsDefaultExecution() && s.Workflows != nil {
		startedAt, _ = s.Workflows.ActivationStartedAt(policy.EventID)
		if !startedAt.IsZero() {
			if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
				current.WorkflowStartedAt = startedAt
				return nil
			}); err != nil {
				return err
			}
		}
	}
	if startedAt.IsZero() {
		startedAt = record.StartedAt
	}
	completedAt := record.MergeCompletedAt
	if completedAt.IsZero() {
		completedAt = record.MergeHistoryTime()
	}
	s.Broker.recordRecoveredIssueMerge(record.RequestID, startedAt, completedAt)
	return nil
}

func (s Server) knownIssuePR(record localruntime.IssueClaimRecord) string {
	if record.PRURL != "" {
		return record.PRURL
	}
	if task, ok := s.Broker.Task(record.RequestID); ok && task.PRURL != "" {
		return task.PRURL
	}
	if record.Run.Workflow != nil {
		return record.Run.Workflow.ResumePRURL
	}
	return ""
}

func (s Server) linkedIssuePRDeferred(claimID, prURL string) bool {
	s.issueAutomation.mu.Lock()
	defer s.issueAutomation.mu.Unlock()
	return s.Broker.now().Before(s.issueAutomation.linkedPRPollAfter[claimID+" "+strings.ToLower(prURL)])
}

func (s Server) deferLinkedIssuePRPoll(claimID, prURL string) {
	s.issueAutomation.mu.Lock()
	defer s.issueAutomation.mu.Unlock()
	if s.issueAutomation.linkedPRPollAfter == nil {
		s.issueAutomation.linkedPRPollAfter = make(map[string]time.Time)
	}
	s.issueAutomation.linkedPRPollAfter[claimID+" "+strings.ToLower(prURL)] = s.Broker.now().Add(retainedIssuePRPollInterval)
}

func (s Server) recordIssuePRBlocker(record *localruntime.IssueClaimRecord, pr issuePullRequest, cause error) error {
	blocker := ""
	if cause != nil {
		blocker = cause.Error()
	}
	shouldRecordFailure := func(current *localruntime.IssueClaimRecord) bool {
		if cause == nil || current.Control == "stopped" || current.Outcome == "stopped" {
			return false
		}
		failure := current.LastRecoveryFailure
		return current.PRRecoveryBlocker != blocker || failure == nil || failure.Disposition != "blocked" || failure.Error != blocker
	}
	if record.PRRecoveryBlocker == blocker && !shouldRecordFailure(record) {
		return nil
	}
	record.PRRecoveryBlocker = blocker
	return s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
		if !current.PRMerged() {
			if shouldRecordFailure(current) {
				current.RecordRecoveryFailure(cause, time.Now().UTC(), time.Time{})
			}
			current.PRRecoveryBlocker = blocker
			if blocker != "" && current.PRURL == "" {
				current.PRURL = pr.URL
			}
		}
		return nil
	})
}

// Resolve the workflow journal outside claim updates. Workflow merge callbacks
// write the claim while holding the journal lock.
func (s Server) resolveIssuePR(record localruntime.IssueClaimRecord) (string, error) {
	known := s.knownIssuePR(record)
	policy := record.Run.Workflow
	if known != "" || policy == nil || policy.EventID == "" || s.Workflows == nil || record.PRMerged() {
		return known, nil
	}
	runs, err := s.Workflows.Runs()
	if err != nil {
		return "", fmt.Errorf("read workflow journal for linked issue pull request: %w", err)
	}
	for _, run := range runs {
		if run.ID == policy.EventID && run.Item.Kind == "issue" &&
			(run.RequestID == "" || run.RequestID == record.RequestID) {
			return run.LinkedPRURL(), nil
		}
	}
	return "", nil
}

// Read any visible checkpoint before writing the claim. Workflow callbacks
// already carry their receipt and call saveMergedIssuePR with the journal locked.
func (s Server) saveObservedIssueMerge(record localruntime.IssueClaimRecord, pr issuePullRequest) error {
	if policy := record.Run.Workflow; record.MergeCompletedAt.IsZero() && policy != nil &&
		!policy.IsDefaultExecution() && policy.EventID != "" && s.Workflows != nil {
		runs, starts, _, _ := s.Workflows.RunsAndActivationTimes()
		for _, run := range runs {
			if run.ID == policy.EventID && run.RequestID == record.RequestID && run.PRMergeConfirmed() &&
				strings.EqualFold(run.LinkedPRURL(), pr.URL) {
				pr.CompletedAt = run.MergeCompletionTime()
				pr.WorkflowStartedAt = starts[run.ID]
				break
			}
		}
	}
	return s.saveMergedIssuePR(record, pr, "", false)
}

func (s Server) saveMergedIssuePR(record localruntime.IssueClaimRecord, pr issuePullRequest, reviewDetail string, mergedByApp bool) error {
	err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
		if known := s.knownIssuePR(*current); known != "" && !strings.EqualFold(known, pr.URL) {
			return fmt.Errorf("merged pull request does not match the issue task's linked pull request")
		}
		current.PRURL = pr.URL
		if title := strings.TrimSpace(pr.Title); title != "" {
			current.PRTitle = title
		}
		if !pr.MergedAt.IsZero() {
			current.PRMergedAt = pr.MergedAt
		}
		if current.MergeCompletedAt.IsZero() {
			current.MergeCompletedAt = pr.CompletedAt
		}
		if current.WorkflowStartedAt.IsZero() {
			current.WorkflowStartedAt = pr.WorkflowStartedAt
		}
		if policy := current.Run.Workflow; current.StartedAt.IsZero() && current.WorkflowStartedAt.IsZero() &&
			(policy == nil || policy.IsDefaultExecution()) {
			if task, ok := s.Broker.Task(current.RequestID); ok {
				current.StartedAt = parseTimeOrZero(task.StartedAt)
			}
		}
		current.PRMergedByApp = current.PRMergedByApp || mergedByApp
		current.PRAlreadyMerged = true
		current.Outcome = "completed"
		current.Incident = ""
		if reviewDetail != "" {
			current.ReviewDetail = reviewDetail
		}
		current.PRRecoveryBlocker = ""
		if !current.PRMerged() {
			current.UnlockPending = current.LabelAdded
			current.State = localruntime.IssueStateMerged
			if current.PRVerification != "" {
				current.RunError = current.FailureDetail()
				current.VerifiedAt = time.Time{}
				current.State = localruntime.IssueStateMergedUnverified
				current.Error = mergedUnverifiedIssueError
			} else if current.VerifiedAt.IsZero() {
				current.VerifiedAt = time.Now().UTC()
			}
		}
		current.NextAttemptAt = time.Time{}
		return nil
	})
	if err == nil {
		s.Broker.notifyIssueTaskUpdate()
	}
	return err
}

func (s Server) confirmMergedIssueWorkerStopped(ctx context.Context, record localruntime.IssueClaimRecord) (int, error) {
	lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if lock == nil {
		return http.StatusConflict, errors.New("stop the active worker and its subprocesses before confirming termination")
	}
	defer lock.Close()
	record, err = s.IssueClaims.Load(record.ID)
	if err != nil {
		return http.StatusServiceUnavailable, err
	}
	if !record.PRMerged() {
		return http.StatusConflict, errors.New("issue task pull request merge is not confirmed")
	}
	if err := s.IssueClaims.CheckOwner(record.InstanceID); err != nil {
		return http.StatusConflict, err
	}
	record.LegacyProcessStopConfirmed = true
	quiesced, err := s.issueProcessProbe.MergeProcessesQuiesced(record)
	if err != nil {
		return http.StatusConflict, err
	}
	if !quiesced {
		return http.StatusConflict, errors.New("worker termination is not confirmed; inspect subprocesses in the worker's PID namespace")
	}
	if err := s.IssueClaims.Save(record); err != nil {
		return http.StatusServiceUnavailable, err
	}
	if err := s.finishMergedIssue(ctx, record); err != nil {
		return http.StatusBadGateway, err
	}
	return http.StatusOK, nil
}

func (s Server) finishMergedIssue(ctx context.Context, record localruntime.IssueClaimRecord) (err error) {
	s.GitHubCooldown.CancelParkedWrites(issueAdmissionWriteScope(record.ID))
	if s.Workflows != nil && record.Run.Workflow != nil && !record.Run.Workflow.IsDefaultExecution() {
		defer func() {
			if latest, loadErr := s.IssueClaims.Load(record.ID); loadErr == nil {
				record.PRMergedAt = latest.PRMergedAt
			}
			err = errors.Join(err, s.Workflows.ObserveIssueMerge(record.Run.Workflow.EventID, record.RequestID, record.PRURL, record.PRMergedAt))
		}()
	}
	s.publishVerifiedIssuePR(record)
	task, ok := s.Broker.Task(record.RequestID)
	markMerged := ok && task.Status != "merged" && (task.PRURL == "" || strings.EqualFold(task.PRURL, record.PRURL))
	if markMerged && !isCompletedTaskStatus(task.Status) {
		s.cancelMergedIssueWorker(record.RequestID)
	}
	if markMerged || record.ExecutionAgentAttempts != nil || record.LabelAdded || record.UnlockPending {
		if quiesced, err := s.issueProcessProbe.MergeProcessesQuiesced(record); err != nil || !quiesced {
			return err
		}
	}
	if markMerged {
		mergedAt := formatTimeOrEmpty(record.PRMergedAt)
		task.PRURL = record.PRURL
		s.Broker.RecordReleaseFromTask(task, mergedAt)
		if err := s.Broker.MarkTaskPRMerged(record.RequestID, mergedAt); err == nil && record.Fulfilled() {
			cleanupMergedTask(ctx, s.Broker, s.CleanupMergedTask, s.logf, task)
		}
	}
	defer func() {
		err = errors.Join(err, s.backfillIssueReleaseMergeTime(ctx, record))
	}()
	if record.ExecutionAgentAttempts != nil {
		if err := s.IssueClaims.ReleaseExecutionReserve(record.ID); err != nil {
			return err
		}
		record.ExecutionAgentAttempts = nil
		if err := s.IssueClaims.Save(record); err != nil {
			return err
		}
	}
	if (!record.LabelAdded && !record.UnlockPending) || time.Now().Before(record.NextUnlockAt) {
		return nil
	}
	if err := s.IssueClaims.CheckOwner(record.InstanceID); err != nil {
		if errors.Is(err, localruntime.ErrIssueOwnershipChanged) {
			s.GitHubCooldown.CancelParkedWrites(issueUnlockWriteScope(record.ID))
			return nil
		}
		return err
	}
	issue := record.Run.GitHubIssue
	ctx = githubutil.WithCaller(ctx, "issue_cleanup")
	remote, err := s.latestIssueAttempt(ctx, issue.Repository, issue.Number)
	if err != nil {
		return s.deferIssueUnlock(record.ID, err)
	}
	if remote.Claim.ID != record.ID || remote.InstanceID != record.InstanceID {
		s.GitHubCooldown.CancelParkedWrites(issueUnlockWriteScope(record.ID))
		record.LabelAdded, record.UnlockPending = false, false
		return s.IssueClaims.Save(record)
	}
	if err := s.unlockIssue(ctx, &record); err != nil {
		return s.deferIssueUnlock(record.ID, err)
	}
	return nil
}

func (s Server) backfillIssueReleaseMergeTime(ctx context.Context, record localruntime.IssueClaimRecord) error {
	// Terminal cleanup can finish before GitHub's timestamp becomes available.
	// Retry optional metadata within the task history retention window.
	if record.PRMergedAt.IsZero() && record.PRURL != "" &&
		s.Broker.now().Sub(record.MergeHistoryTime()) < defaultClosedTaskRetention &&
		!s.linkedIssuePRDeferred(record.ID, record.PRURL) {
		s.deferLinkedIssuePRPoll(record.ID, record.PRURL)
		repo := record.Run.GitHubIssue.Repository
		if allowed, err := s.RepositoryAllowed(ctx, repo); err == nil && allowed {
			if pr, err := s.linkedIssuePR(ctx, repo, record.PRURL); err == nil && pr.Merged && !pr.MergedAt.IsZero() {
				if err := s.saveMergedIssuePR(record, pr, "", false); err != nil {
					return err
				}
				record.PRMergedAt = pr.MergedAt
			}
		}
	}
	s.Broker.backfillReleaseMergeTime(record.RequestID, record.PRURL, record.PRMergedAt)
	return s.recordIssueMergeTiming(record)
}

func (s Server) cancelMergedIssueWorker(requestID string) {
	if s.CancelMergedTask != nil {
		s.CancelMergedTask(requestID)
	}
}

func (s Server) publishVerifiedIssuePR(record localruntime.IssueClaimRecord) {
	if s.Broker != nil {
		s.Broker.recordVerifiedTaskPR(record.RequestID, verifiedTaskPR{
			URL: record.PRURL, Title: record.PRTitle, VerifiedAt: record.VerifiedAt,
		})
	}
}

// ValidateIssueOwnership fences harness-controlled execution and publication.
// Agent subprocesses also retain the local lock; recovery never steals their
// claim merely because the daemon or a heartbeat disappeared.
func (s Server) ValidateIssueOwnership(ctx context.Context, run config.Config) error {
	if run.GitHubIssue == nil || run.GitHubIssue.Claim == nil {
		return nil
	}
	issue := run.GitHubIssue
	if s.IssueClaims != nil {
		record, err := s.IssueClaims.Load(issue.Claim.ID)
		if err != nil {
			return err
		}
		if record.PRMerged() {
			return errors.New("issue task pull request is already merged")
		}
	}
	remote, err := s.latestIssueAttempt(githubutil.WithCaller(ctx, "issue_ownership"), issue.Repository, issue.Number)
	if err != nil {
		return err
	}
	if remote.Claim.ID != issue.Claim.ID || remote.InstanceID != s.instanceID() {
		return localruntime.ErrIssueOwnershipChanged
	}
	return nil
}

// Count a terminal outcome once per claim. Each automatic successor carries
// the previous count, including runs that never reached the agent step.
func issueRunFailures(record localruntime.IssueClaimRecord) int {
	if record.Fulfilled() || record.PRMerged() || record.PRAlreadyMerged {
		return 0
	}
	failures := record.PriorRunFailures
	if record.Incident == localruntime.IssueIncidentWorkspaceStorage || record.Incident == localruntime.IssueIncidentReviewFixBudget ||
		isDraftReviewRefresh(record) {
		return failures
	}
	switch record.Outcome {
	case "error", "completed", "no_changes", workflow.OutcomeReviewPending:
		failures++
	case "interrupted":
		if record.Incident != "service_shutdown" {
			failures++
		}
	}
	return failures
}

func isDraftReviewRefresh(record localruntime.IssueClaimRecord) bool {
	if record.Outcome != workflow.OutcomeReviewPending {
		return false
	}
	if record.DraftReviewRefresh {
		return true
	}
	// Coordinator refreshes and older worker records store a canonical reason.
	switch strings.TrimPrefix(record.RunError, "pr_verification: ") {
	case githubutil.ErrReviewHeadChanged.Error(), githubutil.ErrReviewBaseChanged.Error(),
		app.ErrDraftBaseChanged.Error(), app.ErrDraftBaseMetadataPending.Error(), app.ErrDraftConflictPending.Error():
		return true
	default:
		return false
	}
}

func issueRetryFailures(record localruntime.IssueClaimRecord) int {
	return max(record.AgentAttempts, record.Failures+issueRunFailures(record))
}

func issueGitHubRetryAt(cause error) time.Time {
	var rate *githubutil.RateLimitError
	var writePacing *githubutil.WritePacingError
	var readPacing *githubutil.ReadPacingError
	switch {
	case errors.As(cause, &rate):
		return rate.RetryAt
	case errors.As(cause, &writePacing):
		return writePacing.RetryAt
	case errors.As(cause, &readPacing):
		return readPacing.RetryAt
	default:
		return time.Time{}
	}
}

func (s Server) scheduleIssueRetry(record *localruntime.IssueClaimRecord, cause error) {
	now := time.Now().UTC()
	record.LastRecoveryError = cause.Error()
	record.LastRecoveryAt = now
	if retryAt := issueGitHubRetryAt(cause); !retryAt.IsZero() {
		record.NextAttemptAt = retryAt
	} else {
		record.Failures++
		deadline := s.IssueRecovery.Defaults().RetryDeadline(now, record.ID, issueRetryFailures(*record), cause)
		// A local recovery failure cannot shorten a retained review's quota wait.
		if record.Outcome != workflow.OutcomeReviewPending || deadline.After(record.NextAttemptAt) {
			record.NextAttemptAt = deadline
		}
	}
	if record.Phase == "submitted" || record.Outcome != "" {
		record.RecordTaskFailure(now)
	}
	record.RecordRecoveryFailure(cause, now, record.NextAttemptAt)
}

func (s Server) deferIssueRecord(record localruntime.IssueClaimRecord, cause error) error {
	// Merge, because submission may have launched a worker before returning an
	// ambiguous receipt. Never overwrite a running or completed worker here.
	var blocked localruntime.IssueClaimRecord
	invalidRetry := errors.Is(cause, errIssueRetryMissingPrompt) || errors.Is(cause, errIssueRetryClosed)
	if invalidRetry || errors.Is(cause, app.ErrIssueBranchRecovery) || errors.Is(cause, errWorkflowIssueRecovery) {
		s.GitHubCooldown.CancelParkedWrites(issueAdmissionWriteScope(record.ID))
	}
	if errors.Is(cause, localruntime.ErrIssueOwnershipChanged) {
		s.releaseIssueWritesAfterOwnershipLoss(record.ID)
	}
	err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
		if current.PRMerged() || current.Control == "stopped" || current.Outcome == "stopped" {
			return nil
		}
		if current.StartedAt.After(record.StartedAt) || current.StoppedAt.After(record.StoppedAt) {
			return nil
		}
		now := time.Now().UTC()
		if invalidRetry {
			if current.Outcome != "" && current.RunError == "" {
				current.RunError = current.Error
			}
			current.State = "blocked"
			current.Incident = invalidIssueRetryIncident
			current.Error = cause.Error()
			current.NextAttemptAt = time.Time{}
			current.UnlockPending = current.LabelAdded
			current.RecordRecoveryFailure(cause, now, time.Time{})
			blocked = *current
			return nil
		}
		if errors.Is(cause, localruntime.ErrIssueOwnershipChanged) {
			blockStaleIssueClaim(current)
			current.RecordRecoveryFailure(cause, now, time.Time{})
			return nil
		}
		var blocker issuePRRecoveryBlocker
		if errors.As(cause, &blocker) && s.knownIssuePR(*current) != "" {
			current.PRRecoveryBlocker = blocker.Error()
			current.RecordRecoveryFailure(cause, now, time.Time{})
			return nil
		}
		if current.Outcome == localruntime.IssueChecksPending {
			if current.State == "blocked" || current.UpdatedAt.After(record.UpdatedAt) {
				return nil
			}
			current.LastRecoveryError = cause.Error()
			current.LastRecoveryAt = now
			retryAt := issueGitHubRetryAt(cause)
			action := ""
			switch {
			case app.IsTerminalCheckAuthError(cause):
				action = "Verify GitHub credentials and use Recover / retry"
			case errors.Is(cause, errTerminalIssueCheckObservation):
				action = "Resolve the GitHub check query error and use Recover / retry"
			}
			if retryAt.IsZero() && action != "" {
				current.State = "blocked"
				current.Incident = issueCheckObservationIncident
				current.Error = fmt.Sprintf("%s: %v", action, cause)
				current.NextAttemptAt = time.Time{}
				current.RecordRecoveryFailure(cause, now, time.Time{})
				blocked = *current
				return nil
			}
			current.State = localruntime.IssueChecksPending
			current.Error = cause.Error()
			if errors.Is(cause, app.ErrCheckAccessRetry) {
				current.CheckAccessRetryUsed = true
			}
			if !retryAt.IsZero() {
				current.NextAttemptAt = retryAt
			} else {
				current.Failures++
				deadline := s.IssueRecovery.Defaults().RetryDeadline(now, current.ID, current.Failures, cause)
				// A local failure can surface while a retained check is still cooling down.
				if deadline.After(current.NextAttemptAt) {
					current.NextAttemptAt = deadline
				}
			}
			current.RecordTaskFailure(now)
			current.RecordRecoveryFailure(cause, now, current.NextAttemptAt)
			return nil
		}
		if errors.Is(cause, errWorkflowIssueRecovery) {
			blockObservedWorkflowIssue(current)
			return nil
		}
		if current.Incident == localruntime.IssueIncidentWorkspaceStorage {
			// Remote verification can back off while the storage hold stays visible.
			current.State = "blocked"
			current.Error = issueExplicitRetryError(current.Incident)
			current.NextAttemptAt = s.IssueRecovery.Defaults().RetryDeadline(time.Now(), current.ID, issueRetryFailures(*current), cause)
			return nil
		}
		if errors.Is(cause, app.ErrIssueBranchRecovery) {
			blockIssueBranchRecovery(current, cause.Error())
			return nil
		}
		if !isStaleIssueClaim(*current) {
			// Preserve legacy terminal reports needed to classify explicit recovery holds.
			if current.Outcome == "error" && current.RunError == "" {
				switch failurefollowup.NonRemediableFailureReason(errors.New(current.Error)) {
				case failurefollowup.OpenDependencyReason, failurefollowup.UnmergedDependencyReason, failurefollowup.HumanActionRequiredReason,
					failurefollowup.LiveVerificationEnvironmentReason, failurefollowup.ExternalEvidencePrerequisitesReason, failurefollowup.ExternalRolloutPrerequisitesReason:
					current.RunError = current.Error
				default:
					if strings.HasSuffix(current.Error, legacyIssueBranchRenameFailure) || failurefollowup.HasTruncatedErrorDetails(current.Error) {
						current.RunError = current.Error
					}
				}
			}
			current.State = "retry_wait"
			current.Error = cause.Error()
		}
		s.scheduleIssueRetry(current, cause)
		return nil
	})
	if err == nil && blocked.ID != "" {
		switch blocked.Outcome {
		case localruntime.IssueChecksPending:
			err = s.publishIssueCheckFailure(blocked)
		case workflow.OutcomeReviewPending:
			err = s.publishIssueReviewRetryFailure(blocked)
		}
	}
	if invalidRetry {
		return err
	}
	return errors.Join(cause, err)
}

func (s Server) publishIssueCheckFailure(record localruntime.IssueClaimRecord) error {
	s.Broker.recordRetainedIssueCheckState(record.RequestID, record.PRURL, record.Error)
	if policy := record.Run.Workflow; s.Workflows != nil && policy != nil && !policy.IsDefaultExecution() && !policy.DetachedReview {
		return s.Workflows.SetIssueCheckFailure(policy.EventID, record.RequestID, record.Error, false)
	}
	return nil
}

func (s Server) publishIssueReviewRetryFailure(record localruntime.IssueClaimRecord) error {
	if policy := record.Run.Workflow; s.Workflows != nil && policy != nil && !policy.IsDefaultExecution() && !policy.DetachedReview {
		return s.Workflows.FailIssueReviewRetry(policy.EventID, record.RequestID, record.Error)
	}
	return nil
}

func (s Server) retryBlockedIssueChecks(ctx context.Context, record localruntime.IssueClaimRecord) (issueRetryResult, int, error) {
	lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
	if err != nil {
		return issueRetryResult{}, http.StatusServiceUnavailable, err
	}
	if lock == nil {
		return issueRetryResult{}, http.StatusConflict, fmt.Errorf("stop the active worker and its subprocesses before retrying")
	}
	defer lock.Close()
	prURL, err := s.resolveIssuePR(record)
	if err != nil {
		return issueRetryResult{}, http.StatusServiceUnavailable, err
	}
	issue := record.Run.GitHubIssue
	var pr issuePullRequest
	if prURL == "" {
		pr, err = s.findIssuePR(ctx, issue)
	} else {
		pr, err = s.linkedIssuePR(ctx, issue.Repository, prURL)
	}
	if err != nil {
		return issueRetryResult{}, http.StatusBadGateway, err
	}
	if prURL != "" && !strings.EqualFold(pr.URL, prURL) {
		return issueRetryResult{}, http.StatusBadGateway, fmt.Errorf("GitHub did not return the retained pull request")
	}
	if pr.Merged {
		if err := s.recordMergedIssuePR(ctx, record, pr); err != nil {
			return issueRetryResult{}, http.StatusServiceUnavailable, err
		}
		return issueRetryResult{}, http.StatusConflict, errors.New("issue task pull request is already merged")
	}
	if err := pr.recoveryBlocker(issue); err != nil {
		return issueRetryResult{}, http.StatusConflict, err
	}
	if pr.URL == "" && record.WatchedChecks != nil {
		return issueRetryResult{}, http.StatusConflict, fmt.Errorf("could not find the pull request for the retained checks")
	}
	rebuildPrompt := strings.TrimSpace(record.Run.Prompt) == ""
	if rebuildPrompt {
		if pr.URL == "" {
			return issueRetryResult{}, http.StatusConflict, errIssueRetryMissingPrompt
		}
		fresh, err := s.fetchOpenIssueForRetry(ctx, issue.Repository, issue.Number)
		if errors.Is(err, errIssueRetryClosed) {
			return issueRetryResult{}, http.StatusConflict, err
		}
		if err != nil {
			return issueRetryResult{}, http.StatusBadGateway, err
		}
		fresh, err = s.loadGitHubIssueComments(ctx, issue.Repository, fresh)
		if err != nil {
			return issueRetryResult{}, http.StatusBadGateway, err
		}
		setGitHubIssuePrompt(&record.Run, fresh)
		if err := githubassets.Validate(record.Run.Assets); err != nil {
			return issueRetryResult{}, http.StatusBadRequest, err
		}
	}
	if err := s.validateIssueCheckContinuation(ctx, record); err != nil {
		return issueRetryResult{}, http.StatusConflict, err
	}
	if policy := record.Run.Workflow; s.Workflows != nil && policy != nil && !policy.IsDefaultExecution() && !policy.DetachedReview {
		if err := s.Workflows.SetIssueCheckFailure(policy.EventID, record.RequestID, record.Error, true); err != nil {
			return issueRetryResult{}, http.StatusConflict, err
		}
	}
	if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
		if current.PRMerged() {
			return localruntime.ErrIssuePRMerged
		}
		if rebuildPrompt {
			current.Run = record.Run
		}
		current.State, current.Error, current.Incident = localruntime.IssueChecksPending, "", ""
		current.PRURL, current.PRRecoveryBlocker = pr.URL, ""
		current.CheckAccessRetryUsed = false
		current.UnlockPending, current.NextUnlockAt = false, time.Time{}
		return nil
	}); err != nil {
		if errors.Is(err, localruntime.ErrIssuePRMerged) {
			return issueRetryResult{}, http.StatusConflict, err
		}
		return issueRetryResult{}, http.StatusServiceUnavailable, err
	}
	s.issueAutomation.mu.Lock()
	delete(s.issueAutomation.linkedPRPollAfter, record.ID+" "+strings.ToLower(pr.URL))
	s.issueAutomation.mu.Unlock()
	s.Broker.recordRetainedIssueCheckState(record.RequestID, pr.URL, "")
	s.WakeIssueRecovery()
	return issueRetryResult{RequestID: record.RequestID}, http.StatusAccepted, nil
}

const legacyIssueBranchRenameFailure = "reserved issue branch cannot be renamed; explicit recovery is required"

func requiresIssueBranchRecovery(record localruntime.IssueClaimRecord) bool {
	return record.Incident == localruntime.IssueIncidentBranchRecovery ||
		strings.HasSuffix(record.FailureDetail(), legacyIssueBranchRenameFailure)
}

func missingReservedIssueRef(branch string) error {
	return fmt.Errorf("%w: restore the remote ref %q to the intended issue commits, then use Recover / retry",
		app.ErrIssueBranchRecovery, "refs/heads/"+branch)
}

func blockIssueBranchRecovery(record *localruntime.IssueClaimRecord, action string) {
	record.State = "blocked"
	record.Incident = localruntime.IssueIncidentBranchRecovery
	record.Error = action
	record.NextAttemptAt = time.Time{}
	record.UnlockPending = record.LabelAdded
}

func isStaleIssueClaim(record localruntime.IssueClaimRecord) bool {
	return record.State == "blocked" && record.Error == localruntime.ErrIssueOwnershipChanged.Error()
}

func blockStaleIssueClaim(record *localruntime.IssueClaimRecord) {
	record.State = "blocked"
	record.Error = localruntime.ErrIssueOwnershipChanged.Error()
	record.NextAttemptAt = time.Time{}
}

func (s Server) deferIssueUnlock(id string, cause error) error {
	err := s.IssueClaims.Update(id, func(record *localruntime.IssueClaimRecord) error {
		record.UnlockPending = true
		record.UnlockError = cause.Error()
		if retryAt := issueGitHubRetryAt(cause); !retryAt.IsZero() {
			record.NextUnlockAt = retryAt
		} else {
			record.UnlockFailures++
			record.NextUnlockAt = s.IssueRecovery.Defaults().RetryDeadline(time.Now(), record.ID, record.UnlockFailures, cause)
		}
		return nil
	})
	if err == nil {
		s.wakeIssueRecoveryDeadlines()
	}
	return errors.Join(cause, err)
}

func (s Server) unlockIssue(ctx context.Context, record *localruntime.IssueClaimRecord) error {
	issue := record.Run.GitHubIssue
	// Read first: deletion after an accepted-but-lost response is idempotent.
	fresh, err := s.fetchGitHubIssueMetadata(ctx, issue.Repository, issue.Number)
	if err != nil {
		return err
	}
	failedWorker := record.State == "verifying" && record.Outcome != "" && !record.Fulfilled() && !record.PRMerged()
	if (record.State == "retry_wait" || failedWorker) && record.Control == "" && strings.EqualFold(fresh.State, "closed") {
		// Persist the dispatch block before attempting label cleanup, which has
		// its own retry deadline and can fail independently.
		if err := s.deferIssueRecord(*record, errIssueRetryClosed); err != nil {
			return err
		}
		*record, err = s.IssueClaims.Load(record.ID)
		if err != nil {
			return err
		}
	}
	scope := issueUnlockWriteScope(record.ID)
	if githubIssueHasAnyLabel(fresh, []string{issue.Claim.ExclusionLabel}) {
		writeCtx := githubutil.WithWriteRetryScope(ctx, scope)
		_, err = s.runIssueGH(writeCtx, execx.Command{Name: "gh", Args: []string{"api", "--method", "DELETE", fmt.Sprintf("repos/%s/issues/%d/labels/%s", issue.Repository, issue.Number, url.PathEscape(issue.Claim.ExclusionLabel))}})
		if err != nil {
			return err
		}
	}
	s.GitHubCooldown.CancelParkedWrites(scope)
	record.LabelAdded = false
	record.UnlockPending = false
	record.NextUnlockAt = time.Time{}
	record.UnlockFailures = 0
	record.UnlockError = ""
	return s.IssueClaims.Save(*record)
}

type issuePullRequest struct {
	URL               string
	Title             string
	HeadSHA           string
	BaseBranch        string
	Closed            bool
	Merged            bool
	MergedAt          time.Time
	CompletedAt       time.Time
	WorkflowStartedAt time.Time
}

type githubIssuePullRequest struct {
	Number   int
	Title    string
	State    string
	Draft    bool
	MergedAt *time.Time `json:"merged_at"`
	Head     struct {
		Ref  string
		SHA  string
		Repo struct {
			FullName string `json:"full_name"`
		}
	}
	Base struct {
		Ref  string
		Repo struct {
			FullName string `json:"full_name"`
		}
	}
}

func (pr githubIssuePullRequest) issuePR(repo string) issuePullRequest {
	if pr.Number <= 0 {
		return issuePullRequest{}
	}
	result := issuePullRequest{
		URL: fmt.Sprintf("https://github.com/%s/pull/%d", repo, pr.Number), Title: pr.Title,
		HeadSHA: pr.Head.SHA, BaseBranch: pr.Base.Ref,
		Closed: pr.State == "closed" && pr.MergedAt == nil, Merged: pr.MergedAt != nil,
	}
	if pr.MergedAt != nil {
		result.MergedAt = *pr.MergedAt
	}
	return result
}

func (s Server) linkedIssuePR(ctx context.Context, repo, prURL string) (issuePullRequest, error) {
	if !strings.EqualFold(githubutil.PullRequestRepository(prURL), repo) {
		return issuePullRequest{}, fmt.Errorf("linked pull request must belong to the issue repository")
	}
	path := "repos/" + repo + "/pulls/" + githubutil.PullRequestSelector(prURL)
	result, err := s.runIssueGH(ctx, execx.Command{Name: "gh", Args: []string{"api", path}})
	if err != nil {
		return issuePullRequest{}, err
	}
	var pr githubIssuePullRequest
	if err := json.Unmarshal([]byte(result.Stdout), &pr); err != nil {
		return issuePullRequest{}, fmt.Errorf("decode linked pull request: %w", err)
	}
	return pr.issuePR(repo), nil
}

func (pr issuePullRequest) resumesVerification(record localruntime.IssueClaimRecord) bool {
	return pr.URL != "" && !pr.Closed && !pr.Merged && (record.PRVerification != "" ||
		(record.Outcome == workflow.OutcomeReviewPending && record.PRURL == pr.URL)) &&
		pr.BaseBranch == record.Run.GitHubIssue.Claim.BaseBranch
}

type issuePRRecoveryBlocker string

func (e issuePRRecoveryBlocker) Error() string {
	return fmt.Sprintf("%s: %s before using Recover / retry", app.ErrIssueBranchRecovery, string(e))
}

func (e issuePRRecoveryBlocker) Unwrap() error { return app.ErrIssueBranchRecovery }

func (pr issuePullRequest) recoveryBlocker(issue *config.GitHubIssueConfig) error {
	if pr.URL == "" {
		return nil
	}
	action := ""
	switch {
	case pr.Closed && pr.BaseBranch != issue.Claim.BaseBranch:
		action = fmt.Sprintf("reopen the existing pull request for %q and retarget it to %q", issue.Claim.Branch, issue.Claim.BaseBranch)
	case pr.Closed:
		action = fmt.Sprintf("reopen the existing pull request for %q", issue.Claim.Branch)
	case pr.BaseBranch != issue.Claim.BaseBranch:
		action = fmt.Sprintf("retarget the existing pull request for %q to %q", issue.Claim.Branch, issue.Claim.BaseBranch)
	}
	if action != "" {
		return issuePRRecoveryBlocker(action)
	}
	return nil
}

// Claimed issue runs have exactly one checkout, under repo/ in the workspace.
func savedIssueCheckout(record localruntime.IssueClaimRecord) (string, error) {
	if record.WorkspaceDir == "" {
		return "", nil
	}
	dir := filepath.Join(record.WorkspaceDir, "repo")
	info, err := os.Stat(filepath.Join(dir, ".git"))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", fmt.Errorf("saved checkout Git metadata is not a directory")
	}
	return dir, nil
}

func verifyIssueRetryCheckout(ctx context.Context, record localruntime.IssueClaimRecord, branch string) error {
	action := fmt.Errorf("%w: preserve work at the current HEAD and check out %q in the saved workspace, then use Recover / retry",
		app.ErrIssueBranchRecovery, branch)
	dir, err := savedIssueCheckout(record)
	if err != nil {
		return fmt.Errorf("%w: inspect saved checkout: %v", action, err)
	}
	if dir == "" {
		return nil
	}
	gitCtx, cancel := context.WithTimeout(ctx, githubIssueCommandTimeout)
	defer cancel()
	result, err := (execx.OSRunner{}).Run(gitCtx, execx.Command{Dir: dir, Name: "git",
		Args: []string{"--git-dir=.git", "symbolic-ref", "--quiet", "HEAD"}})
	if err != nil || strings.TrimSpace(result.Stdout) != "refs/heads/"+branch {
		return action
	}
	return nil
}

func (s Server) verifyRecoveredIssuePR(ctx context.Context, record localruntime.IssueClaimRecord, pr issuePullRequest) error {
	issue := record.Run.GitHubIssue
	action := fmt.Errorf("%w: verify the recovered commits in the saved workspace, publish them on %q in the existing pull request, then use Recover / retry",
		app.ErrIssueBranchRecovery, issue.Claim.Branch)
	if pr.HeadSHA == "" {
		return action
	}
	dir, err := savedIssueCheckout(record)
	if err != nil {
		return fmt.Errorf("%w: inspect saved checkout: %v", action, err)
	}
	if dir != "" {
		// Inspect the workspace without updating the index or walking parent repos.
		gitCtx, cancel := context.WithTimeout(ctx, githubIssueCommandTimeout)
		defer cancel()
		runner := execx.OSRunner{}
		status, err := runner.Run(gitCtx, execx.Command{Dir: dir, Name: "git",
			Args: []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "--git-dir=.git", "--work-tree=.", "status", "--porcelain", "--untracked-files=all", "--ignore-submodules=none"}})
		if err != nil || status.Stdout != "" {
			return action
		}
		head, err := runner.Run(gitCtx, execx.Command{Dir: dir, Name: "git",
			Args: []string{"--git-dir=.git", "rev-parse", "--verify", "HEAD"}})
		if err != nil || strings.TrimSpace(head.Stdout) != pr.HeadSHA {
			return action
		}
	} else if record.AgentAttempts != 0 || record.PublicationReady ||
		strings.HasSuffix(record.FailureDetail(), legacyIssueBranchRenameFailure) ||
		(record.WorkspaceDir != "" && record.ExitCode != app.ExitClone) {
		return action
	}
	if !pr.Merged {
		sha, err := s.issueBranchSHA(ctx, issue.Repository, issue.Claim.Branch)
		if err != nil {
			return fmt.Errorf("verify the reserved branch for the existing pull request: %w", err)
		}
		if sha != pr.HeadSHA {
			if dir == "" {
				return fmt.Errorf("%w: reconcile the remote ref %q with the existing pull request's head, then use Recover / retry",
					app.ErrIssueBranchRecovery, "refs/heads/"+issue.Claim.Branch)
			}
			return action
		}
	}
	return nil
}

// Prefer a PR that can fulfill the claim. Keep unmerged PRs from any base
// across pages so recovery can require reopening or retargeting before dispatch.
func (s Server) findIssuePR(ctx context.Context, issue *config.GitHubIssueConfig) (issuePullRequest, error) {
	var blocker issuePullRequest
	for page := 1; ; page++ {
		prs, err := s.issueBranchPRPage(ctx, issue.Repository, issue.Claim.Branch, "all", page)
		if err != nil {
			return issuePullRequest{}, err
		}
		for _, pr := range prs {
			if !pr.matchesIssueBranch(issue.Repository, issue.Claim.Branch) {
				continue
			}
			match := pr.issuePR(issue.Repository)
			if match.BaseBranch == issue.Claim.BaseBranch && (pr.State == "open" || match.Merged) {
				return match, nil
			}
			if (pr.State == "open" || match.Closed) && blocker.URL == "" {
				blocker = match
			}
		}
		if len(prs) < 100 {
			return blocker, nil
		}
	}
}

func (s Server) issueBranchPRPage(ctx context.Context, repository, branch, state string, page int) ([]githubIssuePullRequest, error) {
	owner, _, _ := strings.Cut(repository, "/")
	query := url.Values{"state": {state}, "head": {owner + ":" + branch}, "per_page": {"100"}, "page": {fmt.Sprint(page)}}
	result, err := s.runIssueGH(ctx, execx.Command{Name: "gh", Args: []string{"api", "repos/" + repository + "/pulls?" + query.Encode()}})
	if err != nil {
		return nil, err
	}
	var prs []githubIssuePullRequest
	err = json.Unmarshal([]byte(result.Stdout), &prs)
	return prs, err
}

func (pr githubIssuePullRequest) matchesIssueBranch(repository, branch string) bool {
	return pr.Number > 0 && pr.Head.Ref == branch &&
		strings.EqualFold(pr.Head.Repo.FullName, repository) && strings.EqualFold(pr.Base.Repo.FullName, repository)
}
