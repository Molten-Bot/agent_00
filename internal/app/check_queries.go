package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
)

// ErrChecksUnavailable leaves verification pending when GitHub cannot supply
// current check evidence.
var ErrChecksUnavailable = errors.New("waiting for GitHub check verification")

var errCheckHeadMismatch = fmt.Errorf("%w: pull request head changed or is still propagating", ErrChecksUnavailable)
var errCheckQueryUnauthorized = fmt.Errorf("%w: GitHub check query returned HTTP 401 during an outage", ErrChecksUnavailable)

// ErrCheckAccessRetry marks the single deferred attempt granted after a valid login probe.
var ErrCheckAccessRetry = fmt.Errorf("%w; GitHub login is still valid", errCheckQueryUnauthorized)
var errCheckQueryAuthRequired = errors.New("verify GitHub credential access to pull request checks")

// IsTerminalCheckAuthError reports a credential failure that requires operator action.
func IsTerminalCheckAuthError(err error) bool {
	return errors.Is(err, errCheckQueryAuthRequired) ||
		(!errors.Is(err, ErrChecksUnavailable) && isGitHubAuthFailure(execx.Result{}, err))
}

const checkQueryTimeout = 30 * time.Second

type checkQueryRunner struct {
	h              Harness
	phase          string
	afterAdmission func(context.Context) error
}

func (r checkQueryRunner) Run(ctx context.Context, cmd execx.Command) (execx.Result, error) {
	if r.afterAdmission != nil {
		if err := r.afterAdmission(ctx); err != nil {
			return execx.Result{}, err
		}
	}
	return r.h.runCommandUnchecked(ctx, r.phase, cmd)
}

func (h Harness) runGitHubCommand(ctx context.Context, cooldown *githubutil.Cooldown, phase string, cmd execx.Command) (execx.Result, error) {
	return h.runGitHubCommandAfterWriteSlot(ctx, cooldown, phase, cmd, nil)
}

func (h Harness) runGitHubCommandAfterWriteSlot(ctx context.Context, cooldown *githubutil.Cooldown, phase string, cmd execx.Command, check func(context.Context) error) (execx.Result, error) {
	for {
		var res execx.Result
		var err error
		runner := checkQueryRunner{h: h, phase: phase}
		if check == nil {
			res, err = cooldown.Run(ctx, runner, cmd, false)
		} else {
			res, err = cooldown.RunAfterWriteSlot(ctx, runner, cmd, false, check)
		}
		var rate *githubutil.RateLimitError
		if !h.WaitForGitHub || !errors.As(err, &rate) ||
			(!githubutil.IsReadCommand(cmd) && (!rate.Rejected || !isIndependentGitHubWrite(cmd))) {
			return res, err
		}
		h.logf("stage=%s status=waiting action=github_rate_limit retry_at=%s", phase, rate.RetryAt.UTC().Format(time.RFC3339))
		if err := waitForGitHubCooldown(ctx, cooldown, rate.RetryAt); err != nil {
			return res, errors.Join(rate, err)
		}
	}
}

var errWorkflowDispatchNotNeeded = errors.New("checks already reported on the current pull request head")

var errCommitChecksReported = errors.New("completed checks reported in the current head commit inventory")

var errCommitChecksPending = errors.New("pending checks reported in the current head commit inventory")

var errGitHubTaskPaused = errors.New("task paused during GitHub work")

func (h Harness) checkGitHubPollPause(ctx context.Context) error {
	if h.TaskPaused != nil && h.TaskPaused() {
		return errGitHubTaskPaused
	}
	return ctx.Err()
}

func (h Harness) runPausableGitHubWrite(ctx context.Context, phase string, cmd execx.Command, check func(context.Context, Harness) error) (execx.Result, error) {
	// A pause inside admission must release the permit before waiting for Resume.
	admitted := h
	admitted.WaitForGitHub = false
	admitted.WaitForGitHubPoll = h.checkGitHubPollPause
	finalCheck := func(ctx context.Context) error {
		if err := admitted.waitForGitHubPoll(ctx); err != nil {
			return err
		}
		if err := check(ctx, admitted); err != nil {
			return err
		}
		return admitted.waitForGitHubPoll(ctx)
	}
	writer := h
	checkAfterAdmission := finalCheck
	if runner, ok := h.Runner.(interface {
		WithCommandPreflight(func(context.Context) error) execx.Runner
	}); ok {
		// A claimed issue verifies ownership remotely before executing the write.
		writer.Runner = runner.WithCommandPreflight(finalCheck)
		checkAfterAdmission = admitted.waitForGitHubPoll
	}
	for {
		if err := h.waitForGitHubPoll(ctx); err != nil {
			return execx.Result{}, err
		}
		res, err := writer.runGitHubCommandAfterWriteSlot(ctx, h.GitHubCooldown, phase, cmd, checkAfterAdmission)
		if !errors.Is(err, errGitHubTaskPaused) {
			return res, err
		}
	}
}

