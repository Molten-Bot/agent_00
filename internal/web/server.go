package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/library"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/restart"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

//go:embed static/*
var staticFiles embed.FS

const maxLocalPromptBodyBytes = 16 << 20
const maxAgentAuthConfigureBodyBytes = 1 << 20
const maxSettingsConfigureBodyBytes = 1 << 20
const streamSnapshotInterval = 120 * time.Millisecond
const maxStreamTaskLogs = 500
const bottomDockPlaceholder = "<!-- bottom-dock -->"
const taskSourceHeader = "X-Agent-Task-Source"

var sitePageTemplate = template.Must(template.New("site-page").Parse(`<!doctype html>
<html lang="en" class="dark">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>{{.Title}}</title>
  <script src="/static/analytics.js"></script>
  <script async src="https://www.googletagmanager.com/gtag/js?id=G-BY33RFG2WB" referrerpolicy="no-referrer"></script>
  <script>window.trackAnalyticsPageView?.("/chat", { app_display: "chat" });</script>
  <script src="/static/lucide.min.js?v=1.78.0"></script>
  <script src="/static/site-header.js"></script>
  <link rel="stylesheet" href="/static/style.css">
</head>
<body class="site-page-body {{.BodyClass}}">
  <div class="site-page {{.PageClass}}">
    <agent-00-header agent-harness="codex" agent-label="Codex"></agent-00-header>
    <main class="site-page-main {{.MainClass}}" aria-label="{{.Heading}}">
      {{.Content}}
    </main>
    {{.BottomDock}}
  </div>
  <script>
    if (window.AgentHeader && typeof window.AgentHeader.startConnectionStatus === "function") {
      window.AgentHeader.startConnectionStatus();
    }
    if (window.lucide) {
      window.lucide.createIcons();
    }
  </script>
</body>
</html>`))

type sitePageData struct {
	Title      string
	BodyClass  string
	PageClass  string
	MainClass  string
	Heading    string
	Content    template.HTML
	BottomDock template.HTML
}

// Server provides an HTTP UI for local task monitoring.
type Server struct {
	Drain                   *restart.Drain
	stream                  *streamFrames
	Workflows               *workflow.Engine
	CommitSigning           *localruntime.SigningSettings
	Addr                    string
	Broker                  *Broker
	AutomaticMode           bool
	ConfiguredHarness       string
	Logf                    func(string, ...any)
	SubmitLocalPrompt       func(context.Context, []byte) (string, error)
	SubmitTaskRerun         func(context.Context, string, []byte, bool) (string, error)
	CloseTask               func(context.Context, string) error
	CleanupMergedTask       func(context.Context, string) error
	PauseTask               func(context.Context, string) error
	RunTask                 func(context.Context, string) error
	ForceRunTask            func(context.Context, string) error
	StopTask                func(context.Context, string) error
	CancelMergedTask        func(string)
	ActiveTasks             func() int
	ResolveTaskControls     func(string) TaskControls
	LoadTaskTiming          func(context.Context, string) ([]tasktiming.Span, error)
	CustomLibrarySources    *localruntime.CustomLibrarySources
	LoadLibraryTasks        func() ([]library.TaskSummary, error)
	AgentAuthStatus         func(context.Context) (AgentAuthState, error)
	AgentAuthDiagnostics    func(context.Context) (AgentAuthDiagnostics, error)
	StartAgentAuth          func(context.Context) (AgentAuthState, error)
	ReauthenticateAgent     func(context.Context) (AgentAuthState, error)
	VerifyAgentAuth         func(context.Context) (AgentAuthState, error)
	ConfigureAgentAuth      func(context.Context, string) (AgentAuthState, error)
	ReviewSettingsStatus    func(context.Context) (ReviewSettingsState, error)
	ConfigureReviewSettings func(context.Context, ReviewSettingsRequest) (ReviewSettingsState, error)
	ResolveGitHubProfileURL func(context.Context) (string, error)
	ResolveGitHubRepos      func(context.Context) ([]GitHubRepo, error)
	GitHubCooldown          *githubutil.Cooldown
	GitHubIssueRunner       execx.Runner
	MemoryPressure          func() bool
	assetTransport          http.RoundTripper
	assetPlaybackKey        []byte
	IssueClaims             *localruntime.IssueClaimStore
	DiagnoseIssueTimeout    func(localruntime.IssueClaimRecord) error
	issueProcessProbe       localruntime.IssueProcessProbe
	// IssueRecovery is enabled only when the submitter implements durable
	// receipts and inherited worker locks. Legacy embedders remain manual-only.
	IssueRecovery *localruntime.IssueRecoveryConfig
	// MaintainIssueWorkspaces runs after recovery with issue admission paused.
	MaintainIssueWorkspaces func(context.Context)
	// IssueExternalPrerequisiteFromLogs rechecks truncated failures before automatic retry.
	IssueExternalPrerequisiteFromLogs func(requestID, failure string) (reason string, matched bool)
	IssueRepairs                      *localruntime.IssueRepairStore
	IssueReady                        func(context.Context) error
	CheckIssueApprovalPolicy          func(context.Context, config.Config) error
	issueAutomation                   *issueAutomationState
	gitHubRepos                       *gitHubRepoCache
	issueRecoveryWake                 chan struct{}
	issueRecoveryDeadlineWake         chan struct{}
	issueStarts                       *issueStarts
	Ready                             chan<- error
}

// AgentAuthState describes current runtime agent-auth readiness and device flow hints.
type AgentAuthState struct {
	Capacity             string            `json:"capacity,omitempty"`
	Harness              string            `json:"harness,omitempty"`
	Required             bool              `json:"required"`
	Ready                bool              `json:"ready"`
	State                string            `json:"state,omitempty"`
	Message              string            `json:"message,omitempty"`
	AuthURL              string            `json:"auth_url,omitempty"`
	DeviceCode           string            `json:"device_code,omitempty"`
	AcceptsBrowserCode   bool              `json:"accepts_browser_code,omitempty"`
	ConfigureCommand     string            `json:"configure_command,omitempty"`
	ConfigurePlaceholder string            `json:"configure_placeholder,omitempty"`
	ConfigureOptions     []AgentAuthOption `json:"configure_options,omitempty"`
	UpdatedAt            string            `json:"updated_at,omitempty"`
}

type AgentAuthOption struct {
	Value       string `json:"value,omitempty"`
	Label       string `json:"label,omitempty"`
	Description string `json:"description,omitempty"`
}

// GitHubRepo captures the repository fields shown in the chat view.
type GitHubRepo struct {
	Name           string `json:"name"`
	FullName       string `json:"full_name"`
	Description    string `json:"description,omitempty"`
	HTMLURL        string `json:"html_url"`
	OwnerType      string `json:"owner_type,omitempty"`
	OwnerKind      string `json:"owner_kind,omitempty"`
	OwnerAvatarURL string `json:"owner_avatar_url,omitempty"`
	DefaultBranch  string `json:"default_branch,omitempty"`
	Private        bool   `json:"private"`
	Public         bool   `json:"public"`
	Personal       bool   `json:"personal,omitempty"`
	Organization   bool   `json:"organization,omitempty"`
	Visibility     string `json:"visibility,omitempty"`
	Language       string `json:"language,omitempty"`
	UpdatedAt      string `json:"updated_at,omitempty"`
	PushedAt       string `json:"pushed_at,omitempty"`
}

const gitHubRepoCacheTTL = time.Hour

type gitHubRepoCache struct {
	refreshedAt time.Time
	mu          sync.Mutex
	loaded      bool
	loading     bool
	wait        chan struct{}
	repos       []GitHubRepo
	generation  uint64
}

type ReviewSettingsState struct {
	AutoMerge                          bool     `json:"auto_merge"`
	DeleteMergedBranches               bool     `json:"delete_merged_branches"`
	MergeMethod                        string   `json:"merge_method"`
	ReviewLevel                        string   `json:"review_level"`
	DefaultLibraryEnabled              bool     `json:"default_library_enabled"`
	ChatEnabled                        bool     `json:"chat_enabled"`
	DefaultComplexity                  string   `json:"default_complexity"`
	WorkflowEnabled                    bool     `json:"workflow_enabled"`
	JSONEnabled                        bool     `json:"json_enabled"`
	GitHubIssuesEnabled                bool     `json:"github_issues_enabled"`
	GitHubIssueLinkMode                string   `json:"github_issue_link_mode"`
	GitHubIssueAutoStartEnabled        bool     `json:"github_issue_auto_start_enabled"`
	GitHubIssueAutoStartAssigned       bool     `json:"github_issue_auto_start_assigned"`
	GitHubIssueAutoStartOnlyAssigned   bool     `json:"github_issue_auto_start_only_assigned"`
	GitHubIssueAutoStartLabels         []string `json:"github_issue_auto_start_labels"`
	GitHubIssueAutoStartExclusionLabel string   `json:"github_issue_auto_start_exclusion_label"`
	AssignCreator                      bool     `json:"assign_creator"`
	DisabledRepositories               []string `json:"disabled_repositories"`
	Message                            string   `json:"message,omitempty"`

	GitHubIssueRepositories localruntime.GitHubIssueRepositories `json:"github_issue_repositories"`
}

type ReviewSettingsRequest struct {
	AutoMerge            bool   `json:"auto_merge"`
	DeleteMergedBranches bool   `json:"delete_merged_branches"`
	MergeMethod          string `json:"merge_method"`
	ReviewLevel          string `json:"review_level"`
	// DefaultLibraryEnabled is a pointer so a POST body that omits the field
	// is distinguishable from an explicit false (the bool zero value).
	DefaultLibraryEnabled *bool `json:"default_library_enabled,omitempty"`
	// ChatEnabled is a pointer for the same reason as DefaultLibraryEnabled.
	ChatEnabled *bool `json:"chat_enabled,omitempty"`
	// WorkflowEnabled and JSONEnabled preserve saved values when omitted.
	DefaultComplexity                  *string   `json:"default_complexity,omitempty"`
	WorkflowEnabled                    *bool     `json:"workflow_enabled,omitempty"`
	JSONEnabled                        *bool     `json:"json_enabled,omitempty"`
	GitHubIssuesEnabled                *bool     `json:"github_issues_enabled,omitempty"`
	GitHubIssueLinkMode                *string   `json:"github_issue_link_mode,omitempty"`
	GitHubIssueAutoStartEnabled        *bool     `json:"github_issue_auto_start_enabled,omitempty"`
	GitHubIssueAutoStartAssigned       *bool     `json:"github_issue_auto_start_assigned,omitempty"`
	GitHubIssueAutoStartOnlyAssigned   *bool     `json:"github_issue_auto_start_only_assigned,omitempty"`
	GitHubIssueAutoStartLabels         *[]string `json:"github_issue_auto_start_labels,omitempty"`
	GitHubIssueAutoStartExclusionLabel *string   `json:"github_issue_auto_start_exclusion_label,omitempty"`
	AssignCreator                      *bool     `json:"assign_creator,omitempty"`
	DisabledRepositories               *[]string `json:"disabled_repositories,omitempty"`

	GitHubIssueRepositories   localruntime.GitHubIssueRepositories          `json:"github_issue_repositories"`
	ExpectedIssueRepositories *localruntime.GitHubIssueRepositoriesSnapshot `json:"expected_issue_repositories,omitempty"`
}

// NewServer returns a monitor HTTP server.
func NewServer(addr string, broker *Broker) Server {
	return Server{
		Drain:                     &restart.Drain{},
		Addr:                      strings.TrimSpace(addr),
		stream:                    &streamFrames{},
		Broker:                    broker,
		Logf:                      func(string, ...any) {},
		gitHubRepos:               &gitHubRepoCache{},
		issueRecoveryWake:         make(chan struct{}, 1),
		issueRecoveryDeadlineWake: make(chan struct{}, 1),
		issueAutomation:           &issueAutomationState{admission: make(chan struct{}, 1)},
		GitHubCooldown:            &githubutil.Cooldown{},
		LoadLibraryTasks: func() ([]library.TaskSummary, error) {
			catalog, err := library.LoadCustomizedCatalog(library.DefaultDir)
			if err != nil {
				return nil, err
			}
			return catalog.Summaries(), nil
		},
	}
}

// Run serves the monitor UI until ctx is canceled.
func (s Server) Run(ctx context.Context) error {
	if strings.TrimSpace(s.Addr) == "" {
		return nil
	}
	if s.Broker == nil {
		return fmt.Errorf("broker is required")
	}
	if s.Logf == nil {
		s.Logf = func(string, ...any) {}
	}

	httpServer := &http.Server{
		Addr:              s.Addr,
		Handler:           s.handler(ctx),
		ReadHeaderTimeout: 5 * time.Second,
	}
	listener, err := net.Listen("tcp", s.Addr)
	if err != nil {
		notifyServerReady(s.Ready, err)
		return err
	}
	s.preloadGitHubRepos(ctx)
	notifyServerReady(s.Ready, nil)
	if s.IssueRecovery != nil && s.IssueClaims != nil && s.GitHubIssueRunner != nil && s.SubmitLocalPrompt != nil && s.ReviewSettingsStatus != nil {
		go s.runIssueRecovery(ctx)
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	s.logf("localruntime.ui status=starting listen=%s", s.Addr)
	err = httpServer.Serve(listener)
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		s.logf("localruntime.ui status=stopped")
		return nil
	}
	return err
}

func notifyServerReady(ready chan<- error, err error) {
	if ready == nil {
		return
	}
	select {
	case ready <- err:
	default:
	}
}

// Handler returns the HTTP handler for the monitor UI/API.
func (s Server) Handler() http.Handler {
	return s.handler(context.Background())
}

