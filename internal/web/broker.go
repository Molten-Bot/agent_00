package web

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/failurefollowup"
	"github.com/Molten-Bot/agent_00/internal/githubassets"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/library"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
)

const (
	defaultMaxEvents           = 600
	defaultMaxTaskLogs         = 2000
	defaultTerminalTaskTimeout = 10 * time.Minute
	defaultClosedTaskRetention = 24 * time.Hour
	verifiedTaskPRRetention    = time.Hour
	defaultMaxReleases         = 100
	reviewFindingsWarning      = "Post-task review findings remain. Pull request left in draft for human review."
)

var (
	ErrTaskNotFound     = errors.New("task not found")
	ErrTaskNotCompleted = errors.New("task is not completed")
)

// Event is one monitor timeline entry.
type Event struct {
	ID        int64  `json:"id"`
	Time      string `json:"time"`
	Kind      string `json:"kind"`
	RequestID string `json:"request_id,omitempty"`
	Line      string `json:"line"`
}

// TaskLog is one terminal/log line associated with a request.
type TaskLog struct {
	Time   string `json:"time"`
	Stream string `json:"stream"`
	Text   string `json:"text"`
}

// TaskControls describes which runtime controls are currently supported.
type TaskControls struct {
	Pause    bool `json:"pause,omitempty"`
	Run      bool `json:"run,omitempty"`
	ForceRun bool `json:"force_run,omitempty"`
	Stop     bool `json:"stop,omitempty"`
}

// Task represents one local task execution state.
// TaskStatusTransition preserves lifecycle changes between coalesced snapshots.
type TaskStatusTransition struct {
	Revision       uint64 `json:"revision"`
	Status         string `json:"status"`
	PreviousStatus string `json:"previous_status"`
}

type Task struct {
	HistoryOnly            bool               `json:"history_only,omitempty"`
	HistoryCompletedAt     string             `json:"history_completed_at,omitempty"`
	TaskID                 string             `json:"task_id,omitempty"`
	IssueState             string             `json:"issue_state,omitempty"`
	IssuePRRecoveryBlocker string             `json:"issue_pr_recovery_blocker,omitempty"`
	IssuePlanningStatus    string             `json:"issue_planning_status,omitempty"`
	IssueAttempts          []issueTaskAttempt `json:"issue_attempts,omitempty"`
	RetryAt                string             `json:"retry_at,omitempty"`
	WorkflowID             string             `json:"workflow_id,omitempty"`
	WorkflowName           string             `json:"workflow_name,omitempty"`

	PostMergeFollowUp *githubutil.PostMergeFollowUp `json:"post_merge_follow_up,omitempty"`

	ReviewPolicy      TaskReviewPolicy       `json:"review_policy,omitzero"`
	Complexity        string                 `json:"complexity,omitempty"`
	ResolvedModel     string                 `json:"resolved_model,omitempty"`
	CLIVersion        string                 `json:"cli_version,omitempty"`
	ModelResolution   string                 `json:"model_resolution,omitempty"`
	RequestID         string                 `json:"request_id"`
	Source            string                 `json:"source,omitempty"`
	Prompt            string                 `json:"prompt,omitempty"`
	PromptIsUserInput bool                   `json:"prompt_is_user_input"`
	Images            []PromptImage          `json:"images,omitempty"`
	Assets            []githubassets.Asset   `json:"assets,omitempty"`
	Skill             string                 `json:"skill,omitempty"`
	Workflow          string                 `json:"workflow,omitempty"`
	WorkflowTriggered bool                   `json:"workflow_triggered,omitempty"`
	AgentHarness      string                 `json:"agent_harness,omitempty"`
	Repo              string                 `json:"repo,omitempty"`
	Repos             []string               `json:"repos,omitempty"`
	Reviewers         []string               `json:"reviewers,omitempty"`
	BaseBranch        string                 `json:"base_branch,omitempty"`
	AutoMerge         bool                   `json:"auto_merge,omitempty"`
	Status            string                 `json:"status"`
	StatusRevision    uint64                 `json:"status_revision"`
	TimingRevision    uint64                 `json:"timing_revision,omitempty"`
	StatusTransitions []TaskStatusTransition `json:"status_transitions,omitempty"`
	Stage             string                 `json:"stage,omitempty"`
	StageStatus       string                 `json:"stage_status,omitempty"`
	ExecutionState    string                 `json:"execution_state,omitempty"`
	ExitCode          int                    `json:"exit_code,omitempty"`
	WorkspaceDir      string                 `json:"workspace_dir,omitempty"`
	Branch            string                 `json:"branch,omitempty"`
	GitHubIssueURL    string                 `json:"github_issue_url,omitempty"`
	PRURL             string                 `json:"pr_url,omitempty"`
	IssueTitle        string                 `json:"issue_title,omitempty"`
	PRTitle           string                 `json:"pr_title,omitempty"`
	PRTitleURL        string                 `json:"pr_title_url,omitempty"`
	PRTitleUpdatedAt  string                 `json:"pr_title_updated_at,omitempty"`
	LiveAppURL        string                 `json:"live_app_url,omitempty"`
	Error             string                 `json:"error,omitempty"`
	ReviewURL         string                 `json:"review_url,omitempty"`
	ReviewGate        string                 `json:"review_gate,omitempty"`
	Warning           string                 `json:"warning,omitempty"`
	StartedAt         string                 `json:"started_at"`
	UpdatedAt         string                 `json:"updated_at"`
	DurationSeconds   float64                `json:"duration_seconds,omitempty"`
	CanRerun          bool                   `json:"can_rerun,omitempty"`
	DeleteScope       map[string]string      `json:"delete_attempt_generations,omitempty"`
	Controls          TaskControls           `json:"controls,omitempty"`
	Logs              []TaskLog              `json:"logs"`

	TimingAttempt        string   `json:"-"`
	NoChanges            bool     `json:"-"`
	PublishedPRURLs      []string `json:"-"`
	ReviewFindingsRemain bool     `json:"-"`
	ReviewStarted        bool     `json:"-"`
}

type TaskReviewPolicy struct {
	Name       string `json:"name"`
	FixPasses  int    `json:"fix_passes"`
	Complexity string `json:"complexity"`
}

func taskReviewPolicy(w *config.WorkflowRunConfig, reviewOnly bool) TaskReviewPolicy {
	if w == nil {
		return TaskReviewPolicy{}
	}
	policy := TaskReviewPolicy{Name: w.Name, FixPasses: w.ReviewCycles, Complexity: w.ReviewAgent.Complexity}
	if reviewOnly {
		policy.FixPasses = 0
	}
	return policy
}