func (h Harness) dispatchMissingChecks(ctx context.Context, repo repoWorkspace, head string) error {
	ctx = githubutil.WithDefaultCaller(ctx, "worker_checks")
	_, err := h.runPausableGitHubWrite(ctx, "checks", workflowDispatchCommand(repo.Dir, repo.Branch), func(ctx context.Context, queries Harness) error {
		stateCmd := prStateViewCommand(repo.Dir, repo.PRURL, "id")
		if repo.ReviewSanitize {
			stateCmd = commandWithoutGitHubTokenEnv(stateCmd)
		}
		state, err := queries.readCheckPRState(ctx, stateCmd)
		if err != nil {
			if errors.Is(err, errCheckQueryAuthRequired) {
				return err
			}
			return fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		if err := checkPRMatches(state, repo, head); err != nil {
			return fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		checks, err := queries.readPRCheckRollup(ctx, repo, state.ID, head, false)
		if err != nil {
			if errors.Is(err, errCheckQueryAuthRequired) {
				return err
			}
			return fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		for _, check := range checks {
			if check.Name != githubutil.ReviewCheckName && check.Context != githubutil.ReviewCheckName {
				return errWorkflowDispatchNotNeeded
			}
		}
		number, _ := strconv.Atoi(githubutil.PullRequestSelector(repo.PRURL))
		pr := githubutil.CheckPullRequest{Number: number, HeadRefOID: head}
		present, pending, err := githubutil.CommitChecksForDispatch(ctx, queries.checkEvidenceReader(repo, "checks"),
			githubutil.PullRequestRepository(repo.PRURL), pr)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		if pending {
			return errCommitChecksPending
		}
		if present {
			return errCommitChecksReported
		}
		return nil
	})
	return err
}

func waitForGitHubCooldown(ctx context.Context, cooldown *githubutil.Cooldown, retryAt time.Time) error {
	defer tasktiming.Enter(ctx, tasktiming.GitHub)()
	return cooldown.Wait(ctx, retryAt)
}

// These writes do not depend on previously read review evidence. A definite
// rejection allows retry without repeating a successful write.
func isIndependentGitHubWrite(cmd execx.Command) bool {
	switch {
	case len(cmd.Args) >= 4 && slices.Equal(cmd.Args[:3], []string{"api", "--method", "POST"}):
		return strings.HasSuffix(cmd.Args[3], "/labels") || strings.HasSuffix(cmd.Args[3], "/assignees")
	case len(cmd.Args) >= 2:
		switch cmd.Args[0] + " " + cmd.Args[1] {
		case "issue edit", "pr draft", "pr edit", "pr comment", "repo fork", "workflow run":
			return true
		case "pr ready":
			return slices.Contains(cmd.Args[2:], "--undo")
		}
	}
	return false
}

func (h Harness) runPausableGitHubRead(ctx context.Context, phase string, cmd execx.Command, timeout time.Duration, include bool) (execx.Result, error) {
	runner := checkQueryRunner{h: h, phase: phase, afterAdmission: h.checkGitHubPollPause}
	for {
		if err := h.waitForGitHubPoll(ctx); err != nil {
			return execx.Result{}, err
		}
		queryCtx := ctx
		cancel := func() {}
		if timeout > 0 {
			queryCtx, cancel = context.WithTimeout(ctx, timeout)
		}
		res, err := h.GitHubCooldown.Run(queryCtx, runner, cmd, include)
		cancel()
		if !errors.Is(err, errGitHubTaskPaused) {
			return res, err
		}
		// Admission has released the shared permit. Resume can wait outside it.
	}
}

func (h Harness) runCheckQuery(ctx context.Context, phase string, cmd execx.Command, timeout time.Duration) (execx.Result, error) {
	sleep := h.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	queryCtx := githubutil.WithCaller(ctx, "worker_checks")
	for attempt := 0; ; attempt++ {
		res, err := h.runPausableGitHubRead(queryCtx, phase, cmd, timeout, h.ResumeIssueWorkspace)
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var rate *githubutil.RateLimitError
		if errors.As(err, &rate) {
			if h.WaitForGitHub && !h.ResumeIssueWorkspace {
				h.logf("stage=%s status=waiting action=github_rate_limit retry_at=%s", phase, rate.RetryAt.UTC().Format(time.RFC3339))
				if waitErr := waitForGitHubCooldown(ctx, h.GitHubCooldown, rate.RetryAt); waitErr == nil {
					attempt = -1
					continue
				} else {
					err = errors.Join(err, waitErr)
				}
			}
			// Let recovery schedule the next read. A server retry deadline can
			// outlive this worker's entire check budget.
			return res, fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		if err == nil {
			return res, err
		}
		queryErr := fmt.Errorf("%w: %s", err, res.Stderr)
		if strings.Contains(strings.ToLower(queryErr.Error()), "http 401") {
			// Only a 401 preceded by a transient failure in this retry batch
			// qualifies for recovery. A fresh batch that starts with 401 fails.
			if h.ResumeIssueWorkspace && (phase == "checks" || phase == "pr_verification") {
				if attempt > 0 {
					return res, h.confirmCheckQueryAuthentication(ctx, phase, cmd, queryErr)
				}
				return res, fmt.Errorf("%w: %w", errCheckQueryAuthRequired, queryErr)
			}
			return res, err
		}
		if !IsTransientGitHubReadError(queryErr) {
			return res, err
		}
		if attempt == 2 {
			return res, fmt.Errorf("%w: GitHub check query retries exhausted: %w", ErrChecksUnavailable, err)
		}
		delay := time.Second << attempt
		h.logf("stage=%s status=waiting reason=github_query_unavailable retry=%d/2 delay_s=%d", phase, attempt+1, int(delay.Seconds()))
		if err := sleep(ctx, delay); err != nil {
			return res, err
		}
	}
}

func (h Harness) confirmCheckQueryAuthentication(ctx context.Context, phase string, cmd execx.Command, queryErr error) error {
	// Use the check's credential environment and bypass the identity cache.
	probe := ghCommand(cmd.Dir, "api", "user", "--jq", ".login // empty")
	probe.Env = cmd.Env
	res, err := h.runPausableGitHubRead(githubutil.WithCaller(ctx, "worker_checks"), phase, probe, checkQueryTimeout, false)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if errors.Is(err, errGitHubTaskPaused) {
		return err
	}
	if err == nil && strings.TrimSpace(res.Stdout) != "" {
		if h.CheckAccessRetryUsed {
			return fmt.Errorf("%w: checks repeatedly returned HTTP 401 despite a valid GitHub login", errCheckQueryAuthRequired)
		}
		return ErrCheckAccessRetry
	}
	var rate *githubutil.RateLimitError
	if errors.As(err, &rate) {
		return fmt.Errorf("%w: %w", errCheckQueryUnauthorized, rate)
	}
	if isGitHubAuthFailure(res, err) {
		return fmt.Errorf("%w: GitHub also rejected the login probe: %w", errCheckQueryAuthRequired, queryErr)
	}
	if err != nil {
		return fmt.Errorf("%w: login probe failed: %w", errCheckQueryUnauthorized, err)
	}
	return fmt.Errorf("%w: empty login probe response", errCheckQueryUnauthorized)
}

func (h Harness) loadCheckPRState(ctx context.Context, repoDir, prURL string) (prStateView, error) {
	return h.readCheckPRState(ctx, prStateViewCommand(repoDir, prURL))
}

func (h Harness) readCheckPRState(ctx context.Context, cmd execx.Command) (prStateView, error) {
	return h.readPRStateForPolling(ctx, "checks", cmd)
}

func (h Harness) readPRStateForPolling(ctx context.Context, phase string, cmd execx.Command) (prStateView, error) {
	res, err := h.runCheckQuery(ctx, phase, cmd, checkQueryTimeout)
	if err != nil {
		return prStateView{}, fmt.Errorf("read pull request head for checks: %w", err)
	}
	var state prStateView
	if err := json.Unmarshal([]byte(res.Stdout), &state); err != nil {
		return prStateView{}, fmt.Errorf("%w: decode pull request head for checks: %w", ErrChecksUnavailable, err)
	}
	return state, nil
}

func (h Harness) requireCheckHead(ctx context.Context, repo repoWorkspace, expected string) error {
	state, err := h.loadCheckPRState(ctx, repo.Dir, repo.PRURL)
	if err != nil {
		return err
	}
	return checkHeadMatches(state, expected)
}

// Give GitHub a short window to catch up after publication. A watch on the
// previous head could otherwise trigger a repair using stale CI results.
func (h Harness) waitForPublishedCheckHead(ctx context.Context, repo repoWorkspace, expected string) error {
	sleep := h.Sleep
	if sleep == nil {
		sleep = sleepWithContext
	}
	for attempt := 0; ; attempt++ {
		err := h.requireCheckHead(ctx, repo, expected)
		if !errors.Is(err, errCheckHeadMismatch) || expected == "" || attempt == 5 {
			return err
		}
		h.logf("stage=checks status=waiting action=wait_for_published_head expected_head=%s retry=%d/5", expected, attempt+1)
		if err := sleep(ctx, 2*time.Second); err != nil {
			return err
		}
	}
}

func checkHeadMatches(state prStateView, expected string) error {
	if pullRequestStateIsMerged(state) {
		return githubutil.ErrReviewInterrupted
	}
	if state.State == "" {
		return fmt.Errorf("%w: pull request state was missing", ErrChecksUnavailable)
	}
	if !pullRequestStateIsOpen(state) {
		return fmt.Errorf("pull request must be open to verify checks")
	}
	if expected == "" || state.HeadRefOID != expected {
		return errCheckHeadMismatch
	}
	return nil
}

func checkPRMatches(state prStateView, repo repoWorkspace, expected string) error {
	if err := checkHeadMatches(state, expected); err != nil {
		return err
	}
	if state.BaseRefName != repo.BaseBranch || state.HeadRefName != repo.Branch {
		return fmt.Errorf("%w: pull request branches changed while verifying checks", ErrIssueBranchRecovery)
	}
	return nil
}

const prCheckRollupQuery = githubutil.PRCheckRollupQuery

type prCheckRollupEntry = githubutil.PRCheck

type reviewCheckTiming struct {
	head                string
	greenAt, observedAt time.Time
}

func (h Harness) readPRCheckRollup(ctx context.Context, repo repoWorkspace, id, expected string, ready bool) ([]prCheckRollupEntry, error) {
	pr := githubutil.CheckPullRequest{ID: id, HeadRefOID: expected, BaseRefName: repo.BaseBranch, HeadRefName: repo.Branch}
	checks, err := githubutil.ReadPRCheckRollup(ctx, h.checkEvidenceReader(repo, "checks"), pr)
	switch {
	case err == nil, errors.Is(err, githubutil.ErrReviewInterrupted):
		return checks, err
	case errors.Is(err, githubutil.ErrReviewHeadChanged):
		if ready {
			return nil, err
		}
		return nil, errCheckHeadMismatch
	case errors.Is(err, githubutil.ErrReviewBaseChanged):
		return nil, fmt.Errorf("%w: pull request branches changed while verifying checks", ErrIssueBranchRecovery)
	case errors.Is(err, errCheckQueryAuthRequired):
		return nil, err
	default:
		return nil, fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
	}
}

func (h Harness) checkEvidenceReader(repo repoWorkspace, phase string) githubutil.ReviewCommand {
	return func(ctx context.Context, args ...string) (string, error) {
		cmd := ghCommand(repo.Dir, args...)
		if repo.ReviewSanitize {
			cmd = commandWithoutGitHubTokenEnv(cmd)
		}
		res, err := h.runCheckQuery(ctx, phase, cmd, checkQueryTimeout)
		if err != nil && res.Stderr != "" {
			return res.Stdout, fmt.Errorf("%w: %s", err, res.Stderr)
		}
		return res.Stdout, err
	}
}

func (h Harness) confirmHeadChecks(ctx context.Context, repo *repoWorkspace, expected string, ready, watchEmpty bool) error {
	stateCmd := prStateViewCommand(repo.Dir, repo.PRURL, "id")
	if repo.ReviewSanitize {
		stateCmd = commandWithoutGitHubTokenEnv(stateCmd)
	}
	state, err := h.readCheckPRState(ctx, stateCmd)
	if err != nil {
		return err
	}
	if ready {
		if pullRequestStateIsMerged(state) {
			return githubutil.ErrReviewInterrupted
		}
		if state.HeadRefOID == "" {
			return githubutil.ErrReviewHeadUnavailable
		}
		if state.HeadRefOID != expected {
			return githubutil.ErrReviewHeadChanged
		}
		// Journaled review completion can run after the checkout is removed.
		if repo.BaseBranch == "" {
			repo.BaseBranch = state.BaseRefName
		}
		if repo.Branch == "" {
			repo.Branch = state.HeadRefName
		}
		if repo.BaseBranch == "" || repo.Branch == "" {
			return fmt.Errorf("%w: pull request base or head branch was missing", ErrChecksUnavailable)
		}
	}
	if err := checkPRMatches(state, *repo, expected); err != nil {
		return err
	}
	required, err := h.requiredCIStatusChecks(ctx, *repo, ready)
	if err != nil {
		return err
	}
	checks, err := h.readPRCheckRollup(ctx, *repo, state.ID, expected, ready)
	if err != nil {
		return err
	}
	var watched []string
	if scope := h.IssueWatchedChecks; scope != nil && scope.Head == expected && repo.PRURL == h.IssueChecksPRURL {
		watched = scope.Names
	}
	if ready {
		if receipt := repo.ReviewReceipt; receipt != nil && receipt.Head == expected && receipt.PRURL == repo.PRURL {
			watched = append(slices.Clone(watched), receipt.DraftCheckNames...)
		}
	}
	verifyAll := ready || watchEmpty
	missing, err := validateHeadChecks(checks, watched, required, verifyAll)
	if missing || (err == nil && watchEmpty) {
		inventory := githubutil.UsePaginatedRollup
		if watchEmpty {
			inventory = githubutil.CheckCommitInventory
		}
		checks, err = h.reconcileCurrentCheckRollup(ctx, *repo, state, checks, watched, inventory)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrChecksUnavailable, err)
		}
		_, err = validateHeadChecks(checks, watched, required, verifyAll)
	}
	if err != nil {
		return err
	}
	if watchEmpty {
		if passed, _ := githubutil.CIStatus(githubutil.CheckStatuses(checks)); !passed {
			return fmt.Errorf("%w: current check results are pending or missing", ErrChecksUnavailable)
		}
	}
	if !ready {
		repo.ReviewChecks.greenAt = checksGreenAt(checks)
	}
	return nil
}

func (h Harness) reconcileCurrentCheckRollup(ctx context.Context, repo repoWorkspace, state prStateView, checks []prCheckRollupEntry, observed []string, inventory githubutil.CheckInventoryMode) ([]prCheckRollupEntry, error) {
	number, _ := strconv.Atoi(githubutil.PullRequestSelector(repo.PRURL))
	pr := githubutil.CheckPullRequest{
		ID: state.ID, Number: number, HeadRefOID: state.HeadRefOID, BaseRefName: state.BaseRefName, HeadRefName: state.HeadRefName,
	}
	return githubutil.ReconcileCheckRollup(ctx, h.checkEvidenceReader(repo, "checks"),
		githubutil.PullRequestRepository(repo.PRURL), pr, checks, observed, inventory)
}

func validateHeadChecks(checks []prCheckRollupEntry, watched, required []string, ready bool) (missing bool, err error) {
	visible := make(map[string]bool, len(watched))
	passing := make(map[string]bool, len(required))
	for _, check := range checks {
		if check.Name == githubutil.ReviewCheckName || check.Context == githubutil.ReviewCheckName {
			continue
		}
		if !ready && !check.IsRequired && len(watched) == 0 {
			continue
		}
		name := check.Name
		if name == "" {
			name = check.Context
		}
		passed, failed := githubutil.CIStatus([]githubutil.StatusCheck{check.StatusCheck})
		if failed {
			return false, fmt.Errorf("check %q failed on the current pull request head", name)
		}
		if (ready || len(watched) > 0) && !passed {
			return false, fmt.Errorf("%w: check %q is still pending on the reviewed head", ErrChecksUnavailable, name)
		}
		visible[name] = true
		if !check.IsRequired {
			continue
		}
		if previous, seen := passing[name]; seen {
			passed = passed && previous
		}
		passing[name] = passed
	}
	for _, name := range watched {
		if !visible[name] {
			return true, fmt.Errorf("%w: watched check %q is missing", ErrChecksUnavailable, name)
		}
	}
	for _, name := range required {
		if passed, present := passing[name]; !passed {
			return !present, fmt.Errorf("%w: required check %q has no passing result on the current head", ErrChecksUnavailable, name)
		}
	}
	return false, nil
}

func checksGreenAt(checks []prCheckRollupEntry) time.Time {
	var greenAt time.Time
	for _, check := range checks {
		if check.Name == githubutil.ReviewCheckName || check.Context == githubutil.ReviewCheckName {
			continue
		}
		passed, _ := githubutil.CIStatus([]githubutil.StatusCheck{check.StatusCheck})
		finished, err := time.Parse(time.RFC3339Nano, stringsx.FirstNonEmpty(check.CompletedAt, check.CreatedAt))
		if !passed || err != nil || finished.IsZero() {
			return time.Time{}
		}
		if finished.After(greenAt) {
			greenAt = finished
		}
	}
	return greenAt
}

func (h Harness) requiredCIStatusChecks(ctx context.Context, repo repoWorkspace, requireEvidence bool) ([]string, error) {
	target := githubutil.PullRequestRepository(repo.PRURL)
	if requireEvidence {
		required, err := githubutil.RequiredCheckNames(ctx, h.checkEvidenceReader(repo, "checks"), target, repo.BaseBranch)
		if err != nil {
			return nil, fmt.Errorf("load required checks: %w", err)
		}
		return required, nil
	}
	required, err := h.configuredRequiredStatusChecks(ctx, repo.Dir, target, repo.BaseBranch, repo.ReviewSanitize)
	if err != nil {
		return nil, fmt.Errorf("load required checks: %w", err)
	}
	rules, err := githubutil.RequiredBranchRuleStatusChecks(ctx, func(ctx context.Context, args ...string) (string, error) {
		cmd := ghCommand(repo.Dir, args...)
		if repo.ReviewSanitize {
			cmd = commandWithoutGitHubTokenEnv(cmd)
		}
		res, err := h.runCheckQuery(ctx, "checks", cmd, checkQueryTimeout)
		return res.Stdout, err
	}, target, repo.BaseBranch)
	if err != nil {
		return nil, fmt.Errorf("load required ruleset checks: %w", err)
	}
	required = append(required, rules...)
	return slices.DeleteFunc(required, func(name string) bool { return name == githubutil.ReviewCheckName }), nil
}

// A preserved checkout can be behind a newer published commit. Advance only
// by fast-forwarding the reserved branch, and check the fetched object before
// using it for review or remediation.
func (h Harness) syncChecksResumeHead(ctx context.Context, repo repoWorkspace, expected string) error {
	if expected == "" {
		return fmt.Errorf("%w: GitHub has not reported the pull request head", ErrChecksUnavailable)
	}
	head, err := h.currentHead(ctx, repo)
	if err != nil || head == expected {
		return err
	}
	if res, err := h.runCommand(ctx, "git", fetchBranchFromRemoteCommand(repo.Dir, repoPushRemote(repo), "refs/heads/"+repo.Branch)); err != nil {
		if IsTransientGitHubReadError(fmt.Errorf("%w: %s", err, res.Stderr)) {
			return fmt.Errorf("%w: fetch the published PR head: %w", ErrChecksUnavailable, err)
		}
		return err
	}
	res, err := h.runCommand(ctx, "git", gitCommand(repo.Dir, "rev-parse", "FETCH_HEAD"))
	if err != nil {
		return err
	}
	if strings.TrimSpace(res.Stdout) != expected {
		return fmt.Errorf("%w: pull request metadata and published branch head differ", ErrChecksUnavailable)
	}
	if _, err := h.runCommand(ctx, "git", gitCommand(repo.Dir, "merge", "--ff-only", "--no-overwrite-ignore", expected)); err != nil {
		if errors.Is(err, ErrChecksUnavailable) {
			return err
		}
		return fmt.Errorf("%w: cannot fast-forward the saved checkout to the published pull request head: %v", ErrIssueBranchRecovery, err)
	}
	// Git also accepts --ff-only when the published commit is already an
	// ancestor of HEAD. In that case the retained commits are still local.
	head, err = h.currentHead(ctx, repo)
	if err != nil {
		return err
	}
	if head != expected {
		return fmt.Errorf("%w: saved checkout is at %s but the published PR head is %s; inspect the retained commits on %q and reconcile the branch before using Recover / retry", ErrIssueBranchRecovery, head, expected, repo.Branch)
	}
	return nil
}
