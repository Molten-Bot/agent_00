package githubutil

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultCIWorkflowPath = ".github/workflows/ci.yml"
	maxCheckPages         = 10
	checkEvidenceTimeout  = 45 * time.Second
)

type CheckPullRequest struct {
	ID, State, HeadRefOID, BaseRefName, HeadRefName string
	Number                                          int
	IsCrossRepository                               *bool
}

func (pr CheckPullRequest) matches(current CheckPullRequest) error {
	if current.State == "MERGED" {
		return ErrReviewInterrupted
	}
	if pr.HeadRefOID == "" || current.HeadRefOID == "" {
		return ErrReviewHeadUnavailable
	}
	if current.HeadRefOID != pr.HeadRefOID {
		return ErrReviewHeadChanged
	}
	if current.State != "OPEN" {
		return fmt.Errorf("pull request must be open to verify checks")
	}
	if pr.BaseRefName == "" || pr.HeadRefName == "" || current.BaseRefName != pr.BaseRefName || current.HeadRefName != pr.HeadRefName {
		return ErrReviewBaseChanged
	}
	return nil
}

// Read GitHub's required flag alongside the commit OID so that a same-name
// optional check or a result from a different commit cannot satisfy the gate.
const PRCheckRollupQuery = `query($id: ID!, $endCursor: String) {
  node(id: $id) {
    ... on PullRequest {
      state baseRefName headRefName headRefOid
      commits(last: 1) {
        nodes {
          commit {
            oid
            statusCheckRollup {
              contexts(first: 100, after: $endCursor) {
                totalCount
                pageInfo { hasNextPage endCursor }
                nodes {
                  ... on CheckRun { id name status conclusion completedAt checkSuite { app { databaseId } } isRequired(pullRequestId: $id) }
                  ... on StatusContext { id context state createdAt isRequired(pullRequestId: $id) }
                }
              }
            }
          }
        }
      }
    }
  }
}`

type PRCheck struct {
	StatusCheck
	IsRequired             bool
	ID                     string
	CheckSuite             struct{ App struct{ DatabaseID int64 } }
	CompletedAt, CreatedAt string
}

func CheckStatuses(checks []PRCheck) []StatusCheck {
	statuses := make([]StatusCheck, 0, len(checks))
	for _, check := range checks {
		statuses = append(statuses, check.StatusCheck)
	}
	return statuses
}

type prCheckRollupContexts struct {
	TotalCount *int
	PageInfo   struct {
		HasNextPage *bool
		EndCursor   string
	}
	Nodes []PRCheck
}

