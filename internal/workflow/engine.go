package workflow

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/restart"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
)

type Item struct {
	HumanApproved  bool     `json:"humanApproved"`
	Merged         bool     `json:"merged,omitempty"`
	Viewer         string   `json:"viewer,omitempty"`
	Number         int      `json:"number"`
	Repository     string   `json:"repository"`
	Kind           string   `json:"kind"`
	Title          string   `json:"title"`
	Body           string   `json:"body"`
	URL            string   `json:"url"`
	Author         string   `json:"author"`
	Bot            bool     `json:"bot"`
	Labels         []string `json:"labels"`
	Assignees      []string `json:"assignees"`
	Reviewers      []string `json:"reviewers"`
	IssueType      string   `json:"issueType"`
	IssueStatus    string   `json:"issueStatus,omitempty"`
	HasIssueStatus bool     `json:"hasIssueStatus,omitempty"`
	BaseBranch     string   `json:"baseBranch"`
	HeadBranch     string   `json:"headBranch"`
	HeadSHA        string   `json:"headSha"`
	Draft          bool     `json:"draft"`
	LinkedIssue    bool     `json:"linkedIssue"`
	ReviewDecision string   `json:"reviewDecision"`
	ChecksFailed   bool     `json:"checksFailed"`
	ChecksPassed   bool     `json:"checksPassed"`
	Open           bool     `json:"open"`

	MergedAt             time.Time `json:"mergedAt,omitzero"`
	MergeRequestInactive bool      `json:"-"`

	ActionRunID      int64 `json:"actionRunId,omitempty"`
	ActionRunAttempt int   `json:"actionRunAttempt,omitempty"`
}
type Decision struct {
	Item    Item   `json:"item"`
	Matches bool   `json:"matches"`
	Reason  string `json:"reason"`
}