func (s Server) handler(ctx context.Context) http.Handler {
	s.stream = &streamFrames{}
	s.assetPlaybackKey = []byte(rand.Text())
	if s.Drain == nil {
		s.Drain = &restart.Drain{}
	}
	s.issueStarts = &issueStarts{drain: s.Drain, ctx: ctx, jobs: make(map[string]issueStart)}
	mux := http.NewServeMux()
	staticFS, err := fs.Sub(staticFiles, "static")
	if err != nil {
		s.logf("localruntime.ui status=warn event=load_static_files err=%q", err)
	} else {
		staticHandler := http.StripPrefix("/static/", newEmbeddedStaticHandler(staticFS))
		mux.Handle("/static/", withCacheControl(staticHandler, "public, max-age=3600"))
	}
	mux.HandleFunc("/", s.handleIndex)
	mux.HandleFunc("/chat", s.handleChat)
	mux.HandleFunc("/issues", s.handleGitHubIssuesPage)
	mux.HandleFunc("/api/state", s.handleState)
	mux.HandleFunc("/api/status", s.handleState)
	mux.HandleFunc("/api/library", s.handleLibrary)
	mux.HandleFunc("/api/library/run", s.handleLibraryRun)
	mux.HandleFunc("/api/library/schedules", func(w http.ResponseWriter, r *http.Request) {
		writeJSONError(w, http.StatusGone, errors.New("Library scheduling moved to Workflow"))
	})
	mux.HandleFunc("/api/library/sources", s.handleCustomLibrarySources)
	mux.HandleFunc("/api/stream", s.handleStream)
	mux.HandleFunc("/api/local-prompt", s.handleLocalPrompt)
	mux.HandleFunc("/api/github/issue-starts/{id}", s.handleIssueStartStatus)
	mux.HandleFunc("/api/speech/status", s.handleSpeechStatus)
	mux.HandleFunc("/api/speech/transcribe", s.handleSpeechTranscribe)
	mux.HandleFunc("/api/github/profile", s.handleGitHubProfile)
	mux.HandleFunc("/api/github/repos", s.handleGitHubRepos)
	mux.HandleFunc("/api/github/automation", s.handleIssueAutomationStatus)
	mux.HandleFunc("/api/github/automation/retry", s.handleIssueAutomationRetry)
	mux.HandleFunc("/api/github/automation/scan", func(w http.ResponseWriter, r *http.Request) {
		if !requireMethod(w, r, http.MethodPost) {
			return
		}
		writeJSONError(w, http.StatusGone, errors.New("Issue discovery moved to Workflow"))
	})
	mux.HandleFunc("/api/github/issues", s.handleGitHubIssues)
	mux.HandleFunc("/api/github/issues/", s.handleGitHubIssues)
	mux.HandleFunc("/api/review-settings", s.handleReviewSettings)
	mux.HandleFunc("/api/workflows", s.handleWorkflows)
	mux.HandleFunc("/api/workflows/pr-options", s.handleWorkflowPROptions)
	mux.HandleFunc("/api/workflows/preview", s.handleWorkflowPreview)
	mux.HandleFunc("/api/workflows/schedules", s.handleWorkflowSchedules)
	mux.Handle("/api/workflows/scan", http.NewCrossOriginProtection().Handler(http.HandlerFunc(s.handleWorkflowScan)))
	mux.HandleFunc("/api/commit-signing", s.handleCommitSigning)
	mux.HandleFunc("/api/commit-signing/verify", s.handleCommitSigning)
	mux.HandleFunc("/api/agent-auth", s.handleAgentAuthStatus)
	mux.HandleFunc("/api/agent-auth/diagnostics", s.handleAgentAuthDiagnostics)
	mux.HandleFunc("/api/agent-auth/start-device", s.handleAgentAuthStart)
	mux.HandleFunc("/api/agent-auth/reauthenticate", s.handleAgentReauthenticate)
	mux.HandleFunc("/api/agent-auth/verify", s.handleAgentAuthVerify)
	mux.HandleFunc("/api/agent-auth/configure", s.handleAgentAuthConfigure)
	mux.HandleFunc("/api/tasks/", s.handleTaskAction)
	mux.HandleFunc("/task-asset-auth", handleTaskAssetAuth)
	mux.HandleFunc("/healthz", s.handleHealth)
	return withGzip(s.restartHandler(mux))
}

func defaultAgentAuthState() AgentAuthState {
	return AgentAuthState{
		Required: false,
		Ready:    true,
		State:    "ready",
		Message:  "Agent auth is ready.",
	}
}

func (s Server) handleGitHubProfile(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	profileURL, err := s.resolveGitHubProfileURL(r.Context())
	if err != nil {
		s.logf("localruntime.ui status=warn endpoint=github_profile err=%q", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"profileUrl": profileURL,
	})
}

func (s Server) RepositoryAllowed(ctx context.Context, repository string) (bool, error) {
	if s.ReviewSettingsStatus == nil {
		return true, nil
	}
	settings, err := s.ReviewSettingsStatus(ctx)
	if err != nil {
		return false, err
	}
	key := workflow.CanonicalRepository(repository)
	for _, disabled := range settings.DisabledRepositories {
		if workflow.CanonicalRepository(disabled) == key {
			return false, nil
		}
	}
	return true, nil
}

func disabledGitHubRepositoryKeys(disabled []string) map[string]struct{} {
	blocked := make(map[string]struct{}, len(disabled))
	for _, value := range disabled {
		if key := repositoryKey(value); key != "" {
			blocked[key] = struct{}{}
		}
	}
	return blocked
}

func filterDisabledGitHubRepos(repos []GitHubRepo, disabled []string) []GitHubRepo {
	blocked := disabledGitHubRepositoryKeys(disabled)
	if len(blocked) == 0 {
		return repos
	}
	filtered := make([]GitHubRepo, 0, len(repos))
	for _, repo := range repos {
		key := repositoryKey(stringsx.FirstNonEmpty(repo.FullName, repo.HTMLURL, repo.Name))
		if _, disabled := blocked[key]; disabled {
			continue
		}
		filtered = append(filtered, repo)
	}
	return filtered
}

func (s Server) handleGitHubRepos(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	var (
		repos []GitHubRepo
		err   error
	)
	if gitHubReposRefreshRequested(r) {
		repos, err = s.refreshGitHubRepos(r.Context())
	} else {
		repos, err = s.resolveGitHubRepos(r.Context())
	}
	if err != nil {
		var rate *githubutil.RateLimitError
		if errors.As(err, &rate) {
			if cached, ok, _ := s.cachedGitHubRepos(); ok {
				repos, err = cached, nil
			}
		}
	}
	if err != nil {
		s.logf("localruntime.ui status=warn endpoint=github_repos err=%q", err)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"repos": []GitHubRepo{},
		})
		return
	}
	if !gitHubReposIncludeDisabledRequested(r) {
		repos = s.filterConfiguredGitHubRepos(r.Context(), repos)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"repos": repos,
	})
}

func (s Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	data, err := embeddedStaticFile("static/index.html")
	if err != nil {
		http.Error(w, "monitor ui is unavailable", http.StatusInternalServerError)
		return
	}
	data = s.injectIndexConfig(data)
	data = s.injectBottomDockComponent(r.Context(), data)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}

func (s Server) injectBottomDockComponent(ctx context.Context, data []byte) []byte {
	if !bytes.Contains(data, []byte(bottomDockPlaceholder)) {
		return data
	}
	dock, err := embeddedStaticFile("static/bottom-dock.html")
	if err != nil {
		s.logf("localruntime.ui status=warn event=load_bottom_dock_component err=%q", err)
		return data
	}
	chatEnabled, jsonEnabled, githubIssuesEnabled := true, true, false
	workflowEnabled := true
	if s.ReviewSettingsStatus != nil {
		settings, settingsErr := s.ReviewSettingsStatus(ctx)
		chatEnabled = settingsErr == nil && settings.ChatEnabled
		workflowEnabled = settingsErr == nil && settings.WorkflowEnabled
		jsonEnabled = settingsErr == nil && settings.JSONEnabled
		githubIssuesEnabled = settingsErr == nil && settings.GitHubIssuesEnabled
	}
	if s.Workflows != nil {
		dock = bytes.Replace(dock, []byte(`id="workflow-dock-link" class="prompt-mode-link site-dock-link hidden"`), []byte(`id="workflow-dock-link" data-workflow-store class="prompt-mode-link site-dock-link"`), 1)
	} else if workflowEnabled {
		dock = bytes.Replace(dock, []byte(`id="workflow-dock-link" class="prompt-mode-link site-dock-link hidden"`), []byte(`id="workflow-dock-link" class="prompt-mode-link site-dock-link"`), 1)
	}
	if !chatEnabled {
		dock = bytes.Replace(dock,
			[]byte(`class="prompt-mode-link site-dock-link" href="#chat" data-app-display="chat" data-page-nav-link="/chat" aria-label="Chat" title="Chat"`),
			[]byte(`class="prompt-mode-link site-dock-link is-disabled hidden" data-app-display="chat" data-page-nav-link="/chat" aria-label="Chat" aria-disabled="true" tabindex="-1" title="Chat is turned off in Settings → Automation"`), 1)
	}
	if !jsonEnabled {
		dock = bytes.Replace(dock,
			[]byte(`id="prompt-mode-json" class="prompt-mode-link" href="#studio-json" aria-selected="false" title="JSON"`),
			[]byte(`id="prompt-mode-json" class="prompt-mode-link is-disabled hidden" aria-selected="false" aria-disabled="true" tabindex="-1" title="JSON input is turned off in Settings → Automation"`), 1)
	}
	if !githubIssuesEnabled {
		dock = bytes.Replace(dock,
			[]byte(`id="github-issues-dock-link" class="prompt-mode-link" href="#studio-issues" aria-selected="false" title="GitHub Issues"`),
			[]byte(`id="github-issues-dock-link" class="prompt-mode-link site-dock-link is-disabled hidden" aria-label="GitHub Issues" aria-disabled="true" tabindex="-1" title="GitHub Issues is turned off in Settings"`), 1)
	}
	return bytes.Replace(data, []byte(bottomDockPlaceholder), bytes.TrimSpace(dock), 1)
}

// embeddedStaticCache holds embedded page bytes read once from staticFiles.
// Callers must treat the returned slice as read-only.
var embeddedStaticCache sync.Map

func embeddedStaticFile(name string) ([]byte, error) {
	if cached, ok := embeddedStaticCache.Load(name); ok {
		return cached.([]byte), nil
	}
	data, err := fs.ReadFile(staticFiles, name)
	if err != nil {
		return nil, err
	}
	actual, _ := embeddedStaticCache.LoadOrStore(name, data)
	return actual.([]byte), nil
}

func (s Server) githubIssuesEnabled(ctx context.Context) (bool, error) {
	if s.ReviewSettingsStatus == nil {
		return false, nil
	}
	settings, err := s.ReviewSettingsStatus(ctx)
	return settings.GitHubIssuesEnabled, err
}

func (s Server) chatEnabled(ctx context.Context) (bool, error) {
	if s.ReviewSettingsStatus == nil {
		return true, nil
	}
	settings, err := s.ReviewSettingsStatus(ctx)
	return settings.ChatEnabled, err
}

func (s Server) requireChatEnabled(w http.ResponseWriter, r *http.Request) bool {
	enabled, err := s.chatEnabled(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "chat settings are unavailable"})
		return false
	}
	if !enabled {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "chat is disabled in settings"})
		return false
	}
	return true
}

func (s Server) jsonEnabled(ctx context.Context) (bool, error) {
	if s.ReviewSettingsStatus == nil {
		return true, nil
	}
	settings, err := s.ReviewSettingsStatus(ctx)
	return settings.JSONEnabled, err
}

func (s Server) requireJSONEnabled(w http.ResponseWriter, r *http.Request) bool {
	enabled, err := s.jsonEnabled(r.Context())
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "error": "json input settings are unavailable"})
		return false
	}
	if !enabled {
		writeJSON(w, http.StatusForbidden, map[string]any{"ok": false, "error": "json input is disabled in settings"})
		return false
	}
	return true
}