func ReadPRCheckRollup(ctx context.Context, gh ReviewCommand, pr CheckPullRequest) ([]PRCheck, error) {
	if pr.ID == "" {
		return nil, fmt.Errorf("pull request ID was missing")
	}
	var checks []PRCheck
	var cursor string
	seenCursors := make(map[string]bool)
	seenChecks := make(map[string]bool)
	var total *int
	for range maxCheckPages {
		args := []string{"api", "graphql", "-f", "id=" + pr.ID, "-f", "query=" + PRCheckRollupQuery}
		if cursor != "" {
			args = append(args, "-f", "endCursor="+cursor)
		}
		raw, err := gh(ctx, args...)
		if err != nil {
			return nil, fmt.Errorf("read pull request check rollup: %w", err)
		}
		var response struct {
			Errors []json.RawMessage
			Data   struct {
				Node struct {
					CheckPullRequest
					Commits struct {
						Nodes []struct {
							Commit struct {
								OID               string
								StatusCheckRollup *struct {
									Contexts prCheckRollupContexts
								}
							}
						}
					}
				}
			}
		}
		if err := json.Unmarshal([]byte(raw), &response); err != nil {
			return nil, fmt.Errorf("decode pull request check rollup: %w", err)
		}
		if len(response.Errors) != 0 {
			return nil, fmt.Errorf("GitHub returned partial pull request check data")
		}
		page := response.Data.Node
		if err := pr.matches(page.CheckPullRequest); err != nil {
			return nil, err
		}
		if len(page.Commits.Nodes) != 1 || page.Commits.Nodes[0].Commit.OID != pr.HeadRefOID {
			return nil, fmt.Errorf("check rollup did not match the current pull request head")
		}
		rollup := page.Commits.Nodes[0].Commit.StatusCheckRollup
		if rollup == nil && cursor == "" {
			return nil, nil
		}
		if rollup == nil || rollup.Contexts.PageInfo.HasNextPage == nil || rollup.Contexts.Nodes == nil {
			return nil, fmt.Errorf("check rollup pagination metadata was missing")
		}
		if cursor == "" {
			total = rollup.Contexts.TotalCount
		}
		for _, check := range rollup.Contexts.Nodes {
			if check.ID != "" {
				if seenChecks[check.ID] {
					return nil, fmt.Errorf("pull request check inventory repeated a check")
				}
				seenChecks[check.ID] = true
			}
		}
		checks = append(checks, rollup.Contexts.Nodes...)
		if total != nil && (rollup.Contexts.TotalCount == nil || *total != *rollup.Contexts.TotalCount || *total < len(checks)) {
			return nil, fmt.Errorf("pull request check count changed during pagination")
		}
		info := rollup.Contexts.PageInfo
		if !*info.HasNextPage {
			if total != nil && *total != len(checks) {
				return nil, fmt.Errorf("incomplete pull request check inventory")
			}
			return checks, nil
		}
		if info.EndCursor == "" {
			return nil, fmt.Errorf("check rollup pagination cursor was missing")
		}
		if seenCursors[info.EndCursor] {
			return nil, fmt.Errorf("check rollup pagination cursor repeated")
		}
		cursor = info.EndCursor
		seenCursors[cursor] = true
	}
	return nil, fmt.Errorf("pull request check rollup exceeded pagination limit")
}

type CheckInventoryMode int

const (
	UsePaginatedRollup CheckInventoryMode = iota
	CheckCommitInventory
	// CheckDeliveryInventory requires configured CI evidence in the absence of
	// required branch contexts, even when the paginated rollup has checks.
	CheckDeliveryInventory
)

// ReconcilePRChecks runs only when a rollup appears incomplete. Every positive
// result accounts for known contexts and fresh branch requirements. The REST
// inventory is accepted as a whole, never used to fill individual green rows.
func ReconcilePRChecks(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest, observed []string, inventory CheckInventoryMode) ([]PRCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, checkEvidenceTimeout)
	defer cancel()
	rollup, err := ReadPRCheckRollup(ctx, gh, pr)
	if err != nil {
		return nil, err
	}
	return ReconcileCheckRollup(ctx, gh, repo, pr, rollup, observed, inventory)
}

