package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/library"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func workflowRepositoryGate(path string, c config.Config) error {
	settings, err := localruntime.LoadRuntimeConfigUISettings(path)
	if err != nil {
		return err
	}
	for _, repo := range c.RepoList() {
		for _, disabled := range settings.DisabledRepositories {
			if workflow.CanonicalRepository(repo) == workflow.CanonicalRepository(disabled) {
				return fmt.Errorf("repository is disabled in Settings")
			}
		}
	}
	return nil
}

type workflowLibraryResolver func(string, string, string, string) (config.Config, error)

func workflowRunConfig(r workflow.Run) (config.Config, error) {
	return workflowRunConfigWithLibrary(r, func(name, repo, branch, context string) (config.Config, error) {
		catalog, err := library.LoadCustomizedCatalog(library.DefaultDir)
		if err != nil {
			return config.Config{}, err
		}
		return catalog.ExpandRunConfigWithContext(name, repo, branch, context)
	})
}
func workflowRunConfigWithLibrary(r workflow.Run, resolve workflowLibraryResolver) (config.Config, error) {
	w, i := r.Workflow, r.Item
	repo := "https://github.com/" + w.Repository + ".git"
	branch := w.Task.BaseBranch
	if i.Kind == "pr" {
		branch = i.HeadBranch
	}
	c := config.Config{RepoURL: repo, Prompt: w.Task.Instructions, BaseBranch: branch}
	if w.Task.LibraryTaskName != "" {
		var err error
		c, err = resolve(w.Task.LibraryTaskName, repo, branch, w.Task.Instructions)
		if err != nil {
			return config.Config{}, fmt.Errorf("resolve workflow library prompt: %w", err)
		}
	}
	resolvedPrompt := c.Prompt
	if i.Kind == "issue" || i.Kind == "pr" {
		c.Prompt += "\n\nGitHub item: " + i.URL + "\nTitle: " + i.Title + "\n\n" + i.Body
	}
	if i.Kind == "action" {
		c.Prompt += fmt.Sprintf("\n\nFailed GitHub Actions run: %s\nWorkflow: %s\nRun ID: %d\nAttempt: %d\nHead branch: %s\nHead commit: %s",
			i.URL, strings.TrimSpace(w.Trigger.Value), i.ActionRunID, i.ActionRunAttempt, i.HeadBranch, i.HeadSHA)
	}
	assign := w.Task.AssignCreator
	c.AssignCreator = &assign
	c.Complexity = w.Task.Complexity
	c.Draft = w.Task.Draft
	if w.Task.TargetSubdir != "" {
		c.TargetSubdir = w.Task.TargetSubdir
	}
	if w.Task.Reviewers != nil {
		c.Reviewers = append([]string(nil), (*w.Task.Reviewers)...)
	}
	policy := r.ReviewPolicy()
	c.Workflow = &config.WorkflowRunConfig{
		Instructions: resolvedPrompt, ID: w.ID, EventID: r.ID, Name: w.Name,
		DefaultApplied: r.Execution != nil, ReviewCycles: policy.ReviewCycles, ReviewAgent: policy.ReviewAgent,
		PRAssignee: w.Task.PRAssignee, PRLabels: w.Task.PRLabels, PolicyHash: w.ExecutionPolicyHash(),
	}
	if i.Kind == "issue" {
		c.PRTitle = i.Title
		c.GitHubIssue = &config.GitHubIssueConfig{Repository: w.Repository, Number: i.Number, Title: i.Title, Priority: config.GitHubIssuePriority(i.Labels), URL: i.URL, LinkMode: w.Task.IssueLinkMode}
	} else if i.Kind == "pr" && w.Task.Kind == "review" {
		c.Review = &config.ReviewConfig{PRNumber: i.Number, PRURL: i.URL, HeadBranch: i.HeadBranch, Trigger: "manual", Writeback: "comment"}
	} else if i.Kind == "pr" {
		c.Workflow.RepairPRURL = i.URL
		c.RequiresNonDefaultBranch = true
		if c.LibraryTaskName == "" {
			c.LibraryTaskName = "resolve-pr-comments"
		}
		c.Prompt += "\n\nRead current checks and review feedback. Repair this existing pull request on its head branch; do not open another pull request."
	}
	c.ApplyDefaults()
	return c, c.Validate()
}