func (s Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/chat" {
		http.NotFound(w, r)
		return
	}

	if !s.requireChatEnabled(w, r) {
		return
	}

	s.renderSitePage(r.Context(), w, sitePageData{
		Title:     "agent_00 Chat",
		BodyClass: "chat-body",
		PageClass: "chat-page",
		MainClass: "chat-main",
		Heading:   "Chat",
		Content: template.HTML(`<section class="chat-shell" aria-labelledby="chat-title">
        <div class="chat-head">
          <div>
            <h1 id="chat-title" class="chat-title" aria-label="Git / Chat">
              <span class="panel-section-title chat-title-github-logo" aria-hidden="true">
                <img src="/static/logos/github.svg" alt="">
              </span>
              <span class="panel-section-title chat-title-current">Chat</span>
            </h1>
          </div>
          <p id="chat-status" class="chat-status" aria-live="polite"></p>
        </div>
        <p id="chat-commit-signing-required" class="commit-signing-required hidden" role="alert" hidden>
          <span id="chat-commit-signing-required-message"></span>
          <a href="/#settings">Open Settings → Commit signing</a>
        </p>
        <div class="chat-controls">
          <label class="chat-search-field hidden">
            <i data-lucide="search" aria-hidden="true"></i>
            <input id="chat-repo-search" class="chat-search-input" type="search" spellcheck="false" placeholder="Search repositories" aria-label="Search repositories" disabled>
          </label>
        </div>
        <div id="chat-repo-grid" class="chat-repo-grid" aria-label="GitHub repositories"></div>
        <nav id="chat-repo-pagination" class="chat-repo-pagination hidden" aria-label="GitHub repository pages"></nav>
        <button id="chat-speech-toggle" class="chat-speech-toggle hidden" type="button" aria-label="Dictate chat prompt" aria-pressed="false" title="Dictate chat prompt" disabled>
          <i data-lucide="mic" aria-hidden="true"></i>
          <span class="sr-only">Dictate</span>
        </button>
      </section>
      <script>
        (function initChatRepos() {
          const grid = document.getElementById("chat-repo-grid");
          const status = document.getElementById("chat-status");
          const search = document.getElementById("chat-repo-search");
          const pagination = document.getElementById("chat-repo-pagination");
          const speechToggle = document.getElementById("chat-speech-toggle");
          const signingBanner = document.getElementById("chat-commit-signing-required");
          const signingBannerMessage = document.getElementById("chat-commit-signing-required-message");
          const CHAT_REPOS_PER_PAGE = 15;
          const SPEECH_SAMPLE_RATE = 16000;
          const SPEECH_STATUS_REFRESH_MS = 30000;
          const SPEECH_NATIVE_DICTATION_HINT = "The prompt is focused: use your keyboard's dictation key (microphone icon) to speak into it.";
          // The hint above promises focus, which the fallback cannot take when
          // no prompt is on screen or the remembered textarea has been
          // re-rendered away.
          const SPEECH_NATIVE_DICTATION_UNFOCUSED_HINT = "Tap the prompt box, then use your keyboard's dictation key (microphone icon) to speak into it.";
          const SPEECH_MIN_PEAK = 0.012;
          const SPEECH_MIN_RMS = 0.004;
          let repoPage = 1;
          let allRepos = [];
          let repoSearchQuery = "";
          const signingHold = { required: false, message: "" };
          const speech = {
            enabled: false,
            statusResolved: false,
            captureBlock: null,
            reachable: false,
            recording: false,
            starting: false,
            submitting: false,
            chunks: [],
            mediaStream: null,
            audioContext: null,
            source: null,
            processor: null,
            zeroGain: null,
            sampleCount: 0,
            squareSum: 0,
            peak: 0,
            statusTimer: null
          };
          if (!grid || !status) return;

          function trackChatEvent(name, params) {
            window.trackAnalyticsEvent?.(name, { ...params, source: "chat_page" });
          }

          function repoRunValue(repo) {
            const htmlURL = String(repo.html_url || "").trim();
            if (htmlURL) return htmlURL;
            const fullName = String(repo.full_name || "").trim();
            if (fullName) return "https://github.com/" + fullName.replace(/^\/+/, "");
            return String(repo.name || "").trim();
          }

          function repoOwnerType(repo) {
            const owner = repo && repo.owner ? repo.owner : {};
            return String(repo && (repo.owner_type || repo.owner_kind || owner.type || owner.kind) || "").trim().toLowerCase();
          }

          function repoOwnerIconName(repo) {
            return repoOwnerType(repo) === "organization" ? "building-2" : "user";
          }

          function repoOwnerIconLabel(repo) {
            return repoOwnerType(repo) === "organization" ? "Organization repository" : "Personal repository";
          }

          function repoOwnerAvatarURL(repo) {
            const owner = repo && repo.owner ? repo.owner : {};
            const raw = String(repo && (repo.owner_avatar_url || owner.avatar_url) || "").trim();
            if (!raw) return "";
            try {
              const url = new URL(raw);
              if (url.protocol === "https:" || url.protocol === "http:") {
                return url.href;
              }
            } catch (_err) {
              return "";
            }
            return "";
          }

          function renderRepoOwnerIcon(ownerIcon, repo) {
            const fallbackIcon = '<i data-lucide="' + repoOwnerIconName(repo) + '" aria-hidden="true"></i>';
            const fallback = () => {
              ownerIcon.classList.remove("chat-repo-card-owner-icon-has-avatar");
              ownerIcon.innerHTML = fallbackIcon;
              if (window.lucide && typeof window.lucide.createIcons === "function") {
                window.lucide.createIcons({ root: ownerIcon });
              }
            };
            const avatarURL = repoOwnerAvatarURL(repo);
            if (!avatarURL) {
              fallback();
              return;
            }
            const avatar = document.createElement("img");
            avatar.className = "chat-repo-card-owner-avatar";
            avatar.alt = "";
            avatar.loading = "lazy";
            avatar.decoding = "async";
            avatar.referrerPolicy = "no-referrer";
            avatar.src = avatarURL;
            avatar.addEventListener("error", fallback, { once: true });
            ownerIcon.classList.add("chat-repo-card-owner-icon-has-avatar");
            ownerIcon.replaceChildren(avatar);
          }

          function repoAnalyticsParams(repo, extra) {
            const ownerType = repoOwnerType(repo);
            return Object.assign({
              repo_visibility: repo && repo.private ? "private" : "public",
              owner_type: ["organization", "user"].includes(ownerType) ? ownerType : "unknown",
              has_language: Boolean(String(repo && repo.language || "").trim())
            }, extra || {});
          }

          function isRepoCardControlTarget(target, card) {
            if (!(target instanceof Element)) return false;
            const control = target.closest("a, button, input, select, textarea, [contenteditable='true'], [role='button']");
            return Boolean(control && control !== card);
          }

          function isIOSDevice() {
            const ua = String(navigator.userAgent || "");
            if (/iPad|iPhone|iPod/.test(ua)) return true;
            return navigator.platform === "MacIntel" && Number(navigator.maxTouchPoints || 0) > 1;
          }

          function isNonSafariIOSBrowser() {
            return isIOSDevice() && /FxiOS|CriOS|EdgiOS|OPiOS|GSA/i.test(String(navigator.userAgent || ""));
          }

          // The dictation key the fallback hands off to is a software-keyboard
          // key: iOS puts a mic next to the spacebar and Android keyboards do
          // the same. A desktop keyboard has none, so there is nothing to hand
          // off to there.
          function hasNativeDictationKey() {
            return isIOSDevice() || /Android/i.test(String(navigator.userAgent || ""));
          }

          // The handoff sentence names a key only a software keyboard carries,
          // so it is appended where one exists and dropped everywhere else: a
          // desktop message states the blocker and stops there.
          function withNativeDictationHint(detail) {
            return hasNativeDictationKey() ? detail + " " + SPEECH_NATIVE_DICTATION_HINT : detail;
          }

          // A phone reaches this UI on a LAN origin, where "open localhost
          // instead" is useless advice: only an HTTPS origin unlocks the
          // microphone there.
          function insecureContextAdvice() {
            const host = String(window.location.hostname || "");
            const localHost = host === "localhost" || host === "127.0.0.1" || host === "::1" || host === "[::1]";
            if (localHost) {
              return "Whisper dictation needs a secure page and this browser treats the current origin as insecure, so serve the UI over HTTPS to record.";
            }
            return "Whisper dictation needs a secure page: browsers share the microphone only over HTTPS or localhost, and this UI is served over plain http from " + (host || "this address") + ". Put it behind HTTPS (a tunnel or reverse proxy) to record from this device.";
          }

          // Only the static blockers are knowable up front: getUserMedia is
          // missing outside secure contexts and on browsers without capture
          // support. Whether an iOS browser other than Safari actually hands
          // over the microphone is knowable only once getUserMedia is called,
          // so speechCaptureDenial handles that runtime refusal.
          function speechCaptureSupport() {
            // A refusal shapes the button and its message until the next tap,
            // which clears the memory and asks again: a dismissed permission
            // prompt rejects exactly like a blocked one, and Chrome and Firefox
            // re-prompt for it.
            if (speech.captureBlock) return speech.captureBlock;
            const hasCapture = Boolean(navigator.mediaDevices && typeof navigator.mediaDevices.getUserMedia === "function");
            const hasAudioContext = Boolean(window.AudioContext || window.webkitAudioContext);
            if (hasCapture && hasAudioContext) {
              return { supported: true, reason: "", message: "" };
            }
            // The iOS check runs before the insecure-context one: a non-Safari
            // iOS browser on a plain-http origin trips both blockers at once,
            // and only this order lets the Safari advice reach it instead of
            // being shadowed by the generic insecure-context message.
            const insecure = window.isSecureContext === false;
            if (isNonSafariIOSBrowser()) {
              const detail = insecure
                ? insecureContextAdvice()
                : "This iOS browser is not exposing microphone capture to this page, so Whisper dictation cannot record here.";
              return {
                supported: false,
                reason: insecure ? "ios_non_safari_insecure_context" : "ios_non_safari_browser",
                message: withNativeDictationHint(detail + " Safari on iOS is the most reliable browser for Whisper dictation.")
              };
            }
            if (insecure) {
              return {
                supported: false,
                reason: "insecure_context",
                message: withNativeDictationHint(insecureContextAdvice())
              };
            }
            return {
              supported: false,
              reason: "unsupported_browser",
              message: withNativeDictationHint("This browser cannot capture microphone audio for Whisper.")
            };
          }

          // getUserMedia exists on iOS Firefox and Chrome, so the refusal only
          // shows up when it rejects. Permission denials, missing inputs, and
          // busy devices all land here and get the same native keyboard
          // dictation handoff.
          function speechCaptureDenial(err) {
            const name = String(err && err.name ? err.name : "");
            if (name === "NotAllowedError" || name === "SecurityError") {
              const iosBrowser = isNonSafariIOSBrowser();
              return {
                supported: false,
                reason: iosBrowser ? "ios_non_safari_denied" : "permission_denied",
                message: withNativeDictationHint("This browser did not grant microphone access, so Whisper dictation cannot record."
                  + (iosBrowser ? " On iOS, Safari is the most reliable browser for Whisper dictation." : ""))
              };
            }
            if (name === "NotFoundError" || name === "DevicesNotFoundError" || name === "OverconstrainedError") {
              return {
                supported: false,
                reason: "no_microphone",
                message: withNativeDictationHint("No microphone was available for Whisper dictation.")
              };
            }
            const detail = String(err && err.message ? err.message : "").trim();
            return {
              supported: false,
              reason: "capture_failed",
              message: withNativeDictationHint("Whisper dictation could not start the microphone" + (detail ? ": " + detail : "") + ".")
            };
          }

          function activeChatPromptInput() {
            if (document.activeElement instanceof HTMLTextAreaElement && document.activeElement.classList.contains("chat-repo-prompt")) {
              return document.activeElement;
            }
            return grid.querySelector(".chat-repo-card[aria-expanded='true'] .chat-repo-prompt");
          }

          function activeChatSpeechStream() {
            const input = activeChatPromptInput();
            return input ? input.closest(".speech-stream-wrap")?.querySelector(".speech-stream") : null;
          }

          function clampSpeechStreamLevel(level) {
            if (!Number.isFinite(level)) return 0;
            return Math.max(0, Math.min(1, level));
          }

          function setSpeechStreamActive(stream, active) {
            if (!(stream instanceof HTMLElement)) return;
            stream.classList.toggle("is-active", Boolean(active));
            if (!active) {
              stream.style.removeProperty("--speech-level");
            }
          }

          function setSpeechStreamLevel(stream, level) {
            if (!(stream instanceof HTMLElement)) return;
            stream.style.setProperty("--speech-level", clampSpeechStreamLevel(level).toFixed(3));
          }

          function speechStreamLevelFromSamples(input) {
            if (!input || !input.length) return 0;
            let sum = 0;
            let peak = 0;
            for (let i = 0; i < input.length; i += 1) {
              const sample = Math.max(-1, Math.min(1, Number(input[i]) || 0));
              const absSample = Math.abs(sample);
              if (absSample > peak) peak = absSample;
              sum += sample * sample;
            }
            const rms = Math.sqrt(sum / input.length);
            return Math.max(peak * 1.8, rms * 16);
          }

          function setChatSpeechStatus(tone, message) {
            retireChatNativeDictationHint();
            status.textContent = message;
            status.dataset.tone = tone || "";
          }

          // The native-dictation hint is parked on the open card's status line,
          // next to the prompt it talks about, while every other dictation
          // message goes to the page-top status. So retire it from here:
          // otherwise the card still reads "not reachable" once the next tap
          // has started recording.
          function retireChatNativeDictationHint() {
            grid.querySelectorAll('.chat-repo-submit-status[data-dictation-hint="true"]').forEach((node) => {
              node.textContent = "Press Enter to run.";
              node.dataset.tone = "";
              node.dataset.wrap = "";
              delete node.dataset.dictationHint;
            });
          }

          // A permission refusal flips the button into its keyboard-dictation
          // state and keeps the explanation on screen. A missing or busy
          // microphone can come back on its own, so those are not remembered.
          function rememberSpeechCaptureBlock(denial) {
            // Remembering is only useful where that keyboard state exists: on a
            // desktop it would hide the mic button and strand the user with no
            // way to ask for the microphone again.
            if (!hasNativeDictationKey()) return denial;
            if (denial && !denial.supported && (denial.reason === "permission_denied" || denial.reason === "ios_non_safari_denied")) {
              speech.captureBlock = denial;
            }
            return denial;
          }

          // A dismissed permission prompt rejects as NotAllowedError just like
          // a blocked one, and Chrome and Firefox ask again on the next user
          // gesture. So a remembered refusal lasts only until the next tap,
          // which drops it and retries capture instead of latching the fallback
          // for the whole session.
          function retrySpeechCaptureBlock() {
            if (!speech.captureBlock) return false;
            speech.captureBlock = null;
            return true;
          }

          // Whisper capture needs the sidecar reachable; native keyboard
          // dictation needs nothing, so keep the mic visible as a fallback
          // affordance whenever this browser cannot record.
          function chatSpeechAvailability() {
            const support = speechCaptureSupport();
            // Keyboard dictation needs no server, so a browser that cannot
            // record keeps the fallback button until a status poll actually
            // reports dictation off. The very first poll may have failed,
            // leaving nothing to preserve.
            const enabled = speech.enabled || (!speech.statusResolved && !support.supported);
            if (!enabled) {
              return { visible: false, nativeMessage: "", support: support };
            }
            if (!support.supported) {
              // The fallback hands off to the software-keyboard dictation key,
              // so a desktop browser that cannot record has nowhere to hand off
              // to: keep the button hidden there instead of advertising a
              // missing key.
              if (!hasNativeDictationKey()) {
                return { visible: false, nativeMessage: "", support: support };
              }
              return { visible: true, nativeMessage: support.message, support: support };
            }
            // Capture works but whisper has nowhere to send it. The default
            // host is a Compose service name, so this is the normal state of
            // every deployment without the sidecar: only offer the fallback
            // where a software keyboard actually carries a dictation key, and
            // keep the button hidden otherwise.
            if (!speech.reachable) {
              if (!hasNativeDictationKey()) {
                return { visible: false, nativeMessage: "", support: support };
              }
              const unreachable = speechUnreachableFallback();
              return { visible: true, nativeMessage: unreachable.message, support: unreachable };
            }
            return { visible: true, nativeMessage: "", support: support };
          }

          // Whisper needs its sidecar; the platform dictation key needs
          // nothing, so an unreachable sidecar is a fallback case rather than a
          // dead end.
          function speechUnreachableFallback() {
            return {
              supported: false,
              reason: "whisper_unreachable",
              message: withNativeDictationHint("Whisper dictation is not reachable, so this browser cannot record to it.")
            };
          }

          function syncChatSpeechButton() {
            if (!speechToggle) return;
            const availability = chatSpeechAvailability();
            const visible = availability.visible;
            const native = Boolean(visible && availability.nativeMessage);
            const busy = Boolean(speech.recording || speech.submitting);
            const idleLabel = native ? "Dictate chat prompt with the keyboard dictation key" : "Dictate chat prompt";
            speechToggle.classList.toggle("hidden", !visible);
            speechToggle.classList.toggle("speech-native", native);
            speechToggle.disabled = !visible || speech.starting || (!native && Boolean(speech.submitting));
            speechToggle.classList.toggle("recording", Boolean(speech.recording));
            speechToggle.setAttribute("aria-hidden", visible ? "false" : "true");
            // Only the whisper button toggles between record and stop. The
            // native fallback focuses the prompt once per tap, so it carries no
            // pressed state to announce.
            if (native) {
              speechToggle.removeAttribute("aria-pressed");
            } else {
              speechToggle.setAttribute("aria-pressed", speech.recording ? "true" : "false");
            }
            speechToggle.setAttribute("aria-label", speech.recording ? "Stop dictation" : idleLabel);
            speechToggle.title = speech.recording
              ? "Stop dictation"
              : (native ? availability.nativeMessage : (busy ? "Transcribing" : idleLabel));
            const icon = speech.recording ? "square" : (native ? "keyboard" : "mic");
            const srText = speech.recording ? "Stop dictation" : "Dictate";
            speechToggle.innerHTML = '<i data-lucide="' + icon + '" aria-hidden="true"></i><span class="sr-only">' + srText + '</span>';
            if (window.lucide && typeof window.lucide.createIcons === "function") {
              window.lucide.createIcons({ root: speechToggle });
            }
          }

          async function refreshChatSpeechStatus() {
            // A poll that lands mid-recording must not retract the sidecar:
            // dropping it here flips the live stop button back into its idle
            // state and strands the capture that is already running.
            const active = Boolean(speech.recording || speech.submitting);
            try {
              const response = await fetch("/api/speech/status", { cache: "no-store" });
              const body = await response.json().catch(() => null);
              const speechStatus = body && body.speech ? body.speech : {};
              speech.enabled = Boolean(speechStatus.enabled);
              speech.statusResolved = true;
              speech.reachable = active && speech.reachable ? speech.reachable : Boolean(speechStatus.reachable);
              if (window.AgentHeader && typeof window.AgentHeader.updateSpeechConnection === "function") {
                window.AgentHeader.updateSpeechConnection(
                  speech.enabled && speech.reachable,
                  speech.reachable ? "Connected" : "Unavailable"
                );
              }
            } catch (_err) {
              // A failed poll only proves the sidecar status is unknown. Keep
              // the last known enabled flag so the server-independent keyboard
              // dictation fallback button survives a transient fetch error, and
              // keep the sidecar flag while a capture is in flight.
              if (!active) {
                speech.reachable = false;
              }
              if (window.AgentHeader && typeof window.AgentHeader.updateSpeechConnection === "function") {
                window.AgentHeader.updateSpeechConnection(false, "Unavailable");
              }
            } finally {
              syncChatSpeechButton();
              if (!speech.statusTimer) {
                speech.statusTimer = window.setInterval(refreshChatSpeechStatus, SPEECH_STATUS_REFRESH_MS);
              }
            }
          }

          async function toggleChatSpeechDictation() {
            if (speech.starting || speech.submitting) return;
            // Each tap is a fresh user gesture, so a remembered refusal is
            // dropped here and capture is retried; only the static blockers
            // stay unsupported.
            let support = speechCaptureSupport();
            if (!support.supported && retrySpeechCaptureBlock()) {
              support = speechCaptureSupport();
            }
            if (!support.supported) {
              startChatNativeDictation(support);
              return;
            }
            if (speech.recording) {
              await stopChatSpeechDictation();
              return;
            }
            // iOS raises the keyboard only for a focus() that runs inside the
            // tap gesture. getUserMedia is awaited next, so claim focus now: if
            // capture is refused, the keyboard fallback is already usable.
            focusChatPromptInput();
            await startChatSpeechDictation();
          }

          // Returns the prompt only when it actually took focus: a re-rendered
          // card leaves a detached textarea behind, and focus() on it is a
          // no-op.
          function focusChatPromptInput() {
            const input = activeChatPromptInput();
            if (!input) return null;
            input.focus();
            const end = String(input.value || "").length;
            input.selectionStart = end;
            input.selectionEnd = end;
            return document.activeElement === input ? input : null;
          }

          // The card's own status line, which sits next to the prompt the hint
          // talks about. The page-top status is the repository counter and the
          // next grid render overwrites anything parked there.
          function activeChatPromptStatus() {
            const input = activeChatPromptInput();
            const panel = input ? input.closest(".chat-repo-panel") : null;
            return panel ? panel.querySelector(".chat-repo-submit-status") : null;
          }

          // Whisper cannot record here, so hand the user to the platform
          // dictation key by focusing the prompt and explaining the limitation.
          function startChatNativeDictation(support) {
            const input = activeChatPromptInput();
            const focused = Boolean(focusChatPromptInput());
            // Sync first either way: a remembered refusal has to reach the
            // button even when no card is open to focus, or the mic keeps
            // advertising a recording it cannot start.
            syncChatSpeechButton();
            if (!input) {
              setChatSpeechStatus("error", "Open a repository prompt before dictating.");
              return;
            }
            const message = support && support.message ? support.message : withNativeDictationHint("Microphone capture is unavailable in this browser.");
            // The hint promises the prompt is focused, so swap in the "tap the
            // prompt box" wording when the focus did not land.
            const text = focused ? message : message.replace(SPEECH_NATIVE_DICTATION_HINT, SPEECH_NATIVE_DICTATION_UNFOCUSED_HINT);
            const cardStatus = activeChatPromptStatus();
            if (cardStatus) {
              cardStatus.textContent = text;
              cardStatus.dataset.tone = "warn";
              // The hint names the key to press, so let it wrap instead of
              // being ellipsized away by the single-line card status styling.
              cardStatus.dataset.wrap = hasNativeDictationKey() ? "true" : "";
              // Marks the parked hint so the next dictation message, which goes
              // to the page-top status, can retire it instead of leaving it
              // stale under the prompt.
              cardStatus.dataset.dictationHint = "true";
            } else {
              setChatSpeechStatus("warn", text);
            }
            trackChatEvent("chat_speech_native_fallback", { reason: support && support.reason ? support.reason : "unsupported_browser" });
          }

          async function startChatSpeechDictation() {
            const input = activeChatPromptInput();
            if (!input) {
              setChatSpeechStatus("error", "Open a repository prompt before dictating.");
              return;
            }
            const stream = activeChatSpeechStream();
            const support = speechCaptureSupport();
            if (!support.supported) {
              startChatNativeDictation(support);
              return;
            }
            speech.starting = true;
            try {
              // Unlock Web Audio within the tap, before status or microphone awaits
              // lose user activation. Handle resume rejection while permission is pending.
              const AudioCtor = window.AudioContext || window.webkitAudioContext;
              speech.audioContext = new AudioCtor();
              const audioReady = (speech.audioContext.state !== "running"
                ? speech.audioContext.resume() : Promise.resolve()).then(() => null, err => err);
              syncChatSpeechButton();
              if (!speech.reachable) {
                await refreshChatSpeechStatus();
              }
              if (!speech.reachable) {
                cleanupChatSpeechCapture();
                startChatNativeDictation(speechUnreachableFallback());
                return;
              }

              try {
                speech.mediaStream = await navigator.mediaDevices.getUserMedia({
                  audio: { channelCount: 1, echoCancellation: true, noiseSuppression: true }
                });
              } catch (err) {
                cleanupChatSpeechCapture();
                trackChatEvent("chat_speech_failed", { stage: "capture" });
                startChatNativeDictation(rememberSpeechCaptureBlock(speechCaptureDenial(err)));
                return;
              }
              const audioError = await audioReady;
              if (audioError) throw audioError;

              speech.chunks = [];
              resetSpeechCaptureStats();
              speech.source = speech.audioContext.createMediaStreamSource(speech.mediaStream);
              speech.processor = speech.audioContext.createScriptProcessor(4096, 1, 1);
              speech.zeroGain = speech.audioContext.createGain();
              speech.zeroGain.gain.value = 0;
              speech.processor.onaudioprocess = (event) => {
                if (!speech.recording || !speech.audioContext) return;
                const inputBuffer = event.inputBuffer.getChannelData(0);
                const downsampled = downsampleSpeech(inputBuffer, speech.audioContext.sampleRate, SPEECH_SAMPLE_RATE);
                updateSpeechCaptureStats(downsampled);
                setSpeechStreamLevel(stream, speechStreamLevelFromSamples(downsampled));
                speech.chunks.push(floatToSpeechPCM(downsampled));
              };
              speech.source.connect(speech.processor);
              speech.processor.connect(speech.zeroGain);
              speech.zeroGain.connect(speech.audioContext.destination);
              speech.recording = true;
              syncChatSpeechButton();
              setSpeechStreamActive(stream, true);
              // The focus taken inside the tap only exists to raise the
              // software keyboard if capture is refused. Recording started, so
              // drop it: the keyboard would otherwise cover the stop button.
              // Desktop has no such keyboard, so the prompt keeps the focus
              // recording has always given it.
              if (!hasNativeDictationKey()) {
                input.focus();
              } else if (document.activeElement === input) {
                input.blur();
              }
              setChatSpeechStatus("warn", "Listening. Press the mic again to stop.");
              trackChatEvent("chat_speech_started");
            } catch (err) {
              cleanupChatSpeechCapture();
              setChatSpeechStatus("error", "Dictation failed: " + (err && err.message ? err.message : "capture failed"));
              trackChatEvent("chat_speech_failed", { stage: "capture" });
            } finally {
              speech.starting = false;
              syncChatSpeechButton();
            }
          }

          async function stopChatSpeechDictation() {
            const target = activeChatPromptInput();
            const chunks = speech.chunks.slice();
            const captureStats = currentSpeechCaptureStats(chunks);
            cleanupChatSpeechCapture();
            if (!chunks.length || captureStats.bytes <= 0) {
              setChatSpeechStatus("warn", "No speech audio was captured.");
              return;
            }
            speech.submitting = true;
            syncChatSpeechButton();
            setChatSpeechStatus("warn", "Transcribing...");
            try {
              const response = await fetch("/api/speech/transcribe", {
                method: "POST",
                headers: { "Content-Type": "application/octet-stream" },
                body: concatSpeechBuffers(chunks)
              });
              const body = await response.json().catch(() => null);
              if (!response.ok || !body || !body.ok) {
                if (body && (body.code === "speech_unavailable" || body.code === "speech_disabled")) {
                  speech.enabled = body.code !== "speech_disabled";
                  speech.reachable = false;
                }
                throw new Error(body && body.error ? body.error : "speech http " + response.status);
              }
              const text = String(body.text || "").trim();
              if (!text) {
                const nearSilent = Boolean(body && body.audio && body.audio.near_silent || captureStats.nearSilent);
                setChatSpeechStatus("warn", nearSilent ? "No speech was recognized. Check microphone input." : "No speech was recognized.");
                trackChatEvent("chat_speech_failed", { stage: nearSilent ? "quiet_empty_transcript" : "empty_transcript" });
                return;
              }
              appendDictatedChatText(target || activeChatPromptInput(), text);
              setChatSpeechStatus("ok", "Dictation added to prompt.");
              trackChatEvent("chat_speech_succeeded");
            } catch (err) {
              setChatSpeechStatus("error", "Dictation failed: " + (err && err.message ? err.message : "transcribe failed"));
              trackChatEvent("chat_speech_failed", { stage: "transcribe" });
            } finally {
              speech.submitting = false;
              syncChatSpeechButton();
            }
          }

          function cleanupChatSpeechCapture() {
            speech.recording = false;
            if (speech.processor) {
              speech.processor.disconnect();
              speech.processor.onaudioprocess = null;
            }
            if (speech.source) speech.source.disconnect();
            if (speech.zeroGain) speech.zeroGain.disconnect();
            if (speech.mediaStream) {
              for (const track of speech.mediaStream.getTracks()) {
                track.stop();
              }
            }
            if (speech.audioContext) {
              speech.audioContext.close().catch(() => {});
            }
            speech.mediaStream = null;
            speech.audioContext = null;
            speech.source = null;
            speech.processor = null;
            speech.zeroGain = null;
            speech.chunks = [];
            resetSpeechCaptureStats();
            setSpeechStreamActive(activeChatSpeechStream(), false);
            syncChatSpeechButton();
          }

          function resetSpeechCaptureStats() {
            speech.sampleCount = 0;
            speech.squareSum = 0;
            speech.peak = 0;
          }

          function updateSpeechCaptureStats(input) {
            if (!input || !input.length) return;
            for (let i = 0; i < input.length; i += 1) {
              const sample = Math.max(-1, Math.min(1, Number(input[i]) || 0));
              const absSample = Math.abs(sample);
              if (absSample > speech.peak) {
                speech.peak = absSample;
              }
              speech.squareSum += sample * sample;
            }
            speech.sampleCount += input.length;
          }

          function currentSpeechCaptureStats(chunks) {
            const bytes = chunks.reduce((sum, chunk) => sum + chunk.byteLength, 0);
            const sampleCount = speech.sampleCount || Math.floor(bytes / 2);
            const rms = sampleCount > 0 ? Math.sqrt(speech.squareSum / sampleCount) : 0;
            const nearSilent = bytes > 0 && speech.peak < SPEECH_MIN_PEAK && rms < SPEECH_MIN_RMS;
            return {
              bytes,
              sampleCount,
              peak: speech.peak,
              rms,
              nearSilent
            };
          }

          function appendDictatedChatText(input, text) {
            if (!(input instanceof HTMLTextAreaElement)) {
              setChatSpeechStatus("error", "Open a repository prompt before dictating.");
              return;
            }
            const dictated = String(text || "").trim();
            if (!dictated) return;
            const current = String(input.value || "");
            const separator = current.trim() ? (current.endsWith("\n") ? "" : "\n") : "";
            input.value = current + separator + dictated;
            input.dispatchEvent(new Event("input", { bubbles: true }));
            input.focus();
            input.selectionStart = input.value.length;
            input.selectionEnd = input.value.length;
          }

          function downsampleSpeech(input, inputRate, outputRate) {
            if (inputRate === outputRate) return input;
            const ratio = inputRate / outputRate;
            const outputLength = Math.round(input.length / ratio);
            const output = new Float32Array(outputLength);
            let inputOffset = 0;
            for (let outputOffset = 0; outputOffset < outputLength; outputOffset += 1) {
              const nextInputOffset = Math.round((outputOffset + 1) * ratio);
              let sum = 0;
              let count = 0;
              for (let i = inputOffset; i < nextInputOffset && i < input.length; i += 1) {
                sum += input[i];
                count += 1;
              }
              output[outputOffset] = count > 0 ? sum / count : 0;
              inputOffset = nextInputOffset;
            }
            return output;
          }

          function floatToSpeechPCM(input) {
            const buffer = new ArrayBuffer(input.length * 2);
            const view = new DataView(buffer);
            for (let i = 0; i < input.length; i += 1) {
              const sample = Math.max(-1, Math.min(1, input[i]));
              view.setInt16(i * 2, sample < 0 ? sample * 0x8000 : sample * 0x7fff, true);
            }
            return buffer;
          }

          function concatSpeechBuffers(chunks) {
            const total = chunks.reduce((sum, chunk) => sum + chunk.byteLength, 0);
            const output = new Uint8Array(total);
            let offset = 0;
            for (const chunk of chunks) {
              output.set(new Uint8Array(chunk), offset);
              offset += chunk.byteLength;
            }
            return output;
          }

          // This page posts to the same /api/local-prompt gate the dashboard
          // uses, and the server refuses every task while commit signing is
          // required without a saved key. Mirror that hold here: the dashboard
          // banner and its signing tab live in index.html, which this page does
          // not load, so without this a prompt here fails with a raw API error.
          function commitSigningHoldMessage() {
            return signingHold.message
              || "Commit signing is required, but no signing key is saved. Save one in Settings → Commit signing to run tasks.";
          }

          function renderCommitSigningHold() {
            if (!signingBanner || !signingBannerMessage) return;
            // The attribute and the shared .hidden class are kept in step so a
            // style rule on either one cannot leave an empty banner on screen.
            signingBanner.hidden = !signingHold.required;
            signingBanner.classList.toggle("hidden", !signingHold.required);
            if (!signingHold.required) {
              signingBannerMessage.textContent = "";
              return;
            }
            // role="alert" announces content that changes while the element is
            // rendered, so reveal it before filling it in.
            signingBannerMessage.textContent = commitSigningHoldMessage();
          }

          async function refreshCommitSigningHold() {
            try {
              const response = await fetch("/api/commit-signing", {
                cache: "no-store",
                headers: { Accept: "application/json" }
              });
              const body = await response.json();
              const settings = body && body.settings ? body.settings : null;
              if (!response.ok || !settings) return;
              signingHold.required = Boolean(settings.setup_required);
              signingHold.message = signingHold.required ? String(settings.message || "").trim() : "";
              renderCommitSigningHold();
            } catch (_err) {
              // Keep the last known hold: a submit attempt still fails closed on
              // the server, which re-checks and reports the reason.
            }
          }

          async function submitRepoPrompt(repo, input, statusNode) {
            const prompt = String(input.value || "").trim();
            // A dictation hint may have left the status wrapping; submit
            // messages are single-line again, and they own the line from here
            // so the hint must not be retired out from under them later.
            statusNode.dataset.wrap = "";
            delete statusNode.dataset.dictationHint;
            if (signingHold.required) {
              // The hold can be cleared elsewhere, by saving a key in Settings
              // or in another tab, so re-read it before refusing. Without this
              // the last loaded state sticks and this tab keeps rejecting
              // prompts the server would now accept, until a reload.
              statusNode.textContent = "Checking commit signing...";
              statusNode.dataset.tone = "warn";
              await refreshCommitSigningHold();
            }
            if (signingHold.required) {
              statusNode.textContent = commitSigningHoldMessage();
              statusNode.dataset.tone = "error";
              renderCommitSigningHold();
              trackChatEvent("chat_repo_prompt_validation_failed", repoAnalyticsParams(repo, { validation_error: "commit_signing_setup_required" }));
              return;
            }
            if (!prompt) {
              statusNode.textContent = "Prompt is required.";
              statusNode.dataset.tone = "error";
              input.focus();
              trackChatEvent("chat_repo_prompt_validation_failed", repoAnalyticsParams(repo, { validation_error: "missing_prompt" }));
              return;
            }
            const payload = {
              repo: repoRunValue(repo),
              prompt: prompt
            };
            const branch = String(repo.default_branch || "").trim();
            if (branch) {
              payload.baseBranch = branch;
            }
            statusNode.textContent = "Submitting...";
            statusNode.dataset.tone = "warn";
            trackChatEvent("chat_repo_prompt_started", repoAnalyticsParams(repo, {
              has_default_branch: Boolean(branch)
            }));
            let failureEvent = "chat_repo_prompt_failed";
            let httpStatus;
            try {
              const response = await fetch("/api/local-prompt", {
                method: "POST",
                headers: { "Content-Type": "application/json", "X-Agent-Task-Source": "chat" },
                body: JSON.stringify(payload)
              });
              let body = null;
              try {
                body = await response.json();
              } catch (_err) {
                body = null;
              }
              if (!response.ok) {
                httpStatus = response.status;
                if (httpStatus === 409 && body?.duplicate) failureEvent = "chat_repo_prompt_duplicate";
                throw new Error(body && body.error ? body.error : "submit http " + response.status);
              }
              const requestID = body && body.request_id ? body.request_id : "(unknown)";
              input.value = "";
              statusNode.textContent = "Queued request " + requestID;
              statusNode.dataset.tone = "ok";
              trackChatEvent("chat_repo_prompt_succeeded", repoAnalyticsParams(repo));
            } catch (err) {
              statusNode.textContent = "Submit failed: " + (err && err.message ? err.message : "unknown error");
              statusNode.dataset.tone = "error";
              trackChatEvent(failureEvent, repoAnalyticsParams(repo, { http_status: httpStatus }));
              // A rejection can be the signing hold appearing between loads, so
              // surface the banner instead of leaving only the API message.
              void refreshCommitSigningHold();
            }
          }

          function repoCard(repo) {
            const visibility = repo.private ? "Private" : "Public";
            const repoValue = repoRunValue(repo);
            const card = document.createElement("div");
            card.className = "chat-repo-card";
            card.tabIndex = 0;
            card.setAttribute("role", "button");
            card.dataset.repoKey = repoValue;
            card.setAttribute("aria-expanded", "false");
            card.setAttribute("aria-label", "Open " + String(repo.full_name || repo.name || "repository") + " panel (" + visibility + " repository)");

            const head = document.createElement("span");
            head.className = "chat-repo-card-head";

            const ownerIcon = document.createElement("span");
            ownerIcon.className = "chat-repo-card-owner-icon";
            ownerIcon.title = repoOwnerIconLabel(repo);
            ownerIcon.setAttribute("aria-hidden", "true");
            renderRepoOwnerIcon(ownerIcon, repo);
            head.appendChild(ownerIcon);

            const title = document.createElement("span");
            title.className = "chat-repo-card-title";
            title.textContent = String(repo.full_name || repo.name || "Unnamed repository");
            head.appendChild(title);

            const chatIcon = document.createElement("span");
            chatIcon.className = "chat-repo-card-chat-icon";
            chatIcon.title = "Prompt";
            chatIcon.setAttribute("aria-hidden", "true");
            chatIcon.innerHTML = '<i data-lucide="message-circle" aria-hidden="true"></i>';
            head.appendChild(chatIcon);
            card.appendChild(head);

            const description = document.createElement("span");
            description.className = "chat-repo-card-description";
            description.textContent = String(repo.description || "No description.");
            card.appendChild(description);

            const meta = document.createElement("span");
            meta.className = "chat-repo-card-meta";
            const language = String(repo.language || "").trim();
            const visibilityIcon = document.createElement("span");
            visibilityIcon.className = "chat-repo-card-visibility " + (repo.private ? "chat-repo-card-visibility-private" : "chat-repo-card-visibility-public");
            visibilityIcon.title = visibility;
            visibilityIcon.setAttribute("role", "img");
            visibilityIcon.setAttribute("aria-label", visibility);
            visibilityIcon.innerHTML = '<i data-lucide="' + (repo.private ? "lock" : "globe") + '" aria-hidden="true"></i>';
            meta.appendChild(visibilityIcon);
            if (language) {
              const languageNode = document.createElement("span");
              languageNode.className = "chat-repo-card-language";
              languageNode.textContent = language;
              meta.appendChild(languageNode);
            }
            card.appendChild(meta);

            const panel = document.createElement("span");
            panel.className = "chat-repo-panel";

            const input = document.createElement("textarea");
            input.className = "chat-repo-prompt";
            input.rows = 3;
            input.placeholder = "Prompt for default branch";
            input.setAttribute("aria-label", "Prompt for " + String(repo.full_name || repo.name || "repository"));
            const inputWrap = document.createElement("span");
            inputWrap.className = "speech-stream-wrap chat-repo-prompt-wrap";
            const speechStream = document.createElement("span");
            speechStream.className = "speech-stream chat-speech-stream";
            speechStream.setAttribute("aria-hidden", "true");
            inputWrap.append(input, speechStream);

            const panelStatus = document.createElement("span");
            panelStatus.className = "chat-repo-submit-status";
            panelStatus.setAttribute("aria-live", "polite");
            panelStatus.textContent = "Press Enter to run.";

            input.addEventListener("keydown", (event) => {
              if (event.key !== "Enter" || event.shiftKey) return;
              event.preventDefault();
              event.stopPropagation();
              void submitRepoPrompt(repo, input, panelStatus);
            });
            input.addEventListener("click", (event) => {
              event.stopPropagation();
            });
            input.addEventListener("pointerdown", (event) => {
              event.stopPropagation();
            });
            panel.append(inputWrap, panelStatus);
            card.appendChild(panel);

            const openPrompt = () => {
              if (card.getAttribute("aria-expanded") !== "true") {
                trackChatEvent("chat_repo_prompt_opened", repoAnalyticsParams(repo));
              }
              grid.querySelectorAll(".chat-repo-card[aria-expanded='true']").forEach((node) => {
                if (node !== card) node.setAttribute("aria-expanded", "false");
              });
              card.setAttribute("aria-expanded", "true");
              input.focus();
            };

            card.addEventListener("click", (event) => {
              if (isRepoCardControlTarget(event.target, card)) return;
              openPrompt();
            });
            card.addEventListener("keydown", (event) => {
              if (event.target === input || (event.key !== "Enter" && event.key !== " ")) return;
              event.preventDefault();
              openPrompt();
            });
            if (window.lucide && typeof window.lucide.createIcons === "function") {
              window.lucide.createIcons({ root: card });
            }

            return card;
          }

          function repoCardSignature(repo) {
            return {
              value: repoRunValue(repo),
              title: String(repo.full_name || repo.name || "Unnamed repository"),
              description: String(repo.description || "No description."),
              language: String(repo.language || "").trim(),
              visibility: repo.private ? "private" : "public",
              ownerType: repoOwnerType(repo),
              ownerAvatar: repoOwnerAvatarURL(repo)
            };
          }

          function repoCardSignatureString(repo) {
            return JSON.stringify(repoCardSignature(repo));
          }

          function repoCardNode(repo, reusableCards) {
            const repoValue = repoRunValue(repo);
            const renderSig = repoCardSignatureString(repo);
            const existing = repoValue ? reusableCards.get(repoValue) : null;
            if (existing instanceof HTMLElement && existing.dataset.renderSig === renderSig) {
              return existing;
            }
            const card = repoCard(repo);
            card.dataset.renderSig = renderSig;
            return card;
          }

          function repoGridRenderSignature(pageRepos, context) {
            return JSON.stringify({
              searchQuery: repoSearchQuery,
              page: repoPage,
              repoCount: Number(context && context.repoCount) || 0,
              unfilteredRepoCount: Number(context && context.unfilteredRepoCount) || 0,
              cards: pageRepos.map(repoCardSignature)
            });
          }

          function renderPagination(totalRepos, totalPages, renderPage) {
            if (!pagination) return;
            pagination.replaceChildren();
            pagination.classList.toggle("hidden", totalPages <= 1);
            if (totalPages <= 1) return;

            const previous = document.createElement("button");
            previous.className = "chat-repo-page-button";
            previous.type = "button";
            previous.textContent = "Previous";
            previous.disabled = repoPage <= 1;
            previous.addEventListener("click", () => {
              if (repoPage <= 1) return;
              repoPage -= 1;
              trackChatEvent("chat_repo_page_changed", { direction: "previous", page: repoPage });
              renderPage();
            });

            const label = document.createElement("span");
            label.className = "chat-repo-page-label";
            label.textContent = "Page " + repoPage + " of " + totalPages;

            const next = document.createElement("button");
            next.className = "chat-repo-page-button";
            next.type = "button";
            next.textContent = "Next";
            next.disabled = repoPage >= totalPages || totalRepos === 0;
            next.addEventListener("click", () => {
              if (repoPage >= totalPages) return;
              repoPage += 1;
              trackChatEvent("chat_repo_page_changed", { direction: "next", page: repoPage });
              renderPage();
            });

            pagination.append(previous, label, next);
          }

          function filterRepos(repos, query) {
            const terms = String(query || "").trim().toLowerCase().split(/\s+/).filter(Boolean);
            if (terms.length === 0) return repos;
            return repos.filter((repo) => {
              const haystack = [
                repo.full_name,
                repo.name,
                repo.description,
                repo.language,
                repo.owner_type,
                repo.html_url,
                repo.default_branch
              ].map((value) => String(value || "").toLowerCase()).join(" ");
              return terms.every((term) => haystack.includes(term));
            });
          }

          function syncSearchVisibility(active) {
            if (!search) return;
            const searchField = search.closest(".chat-search-field");
            const enabled = Boolean(active);
            if (searchField) {
              searchField.classList.toggle("hidden", !enabled);
            }
            search.disabled = !enabled;
          }

          function renderRepos(sourceRepos) {
            const unfilteredRepoCount = sourceRepos.length;
            syncSearchVisibility(unfilteredRepoCount > 1);
            const repos = filterRepos(sourceRepos, repoSearchQuery);
            const totalPages = Math.max(1, Math.ceil(repos.length / CHAT_REPOS_PER_PAGE));
            repoPage = Math.min(Math.max(1, repoPage), totalPages);
            const start = (repoPage - 1) * CHAT_REPOS_PER_PAGE;
            const pageRepos = repos.slice(start, start + CHAT_REPOS_PER_PAGE);
            const renderSig = repoGridRenderSignature(pageRepos, {
              repoCount: repos.length,
              unfilteredRepoCount
            });
            const shouldRenderGrid = grid.dataset.renderSig !== renderSig;
            if (shouldRenderGrid) {
              grid.dataset.renderSig = renderSig;
              const reusableCards = new Map();
              grid.querySelectorAll(".chat-repo-card[data-repo-key]").forEach((card) => {
                if (card instanceof HTMLElement && card.dataset.repoKey) {
                  reusableCards.set(card.dataset.repoKey, card);
                }
              });
              grid.replaceChildren(...pageRepos.map((repo) => repoCardNode(repo, reusableCards)));
            }
            if (repos.length === 0) {
              status.textContent = "0 repositories";
              if (shouldRenderGrid) {
                const empty = document.createElement("p");
                empty.className = "chat-empty";
                empty.textContent = repoSearchQuery ? "No repositories match search." : "No repositories found.";
                grid.appendChild(empty);
              }
            } else if (repoSearchQuery) {
              status.textContent = repos.length === unfilteredRepoCount
                ? (repos.length === 1 ? "1 repository" : repos.length + " repositories")
                : repos.length + " of " + unfilteredRepoCount + " repositories";
            } else if (repos.length <= CHAT_REPOS_PER_PAGE) {
              status.textContent = repos.length === 1 ? "1 repository" : repos.length + " repositories";
            } else {
              const end = start + pageRepos.length;
              status.textContent = (start + 1) + "-" + end + " of " + repos.length + " repositories";
            }
            renderPagination(repos.length, totalPages, () => renderRepos(sourceRepos));
          }

          if (search) {
            search.addEventListener("input", () => {
              repoSearchQuery = search.value;
              repoPage = 1;
              renderRepos(allRepos);
              const resultCount = filterRepos(allRepos, repoSearchQuery).length;
              trackChatEvent("chat_repo_search_changed", {
                has_query: Boolean(String(repoSearchQuery || "").trim()),
                result_count: resultCount
              });
            });
          }
          if (speechToggle) {
            speechToggle.addEventListener("click", (event) => {
              event.preventDefault();
              void toggleChatSpeechDictation();
            });
          }

          async function loadRepos() {
            try {
              const response = await fetch("/api/github/repos", { cache: "no-store" });
              const body = await response.json();
              if (!response.ok || !body || body.ok === false) {
                throw new Error(body && body.error ? body.error : "github repositories request failed");
              }
              const repos = Array.isArray(body.repos) ? body.repos : [];
              allRepos = repos;
              renderRepos(allRepos);
              trackChatEvent("chat_repos_loaded", { repo_count: repos.length });
            } catch (err) {
              status.textContent = err && err.message ? err.message : "Unable to load repositories.";
              grid.dataset.renderSig = "";
              grid.replaceChildren();
              syncSearchVisibility(false);
              trackChatEvent("chat_repos_load_failed");
            }
          }

          void loadRepos();
          void refreshCommitSigningHold();
          void refreshChatSpeechStatus();
        })();
      </script>`),
	})
}