func Match(w Definition, i Item) (bool, string) {
	if !i.Open && w.Trigger.Event != ActionFailedEvent {
		return false, "Item is closed"
	}
	if !strings.EqualFold(w.Repository, i.Repository) {
		return false, "Repository does not match"
	}
	kind := strings.Split(w.Trigger.Event, ".")[0]
	if i.Kind != kind {
		return false, "Item type does not match"
	}
	if i.Kind == "issue" && i.HasIssueStatus && !strings.EqualFold(i.IssueStatus, "Todo") {
		return false, "Issue planning status must be Todo"
	}
	if w.Trigger.Event == ActionFailedEvent {
		if !i.ChecksFailed {
			return false, "Run did not complete with failure"
		}
		if strings.HasPrefix(i.HeadBranch, "agent00-") {
			return false, "Run is on an agent work branch"
		}
		return true, "GitHub Actions run failed"
	}
	triggerValue := w.Trigger.Value
	if triggerValue == "@me" {
		triggerValue = i.Viewer
	}
	matched := false
	switch w.Trigger.Event {
	case "issue.opened", "pr.opened":
		matched = true
	case "issue.assigned", "pr.assigned":
		matched = has(i.Assignees, triggerValue)
	case "issue.labeled", "pr.labeled":
		matched = has(i.Labels, w.Trigger.Value)
	case "pr.ready":
		matched = !i.Draft
	case "pr.review_requested":
		matched = has(i.Reviewers, triggerValue)
	case "pr.changes_requested":
		matched = i.ReviewDecision == "CHANGES_REQUESTED"
	case "pr.checks_failed":
		matched = i.ChecksFailed
	}
	if !matched {
		return false, "Trigger does not match"
	}
	matches := 0
	for _, r := range w.Filters.Rules {
		var values []string
		switch r.Field {
		case "label":
			values = i.Labels
		case "author":
			values = []string{i.Author}
		case "assignee":
			values = i.Assignees
		case "reviewer":
			values = i.Reviewers
		case "issueType":
			values = []string{i.IssueType}
		case "baseBranch":
			values = []string{i.BaseBranch}
		case "draft":
			values = []string{fmt.Sprint(i.Draft)}
		case "bot":
			values = []string{fmt.Sprint(i.Bot)}
		case "linkedIssue":
			values = []string{fmt.Sprint(i.LinkedIssue)}
		}
		value := r.Value
		if value == "@me" && contains([]string{"author", "assignee", "reviewer"}, r.Field) {
			value = i.Viewer
		}
		ok := value != "" && has(values, value)
		if r.Operator == "isNot" {
			ok = !ok
		}
		if ok {
			matches++
		}
	}
	if len(w.Filters.Rules) > 0 && ((w.Filters.Mode == "all" && matches != len(w.Filters.Rules)) || (w.Filters.Mode == "any" && matches == 0)) {
		return false, fmt.Sprintf("Matched %d of %d filters (%s)", matches, len(w.Filters.Rules), w.Filters.Mode)
	}
	return true, "Trigger and filters match"
}
func has(values []string, value string) bool {
	for _, v := range values {
		if strings.EqualFold(v, value) {
			return true
		}
	}
	return false
}
func digest(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (w Definition) ExecutionPolicyHash() string {
	w.Positions = nil
	w.Name = ""
	w.Enabled = false
	w.TaskCap = nil // Admission changes do not invalidate captured execution policy.
	return digest(w)
}

type Run struct {
	Execution     *ExecutionPolicy `json:"execution,omitempty"`
	Outcome       *Outcome         `json:"outcome,omitempty"`
	ID            string           `json:"id"`
	RetryOf       string           `json:"retryOf,omitempty"`
	Workflow      Definition       `json:"workflow"`
	Item          Item             `json:"item"`
	RequestID     string           `json:"requestId,omitempty"`
	Status        string           `json:"status"`
	Reason        string           `json:"reason"`
	PRURL         string           `json:"prUrl,omitempty"`
	MergeHead     string           `json:"mergeHead,omitempty"`
	AppMerge      *mergeReceipt    `json:"appMerge,omitempty"`
	ObservedMerge *mergeReceipt    `json:"observedMerge,omitempty"`
	StartedAt     *time.Time       `json:"startedAt,omitempty"`
	UpdatedAt     time.Time        `json:"updatedAt"`
	GitHubRetryAt time.Time        `json:"githubRetryAt,omitzero"`
	Input         *config.Config   `json:"input,omitempty"`

	InputForgotten      bool             `json:"inputForgotten,omitempty"`
	InputWaiting        bool             `json:"inputWaiting,omitempty"`
	InputAttempt        string           `json:"inputAttempt,omitempty"`
	TimingWait          *tasktiming.Span `json:"timingWait,omitempty"`
	TimingChecksResumed bool             `json:"timingChecksResumed,omitempty"`
	MergeRequested      bool             `json:"mergeRequested,omitempty"`
	MergeCompletedAt    time.Time        `json:"mergeCompletedAt,omitzero"`
	mergeAllowed        func() bool
}

const mergeWritePaced = "Waiting for the shared GitHub write budget"

// Retain merge evidence until its issue claim receipt is written.
type mergeReceipt struct {
	Title               string    `json:"title,omitempty"`
	MergedAt            time.Time `json:"mergedAt,omitzero"`
	PendingVerification bool      `json:"pendingVerification,omitempty"`
}

type AppMergeReceipt struct {
	ActivationID string    `json:"activationId"`
	PRURL        string    `json:"prUrl"`
	Head         string    `json:"head"`
	MergedAt     time.Time `json:"mergedAt"`
}

func (r Run) LinkedPRURL() string {
	if r.PRURL != "" {
		return r.PRURL
	}
	if r.Outcome != nil && r.Outcome.PRURL != "" {
		return r.Outcome.PRURL
	}
	return ""
}

// PRMergeConfirmed includes checkpoints written before the issue claim receipt.
func (r Run) PRMergeConfirmed() bool {
	return r.Status == "merged" || r.ObservedMerge != nil ||
		(r.AppMerge != nil && !r.AppMerge.PendingVerification)
}

// MergeCompletionTime returns the first persisted completion time, with
// receipt timestamps as a fallback for older journals.
func (r Run) MergeCompletionTime() time.Time {
	switch {
	case !r.MergeCompletedAt.IsZero():
		return r.MergeCompletedAt
	case !r.PRMergedAt().IsZero():
		return r.PRMergedAt()
	case r.PRMergeConfirmed():
		return r.UpdatedAt
	default:
		return time.Time{}
	}
}

func (r Run) PRMergedAt() time.Time {
	if r.AppMerge != nil && !r.AppMerge.PendingVerification && !r.AppMerge.MergedAt.IsZero() {
		return r.AppMerge.MergedAt
	}
	if r.ObservedMerge != nil {
		return r.ObservedMerge.MergedAt
	}
	return time.Time{}
}

func (r Run) ReviewPolicy() ExecutionPolicy {
	if r.Execution != nil {
		return *r.Execution
	}
	return ExecutionPolicy{ReviewCycles: r.Workflow.ReviewCycles, ReviewAgent: r.Workflow.ReviewAgent}
}

type observation struct {
	Fingerprint string `json:"fingerprint"`
	Generation  uint64 `json:"generation"`
}
type State struct {
	RetryParents map[string]string         `json:"retryParents,omitempty"`
	Schedules    map[string]ScheduleCursor `json:"schedules,omitempty"`
	RetryStarts  map[string]time.Time      `json:"retryStarts,omitempty"`
	Version      int                       `json:"version"`
	Observations map[string]observation    `json:"observations"`
	Baselines    map[string]bool           `json:"baselines"`
	Runs         []Run                     `json:"runs"`

	AppMerges map[string]AppMergeReceipt `json:"appMerges,omitempty"`
}

// Store finishes under a reserved key in RetryStarts so older releases can
// strictly decode the journal and still look up starts by activation ID.
const issueSuccessTimePrefix = "issue-success:"

func (s *State) retryStart(event string, fallback time.Time) time.Time {
	if event == "" {
		return fallback
	}
	if prior := s.run(event); prior != nil && prior.StartedAt != nil && !prior.StartedAt.IsZero() {
		return *prior.StartedAt
	}
	if start := s.RetryStarts[event]; !start.IsZero() {
		return start
	}
	return fallback
}

// OutcomeReviewPending retains an activation while allowing fresh review work.
const OutcomeReviewPending = "review_pending"

// OutcomeChecksPending reserves the existing activation until its worker resumes.
const OutcomeChecksPending = "check_verification_pending"

const outcomeCheckObservationFailed = "check_observation_failed"
const outcomeReviewRetryFailed = "review_retry_failed"

// OutcomeAlreadyMerged records that GitHub confirmed the PR was already merged.
const OutcomeAlreadyMerged = "already_merged"

const alreadyMergedReason = "GitHub confirmed the pull request was already merged"

type Outcome struct {
	TimingAcceptedAt  time.Time                 `json:"timingAcceptedAt,omitzero"`
	TimingAttempt     string                    `json:"timingAttempt,omitempty"`
	ReviewReceipt     *githubutil.ReviewReceipt `json:"reviewReceipt,omitempty"`
	ReviewInterrupted bool                      `json:"reviewInterrupted,omitempty"`
	Status            string                    `json:"status"`
	ExitCode          int                       `json:"exitCode,omitempty"`
	NoChanges         bool                      `json:"noChanges,omitempty"`
	PRURL             string                    `json:"prUrl,omitempty"`
	Reason            string                    `json:"reason,omitempty"`
	CompletedAt       time.Time                 `json:"completedAt,omitzero"`

	PendingReviewGate  *githubutil.PendingReviewGate `json:"pendingReviewGate,omitempty"`
	ReviewRequired     bool                          `json:"reviewRequired,omitempty"`
	DraftReviewRefresh bool                          `json:"draftReviewRefresh,omitempty"`
	// Accept older journals without using their unacknowledged review verdicts.
	LegacyReviewClean  bool   `json:"reviewClean,omitempty"`
	LegacyReviewedHead string `json:"reviewedHead,omitempty"`
}
type Engine struct {
	Drain     *restart.Drain
	Now       func() time.Time
	Active    func(Definition) bool
	Store     *Store
	StatePath string
	Enabled   func() bool
	Allowed   func(string) bool
	Fetch     func(context.Context, string, ScanNeeds) ([]Item, error)
	Submit    func(context.Context, Run) (string, error)
	// InputQueued publishes the task receipt while its input waits for capacity.
	InputQueued  func(Run)
	InputMissing func(string) bool
	Status       func(string) Outcome
	// InputReviewRefresh exposes a retry once the app draft's review is stale.
	InputReviewRefresh func(Run) error
	// Reconcile looks for a worker binding. ErrIssueAdmissionPending means a
	// durable issue claim still owns dispatch even without a worker.
	Reconcile func(string) (string, error)
	InspectPR func(context.Context, string, string) (Item, error)
	Merge     func(context.Context, Run) error
	// MergeCooldown shares write reservations with the GitHub merge adapter.
	MergeCooldown *githubutil.Cooldown
	Logf          func(string, ...any)
	TimingLog     tasktiming.Logf

	FinishReview        func(context.Context, githubutil.ReviewReceipt, *githubutil.PendingReviewGate) error
	CheckReviewBase     func(context.Context, githubutil.ReviewReceipt) error
	WakeIssueRecovery   func()
	InspectPRState      func(context.Context, string, string) (Item, error)
	RecordReviewOutcome func(string, Outcome) error
	RecordMerge         func(Run, time.Time) error
	// IssueTaskStopped checks the issue claim for a stopped workflow event ID.
	IssueTaskStopped func(string) bool
	// RecordIssueMerge saves the merge before pruning an issue or app-merged PR activation.
	RecordIssueMerge func(previous Run, pr Item, mergedByApp bool) error
	// MemoryPressure defers background ticks while host memory is exhausted.
	MemoryPressure func() bool

	wakeOnce        sync.Once
	wake            chan struct{}
	tickMu          sync.Mutex
	receiptMu       sync.Mutex
	pendingReceipts []func() error  // guarded by receiptMu
	submitting      map[string]bool // Live input reservations, guarded by mu.
	mu              sync.Mutex
}

var ErrIssueAdmissionPending = errors.New("waiting for issue claim recovery")

var ErrActivationNotFound = errors.New("workflow activation not found")

var ErrTaskCapReached = errors.New("workflow task cap reached; retry when a task completes")

const awaitingReview = "awaiting_review"
const pendingInput = "pending_input"
const waitingForTaskCapacity = "Waiting for workflow task capacity"
const externalMergeReason = "Pull request was merged externally"
const observedIssueMergeReason = "Issue pull request merge observed"

func (e *Engine) load() (State, error) {
	s := State{Version: 2, Observations: map[string]observation{}, Baselines: map[string]bool{}, Runs: []Run{}}
	b, err := os.ReadFile(e.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err = decodeStrict(b, &s); err != nil {
		return s, err
	}
	if s.Version == 1 {
		s.Version = 2
	}
	if s.Version != 2 || s.Observations == nil || s.Baselines == nil {
		return s, fmt.Errorf("unsupported workflow runtime state")
	}
	return s, nil
}
func (e *Engine) Runs() ([]Run, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.load()
	return s.Runs, err
}

// AppMerge returns a confirmed app merge even after its activation is retired.
func (e *Engine) AppMerge(requestID string) (AppMergeReceipt, bool, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.load()
	receipt, ok := s.AppMerges[requestID]
	return receipt, ok, err
}

// RunsAndActivationTimes reads active runs and timing retained after retirement.
func (e *Engine) RunsAndActivationTimes() ([]Run, map[string]time.Time, map[string]time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.load()
	if err != nil {
		return nil, nil, nil, err
	}
	starts := make(map[string]time.Time, len(s.RetryStarts)+len(s.Runs))
	successes := make(map[string]time.Time)
	for key, timestamp := range s.RetryStarts {
		if id, ok := strings.CutPrefix(key, issueSuccessTimePrefix); ok {
			successes[id] = timestamp
		} else {
			starts[key] = timestamp
		}
	}
	for _, run := range s.Runs {
		if run.StartedAt != nil && !run.StartedAt.IsZero() {
			starts[run.ID] = *run.StartedAt
		}
	}
	return s.Runs, starts, successes, nil
}

// ActivationStartedAt includes the saved retry start of a retired activation.
func (e *Engine) ActivationStartedAt(id string) (time.Time, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.load()
	if err != nil {
		return time.Time{}, err
	}
	return s.retryStart(id, time.Time{}), nil
}

// StopIssueTask serializes a durable issue stop with review writeback and merge.
// The claim journal is authoritative so a stop survives a workflow journal error.
func (e *Engine) StopIssueTask(persist func() error) error {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	if err := persist(); err != nil {
		return err
	}
	e.RequestScan()
	return nil
}

// save persists active runs and terminal receipts needed for recovery.
// Keep the caller's slice intact so it can log a terminal transition after saving.
func (e *Engine) save(s State) error {
	active := make([]Run, 0, len(s.Runs))
	for _, run := range s.Runs {
		if run.Item.Kind == "app" && run.Status == "merged" && run.RequestID != "" &&
			run.AppMerge != nil && !run.AppMerge.PendingVerification {
			if s.AppMerges == nil {
				s.AppMerges = make(map[string]AppMergeReceipt)
			}
			s.AppMerges[run.RequestID] = AppMergeReceipt{
				ActivationID: run.ID, PRURL: run.LinkedPRURL(), Head: run.MergeHead, MergedAt: run.MergeCompletionTime(),
			}
		}
		if run.needsReconciliation() || run.FailedInputNoOp() || (run.Status == "failed" && run.Outcome != nil &&
			(run.Outcome.Status == outcomeCheckObservationFailed || run.Outcome.Status == outcomeReviewRetryFailed)) {
			active = append(active, run)
		} else if run.Status != "merged" && run.RequestID != "" && run.StartedAt != nil && !run.StartedAt.IsZero() {
			// Keep the start for explicit retries after the activation is retired.
			if s.RetryStarts == nil {
				s.RetryStarts = make(map[string]time.Time)
			}
			s.RetryStarts[run.ID] = *run.StartedAt
			if run.Item.Kind == "issue" && run.RetryOf != "" {
				if s.RetryParents == nil {
					s.RetryParents = make(map[string]string)
				}
				s.RetryParents[run.ID] = run.RetryOf
			}
		}
	}
	s.Runs = active
	return writeAtomic(e.StatePath, s)
}

// logRun emits only bounded lifecycle reasons. Detailed errors can contain
// repository URLs, paths, or task instructions and remain in the run journal.
func (e *Engine) logRun(r Run, event string, finishedAt, mergedAt time.Time) {
	if e.Logf == nil && e.TimingLog == nil {
		return
	}
	reason := r.Status
	switch r.Reason {
	case "Waiting for checks and merge requirements":
		reason = "merge_requirements"
	case "Waiting for pull request to leave draft":
		reason = "draft_pull_request"
	case "Waiting for requested changes":
		reason = "changes_requested"
	case "Waiting for unresolved review threads":
		reason = "review_threads_pending"
	case "Waiting for successful checks":
		reason = "checks_pending"
	case "Waiting for human approval":
		reason = "approval_pending"
	case "Waiting for pull request head commit":
		reason = "head_missing"
	case "Head changed after merge eligibility; a new review is required", githubutil.ErrReviewHeadChanged.Error():
		reason = "head_changed"
	case githubutil.ErrReviewBaseChanged.Error():
		reason = "draft_base_refresh"
	case "Merge paused: workflow feature, workflow, or repository is disabled":
		reason = "merge_paused"
	case "Workflow changed or was disabled before merge":
		reason = "workflow_changed"
	case "Waiting for a submitted clean review on the current pull request head":
		reason = "review_not_clean"
	case "Waiting for GitHub to confirm the pull request merged":
		reason = "merge_pending"
	case "GitHub merge request is no longer active":
		reason = "merge_request_inactive"
	case "Waiting for the trusted review policy check on the current pull request head":
		reason = "review_check_pending"
	case "Review writeback paused: workflow changed or was disabled":
		reason = "review_writeback_paused"
	case "Pull request merged externally during review", "Pull request was already merged when checks resumed", alreadyMergedReason:
		reason = "external_merge"
	case observedIssueMergeReason:
		reason = "external_merge"
	case externalMergeReason:
		reason = "merge_unconfirmed"
	case "Pull request was already merged when the workflow checked":
		reason = "merge_unconfirmed"
	}
	if strings.HasPrefix(r.Reason, "Merge blocked:") {
		reason = "merge_blocked"
	}
	if strings.HasPrefix(r.Reason, "Review writeback pending:") {
		reason = "review_writeback_pending"
	}
	if !r.GitHubRetryAt.IsZero() {
		reason = "github_rate_limit"
		if r.Reason == mergeWritePaced {
			reason = "github_write_pacing"
		}
	}
	startedAt, durationMS := "unknown", "unknown"
	retryField := ""
	if reason == "github_write_pacing" {
		retryField = " retry_at=" + r.GitHubRetryAt.UTC().Format(time.RFC3339Nano)
	}
	mergeField := ""
	if !mergedAt.IsZero() {
		mergeField = " merged_at=" + mergedAt.UTC().Format(time.RFC3339Nano)
	}
	var start time.Time
	if r.StartedAt != nil && !r.StartedAt.IsZero() {
		start = *r.StartedAt
		startedAt = start.UTC().Format(time.RFC3339Nano)
	}
	if terminal(r.Status) {
		if r.Status == "merged" && r.Reason != "Pull request merged" {
			tasktiming.Start(r.timingAttempt(), "observed-merge-"+r.ID, tasktiming.Merge, time.Time{}).
				End(mergedAt).Write(e.TimingLog, r.RequestID)
		}
		total := tasktiming.Start(r.timingAttempt(), "total-"+r.ID, tasktiming.WorkflowTotal, start).End(finishedAt)
		if !start.IsZero() && !mergedAt.IsZero() && mergedAt.Before(start) {
			// GitHub may report a merge that predates this activation.
			var zero int64
			total.WallMS = &zero
		}
		if total.WallMS != nil {
			durationMS = strconv.FormatInt(*total.WallMS, 10)
		}
		total.Write(e.TimingLog, r.RequestID)
	}
	if e.Logf != nil {
		e.Logf("workflow event=%s workflow_id=%q run_id=%q request_id=%q started_at=%s%s status=%s reason=%s duration_ms=%s%s", event, r.Workflow.ID, r.ID, r.RequestID, startedAt, mergeField, r.Status, reason, durationMS, retryField)
	}
}
func (e *Engine) Preview(ctx context.Context, w Definition) ([]Decision, error) {
	if err := w.Validate(); err != nil {
		return nil, err
	}
	if !e.Allowed(w.Repository) {
		return nil, fmt.Errorf("repository is disabled in Settings")
	}
	if IsInputEvent(w.Trigger.Event) {
		return []Decision{{Item: Item{Repository: w.Repository, Kind: "app", Title: "In-app submission"}, Matches: true, Reason: "Runs when this repository receives a " + strings.TrimPrefix(w.Trigger.Event, "app.") + " submission; without an enabled override, configuration defaults apply"}}, nil
	}
	if w.Trigger.Event == "schedule" {
		return []Decision{{Item: Item{Repository: w.Repository, Kind: "schedule", Title: "Scheduled repository task"}, Matches: true, Reason: fmt.Sprintf("Runs every %g hours while enabled; no GitHub event is required", w.Trigger.IntervalHours)}}, nil
	}
	var needs ScanNeeds
	needs.include(w)
	items, err := e.Fetch(githubutil.WithCaller(ctx, "workflow_preview"), w.Repository, needs)
	kind := strings.Split(w.Trigger.Event, ".")[0]
	var partial *issueSnapshotError
	if kind == "issue" && errors.As(err, &partial) {
		return nil, fmt.Errorf("incomplete GitHub issue discovery: %w", err)
	}
	if !usableSnapshot(kind, err) {
		return nil, err
	}
	out := []Decision{}
	for _, i := range items {
		if i.Kind != kind {
			continue
		}
		ok, reason := Match(w, i)
		out = append(out, Decision{i, ok, reason})
	}
	return out, nil
}

func usableSnapshot(kind string, err error) bool {
	var issue *issueSnapshotError
	var pr *pullRequestSnapshotError
	if errors.As(err, &pr) {
		return kind == "issue"
	}
	return err == nil || errors.As(err, &issue)
}

func (e *Engine) wakeChannel() chan struct{} {
	e.wakeOnce.Do(func() { e.wake = make(chan struct{}, 1) })
	return e.wake
}

// RequestScan queues a normal polling cycle without interrupting one in progress.
func (e *Engine) RequestScan() {
	select {
	case e.wakeChannel() <- struct{}{}:
	default:
	}
}

func (e *Engine) Run(ctx context.Context) {
	timer := time.NewTicker(30 * time.Second)
	defer timer.Stop()
	retry := time.NewTimer(0)
	retry.Stop()
	defer retry.Stop()
	retryOnly := false
	for ctx.Err() == nil {
		if e.Drain.Wait(ctx) != nil {
			return
		}
		if err := e.tick(ctx, retryOnly); err != nil && e.Logf != nil {
			var rate *githubutil.RateLimitError
			if errors.As(err, &rate) {
				e.Logf("workflow status=waiting reason=github_rate_limit retry_at=%s", rate.RetryAt.UTC().Format(time.RFC3339))
			} else {
				e.Logf("workflow status=error err=%q", err)
			}
		}
		wake := e.wakeChannel()
		var retryWake <-chan time.Time
		if at := e.nextMergeRetry(); !at.IsZero() {
			// Back off if an overdue retry could not advance the journal.
			delay := at.Sub(e.now())
			if delay <= 0 {
				if !retryOnly {
					retryOnly = true
					continue
				}
				delay = time.Second
				// Keep discovery queued until the overdue retry advances.
				wake = nil
			}
			retry.Reset(delay)
			retryWake = retry.C
		}
		retryOnly = false
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		case <-wake:
		case <-retryWake:
			retryOnly = true
		}
		retry.Stop()
	}
}

func (r Run) pacedMerge() bool {
	return r.mergeRetry() && r.Reason == mergeWritePaced
}

func (r Run) mergeRetry() bool {
	return r.Status == "waiting" && r.Workflow.Merge.Enabled && !r.MergeRequested && !r.GitHubRetryAt.IsZero()
}

func (e *Engine) nextMergeRetry() time.Time {
	return e.nextMergeRetryMatching(nil)
}

func (e *Engine) nextMergeRetryMatching(match func(Run) bool) time.Time {
	if e.MemoryPressure != nil && e.MemoryPressure() {
		return time.Time{}
	}
	var earliest time.Time
	runs, _ := e.Runs()
	for _, r := range runs {
		if r.mergeRetry() && (match == nil || match(r)) && (earliest.IsZero() || r.GitHubRetryAt.Before(earliest)) {
			earliest = r.GitHubRetryAt
		}
	}
	return earliest
}

func (e *Engine) Tick(ctx context.Context) error {
	return e.tick(ctx, false)
}

func (e *Engine) tick(ctx context.Context, retryOnly bool) error {
	e.tickMu.Lock()
	defer e.tickMu.Unlock()
	done := e.Drain.Begin("workflow")
	if done == nil {
		return nil
	}
	defer done()
	return e.tickLocked(ctx, retryOnly)
}

// Worker completions can race a tick. Retain failed writes until a scan
// persists them, before allowing any further workflow actions.
func (e *Engine) checkpointReceipt(reason string, persist func(*State) error) error {
	e.receiptMu.Lock()
	defer e.receiptMu.Unlock()
	err := e.transaction(persist)
	if err != nil && e.Drain != nil && !errors.Is(err, ErrActivationNotFound) {
		done := e.Drain.Continue(reason)
		e.pendingReceipts = append(e.pendingReceipts, func() error {
			if err := e.transaction(persist); err != nil {
				return err
			}
			done()
			return nil
		})
	}
	return err
}

func (e *Engine) flushReceipts() error {
	e.receiptMu.Lock()
	defer e.receiptMu.Unlock()
	for len(e.pendingReceipts) > 0 {
		if err := e.pendingReceipts[0](); err != nil {
			return err
		}
		e.pendingReceipts[0] = nil
		e.pendingReceipts = e.pendingReceipts[1:]
	}
	return nil
}

func (e *Engine) tickLocked(ctx context.Context, retryOnly bool) error {
	if err := e.flushReceipts(); err != nil {
		return err
	}
	if e.MemoryPressure != nil && e.MemoryPressure() {
		return nil
	}
	if e.MergeCooldown != nil {
		ctx = githubutil.WithWriteReservation(ctx, "")
	}
	featureEnabled := e.Enabled()
	d, err := e.Store.Load()
	if err != nil {
		return err
	}
	e.mu.Lock()
	s, err := e.load()
	var runs []Run
	for _, r := range s.Runs {
		// A checkpointed merge only has local receipt work left. Honor its
		// retry delay on normal discovery ticks as well as retry-only ticks.
		if r.mergeRetry() && (r.ObservedMerge != nil || r.AppMerge != nil && !r.AppMerge.PendingVerification) && e.now().Before(r.GitHubRetryAt) {
			continue
		}
		if !e.submitting[r.ID] && r.needsReconciliation() && (!retryOnly || r.mergeRetry() && !e.now().Before(r.GitHubRetryAt)) {
			runs = append(runs, r)
		}
	}
	e.mu.Unlock()
	if err != nil {
		return err
	}
	definitions := map[string]Definition{}
	for _, w := range d.Workflows {
		definitions[w.ID] = w
	}
	// Retry existing paced merges before ordinary work can compete for the slot.
	priorities := e.MergeCooldown.WriteReservationPriorities()
	slices.SortStableFunc(runs, func(a, b Run) int {
		switch {
		case a.mergeRetry() && b.mergeRetry():
			return cmp.Or(a.GitHubRetryAt.Compare(b.GitHubRetryAt), cmp.Compare(priorities[b.ID], priorities[a.ID]))
		case a.mergeRetry():
			return -1
		case b.mergeRetry():
			return 1
		default:
			return 0
		}
	})
	var errs []error
	attempted := make(map[string]bool)
	for _, r := range runs {
		if e.Drain.Closed() || ctx.Err() != nil || e.MemoryPressure != nil && e.MemoryPressure() {
			return errors.Join(errs...)
		}
		// A merge already attempted in this tick may now have a new deadline.
		// Bound preflight even for a due merge when another retry must resume.
		runCtx := ctx
		cancel := func() {}
		now := e.now()
		due := r.mergeRetry() && !now.Before(r.GitHubRetryAt)
		at := e.nextMergeRetryMatching(func(other Run) bool {
			return !due || other.ID != r.ID && (attempted[other.ID] || other.GitHubRetryAt.After(now))
		})
		if !at.IsZero() {
			delay := at.Sub(e.now())
			if delay <= 0 {
				e.RequestScan()
				return errors.Join(errs...)
			}
			runCtx, cancel = context.WithTimeout(ctx, delay)
		}
		w, exists := definitions[r.Workflow.ID]
		err := e.reconcileRun(runCtx, ctx, r, w, exists, featureEnabled, at)
		attempted[r.ID] = true
		yieldErr := runCtx.Err()
		cancel()
		if err != nil && !errors.Is(err, yieldErr) {
			errs = append(errs, err)
			if due && yieldErr == nil {
				// Receipt persistence can fail after the merge was confirmed.
				// Give other runs a turn while preserving this run's checkpoint.
				backoffErr := e.transaction(func(state *State) error {
					current := state.run(r.ID)
					if current == nil || !current.mergeRetry() || !current.GitHubRetryAt.Equal(r.GitHubRetryAt) {
						return errJournalUnchanged
					}
					current.GitHubRetryAt = e.now().Add(30 * time.Second)
					return nil
				})
				if backoffErr != nil {
					errs = append(errs, backoffErr)
				}
			}
		}
		if yieldErr != nil {
			if ctx.Err() == nil {
				e.RequestScan()
			}
			return errors.Join(errs...)
		}
	}
	if retryOnly {
		return errors.Join(errs...)
	}
	// Discovery can wait on the same write coordinator. Yield it when a
	// paced merge is due so it cannot hold up the retry.
	scanCtx := ctx
	if at := e.nextMergeRetry(); !at.IsZero() {
		var cancel context.CancelFunc
		scanCtx, cancel = context.WithTimeout(ctx, at.Sub(e.now()))
		defer func() {
			if scanCtx.Err() != nil && ctx.Err() == nil {
				e.RequestScan()
			}
			cancel()
		}()
	}
	type snapshot struct {
		items []Item
		err   error
	}
	type scanKey struct{ repository, actionWorkflow string }
	needsByRepo := map[string]ScanNeeds{}
	for _, w := range d.Workflows {
		if w.Enabled && (strings.HasPrefix(w.Trigger.Event, "issue.") || strings.HasPrefix(w.Trigger.Event, "pr.")) {
			key := strings.ToLower(w.Repository)
			needs := needsByRepo[key]
			needs.include(w)
			needsByRepo[key] = needs
		}
	}
	cache := map[scanKey]snapshot{}
	reportedErrors := map[scanKey]bool{}
	for _, w := range d.Workflows {
		if e.Drain.Closed() || scanCtx.Err() != nil || e.MemoryPressure != nil && e.MemoryPressure() {
			break
		}
		if !featureEnabled || !w.Enabled || !e.Allowed(w.Repository) {
			continue
		}
		if IsInputEvent(w.Trigger.Event) {
			continue
		}
		if w.Trigger.Event == "schedule" {
			if err := e.tickSchedule(ctx, w, d.DefaultExecution.compose(w), s); err != nil {
				return err
			}
			continue
		}
		key := strings.ToLower(w.Repository)
		needs := needsByRepo[key]
		action := w.Trigger.Event == ActionFailedEvent
		if action {
			needs = ScanNeeds{}
			needs.include(w)
		}
		source := scanKey{repository: key, actionWorkflow: needs.ActionWorkflow}
		fetched, ok := cache[source]
		if !ok {
			fetched.items, fetched.err = e.Fetch(scanCtx, w.Repository, needs)
			if scanCtx.Err() != nil {
				break
			}
			cache[source] = fetched
		}
		kind := strings.Split(w.Trigger.Event, ".")[0]
		if fetched.err != nil && !reportedErrors[source] {
			errs = append(errs, fetched.err)
			reportedErrors[source] = true
		}
		if !usableSnapshot(kind, fetched.err) {
			continue
		}
		if !e.StillEnabled(w) {
			continue
		}
		observationPrefix := w.ID + ":" + w.ExecutionPolicyHash() + ":"
		var partial *issueSnapshotError
		partialIssueSnapshot := kind == "issue" && errors.As(fetched.err, &partial)
		items := fetched.items
		if kind == "issue" {
			// Issue submissions reserve remotely before reaching the worker queue.
			// Keep the shared repository snapshot in its original order.
			items = slices.Clone(items)
			slices.SortStableFunc(items, func(a, b Item) int {
				aRank := config.GitHubIssuePriorityRank(config.GitHubIssuePriority(a.Labels))
				bRank := config.GitHubIssuePriorityRank(config.GitHubIssuePriority(b.Labels))
				return cmp.Compare(bRank, aRank)
			})
		}
		seen := make(map[string]bool, len(items))
		for _, i := range items {
			if e.Drain.Closed() || scanCtx.Err() != nil {
				return errors.Join(errs...)
			}
			if i.Kind != kind {
				continue
			}
			entity := fmt.Sprintf("%s#%d", key, i.Number)
			if action {
				entity = fmt.Sprintf("%s/actions/runs/%d", key, i.ActionRunID)
			}
			obsKey := observationPrefix + entity
			seen[obsKey] = true
			old := s.Observations[obsKey]
			match, reason := Match(w, i)
			fingerprint := ""
			if match {
				fingerprint = w.Trigger.Event
			}
			if action {
				// Run IDs survive reruns. Retain the highest observed failed
				// attempt across queued/successful states and polling-window changes.
				priorAttempt, _ := strconv.Atoi(old.Fingerprint)
				if !match || i.ActionRunAttempt <= priorAttempt {
					continue
				}
				fingerprint = strconv.Itoa(i.ActionRunAttempt)
			}
			if old.Fingerprint == fingerprint {
				continue
			}
			// Keep observing a match becoming false while work is active. Only
			// defer admission of a new match, otherwise a later false-to-true
			// transition is lost permanently when the current task finishes.
			old.Fingerprint = fingerprint
			old.Generation++
			if !match {
				s.Observations[obsKey] = old
				continue
			}
			now := e.now()
			r := Run{ID: digest([]any{obsKey, fingerprint, old.Generation}), Workflow: w, Execution: d.DefaultExecution.compose(w), Item: i, Status: "dispatching", Reason: reason, StartedAt: &now, UpdatedAt: now}
			reserved := false
			err := e.transaction(func(current *State) error {
				admissionErr := e.checkTaskCap(current, w.ID)
				if admissionErr != nil && !errors.Is(admissionErr, ErrTaskCapReached) {
					return admissionErr
				}
				if admissionErr != nil || current.busy(i) {
					// Keep deferred failures even if a later successful rerun
					// removes the failure from the polling window.
					if action {
						current.Observations[obsKey] = old
						r.Status = "pending_action"
						current.Runs = append(current.Runs, r)
						return nil
					}
					return errJournalUnchanged
				}
				current.Observations[obsKey] = old
				current.Runs = append(current.Runs, r)
				reserved = true
				return nil
			})
			if err != nil {
				return err
			}
			if !reserved {
				if action {
					s.Observations[obsKey] = old
				}
				continue
			}
			s.Observations[obsKey] = old
			if err := e.submitWhileRetryingMerges(ctx, r); err != nil {
				if !errors.Is(err, ErrIssueAdmissionPending) {
					return err
				}
				errs = append(errs, err)
			}
		}
		if partialIssueSnapshot {
			// A partial snapshot cannot establish that a missing issue closed.
			continue
		}
		if !action {
			// The issue/PR snapshot contains every open item. Record closed
			// items as non-matches so reopening can activate again.
			for obsKey, old := range s.Observations {
				if strings.HasPrefix(obsKey, observationPrefix) && !seen[obsKey] && old.Fingerprint != "" {
					old.Fingerprint = ""
					old.Generation++
					s.Observations[obsKey] = old
				}
			}
		}
	}
	// Only the tick coordinator writes observations.
	if err := e.transaction(func(current *State) error {
		current.Observations = s.Observations
		return nil
	}); err != nil {
		return err
	}
	return errors.Join(errs...)
}

func (s *State) run(id string) *Run {
	for n := range s.Runs {
		if s.Runs[n].ID == id {
			return &s.Runs[n]
		}
	}
	return nil
}

func (s *State) busy(item Item) bool {
	for _, run := range s.Runs {
		if run.Status != "pending_action" && run.Status != pendingInput && run.Status != awaitingReview && !terminal(run.Status) && strings.EqualFold(run.Item.Repository, item.Repository) &&
			run.Item.Number == item.Number && run.Item.ActionRunID == item.ActionRunID {
			return true
		}
	}
	return false
}

// checkTaskCap runs inside the journal transaction, before any worker or claim
// is submitted. Read the saved cap so a scan or retry cannot use an older limit.
func (e *Engine) checkTaskCap(s *State, workflowID string) error {
	doc, err := e.Store.Load()
	if err != nil {
		return err
	}
	for _, w := range doc.Workflows {
		if w.ID != workflowID {
			continue
		}
		limit := w.taskLimit()
		active := 0
		for _, run := range s.Runs {
			if run.Workflow.ID != workflowID || terminal(run.Status) || run.Status == "pending_action" || run.Status == pendingInput {
				continue
			}
			if run.Item.Kind == "app" && run.Outcome != nil && run.Outcome.Status == "failed" {
				continue
			}
			// Parked review runs that need a new worker release their slot so
			// a retry can reserve it. Pending automatic writeback still owns it.
			if run.Status == awaitingReview && (run.Outcome == nil || run.Outcome.PendingReviewGate == nil) {
				continue
			}
			active++
			if active >= limit {
				return ErrTaskCapReached
			}
		}
		break
	}
	return nil
}

var errJournalUnchanged = errors.New("no workflow journal update")

// transaction reloads the last committed journal. Callbacks only modify local state.
func (e *Engine) transaction(change func(*State) error) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	s, err := e.load()
	if err != nil {
		return err
	}
	if err := change(&s); err != nil {
		if err == errJournalUnchanged {
			return nil
		}
		return err
	}
	return e.save(s)
}

