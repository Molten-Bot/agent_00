package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestIssueClaimSetupVisibleBeforeWorkerAdmission(t *testing.T) {
	t.Parallel()
	s, github := recoveryServer(t)
	handler := s.Handler()
	updates, unsubscribe := s.Broker.Subscribe()
	defer unsubscribe()
	var requestID string
	assertTask := func(status, executionState string) {
		t.Helper()
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var snapshot Snapshot
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil || len(snapshot.Tasks) != 1 {
			t.Fatalf("task snapshot = %s, decode error = %v", response.Body.String(), err)
		}
		task := snapshot.Tasks[0]
		if status == "admitting" && (len(task.IssueAttempts) != 1 || task.IssueAttempts[0].Status != "admitting") {
			t.Fatalf("claim setup attempt = %+v, want admitting", task.IssueAttempts)
		}
		if requestID == "" {
			requestID = task.RequestID
		}
		if task.RequestID != requestID || task.Status != status || task.ExecutionState != executionState {
			t.Fatalf("task = %+v, want %s in state %s", task, status, executionState)
		}
	}
	checks := 0
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, "/git/matching-refs/tags/") || strings.Contains(args, "createLinkedBranch") ||
			strings.Contains(args, "--method POST repos/acme/repo/issues/17/labels") {
			if checks == 0 {
				select {
				case <-updates:
				default:
					t.Fatal("claim setup did not notify task subscribers")
				}
			}
			checks++
			assertTask("admitting", "admitting")
		}
		return github.Run(ctx, cmd)
	})
	s.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
		record := latestRecoveryRecord(t, s)
		if err := s.IssueClaims.BeginExecution(record); err != nil {
			return "", err
		}
		s.Broker.RecordTaskRunConfig(record.RequestID, body)
		s.Broker.IngestLog("task status=queued reason=worker_capacity request_id=" + record.RequestID)
		assertTask("pending", "queued")
		return record.RequestID, nil
	}
	reconcileOrAdmitTestIssue(t.Context(), s)
	if checks != 3 || latestRecoveryRecord(t, s).Phase != "submitted" {
		t.Fatal("fixture did not reach ownership lookup, branch reservation, labeling, and submission")
	}
	assertTask("pending", "queued")
}

func TestIssueClaimSetupVisibleAfterRecoveryLookupFailure(t *testing.T) {
	t.Parallel()
	s, github := recoveryServer(t)
	ctx := t.Context()
	run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, github.issue, config.GitHubIssueLinkReference)
	run.Workflow = &config.WorkflowRunConfig{ID: config.DefaultExecutionWorkflowID}
	claim := &config.GitHubIssueClaim{ID: newIssueClaimID(), Branch: "agent00-issue-17", BaseBranch: "main",
		ExclusionLabel: localruntime.DefaultGitHubIssueExclusionLabel, Attempt: 1}
	run.GitHubIssue.Claim = claim
	// Resume from the journal state left by a restart between ownership and branch reservation.
	record := localruntime.IssueClaimRecord{Version: 2, ID: claim.ID, InstanceID: s.instanceID(),
		Phase: "reserving", State: "reserving", Run: run, IssueNodeID: "I17", ReservationSHA: "base", RemoteRecorded: true}
	if err := s.publishIssueAttempt(ctx, run.GitHubIssue, record.ReservationSHA, record.InstanceID); err != nil {
		t.Fatal(err)
	}
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}

	handler := s.Handler()
	taskStatus := func() Task {
		t.Helper()
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var snapshot Snapshot
		if err := json.Unmarshal(res.Body.Bytes(), &snapshot); res.Code != http.StatusOK || err != nil || len(snapshot.Tasks) != 1 {
			t.Fatalf("status HTTP %d = %s, decode error = %v", res.Code, res.Body, err)
		}
		return snapshot.Tasks[0]
	}
	lookupErr := errors.New("temporary ownership lookup failure")
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), "/git/matching-refs/tags/") {
			task := taskStatus()
			if task.Status != "admitting" || task.ExecutionState != "admitting" || task.IssueState != "reserving" ||
				len(task.IssueAttempts) != 1 || task.IssueAttempts[0].Status != "admitting" {
				t.Errorf("interrupted reservation during first ownership lookup = %+v", task)
			}
			return execx.Result{}, lookupErr
		}
		return github.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(ctx); !errors.Is(err, lookupErr) {
		t.Fatalf("recovery error = %v, want %v", err, lookupErr)
	}
	deferred := latestRecoveryRecord(t, s)
	if deferred.State != "retry_wait" || deferred.Incident != "" || !deferred.NextAttemptAt.After(time.Now()) {
		t.Fatalf("expected deferred reservation without an admission incident: %+v", deferred)
	}

	expireIssueRetry(t, s, record.ID)
	waiting := taskStatus()
	if waiting.Status != "queued" || waiting.IssueState != "retry_wait" || waiting.RetryAt == "" {
		t.Fatalf("due retry before setup = %+v", waiting)
	}
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, "/git/matching-refs/tags/") || strings.Contains(args, "createLinkedBranch") {
			task := taskStatus()
			if task.TaskID != waiting.TaskID || task.RequestID != waiting.RequestID || task.Status != "admitting" ||
				task.ExecutionState != "admitting" || task.IssueState != "reserving" || task.Error != "" || task.RetryAt != "" ||
				len(task.IssueAttempts) != 1 || task.IssueAttempts[0].Status != "admitting" {
				t.Errorf("active reservation retry = %+v", task)
			}
		}
		return github.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if !github.branch || len(github.submissions) != 1 || latestRecoveryRecord(t, s).ID != record.ID {
		t.Fatal("expected the original claim to reserve its branch and submit once")
	}
}