func (s Server) renderSitePage(ctx context.Context, w http.ResponseWriter, data sitePageData) {
	data.BottomDock = template.HTML(bottomDockPlaceholder)
	var page bytes.Buffer
	if err := sitePageTemplate.Execute(&page, data); err != nil {
		s.logf("localruntime.ui status=warn event=render_site_page err=%q", err)
		http.Error(w, "page is unavailable", http.StatusInternalServerError)
		return
	}
	rendered := s.injectBottomDockComponent(ctx, page.Bytes())

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(rendered)
}

func (s Server) injectIndexConfig(data []byte) []byte {
	type indexConfig struct {
		AutomaticMode        bool         `json:"automaticMode"`
		ConfiguredHarness    string       `json:"configuredHarness"`
		ConfiguredAgentLabel string       `json:"configuredAgentLabel"`
		PromptImageHarnesses []string     `json:"promptImageHarnesses"`
		GitHubReposReady     bool         `json:"githubReposReady"`
		GitHubReposStale     bool         `json:"githubReposStale,omitempty"`
		GitHubRepos          []GitHubRepo `json:"githubRepos,omitempty"`
	}
	configuredHarness := strings.TrimSpace(s.ConfiguredHarness)
	configuredAgentLabel := ""
	if configuredHarness != "" {
		configuredAgentLabel = agentruntime.DisplayName(configuredHarness)
	}
	repos, reposReady, reposFresh := s.cachedGitHubRepos()
	cfg, err := json.Marshal(indexConfig{
		AutomaticMode:        s.AutomaticMode,
		ConfiguredHarness:    configuredHarness,
		ConfiguredAgentLabel: configuredAgentLabel,
		PromptImageHarnesses: agentruntime.SupportedPromptImageHarnesses(),
		GitHubReposReady:     reposReady,
		GitHubReposStale:     reposReady && !reposFresh,
		GitHubRepos:          repos,
	})
	if err != nil {
		s.logf("localruntime.ui status=warn event=marshal_index_config err=%q", err)
		return data
	}

	return bytes.Replace(
		data,
		[]byte(`window.__RUNTIME_UI_CONFIG__ = {"automaticMode":false,"configuredHarness":"","configuredAgentLabel":"","promptImageHarnesses":["codex"],"githubReposReady":false};`),
		[]byte("window.__RUNTIME_UI_CONFIG__ = "+string(cfg)+";"),
		1,
	)
}

