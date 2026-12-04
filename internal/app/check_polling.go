package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
)

// CheckTimings learns how long CI waits take per repository.
// Share one instance across the daemon's task attempts.
type CheckTimings struct {
	mu       sync.Mutex
	averages map[string]time.Duration
}

func (t *CheckTimings) average(key string) time.Duration {
	if t == nil || key == "" {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.averages[key]
}

func (t *CheckTimings) record(key string, elapsed time.Duration) {
	if t == nil || key == "" || elapsed <= 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.averages == nil {
		t.averages = make(map[string]time.Duration)
	}
	previous := t.averages[key]
	if previous == 0 {
		if len(t.averages) >= 512 {
			for existing := range t.averages {
				delete(t.averages, existing)
				break
			}
		}
		t.averages[key] = elapsed
	} else {
		t.averages[key] = previous + (elapsed-previous)/4
	}
}

func checkPollDelay(expected, elapsed time.Duration) time.Duration {
	const fallback = prChecksWatchIntervalSeconds * time.Second
	if expected == 0 {
		return fallback
	}
	// Poll less often early in a long build and check more closely near its
	// expected completion. Back off again for builds that overrun the estimate.
	remaining := expected - elapsed
	if remaining < -fallback {
		return fallback
	}
	return min(45*time.Second, max(5*time.Second, remaining/2))
}

type checkPoll struct {
	stage, key          string
	head                string
	started             time.Time
	waited              bool
	refreshMergeability func(context.Context) error
	watched             map[string]bool
}

// WatchedChecksWait retains the evidence scope after a bounded check watch.
type WatchedChecksWait struct {
	Scope   githubutil.WatchedChecks
	Pending []string
	Missing string
	Cause   error
}

func (e *WatchedChecksWait) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	if e.Missing != "" {
		return fmt.Sprintf("watched check %q is missing", e.Missing)
	}
	return "waiting for watched GitHub checks"
}

func (e *WatchedChecksWait) Unwrap() error {
	if e.Cause != nil {
		return errors.Join(ErrChecksUnavailable, e.Cause)
	}
	return ErrChecksUnavailable
}

// ErrWatchedChecksHeadChanged invalidates a retained check scope.
var ErrWatchedChecksHeadChanged = fmt.Errorf("%w: watched pull request head changed", ErrChecksUnavailable)

type reviewContinuationKey struct{}

// IsReviewContinuation reports whether admission is for published PR review work.
func IsReviewContinuation(ctx context.Context) bool {
	review, _ := ctx.Value(reviewContinuationKey{}).(bool)
	return review
}

func reviewContinuation(ctx context.Context) context.Context {
	return context.WithValue(ctx, reviewContinuationKey{}, true)
}

func newCheckPoll(stage, prURL string) checkPoll {
	target := strings.ToLower(githubutil.PullRequestRepository(prURL))
	var key string
	if target != "" {
		// Draft verification waits on the same CI, but starts partway through it.
		key = target + "/checks"
	}
	return checkPoll{stage: stage, key: key, started: time.Now()}
}

func (p checkPoll) delay(h Harness) time.Duration {
	return checkPollDelay(h.CheckTimings.average(p.key), time.Since(p.started))
}

func (p checkPoll) finish(h Harness, learn bool) {
	elapsed := time.Since(p.started)
	prediction := h.CheckTimings.average(p.key)
	if learn {
		h.CheckTimings.record(p.key, elapsed)
	}
	h.logf("stage=%s status=ok action=github_checks_finished elapsed_ms=%d estimated_ms=%d", p.stage, elapsed.Milliseconds(), prediction.Milliseconds())
}

func (p checkPoll) report(h Harness, action, head string, pending []string, refreshed time.Time, delay time.Duration) {
	var refresh string
	if !refreshed.IsZero() {
		refresh = refreshed.UTC().Format(time.RFC3339)
	}
	h.logf("stage=%s status=waiting action=%s reviewed_head=%q pending_checks=%q next_poll_s=%d elapsed_ms=%d last_github_refresh=%q",
		p.stage, action, head, strings.Join(pending, ", "), int(delay.Seconds()), time.Since(p.started).Milliseconds(), refresh)
}

func (h Harness) suspendWorkspace() {
	if h.ReleaseWorkspace != nil {
		h.ReleaseWorkspace()
	}
}

func (h Harness) requireWorkspace(ctx context.Context) error {
	if h.AcquireWorkspace == nil {
		return nil
	}
	if err := h.AcquireWorkspace(ctx); err != nil {
		return fmt.Errorf("task acquire: %w", err)
	}
	return nil
}