func TestDraftContinuationPrefersActiveRunOverFailedWatcher(t *testing.T) {
	t.Parallel()
	const repo = "acme/repo"
	const prURL = "https://github.com/acme/repo/pull/42"
	now := time.Now().UTC()
	continuation := workflow.Run{
		ID: "issue-run", Status: "awaiting_review", Reason: "Waiting for draft verification",
		Workflow: workflow.Definition{Name: "Deliver issue"},
		Item:     workflow.Item{Repository: repo, Kind: "issue", Number: 17},
		PRURL:    prURL, UpdatedAt: now,
	}
	continuation.Workflow.Merge.Enabled = true
	watcher := workflow.Run{
		ID: "watcher", Status: "failed", Reason: "Review worker failed",
		Workflow: workflow.Definition{Name: "Review pull request"},
		Item:     workflow.Item{Repository: repo, Kind: "pr", Number: 42},
		PRURL:    prURL, UpdatedAt: now.Add(time.Minute), GitHubRetryAt: now.Add(2 * time.Minute),
	}
	pendingReview := continuation
	pendingReview.Status = "failed"
	pendingReview.Outcome = &workflow.Outcome{Status: workflow.OutcomeReviewPending}
	for _, tt := range []struct {
		name string
		runs []workflow.Run
		want workflow.Run
	}{
		{"newer watcher", []workflow.Run{continuation, watcher}, continuation},
		{"watcher listed first", []workflow.Run{watcher, continuation}, continuation},
		{"failed activation with pending review", []workflow.Run{pendingReview, watcher}, pendingReview},
		{"watcher only", []workflow.Run{watcher}, watcher},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			engine := &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "workflow-state.json")}
			saveDraftWorkflowRuns(t, engine, tt.runs)
			var status issueDraftStatus
			runs, err := engine.Runs()
			status.describeDraftContinuation(runs, err, localruntime.IssueClaimRecord{}, repo, prURL, 17)
			if status.Workflow != tt.want.Workflow.Name || status.WorkflowState != tt.want.Status ||
				status.Reason != tt.want.Reason || status.MergeEnabled == nil || *status.MergeEnabled != tt.want.Workflow.Merge.Enabled ||
				!status.RetryAt.Equal(tt.want.GitHubRetryAt) {
				t.Errorf("draft status = %+v, want continuation from %s", status, tt.want.ID)
			}
		})
	}
}