func (s Server) handleState(w http.ResponseWriter, _ *http.Request) {
	if s.Broker == nil {
		http.Error(w, "monitor broker is unavailable", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, http.StatusOK, s.snapshot())
}

func (s Server) handleLibrary(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}

	if s.LoadLibraryTasks == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"tasks": []library.TaskSummary{},
		})
		return
	}

	tasks, err := s.LoadLibraryTasks()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("load library tasks: %v", err),
		})
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":    true,
		"tasks": tasks,
	})
}

func (s Server) handleStream(w http.ResponseWriter, r *http.Request) {
	s.serveStream(w, r, func() issueTaskProjector { return s.issueTaskProjector(nil) })
}

func (s Server) serveStream(w http.ResponseWriter, r *http.Request, load func() issueTaskProjector) {
	if s.Broker == nil {
		http.Error(w, "monitor broker is unavailable", http.StatusServiceUnavailable)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	updates, cancel := s.Broker.Subscribe()
	defer cancel()
	initialCatalogOnly := r.URL.Query().Get("catalog") == "initial"
	var previous *streamFrame
	writeFrame := func() bool {
		frame := s.stream.next(r.Context(), s, previous == nil, load)
		if frame == nil {
			return false
		}
		if frame == previous {
			return true
		}
		encode := frame.full
		if initialCatalogOnly && previous != nil {
			encode = frame.withoutCatalog
		}
		payload, err := encode()
		if err != nil {
			s.logf("localruntime.ui status=warn event=marshal_snapshot err=%q", err)
			return false
		}
		if _, err := w.Write(payload); err != nil {
			return false
		}
		flusher.Flush()
		previous = frame
		return true
	}
	if !writeFrame() {
		return
	}
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-updates:
			if !writeFrame() {
				return
			}
		case <-keepalive.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s Server) snapshot() Snapshot {
	return s.projectedSnapshot(snapshotOptions{events: true, logs: snapshotLogsFull, aggregates: true})
}

func (s Server) projectedSnapshot(opts snapshotOptions) Snapshot {
	if s.Broker == nil {
		return Snapshot{}
	}
	opts.issueTasks = s.issueTaskProjector(nil)
	return s.withTaskControls(s.Broker.snapshot(opts))
}

func (s Server) withTaskControls(snapshot Snapshot) Snapshot {
	snapshot.GitHubRate = s.GitHubCooldown.Status()
	if s.ActiveTasks != nil {
		snapshot.Stats.ActiveTasks = s.ActiveTasks()
	}
	if s.ResolveTaskControls == nil {
		return snapshot
	}

	for i := range snapshot.Tasks {
		task := &snapshot.Tasks[i]
		if isCompletedTaskStatus(task.Status) {
			continue
		}
		if controls := s.ResolveTaskControls(task.RequestID); controls != (TaskControls{}) {
			task.Controls = controls
		}
	}
	return snapshot
}

func (s Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s Server) handleReviewSettings(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	defaultState := ReviewSettingsState{MergeMethod: "squash", ReviewLevel: "off", DefaultLibraryEnabled: true, WorkflowEnabled: true}
	switch r.Method {
	case http.MethodGet:
		state := defaultState
		if s.ReviewSettingsStatus != nil {
			next, err := s.ReviewSettingsStatus(r.Context())
			if strings.TrimSpace(next.MergeMethod) == "" {
				next.MergeMethod = state.MergeMethod
			}
			if strings.TrimSpace(next.ReviewLevel) == "" {
				next.ReviewLevel = state.ReviewLevel
			}
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"ok":       false,
					"error":    fmt.Sprintf("load review settings: %v", err),
					"settings": next,
				})
				return
			}
			state = next
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":       true,
			"settings": normalizedIssueSettingsState(state),
		})
	case http.MethodPost:
		if s.ConfigureReviewSettings == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]any{
				"ok":       false,
				"error":    "review settings are unavailable",
				"settings": defaultState,
			})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxSettingsConfigureBodyBytes))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":       false,
				"error":    fmt.Sprintf("read request body: %v", err),
				"settings": ReviewSettingsState{MergeMethod: "squash", ReviewLevel: "off", DefaultLibraryEnabled: true, ChatEnabled: false, JSONEnabled: false},
			})
			return
		}
		var req ReviewSettingsRequest
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":       false,
				"error":    fmt.Sprintf("decode request body: %v", err),
				"settings": ReviewSettingsState{MergeMethod: "squash", ReviewLevel: "off", DefaultLibraryEnabled: true, ChatEnabled: false, JSONEnabled: false},
			})
			return
		}
		if err := req.normalizeIssueAutoStart(); err != nil {
			writeJSONError(w, http.StatusBadRequest, err)
			return
		}
		var previousRepositoryKeys map[string]struct{}
		if req.DisabledRepositories != nil && s.ReviewSettingsStatus != nil {
			if previous, err := s.ReviewSettingsStatus(r.Context()); err == nil {
				previousRepositoryKeys = disabledGitHubRepositoryKeys(previous.DisabledRepositories)
			}
		}
		state, err := s.ConfigureReviewSettings(r.Context(), req)
		if strings.TrimSpace(state.MergeMethod) == "" {
			state.MergeMethod = "squash"
		}
		if strings.TrimSpace(state.ReviewLevel) == "" {
			state.ReviewLevel = "off"
		}
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":       false,
				"error":    err.Error(),
				"settings": normalizedIssueSettingsState(state),
			})
			return
		}
		repositoriesChanged := req.DisabledRepositories != nil &&
			(previousRepositoryKeys == nil || !maps.Equal(previousRepositoryKeys, disabledGitHubRepositoryKeys(state.DisabledRepositories)))
		if repositoriesChanged && s.gitHubRepos != nil {
			s.gitHubRepos.expire()
			s.preloadGitHubRepos(context.WithoutCancel(r.Context()))
		}
		s.WakeIssueRecovery()
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":                   true,
			"settings":             normalizedIssueSettingsState(state),
			"repositories_changed": repositoriesChanged,
		})
	}
}