// ReconcileCheckRollup reuses a paginated rollup already loaded by a gate.
func ReconcileCheckRollup(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest, rollup []PRCheck, observed []string, inventory CheckInventoryMode) ([]PRCheck, error) {
	ctx, cancel := context.WithTimeout(ctx, checkEvidenceTimeout)
	defer cancel()

	visible, requiredVisible := make(map[string]bool), make(map[requiredCheckSource]bool)
	statusContexts := make(map[string]string)
	for _, check := range rollup {
		if check.isReview() {
			continue
		}
		name := check.checkName()
		if passed, _ := CIStatus([]StatusCheck{check.StatusCheck}); !passed || name == "" {
			return nil, fmt.Errorf("pull request check %q has not passed", name)
		}
		if visible[name] {
			return nil, fmt.Errorf("ambiguous pull request check %q", name)
		}
		visible[name] = true
		if check.Context != "" {
			statusContexts[check.Context] = check.State
		}
		if check.IsRequired {
			requiredVisible[requiredCheckSource{Context: name}] = true
			if appID := check.CheckSuite.App.DatabaseID; appID > 0 {
				requiredVisible[requiredCheckSource{Context: name, AppID: appID}] = true
			}
		}
	}
	required, err := requiredCheckSources(ctx, gh, repo, pr.BaseRefName)
	if err != nil {
		return nil, err
	}
	var runs []commitCheckRun
	var workflowSuites map[int64]bool
	if inventory == CheckDeliveryInventory && len(required) == 0 {
		runs, err = readCommitCheckRuns(ctx, gh, repo, pr.HeadRefOID)
		if err != nil {
			return nil, err
		}
		if len(runs) > 0 || len(visible) > 0 {
			workflowSuites, err = readCIWorkflowSuites(ctx, gh, repo, pr)
			if err != nil {
				return nil, err
			}
			if workflowSuites != nil && !slices.ContainsFunc(runs, func(run commitCheckRun) bool {
				return run.Name != ReviewCheckName && run.Status == "completed" && run.Conclusion == "success" &&
					workflowSuites[run.CheckSuite.ID] && run.linkedThroughWorkflow(repo, pr, workflowSuites)
			}) {
				return nil, fmt.Errorf("no successful pull request check belongs to the CI workflow")
			}
		}
	}
	if len(visible) > 0 &&
		!slices.ContainsFunc(observed, func(name string) bool { return !visible[name] }) &&
		!slices.ContainsFunc(required, func(check requiredCheckSource) bool {
			check.AppID = max(0, check.AppID)
			return !requiredVisible[check]
		}) {
		if inventory == UsePaginatedRollup {
			if len(statusContexts) > 0 {
				if err := verifyCommitStatuses(ctx, gh, repo, pr.HeadRefOID, statusContexts); err != nil {
					return nil, err
				}
			}
			return rollup, nil
		}
		// A check with the same name can be a different run.
		if runs == nil {
			runs, err = readCommitCheckRuns(ctx, gh, repo, pr.HeadRefOID)
			if err != nil {
				return nil, err
			}
		}
		unmatched := make(map[string]PRCheck, len(rollup))
		for _, check := range rollup {
			if !check.isReview() && check.Context == "" {
				unmatched[check.ID] = check
			}
		}
		mismatch := false
		for _, run := range runs {
			if run.Name == ReviewCheckName {
				continue
			}
			if !run.matches(unmatched[run.NodeID]) || !run.passed() {
				mismatch = true
				break
			}
			delete(unmatched, run.NodeID)
		}
		if !mismatch && len(unmatched) == 0 {
			if len(statusContexts) == 0 {
				hasStatuses, err := commitHasStatuses(ctx, gh, repo, pr.HeadRefOID)
				if err != nil {
					return nil, err
				}
				if hasStatuses {
					return nil, fmt.Errorf("pull request rollup omitted commit statuses")
				}
			} else if err := verifyCommitStatuses(ctx, gh, repo, pr.HeadRefOID, statusContexts); err != nil {
				return nil, err
			}
			if len(workflowSuites) > 0 {
				if err := recheckPRCheckHead(ctx, gh, repo, pr); err != nil {
					return nil, err
				}
			}
			return rollup, nil
		}
	}

	for _, check := range required {
		// Name-only policy cannot override GitHub's PR-scoped required flag.
		if check.AppID <= 0 && visible[check.Context] && !requiredVisible[requiredCheckSource{Context: check.Context}] {
			return nil, fmt.Errorf("pull request check %q is optional; required check source is unknown", check.Context)
		}
	}
	if runs == nil {
		runs, err = readCommitCheckRuns(ctx, gh, repo, pr.HeadRefOID)
		if err != nil {
			return nil, err
		}
	}
	if inventory == CheckDeliveryInventory {
		if workflowSuites == nil {
			workflowSuites = make(map[int64]bool)
		}
		for _, run := range runs {
			id := run.CheckSuite.ID
			if run.Name == ReviewCheckName || !run.passed() || len(run.PullRequests) != 0 || id <= 0 || workflowSuites[id] {
				continue
			}
			// Only this suite can establish missing linkage for this check.
			endpoint := "repos/" + repo + "/actions/runs?check_suite_id=" + strconv.FormatInt(id, 10) + "&"
			if err := addLinkedWorkflowSuites(ctx, gh, repo, pr, endpoint, id, workflowSuites); err != nil {
				return nil, err
			}
		}
	}
	checks, err := linkedPassingCheckRuns(runs, repo, pr, workflowSuites)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]commitCheckRun, len(checks))
	for _, check := range checks {
		byName[check.Name] = check
	}
	for _, check := range required {
		appID := byName[check.Context].App.ID
		if appID == 0 || (check.AppID > 0 && check.AppID != appID) {
			return nil, fmt.Errorf("required check %q is missing or from a different GitHub App", check.Context)
		}
	}
	for _, check := range rollup {
		if check.isReview() {
			continue
		}
		name := check.checkName()
		if !byName[name].matches(check) {
			return nil, fmt.Errorf("pull request check %q does not match commit evidence", name)
		}
	}
	for _, name := range observed {
		if byName[name].ID == 0 {
			return nil, fmt.Errorf("observed check %q is missing from commit evidence", name)
		}
	}
	// Legacy statuses carry no PR relationship. They cannot provide alternate
	// proof, and an inventory containing them cannot prove complete coverage.
	hasStatuses, err := commitHasStatuses(ctx, gh, repo, pr.HeadRefOID)
	if err != nil {
		return nil, err
	}
	if hasStatuses {
		return nil, fmt.Errorf("cannot establish complete pull request check coverage from commit statuses")
	}
	if err := recheckPRCheckHead(ctx, gh, repo, pr); err != nil {
		return nil, err
	}
	result := make([]PRCheck, 0, len(checks))
	for _, check := range checks {
		result = append(result, PRCheck{
			StatusCheck: StatusCheck{Name: check.Name, Conclusion: strings.ToUpper(check.Conclusion), Status: "COMPLETED"},
			CompletedAt: check.CompletedAt,
			IsRequired:  slices.ContainsFunc(required, func(rule requiredCheckSource) bool { return rule.Context == check.Name }),
		})
	}
	return result, nil
}