// PromptImage captures one prompt image attachment shown in task views.
type PromptImage struct {
	Name       string `json:"name,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	DataBase64 string `json:"dataBase64,omitempty"`
}

// Release represents a merged pull request that shipped from one originating prompt.
type Release struct {
	RequestID         string   `json:"request_id"`
	Prompt            string   `json:"prompt,omitempty"`
	PromptIsUserInput bool     `json:"prompt_is_user_input"`
	Skill             string   `json:"skill,omitempty"`
	Workflow          string   `json:"workflow,omitempty"`
	AgentHarness      string   `json:"agent_harness,omitempty"`
	Repo              string   `json:"repo,omitempty"`
	Repos             []string `json:"repos,omitempty"`
	BaseBranch        string   `json:"base_branch,omitempty"`
	Branch            string   `json:"branch,omitempty"`
	PRURL             string   `json:"pr_url,omitempty"`
	StartedAt         string   `json:"started_at,omitempty"`
	CompletedAt       string   `json:"completed_at,omitempty"`
	MergedAt          string   `json:"merged_at,omitempty"`
	ReleasedAt        string   `json:"released_at"`
	DurationSeconds   float64  `json:"duration_seconds,omitempty"`
}

// TaskAttempt is an internal record of queued/running terminal attempts for one original task.
// It is intentionally not included in Snapshot responses.
type TaskAttempt struct {
	RequestID string
	RerunOf   string
	Status    string
	Error     string
	StartedAt string
	UpdatedAt string
}

// ResourceMetrics captures the current scheduler sample window values.
type ResourceMetrics struct {
	CPUPercent    float64 `json:"cpu_percent,omitempty"`
	MemoryPercent float64 `json:"memory_percent,omitempty"`
	DiskIOMBs     float64 `json:"disk_io_mb_s,omitempty"`
	UpdatedAt     string  `json:"updated_at,omitempty"`
}

// DashboardStats includes retained issue tasks and the broker's session history,
// including results that have aged out of the task list.
type DashboardStats struct {
	TotalTasks             int               `json:"total_tasks"`
	ActiveTasks            int               `json:"active_tasks"`
	RunningTasks           int               `json:"running_tasks"`
	PausedTasks            int               `json:"paused_tasks"`
	PendingTasks           int               `json:"pending_tasks"`
	CompletedTasks         int               `json:"completed_tasks"`
	FailedTasks            int               `json:"failed_tasks"`
	StoppedTasks           int               `json:"stopped_tasks"`
	MaxConcurrentTasks     int               `json:"max_concurrent_tasks"`
	SessionRuntimeSeconds  float64           `json:"session_runtime_seconds"`
	TotalSavedSeconds      float64           `json:"total_saved_seconds"`
	ReviewTasks            int               `json:"review_tasks"`
	ReviewActiveTasks      int               `json:"review_active_tasks"`
	ReviewCompletedTasks   int               `json:"review_completed_tasks"`
	ReviewFailedTasks      int               `json:"review_failed_tasks"`
	ReviewSavedSeconds     float64           `json:"review_saved_seconds"`
	SuccessRate            float64           `json:"success_rate"`
	AverageDurationSeconds float64           `json:"average_duration_seconds"`
	VelocityPerHour        float64           `json:"velocity_per_hour"`
	ThroughputPerHour      float64           `json:"throughput_per_hour"`
	UpdatedAt              string            `json:"updated_at,omitempty"`
	WorkflowTimes          []TimeStatsGroup  `json:"workflow_times,omitempty"`
	AgentTimes             []TimeStatsGroup  `json:"agent_times,omitempty"`
	SourceMix              []CountStatsGroup `json:"source_mix,omitempty"`
}

type RepositoryVisibility string

const (
	RepositoryVisibilityUnknown RepositoryVisibility = "unknown"
	RepositoryVisibilityPublic  RepositoryVisibility = "public"
	RepositoryVisibilityPrivate RepositoryVisibility = "private"
)

type RepositoryOwnerKind string

const (
	RepositoryOwnerUnknown      RepositoryOwnerKind = "unknown"
	RepositoryOwnerPersonal     RepositoryOwnerKind = "personal"
	RepositoryOwnerOrganization RepositoryOwnerKind = "organization"
)

// Repository is the in-memory view of one repository and the work observed for it.
type Repository struct {
	Key            string               `json:"key"`
	Name           string               `json:"name,omitempty"`
	FullName       string               `json:"full_name,omitempty"`
	Description    string               `json:"description,omitempty"`
	HTMLURL        string               `json:"html_url,omitempty"`
	OwnerAvatarURL string               `json:"owner_avatar_url,omitempty"`
	DefaultBranch  string               `json:"default_branch,omitempty"`
	Language       string               `json:"language,omitempty"`
	UpdatedAt      string               `json:"updated_at,omitempty"`
	PushedAt       string               `json:"pushed_at,omitempty"`
	Visibility     RepositoryVisibility `json:"visibility"`
	OwnerKind      RepositoryOwnerKind  `json:"owner_kind"`
	Private        bool                 `json:"private"`
	Public         bool                 `json:"public"`
	Personal       bool                 `json:"personal"`
	Organization   bool                 `json:"organization"`
	Stats          RepositoryStats      `json:"stats"`
	PullRequests   []string             `json:"pull_requests,omitempty"`
}

type RepositoryStats struct {
	TotalTasks             int     `json:"total_tasks"`
	ActiveTasks            int     `json:"active_tasks"`
	CompletedTasks         int     `json:"completed_tasks"`
	FailedTasks            int     `json:"failed_tasks"`
	TotalDurationSeconds   float64 `json:"total_duration_seconds"`
	TotalSavedSeconds      float64 `json:"total_saved_seconds"`
	AverageDurationSeconds float64 `json:"average_duration_seconds"`
}

// TimeStatsGroup captures observed runtime and saved time for one workflow or agent.
type TimeStatsGroup struct {
	Name                   string  `json:"name"`
	WorkflowID             string  `json:"workflow_id,omitempty"`
	Tasks                  int     `json:"tasks"`
	ActiveTasks            int     `json:"active_tasks"`
	CompletedTasks         int     `json:"completed_tasks"`
	TotalDurationSeconds   float64 `json:"total_duration_seconds"`
	TotalSavedSeconds      float64 `json:"total_saved_seconds"`
	AverageDurationSeconds float64 `json:"average_duration_seconds"`
}

// CountStatsGroup captures task counts for dashboard mix charts.
type CountStatsGroup struct {
	Name           string `json:"name"`
	Tasks          int    `json:"tasks"`
	ActiveTasks    int    `json:"active_tasks"`
	CompletedTasks int    `json:"completed_tasks"`
	FailedTasks    int    `json:"failed_tasks"`
}

// Snapshot is the complete monitor payload for the web UI.
type Snapshot struct {
	GitHubRate              githubutil.RateStatus `json:"github_rate,omitzero"`
	GeneratedAt             string                `json:"generated_at"`
	Resources               ResourceMetrics       `json:"resources"`
	Stats                   DashboardStats        `json:"stats"`
	Repositories            []Repository          `json:"repositories,omitempty"`
	Releases                []Release             `json:"releases"`
	Events                  []Event               `json:"events"`
	Tasks                   []Task                `json:"tasks"`
	PromptedRepos           []string              `json:"prompted_repos,omitempty"`
	CustomLibraryGeneration int64                 `json:"custom_library_generation"`

	VerifiedTaskPRs map[string]verifiedTaskPR `json:"verified_task_prs,omitempty"`
}

type verifiedTaskPR struct {
	URL        string    `json:"url"`
	Title      string    `json:"title"`
	VerifiedAt time.Time `json:"verified_at"`
}

// Broker collects daemon logs and exposes monitor state snapshots.
type Broker struct {
	mu sync.RWMutex

	now        func() time.Time
	maxEvents  int
	maxTaskLog int

	nextEventID       int64
	events            []Event
	pendingTiming     []Event // timing received before its task exists
	releases          []releaseState
	tasks             map[string]*taskState
	closedTasks       map[string]time.Time
	closedIssueTasks  map[taskResult]time.Time
	runConfigs        map[string][]byte
	promptedRepos     []string
	repositories      []Repository
	repoIndex         map[string]int
	attempts          map[string][]taskAttemptState
	workflowTaskTimes map[string]workflowTiming
	forgottenTasks    map[string]struct{}
	attemptRoots      map[string]string
	forgottenAttempts map[taskResult]string
	attemptSeq        uint64
	rejectedSeq       uint64
	subs              map[chan struct{}]struct{}

	streamRevision          uint64
	issueProjectionRevision uint64

	resources          ResourceMetrics
	maxConcurrentTasks int
	sessionStartedAt   time.Time
	lastSnapshotAt     time.Time

	customLibraryGeneration int64

	// Verified PR metadata can still update browser history after task expiry.
	verifiedTaskPRs map[string]verifiedTaskPR

	// runConfigFieldCache memoizes fields decoded from runConfigs so log
	// ingestion does not re-decode the same payload on every line.
	runConfigFieldCache map[string]runConfigFields
}

type taskState struct {
	ReviewPolicy      TaskReviewPolicy
	ResolvedModel     string
	CLIVersion        string
	ModelResolution   string
	RequestID         string
	Source            string
	Prompt            string
	PromptIsUserInput bool
	Images            []PromptImage
	Assets            []githubassets.Asset
	Skill             string
	Workflow          string
	WorkflowTriggered bool
	AgentHarness      string
	Repo              string
	Repos             []string
	Reviewers         []string
	BaseBranch        string
	AutoMerge         bool
	Status            string
	TimingAttempt     string
	NoChanges         bool
	TimingRevision    uint64
	StatusRevision    uint64
	StatusTransitions []TaskStatusTransition
	Stage             string
	StageStatus       string
	ExecutionState    string
	ExitCode          int
	WorkspaceDir      string
	Branch            string
	GitHubIssueURL    string
	PRURL             string
	PublishedPRs      map[string]string
	ReviewStarted     bool
	PRTitles          map[string]taskPRTitleMetadata
	CreatedPRURLs     map[string]bool
	TitledPRURLs      []string
	LiveAppURL        string
	Error             string
	Warning           string
	ReviewURL         string
	ReviewGate        string
	StartedAt         time.Time
	UpdatedAt         time.Time
	TerminalAt        time.Time
	explicitTerminal  bool
	Logs              []TaskLog
}

type releaseState struct {
	RequestID         string
	Prompt            string
	PromptIsUserInput bool
	Skill             string
	Workflow          string
	AgentHarness      string
	Repo              string
	Repos             []string
	BaseBranch        string
	Branch            string
	PRURL             string
	StartedAt         time.Time
	CompletedAt       time.Time
	MergedAt          time.Time
	ReleasedAt        time.Time
	Duration          time.Duration
}

type taskAttemptState struct {
	RequestID    string
	RerunOf      string
	Workflow     string
	WorkflowID   string
	WorkflowName string
	Agent        string
	Source       string
	Repos        []string
	PRURL        string
	Status       string
	Error        string
	StartedAt    time.Time
	UpdatedAt    time.Time
	Seq          uint64

	Generation string
}

type taskResult struct {
	requestID  string
	generation string
}

type workflowTiming struct {
	startedAt  time.Time
	finishedAt time.Time
}

func (t workflowTiming) complete() bool {
	return !t.startedAt.IsZero() && !t.finishedAt.IsZero() && !t.finishedAt.Before(t.startedAt)
}

func (t workflowTiming) include(other workflowTiming) workflowTiming {
	if t.startedAt.IsZero() || other.startedAt.Before(t.startedAt) {
		t.startedAt = other.startedAt
	}
	if other.finishedAt.After(t.finishedAt) {
		t.finishedAt = other.finishedAt
	}
	return t
}

// NewBroker returns a monitor state broker with safe defaults.
func NewBroker() *Broker {
	now := time.Now
	return &Broker{
		now:               now,
		maxEvents:         defaultMaxEvents,
		maxTaskLog:        defaultMaxTaskLogs,
		tasks:             map[string]*taskState{},
		verifiedTaskPRs:   map[string]verifiedTaskPR{},
		closedTasks:       map[string]time.Time{},
		closedIssueTasks:  map[taskResult]time.Time{},
		runConfigs:        map[string][]byte{},
		repoIndex:         map[string]int{},
		attempts:          map[string][]taskAttemptState{},
		attemptRoots:      map[string]string{},
		forgottenAttempts: map[taskResult]string{},
		subs:              map[chan struct{}]struct{}{},
		sessionStartedAt:  now().UTC(),
	}
}

// IngestLog consumes one daemon log line and updates monitor state.
// legacyLogPrefixRenames maps log prefixes written by older harness versions to
// their current form. The prefixes are mutually exclusive, so order is free.
var legacyLogPrefixRenames = [...][2]string{
	{"dispatch ", "task "},
	{"dispatcher ", "scheduler "},
	{"debug dispatcher ", "debug scheduler "},
}

func (b *Broker) IngestLog(line string) {
	b.ingestLog(line, false)
}

// RestoreTaskOutcome reconstructs terminal standalone history using the
// recorded timestamps so a restart does not reset its retention window.
func (b *Broker) RestoreTaskOutcome(requestID, status, prURL, reason string, startedAt, stoppedAt time.Time) bool {
	if !isCompletedTaskStatus(status) || stoppedAt.IsZero() {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if now.Sub(stoppedAt) >= defaultTerminalTaskTimeout && b.tasks[requestID] == nil {
		b.closedTasks[requestID] = now.UTC()
		return false
	}
	if existing := b.tasks[requestID]; existing != nil && (existing.Status == "merged" ||
		(isCompletedTaskStatus(existing.Status) && existing.UpdatedAt.After(stoppedAt))) {
		return false
	}
	if startedAt.IsZero() {
		startedAt = stoppedAt
	}
	t := b.ensureTaskLocked(requestID, startedAt)
	t.Status, t.Error, t.StageStatus = status, reason, status
	t.PRURL = stringsx.FirstNonEmpty(prURL, t.PRURL)
	t.StartedAt, t.UpdatedAt, t.TerminalAt = startedAt, stoppedAt, stoppedAt
	t.ExecutionState = ""
	b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", status, reason, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, stoppedAt)
	b.notifySubscribersLocked()
	return true
}

// BeginTaskRetry records an admission authorized to reuse an existing request ID.
func (b *Broker) BeginTaskRetry(line string) {
	b.ingestLog(line, true)
}

func (b *Broker) ingestLog(line string, admittedRetry bool) {
	if b == nil {
		return
	}
	line = strings.TrimSpace(line)
	// Normalize persisted logs from older harness versions at the input boundary.
	for _, rename := range legacyLogPrefixRenames {
		if rest, ok := strings.CutPrefix(line, rename[0]); ok {
			line = rename[1] + rest
			break
		}
	}
	if line == "" {
		return
	}

	now := b.now().UTC()
	fields := parseKVFields(line)
	if shouldDropNoisyCommandLine(line, fields) {
		return
	}
	requestID := fields["request_id"]

	b.mu.Lock()
	defer b.mu.Unlock()

	b.pruneExpiredTasksLocked(now)

	b.nextEventID++
	event := Event{
		ID:        b.nextEventID,
		Time:      now.Format(time.RFC3339Nano),
		Kind:      classifyEventKind(line),
		RequestID: requestID,
		Line:      line,
	}
	b.events = appendCappedEvent(b.events, b.maxEvents, event)

	if strings.HasPrefix(line, "task_timing ") {
		if t := b.tasks[requestID]; t != nil {
			b.recordTaskTimingLocked(t, event, fields)
			b.notifySubscribersLocked()
		} else if requestID != "" && !b.isClosedTaskLocked(requestID, now) {
			if _, forgotten := b.forgottenTasks[requestID]; !forgotten {
				b.pendingTiming = appendCappedEvent(b.pendingTiming, defaultMaxEvents, event)
			}
		}
		return
	}

	workflowEvent := strings.HasPrefix(line, "workflow event=")
	if workflowEvent && requestID != "" && (fields["event"] == "submission" || fields["event"] == "transition") {
		b.recordWorkflowTimingLocked(requestID, fields, now)
	}
	if workflowEvent && fields["event"] == "transition" {
		if workflowMergeConfirmed(fields) {
			// Issue claims own the durable merge transition and release. The
			// workflow log supplies timing only for those tasks.
			if task := b.tasks[requestID]; task == nil || (task.GitHubIssueURL == "" && task.Source != "github_issues") {
				b.applyWorkflowMergeLocked(requestID, parseTimeOrZero(fields["merged_at"]), now)
			}
		} else if t := b.tasks[requestID]; t != nil && t.Status != "merged" {
			switch fields["reason"] {
			case "review_not_clean":
				t.ReviewGate = "Waiting for a submitted clean review on the current pull request head."
			case "review_check_pending":
				t.ReviewGate = "Waiting for the trusted review policy check."
			case "review_threads_pending":
				t.ReviewGate = "Waiting for unresolved review threads."
			case "review_writeback_paused":
				t.ReviewGate = "Review writeback paused by workflow settings."
			case "review_writeback_pending":
				t.ReviewGate = "Waiting to confirm GitHub review writeback."
			case "changes_requested":
				t.ReviewGate = "Waiting for requested changes."
			case "approval_pending":
				t.ReviewGate = "Waiting for human approval on the current pull request head."
			case "head_changed":
				t.ReviewGate = "Pull request head changed. A fresh review is required."
			case "merge_blocked":
				t.ReviewGate = "Merge blocked. See workflow events for details."
			case "github_write_pacing":
				t.ReviewGate = "Waiting for the shared GitHub write budget."
				if retryAt := parseTimeOrZero(fields["retry_at"]); !retryAt.IsZero() {
					t.ReviewGate += " Retry at " + retryAt.UTC().Format(time.RFC3339Nano)
				}
			case "merge_pending":
				t.ReviewGate = "Waiting for GitHub to confirm the pull request merged."
			default:
				t.ReviewGate = ""
			}
		}
	}
	// Cleanup reports activity after the task was removed.
	taskCleanupEvent := strings.HasPrefix(line, "task ") &&
		(fields["action"] == "task_close_cleanup" || fields["action"] == "skip_workspace_cleanup")
	if requestID != "" && !workflowEvent && !taskCleanupEvent &&
		!isDuplicateTaskLifecycleLine(fields) && (admittedRetry || !b.isClosedTaskLocked(requestID, now)) &&
		(b.tasks[requestID] != nil || b.canCreateTaskFromLogLocked(requestID, line, admittedRetry)) {
		if admittedRetry {
			delete(b.closedTasks, requestID)
		}
		t := b.tasks[requestID]
		if t == nil || canApplyTaskLog(t, line, fields, admittedRetry) {
			b.updateTaskFromLineLocked(b.ensureTaskLocked(requestID, now), line, fields, now)
		} else if strings.Contains(line, " cmd ") {
			b.appendTaskCommandLogLocked(t, fields, now)
		} else if strings.HasPrefix(line, "task status=") {
			b.appendTaskLogLocked(t, TaskLog{Time: formatTimeOrEmpty(now), Stream: "meta", Text: line})
		}
		if strings.HasPrefix(line, "task status=") {
			switch fields["status"] {
			case "paused", "resumed", "forced":
				b.issueProjectionRevision++
			}
		}
	}
	b.updateResourceMetricsFromLineLocked(line, fields, now)

	b.notifySubscribersLocked()
}

func (b *Broker) canCreateTaskFromLogLocked(requestID, line string, admittedRetry bool) bool {
	if admittedRetry {
		return true
	}
	if !strings.HasPrefix(line, "task ") {
		return false
	}
	for _, attempt := range b.attempts[b.taskAttemptRootLocked(requestID)] {
		if attempt.RequestID == requestID && isCompletedTaskStatus(attempt.Status) {
			return false
		}
	}
	return true
}

func workflowMergeConfirmed(fields map[string]string) bool {
	return fields["status"] == "merged" || fields["reason"] == "external_merge" || fields["reason"] == "merge_unconfirmed"
}

func (b *Broker) recordWorkflowTimingLocked(requestID string, fields map[string]string, now time.Time) {
	if _, forgotten := b.forgottenTasks[requestID]; forgotten {
		return
	}
	startedAt := parseTimeOrZero(fields["started_at"])
	success := fields["status"] == "succeeded" || workflowMergeConfirmed(fields)
	duration, err := time.ParseDuration(fields["duration_ms"] + "ms")
	hasFinish := fields["event"] == "transition" && success && err == nil && duration >= 0
	previous := b.workflowTaskTimes[requestID]
	if startedAt.IsZero() {
		// Older logs only reported duration at the terminal transition.
		if !hasFinish || !previous.startedAt.IsZero() {
			return
		}
		startedAt = now.Add(-duration)
	}
	timing := workflowTiming{startedAt: startedAt}
	if hasFinish {
		timing.finishedAt = parseTimeOrZero(fields["merged_at"])
		if timing.finishedAt.IsZero() {
			timing.finishedAt = startedAt.Add(duration)
		}
	}
	if b.workflowTaskTimes == nil {
		b.workflowTaskTimes = make(map[string]workflowTiming)
	}
	b.workflowTaskTimes[requestID] = previous.include(timing)
}

// snapshotLogMode selects how task logs are copied into a snapshot.
type snapshotLogMode int

const (
	snapshotLogsFull snapshotLogMode = iota
	snapshotLogsStream
	snapshotLogsNone
)

type snapshotOptions struct {
	events     bool
	logs       snapshotLogMode
	aggregates bool
	issueTasks issueTaskProjector
}

// Snapshot returns a deep copy of current monitor state.
func (b *Broker) Snapshot() Snapshot {
	return b.snapshot(snapshotOptions{events: true, logs: snapshotLogsFull, aggregates: true})
}

// StreamSnapshot returns the compact state sent to /api/stream clients: no
// event history and task logs capped to the stream tail. It is equivalent to
// compactStreamSnapshot(b.Snapshot()) without copying data it would discard.
func (b *Broker) StreamSnapshot() Snapshot {
	return b.snapshot(snapshotOptions{logs: snapshotLogsStream, aggregates: true})
}

// TaskList returns the current tasks, ordered as in Snapshot, without task
// logs, events, releases, stats, or repositories.
func (b *Broker) TaskList() []Task {
	return b.snapshot(snapshotOptions{logs: snapshotLogsNone}).Tasks
}

func (b *Broker) snapshot(opts snapshotOptions) Snapshot {
	if b == nil {
		return Snapshot{}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	// Timestamp after locking so concurrent status and stream snapshots are
	// ordered by when they copy broker state, not when their requests started.
	now := b.now().UTC()
	generatedAt := now
	if !generatedAt.After(b.lastSnapshotAt) {
		generatedAt = b.lastSnapshotAt.Add(time.Nanosecond)
	}
	b.lastSnapshotAt = generatedAt

	b.pruneExpiredTasksLocked(now)

	snapshot := Snapshot{
		GeneratedAt:   generatedAt.Format(time.RFC3339Nano),
		Resources:     b.resources,
		PromptedRepos: append([]string(nil), b.promptedRepos...),
	}
	snapshot.VerifiedTaskPRs = maps.Clone(b.verifiedTaskPRs)
	if opts.events {
		snapshot.Events = append([]Event(nil), b.events...)
	}

	tasks := make([]*taskState, 0, len(b.tasks))
	for _, t := range b.tasks {
		tasks = append(tasks, t)
	}
	sort.Slice(tasks, func(i, j int) bool {
		if tasks[i].UpdatedAt.Equal(tasks[j].UpdatedAt) {
			return tasks[i].RequestID > tasks[j].RequestID
		}
		return tasks[i].UpdatedAt.After(tasks[j].UpdatedAt)
	})

	snapshot.Tasks = make([]Task, 0, len(tasks))
	completedAttemptsByRoot := make(map[string]map[string]string)
	for _, t := range tasks {
		_, canRerun := b.runConfigs[t.RequestID]
		status := normalizeTaskTerminalStatus(t.Status)
		prTitle, prTitleURL := taskPRTitle(t)
		var deleteScope map[string]string
		if isCompletedTaskStatus(status) {
			root := stringsx.FirstNonEmpty(b.attemptRoots[t.RequestID], t.RequestID)
			var cached bool
			deleteScope, cached = completedAttemptsByRoot[root]
			if !cached {
				deleteScope = b.completedAttemptGenerationsLocked(root)
				completedAttemptsByRoot[root] = deleteScope
			}
		}
		snapshot.Tasks = append(snapshot.Tasks, Task{
			ReviewPolicy:      t.ReviewPolicy,
			RequestID:         t.RequestID,
			Source:            t.Source,
			Prompt:            t.Prompt,
			PromptIsUserInput: t.PromptIsUserInput,
			Images:            append([]PromptImage(nil), t.Images...),
			Assets:            slices.Clone(t.Assets),
			Skill:             t.Skill,
			Workflow:          taskWorkflow(t),
			WorkflowTriggered: t.WorkflowTriggered,
			AgentHarness:      taskAgentHarness(t),
			Repo:              t.Repo,
			Repos:             append([]string(nil), t.Repos...),
			Reviewers:         append([]string(nil), t.Reviewers...),
			BaseBranch:        t.BaseBranch,
			AutoMerge:         t.AutoMerge,
			Status:            status,
			StatusRevision:    t.StatusRevision,
			TimingRevision:    t.TimingRevision,
			TimingAttempt:     t.TimingAttempt,
			NoChanges:         t.NoChanges,
			StatusTransitions: slices.Clone(t.StatusTransitions),
			Stage:             t.Stage,
			StageStatus:       t.StageStatus,
			ExecutionState:    t.ExecutionState,
			ExitCode:          t.ExitCode,
			WorkspaceDir:      t.WorkspaceDir,
			Branch:            t.Branch,
			GitHubIssueURL:    t.GitHubIssueURL,
			PRURL:             t.PRURL,
			Complexity:        b.runConfigFieldsLocked(t.RequestID).complexity,
			ResolvedModel:     t.ResolvedModel,
			CLIVersion:        t.CLIVersion,
			ModelResolution:   t.ModelResolution,
			IssueTitle:        b.runConfigFieldsLocked(t.RequestID).issueTitle,
			PRTitle:           prTitle.title,
			PRTitleURL:        prTitleURL,
			PRTitleUpdatedAt:  formatTimeOrEmpty(prTitle.updatedAt),
			LiveAppURL:        t.LiveAppURL,
			Error:             t.Error,
			Warning:           t.Warning,
			ReviewURL:         t.ReviewURL,
			ReviewGate:        t.ReviewGate,
			StartedAt:         t.StartedAt.UTC().Format(time.RFC3339Nano),
			UpdatedAt:         t.UpdatedAt.UTC().Format(time.RFC3339Nano),
			DurationSeconds:   taskDuration(t.StartedAt, t.UpdatedAt, now, status).Seconds(),
			CanRerun:          canRerun,
			DeleteScope:       deleteScope,
			Logs:              snapshotTaskLogs(t.Logs, opts.logs),
		})
	}
	b.trackMaxConcurrentTasksLocked(tasks)
	if !opts.aggregates {
		return snapshot
	}
	var issueTasks []projectedIssueTask
	if opts.issueTasks != nil {
		snapshot, issueTasks = opts.issueTasks(snapshot, now)
	}
	snapshot.Releases = b.releasesSnapshotLocked()
	snapshot.Stats = b.dashboardStatsLocked(now, tasks, issueTasks)
	snapshot.Repositories = b.repositoriesSnapshotLocked()
	snapshot.CustomLibraryGeneration = b.customLibraryGeneration

	return snapshot
}

func snapshotTaskLogs(logs []TaskLog, mode snapshotLogMode) []TaskLog {
	switch mode {
	case snapshotLogsNone:
		return nil
	case snapshotLogsStream:
		if len(logs) > maxStreamTaskLogs {
			return compactStreamTaskLogs(logs)
		}
	}
	return append([]TaskLog(nil), logs...)
}

// trackMaxConcurrentTasksLocked tracks the peak number of nonterminal broker tasks before issue projection.
func (b *Broker) trackMaxConcurrentTasksLocked(tasks []*taskState) {
	active := 0
	for _, t := range tasks {
		if t != nil && isActiveTaskStatus(t.Status) {
			active++
		}
	}
	if active > b.maxConcurrentTasks {
		b.maxConcurrentTasks = active
	}
}

// NotifyCustomLibraryUpdated bumps the custom library generation counter and
// wakes every subscribed /api/stream client, so the UI can tell a background
// custom library sync changed what tasks are available and refresh itself.
func (b *Broker) NotifyCustomLibraryUpdated() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.customLibraryGeneration++
	b.notifySubscribersLocked()
	b.mu.Unlock()
}

// Task returns a copy of the current task snapshot for one request id.
func (b *Broker) Task(requestID string) (Task, bool) {
	if b == nil {
		return Task{}, false
	}

	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return Task{}, false
	}

	now := b.now().UTC()

	b.mu.Lock()
	defer b.mu.Unlock()

	b.pruneExpiredTasksLocked(now)

	t, ok := b.tasks[requestID]
	if !ok || t == nil {
		return Task{}, false
	}
	_, canRerun := b.runConfigs[requestID]
	status := normalizeTaskTerminalStatus(t.Status)
	prTitle, prTitleURL := taskPRTitle(t)
	return Task{
		RequestID:         t.RequestID,
		Source:            t.Source,
		Prompt:            t.Prompt,
		PromptIsUserInput: t.PromptIsUserInput,
		Images:            append([]PromptImage(nil), t.Images...),
		Assets:            slices.Clone(t.Assets),
		Skill:             t.Skill,
		Workflow:          taskWorkflow(t),
		WorkflowTriggered: t.WorkflowTriggered,
		AgentHarness:      taskAgentHarness(t),
		Repo:              t.Repo,
		Repos:             append([]string(nil), t.Repos...),
		Reviewers:         append([]string(nil), t.Reviewers...),
		BaseBranch:        t.BaseBranch,
		AutoMerge:         t.AutoMerge,
		Status:            status,
		StatusRevision:    t.StatusRevision,
		TimingRevision:    t.TimingRevision,
		TimingAttempt:     t.TimingAttempt,
		NoChanges:         t.NoChanges,
		StatusTransitions: slices.Clone(t.StatusTransitions),
		Stage:             t.Stage,
		StageStatus:       t.StageStatus,
		ExecutionState:    t.ExecutionState,
		ExitCode:          t.ExitCode,
		WorkspaceDir:      t.WorkspaceDir,
		Branch:            t.Branch,
		GitHubIssueURL:    t.GitHubIssueURL,
		PRURL:             t.PRURL,
		ReviewPolicy:      t.ReviewPolicy,
		Complexity:        b.runConfigFieldsLocked(t.RequestID).complexity,
		ResolvedModel:     t.ResolvedModel,
		CLIVersion:        t.CLIVersion,
		ModelResolution:   t.ModelResolution,
		IssueTitle:        b.runConfigFieldsLocked(t.RequestID).issueTitle,
		PRTitle:           prTitle.title,
		PRTitleURL:        prTitleURL,
		PRTitleUpdatedAt:  formatTimeOrEmpty(prTitle.updatedAt),
		LiveAppURL:        t.LiveAppURL,
		Error:             t.Error,
		Warning:           t.Warning,
		ReviewURL:         t.ReviewURL,
		ReviewGate:        t.ReviewGate,
		StartedAt:         t.StartedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:         t.UpdatedAt.UTC().Format(time.RFC3339Nano),
		DurationSeconds:   taskDuration(t.StartedAt, t.UpdatedAt, now, status).Seconds(),
		CanRerun:          canRerun,
		Logs:              append([]TaskLog(nil), t.Logs...),

		PublishedPRURLs:      slices.Sorted(maps.Values(t.PublishedPRs)),
		ReviewFindingsRemain: t.Warning == reviewFindingsWarning,
		ReviewStarted:        t.ReviewStarted,
	}, true
}

// RecordTaskPRTitle updates the title associated with a task's pull request.
func (b *Broker) RecordTaskPRTitle(requestID, prURL, title string) {
	b.recordTaskPRTitle(requestID, prURL, title, taskPRTitleReported)
}

// RecordCreatedTaskPRTitle gives newly created PRs priority on the task card.
func (b *Broker) RecordCreatedTaskPRTitle(requestID, prURL, title string) {
	b.recordTaskPRTitle(requestID, prURL, title, taskPRTitleCreated)
}

type taskPRTitleSource int

type taskPRTitleMetadata struct {
	title     string
	updatedAt time.Time
}

const (
	taskPRTitleReported taskPRTitleSource = iota
	taskPRTitleCreated
	taskPRTitleMonitored
)

func (b *Broker) recordTaskPRTitle(requestID, prURL, title string, source taskPRTitleSource) {
	title = strings.TrimSpace(title)
	if prURL == "" || title == "" {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if t := b.tasks[requestID]; t != nil && setTaskPRTitle(t, prURL, title, b.now(), source) {
		b.notifySubscribersLocked()
	}
}

func (b *Broker) recordVerifiedTaskPR(requestID string, pr verifiedTaskPR) {
	if requestID == "" || pr.URL == "" || pr.Title == "" || pr.VerifiedAt.IsZero() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.tasks[requestID]
	// Recovery can verify a different PR from the one the task is tracking.
	if t != nil && t.PRURL != "" && t.PRURL != pr.URL {
		return
	}
	if b.now().Sub(pr.VerifiedAt) >= verifiedTaskPRRetention ||
		!pr.VerifiedAt.After(b.verifiedTaskPRs[requestID].VerifiedAt) {
		return
	}
	b.verifiedTaskPRs[requestID] = pr
	if t != nil {
		current, _ := taskPRTitle(t)
		if pr.VerifiedAt.After(current.updatedAt) {
			setTaskPRTitle(t, pr.URL, pr.Title, pr.VerifiedAt, taskPRTitleReported)
		}
	}
	b.notifySubscribersLocked()
}

func setTaskPRTitle(t *taskState, prURL, title string, updatedAt time.Time, source taskPRTitleSource) bool {
	created := source == taskPRTitleCreated
	if t.PRTitles[prURL].title == title && (!created || t.CreatedPRURLs[prURL]) {
		return false
	}
	if source == taskPRTitleMonitored {
		_, titledURL := taskPRTitle(t)
		if stringsx.FirstNonEmpty(titledURL, t.PRURL) != prURL {
			return false
		}
		if titledURL != "" {
			// Refresh the displayed title without changing the PR tracked for merge.
			t.PRTitles[prURL] = taskPRTitleMetadata{title: title, updatedAt: updatedAt}
			return true
		}
	}
	if created {
		if t.CreatedPRURLs == nil {
			t.CreatedPRURLs = make(map[string]bool)
		}
		t.CreatedPRURLs[prURL] = true
	}
	if t.PRTitles == nil {
		t.PRTitles = make(map[string]taskPRTitleMetadata)
	}
	t.PRTitles[prURL] = taskPRTitleMetadata{title: title, updatedAt: updatedAt}
	t.TitledPRURLs = slices.DeleteFunc(t.TitledPRURLs, func(url string) bool { return url == prURL })
	t.TitledPRURLs = append(t.TitledPRURLs, prURL)
	t.PRURL = prURL
	return true
}

// RecordTaskRunConfig stores a parsed task run config payload for future reruns.
func (b *Broker) RecordTaskRunConfig(requestID string, runConfigJSON []byte) {
	b.RecordTaskRunConfigWithSource(requestID, runConfigJSON, "")
}

// RecordTaskRunConfigWithSource stores a parsed task run config payload and task start source.
func (b *Broker) RecordTaskRunConfigWithSource(requestID string, runConfigJSON []byte, source string) {
	if b == nil {
		return
	}
	requestID = strings.TrimSpace(requestID)
	runConfigJSON = bytes.TrimSpace(runConfigJSON)
	if requestID == "" || len(runConfigJSON) == 0 {
		return
	}
	cfgCopy := append([]byte(nil), runConfigJSON...)
	var identity struct {
		GitHubIssue *config.GitHubIssueConfig
		Workflow    *config.WorkflowRunConfig
	}
	_ = json.Unmarshal(cfgCopy, &identity)
	issueRoot := issueTaskID(identity.GitHubIssue, identity.Workflow)
	prompt := promptFromRunConfigJSON(cfgCopy)
	images := imagesFromRunConfigJSON(cfgCopy)
	assets := assetsFromRunConfigJSON(cfgCopy)
	baseBranch := branchFromRunConfigJSON(cfgCopy)
	issueURL := githubIssueURLFromRunConfigJSON(cfgCopy)
	prURL := prURLFromRunConfigJSON(cfgCopy)
	repos := reposFromRunConfigJSON(cfgCopy)
	reviewers := reviewersFromRunConfigJSON(cfgCopy)
	workflow := workflowFromRunConfigJSON(cfgCopy)
	workflowTriggered := workflowTriggeredFromRunConfigJSON(cfgCopy)
	agentHarness := agentHarnessFromRunConfigJSON(cfgCopy)
	autoMerge := autoMergeFromRunConfigJSON(cfgCopy)
	source = stringsx.FirstNonEmpty(
		normalizeTaskSource(source),
		sourceFromRunConfigJSON(cfgCopy),
		defaultTaskSourceForRequestID(requestID),
	)
	now := b.now().UTC()

	b.mu.Lock()
	defer b.mu.Unlock()

	b.pruneExpiredTasksLocked(now)

	if issueRoot != "" {
		old := b.taskAttemptRootLocked(requestID)
		if old != issueRoot {
			b.attemptRoots[requestID] = issueRoot
			if attempts := b.attempts[old]; len(attempts) > 0 {
				kept := slices.DeleteFunc(attempts, func(attempt taskAttemptState) bool {
					if attempt.RequestID != requestID {
						return false
					}
					b.attempts[issueRoot] = append(b.attempts[issueRoot], attempt)
					return true
				})
				if len(kept) == 0 {
					b.deleteAttemptChainLocked(old)
				} else {
					b.attempts[old] = kept
				}
			}
		}
	}
	changed := false
	if existing, ok := b.runConfigs[requestID]; !ok || !bytes.Equal(existing, cfgCopy) {
		b.runConfigs[requestID] = cfgCopy
		changed = true
	}
	if next := appendNonEmptyUnique(b.promptedRepos, repos...); !slices.Equal(b.promptedRepos, next) {
		b.promptedRepos = next
		changed = true
	}
	if b.registerRepositoriesLocked(repos, nil) {
		changed = true
	}
	t, taskExists := b.tasks[requestID]
	if !taskExists && !b.isClosedTaskLocked(requestID, now) {
		t = &taskState{
			RequestID:         requestID,
			Source:            source,
			Prompt:            prompt,
			PromptIsUserInput: promptIsUserInputForTask(requestID, prompt),
			Images:            append([]PromptImage(nil), images...),
			Assets:            slices.Clone(assets),
			Workflow:          workflow,
			AgentHarness:      agentHarness,
			Repo:              stringsx.FirstNonEmpty(repos...),
			Repos:             append([]string(nil), repos...),
			Reviewers:         append([]string(nil), reviewers...),
			BaseBranch:        baseBranch,
			AutoMerge:         autoMerge,
			Branch:            baseBranch,
			GitHubIssueURL:    issueURL,
			PRURL:             prURL,
			Status:            "pending",
			Stage:             "task",
			StageStatus:       "queued",
			ExecutionState:    "queued",
			StartedAt:         now,
			UpdatedAt:         now,
		}
		b.registerTaskLocked(t)
		b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
		changed = true
	}
	if source != "" && t != nil && t.Source != source {
		t.Source = source
		b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
		changed = true
	}
	if issueRoot != "" && identity.GitHubIssue.Claim.ID != "" {
		// Issue history is rebuilt from the claim journal after a restart.
		attempts := b.attempts[issueRoot]
		for i := range attempts {
			if attempts[i].RequestID == requestID && attempts[i].Generation != identity.GitHubIssue.Claim.ID {
				attempts[i].Generation = identity.GitHubIssue.Claim.ID
				changed = true
				break
			}
		}
	}
	if t != nil && t.WorkflowTriggered != workflowTriggered {
		t.WorkflowTriggered = workflowTriggered
		changed = true
	}
	if t != nil {
		if policy := b.runConfigFieldsLocked(requestID).reviewPolicy; t.ReviewPolicy != policy {
			t.ReviewPolicy = policy
			changed = true
		}
	}
	if prURL != "" && t != nil && t.PRURL != prURL {
		t.PRURL = prURL
		changed = true
	}
	if t != nil && t.GitHubIssueURL != issueURL {
		t.GitHubIssueURL = issueURL
		changed = true
	}
	if prompt != "" {
		if t != nil {
			promptIsUserInput := promptIsUserInputForTask(requestID, prompt)
			if t.Prompt != prompt {
				t.Prompt = prompt
				changed = true
			}
			if t.PromptIsUserInput != promptIsUserInput {
				t.PromptIsUserInput = promptIsUserInput
				changed = true
			}
		}
	}
	if t != nil && !slices.Equal(t.Assets, assets) {
		t.Assets = slices.Clone(assets)
		changed = true
	}
	if t != nil && !slices.Equal(t.Images, images) {
		t.Images = append([]PromptImage(nil), images...)
		changed = true
	}
	if workflow != "" && t != nil && t.Workflow != workflow {
		t.Workflow = workflow
		changed = true
	}
	if agentHarness != "" && t != nil && t.AgentHarness != agentHarness {
		t.AgentHarness = agentHarness
		changed = true
	}
	if len(repos) > 0 && t != nil {
		if !slices.Equal(t.Repos, repos) {
			t.Repos = append([]string(nil), repos...)
			changed = true
		}
		if repo := stringsx.FirstNonEmpty(repos...); repo != "" && t.Repo != repo {
			t.Repo = repo
			changed = true
		}
	}
	if t != nil && !slices.Equal(t.Reviewers, reviewers) {
		t.Reviewers = append([]string(nil), reviewers...)
		changed = true
	}
	if t != nil && t.AutoMerge != autoMerge {
		t.AutoMerge = autoMerge
		changed = true
	}
	if baseBranch != "" {
		if t != nil {
			if t.BaseBranch != baseBranch {
				t.BaseBranch = baseBranch
				changed = true
			}
			if t.Branch == "" {
				t.Branch = baseBranch
				changed = true
			}
		}
	}
	if changed {
		if t != nil {
			t.UpdatedAt = now
		}
		b.notifySubscribersLocked()
	}
}

// RecordTaskSource updates the start source for an already visible task.
func (b *Broker) RecordTaskSource(requestID string, source string) {
	if b == nil {
		return
	}
	requestID = strings.TrimSpace(requestID)
	source = normalizeTaskSource(source)
	if requestID == "" || source == "" {
		return
	}

	now := b.now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()

	b.pruneExpiredTasksLocked(now)
	t, ok := b.tasks[requestID]
	if !ok || t == nil || t.Source == source {
		return
	}
	t.Source = source
	t.UpdatedAt = now
	b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
	b.notifySubscribersLocked()
}

// RecordRejectedPromptSubmission stores a failed prompt submission so it remains visible in the task list.
func (b *Broker) RecordRejectedPromptSubmission(runConfigJSON []byte, status string, err error) string {
	return b.RecordRejectedPromptSubmissionWithSource(runConfigJSON, status, err, "")
}

// RecordRejectedPromptSubmissionWithSource stores a failed prompt submission with its start source.
func (b *Broker) RecordRejectedPromptSubmissionWithSource(runConfigJSON []byte, status string, err error, source string) string {
	if b == nil {
		return ""
	}

	runConfigJSON = bytes.TrimSpace(runConfigJSON)
	status = strings.TrimSpace(status)
	if status == "" {
		status = "invalid"
	}

	now := b.now().UTC()
	repos := reposFromRunConfigJSON(runConfigJSON)
	baseBranch := branchFromRunConfigJSON(runConfigJSON)
	prompt := promptFromRunConfigJSON(runConfigJSON)
	images := imagesFromRunConfigJSON(runConfigJSON)
	assets := assetsFromRunConfigJSON(runConfigJSON)
	reviewers := reviewersFromRunConfigJSON(runConfigJSON)
	workflow := workflowFromRunConfigJSON(runConfigJSON)
	agentHarness := agentHarnessFromRunConfigJSON(runConfigJSON)
	errText := strings.TrimSpace(errorText(err))
	if errText == "" {
		errText = "prompt submission failed"
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	b.pruneExpiredTasksLocked(now)
	b.rejectedSeq++
	requestID := fmt.Sprintf("local-rejected-%d-%06d", now.Unix(), b.rejectedSeq)
	t := &taskState{
		RequestID:         requestID,
		Source:            stringsx.FirstNonEmpty(normalizeTaskSource(source), sourceFromRunConfigJSON(runConfigJSON), defaultTaskSourceForRequestID(requestID)),
		Prompt:            prompt,
		PromptIsUserInput: promptIsUserInputForTask(requestID, prompt),
		Images:            append([]PromptImage(nil), images...),
		Assets:            slices.Clone(assets),
		Workflow:          workflow,
		AgentHarness:      agentHarness,
		Repo:              stringsx.FirstNonEmpty(repos...),
		Repos:             append([]string(nil), repos...),
		Reviewers:         append([]string(nil), reviewers...),
		BaseBranch:        baseBranch,
		Status:            status,
		Branch:            baseBranch,
		Error:             errText,
		StartedAt:         now,
		UpdatedAt:         now,
		Stage:             "submit",
		StageStatus:       status,
		Logs: []TaskLog{
			{
				Time:   now.Format(time.RFC3339Nano),
				Stream: "meta",
				Text:   "prompt submission failed: " + errText,
			},
		},
	}
	b.tasks[requestID] = t
	b.registerRepositoriesLocked(t.Repos, nil)
	b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
	b.notifySubscribersLocked()
	return requestID
}

func (b *Broker) dashboardStatsLocked(now time.Time, tasks []*taskState, issueTasks []projectedIssueTask) DashboardStats {
	// One claim projection supersedes every worker attempt for the issue,
	// including retries that used different broker roots.
	issueRoots := make(map[string]bool)
	for _, projected := range issueTasks {
		for _, attempt := range projected.task.IssueAttempts {
			if attempt.RequestID != "" {
				root := stringsx.FirstNonEmpty(b.attemptRoots[attempt.RequestID], attempt.RequestID)
				issueRoots[root] = true
			}
		}
	}
	isIssueAttempt := func(requestID string) bool {
		return issueRoots[stringsx.FirstNonEmpty(b.attemptRoots[requestID], requestID)]
	}
	seen := map[string]taskAttemptState{}
	for _, t := range tasks {
		if t == nil || isIssueAttempt(t.RequestID) {
			continue
		}
		if strings.TrimSpace(t.RequestID) == "" {
			continue
		}
		seen[t.RequestID] = taskAttemptState{
			RequestID: t.RequestID,
			Workflow:  taskWorkflow(t),
			Agent:     taskAgentHarness(t),
			Source:    normalizeTaskSource(t.Source),
			Repos:     append([]string(nil), t.Repos...),
			PRURL:     strings.TrimSpace(t.PRURL),
			Status:    normalizeTaskTerminalStatus(t.Status),
			Error:     strings.TrimSpace(t.Error),
			StartedAt: t.StartedAt,
			UpdatedAt: t.UpdatedAt,
		}
	}
	for _, attempts := range b.attempts {
		for _, attempt := range attempts {
			requestID := strings.TrimSpace(attempt.RequestID)
			if requestID == "" || isIssueAttempt(requestID) {
				continue
			}
			seen[requestID] = attempt
		}
	}
	seen = b.collapseAttemptsByRootLocked(seen)
	issueSavedTimings := make(map[string]workflowTiming, len(issueTasks))
	for _, projected := range issueTasks {
		task := projected.task
		issueSavedTimings[task.TaskID] = projected.savedTiming
		repos := task.Repos
		if len(repos) == 0 && task.Repo != "" {
			repos = []string{task.Repo}
		}
		seen[task.TaskID] = taskAttemptState{
			RequestID:    task.TaskID,
			Workflow:     task.Workflow,
			WorkflowID:   task.WorkflowID,
			WorkflowName: task.WorkflowName,
			Agent:        task.AgentHarness,
			Source:       task.Source,
			Repos:        repos,
			PRURL:        task.PRURL,
			Status:       task.Status,
			StartedAt:    parseTimeOrZero(task.StartedAt),
			UpdatedAt:    projected.durationEnd,
		}
	}
	stats := DashboardStats{
		TotalTasks:            len(seen),
		MaxConcurrentTasks:    b.maxConcurrentTasks,
		SessionRuntimeSeconds: taskDuration(b.sessionStartedAt, time.Time{}, now, "").Seconds(),
		UpdatedAt:             now.UTC().Format(time.RFC3339Nano),
	}
	var earliest time.Time
	var totalDuration time.Duration
	durationCount := 0
	successfulTerminals := 0
	workflowGroups := map[string]*TimeStatsGroup{}
	var workflowNamer workflowStatsGroupNamer
	agentGroups := map[string]*TimeStatsGroup{}
	sourceGroups := map[string]*CountStatsGroup{}
	b.updateRepositoryStatsLocked(now, seen)
	// Retry request IDs can be linked to their original task after their first
	// workflow event. Resolve those links when computing the current total.
	workflowTimings := make(map[string]workflowTiming, len(b.workflowTaskTimes))
	for requestID, timing := range b.workflowTaskTimes {
		root := stringsx.FirstNonEmpty(b.attemptRoots[requestID], requestID)
		// Use the claim projection for retained issues so timing is consistent
		// before and after restart, even when a workflow log has no finish time.
		if issueRoots[root] {
			continue
		}
		workflowTimings[root] = workflowTimings[root].include(timing)
	}
	for key, attempt := range seen {
		requestID := attempt.RequestID
		issueTiming, isIssueTask := issueSavedTimings[key]
		startedAt := attempt.StartedAt
		updatedAt := attempt.UpdatedAt
		if startedAt.IsZero() && !isIssueTask {
			startedAt = updatedAt
		}
		if updatedAt.IsZero() {
			updatedAt = startedAt
		}
		rateStart := startedAt
		if rateStart.IsZero() {
			rateStart = updatedAt
		}
		if !rateStart.IsZero() && (earliest.IsZero() || rateStart.Before(earliest)) {
			earliest = rateStart
		}
		status := normalizeTaskTerminalStatus(attempt.Status)
		if isActiveTaskStatus(status) {
			stats.ActiveTasks++
			switch {
			case isPausedTaskStatus(status):
				stats.PausedTasks++
			case isPendingTaskStatus(status):
				stats.PendingTasks++
			default:
				stats.RunningTasks++
			}
		}
		if isSuccessfulTaskStatus(status) {
			stats.CompletedTasks++
			successfulTerminals++
		} else if isFailedTaskStatus(status) {
			stats.FailedTasks++
		} else if isStoppedTaskStatus(status) {
			stats.StoppedTasks++
		}
		reviewAttempt := isReviewTaskAttempt(attempt)
		if reviewAttempt {
			stats.ReviewTasks++
			if isActiveTaskStatus(status) {
				stats.ReviewActiveTasks++
			}
			if isSuccessfulTaskStatus(status) {
				stats.ReviewCompletedTasks++
			}
			if isFailedTaskStatus(status) {
				stats.ReviewFailedTasks++
			}
		}
		if isCompletedTaskStatus(status) && !startedAt.IsZero() && !updatedAt.IsZero() && !updatedAt.Before(startedAt) {
			duration := updatedAt.Sub(startedAt)
			totalDuration += duration
			durationCount++
		}
		duration := taskDuration(startedAt, updatedAt, now, status)
		savedDuration := savedDurationForAttempt(attempt, status, duration)
		if isIssueTask {
			if status == "merged" || (isSuccessfulTaskStatus(status) && issueTiming.complete()) {
				savedDuration = taskDuration(issueTiming.startedAt, issueTiming.finishedAt, now, "completed")
			}
		} else if timing, ok := workflowTimings[key]; ok {
			savedDuration = taskDuration(timing.startedAt, timing.finishedAt, now, "completed")
			delete(workflowTimings, key)
		}
		stats.TotalSavedSeconds += savedDuration.Seconds()
		if reviewAttempt {
			stats.ReviewSavedSeconds += savedDuration.Seconds()
		}
		workflowName := attempt.WorkflowName
		if strings.TrimSpace(workflowName) == "" {
			workflowName = workflowNamer.name(attempt.Workflow)
		}
		addTimeStatsGroupWithSavedDuration(workflowGroups, workflowName, attempt.WorkflowID, status, duration, savedDuration)
		addTimeStatsGroupWithSavedDuration(agentGroups, normalizedGroupName(attempt.Agent, "Unknown Agent"), "", status, duration, savedDuration)
		source := stringsx.FirstNonEmpty(attempt.Source, defaultTaskSourceForRequestID(requestID))
		addCountStatsGroup(sourceGroups, sourceGroupName(source), status)
	}
	// A workflow can finish after its task's live monitor history is gone.
	for _, timing := range workflowTimings {
		stats.TotalSavedSeconds += taskDuration(timing.startedAt, timing.finishedAt, now, "completed").Seconds()
	}
	terminalTasks := stats.CompletedTasks + stats.FailedTasks + stats.StoppedTasks
	if terminalTasks > 0 {
		stats.SuccessRate = float64(successfulTerminals) / float64(terminalTasks)
	}
	if durationCount > 0 {
		stats.AverageDurationSeconds = totalDuration.Seconds() / float64(durationCount)
	}
	if !earliest.IsZero() {
		elapsedHours := now.Sub(earliest).Hours()
		if elapsedHours <= 0 {
			elapsedHours = 1.0 / 3600.0
		}
		stats.VelocityPerHour = float64(stats.TotalTasks) / elapsedHours
		stats.ThroughputPerHour = float64(stats.CompletedTasks) / elapsedHours
	}
	stats.WorkflowTimes = sortedTimeStatsGroups(workflowGroups)
	stats.AgentTimes = sortedTimeStatsGroups(agentGroups)
	stats.SourceMix = sortedCountStatsGroups(sourceGroups)
	return stats
}

func isActiveTaskStatus(status string) bool {
	switch normalizeTaskTerminalStatus(status) {
	case "", "pending", "queued", "admitting", "running", "paused":
		return true
	default:
		return false
	}
}

func isSuccessfulTaskStatus(status string) bool {
	switch normalizeTaskTerminalStatus(status) {
	case "completed", "no_changes", "merged":
		return true
	default:
		return false
	}
}

func isFailedTaskStatus(status string) bool {
	switch normalizeTaskTerminalStatus(status) {
	case "error", "invalid", "duplicate":
		return true
	default:
		return false
	}
}

func isPausedTaskStatus(status string) bool {
	return normalizeTaskTerminalStatus(status) == "paused"
}

func isPendingTaskStatus(status string) bool {
	switch normalizeTaskTerminalStatus(status) {
	case "", "pending", "queued", "admitting":
		return true
	default:
		return false
	}
}

func isStoppedTaskStatus(status string) bool {
	return normalizeTaskTerminalStatus(status) == "stopped"
}

func isReviewTaskAttempt(attempt taskAttemptState) bool {
	return isReviewTask(attempt.Source, attempt.Workflow)
}

func isReviewTask(source, workflow string) bool {
	if normalizeTaskSource(source) == "review" {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(workflow)) {
	case "code-review", "code_review", "pull request code review":
		return true
	default:
		return false
	}
}

func savedDurationForAttempt(attempt taskAttemptState, status string, duration time.Duration) time.Duration {
	if duration <= 0 {
		return 0
	}
	if isReviewTaskAttempt(attempt) {
		return duration
	}
	if isSuccessfulTaskStatus(status) {
		return duration
	}
	return 0
}

func taskDuration(startedAt, updatedAt, now time.Time, status string) time.Duration {
	if startedAt.IsZero() {
		return 0
	}
	end := updatedAt
	if !isCompletedTaskStatus(status) {
		end = now
	}
	if end.IsZero() || end.Before(startedAt) {
		return 0
	}
	return end.Sub(startedAt)
}

func parseTimeOrZero(value string) time.Time {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}
	}
	return t.UTC()
}

func formatTimeOrEmpty(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (b *Broker) releasesSnapshotLocked() []Release {
	if len(b.releases) == 0 {
		return nil
	}
	releases := append([]releaseState(nil), b.releases...)
	sort.Slice(releases, func(i, j int) bool {
		if releases[i].ReleasedAt.Equal(releases[j].ReleasedAt) {
			return releases[i].RequestID > releases[j].RequestID
		}
		return releases[i].ReleasedAt.After(releases[j].ReleasedAt)
	})
	out := make([]Release, 0, len(releases))
	for _, release := range releases {
		out = append(out, Release{
			RequestID:         release.RequestID,
			Prompt:            release.Prompt,
			PromptIsUserInput: release.PromptIsUserInput,
			Skill:             release.Skill,
			Workflow:          release.Workflow,
			AgentHarness:      release.AgentHarness,
			Repo:              release.Repo,
			Repos:             append([]string(nil), release.Repos...),
			BaseBranch:        release.BaseBranch,
			Branch:            release.Branch,
			PRURL:             release.PRURL,
			StartedAt:         formatTimeOrEmpty(release.StartedAt),
			CompletedAt:       formatTimeOrEmpty(release.CompletedAt),
			MergedAt:          formatTimeOrEmpty(release.MergedAt),
			ReleasedAt:        formatTimeOrEmpty(release.ReleasedAt),
			DurationSeconds:   release.Duration.Seconds(),
		})
	}
	return out
}

func (b *Broker) repositoriesSnapshotLocked() []Repository {
	if len(b.repositories) == 0 {
		return nil
	}
	repos := append([]Repository(nil), b.repositories...)
	sort.SliceStable(repos, func(i, j int) bool {
		left := strings.ToLower(stringsx.FirstNonEmpty(repos[i].FullName, repos[i].HTMLURL, repos[i].Key))
		right := strings.ToLower(stringsx.FirstNonEmpty(repos[j].FullName, repos[j].HTMLURL, repos[j].Key))
		return left < right
	})
	for i := range repos {
		repos[i].PullRequests = append([]string(nil), repos[i].PullRequests...)
	}
	return repos
}

func (b *Broker) SetGitHubRepositories(repos []GitHubRepo) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.registerRepositoriesLocked(nil, repos) {
		b.notifySubscribersLocked()
	}
}

func (b *Broker) registerRepositoriesLocked(values []string, githubRepos []GitHubRepo) bool {
	if b.repoIndex == nil {
		b.repoIndex = map[string]int{}
	}
	changed := false
	for _, value := range values {
		key := repositoryKey(value)
		if key == "" {
			continue
		}
		if _, ok := b.repoIndex[key]; ok {
			continue
		}
		b.repoIndex[key] = len(b.repositories)
		b.repositories = append(b.repositories, Repository{
			Key:        key,
			Name:       repositoryNameFromValue(value),
			FullName:   repositoryFullNameFromValue(value),
			HTMLURL:    repositoryHTMLURLFromKey(key),
			Visibility: RepositoryVisibilityUnknown,
			OwnerKind:  RepositoryOwnerUnknown,
		})
		changed = true
	}
	for _, repo := range githubRepos {
		key := repositoryKey(stringsx.FirstNonEmpty(repo.FullName, repo.HTMLURL, repo.Name))
		if key == "" {
			continue
		}
		next := repositoryFromGitHubRepo(key, repo)
		if idx, ok := b.repoIndex[key]; ok {
			current := b.repositories[idx]
			next.Stats = current.Stats
			next.PullRequests = current.PullRequests
			b.repositories[idx] = mergeRepository(current, next)
			changed = true
			continue
		}
		b.repoIndex[key] = len(b.repositories)
		b.repositories = append(b.repositories, next)
		changed = true
	}
	return changed
}

func (b *Broker) updateRepositoryStatsLocked(now time.Time, attempts map[string]taskAttemptState) {
	for i := range b.repositories {
		b.repositories[i].Stats = RepositoryStats{}
		b.repositories[i].PullRequests = nil
	}
	for _, attempt := range attempts {
		repos := appendNonEmptyUnique(nil, attempt.Repos...)
		b.registerRepositoriesLocked(repos, nil)
		for _, repoValue := range repos {
			key := repositoryKey(repoValue)
			idx, ok := b.repoIndex[key]
			if !ok {
				continue
			}
			addRepositoryAttemptStats(&b.repositories[idx].Stats, attempt, now)
			if prURL := strings.TrimSpace(attempt.PRURL); prURL != "" {
				b.repositories[idx].PullRequests = appendNonEmptyUnique(b.repositories[idx].PullRequests, prURL)
			}
		}
	}
}

func addRepositoryAttemptStats(stats *RepositoryStats, attempt taskAttemptState, now time.Time) {
	if stats == nil {
		return
	}
	status := normalizeTaskTerminalStatus(attempt.Status)
	duration := taskDuration(attempt.StartedAt, attempt.UpdatedAt, now, status)
	stats.TotalTasks++
	if isActiveTaskStatus(status) {
		stats.ActiveTasks++
	}
	if isSuccessfulTaskStatus(status) {
		stats.CompletedTasks++
	}
	if isFailedTaskStatus(status) {
		stats.FailedTasks++
	}
	stats.TotalSavedSeconds += savedDurationForAttempt(attempt, status, duration).Seconds()
	stats.TotalDurationSeconds += duration.Seconds()
	completed := stats.TotalTasks - stats.ActiveTasks
	if completed > 0 {
		stats.AverageDurationSeconds = stats.TotalDurationSeconds / float64(stats.TotalTasks)
	}
}

func taskWorkflow(t *taskState) string {
	if t == nil {
		return ""
	}
	return stringsx.FirstNonEmpty(t.Workflow, t.Skill)
}

func taskPRTitle(t *taskState) (taskPRTitleMetadata, string) {
	if len(t.CreatedPRURLs) > 0 && !t.CreatedPRURLs[t.PRURL] {
		for _, url := range slices.Backward(t.TitledPRURLs) {
			if t.CreatedPRURLs[url] {
				return t.PRTitles[url], url
			}
		}
	}
	if metadata := t.PRTitles[t.PRURL]; metadata.title != "" {
		return metadata, t.PRURL
	}
	// Multi-repo completion can select a PR without a recorded title.
	if len(t.TitledPRURLs) > 0 {
		url := t.TitledPRURLs[len(t.TitledPRURLs)-1]
		return t.PRTitles[url], url
	}
	return taskPRTitleMetadata{}, ""
}

func taskAgentHarness(t *taskState) string {
	if t == nil {
		return ""
	}
	return stringsx.FirstNonEmpty(t.AgentHarness, agentHarnessFromStage(t.Stage))
}

// workflowStatsGroupNamer maps workflow names to their stats group label. It
// loads the library catalog at most once, on first use, so a dashboard pass
// over many attempts does not re-read the catalog from disk per attempt.
type workflowStatsGroupNamer struct {
	loaded       bool
	displayNames map[string]string
}

func (n *workflowStatsGroupNamer) name(workflow string) string {
	workflow = normalizedGroupName(workflow, "Ad Hoc Prompt")
	if !n.loaded {
		n.loaded = true
		n.displayNames = libraryTaskDisplayNames()
	}
	if displayName := n.displayNames[strings.TrimSpace(workflow)]; displayName != "" {
		return displayName
	}
	return workflow
}

// libraryTaskDisplayNames returns trimmed task name -> trimmed display name for
// the customized library catalog. The first matching task name wins.
func libraryTaskDisplayNames() map[string]string {
	catalog, err := library.LoadCustomizedCatalog(library.DefaultDir)
	if err != nil {
		return nil
	}
	summaries := catalog.Summaries()
	names := make(map[string]string, len(summaries))
	for _, task := range summaries {
		name := strings.TrimSpace(task.Name)
		if _, exists := names[name]; exists {
			continue
		}
		names[name] = strings.TrimSpace(task.DisplayName)
	}
	return names
}

func addTimeStatsGroupWithSavedDuration(groups map[string]*TimeStatsGroup, name, workflowID, status string, duration, savedDuration time.Duration) {
	if groups == nil {
		return
	}
	name = normalizedGroupName(name, "Unknown")
	key := "name:" + name
	if workflowID != "" {
		key = "id:" + workflowID
	}
	group := groups[key]
	if group == nil {
		group = &TimeStatsGroup{Name: name, WorkflowID: workflowID}
		groups[key] = group
	} else if name < group.Name {
		// A workflow can have multiple captured names after a rename.
		group.Name = name
	}
	group.Tasks++
	if isActiveTaskStatus(status) {
		group.ActiveTasks++
	}
	if isSuccessfulTaskStatus(status) {
		group.CompletedTasks++
	}
	group.TotalSavedSeconds += savedDuration.Seconds()
	group.TotalDurationSeconds += duration.Seconds()
	completed := group.Tasks - group.ActiveTasks
	if completed > 0 {
		group.AverageDurationSeconds = group.TotalDurationSeconds / float64(group.Tasks)
	}
}

func sortedTimeStatsGroups(groups map[string]*TimeStatsGroup) []TimeStatsGroup {
	if len(groups) == 0 {
		return nil
	}
	out := make([]TimeStatsGroup, 0, len(groups))
	for _, group := range groups {
		if group == nil {
			continue
		}
		out = append(out, *group)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TotalSavedSeconds == out[j].TotalSavedSeconds {
			if out[i].Name == out[j].Name {
				return out[i].WorkflowID < out[j].WorkflowID
			}
			return out[i].Name < out[j].Name
		}
		return out[i].TotalSavedSeconds > out[j].TotalSavedSeconds
	})
	return out
}

func addCountStatsGroup(groups map[string]*CountStatsGroup, name, status string) {
	if groups == nil {
		return
	}
	group := groups[name]
	if group == nil {
		group = &CountStatsGroup{Name: name}
		groups[name] = group
	}
	group.Tasks++
	if isActiveTaskStatus(status) {
		group.ActiveTasks++
	}
	if isSuccessfulTaskStatus(status) {
		group.CompletedTasks++
	}
	if isFailedTaskStatus(status) {
		group.FailedTasks++
	}
}

func sortedCountStatsGroups(groups map[string]*CountStatsGroup) []CountStatsGroup {
	if len(groups) == 0 {
		return nil
	}
	out := make([]CountStatsGroup, 0, len(groups))
	for _, group := range groups {
		if group == nil {
			continue
		}
		out = append(out, *group)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Tasks == out[j].Tasks {
			return out[i].Name < out[j].Name
		}
		return out[i].Tasks > out[j].Tasks
	})
	return out
}

func sourceGroupName(source string) string {
	switch normalizeTaskSource(source) {
	case "chat":
		return "Chat"
	case "json":
		return "JSON"
	case "library", "review":
		return "Library"
	case "github_issues":
		return "GitHub Issues"
	default:
		return "Prompt"
	}
}

func normalizedGroupName(name, fallback string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	return fallback
}

// runConfigFields holds the values ensureTaskLocked derives from a stored run
// config payload. Every field is a pure function of the payload bytes.
type runConfigFields struct {
	reviewPolicy TaskReviewPolicy
	complexity   string
	raw          []byte
	images       []PromptImage
	assets       []githubassets.Asset
	workflow     string
	agentHarness string
	reviewers    []string
	source       string
	branch       string
	prURL        string
	issueTitle   string
	autoMerge    bool
}

// runConfigFieldsLocked returns the decoded fields for requestID's stored run
// config, decoding at most once per stored payload. Callers must clone the
// returned slices before handing them out.
func (b *Broker) runConfigFieldsLocked(requestID string) runConfigFields {
	raw := b.runConfigs[requestID]
	if len(raw) == 0 {
		return runConfigFields{}
	}
	if cached, ok := b.runConfigFieldCache[requestID]; ok && len(cached.raw) == len(raw) && &cached.raw[0] == &raw[0] {
		return cached
	}
	var requested struct {
		Complexity string                    `json:"complexity"`
		Workflow   *config.WorkflowRunConfig `json:"workflow"`
		Review     *config.ReviewConfig      `json:"review"`
	}
	_ = json.Unmarshal(raw, &requested)
	fields := runConfigFields{
		complexity:   requested.Complexity,
		raw:          raw,
		images:       imagesFromRunConfigJSON(raw),
		assets:       assetsFromRunConfigJSON(raw),
		workflow:     workflowFromRunConfigJSON(raw),
		agentHarness: agentHarnessFromRunConfigJSON(raw),
		reviewers:    reviewersFromRunConfigJSON(raw),
		source:       sourceFromRunConfigJSON(raw),
		branch:       branchFromRunConfigJSON(raw),
		prURL:        prURLFromRunConfigJSON(raw),
		issueTitle:   issueTitleFromRunConfigJSON(raw),
		autoMerge:    autoMergeFromRunConfigJSON(raw),
	}
	fields.reviewPolicy = taskReviewPolicy(requested.Workflow, requested.Review != nil || fields.workflow == "code-review")
	if b.runConfigFieldCache == nil {
		b.runConfigFieldCache = map[string]runConfigFields{}
	}
	b.runConfigFieldCache[requestID] = fields
	return fields
}

func (b *Broker) taskPromptLocked(requestID string) string {
	if b == nil {
		return ""
	}
	return promptFromRunConfigJSON(b.runConfigs[requestID])
}

// TaskRunConfig returns a copy of the stored run config payload for requestID.
func (b *Broker) TaskRunConfig(requestID string) ([]byte, bool) {
	if b == nil {
		return nil, false
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, false
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	runConfigJSON, ok := b.runConfigs[requestID]
	if !ok || len(runConfigJSON) == 0 {
		return nil, false
	}
	return append([]byte(nil), runConfigJSON...), true
}

// DropTaskRunConfig removes stored rerun config for tasks that no longer need task-level reruns.
func (b *Broker) DropTaskRunConfig(requestID string) {
	if b == nil {
		return
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.runConfigs, requestID)
	delete(b.runConfigFieldCache, requestID)
}

// RecordReleaseFromTask stores a release entry for a merged pull request.
func (b *Broker) RecordReleaseFromTask(task Task, mergedAt string) {
	if b == nil {
		return
	}
	requestID := strings.TrimSpace(task.RequestID)
	prURL := strings.TrimSpace(task.PRURL)
	if requestID == "" || prURL == "" {
		return
	}

	now := b.now().UTC()
	startedAt := parseTimeOrZero(task.StartedAt)
	completedAt := parseTimeOrZero(task.UpdatedAt)
	mergedTime := parseTimeOrZero(mergedAt)
	if mergedTime.IsZero() {
		mergedTime = now
	}
	duration := time.Duration(0)
	if task.DurationSeconds > 0 {
		duration = time.Duration(task.DurationSeconds * float64(time.Second))
	} else if !startedAt.IsZero() && !completedAt.IsZero() && completedAt.After(startedAt) {
		duration = completedAt.Sub(startedAt)
	}

	release := releaseState{
		RequestID:         requestID,
		Prompt:            strings.TrimSpace(task.Prompt),
		PromptIsUserInput: task.PromptIsUserInput,
		Skill:             strings.TrimSpace(task.Skill),
		Workflow:          strings.TrimSpace(task.Workflow),
		AgentHarness:      strings.TrimSpace(task.AgentHarness),
		Repo:              strings.TrimSpace(task.Repo),
		Repos:             append([]string(nil), task.Repos...),
		BaseBranch:        strings.TrimSpace(task.BaseBranch),
		Branch:            strings.TrimSpace(task.Branch),
		PRURL:             prURL,
		StartedAt:         startedAt,
		CompletedAt:       completedAt,
		MergedAt:          mergedTime,
		ReleasedAt:        now,
		Duration:          duration,
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	for i := range b.releases {
		if b.releases[i].RequestID == requestID {
			b.releases[i] = release
			b.notifySubscribersLocked()
			return
		}
	}
	b.releases = append([]releaseState{release}, b.releases...)
	if len(b.releases) > defaultMaxReleases {
		b.releases = b.releases[:defaultMaxReleases]
	}
	b.notifySubscribersLocked()
}

func (b *Broker) recordRetainedIssueStop(requestID, prURL, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now().UTC()
	task := b.tasks[requestID]
	if task == nil && prURL != "" {
		// Keep checking the retained PR for an external merge.
		task = b.ensureTaskLocked(requestID, now)
	}
	if task != nil && !isSuccessfulTaskStatus(task.Status) && task.Status != "stopped" {
		b.updateTaskFromLineLocked(task, "task status=stopped", map[string]string{
			"err":    reason,
			"pr_url": stringsx.FirstNonEmpty(task.PRURL, prURL),
		}, now)
	}
	b.notifySubscribersLocked()
}

func (b *Broker) recordRetainedIssueCheckState(requestID, prURL, failure string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	task := b.tasks[requestID]
	if task == nil {
		return
	}
	now := b.now().UTC()
	if failure != "" && !isCompletedTaskStatus(task.Status) {
		task.Warning = ""
		task.Stage, task.StageStatus = "checks", "error"
		b.updateTaskFromLineLocked(task, "task status=error", map[string]string{"err": failure, "pr_url": prURL}, now)
	} else if failure == "" && task.Status == "error" {
		task.TerminalAt = time.Time{}
		b.updateTaskFromLineLocked(task, "task status=queued ", map[string]string{"action": "wait_for_github_checks"}, now)
	} else {
		return
	}
	b.notifySubscribersLocked()
}

func (b *Broker) backfillReleaseMergeTime(requestID, prURL string, mergedAt time.Time) {
	if b == nil || mergedAt.IsZero() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.releases {
		release := &b.releases[i]
		if release.RequestID == requestID && strings.EqualFold(release.PRURL, prURL) {
			if !release.MergedAt.Equal(mergedAt) {
				release.MergedAt = mergedAt
				b.notifySubscribersLocked()
			}
			return
		}
	}
}

// MarkTaskPRMerged marks the originating task as done after its pull request merges.
func (b *Broker) MarkTaskPRMerged(requestID string, mergedAt string) error {
	if b == nil {
		return ErrTaskNotFound
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ErrTaskNotFound
	}

	now := b.now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()

	task, ok := b.tasks[requestID]
	if !ok || task == nil {
		return ErrTaskNotFound
	}
	if !isCompletedTaskStatus(task.Status) {
		return ErrTaskNotCompleted
	}

	b.markTaskPRMergedLocked(task, parseTimeOrZero(mergedAt), now)
	b.notifySubscribersLocked()
	return nil
}

func (b *Broker) markTaskPRMergedLocked(task *taskState, mergedTime, now time.Time) {
	if mergedTime.IsZero() {
		mergedTime = now
	}
	if task.Status != "merged" {
		previousStatus := task.Status
		task.Status = "merged"
		task.recordStatusTransition(previousStatus)
	}
	task.Stage = "finalize"
	task.StageStatus = "merged"
	task.ExecutionState = ""
	task.Error, task.Warning, task.ReviewGate = "", "", ""
	task.ExitCode = 0
	task.TerminalAt = now
	task.UpdatedAt = mergedTime
	b.recordTaskAttemptLocked(
		b.taskAttemptRootLocked(task.RequestID),
		task.RequestID,
		"",
		task.Status,
		task.Error,
		task.Workflow,
		task.AgentHarness,
		task.Source,
		task.Repos,
		task.PRURL,
		mergedTime,
	)
}

func (b *Broker) applyWorkflowMergeLocked(requestID string, mergedTime, now time.Time) {
	if mergedTime.IsZero() {
		mergedTime = now
	}
	if task := b.tasks[requestID]; task != nil {
		if task.Status != "merged" {
			b.markTaskPRMergedLocked(task, mergedTime, now)
		}
		return
	}
	// Review may remain pending after the task expires from the live monitor.
	attempts := b.attempts[b.taskAttemptRootLocked(requestID)]
	for i := range attempts {
		if attempts[i].RequestID == requestID && attempts[i].Status != "merged" {
			attempts[i].Status = "merged"
			attempts[i].Error = ""
			attempts[i].UpdatedAt = mergedTime
			return
		}
	}
}

func (b *Broker) recordRecoveredIssueMerge(requestID string, startedAt, mergedAt time.Time) {
	if requestID == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, forgotten := b.forgottenTasks[requestID]; forgotten {
		return
	}
	timing := b.workflowTaskTimes[requestID]
	if !startedAt.IsZero() && (timing.startedAt.IsZero() || startedAt.Before(timing.startedAt)) {
		timing.startedAt = startedAt
	}
	if !timing.startedAt.IsZero() && !mergedAt.IsZero() {
		timing.finishedAt = mergedAt
		if b.workflowTaskTimes == nil {
			b.workflowTaskTimes = make(map[string]workflowTiming)
		}
		b.workflowTaskTimes[requestID] = timing
	}
}

// TaskAttempts returns a copy of internal attempt records for requestID's root task.
func (b *Broker) TaskAttempts(requestID string) []TaskAttempt {
	if b == nil {
		return nil
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil
	}

	b.mu.RLock()
	defer b.mu.RUnlock()

	root := strings.TrimSpace(b.attemptRoots[requestID])
	if root == "" {
		root = requestID
	}
	attempts := b.attempts[root]
	out := make([]TaskAttempt, 0, len(attempts))
	for _, attempt := range attempts {
		out = append(out, TaskAttempt{
			RequestID: attempt.RequestID,
			RerunOf:   attempt.RerunOf,
			Status:    attempt.Status,
			Error:     attempt.Error,
			StartedAt: attempt.StartedAt.UTC().Format(time.RFC3339Nano),
			UpdatedAt: attempt.UpdatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return out
}

// RecordTaskRerunAttempt links a newly queued rerun to the original task attempt chain.
func (b *Broker) RecordTaskRerunAttempt(rerunOf, requestID string) {
	if b == nil {
		return
	}
	rerunOf = strings.TrimSpace(rerunOf)
	requestID = strings.TrimSpace(requestID)
	if rerunOf == "" || requestID == "" {
		return
	}

	now := b.now().UTC()
	b.mu.Lock()
	defer b.mu.Unlock()

	root := b.taskAttemptRootLocked(rerunOf)
	if own := b.attemptRoots[requestID]; strings.HasPrefix(own, "github-issue-") {
		root = own
	}
	if root == "" {
		root = rerunOf
	}
	source := ""
	var repos []string
	prURL := ""
	if t, ok := b.tasks[rerunOf]; ok && t != nil {
		source = t.Source
		repos = append([]string(nil), t.Repos...)
		prURL = t.PRURL
	}
	b.recordTaskAttemptLocked(root, requestID, rerunOf, "queued", "", "", "", source, repos, prURL, now)
	b.notifySubscribersLocked()
}

// CloseTask removes a terminal task from the live task list while retaining its rerun config.
func (b *Broker) CloseTask(requestID string) error {
	if b == nil {
		return ErrTaskNotFound
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ErrTaskNotFound
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	if err := b.closeTaskLocked(requestID); err != nil {
		return err
	}
	b.notifySubscribersLocked()
	return nil
}

// ForgetTask deletes a terminal task (including closed history) and its completed
// attempt chain from dashboard metrics. Active sibling attempts are retained.
func (b *Broker) ForgetTask(requestID string) error {
	_, err := b.forgetTask(requestID, nil)
	return err
}

// A non-nil generations scope binds deletion to the completed attempts seen by the caller.
// The bool reports whether the target itself was removed and needs cleanup.
func (b *Broker) forgetTask(requestID string, generations map[string]string) (bool, error) {
	if b == nil {
		return false, ErrTaskNotFound
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return false, ErrTaskNotFound
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	root := stringsx.FirstNonEmpty(b.attemptRoots[requestID], requestID)
	if generations != nil {
		generation := generations[requestID]
		if generation == "" {
			return false, ErrTaskNotFound
		}
		if !slices.ContainsFunc(b.attempts[root], func(attempt taskAttemptState) bool {
			return attempt.RequestID == requestID && attempt.Generation == generation && isCompletedTaskStatus(attempt.Status)
		}) {
			// A narrower delete may have removed the target. Use its original root
			// to finish the scope without cleaning up the target again.
			forgottenRoot, ok := b.forgottenAttempts[taskResult{requestID, generation}]
			if !ok || !b.forgetTaskAttemptsLocked(forgottenRoot, generations) {
				return false, ErrTaskNotFound
			}
			b.notifySubscribersLocked()
			return false, nil
		}
	}
	if task, ok := b.tasks[requestID]; ok {
		if task == nil || !isCompletedTaskStatus(task.Status) {
			return false, ErrTaskNotCompleted
		}
	} else if _, ok := b.attemptRoots[requestID]; !ok {
		return false, ErrTaskNotFound
	}
	b.forgetTaskAttemptsLocked(root, generations)
	b.notifySubscribersLocked()
	return true, nil
}

func (b *Broker) completedAttemptGenerations(requestID string) map[string]string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.completedAttemptGenerationsLocked(stringsx.FirstNonEmpty(b.attemptRoots[requestID], requestID))
}

func (b *Broker) completedAttemptGenerationsLocked(root string) map[string]string {
	generations := make(map[string]string)
	for _, attempt := range b.attempts[root] {
		if isCompletedTaskStatus(attempt.Status) {
			generations[attempt.RequestID] = attempt.Generation
		}
	}
	return generations
}

func (b *Broker) closeTaskLocked(requestID string) error {
	task, ok := b.tasks[requestID]
	if !ok {
		return ErrTaskNotFound
	}
	if !isCompletedTaskStatus(task.Status) {
		return ErrTaskNotCompleted
	}

	delete(b.tasks, requestID)
	b.closedTasks[requestID] = b.now().UTC()
	return nil
}

// Keep active siblings and any siblings outside the requested deletion scope.
func (b *Broker) forgetTaskAttemptsLocked(root string, generations map[string]string) bool {
	now := b.now().UTC()
	attempts := b.attempts[root]
	if b.forgottenTasks == nil {
		b.forgottenTasks = make(map[string]struct{})
	}
	kept := make([]taskAttemptState, 0, len(attempts))
	for _, attempt := range attempts {
		if generations != nil && (attempt.Generation == "" || generations[attempt.RequestID] != attempt.Generation ||
			!isCompletedTaskStatus(attempt.Status)) {
			kept = append(kept, attempt)
			continue
		}
		if task, ok := b.tasks[attempt.RequestID]; ok && task != nil && isActiveTaskStatus(task.Status) {
			kept = append(kept, attempt)
			continue
		}
		delete(b.tasks, attempt.RequestID)
		b.closedTasks[attempt.RequestID] = now
		delete(b.attemptRoots, attempt.RequestID)
		delete(b.workflowTaskTimes, attempt.RequestID)
		b.forgottenTasks[attempt.RequestID] = struct{}{}
		if attempt.Generation != "" && isCompletedTaskStatus(attempt.Status) {
			b.forgottenAttempts[taskResult{attempt.RequestID, attempt.Generation}] = root
		}
	}
	if generations != nil && len(kept) == len(attempts) {
		return false
	}
	if len(kept) == 0 {
		delete(b.attemptRoots, root)
		b.deleteAttemptChainLocked(root)
	} else {
		b.attempts[root] = kept
	}
	return len(kept) < len(attempts)
}

func (b *Broker) deleteAttemptChainLocked(root string) {
	delete(b.attempts, root)
	maps.DeleteFunc(b.forgottenAttempts, func(_ taskResult, forgottenRoot string) bool {
		return forgottenRoot == root
	})
}

func (b *Broker) pruneExpiredTasksLocked(now time.Time) {
	maps.DeleteFunc(b.closedIssueTasks, func(_ taskResult, closedAt time.Time) bool {
		return now.Sub(closedAt) >= defaultClosedTaskRetention
	})
	for requestID, pr := range b.verifiedTaskPRs {
		if now.Sub(pr.VerifiedAt) >= verifiedTaskPRRetention {
			delete(b.verifiedTaskPRs, requestID)
		}
	}
	for requestID, task := range b.tasks {
		if task == nil || !isCompletedTaskStatus(task.Status) {
			continue
		}
		terminalAt := task.TerminalAt
		if terminalAt.IsZero() {
			terminalAt = task.UpdatedAt
		}
		if !terminalAt.IsZero() && now.Sub(terminalAt) >= defaultTerminalTaskTimeout {
			delete(b.tasks, requestID)
			b.closedTasks[requestID] = now.UTC()
		}
	}
	for requestID, closedAt := range b.closedTasks {
		if now.Sub(closedAt) < defaultClosedTaskRetention {
			continue
		}
		delete(b.closedTasks, requestID)
		delete(b.runConfigs, requestID)
		delete(b.runConfigFieldCache, requestID)
	}
}

func (b *Broker) isClosedTaskLocked(requestID string, now time.Time) bool {
	closedAt, ok := b.closedTasks[requestID]
	if !ok {
		return false
	}
	if now.Sub(closedAt) >= defaultClosedTaskRetention {
		delete(b.closedTasks, requestID)
		delete(b.runConfigs, requestID)
		delete(b.runConfigFieldCache, requestID)
		return false
	}
	return true
}

// Subscribe returns a change notification channel and cancel function.
func (b *Broker) Subscribe() (<-chan struct{}, func()) {
	if b == nil {
		ch := make(chan struct{})
		close(ch)
		return ch, func() {}
	}

	ch := make(chan struct{}, 1)
	b.mu.Lock()
	b.subs[ch] = struct{}{}
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.mu.Unlock()
	}

	return ch, cancel
}

func (b *Broker) ensureTaskLocked(requestID string, now time.Time) *taskState {
	if existing, ok := b.tasks[requestID]; ok {
		if existing.Prompt == "" {
			existing.Prompt = b.taskPromptLocked(requestID)
			existing.PromptIsUserInput = promptIsUserInputForTask(requestID, existing.Prompt)
		}
		fields := b.runConfigFieldsLocked(requestID)
		if existing.ReviewPolicy == (TaskReviewPolicy{}) {
			existing.ReviewPolicy = fields.reviewPolicy
		}
		if len(existing.Assets) == 0 {
			existing.Assets = slices.Clone(fields.assets)
		}
		if len(existing.Images) == 0 {
			existing.Images = slices.Clone(fields.images)
		}
		if existing.Workflow == "" {
			existing.Workflow = fields.workflow
		}
		if existing.AgentHarness == "" {
			existing.AgentHarness = fields.agentHarness
		}
		if len(existing.Reviewers) == 0 {
			existing.Reviewers = slices.Clone(fields.reviewers)
		}
		if existing.Source == "" {
			existing.Source = stringsx.FirstNonEmpty(fields.source, defaultTaskSourceForRequestID(requestID))
		}
		if existing.BaseBranch == "" {
			existing.BaseBranch = fields.branch
		}
		if existing.Branch == "" {
			existing.Branch = fields.branch
		}
		if existing.PRURL == "" {
			existing.PRURL = fields.prURL
		}
		existing.AutoMerge = fields.autoMerge
		if !isCompletedTaskStatus(existing.Status) {
			existing.UpdatedAt = now
		}
		b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", existing.Status, existing.Error, existing.Workflow, existing.AgentHarness, existing.Source, existing.Repos, existing.PRURL, now)
		return existing
	}

	prompt := b.taskPromptLocked(requestID)
	fields := b.runConfigFieldsLocked(requestID)
	t := &taskState{
		ReviewPolicy:      fields.reviewPolicy,
		RequestID:         requestID,
		Source:            stringsx.FirstNonEmpty(fields.source, defaultTaskSourceForRequestID(requestID)),
		Prompt:            prompt,
		PromptIsUserInput: promptIsUserInputForTask(requestID, prompt),
		Images:            slices.Clone(fields.images),
		Assets:            slices.Clone(fields.assets),
		Workflow:          fields.workflow,
		AgentHarness:      fields.agentHarness,
		Reviewers:         slices.Clone(fields.reviewers),
		BaseBranch:        fields.branch,
		Branch:            fields.branch,
		PRURL:             fields.prURL,
		AutoMerge:         fields.autoMerge,
		Status:            "pending",
		StartedAt:         now,
		UpdatedAt:         now,
	}
	b.registerTaskLocked(t)
	b.recordTaskAttemptLocked(b.taskAttemptRootLocked(requestID), requestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
	return t
}

func (b *Broker) registerTaskLocked(t *taskState) {
	b.tasks[t.RequestID] = t
	b.pendingTiming = slices.DeleteFunc(b.pendingTiming, func(event Event) bool {
		if event.RequestID != t.RequestID {
			return false
		}
		b.recordTaskTimingLocked(t, event, parseKVFields(event.Line))
		return true
	})
}

func canApplyTaskLog(t *taskState, line string, fields map[string]string, admittedRetry bool) bool {
	if !isCompletedTaskStatus(t.Status) {
		return true
	}
	if !strings.HasPrefix(line, "task status=") {
		return false
	}
	if admittedRetry && t.Status != "merged" && fields["status"] == "queued" {
		return true
	}
	status := normalizeTaskTerminalStatus(fields["status"])
	// A detailed final error can follow an earlier failure summary.
	return isFinalTaskLifecycleLine(fields) && isCompletedTaskStatus(status) &&
		t.Status == "error" && (status == "error" || t.TerminalAt.IsZero())
}

func (b *Broker) updateTaskFromLineLocked(t *taskState, line string, fields map[string]string, now time.Time) {
	previousStatus := normalizeTaskTerminalStatus(t.Status)
	defer func() {
		if t != nil {
			if isCompletedTaskStatus(t.Status) {
				t.ExecutionState = ""
			}
			if normalizeTaskTerminalStatus(t.Status) != previousStatus {
				t.recordStatusTransition(previousStatus)
			}
			if t.TerminalAt.IsZero() && strings.HasPrefix(line, "task status=") && isFinalTaskLifecycleLine(fields) && isCompletedTaskStatus(t.Status) {
				t.TerminalAt = now
			}
			b.registerRepositoriesLocked(t.Repos, nil)
			b.recordTaskAttemptLocked(b.taskAttemptRootLocked(t.RequestID), t.RequestID, "", t.Status, t.Error, t.Workflow, t.AgentHarness, t.Source, t.Repos, t.PRURL, now)
		}
	}()

	t.UpdatedAt = now
	t.LiveAppURL = stringsx.FirstNonEmpty(taskLiveAppURLFromFields(fields), t.LiveAppURL)
	if isFinalTaskLifecycleLine(fields) {
		for _, target := range splitCommaSeparatedNonEmpty(fields["pr_urls"]) {
			t.recordPublishedPR(target)
		}
	}

	// Recovery reuses the task ID. Clear the previous terminal state before
	// the new workflow activation starts polling the queued task.
	if strings.HasPrefix(line, "task status=queued ") && (fields["action"] == "resume_draft_verification" || fields["action"] == "retry_task") {
		t.Status = "pending"
		t.Stage, t.StageStatus = "task", "queued"
		t.ExecutionState = "queued"
		t.Error, t.Warning, t.ReviewURL, t.ReviewGate = "", "", "", ""
		t.ExitCode = 0
		t.NoChanges = false
		t.TerminalAt = time.Time{}
	}
	if strings.HasPrefix(line, "task status=queued ") && fields["action"] == "wait_for_github_checks" {
		t.Status, t.Stage, t.StageStatus = "pending", "checks", "waiting"
		t.ExecutionState = "waiting_for_github"
		t.Error, t.ReviewURL, t.ReviewGate = "", "", ""
		t.Warning = "Verification will retry automatically."
		t.ExitCode = 0
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
	}

	if strings.HasPrefix(line, "task status=queued ") && !isCompletedTaskStatus(t.Status) {
		if fields["action"] == "wait_for_workspace" {
			t.StageStatus = "waiting_workspace"
		}
		if fields["action"] != "wait_for_github_checks" {
			t.ExecutionState = "queued"
			if t.Status != "paused" {
				t.Status = "pending"
			}
		}
	}
	if strings.HasPrefix(line, "task status=admitted ") && fields["action"] == "resume_workspace" {
		t.Status, t.StageStatus, t.ExecutionState = "running", "start", "running"
	}
	if strings.HasPrefix(line, "task request_id=") && !isCompletedTaskStatus(t.Status) {
		switch fields["task_state"] {
		case "queued", "waiting_for_github", "waiting_for_codex_session":
			t.ExecutionState = fields["task_state"]
			if t.Status != "paused" {
				t.Status = "pending"
			}
		case "running", "running_agent":
			t.Status, t.ExecutionState = "running", fields["task_state"]
		case "polling_github":
			t.ExecutionState = fields["task_state"]
			if t.Status != "paused" {
				t.Status = "running"
			}
		}
	}

	if strings.HasPrefix(line, "task status=start") {
		t.Status = "running"
		t.ReviewStarted = false
		t.ExecutionState = "running"
		t.explicitTerminal = fields["explicit_terminal"] == "true"
		t.Warning = ""
		t.ReviewURL = ""
		t.ReviewGate = ""
		t.Source = stringsx.FirstNonEmpty(t.Source, normalizeTaskSource(fields["source"]), defaultTaskSourceForRequestID(t.RequestID))
		t.Skill = stringsx.FirstNonEmpty(t.Skill, fields["skill"])
		t.Workflow = stringsx.FirstNonEmpty(t.Workflow, workflowFromFields(fields))
		t.AgentHarness = stringsx.FirstNonEmpty(t.AgentHarness, agentHarnessFromFields(fields))
		repos := reposFromFields(fields)
		t.Repos = appendNonEmptyUnique(t.Repos, repos...)
		b.promptedRepos = appendNonEmptyUnique(b.promptedRepos, repos...)
		if len(t.Repos) > 0 {
			t.Repo = t.Repos[0]
		} else {
			t.Repo = stringsx.FirstNonEmpty(t.Repo, fields["repo"])
		}
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=completed") {
		t.Status = "completed"
		t.Error = ""
		t.WorkspaceDir = stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"], t.WorkspaceDir)
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=ok") {
		t.Status = "completed"
		t.Error = ""
		t.WorkspaceDir = stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"], t.WorkspaceDir)
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=no_changes") {
		t.Status = "no_changes"
		t.WorkspaceDir = stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"], t.WorkspaceDir)
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
	}

	if strings.HasPrefix(line, "task status=paused") {
		t.Status = "paused"
		t.Stage = stringsx.FirstNonEmpty(t.Stage, "task")
		t.StageStatus = stringsx.FirstNonEmpty(fields["status"], "paused")
	}

	if strings.HasPrefix(line, "task status=warn ") && fields["action"] == "retry_workspace_allocation" && t.Status == "running" {
		t.Status = "pending"
		t.Stage = "task"
		t.StageStatus = "queued"
		t.ExecutionState = "queued"
		t.Error = ""
	}

	if strings.HasPrefix(line, "task status=resumed") {
		if t.ExecutionState == "polling_github" && t.Status == "paused" {
			t.Status = "running"
		} else if t.Status == "" || t.Status == "paused" || t.Status == "pending" {
			t.Status = "pending"
		}
		t.Stage = stringsx.FirstNonEmpty(t.Stage, "task")
		t.StageStatus = stringsx.FirstNonEmpty(fields["status"], "resumed")
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=stopped") {
		t.Status = "stopped"
		if code, ok := parseIntField(fields["exit_code"]); ok {
			t.ExitCode = code
		}
		t.WorkspaceDir = stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"], t.WorkspaceDir)
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
		t.Error = stringsx.FirstNonEmpty(fields["err"], fields["error"], t.Error)
		if strings.TrimSpace(t.Error) == "" {
			t.Error = "task stopped by operator"
		}
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=error") {
		t.Status = "error"
		t.NoChanges = fields["no_changes"] == "true"
		if code, ok := parseIntField(fields["exit_code"]); ok {
			t.ExitCode = code
		}
		t.WorkspaceDir = stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"], t.WorkspaceDir)
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
		t.Error = stringsx.FirstNonEmpty(fields["err"], fields["error"], t.Error)
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=invalid") {
		t.Status = "invalid"
		t.Error = stringsx.FirstNonEmpty(fields["err"], fields["error"], t.Error)
	}

	if isFinalTaskLifecycleLine(fields) && strings.HasPrefix(line, "task status=duplicate") {
		if t.Status == "" || t.Status == "pending" || t.Status == "duplicate" {
			t.Status = "duplicate"
			t.Stage = stringsx.FirstNonEmpty(t.Stage, "task")
			t.StageStatus = stringsx.FirstNonEmpty(fields["state"], t.StageStatus)
			t.Error = stringsx.FirstNonEmpty(fields["err"], fields["error"], t.Error)
			if t.Error == "" {
				var details []string
				if state := strings.TrimSpace(fields["state"]); state != "" {
					details = append(details, "state="+state)
				}
				if duplicateOf := strings.TrimSpace(fields["duplicate_of"]); duplicateOf != "" {
					details = append(details, "duplicate_of="+duplicateOf)
				}
				if len(details) == 0 {
					t.Error = "duplicate submission ignored"
				} else {
					t.Error = "duplicate submission ignored (" + strings.Join(details, ", ") + ")"
				}
			}
		}
	}

	if strings.HasPrefix(line, "task request_id=") {
		if fields["action"] == "resolve_model" {
			t.ResolvedModel = fields["model"]
			t.CLIVersion = fields["cli_version"]
			t.ModelResolution = fields["resolution"]
		}
		agentInvocationLine := isAgentInvocationWorkflowStatusFields(fields)
		if stage := fields["stage"]; stage != "" {
			t.Stage = stage
			t.AgentHarness = stringsx.FirstNonEmpty(t.AgentHarness, agentHarnessFromStage(stage))
		}
		if stageStatus := fields["status"]; stageStatus != "" {
			t.StageStatus = stageStatus
			// Local runs publish their final status after recording workspace usage.
			if stageStatus == "error" && t.Status == "running" && !agentInvocationLine && !t.explicitTerminal {
				t.Status = "error"
			}
		}
		t.Branch = stringsx.FirstNonEmpty(fields["branch"], t.Branch)
		t.PRURL = stringsx.FirstNonEmpty(taskPRURLFromFields(fields), t.PRURL)
		reviewPass := fields["stage"] == "review" && fields["action"] == "pass"
		if reviewPass || (fields["stage"] == "review" && fields["action"] == "review_published") {
			t.ReviewStarted = true
		}
		if (fields["stage"] == "pr" && fields["status"] == "ok") || reviewPass {
			t.recordPublishedPR(fields["pr_url"])
		}
		if fields["stage"] == "pr" && fields["status"] == "ok" && fields["action"] == "recreate_closed_pr" {
			oldPRURL := fields["old_pr_url"]
			delete(t.PRTitles, oldPRURL)
			delete(t.CreatedPRURLs, oldPRURL)
			t.TitledPRURLs = slices.DeleteFunc(t.TitledPRURLs, func(url string) bool { return url == oldPRURL })
		}
		if !agentInvocationLine {
			t.Error = stringsx.FirstNonEmpty(fields["err"], fields["error"], t.Error)
			// A successful stage supersedes earlier recoverable diagnostics (for
			// example gh reporting no required checks before the fallback passes).
			// Keep the original diagnostic in the logs, not as a current failure.
			if t.Status == "running" && fields["stage"] != "" && fields["status"] == "ok" {
				t.Error = ""
			}
		}
		if fields["stage"] == "merge_conflict" && fields["action"] == "detect" {
			t.Error, t.Warning = "", ""
		}
		if fields["stage"] == "review" && fields["action"] == "receipt" {
			t.ReviewURL = fields["review_url"]
		}
		if fields["stage"] == "review" && fields["action"] == "review_gate" && fields["reason"] == "review_not_clean" {
			t.ReviewGate = "Waiting for a submitted clean review on the current pull request head."
		}
		if fields["stage"] == "review" && fields["status"] == "warn" && fields["action"] == "leave_draft" && fields["reason"] == "fix_passes_exhausted" {
			t.Warning = reviewFindingsWarning
		}
		if fields["stage"] == "review" && fields["status"] == "warn" && fields["action"] == "stop" && fields["reason"] == "pr_merged" {
			t.Warning = "Pull request merged externally during review. Review interrupted."
		}
	}

	if strings.Contains(line, " cmd ") {
		b.appendTaskCommandLogLocked(t, fields, now)
		return
	}

	if strings.HasPrefix(line, "task ") {
		b.appendTaskLogLocked(t, TaskLog{
			Time:   now.Format(time.RFC3339Nano),
			Stream: "meta",
			Text:   line,
		})
	}
}

func (b *Broker) appendTaskCommandLogLocked(t *taskState, fields map[string]string, now time.Time) {
	text := strings.TrimSpace(fields["text"])
	if text == "" {
		encoded := strings.TrimSpace(fields["b64"])
		if encoded == "" {
			return
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil {
			return
		}
		text = strings.TrimSpace(string(decoded))
	}
	if text == "" {
		return
	}
	b.appendTaskLogLocked(t, TaskLog{
		Time:   now.Format(time.RFC3339Nano),
		Stream: stringsx.FirstNonEmpty(fields["stream"], "stdout"),
		Text:   text,
	})
}

func (t *taskState) recordPublishedPR(target string) {
	if repo := strings.ToLower(githubutil.PullRequestRepository(target)); repo != "" {
		if t.PublishedPRs == nil {
			t.PublishedPRs = make(map[string]string)
		}
		t.PublishedPRs[repo] = target
	}
}

func isDuplicateTaskLifecycleLine(fields map[string]string) bool {
	if fields == nil {
		return false
	}
	return strings.TrimSpace(fields["status"]) == "duplicate"
}

func (b *Broker) appendTaskLogLocked(t *taskState, line TaskLog) {
	t.Logs = appendCappedTaskLog(t.Logs, b.maxTaskLog, line)
}

func (b *Broker) recordTaskTimingLocked(t *taskState, event Event, fields map[string]string) {
	t.TimingRevision++
	if fields["stage"] == "queue" && fields["ended_at"] == "unknown" {
		t.TimingAttempt = fields["attempt"]
	}
	b.appendTaskLogLocked(t, TaskLog{Time: event.Time, Stream: "meta", Text: event.Line})
}

// collapseAttemptsByRootLocked reduces one or more attempts for the same root
// task (an original run plus any reruns after a failure) down to a single
// entry so dashboard metrics track the running/final state once per task
// instead of counting every restarted attempt separately.
func (b *Broker) collapseAttemptsByRootLocked(seen map[string]taskAttemptState) map[string]taskAttemptState {
	collapsed := make(map[string]taskAttemptState, len(seen))
	for requestID, attempt := range seen {
		root := strings.TrimSpace(b.attemptRoots[requestID])
		if root == "" {
			root = requestID
		}
		if current, ok := collapsed[root]; !ok || attemptIsNewer(attempt, current) {
			collapsed[root] = attempt
		}
	}
	return collapsed
}

// attemptIsNewer selects the most recently created attempt, even when older
// attempts receive late log updates. Timestamps are a fallback for legacy state.
func attemptIsNewer(candidate, current taskAttemptState) bool {
	// A late log update from an older attempt must not replace its rerun.
	if candidate.Seq != current.Seq {
		return candidate.Seq > current.Seq
	}
	candidateAt := candidate.UpdatedAt
	if candidateAt.IsZero() {
		candidateAt = candidate.StartedAt
	}
	currentAt := current.UpdatedAt
	if currentAt.IsZero() {
		currentAt = current.StartedAt
	}
	if candidateAt.After(currentAt) {
		return true
	}
	if candidateAt.Equal(currentAt) {
		return candidate.Seq > current.Seq
	}
	return false
}

func (b *Broker) taskAttemptRootLocked(requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}
	if b.attemptRoots == nil {
		b.attemptRoots = map[string]string{}
	}
	if root := strings.TrimSpace(b.attemptRoots[requestID]); root != "" {
		return root
	}
	b.attemptRoots[requestID] = requestID
	return requestID
}

func (b *Broker) recordTaskAttemptLocked(root, requestID, rerunOf, status, errText, workflow, agent, source string, repos []string, prURL string, now time.Time) {
	root = strings.TrimSpace(root)
	requestID = strings.TrimSpace(requestID)
	if root == "" {
		root = requestID
	}
	if root == "" || requestID == "" {
		return
	}
	if b.attempts == nil {
		b.attempts = map[string][]taskAttemptState{}
	}
	if b.attemptRoots == nil {
		b.attemptRoots = map[string]string{}
	}
	b.attemptRoots[requestID] = root
	status = normalizeTaskTerminalStatus(status)
	if status == "" {
		status = "pending"
	}
	errText = strings.TrimSpace(errText)
	rerunOf = strings.TrimSpace(rerunOf)
	workflow = strings.TrimSpace(workflow)
	agent = strings.TrimSpace(agent)
	source = normalizeTaskSource(source)
	repos = appendNonEmptyUnique(nil, repos...)
	prURL = strings.TrimSpace(prURL)

	attempts := b.attempts[root]
	for i := range attempts {
		if attempts[i].RequestID != requestID {
			continue
		}
		if rerunOf != "" {
			attempts[i].RerunOf = rerunOf
		}
		if workflow != "" {
			attempts[i].Workflow = workflow
		}
		if agent != "" {
			attempts[i].Agent = agent
		}
		if source != "" {
			attempts[i].Source = source
		}
		if len(repos) > 0 {
			attempts[i].Repos = append([]string(nil), repos...)
		}
		if prURL != "" {
			attempts[i].PRURL = prURL
		}
		// A resumed run keeps its request ID but must outlive deletes of the previous result.
		if isCompletedTaskStatus(attempts[i].Status) && !isCompletedTaskStatus(status) {
			attempts[i].Generation = rand.Text()
		}
		attempts[i].Status = status
		attempts[i].Error = errText
		attempts[i].UpdatedAt = now
		b.attempts[root] = attempts
		return
	}
	b.attemptSeq++
	b.attempts[root] = append(attempts, taskAttemptState{
		RequestID: requestID,
		RerunOf:   rerunOf,
		Workflow:  workflow,
		Agent:     agent,
		Source:    source,
		Repos:     append([]string(nil), repos...),
		PRURL:     prURL,
		Status:    status,
		Error:     errText,
		StartedAt: now,
		UpdatedAt: now,
		Seq:       b.attemptSeq,

		Generation: rand.Text(),
	})
}

func shouldDropNoisyCommandLine(line string, fields map[string]string) bool {
	if !strings.Contains(line, " cmd ") {
		return false
	}
	if strings.TrimSpace(fields["text"]) != "" {
		return false
	}
	encoded := strings.TrimSpace(fields["b64"])
	if encoded == "" {
		return true
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(decoded)) == ""
}

func (b *Broker) updateResourceMetricsFromLineLocked(line string, fields map[string]string, now time.Time) {
	if !strings.Contains(line, "scheduler status=window") {
		return
	}

	cpu, okCPU := parseFloatField(fields["cpu"])
	mem, okMem := parseFloatField(fields["memory"])
	disk, okDisk := parseFloatField(fields["disk_io_mb_s"])
	if !okCPU && !okMem && !okDisk {
		return
	}

	if okCPU {
		b.resources.CPUPercent = cpu
	}
	if okMem {
		b.resources.MemoryPercent = mem
	}
	if okDisk {
		b.resources.DiskIOMBs = disk
	}
	b.resources.UpdatedAt = now.UTC().Format(time.RFC3339Nano)
}

func (b *Broker) streamVersions() (uint64, uint64) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.streamRevision, b.issueProjectionRevision
}

func (b *Broker) notifySubscribersLocked() {
	b.streamRevision++
	b.updateMaxConcurrentTasksLocked()
	for ch := range b.subs {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (b *Broker) updateMaxConcurrentTasksLocked() {
	active := 0
	for _, task := range b.tasks {
		if task != nil && isActiveTaskStatus(task.Status) {
			active++
		}
	}
	if active > b.maxConcurrentTasks {
		b.maxConcurrentTasks = active
	}
}

func classifyEventKind(line string) string {
	switch {
	case strings.HasPrefix(line, "task status="):
		return "task_status"
	case strings.Contains(line, " cmd "):
		return "command_output"
	case strings.HasPrefix(line, "localruntime."):
		return "runtime"
	default:
		return "log"
	}
}

func parseKVFields(line string) map[string]string {
	if !strings.Contains(line, "=") {
		return nil
	}
	out := make(map[string]string, 8)
	for idx := 0; idx < len(line); {
		for idx < len(line) && isKVSpace(line[idx]) {
			idx++
		}
		if idx >= len(line) {
			break
		}

		keyStart := idx
		for idx < len(line) && !isKVSpace(line[idx]) && line[idx] != '=' {
			idx++
		}
		if idx >= len(line) || line[idx] != '=' {
			for idx < len(line) && !isKVSpace(line[idx]) {
				idx++
			}
			continue
		}

		key := strings.TrimSpace(line[keyStart:idx])
		idx++
		if key == "" {
			continue
		}

		value, next := parseKVValue(line, idx)
		out[key] = value
		idx = next
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func parseKVValue(line string, idx int) (string, int) {
	if idx >= len(line) {
		return "", idx
	}

	if line[idx] == '"' {
		if token, ok := parseQuotedToken(line[idx:]); ok {
			if decoded, err := strconv.Unquote(token); err == nil {
				return strings.TrimSpace(decoded), idx + len(token)
			}
			return strings.TrimSpace(strings.Trim(token, `"`)), idx + len(token)
		}
	}

	start := idx
	for idx < len(line) && !isKVSpace(line[idx]) {
		idx++
	}
	return strings.TrimSpace(line[start:idx]), idx
}