// Check a retained PR from outside its checkout before disk admission. This
// defers work while CI is pending or has yet to report. The regular path verifies
// branches, the checked-out head, and all required gates before proceeding.
func (h Harness) waitForResumedChecks(ctx context.Context, prURL string, observation *reviewCheckTiming) (bool, error) {
	polling := h
	if h.TaskPaused != nil && h.WaitForGitHubPoll != nil {
		polling.WaitForGitHubPoll = h.checkGitHubPollPause
	}
	seen := resumedCheckHistory{pending: make(map[string]bool)}
	for {
		if err := h.waitForGitHubPoll(ctx); err != nil {
			return false, err
		}
		var current reviewCheckTiming
		merged, err := polling.pollResumedChecks(ctx, prURL, &current, &seen)
		if merged {
			return true, nil
		}
		waitErr := polling.waitForGitHubPoll(ctx)
		// Start a fresh bounded watch after Resume. Retain the check names
		// observed on the same head, but refresh the result before admission.
		if errors.Is(err, errGitHubTaskPaused) || errors.Is(waitErr, errGitHubTaskPaused) {
			continue
		}
		if waitErr != nil {
			return false, waitErr
		}
		*observation = current
		return false, err
	}
}

type resumedCheckHistory struct {
	head    string
	pending map[string]bool
}