func TestDraftInspectionDuringGitHubCooldown(t *testing.T) {
	t.Parallel()
	const repo, branch = "acme/repo", "agent00-issue-17"
	const prURL = "https://github.com/acme/repo/pull/42"
	for _, tt := range []struct {
		name         string
		freshDraft   bool
		saveClaim    bool
		saveReceipt  bool
		pendingRetry bool
		legacy       bool
	}{
		{name: "claim and workflow", saveClaim: true, saveReceipt: true},
		{name: "claim alone", saveClaim: true},
		{name: "workflow alone", saveReceipt: true},
		{name: "pending retry with recorded claim", saveClaim: true, pendingRetry: true},
		{name: "pending retry without recorded claim", pendingRetry: true},
		{name: "legacy retry with recorded claim", saveClaim: true, pendingRetry: true, legacy: true},
		{name: "live draft with pending retry", freshDraft: true, saveClaim: true, pendingRetry: true},
		{name: "live draft before claim lookup is rate limited", freshDraft: true, saveClaim: true, saveReceipt: true},
		{name: "no evidence"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, github := recoveryServer(t)
			now := time.Now().UTC().Truncate(time.Second)
			cooldown := &githubutil.Cooldown{Now: func() time.Time { return now }}
			s.GitHubCooldown = cooldown
			rateLimit := func() error {
				return cooldown.ClassifyFailure(http.StatusTooManyRequests, http.Header{"Retry-After": {"600"}}, "", errors.New("rate limited"))
			}

			run := issueRunConfig(GitHubRepo{FullName: repo, DefaultBranch: "main"}, github.issue, config.GitHubIssueLinkReference)
			claimID := newIssueClaimID()
			run.GitHubIssue.Claim = &config.GitHubIssueClaim{ID: claimID, Branch: branch, BaseBranch: "main", Attempt: 2}
			record := localruntime.IssueClaimRecord{Version: 2, RemoteRecorded: true, ID: claimID, InstanceID: s.instanceID(), Run: run, PRURL: prURL,
				RequestID: "issue-task", Phase: "submitted", State: "verifying"}
			if tt.legacy {
				record.Version, record.RemoteRecorded = 0, false
			}
			if tt.saveClaim {
				if err := s.IssueClaims.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			if tt.pendingRetry {
				retry := record
				retry.ID = newIssueClaimID()
				retry.RemoteRecorded = false
				retry.BranchReserved = true
				retry.Phase, retry.State = "blocked", "retry_wait"
				retry.Incident = "admission"
				retry.NextAttemptAt = now.Add(10 * time.Minute)
				retryIssue, retryClaim := *run.GitHubIssue, *run.GitHubIssue.Claim
				retryClaim.ID, retryClaim.Attempt = retry.ID, 3
				retryIssue.Claim = &retryClaim
				retry.Run.GitHubIssue = &retryIssue
				if err := s.IssueClaims.Save(retry); err != nil {
					t.Fatal(err)
				}
			}
			const reason = "Waiting for draft verification"
			if tt.saveReceipt {
				saved := workflow.Run{ID: "delivery", Status: "awaiting_review", Reason: reason, PRURL: prURL,
					Item: workflow.Item{Kind: "issue", Repository: repo, Number: 17}}
				saveDraftWorkflowRuns(t, s.Workflows, []workflow.Run{saved})
			}
			if !tt.freshDraft {
				rateLimit()
			}
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				switch {
				case tt.freshDraft && strings.Contains(strings.Join(cmd.Args, " "), "/pulls?"):
					body := strings.Replace(recoveryPR("open", "null", branch, "main"), `"state":"open"`, `"state":"open","draft":true`, 1)
					return execx.Result{Stdout: body}, nil
				case tt.freshDraft && strings.Contains(strings.Join(cmd.Args, " "), "/git/matching-refs/"):
					return execx.Result{}, rateLimit()
				default:
					t.Errorf("unexpected GitHub request during cooldown: %v", cmd.Args)
					return execx.Result{}, errors.New("unexpected GitHub request")
				}
			})

			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/issues/17/draft?repo="+repo, nil))
			if !tt.saveClaim && !tt.saveReceipt && !tt.pendingRetry {
				if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != now.Add(10*time.Minute).Format(http.TimeFormat) {
					t.Fatalf("draft inspection HTTP %d = %s, Retry-After = %q", response.Code, response.Body, response.Header().Get("Retry-After"))
				}
				return
			}
			var status issueDraftStatus
			if err := json.Unmarshal(response.Body.Bytes(), &status); response.Code != http.StatusOK || err != nil {
				t.Fatalf("draft inspection HTTP %d = %s, decode error = %v", response.Code, response.Body, err)
			}
			wantReason := "The retained issue claim is waiting for draft verification."
			if !tt.saveClaim {
				wantReason = "No matching workflow continuation is recorded here."
			}
			if tt.saveReceipt {
				wantReason = reason
			}
			if status.PRNumber != 42 || status.Reason != wantReason || !status.GitHubRetryAt.Equal(now.Add(10*time.Minute)) ||
				!status.RetryAt.IsZero() || (status.Head == "existing-commits") != tt.freshDraft {
				t.Errorf("draft status = %+v", status)
			}
			if tt.saveClaim && (status.Owner != record.InstanceID || status.Attempt != 2 || status.RequestID != record.RequestID || status.ClaimStatus != "verifying") {
				t.Errorf("saved claim missing from draft status = %+v", status)
			}
			if !tt.saveClaim && (status.Owner != "" || status.Attempt != 0 || status.RequestID != "" || status.ClaimStatus != "") {
				t.Errorf("unconfirmed claim attributed ownership: %+v", status)
			}
			if strings.Contains(status.OwnerDetail, "publication for local attempt 3 is unconfirmed") != tt.pendingRetry {
				t.Errorf("pending claim publication detail = %q", status.OwnerDetail)
			}
		})
	}
}