func (e *Engine) submitReserved(ctx context.Context, r Run) error {
	e.logRun(r, "dispatch", time.Time{}, time.Time{})
	var request string
	var submitErr error
	if !e.StillEnabled(r.Workflow) {
		submitErr = errors.New("workflow changed or was disabled before submission")
	} else {
		request, submitErr = e.Submit(ctx, r)
	}
	if err := e.finishSubmission(r.ID, request, submitErr); err != nil {
		return err
	}
	if r.Input != nil && submitErr != nil {
		e.logInputFailure(r, submitErr.Error())
	}
	if errors.Is(submitErr, ErrIssueAdmissionPending) {
		return submitErr
	}
	return nil
}

// submitWhileRetryingMerges runs under tickMu. Only merge retries can run
// alongside this submission, preserving discovery and admission order.
func (e *Engine) submitWhileRetryingMerges(ctx context.Context, r Run) error {
	at := e.nextMergeRetry()
	if at.IsZero() {
		return e.submitReserved(ctx, r)
	}
	submitted := make(chan error, 1)
	go func() { submitted <- e.submitReserved(ctx, r) }()
	var retryErr error
	delay := at.Sub(e.now())
	for {
		timer := time.NewTimer(delay)
		select {
		case err := <-submitted:
			timer.Stop()
			return errors.Join(retryErr, err)
		case <-ctx.Done():
			timer.Stop()
			return errors.Join(retryErr, <-submitted)
		case <-timer.C:
			if err := e.tickLocked(ctx, true); err != nil {
				retryErr = errors.Join(retryErr, err)
			}
		}
		at = e.nextMergeRetry()
		if at.IsZero() {
			return errors.Join(retryErr, <-submitted)
		}
		delay = at.Sub(e.now())
		if delay <= 0 {
			delay = time.Second
		}
	}
}