// Stored workflow configurations already contain their resolved prompt. Parsing
// them as library selections would reject or re-expand that captured prompt.
func parseResolvedWorkflowConfig(body []byte) (config.Config, error) {
	var c config.Config
	if err := json.Unmarshal(body, &c); err != nil {
		return c, err
	}
	c.ApplyDefaults()
	return c, c.Validate()
}
func configureWorkflows(ctx context.Context, cfg localruntime.InitConfig, runner execx.Runner, server *web.Server, broker *web.Broker, enqueue func(context.Context, config.Config, string, bool) (string, error), logf func(string, ...any)) error {
	root := filepath.Dir(cfg.RuntimeConfigPath)
	store := &workflow.Store{Path: localruntime.WorkflowStorePath(cfg.RuntimeConfigPath)}
	// Workflow creation is explicit. Upgrading must never derive definitions
	// from legacy automation settings or library schedules.
	if err := store.Initialize(workflow.Document{
		Version:   workflow.Version,
		Workflows: []workflow.Definition{},
		Migration: workflow.DefaultEnabledMigration,
	}); err != nil {
		return err
	}
	gh := workflow.GitHub{Runner: runner, Cooldown: server.GitHubCooldown, Logf: logf}
	reviewer := app.New(runner)
	reviewer.GitHubCooldown = server.GitHubCooldown
	engine := &workflow.Engine{Drain: server.Drain, Store: store, StatePath: filepath.Join(root, "workflow-state.json"), Fetch: gh.Fetch, InspectPR: gh.Inspect, InspectPRState: gh.InspectState, FinishReview: reviewer.ResumeReviewGate, Merge: gh.Merge, Logf: logf}
	engine.MergeCooldown = gh.Cooldown
	engine.RecordMerge = server.RecordWorkflowMerge
	engine.RecordIssueMerge = server.RecordIssueMerge
	engine.InputReviewRefresh = func(run workflow.Run) error {
		return restoreInputDraftTask(broker, run, run.Reason)
	}
	engine.CheckReviewBase = gh.CheckReviewBase
	engine.WakeIssueRecovery = server.WakeIssueRecovery
	engine.RecordReviewOutcome = func(requestID string, outcome workflow.Outcome) error {
		return workflow.SaveReviewOutcome(root, requestID, outcome)
	}
	engine.Enabled = func() bool {
		s, err := localruntime.LoadRuntimeConfigUISettings(cfg.RuntimeConfigPath)
		return err == nil && s.WorkflowEnabled
	}
	engine.Allowed = func(repo string) bool {
		return workflowRepositoryGate(cfg.RuntimeConfigPath, config.Config{RepoURL: repo}) == nil
	}
	engine.InputMissing = func(id string) bool {
		if _, ok := broker.Task(id); ok {
			return false
		}
		_, err := workflow.LoadReviewOutcome(root, id)
		return errors.Is(err, os.ErrNotExist)
	}
	engine.InputQueued = func(r workflow.Run) {
		id := r.InputRequestID()
		if _, exists := broker.Task(id); exists {
			return
		}
		c := r.InputConfig(*r.Input)
		// The task is visible while waiting, but only a worker submission
		// records the event binding used by restart reconciliation.
		c.Workflow.EventID = ""
		if data, ok := marshalRunConfigJSON(c); ok {
			broker.RecordTaskRunConfigWithSource(id, data, strings.TrimPrefix(r.Workflow.Trigger.Event, "app."))
		}
	}
	engine.Submit = func(ctx context.Context, r workflow.Run) (string, error) {
		if !engine.Enabled() || !engine.Allowed(r.Workflow.Repository) {
			return "", fmt.Errorf("workflow execution disabled")
		}
		if r.Input != nil {
			data, err := json.Marshal(r.InputConfig(*r.Input))
			if err != nil {
				return "", err
			}
			input := workflowInputSubmission{requestID: cmp.Or(r.RequestID, r.InputRequestID()), source: strings.TrimPrefix(r.Workflow.Trigger.Event, "app.")}
			return server.SubmitLocalPrompt(context.WithValue(ctx, workflowInputSubmission{}, input), data)
		}
		c, err := workflowRunConfigWithLibrary(r, func(name, repo, branch, promptContext string) (config.Config, error) {
			var catalog library.Catalog
			var err error
			settings, err := localruntime.LoadRuntimeConfigUISettings(cfg.RuntimeConfigPath)
			if err != nil {
				return config.Config{}, err
			}
			if settings.DefaultLibraryEnabled {
				catalog, err = library.LoadCustomizedCatalog(library.DefaultDir)
			} else {
				catalog, err = library.LoadCustomLibraryCatalog()
			}
			if err != nil {
				return config.Config{}, err
			}
			return catalog.ExpandRunConfigWithContext(name, repo, branch, promptContext)
		})
		if err != nil {
			return "", err
		}
		return server.SubmitWorkflowRun(ctx, c, func(submitCtx context.Context, body []byte) (string, error) {
			parsed, err := parseResolvedWorkflowConfig(body)
			if err != nil {
				return "", err
			}
			id, err := enqueue(submitCtx, parsed, "workflow", false)
			if err == nil && parsed.LibraryTaskName != "" {
				if usageErr := localruntime.IncrementRuntimeConfigLibraryTaskUsage(cfg.RuntimeConfigPath, cfg, parsed.LibraryTaskName); usageErr != nil {
					logf("workflow library usage status=warn err=%q", usageErr)
				}
			}
			return id, err
		})
	}
	engine.Active = func(w workflow.Definition) bool {
		for _, t := range broker.TaskList() {
			if workflow.IsQueuedInputRequest(t.RequestID) {
				data, _ := broker.TaskRunConfig(t.RequestID)
				var cfg config.Config
				if json.Unmarshal(data, &cfg) == nil && cfg.Workflow != nil && cfg.Workflow.EventID == "" {
					continue
				}
			}
			switch t.Status {
			case "completed", "no_changes", "merged", "error", "invalid", "stopped", "duplicate":
				continue
			}
			repos := append([]string{t.Repo}, t.Repos...)
			for _, repo := range repos {
				if workflow.CanonicalRepository(repo) == workflow.CanonicalRepository(w.Repository) {
					return true
				}
			}
		}
		return false
	}
	engine.Status = func(id string) workflow.Outcome {
		// The review outcome survives workspace cleanup and a daemon restart
		// between task completion and the workflow journal update.
		archived, archiveErr := workflow.LoadReviewOutcome(root, id)
		for _, t := range broker.TaskList() {
			if t.RequestID != id {
				continue
			}
			useArchive := archiveErr == nil &&
				(archived.TimingAttempt == "" || t.TimingAttempt == "" || archived.TimingAttempt == t.TimingAttempt)
			completedAt, _ := time.Parse(time.RFC3339Nano, t.UpdatedAt)
			if archived.CompletedAt.IsZero() {
				archived.CompletedAt = completedAt
			}
			switch t.Status {
			case "completed", "no_changes", "merged":
				if useArchive {
					return archived
				}
				return workflow.Outcome{Status: "succeeded", PRURL: t.PRURL, NoChanges: t.Status == "no_changes", CompletedAt: completedAt, TimingAttempt: t.TimingAttempt}
			case "error", "invalid", "stopped", "duplicate":
				if useArchive {
					if archived.Status == workflow.OutcomeReviewPending || archived.FailedNoOp() {
						return archived
					}
					archived.Status, archived.Reason = "failed", t.Error
					if archived.PRURL == "" {
						archived.PRURL = t.PRURL
					}
					return archived
				}
				return workflow.Outcome{Status: "failed", PRURL: t.PRURL, Reason: t.Error, NoChanges: t.Status == "error" && t.NoChanges, ExitCode: t.ExitCode, CompletedAt: completedAt, TimingAttempt: t.TimingAttempt}
			}
			return workflow.Outcome{Status: "running"}
		}
		// Startup restores a broker task for a no-op archive only when its
		// attempt matches the workflow. A retry can reuse the same request ID.
		if archiveErr == nil && !archived.FailedNoOp() {
			return archived
		}
		if archiveErr == nil || errors.Is(archiveErr, os.ErrNotExist) {
			return workflow.Outcome{Status: "failed", Reason: "Workflow worker interrupted by service restart"}
		}
		return workflow.Outcome{Status: "running", Reason: "Task history unavailable"}
	}
	engine.Reconcile = func(event string) (string, error) {
		for _, t := range broker.TaskList() {
			data, ok := broker.TaskRunConfig(t.RequestID)
			if !ok {
				continue
			}
			var c config.Config
			if json.Unmarshal(data, &c) == nil && c.Workflow != nil && c.Workflow.EventID == event {
				return t.RequestID, nil
			}
		}
		return server.ReconcileWorkflowIssue(event)
	}
	server.Workflows = engine
	_ = ctx // The caller starts polling after server callbacks are configured.
	return nil
}