func recheckPRCheckHead(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest) error {
	raw, err := gh(ctx, "pr", "view", strconv.Itoa(pr.Number), "--repo", repo, "--json", "state,headRefOid,baseRefName,headRefName")
	if err != nil {
		return err
	}
	var current CheckPullRequest
	if err := json.Unmarshal([]byte(raw), &current); err != nil {
		return fmt.Errorf("decode pull request after commit check verification: %w", err)
	}
	return pr.matches(current)
}

func resolveCIWorkflow(ctx context.Context, gh ReviewCommand, repo string) (int64, error) {
	raw, err := gh(ctx, "api", "repos/"+repo+"/actions/workflows?per_page=100")
	if err != nil {
		return 0, fmt.Errorf("read repository workflows: %w", err)
	}
	var result struct {
		TotalCount *int `json:"total_count"`
		Workflows  []struct {
			ID                int64
			Name, Path, State string
		}
	}
	if json.Unmarshal([]byte(raw), &result) != nil || result.TotalCount == nil ||
		result.Workflows == nil || len(result.Workflows) != *result.TotalCount || len(result.Workflows) > 100 {
		return 0, fmt.Errorf("incomplete repository workflow inventory")
	}
	if len(result.Workflows) == 0 {
		return 0, nil
	}
	// Without required check sources, use the conventional CI file or a
	// workflow explicitly named CI before consulting the repository variable.
	var defaultID int64
	var activeIDs []int64
	for _, workflow := range result.Workflows {
		if workflow.ID <= 0 || workflow.Path == "" || workflow.State == "" {
			return 0, fmt.Errorf("invalid repository workflow")
		}
		if workflow.Path == DefaultCIWorkflowPath {
			if workflow.State != "active" {
				return 0, fmt.Errorf("configured CI workflow is disabled")
			}
			defaultID = workflow.ID
		}
		if workflow.State == "active" && strings.EqualFold(workflow.Name, "CI") {
			activeIDs = append(activeIDs, workflow.ID)
		}
	}
	if defaultID > 0 {
		return defaultID, nil
	}
	if len(activeIDs) == 1 {
		return activeIDs[0], nil
	}
	// For custom names an operator can identify the workflow by its exact path.
	path, err := gh(ctx, "api", "repos/"+repo+"/actions/variables/HARNESS_CI_WORKFLOW_PATH", "--jq", ".value")
	if err != nil {
		return 0, fmt.Errorf("cannot identify CI workflow: %w", err)
	}
	for _, workflow := range result.Workflows {
		if workflow.State == "active" && workflow.Path == strings.TrimSpace(path) {
			return workflow.ID, nil
		}
	}
	return 0, fmt.Errorf("configured custom CI workflow is missing or inactive")
}

