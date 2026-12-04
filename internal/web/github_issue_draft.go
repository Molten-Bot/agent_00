package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

type issueDraftStatus struct {
	PRNumber          int       `json:"prNumber,omitempty"`
	Head              string    `json:"head,omitempty"`
	Owner             string    `json:"owner,omitempty"`
	Attempt           int       `json:"attempt,omitempty"`
	ClaimStatus       string    `json:"claimStatus,omitempty"`
	RequestID         string    `json:"requestId,omitempty"`
	Workflow          string    `json:"workflow,omitempty"`
	WorkflowRequestID string    `json:"workflowRequestId,omitempty"`
	WorkflowState     string    `json:"workflowState,omitempty"`
	MergeEnabled      *bool     `json:"mergeEnabled,omitempty"`
	GitHubRetryAt     time.Time `json:"githubRetryAt,omitzero"`
	RetryAt           time.Time `json:"retryAt,omitzero"`
	OwnerDetail       string    `json:"ownerDetail,omitempty"`
	Reason            string    `json:"reason"`
}

// Inspect on demand so issue browsing and dashboard streaming incur no extra
// GitHub reads. The claim tag identifies the owner even on another instance.
func (s Server) handleGitHubIssueDraft(w http.ResponseWriter, r *http.Request, repository string, number int) {
	ctx := r.Context()
	branch := fmt.Sprintf("agent00-issue-%d", number)
	var draft githubIssuePullRequest
	for page := 1; ; page++ {
		prs, err := s.issueBranchPRPage(ctx, repository, branch, "open", page)
		if err != nil {
			s.writeDraftLookupFailure(w, repository, branch, number, githubIssuePullRequest{}, fmt.Errorf("read open pull requests for %s: %w", branch, err))
			return
		}
		for _, pr := range prs {
			if !pr.Draft || pr.State != "open" || !pr.matchesIssueBranch(repository, branch) {
				continue
			}
			if draft.Number != 0 && pr.Number != draft.Number {
				writeJSON(w, http.StatusOK, issueDraftStatus{Reason: "Multiple open drafts use the reserved issue branch. Inspect their base branches on GitHub."})
				return
			}
			draft = pr
		}
		if len(prs) < 100 {
			break
		}
	}
	if draft.Number == 0 {
		writeJSON(w, http.StatusOK, issueDraftStatus{Reason: "No open draft found on the reserved issue branch."})
		return
	}
	status := issueDraftStatus{PRNumber: draft.Number, Head: draft.Head.SHA}
	remote, err := s.latestIssueAttempt(ctx, repository, number)
	if err != nil {
		s.writeDraftLookupFailure(w, repository, branch, number, draft, err)
		return
	}
	prURL := draft.issuePR(repository).URL
	var record localruntime.IssueClaimRecord
	claimMatchesDraft := false
	switch {
	case remote.Claim.ID == "":
		status.OwnerDetail = "GitHub has no recorded issue claim for this branch."
	case remote.InstanceID == "":
		status.OwnerDetail = "The GitHub claim does not identify its owning runtime."
	case remote.Claim.BaseBranch != draft.Base.Ref:
		status.OwnerDetail = "The recorded issue claim targets a different base branch."
	case s.IssueClaims == nil:
		claimMatchesDraft = true
		status.OwnerDetail = "Local issue claim storage is unavailable."
	default:
		claimMatchesDraft = true
		local, err := s.IssueClaims.Load(remote.Claim.ID)
		issue := local.Run.GitHubIssue
		switch {
		case errors.Is(err, os.ErrNotExist):
			localOwner, err := s.IssueClaims.ExistingIdentity()
			switch {
			case err != nil:
				status.OwnerDetail = "The matching claim and local runtime identity are unavailable. Look up the recorded owner."
			case localOwner == remote.InstanceID:
				status.OwnerDetail = "This runtime owns the claim. Its journal entry is missing. Inspect runtime storage and recovery history."
			default:
				status.OwnerDetail = "The claim belongs to a different runtime. Inspect the recorded owner for issue continuation."
			}
		case err != nil:
			status.OwnerDetail = "This runtime could not read the matching issue claim."
		case local.InstanceID != remote.InstanceID || issue == nil || issue.Claim == nil || issue.Number != number ||
			!strings.EqualFold(issue.Repository, repository) ||
			issue.Claim.Branch != branch || issue.Claim.BaseBranch != draft.Base.Ref ||
			issue.Claim.Attempt != remote.Claim.Attempt:
			claimMatchesDraft = false
			status.OwnerDetail = "The local claim does not match the GitHub ownership record."
		default:
			knownPR := s.knownIssuePR(local)
			if knownPR != "" && !strings.EqualFold(knownPR, prURL) {
				claimMatchesDraft = false
				status.OwnerDetail = "The local issue claim references a different pull request."
			} else {
				record = local
				status.OwnerDetail = "The matching issue claim is in this runtime's journal."
				status.setClaimState(record)
			}
		}
	}
	if claimMatchesDraft {
		status.Owner, status.Attempt = remote.InstanceID, remote.Claim.Attempt
	}
	runs, journalErr := s.draftWorkflowRuns()
	status.describeDraftContinuation(runs, journalErr, record, repository, prURL, number)
	writeJSON(w, http.StatusOK, status)
}