func restoreFailedInputTasks(engine *workflow.Engine, broker *web.Broker) error {
	runs, err := engine.Runs()
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Outcome == nil && run.Item.Kind == "app" && run.Input != nil && !run.InputForgotten &&
			run.RequestID != "" && run.LinkedPRURL() == "" && (run.Status == "dispatching" || run.Status == "running") {
			// A restart can precede the scan that recovers a failed journal write.
			archived, err := workflow.LoadReviewOutcome(filepath.Dir(engine.StatePath), run.RequestID)
			if err == nil && archived.FailedNoOp() &&
				(run.InputAttempt == "" || run.InputAttempt == archived.TimingAttempt) {
				run.Outcome = &archived
			}
		}
		if run.FailedInputNoOp() {
			data, err := json.Marshal(run.InputConfig(*run.Input))
			if err != nil {
				return err
			}
			broker.RecordTaskRunConfigWithSource(run.RequestID, data, strings.TrimPrefix(run.Workflow.Trigger.Event, "app."))
			broker.IngestLog(fmt.Sprintf("task status=error request_id=%s exit_code=%d no_changes=true err=%q", run.RequestID, run.Outcome.ExitCode, run.Outcome.Reason))
			continue
		}
		if _, ok := run.DraftInputConfig(); !ok {
			continue
		}
		reason := run.Reason
		switch {
		case run.Outcome != nil && run.Outcome.Status == "failed":
			reason = run.Outcome.Reason
		case run.Status == "failed":
		case run.Outcome == nil && (run.Status == "dispatching" || run.Status == "running"):
			archived, err := workflow.LoadReviewOutcome(filepath.Dir(engine.StatePath), run.RequestID)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("load app draft review outcome: %w", err)
			}
			if err == nil && archived.PRURL == run.LinkedPRURL() &&
				(run.InputAttempt == "" || run.InputAttempt == archived.TimingAttempt) {
				if archived.Status == "failed" {
					archived.Reason = "Workflow worker failed before recording its outcome"
				}
				if err := engine.Complete(run.ID, archived); err != nil {
					return err
				}
				if archived.Status != "failed" {
					continue
				}
				reason = archived.Reason
				break
			}
			reason = "Workflow worker interrupted by service restart"
			if err := engine.Complete(run.ID, workflow.Outcome{Status: "failed", PRURL: run.LinkedPRURL(), Reason: reason, TimingAttempt: run.InputAttempt}); err != nil {
				return err
			}
		default:
			continue
		}
		if err := restoreInputDraftTask(broker, run, reason); err != nil {
			return err
		}
	}
	return nil
}