// A nil map means no workflows are configured.
func readCIWorkflowSuites(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest) (map[int64]bool, error) {
	id, err := resolveCIWorkflow(ctx, gh, repo)
	if err != nil || id == 0 {
		return nil, err
	}
	suites := make(map[int64]bool)
	endpoint := "repos/" + repo + "/actions/workflows/" + strconv.FormatInt(id, 10) + "/runs?"
	err = addLinkedWorkflowSuites(ctx, gh, repo, pr, endpoint, 0, suites)
	return suites, err
}

func addLinkedWorkflowSuites(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest, endpoint string, suiteID int64, suites map[int64]bool) error {
	endpoint += "head_sha=" + url.QueryEscape(pr.HeadRefOID) + "&per_page=100"
	raw, err := gh(ctx, "api", endpoint)
	if err != nil {
		return fmt.Errorf("read CI workflow runs: %w", err)
	}
	var result struct {
		TotalCount *int `json:"total_count"`
		Runs       []struct {
			HeadSHA            string `json:"head_sha"`
			HeadBranch         string `json:"head_branch"`
			CheckSuiteID       int64  `json:"check_suite_id"`
			Status, Conclusion string
			Event              string
			HeadRepository     struct {
				FullName string `json:"full_name"`
			} `json:"head_repository"`
			PullRequests []checkRunPullRequest `json:"pull_requests"`
		} `json:"workflow_runs"`
	}
	if json.Unmarshal([]byte(raw), &result) != nil || result.TotalCount == nil ||
		result.Runs == nil || len(result.Runs) != *result.TotalCount || len(result.Runs) > 100 {
		return fmt.Errorf("incomplete CI workflow run inventory")
	}
	for _, run := range result.Runs {
		// Push and dispatch runs can omit pull_requests. A same-repository PR
		// can still be linked by its exact head branch and commit.
		linked := checkRunLinkedTo(run.PullRequests, repo, pr) ||
			(len(run.PullRequests) == 0 && (run.Event == "push" || run.Event == "workflow_dispatch") &&
				pr.IsCrossRepository != nil && !*pr.IsCrossRepository && run.HeadBranch == pr.HeadRefName &&
				strings.EqualFold(run.HeadRepository.FullName, repo))
		if !linked || (suiteID != 0 && run.CheckSuiteID != suiteID) {
			continue
		}
		if run.HeadSHA != pr.HeadRefOID || run.CheckSuiteID <= 0 || run.Status != "completed" || run.Conclusion != "success" {
			return fmt.Errorf("CI workflow run has not passed on the current pull request head")
		}
		suites[run.CheckSuiteID] = true
	}
	return nil
}

type requiredCheckSource struct {
	Context string
	AppID   int64 `json:"app_id"`
}

// RequiredCheckNames reads the same branch policy used to reconcile PR checks.
func RequiredCheckNames(ctx context.Context, gh ReviewCommand, repo, branch string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, checkEvidenceTimeout)
	defer cancel()
	sources, err := requiredCheckSources(ctx, gh, repo, branch)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, source := range sources {
		names = append(names, source.Context)
	}
	return names, nil
}