func (e *Engine) finishSubmission(id, request string, submitErr error) error {
	var result Run
	err := e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil {
			return ErrActivationNotFound
		}
		r.RequestID = request
		r.UpdatedAt = e.now()
		r.Status = "running"
		if errors.Is(submitErr, ErrIssueAdmissionPending) {
			r.Status = "pending_issue"
			r.Reason = submitErr.Error()
		} else if submitErr != nil && r.Outcome == nil {
			// A worker may already have recorded completion before submit returns.
			r.Status = "failed"
			r.PRURL = ""
			r.Reason = "Submission failed: " + submitErr.Error()
		}
		if submitErr == nil && request != "" && r.RetryOf != "" {
			if prior := s.run(r.RetryOf); prior != nil && prior.RequestID == request && prior.Workflow.ID == r.Workflow.ID {
				prior.Status, prior.Reason = "completed", "Superseded by same-task retry"
				// Keep an outstanding wait when retiring the prior run. The
				// worker can record its acceptance before or after submission returns.
				r.TimingWait = prior.TimingWait
				if end := r.timingWaitAcceptedAt(r.Outcome); !end.IsZero() {
					r.closeTimingWait(e.TimingLog, end)
				}
			}
		}
		result = *r
		return nil
	})
	if err == nil {
		e.logRun(result, "submission", result.UpdatedAt, time.Time{})
	}
	return err
}

func sameOutcome(a, b *Outcome) bool { return reflect.DeepEqual(a, b) }