func TestDraftInspectionAttributesOnlyMatchingClaim(t *testing.T) {
	t.Parallel()
	const repo, branch = "acme/repo", "agent00-issue-17"
	const prURL = "https://github.com/acme/repo/pull/42"
	for _, tt := range []struct {
		name, base, linkedPR, detail string
		wantOwner                    bool
	}{
		{"matching claim", "main", prURL, "matching issue claim", true},
		{"other base", "release", "", "different base branch", false},
		{"other pull request", "main", "https://github.com/acme/repo/pull/41", "different pull request", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, github := recoveryServer(t)
			github.prs = strings.Replace(recoveryPR("open", "null", branch, "main"), `"state":"open"`, `"state":"open","draft":true`, 1)
			run := issueRunConfig(GitHubRepo{FullName: repo, DefaultBranch: "main"}, github.issue, config.GitHubIssueLinkReference)
			claim := &config.GitHubIssueClaim{ID: newIssueClaimID(), Branch: branch, BaseBranch: tt.base, Attempt: 2}
			run.GitHubIssue.Claim = claim
			record := localruntime.IssueClaimRecord{
				ID: claim.ID, InstanceID: s.instanceID(), Run: run, PRURL: tt.linkedPR,
				RequestID: "issue-task", State: "verifying",
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			if err := s.publishIssueAttempt(t.Context(), run.GitHubIssue, "base", record.InstanceID); err != nil {
				t.Fatal(err)
			}

			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/issues/17/draft?repo="+repo, nil))
			var status issueDraftStatus
			if err := json.Unmarshal(response.Body.Bytes(), &status); response.Code != http.StatusOK || err != nil {
				t.Fatalf("draft inspection HTTP %d = %s, decode error = %v", response.Code, response.Body, err)
			}
			if status.PRNumber != 42 || !strings.Contains(status.OwnerDetail, tt.detail) {
				t.Errorf("draft identity or owner detail = %+v", status)
			}
			if tt.wantOwner {
				if status.Owner != record.InstanceID || status.Attempt != claim.Attempt || status.RequestID != record.RequestID {
					t.Errorf("matching owner missing from draft status: %+v", status)
				}
			} else if status.Owner != "" || status.Attempt != 0 || status.RequestID != "" || status.ClaimStatus != "" {
				t.Errorf("unrelated claim attributed to draft: %+v", status)
			}
		})
	}
}