func (s Server) handleAgentAuthStatus(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	state, err := s.currentAgentAuthState(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("load agent auth state: %v", err),
			"auth":  state,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"auth": state,
	})
}

func (s Server) handleAgentAuthStart(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.StartAgentAuth == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": "agent device auth is unavailable",
			"auth":  defaultAgentAuthState(),
		})
		return
	}
	state, err := s.StartAgentAuth(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"auth":  state,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"auth": state,
	})
}

func (s Server) handleAgentReauthenticate(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.ReauthenticateAgent == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok": false, "error": "agent reauthentication is unavailable", "auth": defaultAgentAuthState(),
		})
		return
	}
	state, err := s.ReauthenticateAgent(r.Context())
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok": false, "error": err.Error(), "auth": state,
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "auth": state})
}

func (s Server) handleAgentAuthVerify(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.logf("localruntime.ui status=start endpoint=agent_auth_verify")
	if s.VerifyAgentAuth == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": "agent auth verification is unavailable",
			"auth":  defaultAgentAuthState(),
		})
		return
	}
	state, err := s.VerifyAgentAuth(r.Context())
	if err != nil {
		s.logf("localruntime.ui status=error endpoint=agent_auth_verify state=%s err=%q", strings.TrimSpace(state.State), err)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"auth":  state,
		})
		return
	}
	s.logf("localruntime.ui status=ok endpoint=agent_auth_verify state=%s ready=%t", strings.TrimSpace(state.State), state.Ready)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"auth": state,
	})
}

type agentAuthConfigureRequest struct {
	SessionAuth         string `json:"session_auth"`
	SessionAuthAlias    string `json:"sessionAuth"`
	GitHubToken         string `json:"github_token"`
	GitHubTokenAlias    string `json:"githubToken"`
	ClaudeAuthCode      string `json:"claude_auth_code"`
	ClaudeAuthCodeAlias string `json:"claudeAuthCode"`
	Value               string `json:"value"`
}

func (s Server) handleAgentAuthConfigure(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	s.logf("localruntime.ui status=start endpoint=agent_auth_configure")
	if s.ConfigureAgentAuth == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": "agent auth configure is unavailable",
			"auth":  defaultAgentAuthState(),
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxAgentAuthConfigureBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("read request body: %v", err),
			"auth":  defaultAgentAuthState(),
		})
		return
	}

	var req agentAuthConfigureRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("decode request body: %v", err),
			"auth":  defaultAgentAuthState(),
		})
		return
	}

	sessionAuth := stringsx.FirstNonEmpty(
		req.SessionAuth,
		req.SessionAuthAlias,
		req.GitHubToken,
		req.GitHubTokenAlias,
		req.ClaudeAuthCode,
		req.ClaudeAuthCodeAlias,
		req.Value,
	)
	if sessionAuth == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "configure value is required",
			"auth":  defaultAgentAuthState(),
		})
		return
	}

	state, err := s.ConfigureAgentAuth(r.Context(), sessionAuth)
	if err != nil {
		s.logf("localruntime.ui status=error endpoint=agent_auth_configure state=%s err=%q", strings.TrimSpace(state.State), err)
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
			"auth":  state,
		})
		return
	}
	s.invalidateGitHubRepos()
	s.logf("localruntime.ui status=ok endpoint=agent_auth_configure state=%s ready=%t", strings.TrimSpace(state.State), state.Ready)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"auth": state,
	})
}

func (s Server) currentAgentAuthState(ctx context.Context) (AgentAuthState, error) {
	if s.AgentAuthStatus == nil {
		return defaultAgentAuthState(), nil
	}
	state, err := s.AgentAuthStatus(ctx)
	if strings.TrimSpace(state.State) == "" {
		if state.Ready {
			state.State = "ready"
		} else {
			state.State = "needs_device_auth"
		}
	}
	return state, err
}

func (s Server) resolveGitHubProfileURL(ctx context.Context) (string, error) {
	if s.ResolveGitHubProfileURL != nil {
		return s.ResolveGitHubProfileURL(ctx)
	}
	return resolveAuthenticatedGitHubProfileURL(ctx, http.DefaultClient)
}

func githubTokenFromEnv() (string, error) {
	token := strings.TrimSpace(os.Getenv("GH_TOKEN"))
	if token == "" {
		token = strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
	}
	if token == "" {
		return "", fmt.Errorf("github token is not configured")
	}
	return token, nil
}

func newGitHubAPIRequest(ctx context.Context, method, endpoint string) (*http.Request, error) {
	token, err := githubTokenFromEnv()
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", "agent_00")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	return req, nil
}

func (s Server) resolveGitHubRepos(ctx context.Context) ([]GitHubRepo, error) {
	if s.gitHubRepos != nil {
		return s.gitHubRepos.resolve(ctx, func(loadCtx context.Context) ([]GitHubRepo, error) {
			return s.loadGitHubRepos(loadCtx)
		})
	}
	return s.loadGitHubRepos(ctx)
}

func (s Server) enabledGitHubRepos(ctx context.Context) ([]GitHubRepo, error) {
	repos, err := s.resolveGitHubRepos(ctx)
	if err != nil {
		return nil, err
	}
	return s.filterConfiguredGitHubRepos(ctx, repos), nil
}

func (s Server) filterConfiguredGitHubRepos(ctx context.Context, repos []GitHubRepo) []GitHubRepo {
	if s.ReviewSettingsStatus == nil {
		return repos
	}
	settings, err := s.ReviewSettingsStatus(ctx)
	if err != nil {
		return repos
	}
	return filterDisabledGitHubRepos(repos, settings.DisabledRepositories)
}