func (e *Engine) reconcileRun(ctx, tickCtx context.Context, original Run, w Definition, exists, featureEnabled bool, yieldAt time.Time) error {
	r := original
	retryNotDue := false
	quotaWait := false
	mergeYielded := false
	reviewWriteDeferred := false
	if e.MergeCooldown != nil {
		defer func() {
			gateAbandoned := terminal(r.Status) || r.Outcome == nil || r.Outcome.PendingReviewGate == nil
			if original.Outcome != nil && original.Outcome.PendingReviewGate != nil &&
				(gateAbandoned || !retryNotDue && !reviewWriteDeferred && ctx.Err() == nil) {
				e.MergeCooldown.CancelParkedWrites(r.ID)
				e.MergeCooldown.ReviewInstallation().CancelParkedWrites(r.ID)
			}
			switch {
			case mergeYielded:
				e.MergeCooldown.DelayWriteReservation(r.ID, r.GitHubRetryAt)
			case retryNotDue || r.pacedMerge():
			case quotaWait && r.mergeRetry() && r.AppMerge == nil:
				e.MergeCooldown.DelayWriteReservation(r.ID, r.GitHubRetryAt)
			default:
				e.MergeCooldown.CancelWriteReservation(r.ID)
			}
		}()
	}
	// A worker can resume or complete while a poll is reconciling the run.
	// Live submissions are excluded from the tick snapshot.
	expected := original
	stale := false
	var mergedPR Item
	mergedByApp := false
	recordIssueReceipt := func() bool { return r.Item.Kind == "issue" || (r.Item.Kind == "pr" && mergedByApp) }
	// The issue claim and workflow journal are separate writes. Preserve the
	// GitHub result and the prior review state before updating the claim.
	checkpointMerge := func(receipt *mergeReceipt, byApp bool) error {
		persist := func(s *State) error {
			current := s.run(r.ID)
			if current == nil || current.RequestID != expected.RequestID ||
				(current.LinkedPRURL() != "" && !strings.EqualFold(current.LinkedPRURL(), r.PRURL)) {
				stale = true
				return errJournalUnchanged
			}
			current.PRURL, expected.PRURL = r.PRURL, r.PRURL
			if r.Outcome != nil && r.Outcome.ReviewInterrupted && sameOutcome(current.Outcome, expected.Outcome) {
				current.Outcome = r.Outcome
				expected.Outcome = r.Outcome
			}
			if !receipt.PendingVerification {
				completedAt := current.MergeCompletionTime()
				if completedAt.IsZero() {
					completedAt = receipt.MergedAt
				}
				if completedAt.IsZero() {
					completedAt = e.now()
				}
				current.MergeCompletedAt, r.MergeCompletedAt = completedAt, completedAt
			}
			if byApp {
				current.AppMerge = receipt
			} else {
				current.ObservedMerge = receipt
			}
			return nil
		}
		return e.checkpointReceipt("merge_receipt", persist)
	}
	commit := func(finishedAt time.Time) error {
		return e.transaction(func(s *State) error {
			current := s.run(r.ID)
			if current == nil || !sameOutcome(current.Outcome, expected.Outcome) || current.Status != expected.Status ||
				current.RequestID != expected.RequestID || current.PRURL != expected.PRURL || !reflect.DeepEqual(current.TimingWait, expected.TimingWait) ||
				current.TimingChecksResumed != expected.TimingChecksResumed || current.InputForgotten != expected.InputForgotten ||
				current.InputWaiting != expected.InputWaiting || current.InputAttempt != expected.InputAttempt || (current.Input == nil) != (expected.Input == nil) {
				stale = true
				return errJournalUnchanged
			}
			if r.Status == "merged" && recordIssueReceipt() {
				previous := *current
				if r.Outcome != nil && r.Outcome.ReviewInterrupted {
					previous.Outcome = r.Outcome
				}
				if err := e.recordIssueMerge(previous, r.PRURL, mergedPR, mergedByApp); err != nil {
					return err
				}
			}
			*current = r
			if r.Status == "merged" {
				s.retireIssueRetryFailures(r)
			}
			if r.Status == "succeeded" && r.Item.Kind == "issue" && r.RequestID != "" && !finishedAt.IsZero() {
				// The terminal run is retired by save. Keep its measured finish
				// beside the activation start used by the retained issue task.
				if s.RetryStarts == nil {
					s.RetryStarts = make(map[string]time.Time)
				}
				s.RetryStarts[issueSuccessTimePrefix+r.ID] = finishedAt
			}
			expected = r
			return nil
		})
	}
	var mergedAt, actionStarted, workerFinishedAt time.Time
	var workerFinalStatus string
	finish := func() error {
		r.UpdatedAt = e.now()
		var finishedAt time.Time
		if r.Status == workerFinalStatus {
			finishedAt = workerFinishedAt
		}
		if r.Status == "merged" {
			if mergedAt.IsZero() {
				mergedAt = mergedPR.MergedAt
			}
			r.GitHubRetryAt = time.Time{}
			if (recordIssueReceipt() || (r.Item.Kind == "app" && mergedByApp)) && original.ObservedMerge == nil &&
				(original.AppMerge == nil || original.AppMerge.PendingVerification) {
				receipt := &mergeReceipt{Title: mergedPR.Title, MergedAt: mergedPR.MergedAt}
				if err := checkpointMerge(receipt, mergedByApp); err != nil || stale {
					return err
				}
				if mergedByApp && r.Item.Kind == "app" {
					r.AppMerge = receipt
				}
			}
		}
		if !mergedAt.IsZero() {
			finishedAt = mergedAt
		} else if terminal(r.Status) && finishedAt.IsZero() {
			finishedAt = r.UpdatedAt
		}
		waitEnd := actionStarted
		if waitEnd.IsZero() {
			waitEnd = finishedAt
		}
		closedWait, openedWait := e.updateTimingWait(&r, waitEnd)
		if err := commit(finishedAt); err != nil {
			return err
		}
		if !stale {
			e.writeTimingWait(r.RequestID, closedWait, openedWait)
		}
		if !stale && r.Status == "merged" && e.RecordMerge != nil {
			if err := e.RecordMerge(r, mergedAt); err != nil {
				return fmt.Errorf("record confirmed workflow merge: %w", err)
			}
		}
		if !stale && (original.Status != r.Status || original.Reason != r.Reason ||
			(r.Reason == mergeWritePaced && !original.GitHubRetryAt.Equal(r.GitHubRetryAt))) {
			e.logRun(r, "transition", finishedAt, mergedAt)
		}
		return nil
	}
	waitForQuota := func(err error) bool {
		var rate *githubutil.RateLimitError
		if !errors.As(err, &rate) {
			return false
		}
		quotaWait = true
		r.GitHubRetryAt = rate.RetryAt
		r.Reason = "Waiting for GitHub quota. " + rate.Error()
		return true
	}
	refreshDraftReview := func(reason string) error {
		outcome := *r.Outcome
		outcome.Status = OutcomeReviewPending
		outcome.Reason = reason
		outcome.ReviewReceipt = nil
		outcome.PendingReviewGate = nil
		outcome.DraftReviewRefresh = true
		r.Status, r.Reason = awaitingReview, outcome.Reason
		r.Outcome, r.MergeHead = &outcome, ""
		if r.Item.Kind == "app" {
			r.Status, outcome.Status = "failed", "failed"
			if err := finish(); err != nil || stale {
				return err
			}
			if e.InputReviewRefresh != nil {
				return e.InputReviewRefresh(r)
			}
			return nil
		}
		if err := finish(); err != nil {
			return err
		}
		if !stale && e.WakeIssueRecovery != nil {
			e.WakeIssueRecovery()
		}
		return nil
	}
	checkDraftReviewBase := func(i Item, receipt *githubutil.ReviewReceipt) error {
		if !r.isDraftHandoff(receipt) {
			return nil
		}
		// Legacy handoff receipts have no proof of which base was reviewed.
		if receipt.Base == "" || receipt.BaseBranch == "" ||
			(i.BaseBranch != "" && i.BaseBranch != receipt.BaseBranch) {
			return githubutil.ErrReviewBaseChanged
		}
		if e.CheckReviewBase != nil {
			return e.CheckReviewBase(ctx, *receipt)
		}
		return nil
	}
	inspectState := e.InspectPRState
	if inspectState == nil {
		inspectState = e.InspectPR
	}
	if r.AppMerge != nil && !r.AppMerge.PendingVerification {
		mergedPR = Item{Title: r.AppMerge.Title, MergedAt: r.AppMerge.MergedAt}
		mergedByApp = true
		if mergedPR.MergedAt.IsZero() && e.InspectPR != nil {
			observed, err := e.InspectPR(ctx, r.Item.Repository, r.PRURL)
			if err != nil {
				return err
			}
			if observed.Merged && !observed.MergedAt.IsZero() {
				mergedPR.MergedAt = observed.MergedAt
				if observed.Title != "" {
					mergedPR.Title = observed.Title
				}
				if err := checkpointMerge(&mergeReceipt{Title: mergedPR.Title, MergedAt: mergedPR.MergedAt}, true); err != nil || stale {
					return err
				}
			}
		}
		r.Status, r.Reason = "merged", "Pull request merged"
		return finish()
	}
	if r.ObservedMerge != nil {
		mergedPR = Item{Title: r.ObservedMerge.Title, MergedAt: r.ObservedMerge.MergedAt}
		r.Status, r.Reason = "merged", observedIssueMergeReason
		return finish()
	}
	if r.Item.Kind == "issue" && r.Outcome != nil && r.Outcome.ReviewInterrupted && r.LinkedPRURL() != "" {
		r.PRURL = r.LinkedPRURL()
		r.Status, r.Reason = "merged", observedIssueMergeReason
		if r.AppMerge != nil {
			mergedPR.Title, mergedByApp = r.AppMerge.Title, true
			r.Reason = "Pull request merged"
		}
		return finish()
	}
	if r.Item.Kind == "issue" && e.IssueTaskStopped != nil && e.IssueTaskStopped(r.ID) {
		r.Status, r.Reason = "failed", "Task was stopped by operator"
		r.Outcome = nil
		r.GitHubRetryAt = time.Time{}
		return finish()
	}
	active := featureEnabled && exists && w.Enabled && e.Allowed(w.Repository) && e.Allowed(r.Item.Repository)
	if !e.now().Before(r.GitHubRetryAt) {
		if r.mergeRetry() && e.MergeCooldown != nil {
			e.MergeCooldown.HoldWriteReservation(r.ID)
		}
		r.GitHubRetryAt = time.Time{}
	} else if active {
		retryNotDue = true
		return nil
	}
	if r.MergeRequested {
		inspect := e.InspectPRState
		if inspect == nil {
			inspect = e.InspectPR
		}
		if inspect == nil || !e.Allowed(r.Item.Repository) {
			return nil
		}
		state, err := inspect(ctx, r.Item.Repository, r.PRURL)
		if err != nil {
			waitForQuota(err)
			return errors.Join(err, finish())
		}
		switch {
		case state.Merged:
			mergedPR, mergedByApp = state, true
			if mergedPR.Title == "" && r.AppMerge != nil {
				mergedPR.Title = r.AppMerge.Title
			}
			r.Status, r.Reason = "merged", "Pull request merged"
		case !state.Open:
			r.Status, r.Reason = "completed", "Pull request closed"
		case state.MergeRequestInactive:
			r.MergeRequested, r.AppMerge = false, nil
			r.Reason = "GitHub merge request is no longer active"
		default:
			r.Reason = "Waiting for GitHub to confirm the pull request merged"
		}
		return finish()
	}
	if r.AppMerge != nil {
		if !active {
			return nil
		}
		i, err := e.InspectPR(ctx, r.Item.Repository, r.PRURL)
		if err != nil {
			waitForQuota(err)
			return errors.Join(err, finish())
		}
		if i.Merged {
			mergedPR, mergedByApp = i, true
			if mergedPR.Title == "" {
				mergedPR.Title = r.AppMerge.Title
			}
			r.Status, r.Reason = "merged", "Pull request merged"
		} else {
			r.AppMerge = nil
		}
		return finish()
	}
	// Bound inputs already hold a workflow slot. Only a positive pre-execution
	// marker permits replay; old journals and interrupted workers lack one.
	if r.InputWaiting && r.Input != nil && r.RequestID != "" && r.Outcome == nil && r.LinkedPRURL() == "" &&
		(r.Status == "running" || r.Status == "dispatching") && e.InputMissing != nil && e.InputMissing(r.RequestID) {
		// Recheck the current definition, but submit with the policy captured at acceptance.
		if !active || !strings.EqualFold(w.Repository, r.Workflow.Repository) || !e.StillEnabled(w) {
			return nil
		}
		r.Status, r.InputAttempt = "dispatching", ""
		if err := finish(); err != nil || stale {
			return err
		}
		// Keep the reservation recoverable if enqueue fails before binding.
		request, err := e.Submit(tickCtx, r)
		if err != nil {
			return err
		}
		return e.finishSubmission(r.ID, request, nil)
	}
	if r.Status == "pending_action" || r.Status == pendingInput {
		if r.Status == pendingInput {
			if e.InputQueued != nil {
				e.InputQueued(r)
			}
			if !exists || r.Workflow.ExecutionPolicyHash() != w.ExecutionPolicyHash() {
				r.Status, r.Reason = "failed", "Workflow changed before queued submission"
				if err := finish(); err != nil {
					return err
				}
				if !stale {
					e.logInputFailure(r, r.Reason)
				}
				return nil
			}
			if !active {
				return nil
			}
		} else if !active || !e.StillEnabled(r.Workflow) {
			r.Status, r.Reason = "completed", "Workflow changed or was disabled before queued repair"
			return finish()
		}
		reserved := false
		if err := e.transaction(func(s *State) error {
			current := s.run(r.ID)
			if current == nil || current.Status != r.Status || (r.Input == nil && s.busy(r.Item)) {
				return errJournalUnchanged
			}
			if err := e.checkTaskCap(s, r.Workflow.ID); err != nil {
				if errors.Is(err, ErrTaskCapReached) {
					return errJournalUnchanged
				}
				return err
			}
			current.Status = "dispatching"
			current.UpdatedAt = e.now()
			r = *current
			reserved = true
			return nil
		}); err != nil {
			return err
		}
		if reserved {
			// Once dispatch is journaled, use the parent context so a merge
			// retry deadline cannot turn a queued submission into a failure.
			return e.submitWhileRetryingMerges(tickCtx, r)
		}
		return nil
	}
	if r.Status == "dispatching" || r.Status == "pending_issue" {
		if r.RequestID == "" && (r.Input == nil || r.RetryOf != "") && e.Reconcile != nil {
			requestID, err := e.Reconcile(r.ID)
			if errors.Is(err, ErrIssueAdmissionPending) {
				if r.Outcome == nil {
					r.Reason = ErrIssueAdmissionPending.Error()
					return finish()
				}
			} else if err != nil {
				return fmt.Errorf("reconcile workflow activation %s: %w", r.ID, err)
			}
			r.RequestID = requestID
		}
		if r.RequestID == "" && r.Outcome == nil {
			if r.Status == "dispatching" || r.Status == "pending_issue" {
				switch {
				case r.Input != nil && r.RetryOf == "":
					r.Status, r.Reason = pendingInput, waitingForTaskCapacity
					if err := finish(); err != nil {
						return err
					}
					e.RequestScan()
					return nil
				case e.Reconcile != nil:
					// Keep the observed event consumed. With no worker or claim,
					// the abandoned reservation must release its slot.
					r.Status, r.Reason, r.PRURL = "failed", "Submission interrupted before worker admission", ""
				}
			}
			return finish()
		}
		if r.Status == "pending_issue" {
			r.Reason = "Issue claim recovered"
		}
		r.Status = "running"
	}
	if r.Status == "running" || r.hasFailedPendingReview() {
		var o Outcome
		if r.Outcome != nil {
			o = *r.Outcome
		} else {
			o = e.Status(r.RequestID)
		}
		if o.Status == "failed" || o.Status == "succeeded" || o.Status == OutcomeReviewPending ||
			o.Status == OutcomeChecksPending || o.Status == OutcomeAlreadyMerged {
			r.Outcome = &o
		}
		if o.Status == OutcomeAlreadyMerged {
			r.PRURL, r.Status, r.Reason = o.PRURL, "completed", alreadyMergedReason
			r.MergeHead = ""
		} else if o.ReviewInterrupted {
			r.PRURL = o.PRURL
			if r.Item.Kind == "issue" {
				if r.PRURL == "" {
					r.PRURL = original.PRURL
				}
				if r.PRURL != "" {
					r.Status, r.Reason = "merged", observedIssueMergeReason
					return finish()
				}
			}
			r.Status = "failed"
			r.Reason = "Pull request merged externally during review"
		} else if o.Status == OutcomeChecksPending {
			r.PRURL, r.Status, r.Reason = o.PRURL, OutcomeChecksPending, o.Reason
			r.MergeHead = ""
			return finish()
		} else if o.Status == OutcomeReviewPending {
			r.PRURL, r.Status, r.Reason = o.PRURL, awaitingReview, o.Reason
			r.MergeHead = ""
			if r.Reason == "" {
				r.Reason = "Waiting for review to resume"
			}
		} else if o.Status == "failed" {
			r.Status = "failed"
			r.Reason = o.Reason
			if r.Item.Kind != "issue" {
				if o.PRURL != "" {
					r.PRURL = o.PRURL
				} else if r.Item.Kind == "pr" {
					r.PRURL = r.Item.URL
				}
			}
		} else if o.Status == "succeeded" {
			r.PRURL = o.PRURL
			if r.PRURL == "" {
				r.PRURL = r.Item.URL
			}
			if o.PendingReviewGate != nil {
				r.Status = awaitingReview
			} else if r.Workflow.Merge.Enabled && (!exists || w.Merge.Enabled) && strings.Contains(r.PRURL, "/pull/") {
				r.Status = "waiting"
				r.Reason = "Waiting for checks and merge requirements"

			} else {
				r.Status = "succeeded"
				r.Reason = "Task completed"
			}
		}
		// A worker outcome that ends the workflow immediately keeps its own
		// timestamp, even if this reconciliation was delayed by a restart.
		if terminal(r.Status) {
			workerFinalStatus, workerFinishedAt = r.Status, o.CompletedAt
		}
	}
	if r.watchesFailedPR() && inspectState != nil && e.Allowed(r.Item.Repository) && !e.now().Before(r.GitHubRetryAt) {
		// This inspection extends the workflow even if the PR remains open and the status stays failed.
		workerFinishedAt = time.Time{}
		i, err := inspectState(ctx, r.Item.Repository, r.PRURL)
		if err != nil {
			waitForQuota(err)
			return errors.Join(err, finish())
		}
		if i.Merged {
			mergedAt = i.MergedAt
			r.Status, r.Reason = "merged", externalMergeReason
			if r.Outcome != nil && r.Outcome.ReviewInterrupted {
				r.Reason = "Pull request merged externally during review"
			}
		} else if !i.Open {
			r.Status, r.Reason = "completed", "Pull request closed after task failure"
		}
		return finish()
	}
	pendingReview := r.Status == awaitingReview && r.hasPendingReview()
	pendingWriteback := r.Status == awaitingReview && r.Outcome != nil && r.Outcome.PendingReviewGate != nil
	writebackEnabled := pendingWriteback && active && e.StillEnabled(r.Workflow)
	waiting := r.Status == "waiting" || r.Status == awaitingReview
	// Observe operator merges even when workflow policy blocks further actions.
	if r.Status == OutcomeChecksPending || pendingReview ||
		(pendingWriteback && !writebackEnabled) || (waiting && !pendingWriteback && (!active || !w.Merge.Enabled)) {
		if e.InspectPRState != nil && e.Allowed(r.Item.Repository) && !e.now().Before(r.GitHubRetryAt) &&
			strings.Contains(r.PRURL, "/pull/") {
			i, err := e.InspectPRState(ctx, r.Item.Repository, r.PRURL)
			if err != nil {
				waitForQuota(err)
				return errors.Join(err, finish())
			}
			if i.Merged {
				mergedPR = i
				r.Status, r.Reason = "merged", externalMergeReason
				return finish()
			}
		}
	}
	if r.Status == OutcomeChecksPending {
		return nil
	}
	if pendingReview {
		if r.Item.Kind == "app" && r.Outcome.DraftReviewRefresh {
			return refreshDraftReview(r.Outcome.Reason)
		}
		if !exists {
			r.Status, r.Reason = "completed", "Originating workflow removed before review resumed"
		} else if original.Status == awaitingReview {
			return nil
		}
		return finish()
	}

	if pendingWriteback {
		if !exists {
			r.Status, r.Reason = "completed", "Originating workflow removed before review writeback"
			return finish()
		}
		if !writebackEnabled {
			r.Reason = "Review writeback paused: workflow changed or was disabled"
			return finish()
		}
		receipt := r.cleanReviewReceipt(r.Outcome)
		inspect := e.InspectPR
		if receipt == nil || e.FinishReview == nil {
			inspect = inspectState
		}
		if inspect == nil || !strings.Contains(r.PRURL, "/pull/") {
			r.Reason = "Waiting for a submitted clean review on the current pull request head"
			return finish()
		}
		i, err := inspect(ctx, r.Item.Repository, r.PRURL)
		if err != nil {
			waitForQuota(err)
			return errors.Join(err, finish())
		}
		if i.Merged {
			mergedPR = i
			r.Status, r.Reason = "merged", externalMergeReason
			if r.Item.Kind == "issue" {
				r.Reason = observedIssueMergeReason
			}
			return finish()
		}
		if !i.Open {
			r.Status, r.Reason = "completed", "Pull request closed before review writeback"
			return finish()
		}
		if receipt == nil || e.FinishReview == nil {
			r.Reason = "Waiting for a submitted clean review on the current pull request head"
			return finish()
		}
		refreshReview := func() error {
			if r.isDraftHandoff(receipt) {
				return refreshDraftReview(githubutil.ErrReviewHeadChanged.Error())
			}
			outcome := *r.Outcome
			outcome.Status = OutcomeReviewPending
			outcome.Reason = "Head changed after merge eligibility; a new review is required"
			outcome.PendingReviewGate = nil
			r.Outcome, r.MergeHead, r.Reason = &outcome, "", outcome.Reason
			return finish()
		}
		if err := checkDraftReviewBase(i, receipt); err != nil {
			if errors.Is(err, githubutil.ErrReviewBaseChanged) {
				return refreshDraftReview(githubutil.ErrReviewBaseChanged.Error())
			}
			if !waitForQuota(err) {
				r.Reason = "Review writeback pending: " + err.Error()
			}
			return finish()
		}
		if i.HeadSHA == "" {
			r.Reason = "Waiting for pull request head commit"
			return finish()
		}
		if i.HeadSHA != receipt.Head {
			return refreshReview()
		}
		if !e.StillEnabled(r.Workflow) {
			r.Reason = "Review writeback paused: workflow changed or was disabled"
			return finish()
		}
		if err := commit(time.Time{}); err != nil || stale {
			return err
		}
		gate := *r.Outcome.PendingReviewGate
		gate.MarkReady = gate.MarkReady && i.Draft
		actionStarted = e.now()
		reviewCtx := tasktiming.WithRecorder(ctx, r.RequestID, r.timingAttempt(), e.now, e.TimingLog)
		reviewCtx = githubutil.WithWorkflowWriteRetryScope(reviewCtx, r.ID)
		tasktiming.Set(reviewCtx, tasktiming.Review)
		err = e.FinishReview(reviewCtx, *receipt, &gate)
		reviewWriteDeferred = errors.Is(err, context.DeadlineExceeded)
		tasktiming.Set(reviewCtx, "")
		outcome := *r.Outcome
		outcome.PendingReviewGate = &gate
		r.Outcome = &outcome
		var pacing *githubutil.WritePacingError
		switch {
		case errors.Is(err, githubutil.ErrReviewBaseChanged) && r.isDraftHandoff(receipt):
			return refreshDraftReview(githubutil.ErrReviewBaseChanged.Error())
		case errors.Is(err, githubutil.ErrReviewHeadChanged):
			return refreshReview()
		case errors.Is(err, githubutil.ErrReviewHeadUnavailable):
			r.Reason = "Waiting for pull request head commit"
		case errors.Is(err, githubutil.ErrReviewInterrupted) && r.Item.Kind == "issue":
			r.Status, r.Reason = "merged", observedIssueMergeReason
		case errors.Is(err, githubutil.ErrReviewInterrupted):
			state, inspectErr := inspectState(ctx, r.Item.Repository, r.PRURL)
			if inspectErr != nil {
				waitForQuota(inspectErr)
				return errors.Join(inspectErr, finish())
			}
			if !state.Merged {
				return fmt.Errorf("GitHub did not confirm the interrupted review's pull request merged")
			}
			mergedAt = state.MergedAt
			r.Status, r.Reason = "merged", externalMergeReason
		case errors.Is(err, githubutil.ErrReviewThreadsPending):
			r.Reason = "Waiting for unresolved review threads"
		case errors.Is(err, githubutil.ErrReviewChangesRequested):
			r.Reason = "Waiting for requested changes"
		case waitForQuota(err):
		case errors.As(err, &pacing):
			reviewWriteDeferred = true
			r.GitHubRetryAt = pacing.RetryAt
			r.Reason = "Review writeback pending: " + pacing.Error()
		case err != nil:
			r.Reason = "Review writeback pending: " + err.Error()
		default:
			completed := outcome
			completed.PendingReviewGate = nil
			completed.CompletedAt = e.now()
			if e.RecordReviewOutcome != nil && r.RequestID != "" {
				if err := e.RecordReviewOutcome(r.RequestID, completed); err != nil {
					return errors.Join(fmt.Errorf("archive completed review writeback: %w", err), finish())
				}
			}
			r.Outcome = &completed
			if r.Workflow.Merge.Enabled && w.Merge.Enabled {
				r.Status, r.Reason = "waiting", "Waiting for checks and merge requirements"
			} else {
				r.Status, r.Reason = "succeeded", "Task completed"
			}
		}
		return finish()
	}
	if waiting && (!exists || !w.Merge.Enabled) {
		r.Status = "succeeded"
		r.Reason = "Automatic merge disabled in current definition"
		waiting = false
	}
	if waiting && !active {
		r.Reason = "Merge paused: workflow feature, workflow, or repository is disabled"
	}
	if waiting && active {
		yieldMergePreflight := func() error {
			if original.mergeRetry() && !yieldAt.IsZero() && tickCtx.Err() == nil {
				mergeYielded = true
				r.GitHubRetryAt = yieldAt
			}
			if err := finish(); err != nil {
				return err
			}
			return ctx.Err()
		}
		appID, policyErr := githubutil.RequiredReviewCheckApp(r.Item.Repository)
		if policyErr != nil {
			r.Reason = policyErr.Error()
			return finish()
		}
		reviewRequired := r.requiresReview() || appID > 0
		i, inspectErr := e.InspectPR(ctx, r.Item.Repository, r.PRURL)
		if ctx.Err() != nil {
			return yieldMergePreflight()
		}
		if inspectErr != nil {
			waitForQuota(inspectErr)
			return errors.Join(inspectErr, finish())
		}
		if i.Merged && r.Item.Kind == "issue" {
			mergedPR = i
			r.Status, r.Reason = "merged", observedIssueMergeReason
			return finish()
		}
		draftHandoff := false
		if i.Open && reviewRequired {
			receipt := r.cleanReviewReceipt(r.Outcome)
			if receipt == nil {
				// Retain the activation for late evidence without reserving the
				// entity against fresh review work.
				r.Status = awaitingReview
				r.Reason = "Waiting for a submitted clean review on the current pull request head"
				return finish()
			}
			draftHandoff = r.isDraftHandoff(receipt)
			err := checkDraftReviewBase(i, receipt)
			if ctx.Err() != nil {
				return yieldMergePreflight()
			}
			if err != nil {
				if errors.Is(err, githubutil.ErrReviewBaseChanged) {
					return refreshDraftReview(githubutil.ErrReviewBaseChanged.Error())
				}
				if !waitForQuota(err) {
					r.Reason = "Merge blocked: " + err.Error()
				}
				return finish()
			}
			r.MergeHead = receipt.Head
		}
		r.Status = "waiting"
		if !reviewRequired && r.MergeHead == "" && i.HeadSHA != "" {
			r.MergeHead = i.HeadSHA
		}
		if ctx.Err() != nil {
			return yieldMergePreflight()
		}
		if err := commit(time.Time{}); err != nil {
			return err
		}
		if stale {
			return nil
		}
		if i.Merged {
			mergedAt = i.MergedAt
			r.Status = "merged"
			r.Reason = externalMergeReason
		} else if !i.Open {
			r.Status = "completed"
			r.Reason = "Pull request closed"
		} else if reviewRequired && i.HeadSHA != "" && i.HeadSHA != r.MergeHead {
			if draftHandoff {
				return refreshDraftReview(githubutil.ErrReviewHeadChanged.Error())
			}
			r.Status = awaitingReview
			r.Reason = "Head changed after merge eligibility; a new review is required"
		} else if i.Draft {
			r.Reason = "Waiting for pull request to leave draft"
		} else if i.ReviewDecision == "CHANGES_REQUESTED" {
			r.Reason = "Waiting for requested changes"
		} else if !i.ChecksPassed {
			r.Reason = "Waiting for successful checks"
		} else if r.Workflow.Merge.RequireApproval && !i.HumanApproved {
			r.Reason = "Waiting for human approval"
		} else if i.HeadSHA == "" {
			r.Reason = "Waiting for pull request head commit"
		} else if r.MergeHead != i.HeadSHA {
			r.Status = "failed"
			r.Reason = "Head changed after merge eligibility; a new review is required"
		} else if !e.Allowed(r.Item.Repository) || !e.StillEnabled(r.Workflow) {
			r.Reason = errMergeWorkflowPaused.Error()
		} else if mergeErr := func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			actionStarted = e.now()
			span := tasktiming.Start(r.timingAttempt(), "merge-"+rand.Text(), tasktiming.Merge, actionStarted)
			span.Write(e.TimingLog, r.RequestID)
			attempt := r
			attempt.mergeAllowed = func() bool {
				return e.Allowed(r.Item.Repository) && e.StillEnabled(r.Workflow) &&
					(r.Item.Kind != "issue" || e.IssueTaskStopped == nil || !e.IssueTaskStopped(r.ID))
			}
			// Once admitted, verification and the merge may cross the next retry deadline.
			mergeCtx := tickCtx
			if e.MergeCooldown != nil {
				mergeCtx = githubutil.WithWriteReservation(mergeCtx, r.ID)
				if deadline, ok := ctx.Deadline(); ok {
					mergeCtx = githubutil.WithWriteAdmissionDeadline(mergeCtx, deadline)
				}
			}
			err := e.Merge(mergeCtx, attempt)
			span.End(e.now()).Write(e.TimingLog, r.RequestID)
			return err
		}(); errors.Is(mergeErr, githubutil.ErrReviewInterrupted) {
			if inspectState == nil {
				return fmt.Errorf("cannot confirm interrupted merge without a pull request state lookup")
			}
			observed, err := inspectState(tickCtx, r.Item.Repository, r.PRURL)
			if err != nil {
				return err
			}
			if !observed.Merged {
				return fmt.Errorf("GitHub did not confirm the interrupted pull request merged")
			}
			mergedPR = observed
			r.Status = "merged"
			if r.Item.Kind == "issue" {
				r.Reason = observedIssueMergeReason
			} else {
				r.Reason = externalMergeReason
			}
		} else if errors.Is(mergeErr, githubutil.ErrReviewBaseChanged) && draftHandoff {
			return refreshDraftReview(githubutil.ErrReviewBaseChanged.Error())
		} else if errors.Is(mergeErr, githubutil.ErrReviewHeadChanged) {
			if draftHandoff {
				return refreshDraftReview(githubutil.ErrReviewHeadChanged.Error())
			}
			r.Status = "failed"
			if reviewRequired {
				r.Status = awaitingReview
			}
			r.Reason = "Head changed after merge eligibility; a new review is required"
		} else if errors.Is(mergeErr, githubutil.ErrReviewHeadUnavailable) {
			r.Reason = "Waiting for pull request head commit"
		} else if errors.Is(mergeErr, errMergeDraft) {
			r.Reason = errMergeDraft.Error()
		} else if errors.Is(mergeErr, errMergeChecksPending) {
			r.Reason = errMergeChecksPending.Error()
		} else if errors.Is(mergeErr, errMergeWorkflowPaused) {
			r.Reason = errMergeWorkflowPaused.Error()
		} else if errors.Is(mergeErr, githubutil.ErrReviewCheckPending) {
			r.Reason = "Waiting for the trusted review policy check on the current pull request head"
		} else if errors.Is(mergeErr, githubutil.ErrReviewThreadsPending) {
			r.Reason = "Waiting for unresolved review threads"
		} else if errors.Is(mergeErr, githubutil.ErrReviewChangesRequested) {
			r.Reason = "Waiting for requested changes"
		} else if errors.Is(mergeErr, githubutil.ErrReviewApprovalPending) {
			r.Reason = "Waiting for human approval"
		} else if errors.Is(mergeErr, errMergePending) {
			r.MergeRequested = true
			if r.Item.Kind == "issue" || r.Item.Kind == "app" {
				r.AppMerge = &mergeReceipt{Title: i.Title, PendingVerification: true}
				if err := checkpointMerge(r.AppMerge, true); err != nil || stale {
					return err
				}
			}
			if !waitForQuota(mergeErr) {
				r.Reason = "Waiting for GitHub to confirm the pull request merged"
			}
		} else if errors.Is(mergeErr, errAppMergeVerificationPending) && r.Item.Kind == "issue" {
			r.AppMerge = &mergeReceipt{Title: i.Title, PendingVerification: true}
			if err := checkpointMerge(r.AppMerge, true); err != nil || stale {
				return err
			}
			if !waitForQuota(mergeErr) {
				r.Reason = "Waiting for GitHub to confirm the app merge"
			}
		} else if mergeErr != nil {
			if ctx.Err() != nil && errors.Is(mergeErr, ctx.Err()) {
				return yieldMergePreflight()
			}
			var pacing *githubutil.WritePacingError
			if errors.As(mergeErr, &pacing) {
				r.GitHubRetryAt, r.Reason = pacing.RetryAt, mergeWritePaced
			} else if !waitForQuota(mergeErr) {
				r.Reason = "Merge blocked: " + mergeErr.Error()
			}
		} else {
			// A merge request can be accepted into GitHub's queue without
			// completing. Keep the run until the pull request is observed merged.
			var observed Item
			if r.Item.Kind == "issue" && e.InspectPRState == nil {
				// GitHub.Merge confirms issue merges before returning nil. Save
				// that receipt before the optional timestamp lookup.
				if err := checkpointMerge(&mergeReceipt{Title: i.Title}, true); err != nil || stale {
					return err
				}
			}
			if e.InspectPRState != nil {
				observed, _ = inspectState(tickCtx, r.Item.Repository, r.PRURL)
			} else if r.Item.Kind == "issue" && inspectState != nil {
				observed, _ = inspectState(tickCtx, r.Item.Repository, r.PRURL)
			}
			if observed.Merged || e.InspectPRState == nil {
				mergedPR, mergedByApp = observed, true
				if mergedPR.Title == "" {
					mergedPR.Title = i.Title
				}
				r.Status, r.Reason = "merged", "Pull request merged"
			} else {
				r.MergeRequested = true
				if r.Item.Kind == "issue" || r.Item.Kind == "app" {
					r.AppMerge = &mergeReceipt{Title: i.Title, PendingVerification: true}
					if err := checkpointMerge(r.AppMerge, true); err != nil || stale {
						return err
					}
				}
				r.Reason = "Waiting for GitHub to confirm the pull request merged"
			}
		}
	}

	return finish()
}