func restoreInputDraftTask(broker *web.Broker, run workflow.Run, reason string) error {
	c, ok := run.DraftInputConfig()
	if !ok {
		return nil
	}
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	broker.RecordTaskRunConfigWithSource(run.RequestID, data, strings.TrimPrefix(run.Workflow.Trigger.Event, "app."))
	broker.IngestLog(fmt.Sprintf("task status=error request_id=%s pr_url=%s err=%q", run.RequestID, c.Workflow.ResumePRURL, reason))
	return nil
}

func isAppWorkflowInput(c config.Config) bool {
	return c.Workflow != nil && c.Workflow.DefaultApplied && !c.Workflow.IsDefaultExecution() &&
		c.GitHubIssue == nil && c.Review == nil && c.Workflow.RepairPRURL == ""
}

type workflowInputSubmission struct {
	requestID string
	source    string
}

func archiveTaskReviewOutcome(root, requestID string, reviewOnly bool, outcome workflow.Outcome) error {
	if outcome.ReviewReceipt != nil || outcome.ReviewInterrupted || outcome.ReviewRequired ||
		outcome.PendingReviewGate != nil || outcome.Status == workflow.OutcomeReviewPending ||
		outcome.FailedNoOp() || (reviewOnly && outcome.Status == "failed") {
		return workflow.SaveReviewOutcome(root, requestID, outcome)
	}
	return nil
}