func requiredCheckSources(ctx context.Context, gh ReviewCommand, repo, branch string) ([]requiredCheckSource, error) {
	branchEndpoint := "repos/" + repo + "/branches/" + url.PathEscape(branch)
	raw, err := gh(ctx, "api", branchEndpoint+"/protection/required_status_checks")
	var required []requiredCheckSource
	if err != nil {
		detail := strings.ToLower(err.Error())
		if !strings.Contains(detail, "branch not protected") && !strings.Contains(detail, "required status checks not enabled") && !strings.Contains(detail, "required status checks are not enabled") {
			if !strings.Contains(detail, "http 404") {
				return nil, fmt.Errorf("load branch protection check sources: %w", err)
			}
			// A generic 404 can mean checks are disabled or protection is hidden.
			protected, branchErr := gh(ctx, "api", branchEndpoint, "--jq", ".protected")
			if branchErr != nil {
				return nil, fmt.Errorf("verify branch protection: %w", branchErr)
			}
			switch strings.TrimSpace(protected) {
			case "false":
			case "true":
				hasChecks, protectionErr := gh(ctx, "api", branchEndpoint+"/protection", "--jq", `has("required_status_checks") and (.required_status_checks != null)`)
				if protectionErr != nil {
					return nil, fmt.Errorf("verify required status check protection: %w", protectionErr)
				}
				if strings.TrimSpace(hasChecks) != "false" {
					return nil, fmt.Errorf("load branch protection check sources: %w", err)
				}
			default:
				return nil, fmt.Errorf("load branch protection check sources: %w", err)
			}
		}
	} else {
		var protection struct {
			Contexts []string
			Checks   []requiredCheckSource
		}
		if json.Unmarshal([]byte(raw), &protection) != nil || (protection.Contexts == nil && protection.Checks == nil) {
			return nil, fmt.Errorf("invalid branch protection check configuration")
		}
		required = protection.Checks
		for _, name := range protection.Contexts {
			if !slices.ContainsFunc(required, func(check requiredCheckSource) bool { return check.Context == name }) {
				required = append(required, requiredCheckSource{Context: name})
			}
		}
	}
	// Use a size limit for this exceptional path. A full page gives no proof
	// that the remaining rules were read, so defer to the next PR rollup.
	raw, err = gh(ctx, "api", "repos/"+repo+"/rules/branches/"+url.PathEscape(branch)+"?per_page=100")
	if err != nil {
		return nil, err
	}
	var rules []branchRule
	if json.Unmarshal([]byte(raw), &rules) != nil || rules == nil || len(rules) >= 100 {
		return nil, fmt.Errorf("incomplete active branch rules")
	}
	for _, rule := range rules {
		if rule.Type != "required_status_checks" {
			continue
		}
		if len(rule.Parameters.Checks) == 0 {
			return nil, fmt.Errorf("invalid active required check rule")
		}
		for _, check := range rule.Parameters.Checks {
			required = append(required, requiredCheckSource{Context: check.Context, AppID: check.IntegrationID})
		}
	}
	for _, check := range required {
		if strings.TrimSpace(check.Context) == "" || check.AppID < -1 {
			return nil, fmt.Errorf("invalid required check source")
		}
	}
	return slices.DeleteFunc(required, func(check requiredCheckSource) bool { return check.Context == ReviewCheckName }), nil
}

type commitCheckRun struct {
	ID                       int64
	NodeID                   string `json:"node_id"`
	Name, Status, Conclusion string
	HeadSHA                  string `json:"head_sha"`
	CompletedAt              string `json:"completed_at"`
	App                      struct{ ID int64 }
	CheckSuite               struct{ ID int64 }    `json:"check_suite"`
	PullRequests             []checkRunPullRequest `json:"pull_requests"`
}

type checkRunPullRequest struct {
	URL    string
	Number int
	Head   struct{ SHA string }
}

func (run commitCheckRun) matches(check PRCheck) bool {
	return run.NodeID != "" && run.NodeID == check.ID && run.Name == check.Name && check.Context == "" &&
		(check.CheckSuite.App.DatabaseID == 0 || run.App.ID == check.CheckSuite.App.DatabaseID)
}