func (r Run) requiresReview() bool {
	return r.Workflow.Task.Kind == "review" || r.ReviewPolicy().ReviewCycles > 0 || (r.Outcome != nil && r.Outcome.ReviewRequired)
}

func (r Run) isDraftHandoff(receipt *githubutil.ReviewReceipt) bool {
	// Claimed draft handoffs set ReviewRequired even with zero configured fix passes.
	return (r.Item.Kind == "issue" || r.Item.Kind == "app") && receipt != nil &&
		(r.Outcome.ReviewRequired || receipt.Base != "" || receipt.BaseBranch != "")
}

func (r Run) cleanReviewReceipt(outcome *Outcome) *githubutil.ReviewReceipt {
	if outcome == nil || outcome.Status != "succeeded" || outcome.ReviewInterrupted || outcome.ReviewReceipt == nil {
		return nil
	}
	receipt := outcome.ReviewReceipt
	if !receipt.Clean() || receipt.PRURL != r.PRURL ||
		!strings.EqualFold(githubutil.PullRequestRepository(receipt.PRURL), r.Item.Repository) ||
		receipt.Policy.Hash != r.Workflow.ExecutionPolicyHash() {
		return nil
	}
	policy := r.ReviewPolicy()
	passes := policy.ReviewCycles
	if r.Workflow.Task.Kind == "review" {
		passes = 0
	}
	if receipt.Policy.FixPasses != passes || receipt.Pass > passes+1 ||
		(r.Execution != nil && receipt.Policy.Complexity != policy.ReviewAgent.Complexity) {
		return nil
	}
	return receipt
}