func retainMergedReviewLogs(root, requestID string) (bool, error) {
	outcome, err := workflow.LoadReviewOutcome(root, requestID)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("load review evidence before task cleanup: %w", err)
	}
	return outcome.Status == "failed" || outcome.Status == workflow.OutcomeReviewPending ||
		outcome.ReviewInterrupted || outcome.PendingReviewGate != nil, nil
}

func parseWorkflowOrSelection(body []byte) (config.Config, error) {
	var header struct {
		Workflow *config.WorkflowRunConfig `json:"workflow"`
		Prompt   string                    `json:"prompt"`
	}
	if json.Unmarshal(body, &header) == nil && header.Workflow != nil && header.Workflow.EventID != "" && header.Prompt != "" {
		return parseResolvedWorkflowConfig(body)
	}
	return localruntime.ParseRunConfigJSON(body)
}

type sameTaskRetryKey struct{}

type sameTaskRetry struct {
	requestID       string
	resumePR        bool
	resumeWorkspace bool
}

func resumePublishedTask(task web.Task, cfg *config.Config) bool {
	retryable := task.Status == "error" || task.Status == "stopped" || (task.Status == "completed" && task.ReviewFindingsRemain)
	if !retryable || cfg.GitHubIssue != nil || cfg.Review != nil ||
		strings.EqualFold(strings.TrimSpace(cfg.LibraryTaskName), "code-review") ||
		cfg.Workflow == nil || !cfg.Workflow.DefaultApplied || cfg.Workflow.RepairPRURL != "" {
		return false
	}
	policy := *cfg.Workflow
	repos := cfg.RepoList()
	if len(repos) == 1 {
		if task.PRURL == "" {
			return false
		}
		policy.ResumePRURL = task.PRURL
	} else {
		if !task.ReviewStarted && len(policy.ResumePRURLs) == 0 {
			return false
		}
		targets := make(map[string]string)
		for _, target := range slices.Concat(policy.ResumePRURLs, []string{task.PRURL}, task.PublishedPRURLs) {
			if repo := strings.ToLower(githubutil.PullRequestRepository(target)); repo != "" {
				targets[repo] = target
			}
		}
		policy.ResumePRURLs = nil
		for _, repo := range repos {
			key := workflow.CanonicalRepository(repo)
			if target := targets[key]; target != "" {
				policy.ResumePRURLs = append(policy.ResumePRURLs, target)
				delete(targets, key)
			}
		}
		if len(policy.ResumePRURLs) == 0 {
			return false
		}
	}
	cfg.Workflow = &policy
	return true
}