func (h Harness) pollResumedChecks(ctx context.Context, prURL string, observation *reviewCheckTiming, seen *resumedCheckHistory) (merged bool, err error) {
	defer tasktiming.Enter(ctx, tasktiming.Checks)()
	if h.IssueWatchedChecks != nil {
		scope := *h.IssueWatchedChecks
		return h.observeWatchedChecks(ctx, prURL, &scope, observation)
	}
	poll := newCheckPoll("checks", prURL)
	timeout := h.prChecksWatchTimeout()
	resumeDeadline := poll.started.Add(timeout)
	resumeCtx, pollCtx := ctx, ctx
	var reconcileAt time.Time
	var incompleteRollupHead prStateView
	if timeout > 0 {
		var cancel context.CancelFunc
		resumeCtx, cancel = context.WithDeadlineCause(ctx, resumeDeadline, ErrChecksUnavailable)
		defer cancel()
		// Leave time for paginated reconciliation when the CLI rollup is incomplete.
		deadline, _ := resumeCtx.Deadline()
		reserve := min(checkQueryTimeout, deadline.Sub(poll.started)/5)
		reconcileAt = deadline.Add(-reserve)
		pollCtx, cancel = context.WithDeadlineCause(resumeCtx, reconcileAt, ErrChecksUnavailable)
		defer cancel()
	}
	ctx = resumeCtx
	defer func() {
		if err != nil && errors.Is(context.Cause(ctx), ErrChecksUnavailable) {
			err = ErrChecksUnavailable
		}
		if errors.Is(err, ErrChecksUnavailable) && timeout > 0 && incompleteRollupHead.HeadRefOID != "" &&
			!time.Now().Before(reconcileAt) && resumeCtx.Err() == nil {
			merged, err = h.reconcileResumedChecks(resumeCtx, prURL, incompleteRollupHead, seen.pending, observation)
			if err != nil && errors.Is(context.Cause(resumeCtx), ErrChecksUnavailable) {
				err = errors.Join(ErrChecksUnavailable, err)
			}
		}
		if errors.Is(err, errCheckQueryUnauthorized) && seen.head != "" && len(seen.pending) > 0 {
			err = &WatchedChecksWait{
				Scope: githubutil.WatchedChecks{Head: seen.head, Names: slices.Sorted(maps.Keys(seen.pending))},
				Cause: err,
			}
		}
	}()
	var policyBase string
	var required []string
	unknownMergeability := 0
	for {
		if timeout > 0 && (incompleteRollupHead.HeadRefOID != "" && !time.Now().Before(reconcileAt) ||
			!time.Now().Before(resumeDeadline)) {
			return false, ErrChecksUnavailable
		}
		res, err := h.runCheckQuery(ctx, "checks", prStateViewCommand("", prURL, "statusCheckRollup", "id", "mergeable"), checkQueryTimeout)
		if err != nil {
			return false, commandErrorWithDetails("refresh resumed PR checks", err, res, maxGitErrorDetailChars)
		}
		var pr struct {
			prMergeability
			StatusCheckRollup []githubutil.StatusCheck
		}
		if err := json.Unmarshal([]byte(res.Stdout), &pr); err != nil {
			return false, fmt.Errorf("%w: decode resumed PR checks: %w", ErrChecksUnavailable, err)
		}
		if pullRequestStateIsMerged(pr.prStateView) {
			return true, nil
		}
		if pr.State == "" {
			return false, fmt.Errorf("%w: resumed pull request state was missing", ErrChecksUnavailable)
		}
		if !pullRequestStateIsOpen(pr.prStateView) {
			return false, nil
		}
		if pr.BaseRefName == "" || pr.HeadRefName == "" || pr.HeadRefOID == "" {
			incompleteRollupHead = prStateView{}
			return false, fmt.Errorf("%w: resumed pull request branches or head were missing", ErrChecksUnavailable)
		}
		if incompleteRollupHead.HeadRefOID != pr.HeadRefOID ||
			incompleteRollupHead.BaseRefName != pr.BaseRefName || incompleteRollupHead.HeadRefName != pr.HeadRefName {
			incompleteRollupHead = prStateView{}
			ctx = resumeCtx
		}
		if seen.head != pr.HeadRefOID {
			clear(seen.pending)
			seen.head = pr.HeadRefOID
		}
		switch pr.Mergeable {
		case "CONFLICTING":
			h.logf("stage=merge_conflict status=start action=detect pr_url=%s head=%s base_branch=%s", prURL, pr.HeadRefOID, pr.BaseRefName)
			// Yield to workspace admission. The repair path reports progress
			// after admission, when it can persist the step and start repair.
			return false, nil
		case "UNKNOWN":
			incompleteRollupHead = prStateView{}
			ctx = resumeCtx
			unknownMergeability++
			if unknownMergeability >= maxMergeabilityChecks || timeout == 0 {
				return false, fmt.Errorf("%w: pull request mergeability is unknown", ErrChecksUnavailable)
			}
			if err := h.Sleep(ctx, mergeabilityRetryDelay); err != nil {
				return false, err
			}
			continue
		}
		unknownMergeability = 0
		visible := make(map[string]bool, len(pr.StatusCheckRollup))
		var names []string
		for _, check := range pr.StatusCheckRollup {
			name := stringsx.FirstNonEmpty(check.Name, check.Context)
			if name == "" || check.Name == githubutil.ReviewCheckName || check.Context == githubutil.ReviewCheckName {
				continue
			}
			visible[name] = true
			if passed, failed := githubutil.CIStatus([]githubutil.StatusCheck{check}); !passed && !failed {
				seen.pending[name] = true
				names = append(names, name)
			}
		}
		if len(names) == 0 {
			repo := repoWorkspace{PRURL: prURL, BaseBranch: pr.BaseRefName, Branch: pr.HeadRefName}
			if policyBase != pr.BaseRefName {
				required, err = h.requiredCIStatusChecks(ctx, repo, false)
				if err != nil {
					return false, err
				}
				policyBase = pr.BaseRefName
			}
			for _, name := range required {
				if !visible[name] {
					names = append(names, name)
				}
			}
			if len(names) == 0 && len(required) > 0 {
				// The CLI rollup only carries names. GitHub's required flag
				// distinguishes a required result from a same-name optional one.
				checks, err := h.readPRCheckRollup(ctx, repo, pr.ID, pr.HeadRefOID, false)
				if errors.Is(err, githubutil.ErrReviewInterrupted) {
					return true, nil
				}
				if err != nil {
					return false, err
				}
				missing, pending := resumedRollupPending(checks, required, seen.pending)
				names = append(missing, pending...)
			} else {
				for name := range seen.pending {
					if !visible[name] {
						names = append(names, name)
					}
				}
			}
			incompleteRollupHead = prStateView{}
			ctx = resumeCtx
			if len(names) > 0 {
				incompleteRollupHead = pr.prStateView
				ctx = pollCtx
			}
			bucket, summary, err := h.readWorkflowDispatchResult(ctx, repo, pr.HeadRefOID)
			if err != nil {
				return false, err
			}
			if (len(names) == 0 && bucket != "pending") || (len(visible) == 0 && bucket == "fail") {
				// Let the normal check path handle a dispatch failure with no checks.
				if passed, _ := githubutil.CIStatus(pr.StatusCheckRollup); passed && bucket != "fail" {
					*observation = reviewCheckTiming{head: pr.HeadRefOID, observedAt: h.Now()}
				}
				if poll.waited {
					poll.finish(h, false)
				}
				return false, nil
			}
			if bucket == "pending" {
				workflow, _, _ := strings.Cut(summary, "\t")
				names = append(names, workflow)
			}
		} else {
			incompleteRollupHead = prStateView{}
			ctx = resumeCtx
		}
		if timeout == 0 {
			return false, ErrChecksUnavailable
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		poll.waited = true
		slices.Sort(names)
		deadline, _ := ctx.Deadline()
		delay := min(time.Until(deadline), poll.delay(h))
		poll.report(h, "wait_for_github_checks", "", slices.Compact(names), time.Now(), delay)
		if err := h.Sleep(ctx, delay); err != nil {
			return false, err
		}
	}
}

// ObserveIssueChecks checks the saved head without preparing an agent or checkout.
// It returns the refreshed scope for the normal worker to verify again.
func (h Harness) ObserveIssueChecks(ctx context.Context, prURL string, scope githubutil.WatchedChecks) (githubutil.WatchedChecks, bool, error) {
	merged, err := h.observeWatchedChecks(ctx, prURL, &scope, &reviewCheckTiming{})
	return scope, merged, err
}

// Observe the full watched scope once, before workspace admission. A healthy
// wait returns to issue recovery so it can schedule the next observation.
func (h Harness) observeWatchedChecks(ctx context.Context, prURL string, scope *githubutil.WatchedChecks, observation *reviewCheckTiming) (bool, error) {
	state, err := h.readCheckPRState(ctx, prStateViewCommand("", prURL, "id", "mergeable"))
	if err != nil {
		return false, err
	}
	if err := checkHeadMatches(state, scope.Head); err != nil {
		if errors.Is(err, githubutil.ErrReviewInterrupted) {
			return true, nil
		}
		if errors.Is(err, errCheckHeadMismatch) && state.HeadRefOID != "" {
			return false, ErrWatchedChecksHeadChanged
		}
		return false, err
	}
	if state.BaseRefName == "" || state.HeadRefName == "" {
		return false, fmt.Errorf("%w: resumed pull request branches were missing", ErrChecksUnavailable)
	}
	switch state.Mergeable {
	case "CONFLICTING":
		return false, nil
	case "UNKNOWN":
		return false, fmt.Errorf("%w: pull request mergeability is unknown", ErrChecksUnavailable)
	}
	repo := repoWorkspace{PRURL: prURL, BaseBranch: state.BaseRefName, Branch: state.HeadRefName}
	checks, err := h.readPRCheckRollup(ctx, repo, state.ID, scope.Head, false)
	if errors.Is(err, githubutil.ErrReviewInterrupted) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	reported := githubutil.CICheckNames(githubutil.CheckStatuses(checks))
	if index := slices.IndexFunc(scope.Names, func(name string) bool { return !slices.Contains(reported, name) }); index >= 0 {
		checks, err = h.reconcileCurrentCheckRollup(ctx, repo, state, checks, scope.Names, githubutil.CheckCommitInventory)
		if errors.Is(err, githubutil.ErrReviewInterrupted) {
			return true, nil
		}
		if errors.Is(err, githubutil.ErrReviewHeadChanged) {
			return false, ErrWatchedChecksHeadChanged
		}
		if err != nil {
			return false, fmt.Errorf("%w: watched check %q is missing: %w", ErrChecksUnavailable, scope.Names[index], err)
		}
	}
	visible := make(map[string]bool, len(checks))
	var pending []string
	var failed bool
	for _, check := range checks {
		if check.Name == githubutil.ReviewCheckName || check.Context == githubutil.ReviewCheckName {
			continue
		}
		if name := stringsx.FirstNonEmpty(check.Name, check.Context); name != "" {
			visible[name] = visible[name] || check.IsRequired
			passed, failure := githubutil.CIStatus([]githubutil.StatusCheck{check.StatusCheck})
			if !passed && !failure {
				pending = append(pending, name)
			}
			failed = failed || failure
		}
	}
	for _, name := range scope.Names {
		if _, ok := visible[name]; !ok {
			return false, fmt.Errorf("%w: watched check %q is missing", ErrChecksUnavailable, name)
		}
	}
	scope.Names = slices.Sorted(maps.Keys(visible))
	if len(pending) > 0 {
		if failed {
			return false, fmt.Errorf("%w: watched checks are pending with failures", ErrChecksUnavailable)
		}
		slices.Sort(pending)
		return false, &WatchedChecksWait{Scope: *scope, Pending: slices.Compact(pending)}
	}
	bucket, summary, err := h.readWorkflowDispatchResult(ctx, repo, scope.Head)
	if err != nil {
		return false, err
	}
	if bucket == "pending" {
		name, _, _ := strings.Cut(summary, "\t")
		return false, &WatchedChecksWait{Scope: *scope, Pending: []string{name}}
	}
	if len(visible) == 0 && bucket == "fail" {
		// The fallback run failed before reporting checks. Let the worker
		// handle that failure through the normal check path.
		return false, nil
	}
	required, err := h.requiredCIStatusChecks(ctx, repo, false)
	if err != nil {
		return false, err
	}
	for _, name := range required {
		if !visible[name] {
			return false, fmt.Errorf("%w: required check %q is missing from the current head", ErrChecksUnavailable, name)
		}
	}
	if !failed && bucket != "fail" {
		*observation = reviewCheckTiming{head: scope.Head, greenAt: checksGreenAt(checks), observedAt: h.Now()}
	}
	// The normal path still handles failures, conflicts and current branch policy.
	return false, nil
}

// After the propagation wait, reconcile missing results with the paginated PR
// rollup and current branch policy before deciding whether to retry.
func (h Harness) reconcileResumedChecks(ctx context.Context, prURL string, expected prStateView, observedPending map[string]bool, observation *reviewCheckTiming) (bool, error) {
	repo := repoWorkspace{PRURL: prURL, BaseBranch: expected.BaseRefName, Branch: expected.HeadRefName}
	state, err := h.readCheckPRState(ctx, prStateViewCommand("", prURL, "id"))
	if err != nil {
		return false, err
	}
	if err := checkPRMatches(state, repo, expected.HeadRefOID); err != nil {
		if errors.Is(err, githubutil.ErrReviewInterrupted) {
			return true, nil
		}
		return false, err
	}
	bucket, summary, err := h.readWorkflowDispatchResult(ctx, repo, expected.HeadRefOID)
	if err != nil {
		return false, err
	}
	if bucket == "pending" {
		return false, ErrChecksUnavailable
	}
	required, err := h.requiredCIStatusChecks(ctx, repo, false)
	if err != nil {
		return false, err
	}
	checks, err := h.readPRCheckRollup(ctx, repo, state.ID, expected.HeadRefOID, false)
	if errors.Is(err, githubutil.ErrReviewInterrupted) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	missing, pending := resumedRollupPending(checks, required, observedPending)
	if len(missing) > 0 || len(pending) > 0 {
		reconciled, err := h.reconcileCurrentCheckRollup(ctx, repo, state, checks, slices.Sorted(maps.Keys(observedPending)), githubutil.CheckCommitInventory)
		switch {
		case errors.Is(err, githubutil.ErrReviewInterrupted):
			return true, nil
		case IsTerminalCheckAuthError(err):
			return false, err
		case err != nil:
			if len(pending) > 0 || bucket == "" || errors.Is(err, ErrChecksUnavailable) ||
				errors.Is(err, githubutil.ErrReviewHeadUnavailable) || errors.Is(err, githubutil.ErrReviewHeadChanged) ||
				errors.Is(err, githubutil.ErrReviewBaseChanged) {
				return false, fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
			}
			workflow, _, _ := strings.Cut(summary, "\t")
			slices.Sort(missing)
			return false, fmt.Errorf("workflow dispatch %q completed, but required checks are missing on current head %s: %s: %w",
				workflow, expected.HeadRefOID, strings.Join(slices.Compact(missing), ", "), err)
		}
		checks = reconciled
	}
	if passed, _ := githubutil.CIStatus(githubutil.CheckStatuses(checks)); passed && bucket != "fail" {
		*observation = reviewCheckTiming{head: expected.HeadRefOID, greenAt: checksGreenAt(checks), observedAt: h.Now()}
	}
	return false, nil
}

func resumedRollupPending(checks []prCheckRollupEntry, required []string, observedPending map[string]bool) (missing, pending []string) {
	reported := make(map[string]bool, len(checks))
	for _, check := range checks {
		if check.Name == githubutil.ReviewCheckName || check.Context == githubutil.ReviewCheckName {
			continue
		}
		name := stringsx.FirstNonEmpty(check.Name, check.Context)
		if passed, failed := githubutil.CIStatus([]githubutil.StatusCheck{check.StatusCheck}); !passed && !failed {
			observedPending[name] = true
			pending = append(pending, name)
		}
		reported[name] = reported[name] || check.IsRequired
	}
	for _, name := range required {
		if !reported[name] {
			missing = append(missing, name)
		}
	}
	for name := range observedPending {
		if _, ok := reported[name]; !ok {
			pending = append(pending, name)
		}
	}
	return missing, pending
}

func checkWatchPending(err error) bool {
	var exit interface{ ExitCode() int }
	return errors.As(err, &exit) && exit.ExitCode() == 8
}