func terminal(status string) bool {
	return contains([]string{"failed", "succeeded", "merged", "completed"}, status)
}

func (r Run) needsReconciliation() bool {
	return r.HasContinuation() || r.watchesFailedPR()
}

// HasContinuation reports whether the run has work left beyond observing a failed PR.
func (r Run) HasContinuation() bool {
	return !terminal(r.Status) || r.hasFailedPendingReview()
}

func (r Run) watchesFailedPR() bool {
	return r.Status == "failed" && r.Item.Kind != "issue" &&
		strings.EqualFold(githubutil.PullRequestRepository(r.PRURL), r.Item.Repository) && r.Item.Repository != ""
}

// A recorded pending review can supersede a failed activation status.
func (r Run) hasFailedPendingReview() bool {
	return r.Status == "failed" && r.hasPendingReview()
}

func (r Run) hasPendingReview() bool {
	return r.Outcome != nil && r.Outcome.Status == OutcomeReviewPending && !r.Outcome.ReviewInterrupted
}

func (e *Engine) recordIssueMerge(r Run, prURL string, pr Item, mergedByApp bool) error {
	if e.RecordIssueMerge == nil {
		return nil
	}
	if mergedByApp || (r.Status != awaitingReview && r.Status != "waiting" && r.Status != OutcomeChecksPending && !r.hasFailedPendingReview()) {
		r.Reason = ""
		if !mergedByApp && r.Outcome != nil && r.Outcome.ReviewInterrupted && r.Outcome.Status == "failed" {
			r.Reason = r.Outcome.Reason
		}
	}
	pr.URL = prURL
	pr.Merged = true
	return e.RecordIssueMerge(r, pr, mergedByApp)
}

func (s *State) retireIssueRetryFailures(merged Run) {
	if merged.Item.Kind != "issue" || merged.RequestID == "" || merged.PRURL == "" {
		return
	}
	retryAncestors := map[string]bool{}
	for id := merged.RetryOf; id != "" && !retryAncestors[id]; {
		retryAncestors[id] = true
		if prior := s.run(id); prior != nil {
			id = prior.RetryOf
		} else {
			id = s.RetryParents[id]
		}
	}
	// Issue recovery can use a new event while retaining the task and PR.
	for i := range s.Runs {
		run := &s.Runs[i]
		if run.Status != "failed" || run.Outcome == nil ||
			(run.Outcome.Status != outcomeReviewRetryFailed && run.Outcome.Status != outcomeCheckObservationFailed) ||
			run.Item.Kind != "issue" || run.Workflow.ID != merged.Workflow.ID || run.Item.Number != merged.Item.Number ||
			!strings.EqualFold(run.Item.Repository, merged.Item.Repository) {
			continue
		}
		prURL := run.LinkedPRURL()
		sameTaskPR := run.RequestID == merged.RequestID && strings.EqualFold(prURL, merged.PRURL)
		// A retry before PR publication can have a different task ID.
		supersededBeforePR := retryAncestors[run.ID] && prURL == "" && run.Outcome.Status == outcomeCheckObservationFailed
		if sameTaskPR || supersededBeforePR {
			run.Status, run.Reason, run.UpdatedAt = "merged", merged.Reason, merged.UpdatedAt
		}
	}
}