func isKVSpace(ch byte) bool {
	return ch == ' ' || ch == '\t' || ch == '\n' || ch == '\r'
}

func appendCappedEvent(events []Event, max int, entry Event) []Event {
	if max <= 0 {
		return events
	}
	if len(events) < max {
		return append(events, entry)
	}
	copy(events, events[1:])
	events[len(events)-1] = entry
	return events
}

func appendCappedTaskLog(logs []TaskLog, max int, entry TaskLog) []TaskLog {
	if max <= 0 {
		return logs
	}
	if len(logs) < max {
		return append(logs, entry)
	}
	// Keep review and repair starts and initial checks so snapshots can replay progress.
	drop := 0
	for drop < len(logs)-1 && isTaskProgressMilestone(logs[drop]) {
		drop++
	}
	copy(logs[drop:], logs[drop+1:])
	logs[len(logs)-1] = entry
	return logs
}

func isTaskProgressMilestone(log TaskLog) bool {
	if log.Stream != "meta" || (!strings.Contains(log.Text, "stage=review") &&
		!strings.Contains(log.Text, "stage=checks") && !strings.Contains(log.Text, "mode=")) {
		return false
	}
	fields := parseKVFields(log.Text)
	return isTaskReviewProgressStart(fields) || isTaskAgentRepairProgressStart(fields) ||
		(fields["stage"] == "checks" && fields["status"] == "start" && fields["action"] == "" && fields["repo_dir"] != "")
}