func TestDraftContinuationShowsCurrentBlocker(t *testing.T) {
	t.Parallel()
	claim := localruntime.IssueClaimRecord{State: "blocked", Error: "Free disk space before retrying.", RunError: "Previous review timed out."}
	var status issueDraftStatus
	status.describeDraftContinuation(nil, nil, claim, "acme/repo", "https://github.com/acme/repo/pull/42", 17)
	if status.Reason != claim.Error {
		t.Errorf("draft hold = %q, want current blocker %q", status.Reason, claim.Error)
	}
}

func TestDraftContinuationKeepsVerificationWhenOnlyWatcherFailed(t *testing.T) {
	t.Parallel()
	const repo, prURL = "acme/repo", "https://github.com/acme/repo/pull/42"
	now := time.Now()
	claim := localruntime.IssueClaimRecord{ID: "claim", State: "verifying", RequestID: "issue-task"}
	watcher := workflow.Run{
		ID: "watcher", Status: "failed", Reason: "Review worker failed", RequestID: "pr-task",
		Workflow: workflow.Definition{Name: "Review pull request"},
		Item:     workflow.Item{Repository: repo, Kind: "pr", Number: 42},
		PRURL:    prURL, GitHubRetryAt: now.Add(time.Minute),
	}
	var status issueDraftStatus
	status.setClaimState(claim)
	status.describeDraftContinuation([]workflow.Run{watcher}, nil, claim, repo, prURL, 17)
	if status.Reason != "The retained issue claim is waiting for draft verification." ||
		status.WorkflowRequestID != "" || status.WorkflowState != "" || !status.RetryAt.IsZero() {
		t.Errorf("failed watcher hid the claim continuation: %+v", status)
	}
}

func TestDraftContinuationKeepsReasonWithSelectedTask(t *testing.T) {
	t.Parallel()
	const repo, prURL = "acme/repo", "https://github.com/acme/repo/pull/42"
	now := time.Now()
	claimRun := workflow.Run{ID: "issue-event", RequestID: "issue-task", Status: "awaiting_review", UpdatedAt: now.Add(time.Minute),
		Workflow: workflow.Definition{ID: "issue-delivery", Name: "Deliver issue"},
		Item:     workflow.Item{Kind: "issue", Repository: repo, Number: 17}, PRURL: prURL}
	prRun := workflow.Run{ID: "pr-event", RequestID: "pr-task", Status: "waiting", Reason: "Waiting for current-head checks",
		Workflow: workflow.Definition{Name: "Review PR"}, Item: workflow.Item{Kind: "pr", Repository: repo}, PRURL: prURL}
	prRun.Workflow.Merge.Enabled = true
	for _, claim := range []localruntime.IssueClaimRecord{
		{Control: "stopped"},
		{State: "blocked", PRRecoveryBlocker: "Issue repair blocked"},
		{State: "retry_wait", Error: "Issue repair retry", NextAttemptAt: now.Add(time.Hour)},
	} {
		t.Run(stringsx.FirstNonEmpty(claim.Control, claim.State), func(t *testing.T) {
			t.Parallel()
			claim.RequestID = claimRun.RequestID
			claim.Run.Workflow = &config.WorkflowRunConfig{ID: claimRun.Workflow.ID, EventID: claimRun.ID}
			var status issueDraftStatus
			status.setClaimState(claim)
			status.describeDraftContinuation([]workflow.Run{claimRun, prRun}, nil, claim, repo, prURL, 17)
			if status.Workflow != prRun.Workflow.Name || status.WorkflowState != prRun.Status ||
				status.RequestID != claimRun.RequestID || status.WorkflowRequestID != prRun.RequestID ||
				status.MergeEnabled == nil || !*status.MergeEnabled || status.Reason != prRun.Reason || !status.RetryAt.IsZero() {
				t.Errorf("independent PR workflow inherited the claim hold or retry: %+v", status)
			}

			watcher := prRun
			watcher.Status, watcher.UpdatedAt = "failed", now.Add(2*time.Minute)
			status = issueDraftStatus{}
			status.setClaimState(claim)
			status.describeDraftContinuation([]workflow.Run{claimRun, watcher}, nil, claim, repo, prURL, 17)
			if status.Workflow != claimRun.Workflow.Name || status.Reason != draftClaimHold(claim) || !status.RetryAt.Equal(claim.NextAttemptAt) {
				t.Errorf("failed watcher hid the claim hold: %+v", status)
			}
		})
	}
}