// ObserveIssueMerge releases the activation after the issue claim records the merge.
func (e *Engine) ObserveIssueMerge(id, requestID, prURL string, mergedAt time.Time) error {
	if id == "" || prURL == "" {
		return nil
	}
	// A tick can be publishing the app's merge receipt or waiting on issue
	// admission. Reconciliation retries this cleanup on its next pass.
	if !e.tickMu.TryLock() {
		return nil
	}
	defer e.tickMu.Unlock()
	var merged Run
	var finishedAt time.Time
	err := e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil || e.submitting[id] || r.Status == "merged" || (r.RequestID != "" && r.RequestID != requestID) ||
			!strings.HasPrefix(r.Workflow.Trigger.Event, "issue.") ||
			(r.LinkedPRURL() != "" && !strings.EqualFold(r.LinkedPRURL(), prURL)) {
			return errJournalUnchanged
		}
		pr, byApp := Item{}, r.AppMerge != nil
		reason := observedIssueMergeReason
		if byApp {
			pr = Item{Title: r.AppMerge.Title, MergedAt: r.AppMerge.MergedAt}
			reason = "Pull request merged"
		} else if r.ObservedMerge != nil {
			pr = Item{Title: r.ObservedMerge.Title, MergedAt: r.ObservedMerge.MergedAt}
		}
		if err := e.recordIssueMerge(*r, prURL, pr, byApp); err != nil {
			return err
		}
		r.Status, r.Reason, r.PRURL = "merged", reason, prURL
		r.RequestID, r.UpdatedAt, r.GitHubRetryAt = requestID, e.now(), time.Time{}
		s.retireIssueRetryFailures(*r)
		finishedAt = mergedAt
		if finishedAt.IsZero() {
			finishedAt = r.UpdatedAt
		}
		r.closeTimingWait(e.TimingLog, finishedAt)
		merged = *r
		return nil
	})
	if err == nil && merged.ID != "" {
		e.logRun(merged, "transition", finishedAt, mergedAt)
	}
	return err
}

// ReserveIssueAdmission ensures an interrupted initial submission owns a slot
// before its durable claim resumes. Older claims can have a failed activation.
func (e *Engine) ReserveIssueAdmission(eventID, workflowID string) error {
	return e.transaction(func(s *State) error {
		r := s.run(eventID)
		if r == nil {
			return ErrActivationNotFound
		}
		if r.Workflow.ID != workflowID || r.Item.Kind != "issue" {
			return fmt.Errorf("missing originating issue activation")
		}
		if r.Status == "pending_issue" || r.Status == "dispatching" {
			return errJournalUnchanged
		}
		if r.Status != "failed" || r.RequestID != "" {
			return fmt.Errorf("incompatible issue activation for admission")
		}
		if err := e.checkTaskCap(s, workflowID); err != nil {
			return err
		}
		r.Status, r.Reason, r.Outcome = "pending_issue", "Waiting for issue claim recovery", nil
		r.UpdatedAt = e.now()
		return nil
	})
}

// PrepareIssueRecovery reserves an activation with the original merge policy
// before issue recovery enqueues a worker. For a retry, the caller has confirmed
// that the prior worker stopped and that its claim can be retried.
func (e *Engine) PrepareIssueRecovery(workflowID, policy, eventID, retryOf string, item Item, execution *ExecutionPolicy) error {
	if eventID == "" || policy == "" {
		return fmt.Errorf("issue recovery requires a saved workflow event and policy")
	}
	doc, err := e.Store.Load()
	if err != nil {
		return err
	}
	for _, w := range doc.Workflows {
		if w.ID != workflowID || !strings.HasPrefix(w.Trigger.Event, "issue.") ||
			w.ExecutionPolicyHash() != policy || CanonicalRepository(w.Repository) != CanonicalRepository(item.Repository) ||
			!e.StillEnabled(w) {
			continue
		}
		return e.transaction(func(s *State) error {
			if existing := s.run(eventID); existing != nil {
				if existing.RetryOf != retryOf || existing.Status != "pending_issue" || existing.RequestID != "" || existing.Outcome != nil ||
					existing.Workflow.ID != workflowID || existing.Workflow.ExecutionPolicyHash() != policy ||
					CanonicalRepository(existing.Item.Repository) != CanonicalRepository(item.Repository) || existing.Item.Number != item.Number {
					return fmt.Errorf("workflow event already has an active or incompatible run")
				}
				return errJournalUnchanged
			}
			now := e.now()
			priorEvent := retryOf
			if priorEvent == "" {
				priorEvent = eventID
			}
			startedAt := s.retryStart(priorEvent, now)
			// Recovery can arrive before a tick retires the failed activation,
			// or after an interrupted worker exited without recording an outcome.
			previous := s.run(retryOf)
			sameIssue := previous != nil && previous.Item.Kind == "issue" && !e.submitting[previous.ID] &&
				previous.Workflow.ID == workflowID && previous.Workflow.ExecutionPolicyHash() == policy &&
				CanonicalRepository(previous.Item.Repository) == CanonicalRepository(item.Repository) && previous.Item.Number == item.Number
			retired := false
			if sameIssue {
				switch {
				case previous.hasPendingReview() && (previous.Status == awaitingReview || previous.Status == "running" || previous.Status == "failed"):
					previous.Reason = "Review resumed by issue recovery"
					retired = true
				case previous.LinkedPRURL() == "" && (previous.Outcome == nil || previous.Outcome.Status == "failed") &&
					(previous.Status == "running" || previous.Status == "dispatching" || previous.Status == "pending_issue"):
					previous.Reason = "Implementation resumed by issue recovery"
					retired = true
				}
				if retired {
					previous.Status, previous.UpdatedAt = "completed", now
				}
			}
			if s.busy(item) {
				return fmt.Errorf("issue already has an active workflow run")
			}
			if err := e.checkTaskCap(s, workflowID); err != nil {
				return err
			}
			if retired {
				previous.closeTimingWait(e.TimingLog, now)
			}
			delete(s.RetryStarts, issueSuccessTimePrefix+eventID)
			s.Runs = append(s.Runs, Run{ID: eventID, RetryOf: retryOf, Workflow: w, Execution: execution, Item: item, Status: "pending_issue", Reason: "Waiting for issue claim recovery", StartedAt: &startedAt, UpdatedAt: now})
			return nil
		})
	}
	return fmt.Errorf("recovery requires the originating workflow to be enabled with its original policy")
}

// SetIssueCheckFailure records a terminal observation error or rearms the same
// activation after the operator requests recovery.
func (e *Engine) SetIssueCheckFailure(id, requestID, reason string, retry bool) error {
	return e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil || r.Item.Kind != "issue" || r.RequestID != requestID || r.Outcome == nil || r.PRMergeConfirmed() {
			if retry {
				return ErrActivationNotFound
			}
			return errJournalUnchanged
		}
		now := e.now()
		if retry {
			if r.Outcome.Status == OutcomeChecksPending && (r.Status == OutcomeChecksPending || r.Status == "running") {
				return errJournalUnchanged
			}
			if r.Status != "failed" || r.Outcome.Status != outcomeCheckObservationFailed || s.busy(r.Item) {
				return fmt.Errorf("cannot resume the originating workflow's check verification")
			}
			if err := e.checkTaskCap(s, r.Workflow.ID); err != nil {
				return err
			}
			r.Status, r.Reason = OutcomeChecksPending, "Waiting for GitHub check verification"
			r.Outcome.Status = OutcomeChecksPending
			r.Outcome.CompletedAt = time.Time{}
		} else {
			if r.Outcome.Status != OutcomeChecksPending || (r.Status != OutcomeChecksPending && r.Status != "running") {
				return errJournalUnchanged
			}
			r.Status, r.Reason = "failed", reason
			r.Outcome.Status = outcomeCheckObservationFailed
			r.Outcome.CompletedAt = now
			r.closeTimingWait(e.TimingLog, now)
		}
		r.Outcome.Reason = r.Reason
		r.UpdatedAt, r.GitHubRetryAt = now, time.Time{}
		return nil
	})
}

// FailIssueReviewRetry releases an issue activation whose retained review cannot resume.
func (e *Engine) FailIssueReviewRetry(id, requestID, reason string) error {
	return e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil || r.Item.Kind != "issue" || r.RequestID != requestID || r.PRMergeConfirmed() ||
			!r.hasPendingReview() || (r.Status != awaitingReview && r.Status != "running" && r.Status != "failed") {
			return errJournalUnchanged
		}
		now := e.now()
		r.Status, r.Reason = "failed", reason
		r.Outcome.Status, r.Outcome.Reason, r.Outcome.CompletedAt = outcomeReviewRetryFailed, reason, now
		r.MergeHead, r.UpdatedAt, r.GitHubRetryAt = "", now, time.Time{}
		r.closeTimingWait(e.TimingLog, now)
		return nil
	})
}

// ExpireTask releases an activation whose retained task timed out.
func (e *Engine) ExpireTask(id, requestID, reason string, stoppedAt time.Time) error {
	var stopped Run
	err := e.transaction(func(s *State) error {
		r := s.run(id)
		if r == nil || (r.Item.Kind != "issue" && r.Item.Kind != "app") ||
			(r.RequestID != "" && r.RequestID != requestID) ||
			(r.Item.Kind == "app" && (r.RequestID != requestID || r.LinkedPRURL() != "")) ||
			!r.HasContinuation() || r.PRMergeConfirmed() ||
			(r.Outcome != nil && (r.Outcome.Status == "succeeded" || r.Outcome.Status == OutcomeAlreadyMerged || r.Outcome.ReviewInterrupted)) {
			return errJournalUnchanged
		}
		outcome := Outcome{PRURL: r.LinkedPRURL()}
		if r.Outcome != nil {
			outcome = *r.Outcome
		}
		outcome.Status, outcome.Reason, outcome.CompletedAt = "failed", reason, stoppedAt
		r.Status, r.Reason, r.Outcome = "failed", reason, &outcome
		r.RequestID = requestID
		r.MergeHead, r.UpdatedAt, r.GitHubRetryAt = "", e.now(), time.Time{}
		r.closeTimingWait(e.TimingLog, stoppedAt)
		stopped = *r
		return nil
	})
	if err == nil && stopped.ID != "" {
		e.logRun(stopped, "transition", stoppedAt, time.Time{})
		e.RequestScan()
	}
	return err
}

// Complete durably records the task's semantic outcome independently of UI logs.
func (e *Engine) Complete(id string, outcome Outcome) error {
	return e.checkpointReceipt("workflow_outcome", func(s *State) error {
		r := s.run(id)
		if r == nil {
			return ErrActivationNotFound
		}
		if r.Status == "merged" {
			return errJournalUnchanged
		}
		if outcome.Status == OutcomeAlreadyMerged {
			// A confirmed merge needs no further GitHub reads.
			r.GitHubRetryAt = time.Time{}
			r.Status = "running"
		} else if r.Status == OutcomeChecksPending || ((r.Status == awaitingReview || r.Status == "failed") && r.hasPendingReview()) {
			r.Status = "running"
		}
		if (terminal(outcome.Status) || outcome.Status == OutcomeChecksPending) && outcome.CompletedAt.IsZero() {
			outcome.CompletedAt = e.now()
		}
		r.resumeTimingWait(e.TimingLog, outcome.TimingAttempt, outcome.TimingAcceptedAt)
		r.TimingChecksResumed = false
		r.Outcome = &outcome
		return nil
	})
}

// StillEnabled rechecks switches after potentially slow GitHub reads.
func (e *Engine) StillEnabled(w Definition) bool {
	if !e.Enabled() || !e.Allowed(w.Repository) {
		return false
	}
	doc, err := e.Store.Load()
	if err != nil {
		return false
	}
	for _, current := range doc.Workflows {
		if current.ID == w.ID && current.Enabled && strings.EqualFold(current.Repository, w.Repository) {
			return current.ExecutionPolicyHash() == w.ExecutionPolicyHash()
		}
	}
	return false
}