func parseQuotedToken(text string) (string, bool) {
	if !strings.HasPrefix(text, "\"") {
		return "", false
	}

	for i := 1; i < len(text); i++ {
		if text[i] != '"' {
			continue
		}

		backslashes := 0
		for j := i - 1; j >= 0 && text[j] == '\\'; j-- {
			backslashes++
		}
		if backslashes%2 == 0 {
			return text[:i+1], true
		}
	}

	return "", false
}

func parseIntField(v string) (int, bool) {
	if strings.TrimSpace(v) == "" {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, false
	}
	return n, true
}

func parseFloatField(v string) (float64, bool) {
	if strings.TrimSpace(v) == "" {
		return 0, false
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

func repositoryFromGitHubRepo(key string, repo GitHubRepo) Repository {
	ownerKind := repositoryOwnerKind(repo.OwnerType)
	visibility := RepositoryVisibilityPublic
	if repo.Private {
		visibility = RepositoryVisibilityPrivate
	}
	fullName := strings.TrimSpace(repo.FullName)
	return Repository{
		Key:            key,
		Name:           strings.TrimSpace(repo.Name),
		FullName:       fullName,
		Description:    strings.TrimSpace(repo.Description),
		HTMLURL:        strings.TrimSpace(repo.HTMLURL),
		OwnerAvatarURL: strings.TrimSpace(repo.OwnerAvatarURL),
		DefaultBranch:  strings.TrimSpace(repo.DefaultBranch),
		Language:       strings.TrimSpace(repo.Language),
		UpdatedAt:      strings.TrimSpace(repo.UpdatedAt),
		PushedAt:       strings.TrimSpace(repo.PushedAt),
		Visibility:     visibility,
		OwnerKind:      ownerKind,
		Private:        repo.Private,
		Public:         !repo.Private,
		Personal:       ownerKind == RepositoryOwnerPersonal,
		Organization:   ownerKind == RepositoryOwnerOrganization,
	}
}

func mergeRepository(current, next Repository) Repository {
	next.Key = stringsx.FirstNonEmpty(next.Key, current.Key)
	next.Name = stringsx.FirstNonEmpty(next.Name, current.Name)
	next.FullName = stringsx.FirstNonEmpty(next.FullName, current.FullName)
	next.Description = stringsx.FirstNonEmpty(next.Description, current.Description)
	next.HTMLURL = stringsx.FirstNonEmpty(next.HTMLURL, current.HTMLURL)
	next.OwnerAvatarURL = stringsx.FirstNonEmpty(next.OwnerAvatarURL, current.OwnerAvatarURL)
	next.DefaultBranch = stringsx.FirstNonEmpty(next.DefaultBranch, current.DefaultBranch)
	next.Language = stringsx.FirstNonEmpty(next.Language, current.Language)
	next.UpdatedAt = stringsx.FirstNonEmpty(next.UpdatedAt, current.UpdatedAt)
	next.PushedAt = stringsx.FirstNonEmpty(next.PushedAt, current.PushedAt)
	if next.Visibility == "" || next.Visibility == RepositoryVisibilityUnknown {
		next.Visibility = current.Visibility
	}
	if next.OwnerKind == "" || next.OwnerKind == RepositoryOwnerUnknown {
		next.OwnerKind = current.OwnerKind
	}
	next.Private = next.Visibility == RepositoryVisibilityPrivate
	next.Public = next.Visibility == RepositoryVisibilityPublic
	next.Personal = next.OwnerKind == RepositoryOwnerPersonal
	next.Organization = next.OwnerKind == RepositoryOwnerOrganization
	return next
}

func repositoryOwnerKind(ownerType string) RepositoryOwnerKind {
	switch strings.ToLower(strings.TrimSpace(ownerType)) {
	case "organization", "org":
		return RepositoryOwnerOrganization
	case "user", "personal":
		return RepositoryOwnerPersonal
	default:
		return RepositoryOwnerUnknown
	}
}

func repositoryKey(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	normalized := strings.TrimSuffix(value, ".git")
	if strings.HasPrefix(normalized, "git@github.com:") {
		normalized = strings.TrimPrefix(normalized, "git@github.com:")
		return strings.ToLower(strings.Trim(normalized, "/"))
	}
	if strings.HasPrefix(normalized, "https://github.com/") || strings.HasPrefix(normalized, "http://github.com/") {
		if u, err := url.Parse(normalized); err == nil {
			return strings.ToLower(strings.Trim(u.Path, "/"))
		}
	}
	if strings.Count(normalized, "/") == 1 && !strings.Contains(normalized, "://") {
		return strings.ToLower(strings.Trim(normalized, "/"))
	}
	return strings.ToLower(normalized)
}

func repositoryFullNameFromValue(value string) string {
	key := repositoryKey(value)
	if strings.Count(key, "/") == 1 {
		return key
	}
	return ""
}

func repositoryNameFromValue(value string) string {
	fullName := repositoryFullNameFromValue(value)
	if fullName == "" {
		return strings.TrimSpace(value)
	}
	parts := strings.Split(fullName, "/")
	return parts[len(parts)-1]
}

func repositoryHTMLURLFromKey(key string) string {
	key = strings.Trim(strings.TrimSpace(key), "/")
	if key == "" || strings.Count(key, "/") != 1 {
		return ""
	}
	return "https://github.com/" + key
}

func reposFromFields(fields map[string]string) []string {
	primary := strings.TrimSpace(fields["repo"])
	list := splitCommaSeparatedNonEmpty(fields["repos"])
	merged := make([]string, 0, len(list)+1)
	if primary != "" {
		merged = append(merged, primary)
	}
	merged = append(merged, list...)
	return appendNonEmptyUnique(nil, merged...)
}

func workflowFromFields(fields map[string]string) string {
	if fields == nil {
		return ""
	}
	return stringsx.FirstNonEmpty(fields["workflow"], fields["library_task"], fields["libraryTaskName"], fields["skill"])
}

func agentHarnessFromFields(fields map[string]string) string {
	if fields == nil {
		return ""
	}
	return stringsx.FirstNonEmpty(fields["agent_harness"], fields["agentHarness"], agentHarnessFromStage(fields["stage"]))
}

func agentHarnessFromStage(stage string) string {
	switch strings.ToLower(strings.TrimSpace(stage)) {
	case "codex", "claude":
		return strings.ToLower(strings.TrimSpace(stage))
	default:
		return ""
	}
}

func isAgentInvocationWorkflowStatusFields(fields map[string]string) bool {
	if strings.TrimSpace(fields["agent_run_id"]) == "" {
		return false
	}
	return agentHarnessFromStage(fields["stage"]) != ""
}

func taskPRURLFromFields(fields map[string]string) string {
	if fields == nil {
		return ""
	}
	prURL := strings.TrimSpace(fields["pr_url"])
	if prURL != "" {
		return prURL
	}
	prURLs := splitCommaSeparatedNonEmpty(fields["pr_urls"])
	if len(prURLs) > 0 {
		return prURLs[0]
	}
	return ""
}

func taskLiveAppURLFromFields(fields map[string]string) string {
	if fields == nil {
		return ""
	}
	for _, key := range []string{
		"live_app_url",
		"liveAppURL",
		"live_app",
		"app_url",
		"appURL",
		"preview_url",
		"previewURL",
	} {
		if url := normalizeHTTPURL(fields[key]); url != "" {
			return url
		}
	}
	event := strings.ToLower(strings.TrimSpace(stringsx.FirstNonEmpty(fields["event"], fields["kind"], fields["type"])))
	if strings.Contains(event, "live_app") || strings.Contains(event, "app_url") || strings.Contains(event, "preview") {
		return normalizeHTTPURL(fields["url"])
	}
	return ""
}

func normalizeHTTPURL(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return ""
	}
	if strings.HasPrefix(value, "http://") || strings.HasPrefix(value, "https://") {
		return value
	}
	return ""
}

func splitCommaSeparatedNonEmpty(value string) []string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	parts := strings.Split(value, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func appendNonEmptyUnique(dst []string, values ...string) []string {
	out := make([]string, 0, len(dst)+len(values))
	seen := make(map[string]struct{}, len(dst)+len(values))

	for _, current := range dst {
		trimmed := strings.TrimSpace(current)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}

	return out
}

func issueTitleFromRunConfigJSON(raw []byte) string {
	var payload struct {
		Prompt      string                    `json:"prompt"`
		GitHubIssue *config.GitHubIssueConfig `json:"githubIssue"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return ""
	}
	return (config.Config{Prompt: payload.Prompt, GitHubIssue: payload.GitHubIssue}).GitHubIssueTitle()
}

func promptFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw map[string]any
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	stringAt := func(keys ...string) string {
		for _, key := range keys {
			value, ok := raw[key].(string)
			if !ok {
				continue
			}
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
		return ""
	}
	taskName := stringAt("librarytaskname", "libraryTaskName")
	if taskName != "" {
		catalog, err := library.LoadCustomizedCatalog(library.DefaultDir)
		if err == nil {
			for _, task := range catalog.Summaries() {
				if strings.TrimSpace(task.Name) != taskName {
					continue
				}
				return libraryTaskDisplayText(task)
			}
		}
	}
	if prompt := stringAt("prompt"); prompt != "" {
		return prompt
	}
	return ""
}

func imagesFromRunConfigJSON(runConfigJSON []byte) []PromptImage {
	if len(runConfigJSON) == 0 {
		return nil
	}
	var raw struct {
		Images []PromptImage `json:"images"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return nil
	}
	out := make([]PromptImage, 0, len(raw.Images))
	for _, image := range raw.Images {
		dataBase64 := strings.TrimSpace(image.DataBase64)
		if dataBase64 == "" {
			continue
		}
		mediaType := strings.TrimSpace(image.MediaType)
		if mediaType == "" {
			mediaType = "image/png"
		}
		out = append(out, PromptImage{
			Name:       strings.TrimSpace(image.Name),
			MediaType:  mediaType,
			DataBase64: dataBase64,
		})
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func libraryTaskDisplayText(task library.TaskSummary) string {
	title := strings.TrimSpace(task.DisplayName)
	if title == "" {
		title = strings.TrimSpace(task.Name)
	}
	description := strings.TrimSpace(task.Description)
	switch {
	case title != "" && description != "":
		return title + "\n\n" + description
	case title != "":
		return title
	case description != "":
		return description
	default:
		return strings.TrimSpace(task.Prompt)
	}
}

func promptIsUserInputForTask(requestID, prompt string) bool {
	requestID = strings.TrimSpace(requestID)
	prompt = strings.TrimSpace(prompt)
	if requestID != "" && strings.HasSuffix(requestID, "-failure-review") {
		return false
	}
	if prompt == "" {
		return false
	}
	return prompt != strings.TrimSpace(failurefollowup.RequiredPrompt) &&
		!strings.HasPrefix(prompt, strings.TrimSpace(failurefollowup.RequiredPrompt))
}

func reposFromRunConfigJSON(runConfigJSON []byte) []string {
	if len(runConfigJSON) == 0 {
		return nil
	}
	var raw struct {
		Repo    string   `json:"repo"`
		RepoURL string   `json:"repoUrl"`
		Repos   []string `json:"repos"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return nil
	}
	return appendNonEmptyUnique(nil, append([]string{raw.Repo, raw.RepoURL}, raw.Repos...)...)
}

func reviewersFromRunConfigJSON(runConfigJSON []byte) []string {
	if len(runConfigJSON) == 0 {
		return nil
	}
	var raw struct {
		GitHubHandle      string   `json:"githubHandle"`
		GitHubHandleLower string   `json:"githubhandle"`
		Reviewers         []string `json:"reviewers"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return nil
	}
	return appendReviewerValues(nil, append(raw.Reviewers, raw.GitHubHandle, raw.GitHubHandleLower)...)
}

func appendReviewerValues(values []string, candidates ...string) []string {
	seen := make(map[string]struct{}, len(values)+len(candidates))
	out := make([]string, 0, len(values)+len(candidates))
	for _, value := range append(values, candidates...) {
		normalized := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(value), "@"))
		if normalized == "" || strings.EqualFold(normalized, "none") {
			continue
		}
		key := strings.ToLower(normalized)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, normalized)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func branchFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw struct {
		BaseBranch string `json:"baseBranch"`
		Branch     string `json:"branch"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	return stringsx.FirstNonEmpty(raw.BaseBranch, raw.Branch)
}

func githubIssueURLFromRunConfigJSON(runConfigJSON []byte) string {
	var raw struct {
		GitHubIssue struct {
			URL string `json:"url"`
		} `json:"githubIssue"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	issueURL := strings.TrimSpace(raw.GitHubIssue.URL)
	parsed, err := url.Parse(issueURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil {
		return ""
	}
	return issueURL
}

func prURLFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw struct {
		PRURL  string `json:"prUrl"`
		Review *struct {
			PRURL string `json:"prUrl"`
		} `json:"review"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	if raw.Review != nil {
		return stringsx.FirstNonEmpty(raw.PRURL, raw.Review.PRURL)
	}
	return strings.TrimSpace(raw.PRURL)
}

func autoMergeFromRunConfigJSON(runConfigJSON []byte) bool {
	if len(runConfigJSON) == 0 {
		return false
	}
	var raw struct {
		Review *struct {
			AutoMerge bool `json:"autoMerge"`
		} `json:"review"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil || raw.Review == nil {
		return false
	}
	return raw.Review.AutoMerge
}

func workflowFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw struct {
		LibraryTaskName      string `json:"libraryTaskName"`
		LibraryTaskNameLower string `json:"librarytaskname"`
		Skill                string `json:"skill"`
		Review               *struct {
			PRNumber   int    `json:"prNumber"`
			PRURL      string `json:"prUrl"`
			HeadBranch string `json:"headBranch"`
		} `json:"review"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	if raw.Review != nil && (raw.Review.PRNumber > 0 || strings.TrimSpace(raw.Review.PRURL) != "" || strings.TrimSpace(raw.Review.HeadBranch) != "") {
		return "code-review"
	}
	return stringsx.FirstNonEmpty(raw.LibraryTaskName, raw.LibraryTaskNameLower, raw.Skill)
}

func workflowTriggeredFromRunConfigJSON(runConfigJSON []byte) bool {
	var raw struct {
		Workflow *struct {
			ID         string `json:"id"`
			EventID    string `json:"eventId"`
			PolicyHash string `json:"policyHash"`
		} `json:"workflow"`
	}
	return json.Unmarshal(runConfigJSON, &raw) == nil && raw.Workflow != nil &&
		raw.Workflow.ID != config.DefaultExecutionWorkflowID && raw.Workflow.EventID != "" && raw.Workflow.PolicyHash != ""
}

func agentHarnessFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw struct {
		AgentHarness      string `json:"agentHarness"`
		AgentHarnessSnake string `json:"agent_harness"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	return stringsx.FirstNonEmpty(raw.AgentHarness, raw.AgentHarnessSnake)
}

func sourceFromRunConfigJSON(runConfigJSON []byte) string {
	if len(runConfigJSON) == 0 {
		return ""
	}
	var raw struct {
		Source             string          `json:"source"`
		StartSource        string          `json:"startSource"`
		StartSourceSnake   string          `json:"start_source"`
		TaskSource         string          `json:"taskSource"`
		TaskSourceSnake    string          `json:"task_source"`
		RequestSource      string          `json:"requestSource"`
		RequestSourceSnake string          `json:"request_source"`
		GitHubIssue        json.RawMessage `json:"githubIssue"`
	}
	if err := json.Unmarshal(runConfigJSON, &raw); err != nil {
		return ""
	}
	source := stringsx.FirstNonEmpty(
		normalizeTaskSource(raw.Source),
		normalizeTaskSource(raw.StartSource),
		normalizeTaskSource(raw.StartSourceSnake),
		normalizeTaskSource(raw.TaskSource),
		normalizeTaskSource(raw.TaskSourceSnake),
		normalizeTaskSource(raw.RequestSource),
		normalizeTaskSource(raw.RequestSourceSnake),
	)
	if source != "" || len(raw.GitHubIssue) == 0 {
		return source
	}
	var issue struct {
		Number int `json:"number"`
	}
	if err := json.Unmarshal(raw.GitHubIssue, &issue); err == nil && issue.Number > 0 {
		return "github_issues"
	}
	return ""
}

func defaultTaskSourceForRequestID(requestID string) string {
	requestID = strings.ToLower(strings.TrimSpace(requestID))
	switch {
	case strings.HasPrefix(requestID, "issue-"):
		return "github_issues"
	case strings.HasPrefix(requestID, "local-"):
		return "prompt"
	default:
		return ""
	}
}

func normalizeTaskSource(source string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	source = strings.ReplaceAll(source, "-", "_")
	switch source {
	case "workflow":
		return "workflow"
	case "chat":
		return "chat"
	case "prompt", "builder", "studio", "local", "local_submit":
		return "prompt"
	case "library", "library_task", "librarytask":
		return "library"
	case "review", "code_review", "pull_request_review", "pr_review":
		return "review"
	case "json", "raw":
		return "json"
	case "github_issues", "github_issue", "githubissues", "issue", "issues":
		return "github_issues"
	default:
		return ""
	}
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func isCompletedTaskStatus(status string) bool {
	switch normalizeTaskTerminalStatus(status) {
	case "completed", "no_changes", "merged", "error", "invalid", "duplicate", "stopped":
		return true
	default:
		return false
	}
}

func isFinalTaskLifecycleLine(fields map[string]string) bool {
	return strings.TrimSpace(fields["action"]) == ""
}

func normalizeTaskTerminalStatus(status string) string {
	switch strings.TrimSpace(status) {
	case "ok":
		return "completed"
	default:
		return strings.TrimSpace(status)
	}
}

func assetsFromRunConfigJSON(raw []byte) []githubassets.Asset {
	var cfg struct {
		Assets []githubassets.Asset `json:"assets"`
	}
	if json.Unmarshal(raw, &cfg) != nil {
		return nil
	}
	return cfg.Assets
}

// Keep a bounded history so slow clients can observe short pause/resume cycles
// without growing every status response for the lifetime of a task.
func (t *taskState) recordStatusTransition(previous string) {
	t.StatusRevision++
	t.StatusTransitions = append(t.StatusTransitions, TaskStatusTransition{
		Revision: t.StatusRevision, Status: t.Status, PreviousStatus: previous,
	})
	if len(t.StatusTransitions) > 128 {
		t.StatusTransitions = slices.Clone(t.StatusTransitions[len(t.StatusTransitions)-128:])
	}
}