func (status *issueDraftStatus) setClaimState(record localruntime.IssueClaimRecord) {
	status.ClaimStatus = stringsx.FirstNonEmpty(record.Control, record.State, record.Phase)
	status.RequestID, status.RetryAt = record.RequestID, record.NextAttemptAt
}

func (s Server) draftWorkflowRuns() ([]workflow.Run, error) {
	if s.Workflows == nil {
		return nil, nil
	}
	return s.Workflows.Runs()
}

func (s Server) writeDraftLookupFailure(w http.ResponseWriter, repository, branch string, number int, draft githubIssuePullRequest, err error) {
	var rate *githubutil.RateLimitError
	if !errors.As(err, &rate) {
		writeJSONError(w, http.StatusBadGateway, err)
		return
	}

	status := issueDraftStatus{PRNumber: draft.Number, Head: draft.Head.SHA, GitHubRetryAt: rate.RetryAt,
		OwnerDetail: "GitHub cooldown is active. Claim ownership could not be refreshed."}
	var prURL string
	if draft.Number != 0 {
		prURL = draft.issuePR(repository).URL
	}
	runs, journalErr := s.draftWorkflowRuns()
	var record localruntime.IssueClaimRecord
	pendingAttempt := 0
	ambiguous := false
	// Match explicit local PR links only. A claim or run for the issue alone
	// cannot tell us which PR exists on the reserved branch.
	matchPR := func(link string) bool {
		if !strings.EqualFold(githubutil.PullRequestRepository(link), repository) {
			return false
		}
		if prURL == "" {
			prURL = link
		}
		if strings.EqualFold(link, prURL) {
			return true
		}
		ambiguous = draft.Number == 0
		return false
	}
	if s.IssueClaims != nil {
		records, _ := s.IssueClaims.List()
		for _, candidate := range records {
			issue := candidate.Run.GitHubIssue
			if issue == nil || issue.Claim == nil || issue.Number != number || issue.Claim.Branch != branch ||
				!strings.EqualFold(issue.Repository, repository) ||
				(draft.Number != 0 && issue.Claim.BaseBranch != draft.Base.Ref) ||
				candidate.PRAlreadyMerged || candidate.PRMerged() || !candidate.MergeHistoryTime().IsZero() ||
				!matchPR(s.knownIssuePR(candidate)) {
				continue
			}
			// Durable retries can inherit the PR link before publishing their claim tag.
			// Legacy records only reached submission after publishing the tag.
			legacySubmitted := candidate.Version == 0 && (candidate.Phase == "submitting" || candidate.Phase == "submitted")
			if !candidate.RemoteRecorded && !legacySubmitted {
				pendingAttempt = max(pendingAttempt, issue.Claim.Attempt)
				continue
			}
			if record.ID == "" || issue.Claim.Attempt > record.Run.GitHubIssue.Claim.Attempt {
				record = candidate
			}
		}
	}
	if draft.Number == 0 {
		for _, run := range runs {
			if run.Item.Kind == "issue" && run.Item.Number == number && strings.EqualFold(run.Item.Repository, repository) && !run.PRMergeConfirmed() {
				matchPR(run.LinkedPRURL())
			}
		}
		if prURL == "" || ambiguous {
			writeJSONError(w, githubErrorStatus(w, http.StatusBadGateway, err), err)
			return
		}
		status.PRNumber, _ = strconv.Atoi(githubutil.PullRequestSelector(prURL))
	}
	if record.ID != "" {
		status.Owner, status.Attempt = record.InstanceID, record.Run.GitHubIssue.Claim.Attempt
		status.OwnerDetail = "GitHub cooldown is active. Claim ownership is from this runtime's journal."
		status.setClaimState(record)
	}
	if pendingAttempt > status.Attempt {
		status.OwnerDetail += fmt.Sprintf(" Claim publication for local attempt %d is unconfirmed.", pendingAttempt)
	}
	status.describeDraftContinuation(runs, journalErr, record, repository, prURL, number)
	writeJSON(w, http.StatusOK, status)
}

