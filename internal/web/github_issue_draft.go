package web

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

type issueDraftStatus struct {
	PRNumber      int       `json:"prNumber,omitempty"`
	Head          string    `json:"head,omitempty"`
	Owner         string    `json:"owner,omitempty"`
	Attempt       int       `json:"attempt,omitempty"`
	ClaimStatus   string    `json:"claimStatus,omitempty"`
	RequestID     string    `json:"requestId,omitempty"`
	Workflow      string    `json:"workflow,omitempty"`
	WorkflowState string    `json:"workflowState,omitempty"`
	MergeEnabled  *bool     `json:"mergeEnabled,omitempty"`
	RetryAt       time.Time `json:"retryAt,omitzero"`
	OwnerDetail   string    `json:"ownerDetail,omitempty"`
	Reason        string    `json:"reason"`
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
			writeJSONError(w, githubErrorStatus(w, http.StatusBadGateway, err), fmt.Errorf("read open pull requests for %s: %w", branch, err))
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
		writeJSONError(w, githubErrorStatus(w, http.StatusBadGateway, err), err)
		return
	}
	prURL := draft.issuePR(repository).URL
	status.Owner, status.Attempt = remote.InstanceID, remote.Claim.Attempt
	var record localruntime.IssueClaimRecord
	switch {
	case remote.Claim.ID == "":
		status.OwnerDetail = "GitHub has no recorded issue claim for this branch."
	case remote.InstanceID == "":
		status.OwnerDetail = "The GitHub claim does not identify its owning runtime."
	case remote.Claim.BaseBranch != draft.Base.Ref:
		status.OwnerDetail = "The recorded issue claim targets a different base branch."
	case s.IssueClaims == nil:
		status.OwnerDetail = "Local issue claim storage is unavailable."
	default:
		local, err := s.IssueClaims.Load(remote.Claim.ID)
		switch {
		case errors.Is(err, os.ErrNotExist):
			localOwner, err := s.IssueClaims.ExistingIdentity()
			switch {
			case err != nil:
				status.OwnerDetail = "The matching claim and local runtime identity are unavailable. Look up the recorded owner."
			case localOwner == status.Owner:
				status.OwnerDetail = "This runtime owns the claim. Its journal entry is missing. Inspect runtime storage and recovery history."
			default:
				status.OwnerDetail = "The claim belongs to a different runtime. Inspect the recorded owner for issue continuation."
			}
		case err != nil:
			status.OwnerDetail = "This runtime could not read the matching issue claim."
		case local.InstanceID != remote.InstanceID || local.Run.GitHubIssue.Number != number ||
			!strings.EqualFold(local.Run.GitHubIssue.Repository, repository) ||
			local.Run.GitHubIssue.Claim.Branch != branch || local.Run.GitHubIssue.Claim.BaseBranch != draft.Base.Ref ||
			local.Run.GitHubIssue.Claim.Attempt != remote.Claim.Attempt:
			status.OwnerDetail = "The local claim does not match the GitHub ownership record."
		default:
			knownPR := s.knownIssuePR(local)
			if knownPR != "" && !strings.EqualFold(knownPR, prURL) {
				status.OwnerDetail = "The local issue claim references a different pull request."
			} else {
				record = local
				status.OwnerDetail = "The matching issue claim is in this runtime's journal."
				status.ClaimStatus = stringsx.FirstNonEmpty(record.Control, record.State, record.Phase)
				status.RequestID, status.RetryAt = record.RequestID, record.NextAttemptAt
			}
		}
	}
	status.describeDraftContinuation(s.Workflows, record, repository, prURL, number)
	writeJSON(w, http.StatusOK, status)
}

func (status *issueDraftStatus) describeDraftContinuation(engine *workflow.Engine, record localruntime.IssueClaimRecord, repository, prURL string, number int) {
	policy := record.Run.Workflow
	if policy != nil && !policy.IsDefaultExecution() {
		status.Workflow = policy.Name
	}
	var run workflow.Run
	active := false
	journalUnavailable := false
	if engine != nil {
		runs, err := engine.Runs()
		journalUnavailable = err != nil
		if err == nil {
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
				continues := candidate.HasContinuation()
				if run.ID == "" || (continues && !active) ||
					(continues == active && candidate.UpdatedAt.After(run.UpdatedAt)) {
					run, active = candidate, continues
				}
			}
		}
	}
	if run.ID != "" {
		status.Workflow, status.WorkflowState, status.MergeEnabled = run.Workflow.Name, run.Status, &run.Workflow.Merge.Enabled
		if run.GitHubRetryAt.After(status.RetryAt) {
			status.RetryAt = run.GitHubRetryAt
		}
	}
	switch {
	case record.Control == "paused" || record.Control == "stopped":
		status.Reason = "Issue continuation was " + record.Control + " by the operator."
	case record.PRRecoveryBlocker != "" || record.State == "blocked":
		status.Reason = stringsx.FirstNonEmpty(record.PRRecoveryBlocker, record.FailureDetail(), "The issue claim is blocked. Inspect its recovery details.")
	case record.State == "retry_wait":
		status.Reason = stringsx.FirstNonEmpty(record.LastRecoveryError, record.Error, record.FailureDetail(), "The retained issue claim is waiting to retry.")
	case run.Reason != "":
		status.Reason = run.Reason
	case journalUnavailable:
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