func (run commitCheckRun) passed() bool {
	return run.Status == "completed" && (run.Conclusion == "success" || run.Conclusion == "neutral" || run.Conclusion == "skipped")
}

// CommitChecksForDispatch distinguishes running checks from completed runs
// linked to the PR when its paginated rollup is empty.
func CommitChecksForDispatch(ctx context.Context, gh ReviewCommand, repo string, pr CheckPullRequest) (present, pending bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, checkEvidenceTimeout)
	defer cancel()
	if pr.Number <= 0 {
		return false, false, fmt.Errorf("pull request number was missing")
	}
	runs, err := readCommitCheckRuns(ctx, gh, repo, pr.HeadRefOID)
	if err != nil {
		return false, false, err
	}
	for _, run := range runs {
		if run.Name == ReviewCheckName || !run.linkedTo(repo, pr) {
			continue
		}
		present = true
		if run.Status != "completed" {
			return true, true, nil
		}
	}
	if present {
		return true, false, nil
	}
	present, err = commitHasStatuses(ctx, gh, repo, pr.HeadRefOID)
	// Status contexts lack the PR linkage needed by the alternate check gate.
	return present, present, err
}

func verifyCommitStatuses(ctx context.Context, gh ReviewCommand, repo, head string, rollup map[string]string) error {
	statuses, err := readCommitStatuses(ctx, gh, repo, head)
	if err != nil {
		return err
	}
	delete(statuses, ReviewCheckName)
	for name, state := range statuses {
		if !strings.EqualFold(state, "success") || !strings.EqualFold(state, rollup[name]) {
			return fmt.Errorf("pull request status %q does not match current commit evidence", name)
		}
	}
	if len(statuses) != len(rollup) {
		return fmt.Errorf("pull request rollup contains statuses missing from the current commit")
	}
	return nil
}

func readCommitStatuses(ctx context.Context, gh ReviewCommand, repo, head string) (map[string]string, error) {
	endpoint := "repos/" + repo + "/commits/" + url.PathEscape(head) + "/status?per_page=100&page="
	statuses := make(map[string]string)
	total := -1
	for page := 1; page <= maxCheckPages; page++ {
		raw, err := gh(ctx, "api", endpoint+strconv.Itoa(page))
		if err != nil {
			return nil, err
		}
		var result struct {
			SHA        string
			TotalCount *int `json:"total_count"`
			Statuses   []StatusCheck
		}
		if json.Unmarshal([]byte(raw), &result) != nil || result.SHA != head || result.TotalCount == nil ||
			*result.TotalCount < 0 || *result.TotalCount >= maxCheckPages*100 || result.Statuses == nil {
			return nil, fmt.Errorf("invalid commit status inventory")
		}
		if page == 1 {
			total = *result.TotalCount
		}
		if *result.TotalCount != total || len(result.Statuses) != min(100, total-len(statuses)) {
			return nil, fmt.Errorf("incomplete commit status inventory")
		}
		for _, status := range result.Statuses {
			if status.Context == "" || status.State == "" || statuses[status.Context] != "" {
				return nil, fmt.Errorf("ambiguous commit status inventory")
			}
			statuses[status.Context] = status.State
		}
		if len(statuses) == total {
			return statuses, nil
		}
	}
	return nil, fmt.Errorf("commit statuses exceeded pagination limit")
}

func commitHasStatuses(ctx context.Context, gh ReviewCommand, repo, head string) (bool, error) {
	raw, err := gh(ctx, "api", "repos/"+repo+"/commits/"+url.PathEscape(head)+"/status?per_page=1")
	if err != nil {
		return false, err
	}
	var status struct {
		SHA        string
		TotalCount *int `json:"total_count"`
		Statuses   []json.RawMessage
	}
	if json.Unmarshal([]byte(raw), &status) != nil || status.SHA != head ||
		status.TotalCount == nil || *status.TotalCount < 0 || status.Statuses == nil ||
		len(status.Statuses) != min(1, *status.TotalCount) {
		return false, fmt.Errorf("invalid commit status inventory")
	}
	return *status.TotalCount > 0, nil
}