func retryWorkflowTask(ctx context.Context, engine *workflow.Engine, task web.Task, cfg config.Config, submit func(config.Config) (string, error)) (string, error) {
	if cfg.Workflow == nil || cfg.Workflow.PolicyHash == "" || cfg.Workflow.IsDefaultExecution() {
		return submit(cfg)
	}
	switch task.Status {
	case "error", "invalid", "stopped", "duplicate":
	case "completed":
		if !task.ReviewFindingsRemain || cfg.Workflow.ResumePRURL == "" {
			return submit(cfg)
		}
	default:
		return submit(cfg)
	}
	if cfg.GitHubIssue == nil && (app.IsWorkflowPRMetadataFailure(task.Error) ||
		(!cfg.Workflow.DefaultApplied && cfg.Workflow.ResumePRURL != "")) {
		target := cfg.Workflow.ResumePRURL
		if target == "" {
			target = task.PRURL
		}
		if target == "" {
			return "", fmt.Errorf("the original pull request is required to retry workflow PR metadata")
		}
		policy, err := engine.PRMetadataRetryPolicy(*cfg.Workflow)
		if err != nil {
			return "", err
		}
		policy.ResumePRURL = target
		cfg.Workflow = &policy
	}
	item := workflow.Item{Repository: workflow.CanonicalRepository(cfg.RepoURL)}
	if cfg.GitHubIssue != nil {
		item.Number = cfg.GitHubIssue.Number
	} else if cfg.Review != nil {
		item.Number, item.URL = cfg.Review.PRNumber, cfg.Review.PRURL
	} else if _, number, ok := strings.Cut(strings.TrimRight(task.PRURL, "/"), "/pull/"); ok {
		item.Number, _ = strconv.Atoi(number)
		item.URL = task.PRURL
	}
	dispatch := func(run workflow.Run) (string, error) {
		policy := *cfg.Workflow
		if run.ID != "" {
			policy.EventID = run.ID
			policy.DetachedReview = false
		} else if policy.DefaultApplied && policy.ResumePRURL != "" && cfg.GitHubIssue == nil {
			// Continue review locally with the saved policy. There is no current
			// workflow activation to authorize an automatic merge.
			policy.DetachedReview = true
		}
		cfg.Workflow = &policy
		return submit(cfg)
	}
	if isAppWorkflowInput(cfg) {
		if cfg.Workflow.ResumePRURL != "" {
			item.URL = cfg.Workflow.ResumePRURL
		}
		return engine.DispatchInputRetry(ctx, cfg, item, dispatch)
	}
	return engine.DispatchRetry(ctx, cfg.Workflow.ID, cfg.Workflow.PolicyHash, cfg.Workflow.EventID, item, workflow.CapturedExecution(cfg.Workflow), dispatch)
}

func taskRerunSubmitter(monitorBroker *web.Broker, localTaskController *localTaskController, workflowEngine *workflow.Engine,
	recordLibraryUsage func(config.Config), enqueueLocalRun func(context.Context, config.Config, string, bool) (string, error),
) func(context.Context, string, []byte, bool) (string, error) {
	var reviewResumeMu sync.Mutex
	return func(reqCtx context.Context, requestID string, body []byte, force bool) (string, error) {
		runCfg, err := parseWorkflowOrSelection(body)
		if err != nil {
			return "", fmt.Errorf("invalid run config: %w", err)
		}
		recordLibraryUsage(runCfg)
		task, _ := monitorBroker.Task(requestID)
		if workflow.IsQueuedInputRequest(requestID) && task.Status == "pending" {
			return "", fmt.Errorf("workflow submission is already queued")
		}
		resumePR := resumePublishedTask(task, &runCfg)
		retryCapturedTask := runCfg.Workflow != nil && runCfg.GitHubIssue == nil &&
			(task.Status == "error" || task.Status == "stopped")
		if resumePR || retryCapturedTask || isAppWorkflowInput(runCfg) {
			reviewResumeMu.Lock()
			defer reviewResumeMu.Unlock()
			if _, err := localTaskController.handleFor(requestID); err == nil {
				return "", fmt.Errorf("task already has an active worker")
			}
			current, ok := monitorBroker.Task(requestID)
			if !ok || current.StatusRevision != task.StatusRevision {
				return "", fmt.Errorf("task changed before retry; refresh its status")
			}
			if isAppWorkflowInput(runCfg) {
				currentConfig, ok := monitorBroker.TaskRunConfig(requestID)
				if !ok || !bytes.Equal(currentConfig, body) {
					return "", fmt.Errorf("task changed before retry; refresh its status")
				}
				if runCfg.Workflow.ResumePRURL != "" && !resumePR {
					return "", fmt.Errorf("draft retry is unavailable for this task status")
				}
			}
			if resumePR || retryCapturedTask {
				reqCtx = context.WithValue(reqCtx, sameTaskRetryKey{}, sameTaskRetry{requestID: requestID, resumePR: resumePR})
			}
		}
		return retryWorkflowTask(reqCtx, workflowEngine, task, runCfg, func(retryCfg config.Config) (string, error) {
			return enqueueLocalRun(reqCtx, retryCfg, rerunSource, force)
		})
	}
}