func saveDraftWorkflowRuns(t *testing.T, engine *workflow.Engine, runs []workflow.Run) {
	t.Helper()
	journal, err := json.Marshal(map[string]any{
		"version": 2, "observations": map[string]any{}, "baselines": map[string]bool{}, "runs": runs,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine.StatePath, journal, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaimedIssueReviewRecoveryVisibility(t *testing.T) {
	s, github := recoveryServer(t)
	wantStatuses := []string{"running", "running", "queued", "queued", "queued", "running", "merged"}
	var mu sync.Mutex
	var snapshots []Snapshot
	probe := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		var event struct {
			StatePath string
			Record    localruntime.IssueClaimRecord
			Line      string
			Head      string
		}
		if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		step := len(snapshots)
		s.Workflows.StatePath = event.StatePath
		s.Workflows.Store.Path = filepath.Join(filepath.Dir(event.StatePath), "workflows.json")
		record := &event.Record
		record.InstanceID = s.instanceID()
		record.RemoteRecorded, record.BranchReserved = true, true
		record.IssueNodeID = "I17"
		if step == 0 {
			github.branch = true
			if err := s.publishIssueAttempt(r.Context(), record.Run.GitHubIssue, "existing-commits", record.InstanceID); err != nil {
				t.Error(err)
				http.Error(w, err.Error(), 500)
				return
			}
		}
		if record.State == "verifying" {
			record.PublicationReady, record.CheckoutComplete = true, true
			record.PRVerification = "Verify the repaired draft"
			record.StoppedAt = time.Now()
			github.prs = strings.Replace(recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main"),
				`"sha":"existing-commits"`, fmt.Sprintf(`"sha":%q`, event.Head), 1)
			github.prs = strings.Replace(github.prs, `"state":"open"`, `"state":"open","draft":true`, 1)
			github.closingPRURL = record.PRURL
		}
		var err error
		switch {
		case step == 1:
			// Only the broker moves at the barrier.
		case event.Record.State == "running":
			err = s.IssueClaims.BeginExecution(event.Record)
		default:
			err = s.IssueClaims.Save(event.Record)
		}
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if event.Line != "" {
			if step > 1 && event.Record.State == "running" {
				s.Broker.BeginTaskRetry("task status=queued action=resume_draft_verification request_id=" + event.Record.RequestID)
			}
			s.Broker.IngestLog(event.Line)
		}
		if step == 0 {
			s.Broker.IngestLog(fmt.Sprintf("task request_id=%s cmd phase=codex name=codex stream=stdout text=%q",
				event.Record.RequestID, "Original task output"))
		}
		if step == 1 || event.Record.State == "reserving" || event.Record.State == "queued" {
			task, ok := s.Broker.Task(event.Record.RequestID)
			if !ok || task.Status != "error" {
				t.Errorf("snapshot %d did not capture the worker error in the broker: %+v", step, task)
			}
		}
		capture := func() {
			resp := httptest.NewRecorder()
			s.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			var snapshot Snapshot
			if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); resp.Code != http.StatusOK || err != nil {
				t.Errorf("snapshot HTTP %d, decode error %v", resp.Code, err)
			}
			snapshots = append(snapshots, snapshot)
		}
		capture()
		if record.State == "verifying" {
			inspect := func(server Server) issueDraftStatus {
				res := httptest.NewRecorder()
				path := "/api/github/issues/17/draft?repo=acme/repo"
				server.Handler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, path, nil))
				var status issueDraftStatus
				if err := json.Unmarshal(res.Body.Bytes(), &status); res.Code != http.StatusOK || err != nil {
					t.Errorf("draft inspection HTTP %d = %s, decode error = %v", res.Code, res.Body, err)
				}
				return status
			}
			// An operator may be looking at a fresh broker or another runtime.
			restarted := s
			restarted.Broker = NewBroker()
			status := inspect(restarted)
			if status.PRNumber != 42 || status.Head != event.Head || status.Owner != record.InstanceID ||
				status.Attempt != record.Run.GitHubIssue.Claim.Attempt || status.RequestID != record.RequestID ||
				status.WorkflowState != "awaiting_review" || status.MergeEnabled == nil || !*status.MergeEnabled ||
				!strings.Contains(status.Reason, "waiting for pull request metadata") {
				t.Errorf("draft lost its owner or continuation after broker restart: %+v", status)
			}
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: filepath.Join(t.TempDir(), "other-claims")}
			if _, err := restarted.IssueClaims.Identity(); err != nil {
				t.Error(err)
			}
			status = inspect(restarted)
			if status.PRNumber != 42 || status.Owner != record.InstanceID || status.RequestID != "" ||
				status.ClaimStatus != "" || !strings.Contains(status.OwnerDetail, "different runtime") ||
				status.WorkflowState != "awaiting_review" || status.MergeEnabled == nil || !*status.MergeEnabled ||
				!strings.Contains(status.Reason, "waiting for pull request metadata") {
				t.Errorf("draft on another runtime lost its linked workflow receipt or misreported claim evidence: %+v", status)
			}
			ownerJSON, _ := json.Marshal(record.InstanceID)
			if err := os.WriteFile(filepath.Join(restarted.IssueClaims.Root, "instance"), ownerJSON, 0o600); err != nil {
				t.Error(err)
			}
			status = inspect(restarted)
			if status.Owner != record.InstanceID || status.RequestID != "" ||
				!strings.Contains(status.OwnerDetail, "This runtime owns the claim. Its journal entry is missing.") ||
				status.WorkflowState != "awaiting_review" || status.MergeEnabled == nil || !*status.MergeEnabled ||
				!strings.Contains(status.Reason, "waiting for pull request metadata") {
				t.Errorf("missing local claim hid the owner detail or linked workflow receipt: %+v", status)
			}
			// The workflow may have retired after the worker failed, while the
			// claim still holds the draft and the next retry.
			waiting := *record
			waiting.State = "retry_wait"
			waiting.Error = "Review repair failed its local checks"
			waiting.NextAttemptAt = time.Now().UTC().Add(time.Minute)
			if err := restarted.IssueClaims.Save(waiting); err != nil {
				t.Error(err)
			}
			restarted.Workflows = &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "workflow-state.json")}
			status = inspect(restarted)
			if status.PRNumber != 42 || status.RequestID != record.RequestID || status.ClaimStatus != "retry_wait" ||
				!status.RetryAt.Equal(waiting.NextAttemptAt) || status.Reason != waiting.Error || status.MergeEnabled != nil {
				t.Errorf("draft lost its retry evidence after workflow retirement: %+v", status)
			}
			restarted.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				if strings.Contains(strings.Join(cmd.Args, " "), "/git/matching-refs/tags/") {
					return execx.Result{Stdout: "[]"}, nil
				}
				return github.Run(ctx, cmd)
			})
			status = inspect(restarted)
			if status.PRNumber != 42 || status.Owner != "" || status.RequestID != "" ||
				!strings.Contains(status.OwnerDetail, "no recorded issue claim") {
				t.Errorf("draft without ownership evidence: %+v", status)
			}

			var retry *config.Config
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				if len(snapshots) == 3 && latestRecoveryRecord(t, s).State == "reserving" {
					capture()
				}
				return github.Run(ctx, cmd)
			})
			s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
				next := latestRecoveryRecord(t, s)
				if err := s.IssueClaims.BeginExecution(next); err != nil {
					return "", err
				}
				capture()
				if err := json.Unmarshal(body, &retry); err != nil {
					return "", err
				}
				return next.RequestID, nil
			}
			for pass := 0; pass < 2 && retry == nil; pass++ {
				if pass > 0 {
					expireIssueRetry(t, s, record.ID)
				}
				if err := s.ReconcileIssueWork(r.Context()); err != nil {
					t.Error(err)
					break
				}
			}
			if retry == nil {
				t.Errorf("missing recovery dispatch: %+v", latestRecoveryRecord(t, s))
				http.Error(w, "missing recovery dispatch", 500)
				return
			}
			json.NewEncoder(w).Encode(retry)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer probe.Close()

	result, err := (execx.OSRunner{}).Run(t.Context(), execx.Command{
		Name: "go", Args: []string{"test", "-count=1", "../app",
			"-run", "^TestClaimedIssueDraftHandoff$/^deliver_after_base_metadata_recovery$",
			"-args", "-draft-handoff-snapshot-probe=" + probe.URL},
	})
	if err != nil {
		t.Fatalf("offline issue handoff: %v\n%s\n%s", err, result.Stdout, result.Stderr)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(snapshots) != len(wantStatuses) {
		t.Fatalf("received %d snapshots, want %d", len(snapshots), len(wantStatuses))
	}
	const prURL = "https://github.com/acme/repo/pull/42"
	var taskID, requestID string
	for i, snapshot := range snapshots {
		if len(snapshot.Tasks) != 1 {
			t.Fatalf("snapshot %d has %d tasks, want one", i, len(snapshot.Tasks))
		}
		task := snapshot.Tasks[0]
		if i == 0 {
			taskID, requestID = task.TaskID, task.RequestID
		}
		if taskID == "" || requestID == "" || task.TaskID != taskID || task.RequestID != requestID ||
			task.PRURL != prURL || task.Status != wantStatuses[i] {
			t.Errorf("snapshot %d did not retain task %q, PR, and status %q: %+v", i, taskID, wantStatuses[i], task)
		}
	}
	barrier := snapshots[1].Tasks[0]
	if barrier.Error != "" || barrier.CanRerun || len(barrier.IssueAttempts) != 1 || barrier.IssueAttempts[0].Status != "error" ||
		!strings.Contains(barrier.IssueAttempts[0].Error, "waiting for pull request metadata") {
		t.Fatalf("barrier did not keep the worker error in attempt history: %+v", barrier)
	}
	if waiting := snapshots[2].Tasks[0]; waiting.IssueState != "awaiting_review" {
		t.Errorf("waiting snapshot = %+v", waiting)
	}
	for i, state := range []string{"reserving", "queued"} {
		task := snapshots[3+i].Tasks[0]
		if task.IssueState != state || task.ExecutionState != "queued" || task.Error != "" || task.ExitCode != 0 ||
			task.CanRerun || len(task.DeleteScope) != 0 ||
			len(task.IssueAttempts) != 2 || !strings.Contains(task.IssueAttempts[0].Error, "waiting for pull request metadata") ||
			task.IssueAttempts[1].Status != "queued" || task.IssueAttempts[1].Error != "" {
			t.Errorf("successor in %s did not keep the previous failure in attempt history: %+v", state, task)
		}
	}

	t.Run("Browser", func(t *testing.T) {
		requireBrowserTooling(t, "issue recovery visibility checks")
		path := filepath.Join(t.TempDir(), "snapshots.json")
		body, err := json.Marshal(snapshots)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(s.Handler())
		defer server.Close()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		cmd := browserSuiteCommand(ctx, server.URL, "--test-name-pattern=keeps Current Work visible during review recovery", "tests/mobile_navigation.cjs")
		cmd.Env = append(cmd.Env, "HARNESS_TEST_RECOVERY_SNAPSHOTS="+path)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("browser recovery flow: %v\n%s", err, output)
		}
	})
}