func readCommitCheckRuns(ctx context.Context, gh ReviewCommand, repo, head string) ([]commitCheckRun, error) {
	endpoint := "repos/" + repo + "/commits/" + url.PathEscape(head) + "/check-runs?per_page=100"
	ids := make(map[int64]bool)
	nodeIDs := make(map[string]bool)
	checks := make([]commitCheckRun, 0)
	total := -1
	for page := 1; page <= maxCheckPages; page++ {
		raw, err := gh(ctx, "api", endpoint+"&page="+strconv.Itoa(page))
		if err != nil {
			return nil, err
		}
		var result struct {
			TotalCount *int             `json:"total_count"`
			CheckRuns  []commitCheckRun `json:"check_runs"`
		}
		if json.Unmarshal([]byte(raw), &result) != nil || result.TotalCount == nil ||
			*result.TotalCount < 0 || *result.TotalCount >= maxCheckPages*100 || result.CheckRuns == nil {
			return nil, fmt.Errorf("invalid commit check run inventory")
		}
		if page == 1 {
			total = *result.TotalCount
		}
		if *result.TotalCount != total || len(result.CheckRuns) != min(100, total-len(ids)) {
			return nil, fmt.Errorf("incomplete commit check run inventory")
		}
		for _, check := range result.CheckRuns {
			if check.ID <= 0 || ids[check.ID] || nodeIDs[check.NodeID] || check.HeadSHA != head || strings.TrimSpace(check.Name) == "" {
				return nil, fmt.Errorf("ambiguous commit check run inventory")
			}
			ids[check.ID] = true
			if check.NodeID != "" {
				nodeIDs[check.NodeID] = true
			}
		}
		checks = append(checks, result.CheckRuns...)
		if len(ids) == total {
			return checks, nil
		}
	}
	return nil, fmt.Errorf("commit check runs exceeded pagination limit")
}

func linkedPassingCheckRuns(runs []commitCheckRun, repo string, pr CheckPullRequest, workflowSuites map[int64]bool) ([]commitCheckRun, error) {
	if pr.Number <= 0 {
		return nil, fmt.Errorf("pull request number was missing")
	}
	names := make(map[string]bool)
	checks := make([]commitCheckRun, 0, len(runs))
	for _, check := range runs {
		if check.Name == ReviewCheckName {
			continue
		}
		if !check.passed() {
			return nil, fmt.Errorf("commit check %q has not passed", check.Name)
		}
		if check.App.ID <= 0 || !check.linkedThroughWorkflow(repo, pr, workflowSuites) {
			return nil, fmt.Errorf("cannot establish app and pull request linkage for check %q", check.Name)
		}
		if names[check.Name] {
			return nil, fmt.Errorf("ambiguous commit check evidence for duplicate check name %q", check.Name)
		}
		names[check.Name] = true
		checks = append(checks, check)
	}
	return checks, nil
}

func (run commitCheckRun) linkedTo(repo string, pr CheckPullRequest) bool {
	return checkRunLinkedTo(run.PullRequests, repo, pr)
}

func (run commitCheckRun) linkedThroughWorkflow(repo string, pr CheckPullRequest, workflowSuites map[int64]bool) bool {
	return run.linkedTo(repo, pr) || (len(run.PullRequests) == 0 && workflowSuites[run.CheckSuite.ID])
}

func checkRunLinkedTo(links []checkRunPullRequest, repo string, pr CheckPullRequest) bool {
	target := "https://api.github.com/repos/" + repo + "/pulls/" + strconv.Itoa(pr.Number)
	return slices.ContainsFunc(links, func(link checkRunPullRequest) bool {
		return link.Number == pr.Number && strings.EqualFold(link.URL, target) && link.Head.SHA == pr.HeadRefOID
	})
}