func (s Server) refreshGitHubRepos(ctx context.Context) ([]GitHubRepo, error) {
	if s.gitHubRepos == nil {
		return s.loadGitHubRepos(ctx)
	}
	generation := s.gitHubRepos.beginRefresh()
	repos, err := s.loadGitHubRepos(ctx)
	if err != nil {
		return nil, err
	}
	s.gitHubRepos.storeIfCurrent(generation, repos)
	return append([]GitHubRepo(nil), repos...), nil
}

func (s Server) invalidateGitHubRepos() {
	if s.gitHubRepos != nil {
		s.gitHubRepos.invalidate()
	}
}

func gitHubReposRefreshRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("refresh"))) {
	case "1", "true", "yes", "y":
		return true
	default:
		return false
	}
}

func gitHubReposIncludeDisabledRequested(r *http.Request) bool {
	if r == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(r.URL.Query().Get("include_disabled"))) {
	case "1", "true", "yes", "y":
		return true
	default:
		return false
	}
}

func (s Server) loadGitHubRepos(ctx context.Context) ([]GitHubRepo, error) {
	var (
		repos []GitHubRepo
		err   error
	)
	if s.ResolveGitHubRepos != nil {
		repos, err = s.ResolveGitHubRepos(ctx)
	} else if s.GitHubIssueRunner != nil {
		repos, err = s.issueGitHubRepos(ctx)
	} else {
		repos, err = resolveAuthenticatedGitHubRepos(ctx, http.DefaultClient)
	}
	if err != nil {
		return nil, err
	}
	repos = enrichGitHubRepos(repos)
	if s.Broker != nil {
		s.Broker.SetGitHubRepositories(repos)
	}
	return repos, nil
}

func (s Server) cachedGitHubRepos() (repos []GitHubRepo, loaded, fresh bool) {
	if s.gitHubRepos == nil {
		return nil, false, false
	}
	return s.gitHubRepos.snapshot()
}

func (s Server) preloadGitHubRepos(ctx context.Context) {
	if s.gitHubRepos == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		if _, err := s.resolveGitHubRepos(ctx); err != nil {
			s.logf("localruntime.ui status=warn event=preload_github_repos err=%q", err)
		}
	}()
}

func (c *gitHubRepoCache) snapshot() (repos []GitHubRepo, loaded, fresh bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]GitHubRepo(nil), c.repos...), c.loaded, c.freshLocked()
}

func (c *gitHubRepoCache) freshLocked() bool {
	return c.loaded && time.Since(c.refreshedAt) < gitHubRepoCacheTTL
}

func (c *gitHubRepoCache) resolve(ctx context.Context, load func(context.Context) ([]GitHubRepo, error)) ([]GitHubRepo, error) {
	c.mu.Lock()
	if c.freshLocked() {
		defer c.mu.Unlock()
		return append([]GitHubRepo(nil), c.repos...), nil
	}
	if c.loading {
		wait := c.wait
		c.mu.Unlock()
		select {
		case <-wait:
			return c.resolve(ctx, load)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	c.loading = true
	c.wait = make(chan struct{})
	wait := c.wait
	generation := c.generation
	c.mu.Unlock()

	repos, err := load(ctx)
	c.mu.Lock()
	defer c.mu.Unlock()
	c.loading = false
	close(wait)
	if err != nil {
		return nil, err
	}
	if generation == c.generation {
		c.repos = append([]GitHubRepo(nil), repos...)
		c.refreshedAt = time.Now()
		c.loaded = true
		return append([]GitHubRepo(nil), c.repos...), nil
	}
	return append([]GitHubRepo(nil), repos...), nil
}

func (c *gitHubRepoCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	c.loaded = false
	c.repos = nil
}

func (c *gitHubRepoCache) expire() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	c.refreshedAt = time.Time{}
}

func (c *gitHubRepoCache) beginRefresh() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	return c.generation
}

func (c *gitHubRepoCache) storeIfCurrent(generation uint64, repos []GitHubRepo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	c.repos = append([]GitHubRepo(nil), repos...)
	c.refreshedAt = time.Now()
	c.loaded = true
}

func resolveAuthenticatedGitHubProfileURL(ctx context.Context, client *http.Client) (string, error) {
	if _, err := githubTokenFromEnv(); err != nil {
		return "", err
	}
	if client == nil {
		client = http.DefaultClient
	}

	req, err := newGitHubAPIRequest(ctx, http.MethodGet, "https://api.github.com/user")
	if err != nil {
		return "", fmt.Errorf("build github profile request: %w", err)
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("load github profile: %w", err)
	}
	defer resp.Body.Close()

	var body struct {
		Login   string `json:"login"`
		HTMLURL string `json:"html_url"`
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("decode github profile: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		message := strings.TrimSpace(body.Message)
		if message == "" {
			message = fmt.Sprintf("github api status=%d", resp.StatusCode)
		}
		return "", fmt.Errorf("github profile lookup failed: %s", message)
	}
	if profileURL := strings.TrimSpace(body.HTMLURL); profileURL != "" {
		return profileURL, nil
	}
	if login := strings.TrimSpace(body.Login); login != "" {
		return "https://github.com/" + login, nil
	}
	return "", fmt.Errorf("github profile lookup failed: missing profile url")
}

func resolveAuthenticatedGitHubRepos(ctx context.Context, client *http.Client) ([]GitHubRepo, error) {
	if client == nil {
		client = http.DefaultClient
	}

	var repos []GitHubRepo
	nextURL := "https://api.github.com/user/repos?per_page=100&visibility=all&affiliation=owner,collaborator,organization_member&sort=pushed"
	for nextURL != "" {
		req, err := newGitHubAPIRequest(ctx, http.MethodGet, nextURL)
		if err != nil {
			return nil, fmt.Errorf("build github repositories request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, fmt.Errorf("load github repositories: %w", err)
		}

		bodyBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read github repositories response: %w", readErr)
		}
		if resp.StatusCode/100 != 2 {
			var errBody struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(bodyBytes, &errBody)
			message := strings.TrimSpace(errBody.Message)
			if message == "" {
				message = fmt.Sprintf("github api status=%d", resp.StatusCode)
			}
			return nil, fmt.Errorf("github repositories lookup failed: %s", message)
		}

		var body []struct {
			Name        string `json:"name"`
			FullName    string `json:"full_name"`
			Description string `json:"description"`
			HTMLURL     string `json:"html_url"`
			Owner       struct {
				Type      string `json:"type"`
				AvatarURL string `json:"avatar_url"`
			} `json:"owner"`
			DefaultBranch string `json:"default_branch"`
			Private       bool   `json:"private"`
			Language      string `json:"language"`
			UpdatedAt     string `json:"updated_at"`
			PushedAt      string `json:"pushed_at"`
		}
		decodeErr := json.Unmarshal(bodyBytes, &body)
		if decodeErr != nil && !errors.Is(decodeErr, io.EOF) {
			return nil, fmt.Errorf("decode github repositories: %w", decodeErr)
		}
		for _, repo := range body {
			ownerKind := repositoryOwnerKind(repo.Owner.Type)
			repos = append(repos, GitHubRepo{
				Name:           strings.TrimSpace(repo.Name),
				FullName:       strings.TrimSpace(repo.FullName),
				Description:    strings.TrimSpace(repo.Description),
				HTMLURL:        strings.TrimSpace(repo.HTMLURL),
				OwnerType:      strings.TrimSpace(repo.Owner.Type),
				OwnerKind:      string(ownerKind),
				OwnerAvatarURL: strings.TrimSpace(repo.Owner.AvatarURL),
				DefaultBranch:  strings.TrimSpace(repo.DefaultBranch),
				Private:        repo.Private,
				Public:         !repo.Private,
				Personal:       ownerKind == RepositoryOwnerPersonal,
				Organization:   ownerKind == RepositoryOwnerOrganization,
				Visibility:     repositoryVisibilityString(repo.Private),
				Language:       strings.TrimSpace(repo.Language),
				UpdatedAt:      strings.TrimSpace(repo.UpdatedAt),
				PushedAt:       strings.TrimSpace(repo.PushedAt),
			})
		}
		nextURL = nextGitHubPageURL(resp.Header.Get("Link"))
	}
	sortGitHubReposByActivity(repos)
	return repos, nil
}

func enrichGitHubRepos(repos []GitHubRepo) []GitHubRepo {
	out := append([]GitHubRepo(nil), repos...)
	for i := range out {
		ownerKind := repositoryOwnerKind(out[i].OwnerType)
		if out[i].OwnerKind == "" {
			out[i].OwnerKind = string(ownerKind)
		}
		if !out[i].Personal && !out[i].Organization {
			out[i].Personal = ownerKind == RepositoryOwnerPersonal
			out[i].Organization = ownerKind == RepositoryOwnerOrganization
		}
		out[i].OwnerAvatarURL = strings.TrimSpace(out[i].OwnerAvatarURL)
		out[i].Public = !out[i].Private
		if out[i].Visibility == "" {
			out[i].Visibility = repositoryVisibilityString(out[i].Private)
		}
	}
	return out
}

func repositoryVisibilityString(private bool) string {
	if private {
		return string(RepositoryVisibilityPrivate)
	}
	return string(RepositoryVisibilityPublic)
}

func sortGitHubReposByActivity(repos []GitHubRepo) {
	sort.SliceStable(repos, func(i, j int) bool {
		left := githubRepoActivityTime(repos[i])
		right := githubRepoActivityTime(repos[j])
		if !left.Equal(right) {
			return left.After(right)
		}
		return strings.ToLower(repos[i].FullName) < strings.ToLower(repos[j].FullName)
	})
}

func githubRepoActivityTime(repo GitHubRepo) time.Time {
	for _, value := range []string{repo.PushedAt, repo.UpdatedAt} {
		if ts, err := time.Parse(time.RFC3339, strings.TrimSpace(value)); err == nil {
			return ts
		}
	}
	return time.Time{}
}

func nextGitHubPageURL(linkHeader string) string {
	for _, part := range strings.Split(linkHeader, ",") {
		section := strings.TrimSpace(part)
		if !strings.Contains(section, `rel="next"`) {
			continue
		}
		start := strings.Index(section, "<")
		end := strings.Index(section, ">")
		if start >= 0 && end > start+1 {
			return strings.TrimSpace(section[start+1 : end])
		}
	}
	return ""
}

func (s Server) handleLocalPrompt(w http.ResponseWriter, r *http.Request) {
	s.handlePromptSubmit(w, r, s.SubmitLocalPrompt, "studio submit is unavailable", "prompt")
}

func (s Server) handleLibraryRun(w http.ResponseWriter, r *http.Request) {
	s.handlePromptSubmit(w, r, s.SubmitLocalPrompt, "library task submit is unavailable", "library")
}

func (s Server) handlePromptSubmit(
	w http.ResponseWriter,
	r *http.Request,
	submit func(context.Context, []byte) (string, error),
	unavailableMessage string,
	defaultSource string,
) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}

	if submit == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": unavailableMessage,
		})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, maxLocalPromptBodyBytes))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("read request body: %v", err),
		})
		return
	}

	source := taskSourceFromPromptSubmit(r, body, defaultSource)
	if source == "chat" && !s.requireChatEnabled(w, r) {
		return
	}
	if source == "json" && !s.requireJSONEnabled(w, r) {
		return
	}
	if source == "github_issues" && r.Header.Get("Prefer") == "respond-async" {
		s.handleBackgroundIssueStart(w, body, submit)
		return
	}
	status, result := s.submitPrompt(r.Context(), body, source, submit)
	writeJSON(w, status, result)
}

func (s Server) submitPrompt(ctx context.Context, body []byte, source string, submit func(context.Context, []byte) (string, error)) (int, map[string]any) {
	requestID, err := s.submitInputWorkflow(ctx, body, source, submit)
	if err != nil {
		var deferred *issueAdmissionDeferredError
		if errors.As(err, &deferred) && deferred.requestID != "" {
			s.Broker.notifyIssueTaskUpdate()
			return http.StatusAccepted, map[string]any{
				"ok":          true,
				"request_id":  deferred.requestID,
				"status":      "pending",
				"retry_at":    formatTimeOrEmpty(deferred.retryAt),
				"wait_reason": deferred.Error(),
			}
		}
		if errors.Is(err, errIssueRecoveryRequired) {
			return http.StatusConflict, map[string]any{"ok": false, "error": err.Error(), "recoveryRequired": true}
		}
		if duplicateRequestID, duplicateState, ok := duplicateSubmissionDetails(err); ok {
			return http.StatusConflict, map[string]any{
				"ok":         false,
				"error":      err.Error(),
				"duplicate":  true,
				"request_id": duplicateRequestID,
				"state":      duplicateState,
			}
		}
		if s.Broker != nil {
			s.Broker.RecordRejectedPromptSubmissionWithSource(body, "invalid", err, source)
		}
		return http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
		}
	}
	if s.Broker != nil {
		s.Broker.RecordTaskSource(requestID, source)
	}

	return http.StatusAccepted, map[string]any{
		"ok":         true,
		"request_id": requestID,
	}
}

func taskSourceFromPromptSubmit(r *http.Request, body []byte, fallback string) string {
	source := ""
	if r != nil {
		source = r.Header.Get(taskSourceHeader)
	}
	return stringsx.FirstNonEmpty(normalizeTaskSource(source), sourceFromRunConfigJSON(body), normalizeTaskSource(fallback))
}

func (s Server) handleTaskAction(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/tasks/")
	if path == r.URL.Path || path == "" {
		http.NotFound(w, r)
		return
	}
	action := ""
	switch {
	case strings.HasSuffix(path, "/timing"):
		action = "timing"
	case strings.HasSuffix(path, "/asset-preview"):
		action = "asset-preview"
	case strings.HasSuffix(path, "/rerun"):
		action = "rerun"
	case strings.HasSuffix(path, "/delete"):
		action = "delete"
	case strings.HasSuffix(path, "/close"):
		action = "close"
	case strings.HasSuffix(path, "/pause"):
		action = "pause"
	case strings.HasSuffix(path, "/run"):
		action = "run"
	case strings.HasSuffix(path, "/stop"):
		action = "stop"
	default:
		http.NotFound(w, r)
		return
	}

	requestID := strings.TrimSuffix(path, "/"+action)
	requestID = strings.TrimSuffix(requestID, "/")
	decoded, err := url.PathUnescape(requestID)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "invalid request id",
		})
		return
	}
	decoded = strings.TrimSpace(decoded)
	if decoded == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": "request id is required",
		})
		return
	}

	switch action {
	case "timing":
		s.handleTaskTiming(w, r, decoded)
	case "asset-preview":
		s.handleTaskAssetPreview(w, r, decoded)
	case "rerun":
		s.handleTaskRerun(w, r, decoded)
	case "delete":
		s.handleTaskDelete(w, r, decoded)
	case "close":
		s.handleTaskClose(w, r, decoded)
	case "pause":
		s.handleTaskControl(w, r, decoded, "pause", "paused", s.PauseTask)
	case "run":
		runHandler := s.RunTask
		force := parseTruthyQueryParam(r.URL.Query().Get("force"))
		if force && s.ForceRunTask != nil {
			runHandler = s.ForceRunTask
		}
		s.handleTaskControlWithMeta(
			w,
			r,
			decoded,
			"run",
			"running",
			runHandler,
			map[string]any{
				"forced": force,
			},
		)
	case "stop":
		stopHandler := s.StopTask
		if s.IssueClaims != nil && s.IssueRecovery != nil {
			stopHandler = s.stopTask
		}
		s.handleTaskControl(w, r, decoded, "stop", "stopped", stopHandler)
	default:
		http.NotFound(w, r)
	}
}

