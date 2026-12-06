package web

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

type issueTaskAttempt struct {
	Number       int       `json:"number"`
	RequestID    string    `json:"request_id,omitempty"`
	Status       string    `json:"status"`
	Stage        string    `json:"stage,omitempty"`
	Stages       []string  `json:"stages,omitempty"`
	Error        string    `json:"error,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	ReviewDetail string    `json:"review_detail,omitempty"`
	Logs         []TaskLog `json:"logs,omitempty"`
}

// RecordMonitoredIssueMerge persists the receipt before the broker retires the task.
func (s Server) RecordMonitoredIssueMerge(ctx context.Context, task Task, title string, mergedAt time.Time) (bool, error) {
	if s.IssueClaims == nil {
		return false, nil
	}
	records, listErr := s.IssueClaims.List()
	var latest localruntime.IssueClaimRecord
	for _, record := range records {
		if record.RequestID == task.RequestID &&
			(latest.ID == "" || record.Run.GitHubIssue.Claim.Attempt > latest.Run.GitHubIssue.Claim.Attempt) {
			latest = record
		}
	}
	if latest.ID == "" {
		if listErr != nil && (task.GitHubIssueURL != "" || task.Source == "github_issues") {
			return true, listErr
		}
		return false, nil
	}
	pr := issuePullRequest{URL: task.PRURL, Title: title, MergedAt: mergedAt}
	if err := s.saveObservedIssueMerge(latest, pr); err != nil {
		return true, err
	}
	return true, s.reconcileIssueRecord(ctx, latest)
}

// RecordIssueMerge persists the linked PR merge and workflow gate on the matching attempt.
func (s *Server) RecordIssueMerge(run workflow.Run, pr workflow.Item, mergedByApp bool) error {
	if s.IssueClaims == nil {
		return nil
	}
	if run.Item.Kind == "pr" {
		if !mergedByApp {
			return nil
		}
		return s.recordLinkedIssueAppMerge(run.Item.Repository, pr)
	}
	records, listErr := s.IssueClaims.List()
	var latest localruntime.IssueClaimRecord
	for _, record := range records {
		if record.Run.Workflow == nil || record.Run.Workflow.EventID != run.ID ||
			(run.RequestID != "" && record.RequestID != run.RequestID) {
			continue
		}
		if latest.ID == "" || record.Run.GitHubIssue.Claim.Attempt > latest.Run.GitHubIssue.Claim.Attempt ||
			(record.Run.GitHubIssue.Claim.Attempt == latest.Run.GitHubIssue.Claim.Attempt && record.UpdatedAt.After(latest.UpdatedAt)) {
			latest = record
		}
	}
	if latest.ID == "" {
		return listErr
	}
	if known := s.knownIssuePR(latest); known != "" && !strings.EqualFold(known, pr.URL) {
		return nil
	}
	if latest.PRMerged() && (run.Reason == "" || latest.ReviewDetail == run.Reason) &&
		(pr.MergedAt.IsZero() || latest.PRMergedAt.Equal(pr.MergedAt)) && (!mergedByApp || latest.PRMergedByApp) {
		return nil
	}
	receipt := issuePullRequest{URL: pr.URL, Title: pr.Title, MergedAt: pr.MergedAt, CompletedAt: run.MergeCompletionTime()}
	if run.StartedAt != nil {
		receipt.WorkflowStartedAt = *run.StartedAt
	}
	return s.saveMergedIssuePR(latest, receipt, run.Reason, mergedByApp)
}

func (s *Server) recordLinkedIssueAppMerge(repository string, pr workflow.Item) error {
	repo := githubutil.PullRequestRepository(pr.URL)
	if repo == "" || !githubutil.RepositoryMatches(repository, repo) {
		return nil
	}
	records, listErr := s.IssueClaims.List()
	var matched bool
	var problems []error
	for _, record := range records {
		if !githubutil.RepositoryMatches(record.Run.GitHubIssue.Repository, repo) ||
			!strings.EqualFold(s.knownIssuePR(record), pr.URL) {
			continue
		}
		matched = true
		if record.PRMerged() && record.PRMergedByApp &&
			(pr.MergedAt.IsZero() || record.PRMergedAt.Equal(pr.MergedAt)) {
			continue
		}
		if err := s.saveMergedIssuePR(record, issuePullRequest{URL: pr.URL, Title: pr.Title, MergedAt: pr.MergedAt}, "", true); err != nil {
			problems = append(problems, err)
		} else {
			s.WakeIssueRecovery()
		}
	}
	if !matched {
		return listErr
	}
	return errors.Join(problems...)
}

func issueTaskID(issue *config.GitHubIssueConfig, policy *config.WorkflowRunConfig) string {
	if issue == nil || issue.Claim == nil {
		return ""
	}
	key := localruntime.IssueExecutionKey(issue)
	if policy != nil && !policy.IsDefaultExecution() {
		key += "/" + policy.ID
	}
	return fmt.Sprintf("github-issue-%x", sha256.Sum256([]byte(key)))
}

// The claim journal retains predecessor attempts after their workers and logs
// expire. Request IDs still address worker controls and assets.
func (s Server) withIssueTasks(snapshot Snapshot) Snapshot {
	return s.withIssueTaskRecords(snapshot, nil)
}

func (s Server) withIssueTaskRecords(snapshot Snapshot, records []localruntime.IssueClaimRecord) Snapshot {
	project := s.issueTaskProjector(records)
	if project == nil {
		return snapshot
	}
	s.Broker.mu.Lock()
	defer s.Broker.mu.Unlock()
	snapshot, _ = project(snapshot, s.Broker.now())
	return snapshot
}

// Read both journals before locking the broker. Read workflows first so a
// checkpoint retired during the read is still visible through its claim.
func (s Server) issueTaskProjector(records []localruntime.IssueClaimRecord) issueTaskProjector {
	if records == nil && s.IssueClaims == nil {
		return nil
	}
	var settingUpClaim string
	if s.issueAutomation != nil {
		s.issueAutomation.mu.Lock()
		settingUpClaim = s.issueAutomation.settingUpClaim
		s.issueAutomation.mu.Unlock()
	}

	delivery := map[string]workflow.Run{}
	var activationStarts, issueSuccesses map[string]time.Time
	if s.Workflows != nil {
		runs, starts, successes, _ := s.Workflows.RunsAndActivationTimes()
		activationStarts, issueSuccesses = starts, successes
		for _, run := range runs {
			delivery[run.ID] = run
		}
	}
	if records == nil {
		records, _ = s.IssueClaims.List()
	}
	if len(records) == 0 {
		return nil
	}
	return func(snapshot Snapshot, now time.Time) (Snapshot, []projectedIssueTask) {
		return s.projectIssueTasksLocked(snapshot, records, delivery, activationStarts, issueSuccesses, settingUpClaim, now)
	}
}

type issueTaskProjector func(Snapshot, time.Time) (Snapshot, []projectedIssueTask)

type projectedIssueTask struct {
	task        Task
	durationEnd time.Time
	savedTiming workflowTiming
}

func (s Server) projectIssueTasksLocked(snapshot Snapshot, records []localruntime.IssueClaimRecord, delivery map[string]workflow.Run, activationStarts, issueSuccesses map[string]time.Time, settingUpClaim string, now time.Time) (Snapshot, []projectedIssueTask) {
	byRequest := make(map[string]Task, len(snapshot.Tasks))
	for _, task := range snapshot.Tasks {
		byRequest[task.RequestID] = task
	}
	groups := make(map[string][]localruntime.IssueClaimRecord)
	claimed := make(map[string]bool)
	for _, record := range records {
		if record.RequestID == "" && !record.RemoteRecorded && record.ID != settingUpClaim {
			continue
		}
		id := issueTaskID(record.Run.GitHubIssue, record.Run.Workflow)
		groups[id] = append(groups[id], record)
		claimed[record.RequestID] = true
	}

	tasks := slices.DeleteFunc(snapshot.Tasks, func(task Task) bool {
		return claimed[task.RequestID]
	})
	var projected []projectedIssueTask
	for id, attempts := range groups {
		slices.SortFunc(attempts, compareIssueTaskAttempts)
		latest := attempts[len(attempts)-1]
		requestID := stringsx.FirstNonEmpty(latest.RequestID, "issue-"+latest.ID)
		task, live := byRequest[requestID]
		workerError := task.Error
		var workerMergedAt time.Time
		if task.Status == "merged" {
			workerMergedAt = parseTimeOrZero(task.UpdatedAt)
		}
		queuedSuccessor := len(attempts) > 1 && attempts[len(attempts)-2].RequestID == requestID &&
			(latest.State == "reserving" || latest.State == "queued")
		attemptErrorPending := live && task.Status == "error" && latest.ExecutionAgentAttempts != nil && !queuedSuccessor
		task.CanRerun = task.CanRerun && isCompletedTaskStatus(task.Status)
		hidden := !live && s.Broker.issueTaskClosedLocked(requestID, latest.ID, now)
		if !live && (latest.Version != 2 || (hidden && s.Broker.attemptRoots[requestID] == "")) {
			continue
		}
		issue := latest.Run.GitHubIssue
		task.TaskID = id
		task.RequestID = requestID
		task.IssueTitle = stringsx.FirstNonEmpty(latest.Run.GitHubIssueTitle(), task.IssueTitle)
		task.Prompt = stringsx.FirstNonEmpty(task.Prompt, latest.Run.Prompt)
		task.GitHubIssueURL = stringsx.FirstNonEmpty(issue.URL, task.GitHubIssueURL)
		task.Repo = stringsx.FirstNonEmpty(task.Repo, latest.Run.RepoURL)
		task.Source = stringsx.FirstNonEmpty(task.Source, "github_issues")
		task.Workflow = stringsx.FirstNonEmpty(latest.Run.LibraryTaskName, task.Workflow)
		task.IssueState = latest.State
		task.PostMergeFollowUp = latest.PostMergeFollowUp
		if latest.PRRecoveryBlocker != "" {
			task.IssueState = "blocked"
			task.IssuePRRecoveryBlocker = latest.PRRecoveryBlocker
			task.CanRerun = false
		} else if latest.State == "blocked" && requiresIssueBranchRecovery(latest) {
			task.CanRerun = false
		}
		task.IssuePlanningStatus = latest.PlanningStatus
		task.RetryAt = formatTimeOrEmpty(latest.NextAttemptAt)
		if !live {
			task.HistoryOnly = true
			task.Error = latest.FailureDetail()
			task.AgentHarness = latest.Run.AgentHarness
			task.ReviewPolicy = taskReviewPolicy(latest.Run.Workflow, latest.Run.Review != nil || latest.Run.LibraryTaskName == "code-review")
		}
		task.PRURL = stringsx.FirstNonEmpty(latest.PRURL, task.PRURL)
		merged := latest.PRMerged() || latest.PRAlreadyMerged || latest.PlanningStatus == issueDone || task.Status == "merged"
		mergeCompletedAt := latest.MergeCompletedAt
		mergeHistoryAt := latest.MergeHistoryTime()
		if mergeCompletedAt.IsZero() {
			mergeCompletedAt = mergeHistoryAt
		}
		if latest.Run.Workflow != nil && !latest.Run.Workflow.IsDefaultExecution() {
			task.WorkflowID, task.WorkflowName = latest.Run.Workflow.ID, latest.Run.Workflow.Name
			task.WorkflowTriggered = true
			if run := delivery[latest.Run.Workflow.EventID]; run.ID != "" && run.RequestID == latest.RequestID &&
				(latest.PRURL == "" || strings.EqualFold(latest.PRURL, run.LinkedPRURL())) {
				knownPR := stringsx.FirstNonEmpty(task.PRURL, latest.Run.Workflow.ResumePRURL)
				if prURL := run.LinkedPRURL(); run.PRMergeConfirmed() && prURL != "" &&
					(knownPR == "" || strings.EqualFold(knownPR, prURL)) {
					merged = true
					if mergeCompletedAt.IsZero() {
						mergeCompletedAt = run.MergeCompletionTime()
					}
					if mergeHistoryAt.IsZero() {
						mergeHistoryAt = run.PRMergedAt()
					}
					if run.UpdatedAt.After(latest.UpdatedAt) {
						latest.UpdatedAt = run.UpdatedAt
					}
					task.PRURL = stringsx.FirstNonEmpty(task.PRURL, prURL)
					if run.Status != "merged" {
						latest.ReviewDetail = stringsx.FirstNonEmpty(latest.ReviewDetail, run.Reason)
					}
				}
				switch run.Status {
				case "waiting", "awaiting_review":
					switch task.IssueState {
					case "", "verifying", "fulfilled", "review_pending":
						task.IssueState = run.Status
						task.ReviewGate = run.Reason
						task.RetryAt = stringsx.FirstNonEmpty(formatTimeOrEmpty(run.GitHubRetryAt), task.RetryAt)
						task.PRURL = stringsx.FirstNonEmpty(task.PRURL, run.PRURL)
					}
				}
			}
		}
		if !live {
			switch {
			case isCompletedTaskStatus(latest.Outcome):
				task.Status = latest.Outcome
			case latest.Outcome == "interrupted":
				task.Status = "error"
			case latest.State == "running" || latest.State == "running_agent":
				task.Status = "running"
			default:
				task.Status = "queued"
			}
			task.Stage = latest.Step
			if !isCompletedTaskStatus(task.Status) {
				switch latest.State {
				case "running", "running_agent", "queued", "waiting_for_codex_session", "waiting_for_github":
					task.ExecutionState = latest.State
				}
			}
		}
		if latest.UpdatedAt.After(parseTimeOrZero(task.UpdatedAt)) {
			task.UpdatedAt = formatTimeOrEmpty(latest.UpdatedAt)
		}
		if (task.IssueState == "" || task.IssueState == "verifying" || task.IssueState == "fulfilled") &&
			!latest.Fulfilled() && latest.Outcome == workflow.OutcomeReviewPending {
			task.IssueState = workflow.OutcomeReviewPending
		}
		switch {
		case merged:
			task.Status = "merged"
		case task.IssueState == "fulfilled" && latest.Fulfilled():
			task.Status, task.Error, task.ReviewGate, task.RetryAt = "completed", "", "", ""
			task.ExecutionState, task.Controls = "", TaskControls{}
		case latest.Outcome == "stopped" || task.Status == "stopped":
			task.Status, task.IssueState, task.ReviewGate, task.RetryAt = "stopped", "stopped", "", ""
			task.Error = stringsx.FirstNonEmpty(latest.TimeoutReason, task.Error, "task was stopped by operator")
			task.ExecutionState, task.Controls, task.Warning = "", TaskControls{}, ""
		case task.IssueState == "verifying" && isCompletedTaskStatus(latest.Outcome):
			task.Status, task.Error, task.ExecutionState = latest.Outcome, latest.FailureDetail(), ""
		case latest.Control == "paused" && !latest.Fulfilled():
			task.Status, task.IssueState, task.RetryAt = "paused", "paused", ""
		case task.IssueState == "retry_wait" || task.IssueState == "waiting_for_worker" ||
			task.IssueState == localruntime.IssueChecksPending ||
			task.IssueState == workflow.OutcomeReviewPending ||
			task.IssueState == "waiting" || task.IssueState == "awaiting_review":
			if isCompletedTaskStatus(task.Status) || !live {
				task.Status = "queued"
			}
			task.Error = stringsx.FirstNonEmpty(latest.Error, task.Error)
		case task.IssueState == "blocked":
			task.Status = "error"
			task.Error = stringsx.FirstNonEmpty(latest.PRRecoveryBlocker, latest.Error, latest.RunError, task.Error)
		case attemptErrorPending:
			// The worker reported its attempt error, but still owes the claim
			// an outcome. Keep the task active until recovery or completion is saved.
			task.Status, task.Error, task.ExitCode = "running", "", 0
			task.CanRerun = false
			task.DeleteScope = nil
		case live && task.Status == "error" && latest.Outcome == "" &&
			(task.IssueState == "reserving" || task.IssueState == "queued"):
			// A successor can reuse the request ID before dispatch clears the
			// previous worker's error from the broker.
			task.Status, task.Error, task.ExitCode = "queued", "", 0
			task.Stage, task.StageStatus, task.ExecutionState = "task", "queued", "queued"
			task.CanRerun = false
			task.DeleteScope = nil
		}
		// The broker can report an enqueue timestamp for workers that are
		// still pending or that stopped or failed before execution.
		if !latest.StartedAt.IsZero() || isPendingTaskStatus(task.Status) || task.Status == "stopped" || task.Status == "error" {
			task.StartedAt = formatTimeOrEmpty(latest.StartedAt)
		}
		// Check the projected lifecycle, including a workflow merge receipt,
		// before retaining the task. Worker outcomes can outlive the worker.
		historyAt := parseTimeOrZero(task.UpdatedAt)
		durationEnd := historyAt
		if merged {
			switch {
			case !mergeCompletedAt.IsZero():
				// The claim or workflow supplied a durable completion time.
				startedAt := latest.StartedAt
				if startedAt.IsZero() {
					startedAt = latest.WorkflowStartedAt
				}
				if policy := latest.Run.Workflow; startedAt.IsZero() && policy != nil {
					startedAt = activationStarts[policy.EventID]
				}
				if !startedAt.IsZero() {
					task.StartedAt = formatTimeOrEmpty(startedAt)
				}
			case !workerMergedAt.IsZero():
				mergeCompletedAt = workerMergedAt
			default:
				mergeCompletedAt = latest.UpdatedAt
			}
			if mergeHistoryAt.IsZero() {
				mergeHistoryAt = mergeCompletedAt
			}
			historyAt = mergeHistoryAt
			task.HistoryCompletedAt = formatTimeOrEmpty(historyAt)
			durationEnd = mergeCompletedAt
		} else if isCompletedTaskStatus(task.Status) && !latest.StoppedAt.IsZero() {
			durationEnd = latest.StoppedAt
		}
		// Pruning a terminal worker attempt must not hide a claim still in progress.
		hidden = hidden && isCompletedTaskStatus(task.Status)
		expired := isCompletedTaskStatus(task.Status) && (merged || task.IssueState != "blocked") &&
			now.Sub(historyAt) >= defaultClosedTaskRetention
		if (expired || hidden) && !issueAttemptsInBroker(s.Broker, attempts) {
			continue
		}
		task.Controls.Stop = s.canStopRetainedIssueTask(latest, task)
		// Claim setup performs GitHub work before the scheduler takes over.
		// Once execution is recorded, honor the worker's queue state.
		retryingAdmission := task.IssueState == "retry_wait" && !now.Before(latest.NextAttemptAt)
		inClaimSetup := latest.ID == settingUpClaim && latest.Phase != "submitted" &&
			latest.ExecutionAgentAttempts == nil && latest.Outcome == "" && latest.Control == "" &&
			(task.IssueState == "reserving" || task.IssueState == "queued" || retryingAdmission) && isPendingTaskStatus(task.Status)
		if inClaimSetup {
			task.Status, task.ExecutionState, task.IssueState = "admitting", "admitting", "reserving"
			task.RetryAt, task.Error = "", ""
		}

		for i, attempt := range attempts {
			stage := attempt.Step
			status := stringsx.FirstNonEmpty(attempt.Outcome, attempt.State, attempt.Phase)
			failure := attempt.FailureDetail()
			if i == len(attempts)-1 && (live || inClaimSetup) {
				stage = stringsx.FirstNonEmpty(stage, task.Stage)
				status = stringsx.FirstNonEmpty(attempt.Outcome, task.Status, status)
				if attemptErrorPending {
					status = "error"
					failure = stringsx.FirstNonEmpty(workerError, failure)
				}
			}
			if i == len(attempts)-1 {
				attempt.ReviewDetail = latest.ReviewDetail
			}
			entry := issueTaskAttempt{
				Number: attempt.Run.GitHubIssue.Claim.Attempt, RequestID: attempt.RequestID,
				Status: status, Stage: stage, Stages: attempt.Stages, Error: failure, Detail: attempt.Error,
				ReviewDetail: attempt.ReviewDetail,
			}
			if attempt.RequestID != requestID {
				entry.Logs = byRequest[attempt.RequestID].Logs
			}
			task.IssueAttempts = append(task.IssueAttempts, entry)
		}
		if merged {
			task.Status, task.IssueState, task.RetryAt = "merged", localruntime.IssueStateMerged, ""
			task.Stage, task.StageStatus, task.ExitCode = "finalize", "merged", 0
			task.ExecutionState = ""
			task.CanRerun, task.Controls = false, TaskControls{}
			task.Error, task.ReviewGate, task.Warning = "", "", ""
			task.IssuePRRecoveryBlocker = ""
			if task.PRTitleURL != "" && !strings.EqualFold(task.PRTitleURL, task.PRURL) {
				task.PRTitle, task.PRTitleURL, task.PRTitleUpdatedAt = "", "", ""
			}
		}
		if !live && !expired && !hidden && isCompletedTaskStatus(task.Status) {
			task.DeleteScope = s.Broker.completedAttemptGenerationsLocked(stringsx.FirstNonEmpty(s.Broker.attemptRoots[requestID], requestID))
			if task.DeleteScope[requestID] == "" {
				// The claim ID is also the broker generation assigned at dispatch.
				task.DeleteScope[requestID] = issue.Claim.ID
			}
		}
		for i := len(attempts) - 1; task.PRURL == "" && i >= 0; i-- {
			task.PRURL = stringsx.FirstNonEmpty(attempts[i].PRURL, byRequest[attempts[i].RequestID].PRURL)
		}
		task.DurationSeconds = taskDuration(parseTimeOrZero(task.StartedAt), durationEnd, now, task.Status).Seconds()
		var savedTiming workflowTiming
		if merged {
			savedStart := parseTimeOrZero(task.StartedAt)
			for _, attempt := range attempts {
				start := attempt.StartedAt
				if !attempt.WorkflowStartedAt.IsZero() {
					start = attempt.WorkflowStartedAt
				} else if policy := attempt.Run.Workflow; policy != nil && !activationStarts[policy.EventID].IsZero() {
					start = activationStarts[policy.EventID]
				}
				if !start.IsZero() && (savedStart.IsZero() || start.Before(savedStart)) {
					savedStart = start
				}
			}
			savedTiming = workflowTiming{startedAt: savedStart, finishedAt: mergeCompletedAt}
		} else if isSuccessfulTaskStatus(task.Status) {
			policy := latest.Run.Workflow
			namedWorkflow := policy != nil && !policy.IsDefaultExecution()
			if namedWorkflow {
				savedTiming = workflowTiming{startedAt: activationStarts[policy.EventID], finishedAt: issueSuccesses[policy.EventID]}
			}
			if !savedTiming.complete() {
				// A retry can reuse the request ID from an earlier activation.
				if timing := s.Broker.workflowTaskTimes[requestID]; !timing.finishedAt.Before(latest.StartedAt) {
					savedTiming = timing
				}
			}
			if !savedTiming.complete() && namedWorkflow && delivery[policy.EventID].ID == "" {
				// Older journals kept only the start of a retired activation.
				savedTiming = workflowTiming{startedAt: activationStarts[policy.EventID], finishedAt: latest.StoppedAt}
			}
		}
		projected = append(projected, projectedIssueTask{task: task, durationEnd: durationEnd, savedTiming: savedTiming})
		if !expired && !hidden {
			tasks = append(tasks, task)
		}
	}
	slices.SortFunc(tasks, func(a, b Task) int {
		if cmp := strings.Compare(b.UpdatedAt, a.UpdatedAt); cmp != 0 {
			return cmp
		}
		return strings.Compare(b.RequestID, a.RequestID)
	})
	snapshot.Tasks = tasks
	return snapshot, projected
}

// Keep expired cards out of a fresh session's totals, while still replacing
// attempts that the broker keeps in its session history.
func issueAttemptsInBroker(b *Broker, attempts []localruntime.IssueClaimRecord) bool {
	return slices.ContainsFunc(attempts, func(attempt localruntime.IssueClaimRecord) bool {
		return b.tasks[attempt.RequestID] != nil || b.attemptRoots[attempt.RequestID] != ""
	})
}

func (s Server) canStopRetainedIssueTask(record localruntime.IssueClaimRecord, task Task) bool {
	if record.Version != 2 || s.IssueRecovery == nil || isCompletedTaskStatus(task.Status) {
		return false
	}
	switch {
	case record.Control == "paused", record.Outcome == localruntime.IssueChecksPending,
		record.State == "retry_wait", task.IssueState == "waiting", task.IssueState == "awaiting_review":
		return true
	}
	return record.Outcome == "" && (isPendingTaskStatus(task.Status) || isPausedTaskStatus(task.Status))
}

func compareIssueTaskAttempts(a, b localruntime.IssueClaimRecord) int {
	if n := a.Run.GitHubIssue.Claim.Attempt - b.Run.GitHubIssue.Claim.Attempt; n != 0 {
		return n
	}
	return a.UpdatedAt.Compare(b.UpdatedAt)
}

func (s Server) stopTask(ctx context.Context, requestID string) error {
	if s.StopTask != nil {
		if err := s.StopTask(ctx, requestID); !errors.Is(err, ErrTaskNotFound) {
			return err
		}
	}
	if s.IssueClaims == nil || s.IssueRecovery == nil || s.issueAutomation == nil {
		return ErrTaskNotFound
	}
	persist := func() error { return s.stopRetainedIssueTask(ctx, requestID) }
	if s.Workflows != nil {
		return s.Workflows.StopIssueTask(persist)
	}
	return persist()
}

func (s Server) stopRetainedIssueTask(ctx context.Context, requestID string) error {
	if err := s.issueAutomation.lockAdmission(ctx); err != nil {
		return err
	}
	defer s.issueAutomation.unlockAdmission()

	// Admission can attach a worker while the stop waits for the issue lock.
	if s.StopTask != nil {
		if err := s.StopTask(ctx, requestID); !errors.Is(err, ErrTaskNotFound) {
			return err
		}
	}
	records, err := s.IssueClaims.List()
	if err != nil {
		return err
	}
	snapshot := s.withIssueTaskRecords(Snapshot{Tasks: s.Broker.TaskList()}, records)
	for _, task := range snapshot.Tasks {
		if task.RequestID != requestID || task.TaskID == "" {
			continue
		}
		if task.Status == "stopped" {
			return fmt.Errorf("task is already stopped")
		}
		if !task.Controls.Stop {
			return fmt.Errorf("task stop is unavailable for this task")
		}
		var latest localruntime.IssueClaimRecord
		for _, record := range records {
			if (record.RequestID != "" || record.RemoteRecorded) &&
				issueTaskID(record.Run.GitHubIssue, record.Run.Workflow) == task.TaskID &&
				(latest.ID == "" || compareIssueTaskAttempts(record, latest) > 0) {
				latest = record
			}
		}
		if latest.ID != "" && stringsx.FirstNonEmpty(latest.RequestID, "issue-"+latest.ID) == requestID {
			return s.persistRetainedIssueStop(latest)
		}
	}
	return ErrTaskNotFound
}

func (s Server) persistRetainedIssueStop(record localruntime.IssueClaimRecord) error {
	lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
	if err != nil {
		return err
	}
	if lock == nil {
		return fmt.Errorf("task is changing state; try again")
	}
	defer lock.Close()

	if err := s.IssueClaims.Update(record.ID, func(current *localruntime.IssueClaimRecord) error {
		if !current.UpdatedAt.Equal(record.UpdatedAt) {
			return fmt.Errorf("task is changing state; try again")
		}
		current.Control, current.Outcome = "stopped", "stopped"
		current.Error = "task was stopped by operator"
		current.StoppedAt = time.Now().UTC()
		current.NextAttemptAt = time.Time{}
		current.UnlockPending = current.UnlockPending || current.LabelAdded
		return nil
	}); err != nil {
		return err
	}
	s.Broker.recordRetainedIssueStop(stringsx.FirstNonEmpty(record.RequestID, "issue-"+record.ID), record.PRURL, "task was stopped by operator")
	s.WakeIssueRecovery()
	return nil
}

func (s Server) issueTaskHistoryHidden(record localruntime.IssueClaimRecord, requestID string) bool {
	return record.Version != 2 || s.Broker.issueTaskClosed(requestID, record.ID) ||
		((record.Fulfilled() || isCompletedTaskStatus(record.Outcome)) && record.State != "blocked" &&
			record.State != "retry_wait" && s.Broker.now().Sub(record.UpdatedAt) >= defaultClosedTaskRetention)
}

func (s Server) forgetRestoredIssueTask(requestID string, generations map[string]string) (bool, error) {
	generation := generations[requestID]
	if generation == "" || s.IssueClaims == nil {
		return false, ErrTaskNotFound
	}
	// Use the same projection as status, including its workflow and retry state.
	snapshot := s.withIssueTasks(Snapshot{Tasks: s.Broker.TaskList()})
	for _, task := range snapshot.Tasks {
		if task.RequestID == requestID && task.HistoryOnly && task.DeleteScope[requestID] == generation {
			return s.Broker.forgetRestoredIssueTask(task, generations)
		}
	}
	return false, ErrTaskNotFound
}

func (b *Broker) forgetRestoredIssueTask(task Task, generations map[string]string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	result := taskResult{task.RequestID, generations[task.RequestID]}
	// A worker may have registered this request since status was projected.
	if b.tasks[task.RequestID] != nil || b.attemptRoots[task.RequestID] != "" ||
		!b.closedIssueTasks[result].IsZero() {
		return false, ErrTaskNotFound
	}
	b.forgetTaskAttemptsLocked(task.TaskID, generations)
	b.closedIssueTasks[result] = b.now().UTC()
	// A wider overlapping retry can still remove matching siblings.
	if len(b.attempts[task.TaskID]) > 0 {
		b.forgottenAttempts[result] = task.TaskID
	}
	b.notifySubscribersLocked()
	return true, nil
}

func (b *Broker) issueTaskClosed(requestID, generation string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.issueTaskClosedLocked(requestID, generation, b.now())
}

func (b *Broker) issueTaskClosedLocked(requestID, generation string, now time.Time) bool {
	closedAt := b.closedIssueTasks[taskResult{requestID, generation}]
	return (!closedAt.IsZero() && now.Sub(closedAt) < defaultClosedTaskRetention) ||
		b.isClosedTaskLocked(requestID, now)
}

func (b *Broker) notifyIssueTaskUpdate() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.issueProjectionRevision++
	b.notifySubscribersLocked()
}