func draftClaimHold(record localruntime.IssueClaimRecord) string {
	switch {
	case record.Control == "paused" || record.Control == "stopped":
		return "Issue continuation was " + record.Control + " by the operator."
	case record.PRRecoveryBlocker != "" || record.State == "blocked":
		return stringsx.FirstNonEmpty(record.PRRecoveryBlocker, record.Error, record.RunError, "The issue claim is blocked. Inspect its recovery details.")
	case record.State == "retry_wait":
		return stringsx.FirstNonEmpty(record.LastRecoveryError, record.Error, record.FailureDetail(), "The retained issue claim is waiting to retry.")
	default:
		return ""
	}
}

func (status *issueDraftStatus) describeDraftContinuation(runs []workflow.Run, journalErr error, record localruntime.IssueClaimRecord, repository, prURL string, number int) {
	policy := record.Run.Workflow
	if policy != nil && !policy.IsDefaultExecution() {
		status.Workflow = policy.Name
	}
	hold := draftClaimHold(record)
	var run workflow.Run
	active, independent := false, false
	for _, candidate := range runs {
		if !strings.EqualFold(candidate.Item.Repository, repository) {
			continue
		}
		linkedPR := candidate.LinkedPRURL()
		switch candidate.Item.Kind {
		case "issue":
			if candidate.Item.Number != number || (linkedPR != "" && !strings.EqualFold(linkedPR, prURL)) {
				continue
			}
			if policy == nil {
				// Without a matching claim, the receipt must identify the draft itself.
				if linkedPR == "" {
					continue
				}
			} else if candidate.ID != policy.EventID || candidate.Workflow.ID != policy.ID ||
				candidate.RequestID != record.RequestID {
				continue
			}
		case "pr":
			if !strings.EqualFold(stringsx.FirstNonEmpty(linkedPR, candidate.Item.URL), prURL) {
				continue
			}
		default:
			continue
		}
		// Polling a failed PR can update its timestamp without resuming work.
		independentPR := candidate.Item.Kind == "pr" && (record.RequestID == "" || candidate.RequestID != record.RequestID)
		continues := candidate.HasContinuation()
		if independentPR && !continues && (hold != "" || (candidate.Status == "failed" && record.ID != "")) {
			continue
		}
		if hold != "" {
			continues = independentPR
		}
		if run.ID == "" || (continues && !active) ||
			(continues == active && candidate.UpdatedAt.After(run.UpdatedAt)) {
			run, active, independent = candidate, continues, independentPR
		}
	}
	if run.ID != "" {
		status.Workflow, status.WorkflowState, status.MergeEnabled = run.Workflow.Name, run.Status, &run.Workflow.Merge.Enabled
		if independent {
			status.WorkflowRequestID = run.RequestID
			status.RetryAt = run.GitHubRetryAt
			status.Reason = stringsx.FirstNonEmpty(run.Reason, "See the saved workflow state for this draft.")
			return
		}
		if run.GitHubRetryAt.After(status.RetryAt) {
			status.RetryAt = run.GitHubRetryAt
		}
	}
	switch {
	case hold != "":
		status.Reason = hold
	case run.Reason != "":
		status.Reason = run.Reason
	case journalErr != nil:
		status.Reason = "The workflow journal could not be read."
	case record.Error != "" || record.ReviewDetail != "":
		status.Reason = stringsx.FirstNonEmpty(record.Error, record.ReviewDetail)
	case run.ID != "":
		status.Reason = "See the saved workflow state for this draft."
	case record.State == "verifying":
		status.Reason = "The retained issue claim is waiting for draft verification."
	case record.State == "queued" || record.State == "reserving":
		status.Reason = "The retained issue claim is waiting for a worker."
	case record.State == "running" || record.State == "running_agent":
		status.Reason = "The retained issue claim records an in-progress attempt."
	case record.ID != "":
		status.Reason = "No matching workflow continuation is recorded here. See the saved issue claim state."
	default:
		status.Reason = "No matching workflow continuation is recorded here."
	}
}