func (s Server) handleTaskTiming(w http.ResponseWriter, r *http.Request, requestID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if s.LoadTaskTiming == nil {
		http.NotFound(w, r)
		return
	}
	spans, err := s.LoadTaskTiming(r.Context(), requestID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "task timing is unavailable"})
		return
	}
	if spans == nil {
		spans = []tasktiming.Span{}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, spans)
}

func (s Server) handleTaskControl(
	w http.ResponseWriter,
	r *http.Request,
	requestID string,
	action string,
	status string,
	handler func(context.Context, string) error,
) {
	s.handleTaskControlWithMeta(w, r, requestID, action, status, handler, nil)
}

func (s Server) handleTaskControlWithMeta(
	w http.ResponseWriter,
	r *http.Request,
	requestID string,
	action string,
	status string,
	handler func(context.Context, string) error,
	meta map[string]any,
) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if handler == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": fmt.Sprintf("task %s is unavailable", action),
		})
		return
	}
	if err := handler(r.Context(), requestID); err != nil {
		switch {
		case errors.Is(err, ErrTaskNotFound):
			statusCode, errText := s.taskControlUnavailableResponse(requestID, action)
			if statusCode != 0 {
				writeJSON(w, statusCode, map[string]any{
					"ok":    false,
					"error": errText,
				})
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]any{
				"ok":    false,
				"error": "task not found",
			})
		default:
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":    false,
				"error": err.Error(),
			})
		}
		return
	}
	response := map[string]any{
		"ok":         true,
		"request_id": requestID,
		"action":     action,
		"status":     status,
	}
	for key, value := range meta {
		response[key] = value
	}
	writeJSON(w, http.StatusOK, response)
}

func (s Server) taskControlUnavailableResponse(requestID string, action string) (int, string) {
	if s.Broker == nil {
		return 0, ""
	}

	task, ok := s.Broker.Task(requestID)
	if !ok {
		return 0, ""
	}

	switch normalizeTaskTerminalStatus(task.Status) {
	case "completed", "no_changes", "duplicate":
		return http.StatusConflict, "task is already completed"
	case "stopped":
		return http.StatusConflict, "task is already stopped"
	case "error", "invalid":
		return http.StatusConflict, "task is already finished"
	}

	action = strings.TrimSpace(action)
	if action == "" {
		action = "control"
	}
	return http.StatusConflict, fmt.Sprintf("task %s is unavailable for this task", action)
}

func (s Server) handleTaskRerun(w http.ResponseWriter, r *http.Request, requestID string) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.Broker == nil {
		http.Error(w, "monitor broker is unavailable", http.StatusServiceUnavailable)
		return
	}
	if s.SubmitLocalPrompt == nil && s.SubmitTaskRerun == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok":    false,
			"error": "task rerun is unavailable",
		})
		return
	}

	runConfigJSON, ok := s.Broker.TaskRunConfig(requestID)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"ok":    false,
			"error": "run config for task is unavailable",
		})
		return
	}

	force := parseTruthyQueryParam(r.URL.Query().Get("force"))

	submit := func(ctx context.Context, body []byte) (string, error) {
		return s.SubmitLocalPrompt(ctx, body)
	}
	if s.SubmitTaskRerun != nil {
		submit = func(ctx context.Context, body []byte) (string, error) {
			return s.SubmitTaskRerun(ctx, requestID, body, force)
		}
	}

	sourceTask, sourceTaskFound := s.Broker.Task(requestID)
	newRequestID, err := s.submitWithIssueClaim(r.Context(), runConfigJSON, submit)
	if err != nil {
		if errors.Is(err, errIssueRecoveryRequired) {
			writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": err.Error(), "recoveryRequired": true})
			return
		}
		if duplicateRequestID, duplicateState, ok := duplicateSubmissionDetails(err); ok {
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":           false,
				"error":        err.Error(),
				"duplicate":    true,
				"request_id":   duplicateRequestID,
				"state":        duplicateState,
				"duplicate_of": requestID,
			})
			return
		}
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"ok":    false,
			"error": err.Error(),
		})
		return
	}

	if newRequestID != requestID {
		s.Broker.RecordTaskRerunAttempt(requestID, newRequestID)
	}
	if sourceTaskFound {
		s.Broker.RecordTaskSource(newRequestID, sourceTask.Source)
	}
	if sourceTaskFound && newRequestID != requestID && isCompletedTaskStatus(sourceTask.Status) {
		if err := s.Broker.CloseTask(requestID); err != nil {
			s.logf("localruntime.ui status=warn event=task_rerun_close_source request_id=%s rerun_request_id=%s err=%q", requestID, newRequestID, err)
		}
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"ok":         true,
		"forced":     force,
		"request_id": newRequestID,
		"rerun_of":   requestID,
	})
}

func (s Server) handleTaskClose(w http.ResponseWriter, r *http.Request, requestID string) {
	s.handleTaskRemoval(w, r, requestID, false)
}

func (s Server) handleTaskDelete(w http.ResponseWriter, r *http.Request, requestID string) {
	s.handleTaskRemoval(w, r, requestID, true)
}

func (s Server) handleTaskRemoval(w http.ResponseWriter, r *http.Request, requestID string, forget bool) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.Broker == nil {
		http.Error(w, "monitor broker is unavailable", http.StatusServiceUnavailable)
		return
	}

	remove := s.Broker.CloseTask
	cleanupTarget := true
	if forget {
		remove = s.Broker.ForgetTask
		if r.Body != nil && r.Body != http.NoBody {
			type deletionScope struct {
				AttemptGenerations map[string]string `json:"attempt_generations"`
				AttemptIDs         []string          `json:"attempt_ids"` // Legacy queues carry no generation.
			}
			scope, err := decodeStrictJSON[deletionScope](w, r, maxSettingsConfigureBodyBytes, "invalid task deletion scope", "expected one task deletion scope")
			if err != nil {
				writeJSONError(w, http.StatusBadRequest, err)
				return
			}
			generations := scope.AttemptGenerations
			if generations == nil {
				generations = map[string]string{}
			}
			remove = func(id string) error {
				var err error
				cleanupTarget, err = s.Broker.forgetTask(id, generations)
				if errors.Is(err, ErrTaskNotFound) {
					cleanupTarget, err = s.forgetRestoredIssueTask(id, generations)
				}
				return err
			}
		}
	}
	if err := remove(requestID); err != nil {
		switch {
		case errors.Is(err, ErrTaskNotFound):
			writeJSON(w, http.StatusNotFound, map[string]any{
				"ok":    false,
				"error": "task not found",
			})
		case errors.Is(err, ErrTaskNotCompleted):
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":    false,
				"error": "task is not completed",
			})
		default:
			writeJSON(w, http.StatusInternalServerError, map[string]any{
				"ok":    false,
				"error": err.Error(),
			})
		}
		return
	}

	if cleanupTarget && s.CloseTask != nil {
		if err := s.CloseTask(r.Context(), requestID); err != nil {
			s.logf("localruntime.ui status=warn event=task_close_cleanup request_id=%s err=%q", requestID, err)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"request_id": requestID,
		"closed":     true,
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "encode response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func writeJSONError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, map[string]any{"ok": false, "error": err.Error()})
}

// requireMethod writes a 405 response with an Allow header listing allowed
// and returns false when r.Method is not among them.
func requireMethod(w http.ResponseWriter, r *http.Request, allowed ...string) bool {
	for _, m := range allowed {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(allowed, ", "))
	http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	return false
}

// decodeStrictJSON decodes exactly one JSON object of type T from the
// request body, rejecting unknown fields and trailing data.
func decodeStrictJSON[T any](w http.ResponseWriter, r *http.Request, limit int64, invalidMsg, trailingMsg string) (T, error) {
	var v T
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&v); err != nil {
		return v, fmt.Errorf("%s: %w", invalidMsg, err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return v, errors.New(trailingMsg)
	}
	return v, nil
}

func compactStreamTaskLogs(logs []TaskLog) []TaskLog {
	if len(logs) <= maxStreamTaskLogs {
		return logs
	}
	tailStart := len(logs) - maxStreamTaskLogs
	compacted := make([]TaskLog, 0, maxStreamTaskLogs)
	seenSignals := map[string]struct{}{}
	for _, log := range logs[:tailStart] {
		key, ok := taskProgressSignalLogKey(log.Text)
		if !ok {
			continue
		}
		if key == "" {
			compacted = append(compacted, log)
			continue
		}
		if _, seen := seenSignals[key]; seen {
			continue
		}
		seenSignals[key] = struct{}{}
		compacted = append(compacted, log)
	}
	return append(compacted, logs[tailStart:]...)
}

func taskProgressSignalLogKey(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if text == "" || !strings.Contains(text, "stage=") {
		return "", false
	}
	fields := parseKVFields(text)
	stage := strings.TrimSpace(fields["stage"])
	if stage == "" {
		return "", false
	}
	// Repair attempts can repeat across review passes. Keep their order and context.
	if isTaskAgentRepairProgressStart(fields) {
		return "", true
	}
	key := []string{
		stage,
		fields["repo_dir"],
		strings.TrimSpace(fields["action"]),
		strings.TrimSpace(fields["strategy"]),
		strings.TrimSpace(fields["remote"]),
		strings.TrimSpace(fields["reason"]),
	}
	if isTaskReviewProgressStart(fields) {
		key = append(key, fields["pass"])
	}
	return strings.Join(key, "\x00"), true
}

func isTaskReviewProgressStart(fields map[string]string) bool {
	switch fields["stage"] {
	case "review", "review_fix", "review_checks":
		pass, ok := parseIntField(fields["pass"])
		return fields["status"] == "start" && ok && pass > 0
	default:
		return false
	}
}

func isTaskAgentRepairProgressStart(fields map[string]string) bool {
	switch fields["stage"] {
	case "agent", "claude", "codex":
		switch fields["mode"] {
		case "remediation", "base_sync_conflict", "remote_branch_sync_conflict":
			return fields["status"] == "start" && fields["repo_dir"] != ""
		}
	}
	return false
}

func withCacheControl(next http.Handler, cacheControl string) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	cacheControl = strings.TrimSpace(cacheControl)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if cacheControl != "" && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			w.Header().Set("Cache-Control", cacheControl)
		}
		next.ServeHTTP(w, r)
	})
}

func withGzip(next http.Handler) http.Handler {
	if next == nil {
		return http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /static/ assets carry their own cached gzip encoding.
		if !requestWantsGzip(r) || !isCompressiblePath(r.URL.Path) || strings.HasPrefix(r.URL.Path, "/api/stream") || strings.HasPrefix(r.URL.Path, "/static/") {
			next.ServeHTTP(w, r)
			return
		}
		gz := &gzipResponseWriter{ResponseWriter: w}
		defer func() {
			if gz.writer != nil {
				_ = gz.writer.Close()
			}
		}()
		next.ServeHTTP(gz, r)
	})
}

func requestWantsGzip(r *http.Request) bool {
	if r == nil {
		return false
	}
	return strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
}

func isCompressiblePath(path string) bool {
	path = strings.ToLower(strings.TrimSpace(path))
	if path == "" {
		return false
	}
	if path == "/" || strings.HasPrefix(path, "/api/") {
		return true
	}
	return strings.HasSuffix(path, ".css") ||
		strings.HasSuffix(path, ".js") ||
		strings.HasSuffix(path, ".html") ||
		strings.HasSuffix(path, ".svg") ||
		strings.HasSuffix(path, ".json")
}

type gzipResponseWriter struct {
	http.ResponseWriter
	writer      *gzip.Writer
	wroteHeader bool
}

func (w *gzipResponseWriter) WriteHeader(statusCode int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	headers := w.ResponseWriter.Header()
	// Ranges describe byte offsets in the uncompressed video stream.
	if strings.HasPrefix(headers.Get("Content-Type"), "video/") || headers.Get("Content-Range") != "" {
		w.ResponseWriter.WriteHeader(statusCode)
		return
	}
	if w.writer == nil {
		w.writer = gzip.NewWriter(w.ResponseWriter)
	}
	if strings.TrimSpace(headers.Get("Content-Encoding")) == "" {
		headers.Set("Content-Encoding", "gzip")
	}
	addVaryHeader(headers, "Accept-Encoding")
	headers.Del("Content-Length")
	w.ResponseWriter.WriteHeader(statusCode)
}

func (w *gzipResponseWriter) Write(payload []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.writer == nil {
		return w.ResponseWriter.Write(payload)
	}
	return w.writer.Write(payload)
}

func (w *gzipResponseWriter) Flush() {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if w.writer != nil {
		_ = w.writer.Flush()
	}
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func addVaryHeader(header http.Header, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	existing := header.Values("Vary")
	for _, current := range existing {
		for _, token := range strings.Split(current, ",") {
			if strings.EqualFold(strings.TrimSpace(token), value) {
				return
			}
		}
	}
	header.Add("Vary", value)
}

func (s Server) logf(format string, args ...any) {
	if s.Logf == nil {
		return
	}
	s.Logf(format, args...)
}

type duplicateSubmission interface {
	error
	DuplicateRequestID() string
	DuplicateState() string
}

func duplicateSubmissionDetails(err error) (requestID string, state string, ok bool) {
	if err == nil {
		return "", "", false
	}
	var duplicateErr duplicateSubmission
	if !errors.As(err, &duplicateErr) {
		return "", "", false
	}
	return strings.TrimSpace(duplicateErr.DuplicateRequestID()), strings.TrimSpace(duplicateErr.DuplicateState()), true
}

func parseTruthyQueryParam(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "t", "true", "y", "yes", "on":
		return true
	default:
		return false
	}
}
