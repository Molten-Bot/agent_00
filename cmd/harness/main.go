package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/customlibrary"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/failurefollowup"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/gitsigning"
	"github.com/Molten-Bot/agent_00/internal/library"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/multiplex"
	"github.com/Molten-Bot/agent_00/internal/restart"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

const failureFollowUpRequiredPrompt = failurefollowup.RequiredPrompt

const gitHubCLIPackageLabel = "github-cli (gh)"
const gitHubCLIAuthRecommendation = "Run `gh auth login` (the GitHub CLI binary from the `github-cli` package) or set GH_TOKEN before running tasks."
const followUpTaskLogArchiveSubdir = "followup"
const localSubmitSource = "local_submit"
const libraryScheduleSource = "library_schedule"
const reviewWatchSource = "github_review_watch"
const prReviewFeedbackSource = "pr_review_feedback"
const rerunSource = "rerun"
const failureFollowUpSource = "failure_followup"
const noChangesFollowUpSource = "no_changes_followup"
const noChangesEscalationSource = "no_changes_escalation"
const automaticFailureRerunDisabledReason = "automatic failure rerun disabled; queue failure follow-up in agent_00"
const bootDiagnosticTimeout = 10 * time.Second

var runSingleHarness = func(ctx context.Context, cfg config.Config, logf func(string, ...any)) app.Result {
	h := app.New(execx.OSRunner{})
	h.Logf = logf
	signing := signingSettings(localruntime.InitConfig{}, h.Runner)
	if err := signing.ApplyEnvironment(ctx); err != nil {
		return app.Result{ExitCode: app.ExitConfig, Err: err}
	}
	h.LoadSigning = signing.Snapshot
	return h.Run(ctx, cfg)
}

// signingSubmissionGate refuses task submissions while signing is required but
// unconfigured. Settings are re-read on every submission so saving a key
// releases queued work without restarting the server, and a startup hold left
// by a failure that has since passed is rechecked here instead of outliving it.
func signingSubmissionGate(ctx context.Context, cfg localruntime.InitConfig, runner execx.Runner) error {
	return signingSettings(cfg, runner).SubmissionRequirement(ctx)
}

func main() {
	os.Exit(run())
}

func run() int {
	if len(os.Args) < 2 {
		printUsage()
		return app.ExitUsage
	}

	switch os.Args[1] {
	case "run":
		return runSingle(os.Args[2:])
	case "multiplex":
		return runMultiplex(os.Args[2:])
	case "serve":
		return runServer(os.Args[2:])
	default:
		printUsage()
		return app.ExitUsage
	}
}

func printUsage() {
	fmt.Fprintln(os.Stderr, "usage: harness run --config <path-to-json>")
	fmt.Fprintln(os.Stderr, "   or: harness multiplex --config <path-or-dir> [--config <path-or-dir> ...] [--parallel <n>]")
	fmt.Fprintln(os.Stderr, "   or: harness serve [--init <path-to-init-json> | --config <path-to-config-json>] [--parallel <n>] [--ui-listen <host:port>] [--ui-automatic]")
}

func runSingle(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "Path to run configuration JSON")
	if err := fs.Parse(args); err != nil {
		return app.ExitUsage
	}
	if *configPath == "" {
		fmt.Fprintln(os.Stderr, "missing required --config flag")
		return app.ExitUsage
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config error: %v\n", err)
		return app.ExitConfig
	}

	logger := newDefaultTerminalLogger()
	defer logger.Close()

	result := runSingleHarness(context.Background(), cfg, logger.Printf)
	if failureResult, failed := localNoChangesFailureResult(localSubmitSource, result, cfg); failed {
		result = failureResult
	}
	if result.Err != nil {
		writeStderrLine(logger, failureMessage(result.Err.Error()))
		if result.WorkspaceDir != "" {
			writeStderrLine(logger, fmt.Sprintf("workspace: %s", result.WorkspaceDir))
		}
		return result.ExitCode
	}

	if result.NoChanges && !resultHasPR(result) {
		var line strings.Builder
		line.WriteString(fmt.Sprintf("status=no_changes workspace=%s branch=%s", result.WorkspaceDir, result.Branch))
		if result.PRURL != "" {
			line.WriteString(fmt.Sprintf(" pr_url=%s", result.PRURL))
		}
		if prURLs := joinAllPRURLs(result.RepoResults); prURLs != "" {
			line.WriteString(fmt.Sprintf(" pr_urls=%s", prURLs))
		}
		writeStdoutLine(logger, line.String())
		return app.ExitSuccess
	}
	var line strings.Builder
	line.WriteString(fmt.Sprintf("status=completed workspace=%s branch=%s", result.WorkspaceDir, result.Branch))
	if result.PRURL != "" {
		line.WriteString(fmt.Sprintf(" pr_url=%s", result.PRURL))
	}
	if prURLs := completedPRURLs(result); prURLs != "" {
		line.WriteString(fmt.Sprintf(" pr_urls=%s", prURLs))
	}
	if changedRepos := countChangedRepos(result.RepoResults); changedRepos > 0 {
		line.WriteString(fmt.Sprintf(" changed_repos=%d", changedRepos))
	}
	writeStdoutLine(logger, line.String())

	return app.ExitSuccess
}

type stringListFlag []string

func (f *stringListFlag) String() string {
	return strings.Join(*f, ",")
}

func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func runMultiplex(args []string) int {
	fs := flag.NewFlagSet("multiplex", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var configInputs stringListFlag
	fs.Var(&configInputs, "config", "Path to task config JSON file or directory (repeatable)")
	parallel := fs.Int("parallel", 2, "Maximum number of parallel sessions")

	if err := fs.Parse(args); err != nil {
		return app.ExitUsage
	}
	configInputs = append(configInputs, fs.Args()...)
	if len(configInputs) == 0 {
		fmt.Fprintln(os.Stderr, "missing required --config flag")
		return app.ExitUsage
	}

	configPaths, err := collectConfigPaths(configInputs)
	if err != nil {
		fmt.Fprintf(os.Stderr, "config discovery error: %v\n", err)
		return app.ExitConfig
	}
	if len(configPaths) == 0 {
		fmt.Fprintln(os.Stderr, "no task config files found")
		return app.ExitConfig
	}

	logger := newDefaultTerminalLogger()
	defer logger.Close()
	mx := multiplex.New(execx.OSRunner{})
	mx.MaxParallel = *parallel
	mx.Logf = logger.Printf
	signing := signingSettings(localruntime.InitConfig{}, execx.OSRunner{})
	if err := signing.ApplyEnvironment(context.Background()); err != nil {
		writeStderrLine(logger, fmt.Sprintf("signing configuration error: %v", err))
		return app.ExitConfig
	}
	mx.LoadSigning = signing.Snapshot

	result := mx.Run(context.Background(), configPaths)
	for _, s := range result.Sessions {
		var line strings.Builder
		line.WriteString(fmt.Sprintf("session=%s status=%s config=%s stage=%s", s.ID, s.State, s.ConfigPath, s.Stage))
		if s.ExitCode != app.ExitSuccess {
			line.WriteString(fmt.Sprintf(" exit_code=%d", s.ExitCode))
		}
		if s.WorkspaceDir != "" {
			line.WriteString(fmt.Sprintf(" workspace=%s", s.WorkspaceDir))
		}
		if s.Branch != "" {
			line.WriteString(fmt.Sprintf(" branch=%s", s.Branch))
		}
		if s.PRURL != "" {
			line.WriteString(fmt.Sprintf(" pr_url=%s", s.PRURL))
		}
		if s.Error != "" {
			line.WriteString(fmt.Sprintf(" err=%q", s.Error))
		}
		writeStdoutLine(logger, line.String())
	}

	return result.ExitCode()
}

func runServer(args []string) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	initPath := fs.String("init", "", "Path to local init JSON")
	configPath := fs.String("config", "", "Path to local runtime config JSON")
	parallel := fs.Int("parallel", 0, "Optional override for scheduler max parallel workers")
	uiListen := fs.String("ui-listen", "127.0.0.1:7777", "Local web UI listen address")
	uiAutomatic := fs.Bool("ui-automatic", false, "Hide the browser Studio form and run the monitor UI in automatic mode")

	if err := fs.Parse(args); err != nil {
		return app.ExitUsage
	}
	if strings.TrimSpace(*uiListen) == "" {
		fmt.Fprintln(os.Stderr, "serve requires --ui-listen; use run or multiplex for noninteractive tasks")
		return app.ExitUsage
	}
	cfg, exitCode, err := loadServerBootConfig(*initPath, *configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode
	}
	if *parallel > 0 {
		cfg.Scheduler.MaxParallel = *parallel
	}

	issueClaims := &localruntime.IssueClaimStore{Root: filepath.Join(filepath.Dir(cfg.RuntimeConfigPath), "issue-claims")}
	instanceLock, lockErr := issueClaims.TryLock("instance")
	if lockErr != nil || instanceLock == nil {
		fmt.Fprintf(os.Stderr, "issue runtime directory is unavailable or already in use: %v\n", lockErr)
		return app.ExitConfig
	}
	defer instanceLock.Close()
	if _, err := issueClaims.Identity(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return app.ExitConfig
	}
	logger := newTerminalLogger(os.Stderr, isTerminalFile(os.Stderr))
	persistentLogs, logErr := newTaskLogMirror(filepath.Join(filepath.Dir(cfg.RuntimeConfigPath), "logs", ".log"))
	if logErr != nil {
		fmt.Fprintln(os.Stderr, logErr)
		return app.ExitConfig
	}
	logger.sink = persistentLogs
	defer logger.Close()
	runner := execx.OSRunner{}
	monitorBroker := web.NewBroker()
	logLevel, err := localruntime.ParseLogLevel(cfg.LogLevel)
	if err != nil {
		logLevel = localruntime.LogLevelInfo
	}
	logRouter := newRuntimeLogRouter(logger, monitorBroker, logLevel)
	daemonLogger := logRouter.Printf
	if !agentruntime.CodexAPIKeyMode() {
		daemonLogger("event=codex_capacity configured_workers=%d effective_codex_slots=%d", cfg.Scheduler.MaxParallel, codexSlots(cfg.Scheduler.MaxParallel))
	}
	issueWorkspaceRoot := filepath.Join(filepath.Dir(issueClaims.Root), "issue-workspaces")
	logIssueWorkspaceStorage(issueWorkspaceRoot, issueWorkspaceRoot, "", daemonLogger)

	runtimeCfg, runtimeErr := agentruntime.Resolve(cfg.AgentHarness, cfg.AgentCommand)
	var authGate agentAuthGate

	localSubmitDeduper := newLocalSubmissionDeduper(localSubmissionDedupTTL)
	localTaskController := newLocalTaskController()
	localTaskController.persistStop = func(requestID string) error {
		return persistIssueControl(issueClaims, requestID, "stopped")
	}
	var localTaskSeq uint64

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	ctx = agentruntime.WithCodexWorkers(ctx, cfg.Scheduler.MaxParallel)
	defer stop()

	if err := signingSettings(cfg, runner).ApplyEnvironment(ctx); err != nil {
		if !errors.Is(err, localruntime.ErrSigningSetupRequired) {
			writeStderrLine(logger, fmt.Sprintf("signing configuration error: %v", err))
			return app.ExitConfig
		}
		// Exiting here would leave the operator with an unreachable UI and no
		// way to supply the key. Serve instead: the browser lands on
		// Settings → Commit signing, and signingSubmissionGate refuses task
		// submissions for as long as SetupRequirement reports the hold.
		daemonLogger("commit_signing status=error event=setup_required err=%q", err)
	}
	if err := workspace.PrepareDefaultRoots(); workspace.IsDiskFull(err) {
		daemonLogger("workspace_storage status=warn action=prepare_default_roots err=%q", err)
	} else if err != nil {
		writeStderrLine(logger, fmt.Sprintf("workspace init error: %v", err))
		return app.ExitWorkspace
	}

	if runtimeErr == nil {
		authGate = newAgentAuthGate(ctx, runner, runtimeCfg, cfg, daemonLogger)
	}

	memoryPressure := localruntime.NewMemoryPressureCheck(daemonLogger)
	cacheReclaimer := issueCacheReclaimer{
		claims: issueClaims, diskSpace: workspace.DiskSpace, remove: (*os.Root).RemoveAll, logf: daemonLogger,
	}
	scheduler := localruntime.NewAdaptiveScheduler(cfg.Scheduler, daemonLogger,
		localruntime.WithSchedulerMemoryPressure(memoryPressure),
		localruntime.WithSchedulerDiskReclaim(func(path, device string, targetFree uint64) {
			cacheReclaimer.reclaim(ctx, path, device, targetFree)
		}),
	)
	diskHistory, err := openLocalTaskDiskHistory(cfg.RuntimeConfigPath)
	if err != nil {
		daemonLogger("scheduler status=warn action=load_task_disk_history err=%q", err)
	}
	diskHistoryDone := make(chan struct{})
	go func() {
		defer close(diskHistoryDone)
		retryLocalTaskDiskHistory(ctx, diskHistory, 30*time.Second, daemonLogger)
	}()
	defer func() {
		stop()
		<-diskHistoryDone
	}()
	scheduler.Start(ctx)

	logRoot := ""
	if mirror, ok := logger.sink.(*taskLogMirror); ok {
		logRoot = strings.TrimSpace(mirror.rootDir)
	}

	drain := &restart.Drain{}
	diagnostics := diagnosticWorker{drain: drain, root: filepath.Join(filepath.Dir(cfg.RuntimeConfigPath), "diagnostics"), runner: runner, claims: issueClaims, logf: daemonLogger}
	diagnosticDone := make(chan struct{})
	go func() { defer close(diagnosticDone); diagnostics.run(ctx) }()
	defer func() { stop(); <-diagnosticDone }()
	repairHistory := &issueRepairQueue{store: &localruntime.IssueRepairStore{Root: filepath.Join(filepath.Dir(cfg.RuntimeConfigPath), "issue-repairs")}, logRoot: logRoot}
	var wakeIssueRecovery func()
	var verifyIssueOwnership func(context.Context, config.Config) error
	githubCooldown := &githubutil.Cooldown{Logf: daemonLogger}
	checkTimings := &app.CheckTimings{}
	var workflowEngine *workflow.Engine
	var enqueueLocalRun func(reqCtx context.Context, runCfg config.Config, source string, force bool) (string, error)
	enqueueLocalRun = func(reqCtx context.Context, runCfg config.Config, source string, force bool) (string, error) {
		if runCfg.Workflow == nil {
			if workflowEngine == nil {
				return "", fmt.Errorf("default execution policy store is unavailable")
			}
			policy, err := workflowEngine.Store.DefaultExecution()
			if err != nil {
				return "", err
			}
			runCfg.Workflow = policy.Snapshot()
		}
		if err := persistentLogs.Error(); err != nil {
			return "", fmt.Errorf("task log storage unavailable: %w", err)
		}
		if err := signingSubmissionGate(reqCtx, cfg, runner); err != nil {
			return "", err
		}
		if authGate != nil {
			authState, authErr := authGate.Status(reqCtx)
			if authErr != nil {
				return "", fmt.Errorf("check agent auth status: %w", authErr)
			}
			if authState.Required && !authState.Ready {
				return "", fmt.Errorf(
					"agent auth required: %s",
					stringsx.FirstNonEmpty(authState.Message, "complete agent authorization in the UI"),
				)
			}
		}

		activeCfg, err := effectiveRuntimeConfig(cfg)
		if err != nil {
			return "", fmt.Errorf("load runtime config: %w", err)
		}
		if err := workflowRepositoryGate(cfg.RuntimeConfigPath, runCfg); err != nil {
			return "", err
		}
		runCfg = applyDefaultAgentRuntimeConfig(runCfg, activeCfg)
		settings, err := localruntime.LoadRuntimeConfigUISettings(cfg.RuntimeConfigPath)
		if err != nil {
			return "", err
		}
		if runCfg.Complexity == "" {
			runCfg.Complexity = settings.DefaultComplexity
		}
		assignCreator := settings.AssignCreator
		if runCfg.AssignCreator == nil {
			runCfg.AssignCreator = &assignCreator
		}
		runCfg, err = localruntime.ApplyBoundAgentRuntime(runCfg, activeCfg)
		if err != nil {
			return "", err
		}
		if err := validateRunConfigPromptImages(runCfg); err != nil {
			return "", err
		}
		if err := checkRunApprovalPolicy(reqCtx, runner, runCfg); err != nil {
			return "", err
		}
		source = strings.TrimSpace(source)
		if source == "" {
			source = localSubmitSource
		}

		repairWork, _ := reqCtx.Value(issueRepairContextKey{}).(*issueRepairWork)
		issueWork, existingRequest, err := prepareIssueExecution(issueClaims, runCfg, activeCfg.IssueRecovery)
		if err != nil {
			return "", err
		}
		if existingRequest != "" {
			return existingRequest, nil
		}
		dispatched := false
		defer func() {
			if issueWork != nil && !dispatched {
				localruntime.ReleaseUnhandedIssueLock(issueWork.lock)
			}
		}()
		dedupeKey := dedupeKeyForSubmission(runCfg, source)
		if issueWork != nil {
			dedupeKey = ""
		}
		if force {
			dedupeKey = ""
		}
		allowCompletedDuplicate := source == rerunSource
		if dedupeKey != "" {
			if duplicate, state, duplicateOf := localSubmitDeduper.Check(dedupeKey, allowCompletedDuplicate); duplicate {
				daemonLogger(
					"task status=duplicate source=%s state=%s duplicate_of=%s",
					source,
					state,
					duplicateOf,
				)
				return "", newDuplicateSubmissionError(duplicateOf, state)
			}
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("service is shutting down")
		default:
		}
		select {
		case <-reqCtx.Done():
			return "", fmt.Errorf("request canceled")
		default:
		}

		requestID := fmt.Sprintf(
			"local-%d-%06d",
			time.Now().UTC().Unix(),
			atomic.AddUint64(&localTaskSeq, 1),
		)
		input, _ := reqCtx.Value(workflowInputSubmission{}).(workflowInputSubmission)
		if input.requestID != "" {
			requestID = input.requestID
		}
		if issueWork != nil {
			requestID = issueWork.record.RequestID
			issueWork.cooldown = githubCooldown
			issueWork.wake = wakeIssueRecovery
		}
		if repairWork != nil {
			requestID = repairWork.record.RequestID
		}
		retry, _ := reqCtx.Value(sameTaskRetryKey{}).(sameTaskRetry)
		if retry.requestID != "" {
			requestID = retry.requestID
		}
		var limitPath string
		var standaloneLimit standaloneTaskLimit
		var failureDeadline time.Time
		if issueWork != nil {
			failureDeadline = issueWork.record.TaskFailureDeadline()
		} else {
			dir, ok := taskLogDir(logRoot, requestID)
			if !ok {
				return "", fmt.Errorf("task limit storage is unavailable")
			}
			limitPath = filepath.Join(dir, taskLimitFile)
			standaloneLimit, err = readStandaloneTaskLimit(limitPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return "", fmt.Errorf("load task limit: %w", err)
			}
			if !standaloneLimit.StoppedAt.IsZero() && retry.requestID == "" {
				return "", fmt.Errorf("task is already stopped: %s", standaloneLimit.Reason)
			}
			failureDeadline = standaloneLimit.failureDeadline()
		}
		if dedupeKey != "" {
			if accepted, state, duplicateOf := localSubmitDeduper.Begin(dedupeKey, requestID, allowCompletedDuplicate); !accepted {
				daemonLogger(
					"task status=duplicate source=%s state=%s duplicate_of=%s",
					source,
					state,
					duplicateOf,
				)
				return "", newDuplicateSubmissionError(duplicateOf, state)
			}
		}
		attempt := rand.Text()
		appInput := isAppWorkflowInput(runCfg) && !runCfg.Workflow.DetachedReview
		initialInput := appInput && retry.requestID == ""
		var replayableInput bool
		var stopInput func(string) error
		if appInput {
			if initialInput {
				stopInput = workflowEngine.StopWaitingInput
			}
			replayableInput, err = workflowEngine.BindInputForAdmission(runCfg.Workflow.EventID, requestID, attempt, retry.resumeWorkspace)
			if err != nil {
				if dedupeKey != "" {
					localSubmitDeduper.Done(dedupeKey, requestID, "error")
				}
				return "", fmt.Errorf("record app workflow admission: %w", err)
			}
		}
		runCtx, cancelRun := context.WithCancelCause(ctx)
		taskHandle := localTaskController.registerWithStop(requestID, cancelRun, stopInput)
		taskHandle.configureLimits(time.Now, failureDeadline)
		acceptedAt := time.Now()
		runCtx = tasktiming.WithRecorder(runCtx, requestID, attempt, time.Now, daemonLogger)
		if retry.resumePR || (issueWork != nil && (issueWork.record.Outcome == localruntime.IssueChecksPending ||
			(runCfg.GitHubIssue.Claim.Attempt > 1 && requestID != "issue-"+issueWork.record.ID))) {
			line := fmt.Sprintf("task status=queued request_id=%s action=resume_draft_verification", requestID)
			logRouter.log(line, true)
		} else if retry.requestID != "" {
			line := fmt.Sprintf("task status=queued request_id=%s action=retry_task", requestID)
			logRouter.log(line, true)
		}
		runConfigJSON, hasRunConfig := marshalRunConfigJSON(runCfg)
		taskSource := stringsx.FirstNonEmpty(input.source, taskStartSourceForSubmission(source, runCfg))
		if hasRunConfig {
			monitorBroker.RecordTaskRunConfigWithSource(requestID, runConfigJSON, taskSource)
		}

		if runCfg.Workflow != nil && !runCfg.Workflow.IsDefaultExecution() && !runCfg.Workflow.DetachedReview && workflowEngine != nil {
			if err := workflowEngine.AcceptTimingAttempt(runCfg.Workflow.EventID, requestID, attempt, acceptedAt); err != nil {
				daemonLogger("workflow status=warn action=record_timing_attempt err=%q", err)
			}
		}
		tasktiming.Accepted(runCtx, acceptedAt, tasktiming.IssueAdmissionStart(reqCtx))

		// Only journaled initial inputs and claim-backed work can be replayed.
		var queuedDone func()
		if !replayableInput && issueWork == nil && repairWork == nil && !retry.resumeWorkspace {
			queuedDone = drain.Continue("volatile_queue")
		}
		go func(
			requestID string,
			runCfg config.Config,
			activeCfg localruntime.InitConfig,
			dedupeKey string,
			source string,
			runCtx context.Context,
			cancelRun context.CancelCauseFunc,
			taskHandle *localTaskHandle,
		) {
			var workerDone func()
			defer func() {
				if workerDone != nil {
					workerDone()
				}
				if queuedDone != nil {
					queuedDone()
				}
			}()
			finalState := ""
			completeWorkflow := func(outcome workflow.Outcome) {
				if runCfg.Workflow != nil && !runCfg.Workflow.IsDefaultExecution() && !runCfg.Workflow.DetachedReview && workflowEngine != nil {
					if err := workflowEngine.Complete(runCfg.Workflow.EventID, outcome); err != nil && !(source == rerunSource && errors.Is(err, workflow.ErrActivationNotFound)) {
						daemonLogger("workflow status=error action=complete err=%q", err)
					}
				}
			}
			checksPendingOutcome := func(prURL string, completedAt time.Time) workflow.Outcome {
				return workflow.Outcome{
					Status: workflow.OutcomeChecksPending, PRURL: prURL,
					Reason: "Waiting for GitHub check verification", CompletedAt: completedAt,
					TimingAttempt: attempt, TimingAcceptedAt: acceptedAt.UTC(),
				}
			}
			defer cancelRun(nil)
			if issueWork != nil && wakeIssueRecovery != nil {
				defer wakeIssueRecovery()
			}
			var issueResult app.Result
			var events diagnostic.Events
			runCtx = diagnostic.WithEvents(runCtx, &events)
			diagnoseFailure := true
			defer func() {
				if finalState == "stopped" && taskTimedOut(issueResult.Err) {
					id := "timeout/task/" + requestID
					var claim localruntime.IssueClaimRecord
					if issueWork != nil {
						claim = issueWork.record
						id = claim.TimeoutDiagnosticID()
					}
					timeoutEvents := diagnostic.Snapshot(runCtx)
					if len(timeoutEvents) == 0 {
						timeoutEvents = standaloneLimit.TimeoutEvents
					}
					if err := diagnostics.recordTimeout(id, claim, timeoutEvents); err != nil {
						daemonLogger("diagnostic status=error operation=enqueue_timeout")
					}
				} else if finalState == "error" && diagnoseFailure && repairWork == nil {
					diagnostics.recordFailure(runCtx, attempt, finalState, source, issueResult, runCfg, diagnostic.Snapshot(runCtx), issueWork != nil)
				}
			}()
			// Keep execution visible until issue and repair outcomes are saved,
			// even after task controls have been released for recovery.
			defer taskHandle.SetRunning(false)
			if repairWork != nil {
				runCtx = context.WithValue(runCtx, issueRepairContextKey{}, repairWork)
				repairWork.drain = drain
				defer func() { repairWork.finish(ctx, issueResult) }()
			}
			if issueWork != nil {
				defer func() {
					if err := persistentLogs.Sync(); err != nil {
						issueResult.Err = errors.Join(issueResult.Err, fmt.Errorf("persist task logs: %w", err))
					}
					reported := false
					if err := issueWork.finish(runCtx, finalState, issueResult, func() bool {
						if !reported {
							taskHandle.SetRunning(false) // Waiting for storage, no longer executing.
							daemonLogger("event=issue_finish status=warn request_id=%s err=%q", requestID, "issue journal is full; free disk space so the outcome can be saved")
							reported = true
						}
						// Retry the full receipt while the daemon is running.
						// The issue journal also records a restart-safe storage hold.
						select {
						case <-ctx.Done():
							return false
						case <-time.After(5 * time.Second):
							return true
						}
					}); err != nil {
						daemonLogger("event=issue_finish status=error request_id=%s err=%q", requestID, err)
					}
					if taskTimedOut(issueResult.Err) && workflowEngine != nil {
						workflowEngine.RequestScan()
					}
				}()
				runCtx = context.WithValue(runCtx, issueExecutionContextKey{}, issueWork)
			}
			// Release task controls before the issue worker releases its lock for recovery.
			defer localTaskController.releaseControls(requestID, taskHandle)
			defer tasktiming.Set(runCtx, "")
			if dedupeKey != "" {
				defer func() {
					localSubmitDeduper.Done(dedupeKey, requestID, dedupeFinalStateForSubmission(source, finalState))
				}()
			}

			if limitPath != "" && repairWork == nil {
				defer func() {
					if runCtx.Err() != nil && finalState != "completed" && finalState != "no_changes" && finalState != "stopped" {
						// Preserve a retry receipt when the service shuts down.
						return
					}
					switch finalState {
					case "completed", "no_changes", "error", "stopped":
					default:
						return
					}
					receipt := standaloneTaskLimit{
						RequestID: requestID, StartedAt: acceptedAt, StoppedAt: time.Now().UTC(),
						Status: finalState, PRURL: issueResult.PRURL, Source: taskSource, Run: runConfigJSON,
					}
					if task, ok := monitorBroker.Task(requestID); ok {
						receipt.PRURL = stringsx.FirstNonEmpty(receipt.PRURL, task.PRURL)
						receipt.Reason = task.Error
						if task.Status == "merged" {
							receipt.Status = "merged"
						}
					}
					if issueResult.Err != nil {
						receipt.Reason = issueResult.Err.Error()
					}
					if issueResult.PRAlreadyMerged {
						receipt.Status, receipt.Reason = "merged", ""
					}
					if taskTimedOut(issueResult.Err) {
						receipt.TimeoutEvents = diagnostic.Snapshot(runCtx)
						if len(receipt.TimeoutEvents) == 0 {
							receipt.TimeoutEvents = standaloneLimit.TimeoutEvents
						}
					}
					if err := saveRuntimeJSON(limitPath, receipt); err != nil {
						daemonLogger("task_limit status=warn action=save_outcome request_id=%s err=%q", requestID, err)
					}
				}()
			}
			defer func() {
				cause := context.Cause(runCtx)
				if !taskTimedOut(cause) || finalState == "completed" || finalState == "no_changes" || issueResult.PRAlreadyMerged {
					return
				}
				if issueWork != nil {
					if claim, err := issueWork.store.Load(issueWork.record.ID); err == nil && (claim.PRMerged() || claim.PRAlreadyMerged) {
						issueResult.PRAlreadyMerged, issueResult.PRURL = true, claim.PRURL
						finalState = "completed"
						return
					}
				}
				if task, ok := monitorBroker.Task(requestID); ok {
					if task.Status == "merged" {
						issueResult.PRAlreadyMerged = true
						finalState = "completed"
						return
					}
					issueResult.PRURL = stringsx.FirstNonEmpty(issueResult.PRURL, task.PRURL)
				}
				finalState = "stopped"
				issueResult.Err = cause
				logRouter.Log(taskTimeoutLog(requestID, issueResult.PRURL, cause.Error()))
				completeWorkflow(workflow.Outcome{
					Status: "failed", PRURL: issueResult.PRURL, Reason: cause.Error(),
					TimingAttempt: attempt, TimingAcceptedAt: acceptedAt.UTC(),
				})
			}()

			if !standaloneLimit.StoppedAt.IsZero() {
				// An explicit rerun starts a new failure window.
				if err := removeStandaloneTaskLimit(limitPath); err != nil {
					issueResult.Err = fmt.Errorf("reset task limit: %w", err)
					finalState = "error"
					completeWorkflow(workflow.Outcome{Status: "failed", Reason: issueResult.Err.Error()})
					daemonLogger("task status=error request_id=%s err=%q", requestID, issueResult.Err)
					return
				}
				standaloneLimit = standaloneTaskLimit{}
			}
			diskKey := localruntime.TaskDiskKey(runCfg.RepoList())
			diskRequest := localTaskDiskRequest(runCtx, diskHistory, diskKey)
			diskRequest.Review = app.IsReviewOnlyRun(runCfg)
			diskRequest.Priority = config.GitHubIssuePriorityRank(runCfg.GitHubIssuePriority())
			diskRequest.CleanupOnCompletion = issueWork == nil && repairWork == nil
			if issueWork != nil {
				logIssueWorkspaceStorage(diskRequest.Workspace.Root, diskRequest.ExistingDir, requestID, daemonLogger)
			}
			lease := &taskWorkspaceLease{
				scheduler: scheduler, requestID: requestID, handle: taskHandle,
				logf: daemonLogger, timings: checkTimings,
				history: diskHistory, diskKey: diskKey,
			}
			defer lease.suspend()
			forceRetry := false
			queuedAt := acceptedAt
			for {
				if workerDone != nil {
					workerDone()
					workerDone = nil
				}
				if waitErr := drain.Wait(runCtx); waitErr != nil {
					issueResult.Err = waitErr
					finalState = "error"
					return
				}
				if waitErr := waitForLocalTaskAdmission(runCtx, taskHandle, githubCooldown, lease); waitErr != nil {
					if taskHandle.IsStopped() {
						finalState = "stopped"
						daemonLogger("task status=stopped request_id=%s err=%q", requestID, errTaskStoppedByOperator)
						return
					}
					finalState = "error"
					if !taskTimedOut(context.Cause(runCtx)) {
						daemonLogger("task status=error request_id=%s err=%q", requestID, waitErr)
					}
					if !errors.Is(waitErr, context.Canceled) {
						failedResult := app.Result{
							ExitCode: app.ExitPreflight,
							Err:      fmt.Errorf("task wait: %w", waitErr),
						}
						issueResult = failedResult
					}
					return
				}

				settings := signingSettings(activeCfg, runner)
				forceAcquire := forceRetry
				var workspaceRoot string
				remoteResume := issueWork != nil && issueWork.record.Outcome == localruntime.IssueChecksPending && issueWork.record.PRURL != ""
				admission := prepareLocalTaskAdmission(
					runCtx,
					taskHandle,
					settings.ValidatedSnapshot,
					settings.TryValidatedSnapshot,
					func() (func(), error) {
						if remoteResume {
							workspaceRoot = diskRequest.Workspace.Root
							return func() {}, nil
						}
						acquireCtx, cancelAcquire := context.WithCancel(runCtx)
						if taskHandle != nil {
							taskHandle.SetAcquireCancel(cancelAcquire)
						}
						if taskHandle != nil && !forceAcquire {
							forceAcquire = taskHandle.ConsumeForceAcquire()
						}
						root, release, err := scheduler.AcquireWorkspace(acquireCtx, requestID, diskRequest, forceAcquire)
						workspaceRoot = root
						if taskHandle != nil {
							taskHandle.ClearAcquireCancel(cancelAcquire)
						}
						cancelAcquire()
						return release, err
					},
				)

				if signingErr := admission.SigningErr; signingErr != nil {
					if taskHandle != nil && taskHandle.IsStopped() {
						finalState = "stopped"
						daemonLogger("task status=stopped request_id=%s err=%q", requestID, errTaskStoppedByOperator)
						return
					}
					finalState = "error"
					if !taskTimedOut(context.Cause(runCtx)) {
						daemonLogger("task status=error request_id=%s err=%q", requestID, signingErr)
					}
					if !errors.Is(signingErr, context.Canceled) {
						failedResult := app.Result{
							ExitCode: app.ExitConfig,
							Err:      fmt.Errorf("task signing: %w", signingErr),
						}
						issueResult = failedResult
					}
					return
				}

				acquireErr := admission.AcquireErr
				if !errors.Is(acquireErr, context.Canceled) {
					diagnostic.Admission(runCtx, queuedAt, acquireErr)
				}
				if acquireErr != nil {
					if taskHandle != nil && taskHandle.IsStopped() {
						finalState = "stopped"
						daemonLogger("task status=stopped request_id=%s err=%q", requestID, errTaskStoppedByOperator)
						return
					}
					if taskHandle != nil && taskHandle.IsPaused() && errors.Is(acquireErr, context.Canceled) && runCtx.Err() == nil {
						continue
					}
					if taskHandle != nil && taskHandle.HasForceAcquire() && errors.Is(acquireErr, context.Canceled) && runCtx.Err() == nil {
						continue
					}
					finalState = "error"
					if !taskTimedOut(context.Cause(runCtx)) {
						daemonLogger("task status=error request_id=%s err=%q", requestID, acquireErr)
					}
					if !errors.Is(acquireErr, context.Canceled) {
						failedResult := app.Result{
							ExitCode: app.ExitPreflight,
							Err:      fmt.Errorf("task acquire: %w", acquireErr),
						}
						issueResult = failedResult
					}
					return
				}

				// GitHub may have entered a cooldown while this task waited
				// for signing verification or worker capacity.
				if !githubCooldown.RetryAt().IsZero() {
					admission.Release()
					continue
				}

				// Recheck after signing and scheduler waits, including forced and remote resumes.
				workerDone = admission.startWorker(drain)
				if workerDone == nil {
					continue
				}
				if queuedDone != nil {
					queuedDone()
					queuedDone = nil
				}
				tasktiming.Set(runCtx, tasktiming.App)
				signingSnapshot := admission.SigningSnapshot
				release := admission.Release
				if repairWork != nil {
					if err := repairWork.start(); err != nil {
						release()
						finalState = "error"
						if errors.Is(err, errIssueRepairSourceFulfilled) {
							finalState = "stopped"
						}
						issueResult.Err = err
						daemonLogger("task status=%s request_id=%s err=%q", finalState, requestID, failurefollowup.RedactFailureDetail(err.Error()))
						return
					}
				}

				if taskHandle != nil {
					taskHandle.SetRunning(true)
				}
				if err := workflowRepositoryGate(cfg.RuntimeConfigPath, runCfg); err != nil {
					finalState = "error"
					issueResult.Err = err
					daemonLogger("task status=error request_id=%s err=%q", requestID, err)
					release()
					return
				}
				taskRunner := execx.Runner(runner)
				if issueWork != nil {
					verify := verifyIssueOwnership
					if verify != nil {
						verify = func(ctx context.Context, cfg config.Config) error {
							err := verifyIssueOwnership(ctx, cfg)
							var rate *githubutil.RateLimitError
							if errors.As(err, &rate) || (issueWork.record.Outcome == localruntime.IssueChecksPending && app.IsTransientGitHubReadError(err)) {
								return fmt.Errorf("%w: %w", app.ErrChecksUnavailable, err)
							}
							return err
						}
					}
					ownership := checkLocalIssueOwnership(runCtx, runCfg, requestID, taskHandle, verify, daemonLogger)
					if ownership.Result.Err != nil {
						finalState, issueResult = ownership.State, ownership.Result
						if remoteResume && finalState == localruntime.IssueChecksPending {
							tasktiming.Set(runCtx, "")
							completeWorkflow(checksPendingOutcome(issueWork.record.PRURL, time.Now().UTC()))
						}
						release()
						return
					}
					taskRunner = localruntime.IssueRunner{Runner: runner, Lock: issueWork.lock, Store: issueWork.store, RecordID: issueWork.record.ID, Check: func(checkCtx context.Context) error {
						if verify != nil {
							return verify(checkCtx, runCfg)
						}
						return nil
					}}
				}
				if repairWork != nil {
					taskRunner = localruntime.IssueRunner{Runner: runner, Lock: repairWork.lock}
				}
				taskWorkspace := diskRequest.Workspace
				taskWorkspace.Root = workspaceRoot
				canRetryWorkspace := diskRequest.RetryRoot == "" && canRetryTaskWorkspace(diskRequest.Workspace)
				lease.disk = diskRequest
				lease.disk.Workspace.Root = workspaceRoot
				if !remoteResume {
					lease.release = release
				}
				taskCtx := context.WithValue(runCtx, githubCooldownContextKey{}, githubCooldown)
				taskCtx = context.WithValue(taskCtx, taskWorkspaceLeaseKey{}, lease)
				if isAppWorkflowInput(runCfg) && taskReviewPasses(runCfg) > 0 {
					dir, _ := taskLogDir(logRoot, requestID)
					taskCtx = context.WithValue(taskCtx, appReviewStateKey{}, appReviewState{
						dir: dir,
						recordPR: func(url string) error {
							return workflowEngine.RecordInputPR(runCfg.Workflow.EventID, requestID, url)
						},
					})
				}
				if limitPath != "" && !standaloneLimit.FirstFailureAt.IsZero() {
					standaloneLimit.AttemptStarted = true
					if err := saveRuntimeJSON(limitPath, standaloneLimit); err != nil {
						issueResult.Err = fmt.Errorf("persist workspace retry admission: %w", err)
						finalState = "error"
						completeWorkflow(workflow.Outcome{Status: "failed", Reason: issueResult.Err.Error()})
						daemonLogger("task status=error request_id=%s err=%q", requestID, issueResult.Err)
						return
					}
				}
				if initialInput && standaloneLimit.FirstFailureAt.IsZero() {
					if err := workflowEngine.StartInput(runCfg.Workflow.EventID, requestID, attempt); err != nil {
						issueResult.Err = fmt.Errorf("persist app workflow start: %w", err)
						finalState = "error"
						daemonLogger("task status=error request_id=%s err=%q", requestID, issueResult.Err)
						return
					}
				}
				outcome := runLocalTask(taskCtx, taskRunner, daemonLogger, source, requestID, runCfg, taskReviewPasses(runCfg), taskHandle, signingSnapshot, monitorBroker, taskWorkspace, func(runDir string) {
					recordLocalTaskDiskUsage(diskHistory, diskKey, requestID, runDir, daemonLogger)
				}, canRetryWorkspace)
				// Keep the worker counted through finalization and receipt persistence.
				// Only a workspace retry returns to the admission queue.
				if outcome.State == "retry_workspace" {
					taskHandle.SetRunning(false)
				}
				if taskTimedOut(context.Cause(runCtx)) && outcome.State != "completed" &&
					outcome.State != "no_changes" && !outcome.Result.PRAlreadyMerged {
					issueResult = outcome.Result
					return
				}
				if outcome.State == "retry_workspace" && limitPath != "" {
					var persistErr error
					if standaloneLimit.FirstFailureAt.IsZero() {
						standaloneLimit = standaloneTaskLimit{
							RequestID: requestID, FirstFailureAt: time.Now().UTC(), StartedAt: acceptedAt,
							Source: taskSource, Submission: source,
						}
						// Recovery needs the resolved config, including the library prompt.
						standaloneLimit.Run, persistErr = json.Marshal(runCfg)
					}
					standaloneLimit.AttemptStarted = false
					if snapshot := diagnostic.Snapshot(runCtx); len(snapshot) != 0 {
						standaloneLimit.TimeoutEvents = snapshot
					}
					if persistErr == nil {
						persistErr = saveRuntimeJSON(limitPath, standaloneLimit)
					}
					if persistErr != nil {
						outcome.State = "error"
						outcome.Result.Err = errors.Join(outcome.Result.Err, fmt.Errorf("persist workspace retry deadline: %w", persistErr))
					} else {
						taskHandle.setFailureDeadline(standaloneLimit.failureDeadline())
					}
				}
				if outcome.State == "retry_workspace" {
					if repairWork != nil {
						if err := repairWork.requeueWorkspace(); err != nil {
							issueResult = outcome.Result
							issueResult.Err = errors.Join(issueResult.Err, fmt.Errorf("persist repair workspace retry: %w", err))
							finalState = "error"
							return
						}
					}
					daemonLogger("task status=warn action=retry_workspace_allocation request_id=%s err=%q", requestID, outcome.Result.Err)
					lease.suspend()
					queuedAt = time.Now()
					diskRequest.RetryRoot = workspaceRoot
					if errors.Is(outcome.Result.Err, os.ErrPermission) {
						diskRequest.PermissionDeniedRoot = workspaceRoot
					}
					tasktiming.Set(runCtx, tasktiming.Queue)
					forceRetry = canRetryWorkspace && forceAcquire
					if !canRetryWorkspace {
						delay := time.Duration(max(250, cfg.Scheduler.SampleIntervalMS)) * time.Millisecond
						diskRequest.RetryAfter = time.Now().Add(delay)
					}
					continue
				}

				tasktiming.Set(runCtx, "")
				reviewOutcome := workflow.Outcome{
					Status: "succeeded", PRURL: outcome.Result.PRURL, Reason: "Task completed", CompletedAt: time.Now().UTC(),
					ReviewReceipt: outcome.Result.ReviewReceipt, ReviewInterrupted: outcome.Result.ReviewInterrupted,
					PendingReviewGate: outcome.Result.PendingReviewGate,
					ReviewRequired:    outcome.Result.ReviewRequired,
					NoChanges:         outcome.Result.NoChanges && outcome.State != "stopped",
					ExitCode:          outcome.Result.ExitCode,
					TimingAttempt:     attempt,
					TimingAcceptedAt:  acceptedAt.UTC(),
				}
				if outcome.Result.Err != nil || outcome.State == "error" || outcome.State == "stopped" {
					reviewOutcome.Status = "failed"
				}
				if outcome.Result.Err != nil {
					reviewOutcome.Reason = outcome.Result.Err.Error()
				}
				if outcome.Result.PRAlreadyMerged {
					reviewOutcome.Status = workflow.OutcomeAlreadyMerged
				}
				var rate *githubutil.RateLimitError
				reviewBlocked := issueWork != nil && reviewOutcome.PRURL != "" && errors.Is(outcome.Result.Err, app.ErrReviewFixBudgetExhausted)
				if outcome.State == "error" && (reviewBlocked || errors.Is(outcome.Result.Err, app.ErrReviewPending) || errors.Is(outcome.Result.Err, app.ErrReviewHeadChanged) || errors.As(outcome.Result.Err, &rate)) {
					reviewOutcome.Status = workflow.OutcomeReviewPending
					reviewOutcome.DraftReviewRefresh = isAppWorkflowInput(runCfg) && reviewOutcome.PRURL != "" &&
						errors.Is(outcome.Result.Err, app.ErrReviewHeadChanged)
				}
				checksInterrupted := issueWork != nil && issueWork.record.Outcome == localruntime.IssueChecksPending &&
					outcome.State == "error" && runCtx.Err() != nil
				if outcome.State == localruntime.IssueChecksPending || checksInterrupted {
					reviewOutcome = checksPendingOutcome(stringsx.FirstNonEmpty(outcome.Result.PRURL, issueWork.record.PRURL), reviewOutcome.CompletedAt)
				}

				reviewArchiveErr := archiveTaskReviewOutcome(filepath.Dir(cfg.RuntimeConfigPath), requestID, runCfg.Review != nil, reviewOutcome)
				if reviewArchiveErr != nil {
					daemonLogger("task status=warn action=save_review_outcome request_id=%s err=%q", requestID, reviewArchiveErr)
				}
				diagnoseFailure = reviewOutcome.Status == "failed"
				completeWorkflow(reviewOutcome)
				if outcome.State == "error" {
					// Publish the worker error after recording the full workflow receipt.
					outcome.Result.LogWorkerError(requestID, joinAllPRURLs(outcome.Result.RepoResults), daemonLogger)
				}
				issueResult = outcome.Result
				finalState = outcome.State
				if outcome.State == "error" && errors.Is(outcome.Result.Err, agentruntime.ErrClaudeAuthRequired) {
					if gate, ok := authGate.(interface{ RequireReauthentication() }); ok {
						gate.RequireReauthentication()
					}
				}
				if diskRequest.CleanupOnCompletion && reviewArchiveErr == nil {
					cleanupTaskWorkspaceOnCompletion(requestID, outcome.Result, daemonLogger)
					if err := diskHistory.Flush(); err != nil {
						daemonLogger("scheduler status=warn action=flush_task_disk_history request_id=%s err=%q", requestID, err)
					}
				}
				return
			}
		}(requestID, runCfg, activeCfg, dedupeKey, source, runCtx, cancelRun, taskHandle)

		dispatched = true
		return requestID, nil
	}
	if strings.TrimSpace(*uiListen) != "" {
		uiServer := web.NewServer(*uiListen, monitorBroker)
		uiReady := make(chan error, 1)
		uiServer.Drain = drain
		uiServer.Ready = uiReady
		uiServer.AutomaticMode = *uiAutomatic
		uiServer.ConfiguredHarness = cfg.AgentHarness
		uiServer.GitHubCooldown = githubCooldown
		uiServer.GitHubIssueRunner = runner
		uiServer.MemoryPressure = memoryPressure
		if err := configureWorkflows(ctx, cfg, runner, &uiServer, monitorBroker, enqueueLocalRun, daemonLogger); err != nil {
			daemonLogger("workflow status=error err=%q", err)
			return app.ExitConfig
		}
		workflowEngine = uiServer.Workflows
		workflowEngine.TimingLog = daemonLogger
		workflowEngine.MemoryPressure = memoryPressure
		workflowEngine.IssueTaskStopped = func(eventID string) bool {
			records, _ := issueClaims.List()
			var latest localruntime.IssueClaimRecord
			for _, record := range records {
				if run := record.Run.Workflow; run != nil && run.EventID == eventID &&
					(latest.ID == "" || record.Run.GitHubIssue.Claim.Attempt > latest.Run.GitHubIssue.Claim.Attempt ||
						(record.Run.GitHubIssue.Claim.Attempt == latest.Run.GitHubIssue.Claim.Attempt && record.UpdatedAt.After(latest.UpdatedAt))) {
					latest = record
				}
			}
			return latest.Outcome == "stopped" && latest.TimeoutReason == ""
		}
		brokerStatus := workflowEngine.Status
		workflowEngine.Status = func(requestID string) workflow.Outcome {
			// The worker can emit a terminal task log just before saving its
			// review outcome. Prefer that outcome while the worker still owns it.
			if _, err := localTaskController.handleFor(requestID); err == nil {
				return workflow.Outcome{Status: "running"}
			}
			return brokerStatus(requestID)
		}
		uiServer.IssueClaims = issueClaims
		uiServer.DiagnoseIssueTimeout = func(record localruntime.IssueClaimRecord) error {
			return diagnostics.recordTimeout(record.TimeoutDiagnosticID(), record, nil)
		}
		uiServer.IssueRecovery = &cfg.IssueRecovery
		uiServer.IssueExternalPrerequisiteFromLogs = repairHistory.externalPrerequisiteFromLogs
		uiServer.IssueRepairs = repairHistory.store
		var issueMaintenanceMu sync.Mutex
		defer func() {
			stop()
			// Finish any deletion before releasing the runtime instance lock.
			issueMaintenanceMu.Lock()
			issueMaintenanceMu.Unlock()
		}()
		uiServer.MaintainIssueWorkspaces = func(ctx context.Context) {
			issueMaintenanceMu.Lock()
			defer issueMaintenanceMu.Unlock()
			if ctx.Err() != nil {
				return
			}
			stats, err := retainIssueEvidence(ctx, issueClaims, repairHistory.store, logRoot, workflowEngine, time.Now())
			if logErr := persistentLogs.maintainAggregate(maxAggregateLogSize); logErr != nil {
				err = errors.Join(err, fmt.Errorf("maintain aggregate log: %w", logErr))
			}
			if err != nil {
				daemonLogger("event=issue_workspace_cleanup status=warn action=retry_on_next_pass err=%q", err)
			}
			if stats.reclaimedBytes > 0 || stats.protected > 0 {
				daemonLogger("event=issue_workspace_cleanup status=ok reclaimed_bytes=%d protected_workspaces=%d", stats.reclaimedBytes, stats.protected)
			}
			if stats.reclaimedBytes > 0 {
				scheduler.RecheckQueue()
			}
		}
		uiServer.CheckIssueApprovalPolicy = func(checkCtx context.Context, runCfg config.Config) error {
			activeCfg, err := effectiveRuntimeConfig(cfg)
			if err != nil {
				return fmt.Errorf("load runtime config: %w", err)
			}
			runCfg, err = localruntime.ApplyBoundAgentRuntime(applyDefaultAgentRuntimeConfig(runCfg, activeCfg), activeCfg)
			if err != nil {
				return err
			}
			return checkRunApprovalPolicy(checkCtx, runner, runCfg)
		}
		uiServer.IssueReady = func(checkCtx context.Context) error {
			if err := signingSubmissionGate(checkCtx, cfg, runner); err != nil {
				return err
			}
			if authGate != nil {
				state, err := authGate.Status(checkCtx)
				if err != nil {
					return err
				}
				if state.Required && !state.Ready {
					return fmt.Errorf("agent auth required: %s", state.Message)
				}
			}
			return nil
		}
		wakeIssueRecovery = uiServer.WakeIssueRecovery
		verifyIssueOwnership = uiServer.ValidateIssueOwnership
		uiServer.Logf = daemonLogger
		uiServer.LoadLibraryTasks = func() ([]library.TaskSummary, error) {
			var catalog library.Catalog
			var err error
			if localruntime.ReadRuntimeConfigDefaultLibraryEnabled(cfg.RuntimeConfigPath) {
				catalog, err = library.LoadCustomizedCatalog(library.DefaultDir)
			} else {
				catalog, err = library.LoadCustomLibraryCatalog()
			}
			if err != nil {
				return nil, err
			}
			usage := localruntime.ReadRuntimeConfigLibraryTaskUsage(cfg.RuntimeConfigPath)
			return library.OrderSummariesByUsage(catalog.Summaries(), usage), nil
		}
		configureTaskCleanup(&uiServer, persistentLogs, localTaskController, scheduler.RecheckQueue)
		closeTask := uiServer.CloseTask
		uiServer.CloseTask = func(ctx context.Context, requestID string) error {
			return errors.Join(workflowEngine.ForgetInput(requestID), closeTask(ctx, requestID))
		}
		if authGate != nil {
			uiServer.AgentAuthStatus = func(ctx context.Context) (web.AgentAuthState, error) {
				state, err := authGate.Status(ctx)
				if err == nil && state.Harness == agentruntime.HarnessCodex {
					state.Capacity = codexCapacityMessage(cfg.Scheduler.MaxParallel, state.Ready)
				}
				return state, err
			}
			if diagnostics, ok := authGate.(interface {
				Diagnostics(context.Context) (web.AgentAuthDiagnostics, error)
			}); ok {
				uiServer.AgentAuthDiagnostics = diagnostics.Diagnostics
			}
			uiServer.StartAgentAuth = authGate.StartDeviceAuth
			uiServer.ReauthenticateAgent = authGate.Reauthenticate
			uiServer.VerifyAgentAuth = authGate.Verify
			if shouldEnableAgentAuthConfigure(runtimeCfg.Harness) {
				uiServer.ConfigureAgentAuth = authGate.Configure
			}
		}
		signing := signingSettings(cfg, runner)
		uiServer.CommitSigning = &signing
		uiServer.ReviewSettingsStatus = func(context.Context) (web.ReviewSettingsState, error) {
			return loadReviewSettingsState(cfg)
		}
		uiServer.ConfigureReviewSettings = func(_ context.Context, req web.ReviewSettingsRequest) (web.ReviewSettingsState, error) {
			return configureReviewSettings(cfg, req)
		}
		recordLibraryUsage := func(runCfg config.Config) {
			if strings.TrimSpace(runCfg.LibraryTaskName) == "" {
				return
			}
			if err := localruntime.IncrementRuntimeConfigLibraryTaskUsage(cfg.RuntimeConfigPath, cfg, runCfg.LibraryTaskName); err != nil {
				daemonLogger("library.usage status=warn task=%s err=%q", runCfg.LibraryTaskName, err)
			}
		}

		customLibrarySources := &localruntime.CustomLibrarySources{
			Path:   cfg.RuntimeConfigPath,
			Init:   cfg,
			Logf:   daemonLogger,
			Syncer: customlibrary.Syncer{Root: customlibrary.DefaultRoot, Runner: runner},
			OnChanged: func() {
				monitorBroker.NotifyCustomLibraryUpdated()
			},
		}
		uiServer.CustomLibrarySources = customLibrarySources
		go customLibrarySources.Run(ctx, time.Hour)
		uiServer.SubmitLocalPrompt = func(reqCtx context.Context, body []byte) (string, error) {
			runCfg, err := parseWorkflowOrSelection(body)
			if err != nil {
				return "", fmt.Errorf("invalid run config: %w", err)
			}
			recordLibraryUsage(runCfg)
			return enqueueLocalRun(reqCtx, runCfg, localSubmitSource, false)
		}
		uiServer.SubmitTaskRerun = taskRerunSubmitter(monitorBroker, localTaskController, workflowEngine, recordLibraryUsage, enqueueLocalRun)
		uiServer.ActiveTasks = localTaskController.ActiveTasks
		uiServer.ResolveTaskControls = localTaskController.Controls
		uiServer.PauseTask = func(_ context.Context, requestID string) error {
			if localTaskController.Controls(requestID).Pause {
				if err := persistIssueControl(issueClaims, requestID, "paused"); err != nil {
					return err
				}
			}
			if err := localTaskController.Pause(requestID); err != nil {
				return err
			}
			daemonLogger("task status=paused request_id=%s", requestID)
			return nil
		}
		uiServer.RunTask = func(_ context.Context, requestID string) error {
			if localTaskController.Controls(requestID).Run {
				if err := persistIssueControl(issueClaims, requestID, ""); err != nil {
					return err
				}
			}
			if err := localTaskController.Run(requestID); err != nil {
				return err
			}
			daemonLogger("task status=resumed request_id=%s", requestID)
			return nil
		}
		uiServer.ForceRunTask = func(_ context.Context, requestID string) error {
			if localTaskController.Controls(requestID).ForceRun {
				if err := persistIssueControl(issueClaims, requestID, ""); err != nil {
					return err
				}
			}
			if err := localTaskController.ForceRun(requestID); err != nil {
				return err
			}
			daemonLogger("task status=forced request_id=%s", requestID)
			return nil
		}
		uiServer.StopTask = func(_ context.Context, requestID string) error {
			// The worker publishes terminal status after recording workspace usage.
			return localTaskController.Stop(requestID)
		}
		uiServer.CancelMergedTask = localTaskController.CancelMergedTask
		if err := restoreFailedInputTasks(workflowEngine, monitorBroker); err != nil {
			daemonLogger("workflow status=warn action=restore_input_tasks err=%q", err)
		}
		diagnoseStandalone := func(record standaloneTaskLimit) error {
			var run config.Config
			var workflowErr error
			if json.Unmarshal(record.Run, &run) == nil && isAppWorkflowInput(run) && !run.Workflow.DetachedReview {
				workflowErr = workflowEngine.ExpireTask(run.Workflow.EventID, record.RequestID, record.Reason, record.StoppedAt)
			}
			return errors.Join(workflowErr, diagnostics.recordTimeout("timeout/task/"+record.RequestID, localruntime.IssueClaimRecord{}, record.TimeoutEvents))
		}
		pendingStandalone, err := restoreStandaloneTasks(logRoot, monitorBroker, diagnoseStandalone)
		if err != nil {
			daemonLogger("task_limit status=warn action=restore_tasks err=%q", err)
		}
		go func() {
			if err := uiServer.Run(ctx); err != nil {
				daemonLogger("localruntime.ui status=error err=%q", err)
			}
		}()
		select {
		case err := <-uiReady:
			if err != nil {
				writeStderrLine(logger, fmt.Sprintf("error: %v", err))
				return app.ExitPreflight
			}
			for _, pending := range pendingStandalone {
				pending.drain = drain
				go pending.run(ctx, monitorBroker, enqueueLocalRun, diagnoseStandalone, daemonLogger)
			}
			go workflowEngine.Run(ctx)
			daemonLogger("localruntime.ui status=ready url=%s", monitorURL(*uiListen))
		case <-ctx.Done():
			return app.ExitSuccess
		}
		prMonitor := &web.PRMergeMonitor{
			Drain:             drain,
			Cooldown:          githubCooldown,
			Runner:            runner,
			Broker:            monitorBroker,
			Logf:              daemonLogger,
			CleanupTask:       uiServer.CleanupMergedTask,
			MemoryPressure:    memoryPressure,
			RepositoryAllowed: uiServer.RepositoryAllowed,
			RecordIssueMerge:  uiServer.RecordMonitoredIssueMerge,
		}
		go func() {
			if err := prMonitor.Run(ctx); err != nil {
				daemonLogger("localruntime.ui status=warn event=pr_monitor err=%q", err)
			}
		}()
	}

	maybeStartAgentAuth(ctx, runtimeCfg, authGate, daemonLogger)
	runBootDiagnostics(ctx, runner, daemonLogger, cfg)
	<-ctx.Done()
	return app.ExitSuccess
}

func loadServerBootConfig(initPath, configPath string) (localruntime.InitConfig, int, error) {
	initPath = strings.TrimSpace(initPath)
	configPath = strings.TrimSpace(configPath)

	if initPath != "" && configPath != "" {
		return localruntime.InitConfig{}, app.ExitUsage, fmt.Errorf("provide only one of --init or --config")
	}

	if configPath != "" {
		return finalizeServerBootConfig(loadServerBootRuntimeConfigOrDefault(configPath))
	}

	if initPath != "" {
		cfg, err := localruntime.LoadInit(initPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				runtimePath := localruntime.ResolveRuntimeConfigPath(initPath)
				runtimeCfg, runtimeErr := localruntime.LoadRuntimeConfig(runtimePath)
				if runtimeErr == nil {
					cfg := runtimeCfg.Init()
					cfg.RuntimeConfigPath = runtimeCfg.RuntimeConfigPath
					return finalizeServerBootConfig(cfg, app.ExitSuccess, nil)
				}
				return finalizeServerBootConfig(loadServerBootRuntimeConfigOrDefault(runtimePath))
			}
			return localruntime.InitConfig{}, app.ExitConfig, fmt.Errorf("init config error: %w", err)
		}
		cfg.RuntimeConfigPath = localruntime.ResolveRuntimeConfigPath(initPath)
		cfg.LogLevel = configuredLogLevel(cfg.LogLevel, cfg.RuntimeConfigPath)
		return finalizeServerBootConfig(cfg, app.ExitSuccess, nil)
	}

	return finalizeServerBootConfig(loadServerBootRuntimeConfigOrDefault(""))
}

func loadServerBootRuntimeConfigOrDefault(path string) (localruntime.InitConfig, int, error) {
	runtimeCfg, err := localruntime.LoadRuntimeConfig(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return localruntime.InitConfig{}, app.ExitConfig, err
		}
		resolvedPath := strings.TrimSpace(path)
		if resolvedPath == "" {
			resolvedPath = localruntime.ResolveRuntimeConfigPath("")
		}
		return defaultServerBootConfig(resolvedPath)
	}

	cfg := runtimeCfg.Init()
	cfg.RuntimeConfigPath = runtimeCfg.RuntimeConfigPath
	return cfg, app.ExitSuccess, nil
}

func finalizeServerBootConfig(cfg localruntime.InitConfig, exitCode int, err error) (localruntime.InitConfig, int, error) {
	if err != nil {
		return cfg, exitCode, err
	}
	if token := githubTokenFromEnv(); token != "" {
		cfg.GitHubToken = token
		if err := localruntime.SaveRuntimeConfigGitHubToken(cfg.RuntimeConfigPath, cfg, token); err != nil {
			return cfg, app.ExitConfig, err
		}
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return cfg, app.ExitConfig, err
	}
	return cfg, exitCode, nil
}

func githubTokenFromEnv() string {
	return configuredGitHubTokenFromEnv()
}

func configuredGitHubTokenFromEnv() string {
	if token := strings.TrimSpace(os.Getenv("GH_TOKEN")); token != "" {
		return token
	}
	if token := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); token != "" {
		return token
	}
	return malformedDockerComposeGitHubTokenFromEnv()
}

func malformedDockerComposeGitHubTokenFromEnv() string {
	return malformedDockerComposeEnvValue("GH_TOKEN", "GITHUB_TOKEN")
}

func malformedDockerComposeEnvValue(names ...string) string {
	for _, entry := range os.Environ() {
		for _, name := range names {
			prefix := name + ":"
			if !strings.HasPrefix(entry, prefix) {
				continue
			}
			token := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(entry, prefix), "="))
			if token != "" {
				return token
			}
		}
	}
	return ""
}

func configuredLogLevel(preferred, runtimeConfigPath string) string {
	level := localruntime.NormalizeLogLevel(preferred)
	if level == "" {
		level = localruntime.DefaultLogLevel
	}

	runtimeConfigPath = strings.TrimSpace(runtimeConfigPath)
	if runtimeConfigPath == "" {
		return level
	}

	configured := localruntime.NormalizeLogLevel(localruntime.ReadRuntimeConfigString(runtimeConfigPath, "log_level", "logLevel", "LOG_LEVEL"))
	if configured != "" {
		return configured
	}

	if runtimeCfg, err := localruntime.LoadRuntimeConfig(runtimeConfigPath); err == nil {
		if configured = localruntime.NormalizeLogLevel(runtimeCfg.LogLevel); configured != "" {
			return configured
		}
	}

	return level
}

func defaultServerBootConfig(runtimeConfigPath string) (localruntime.InitConfig, int, error) {
	cfg := localruntime.InitConfig{
		RuntimeConfigPath: strings.TrimSpace(runtimeConfigPath),
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return localruntime.InitConfig{}, app.ExitConfig, fmt.Errorf("init config error: %w", err)
	}
	return cfg, app.ExitSuccess, nil
}

type runtimeLogRouter struct {
	logger *terminalLogger
	broker *web.Broker
	level  localruntime.LogLevel
}

func newRuntimeLogRouter(logger *terminalLogger, broker *web.Broker, level localruntime.LogLevel) runtimeLogRouter {
	return runtimeLogRouter{
		logger: logger,
		broker: broker,
		level:  level,
	}
}

func (r runtimeLogRouter) Printf(format string, args ...any) {
	r.Log(strings.TrimSpace(fmt.Sprintf(format, args...)))
}

func (r runtimeLogRouter) Log(line string) {
	r.log(line, false)
}

func (r runtimeLogRouter) log(line string, admittedRetry bool) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}

	if strings.HasPrefix(line, "task_timing ") {
		if r.logger != nil {
			r.logger.Capture(line)
		}
		if r.broker != nil {
			r.broker.IngestLog(line)
		}
		return
	}

	if r.broker != nil {
		if admittedRetry {
			r.broker.BeginTaskRetry(line)
		} else {
			r.broker.IngestLog(line)
		}
	}

	eventLevel := classifyRuntimeLogLine(line)
	if !r.level.Allows(eventLevel) {
		if r.logger != nil {
			// Keep filtered lines in the task mirror for follow-up diagnostics.
			r.logger.Capture(line)
		}
		return
	}

	if r.logger != nil {
		r.logger.Print(line)
	}
}

func classifyRuntimeLogLine(line string) localruntime.LogLevel {
	line = strings.TrimSpace(line)
	if line == "" {
		return localruntime.LogLevelInfo
	}

	lowerLine := strings.ToLower(line)
	if strings.HasPrefix(lowerLine, "error:") {
		return localruntime.LogLevelError
	}
	if strings.HasPrefix(lowerLine, "warn:") {
		return localruntime.LogLevelWarn
	}
	if strings.HasPrefix(line, "debug ") {
		return localruntime.LogLevelDebug
	}

	fields := parseSimpleKVFields(line)
	status := strings.ToLower(strings.TrimSpace(fields["status"]))
	switch status {
	case "error", "failed", "invalid":
		return localruntime.LogLevelError
	case "warn":
		return localruntime.LogLevelWarn
	case "running":
		return localruntime.LogLevelDebug
	}

	if shouldClassifyRuntimeDebugLine(line, lowerLine, fields, status) {
		return localruntime.LogLevelDebug
	}

	return localruntime.LogLevelInfo
}

func shouldClassifyRuntimeDebugLine(line, lowerLine string, fields map[string]string, status string) bool {
	if isDebugCommandLogLine(line, fields) {
		return true
	}
	if strings.TrimSpace(fields["stage"]) != "" {
		return true
	}
	if strings.HasPrefix(lowerLine, "task status=") && isDebugTaskStatus(status) {
		return true
	}
	return false
}

func isDebugTaskStatus(status string) bool {
	switch strings.TrimSpace(status) {
	case "start", "ack", "queued", "duplicate", "paused", "resumed", "forced", "running":
		return true
	default:
		return false
	}
}
func isDebugCommandLogLine(line string, fields map[string]string) bool {
	if len(fields) == 0 {
		return false
	}
	phase := strings.TrimSpace(fields["phase"])
	if phase == "" {
		return false
	}
	return strings.HasPrefix(line, "cmd ") || strings.Contains(line, " cmd ")
}

func writeStdoutLine(logger *terminalLogger, line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	fmt.Fprintln(os.Stdout, line)
	if logger != nil {
		logger.Capture(line)
	}
}

func writeStderrLine(logger *terminalLogger, line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	fmt.Fprintln(os.Stderr, line)
	if logger != nil {
		logger.Capture(line)
	}
}

type localTaskOutcome struct {
	State  string
	Result app.Result
}

type localTaskAdmission struct {
	SigningSnapshot *gitsigning.Snapshot
	Release         func()
	SigningErr      error
	AcquireErr      error
}

func (a localTaskAdmission) startWorker(d *restart.Drain) func() {
	done := d.Begin("worker")
	if done == nil {
		a.Release()
	}
	return done
}

func prepareLocalTaskAdmission(
	ctx context.Context,
	taskHandle *localTaskHandle,
	loadSigning func(context.Context) (*gitsigning.Snapshot, error),
	tryLoadSigning func(context.Context, *gitsigning.Snapshot) (*gitsigning.Snapshot, bool, error),
	acquire func() (func(), error),
) localTaskAdmission {
	for {
		snapshot, err := validatedSigningSnapshotForTask(ctx, taskHandle, loadSigning)
		if err != nil {
			return localTaskAdmission{SigningErr: err}
		}
		release, err := acquire()
		if err != nil {
			return localTaskAdmission{
				SigningSnapshot: snapshot,
				Release:         release,
				AcquireErr:      err,
			}
		}
		if taskHandle != nil && (taskHandle.IsPaused() || taskHandle.IsStopped()) {
			release()
			continue
		}
		snapshot, ready, err := tryLoadSigning(ctx, snapshot)
		if err != nil {
			release()
			return localTaskAdmission{SigningErr: err}
		}
		if !ready {
			release()
			continue
		}
		if taskHandle != nil && (taskHandle.IsPaused() || taskHandle.IsStopped()) {
			release()
			continue
		}
		return localTaskAdmission{
			SigningSnapshot: snapshot,
			Release:         release,
		}
	}
}

func validatedSigningSnapshotForTask(
	ctx context.Context,
	taskHandle *localTaskHandle,
	load func(context.Context) (*gitsigning.Snapshot, error),
) (*gitsigning.Snapshot, error) {
	for {
		if taskHandle != nil {
			if err := taskHandle.WaitUntilRunnable(ctx); err != nil {
				return nil, err
			}
		}
		snapshot, err := load(ctx)
		if err != nil {
			return nil, err
		}
		if taskHandle == nil {
			return snapshot, nil
		}
		if taskHandle.IsStopped() {
			return nil, errTaskStoppedByOperator
		}
		if !taskHandle.IsPaused() {
			return snapshot, nil
		}
		if err := taskHandle.WaitUntilRunnable(ctx); err != nil {
			return nil, err
		}
	}
}

func waitForLocalTaskAdmission(ctx context.Context, handle *localTaskHandle, cooldown *githubutil.Cooldown, lease *taskWorkspaceLease) error {
	waiting := false
	for {
		if handle != nil {
			if err := handle.WaitUntilRunnable(ctx); err != nil {
				return err
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		until := cooldown.RetryAt()
		if until.IsZero() {
			if waiting {
				lease.reportState("queued")
			}
			return nil
		}
		if !waiting {
			waiting = true
			lease.reportState("waiting_for_github")
			defer tasktiming.Enter(ctx, tasktiming.GitHub)()
		}
		if err := cooldown.Wait(ctx, until); err != nil {
			return err
		}
	}
}

type githubCooldownContextKey struct{}

type appReviewStateKey struct{}

type appReviewState struct {
	dir      string
	recordPR func(string) error
}

func runLocalTask(
	ctx context.Context,
	runner execx.Runner,
	logf func(string, ...any),
	source string,
	requestID string,
	runCfg config.Config,
	finalReviewPasses int,
	taskHandle *localTaskHandle,
	signingSnapshot *gitsigning.Snapshot,
	broker *web.Broker,
	taskWorkspace workspace.Manager,
	recordDiskUsage func(string),
	canRetryWorkspace bool,
) localTaskOutcome {
	taskCtx := ctx
	logf(
		"task status=start request_id=%s skill=local repo=%s repos=%s explicit_terminal=true",
		requestID,
		runCfg.RepoURL,
		strings.Join(runCfg.RepoList(), ","),
	)

	h := app.New(runner)
	h.Workspace = taskWorkspace
	if reviewState, ok := ctx.Value(appReviewStateKey{}).(appReviewState); ok {
		h.AppReviewStateDir = reviewState.dir
		h.OnAppPRPublished = reviewState.recordPR
	}
	if taskHandle != nil {
		h.WaitForGitHubPoll = taskHandle.WaitUntilRunnable
		h.TaskPaused = taskHandle.IsPaused
	}
	lease, _ := ctx.Value(taskWorkspaceLeaseKey{}).(*taskWorkspaceLease)
	if lease != nil {
		h.CheckTimings = lease.timings
		h.ReleaseWorkspace = lease.pollGitHub
		h.AcquireWorkspace = lease.acquire
		h.OnCodexSessionWait = func() func() {
			lease.yield("waiting_for_codex_session")
			return func() {}
		}
		h.OnWorkspace = func(dir string) {
			lease.disk.ExistingDir = dir
			lease.disk.Workspace.Root = filepath.Dir(dir)
		}
	}
	if cooldown, ok := ctx.Value(githubCooldownContextKey{}).(*githubutil.Cooldown); ok {
		h.GitHubCooldown = cooldown
		h.WaitForGitHub = true
	}
	checkoutComplete := false
	h.OnCheckout = func() { checkoutComplete = true }
	if broker != nil {
		h.SaveWorkflowPRResume = func(url string) error {
			policy := *runCfg.Workflow
			policy.ResumePRURL = url
			saved := runCfg
			saved.Workflow = &policy
			body, err := json.Marshal(saved)
			if err == nil {
				broker.RecordTaskRunConfig(requestID, body)
			}
			return err
		}
		h.OnPRTitle = func(url, title string) {
			broker.RecordTaskPRTitle(requestID, url, title)
		}
		h.OnPRCreated = func(url, title string) {
			broker.RecordCreatedTaskPRTitle(requestID, url, title)
		}
	}
	h.FinalReviewPasses = finalReviewPasses
	h.Signing = signingSnapshot
	var candidateWorkspace string
	if repairWork, ok := ctx.Value(issueRepairContextKey{}).(*issueRepairWork); ok {
		repairCtx, cancel := context.WithCancelCause(ctx)
		watchdog := localruntime.NewStepWatchdog(time.Duration(repairWork.queue.policy.Defaults().StepTimeoutSeconds)*time.Second, cancel)
		ctx = repairCtx
		defer func() { watchdog.Close(); cancel(nil) }()
		h.OnStep = func(step string) { watchdog.Advance(step) }
		pauseWatchdogDuringTaskWaits(&h, watchdog)
		candidateWorkspace = repairWork.workspaceDir()
		h.Workspace.Root = filepath.Dir(candidateWorkspace)
		h.Workspace.NewGUID = func() string { return repairWork.record.ID }
	}
	if issueWork, ok := ctx.Value(issueExecutionContextKey{}).(*issueExecution); ok {
		candidateWorkspace = issueWork.record.WorkspaceDir
		var finish func()
		ctx, finish = issueWork.configure(ctx, &h)
		defer finish()
	}
	if lease != nil {
		lease.onState = h.OnTaskState
		h.OnTaskState = lease.reportState
		if lease.release == nil {
			lease.pollGitHub()
		} else {
			lease.reportState("running")
		}
	}
	if recordDiskUsage != nil && candidateWorkspace != "" {
		// A retained workspace can contain tool state from earlier attempts.
		// Only a fresh workspace yields an independent size measurement.
		if _, err := os.Lstat(candidateWorkspace); !errors.Is(err, os.ErrNotExist) {
			recordDiskUsage = nil
		}
	}
	h.Logf = func(format string, args ...any) {
		line := fmt.Sprintf(format, args...)
		logf("task request_id=%s %s", requestID, line)
	}

	res := h.Run(ctx, runCfg)
	tasktiming.Set(ctx, tasktiming.App)
	issueWork, issue := ctx.Value(issueExecutionContextKey{}).(*issueExecution)
	if ctx.Err() == nil && !issue && res.ExitCode == app.ExitWorkspace && res.WorkspaceDir == "" &&
		(canRetryWorkspace || workspace.IsDiskFull(res.Err)) {
		return localTaskOutcome{State: "retry_workspace", Result: res}
	}
	if ctx.Err() == nil && !issue && canRetryWorkspace && res.ExitCode == app.ExitClone && workspace.IsDiskFull(res.Err) {
		// Only fresh checkouts can move volumes. Retained issue workspaces
		// are pinned to their root and must preserve their existing work.
		if _, repair := ctx.Value(issueRepairContextKey{}).(*issueRepairWork); !repair {
			removed, err := removeManagedWorkspaceDir(res.WorkspaceDir)
			if err == nil && removed {
				return localTaskOutcome{State: "retry_workspace", Result: res}
			}
		}
	}
	taskHandle.BeginFinalization()
	if res.Err != nil && context.Cause(ctx) != nil {
		res.Err = errors.Join(res.Err, context.Cause(ctx))
	}
	if taskHandle.IsStopped() && !res.PRAlreadyMerged {
		stopErr := context.Cause(ctx)
		if stopErr == nil {
			stopErr = errTaskStoppedByOperator
		}
		if res.Err == nil {
			res.Err = stopErr
		}
		logf(
			"task status=stopped request_id=%s exit_code=%d workspace=%s branch=%s pr_url=%s pr_urls=%s err=%q",
			requestID,
			res.ExitCode,
			res.WorkspaceDir,
			res.Branch,
			res.PRURL,
			joinAllPRURLs(res.RepoResults),
			stopErr,
		)
		return localTaskOutcome{State: "stopped", Result: res}
	}
	var stepTimeout *localruntime.StepTimeoutError
	if issue && errors.As(context.Cause(ctx), &stepTimeout) && stepTimeout.Step == "checks" {
		res.Err = errors.Join(app.ErrChecksUnavailable, res.Err)
	}
	if res.Err == nil {
		if failureResult, failed := localNoChangesFailureResult(source, res, runCfg); failed {
			res = failureResult
		}
	}
	if checkoutComplete && recordDiskUsage != nil && res.Err == nil && res.ExitCode == app.ExitSuccess && ctx.Err() == nil && !taskHandle.IsStopped() {
		recordDiskUsage(res.WorkspaceDir)
	}
	return classifyLocalTaskResult(taskCtx, issueWork, requestID, res, logf)
}

func classifyLocalTaskResult(ctx context.Context, issueWork *issueExecution, requestID string, res app.Result, logf func(string, ...any)) localTaskOutcome {
	var rate *githubutil.RateLimitError
	if issueWork != nil && ctx.Err() == nil {
		prURL := stringsx.FirstNonEmpty(res.PRURL, issueWork.record.PRURL)
		if errors.As(res.Err, &rate) || (prURL != "" && errors.Is(res.Err, app.ErrChecksUnavailable)) {
			res.PRURL = prURL
			logf("task status=queued request_id=%s action=wait_for_github_checks pr_url=%s", requestID, res.PRURL)
			return localTaskOutcome{State: localruntime.IssueChecksPending, Result: res}
		}
	}
	if res.Err != nil {
		return localTaskOutcome{State: "error", Result: res}
	}
	if res.NoChanges && !resultHasPR(res) {
		logf(
			"task status=no_changes request_id=%s workspace=%s branch=%s pr_url=%s pr_urls=%s",
			requestID,
			res.WorkspaceDir,
			res.Branch,
			res.PRURL,
			joinAllPRURLs(res.RepoResults),
		)
		return localTaskOutcome{State: "no_changes", Result: res}
	}
	logf(
		"task status=completed request_id=%s workspace=%s branch=%s pr_url=%s pr_urls=%s changed_repos=%d",
		requestID,
		res.WorkspaceDir,
		res.Branch,
		res.PRURL,
		completedPRURLs(res),
		countChangedRepos(res.RepoResults),
	)
	return localTaskOutcome{State: "completed", Result: res}
}

// cleanupTaskWorkspaceOnCompletion releases managed task workspaces after the
// task and any failure-follow-up submissions have reached a terminal result.
// Task logs are stored separately and remain available for diagnosis/reruns.
func cleanupTaskWorkspaceOnCompletion(requestID string, result app.Result, logf func(string, ...any)) {
	workspaceDir := strings.TrimSpace(result.WorkspaceDir)
	if workspaceDir == "" {
		return
	}
	removed, err := removeManagedWorkspaceDir(workspaceDir)
	switch {
	case err != nil:
		logf("task status=warn action=task_completion_workspace_cleanup request_id=%s workspace_dir=%s err=%q", requestID, workspaceDir, err)
	case removed:
		logf("task status=ok action=task_completion_workspace_cleanup request_id=%s workspace_dir=%s", requestID, workspaceDir)
	default:
		logf("task status=warn action=skip_unmanaged_workspace_cleanup request_id=%s workspace_dir=%s", requestID, workspaceDir)
	}
}

func failureFollowUpRunConfig(
	failedRequestID string,
	failedResult app.Result,
	failedRunCfg config.Config,
	logRoot string,
) config.Config {
	return failureFollowUpRunConfigWithContext(failedRequestID, failedResult, failedRunCfg, logRoot, failureFollowUpFailureContext(failedResult, failedRunCfg))
}

func failureFollowUpRunConfigWithContext(
	failedRequestID string,
	failedResult app.Result,
	failedRunCfg config.Config,
	logRoot string,
	failureContext string,
) config.Config {
	logPaths := followUpTaskLogPaths(logRoot, failedRequestID)
	baseBranch, targetSubdir := failurefollowup.FollowUpTargeting(
		failedRunCfg.BaseBranch,
		failedRunCfg.TargetSubdir,
		failedResult.Branch,
	)
	return config.Config{
		Repos:        failureFollowUpRepos(failedResult, failedRunCfg),
		BaseBranch:   baseBranch,
		TargetSubdir: targetSubdir,
		Prompt:       failureFollowUpPromptWithContext(logPaths, failureContext),
	}
}

func unexpectedNoChangesFollowUpRunConfig(
	requestID string,
	result app.Result,
	runCfg config.Config,
	logRoot string,
) config.Config {
	runCfg.ApplyDefaults()
	logPaths := existingPaths(followUpTaskLogPaths(logRoot, requestID))
	baseBranch, targetSubdir := failurefollowup.FollowUpTargeting(
		runCfg.BaseBranch,
		runCfg.TargetSubdir,
		result.Branch,
	)
	return config.Config{
		Repos:        unexpectedNoChangesFollowUpRepos(runCfg),
		BaseBranch:   baseBranch,
		TargetSubdir: targetSubdir,
		Prompt:       unexpectedNoChangesFollowUpPrompt(logPaths, requestID, result, runCfg),
	}
}

func shouldQueueFailureFollowUp(source string, failedResult app.Result) (bool, string) {
	if workspace.IsDiskFull(failedResult.Err) || errors.Is(failedResult.Err, workspace.ErrUnsuitableStorage) {
		return false, "workspace storage requires operator recovery"
	}
	if errors.Is(failedResult.Err, app.ErrPRFeedbackTarget) {
		return false, "PR feedback requires the original pull request target"
	}
	if errors.Is(failedResult.Err, gitsigning.ErrSetup) {
		return false, "commit signing requires configuration in Settings"
	}
	source = strings.TrimSpace(source)
	if errors.Is(failedResult.Err, agentruntime.ErrClaudeAuthRequired) {
		return false, "agent authentication requires user sign-in"
	}
	if failedResult.Err == nil {
		return false, "failed task did not include an error"
	}
	if errors.Is(failedResult.Err, agentruntime.ErrPromptImagesUnsupported) {
		return false, "prompt images are unsupported for the configured harness"
	}
	if source == failureFollowUpSource || source == noChangesEscalationSource {
		return false, "run is already a failure follow-up"
	}
	if reason := failurefollowup.NonRemediableFailureReason(failedResult.Err); reason != "" {
		return false, "failure is not remediable by code changes: " + reason
	}
	return true, ""
}

func shouldQueueFailureRerun(source string, failedResult app.Result) (bool, string) {
	if errors.Is(failedResult.Err, gitsigning.ErrSetup) {
		return false, "commit signing requires configuration in Settings"
	}
	source = strings.TrimSpace(source)
	if failedResult.Err == nil {
		return false, "failed task did not include an error"
	}
	if errors.Is(failedResult.Err, agentruntime.ErrPromptImagesUnsupported) {
		return false, "prompt images are unsupported for the configured harness"
	}
	switch source {
	case failureFollowUpSource, noChangesEscalationSource:
		return false, "run is already a failure follow-up"
	case rerunSource:
		return false, "run is already a failure rerun"
	}
	return false, automaticFailureRerunDisabledReason
}

type localRunEnqueueFunc func(context.Context, config.Config, bool, string, bool) (string, error)

func enqueueFailureRerun(ctx context.Context, enqueue localRunEnqueueFunc, failedRunCfg config.Config) (string, error) {
	if enqueue == nil {
		return "", fmt.Errorf("local run enqueuer is required")
	}
	// The failed run still owns the dedupe key until its goroutine unwinds, so
	// the required one-time rerun must bypass duplicate suppression.
	return enqueue(ctx, failedRunCfg, false, rerunSource, true)
}

func shouldQueueUnexpectedNoChangesFollowUp(result app.Result, runCfg config.Config) (bool, string) {
	if !result.NoChanges {
		return false, "task did not complete with no changes"
	}
	if strings.TrimSpace(joinAllPRURLs(result.RepoResults)) != "" || strings.TrimSpace(result.PRURL) != "" {
		return false, "task already has a pull request"
	}
	if result.NoChangeEvidence {
		return false, "agent cited concrete evidence that no repository changes are required"
	}
	if !runRequestsRepositoryChange(runCfg) {
		return false, "original prompt does not clearly require repository changes"
	}
	return true, ""
}

func shouldQueueUnexpectedNoChangesFollowUpWithLogs(result app.Result, runCfg config.Config, logPaths []string) (bool, string) {
	return shouldQueueUnexpectedNoChangesFollowUp(result, runCfg)
}

func shouldEscalateNoChangesFollowUp(source string, result app.Result, runCfg config.Config) (bool, string) {
	if strings.TrimSpace(source) != noChangesFollowUpSource {
		return false, "run is not a no-changes follow-up"
	}
	if !result.NoChanges {
		return false, "follow-up did not complete as no_changes"
	}
	if strings.TrimSpace(joinAllPRURLs(result.RepoResults)) != "" || strings.TrimSpace(result.PRURL) != "" {
		return false, "task already has a pull request"
	}
	if result.NoChangeEvidence {
		return false, "agent cited concrete evidence that no repository changes are required"
	}
	if !runRequestsRepositoryChange(runCfg) {
		return false, "original prompt does not clearly request repository changes"
	}
	return true, ""
}

func shouldEscalateNoChangesFollowUpWithLogs(source string, result app.Result, runCfg config.Config, logPaths []string) (bool, string) {
	return shouldEscalateNoChangesFollowUp(source, result, runCfg)
}

func localNoChangesFailureResult(source string, result app.Result, runCfg config.Config) (app.Result, bool) {
	if !result.NoChanges {
		return app.Result{}, false
	}
	if strings.TrimSpace(joinAllPRURLs(result.RepoResults)) != "" || strings.TrimSpace(result.PRURL) != "" {
		return app.Result{}, false
	}
	if result.NoChangeEvidence {
		return app.Result{}, false
	}
	if !runRequestsRepositoryChange(runCfg) {
		return app.Result{}, false
	}

	detail := noChangesFailureDetail(source)
	failed := result
	if failed.ExitCode == app.ExitSuccess {
		failed.ExitCode = app.ExitCodex
	}
	failed.Err = errors.New(detail)
	return failed, true
}

func noChangesFailureDetail(source string) string {
	rootCauses := "Root causes: no tracked file changes; no pull request URL; prompt requested repository changes; no concrete repository evidence justified a no-op."
	detail := "task completed with no file changes and no pull request even though the prompt appears to require repository changes"
	switch strings.TrimSpace(source) {
	case noChangesFollowUpSource:
		detail = "no-changes follow-up completed with no file changes and no pull request, without concrete evidence that no agent_00 change is required"
	case noChangesEscalationSource:
		detail = "no-changes escalation completed with no file changes and no pull request, without concrete evidence that no agent_00 change is required"
	}
	return detail + ". " + rootCauses
}

func failureFollowUpRepos(_ app.Result, _ config.Config) []string {
	if repo := strings.TrimSpace(failurefollowup.FollowUpRepositoryURL); repo != "" {
		return []string{repo}
	}
	return nil
}

func unexpectedNoChangesFollowUpRepos(runCfg config.Config) []string {
	return failureFollowUpRepos(app.Result{}, runCfg)
}

// unexpectedNoChangesFollowUpPrompt runs against agent_00, so it carries only
// the agent_00-local request id. The prior run's workspace path, branch slug,
// repository URLs, and target subdirectory describe the customer's task and
// repository and stay out of the prompt and the pull request body.
func unexpectedNoChangesFollowUpPrompt(logPaths []string, requestID string, _ app.Result, runCfg config.Config) string {
	const requiredPrompt = "Review the previous local task logs first. The prior run completed with no file changes and no pull request, which is unexpected for this task. Identify every root cause behind the no-change result, fix the underlying agent_00 application issue in this repository, validate locally where possible, and summarize the verified results. The original task prompt is withheld and is not supplied here; do not reconstruct it, ask for it, or implement the product change it requested unless that change is required to fix agent_00 failure handling. Only return a no-op if you can cite concrete repository evidence that no agent_00 change is required; otherwise produce the smallest correct diff or return an explicit failure with blocker details."

	var contextLines []string
	if requestID = strings.TrimSpace(requestID); requestID != "" {
		contextLines = append(contextLines, fmt.Sprintf("- request_id=%s", requestID))
	}

	var contextBlock strings.Builder
	if len(contextLines) > 0 {
		contextBlock.WriteString("Observed no-change context:\n")
		contextBlock.WriteString(strings.Join(contextLines, "\n"))
	}
	if notice := failurefollowup.RedactTaskPrompt(runCfg.Prompt); notice != "" {
		if contextBlock.Len() > 0 {
			contextBlock.WriteString("\n\n")
		}
		contextBlock.WriteString(notice)
	}

	return failurefollowup.ComposePrompt(
		requiredPrompt,
		logPaths,
		nil,
		"No local task log path was captured before the task completed without changes. Review the task history and runtime logs first.",
		contextBlock.String(),
	)
}

func escalatedNoChangesFollowUpRunConfig(
	requestID string,
	result app.Result,
	runCfg config.Config,
	logRoot string,
) config.Config {
	runCfg.ApplyDefaults()
	logPaths := existingPaths(followUpTaskLogPaths(logRoot, requestID))
	baseBranch, targetSubdir := failurefollowup.FollowUpTargeting(
		runCfg.BaseBranch,
		runCfg.TargetSubdir,
		result.Branch,
	)
	return config.Config{
		Repos:        unexpectedNoChangesFollowUpRepos(runCfg),
		BaseBranch:   baseBranch,
		TargetSubdir: targetSubdir,
		Prompt:       escalatedNoChangesFollowUpPrompt(logPaths, requestID, result, runCfg),
	}
}

// escalatedNoChangesFollowUpPrompt runs against agent_00 and follows the same
// rule as unexpectedNoChangesFollowUpPrompt: only the agent_00-local request id
// may describe the prior run.
func escalatedNoChangesFollowUpPrompt(logPaths []string, requestID string, _ app.Result, runCfg config.Config) string {
	const requiredPrompt = "Review the previous local task logs first. The original task and the no-changes follow-up both completed without file changes or a pull request. For this escalation, fix the underlying agent_00 application issue in this repository. The original task prompt is withheld and is not supplied here; do not reconstruct it, ask for it, or implement the product change it requested unless that change is required to fix agent_00 failure handling. Do not return another no-op unless you can cite exact file paths and concrete repository evidence proving no agent_00 change is required. If a real diff is blocked, return an explicit failure with the precise blocker details instead of another ambiguous no-op."

	var contextLines []string
	if requestID = strings.TrimSpace(requestID); requestID != "" {
		contextLines = append(contextLines, fmt.Sprintf("- request_id=%s", requestID))
	}

	var contextBlock strings.Builder
	if len(contextLines) > 0 {
		contextBlock.WriteString("Observed repeated no-change context:\n")
		contextBlock.WriteString(strings.Join(contextLines, "\n"))
	}
	if notice := failurefollowup.RedactTaskPrompt(runCfg.Prompt); notice != "" {
		if contextBlock.Len() > 0 {
			contextBlock.WriteString("\n\n")
		}
		contextBlock.WriteString(notice)
	}

	return failurefollowup.ComposePrompt(
		requiredPrompt,
		logPaths,
		nil,
		"No local task log path was captured before repeated no-change completions. Review the task history and runtime logs first.",
		contextBlock.String(),
	)
}

func runRequestsRepositoryChange(cfg config.Config) bool {
	task := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(cfg.LibraryTaskName)), "_", "-")
	if cfg.Review != nil || task == "code-review" {
		return false
	}
	return promptRequestsRepositoryChange(cfg.Prompt)
}

func promptRequestsRepositoryChange(prompt string) bool {
	text := strings.ToLower(strings.TrimSpace(prompt))
	if text == "" {
		return true
	}
	if isPlaceholderPrompt(text) {
		return false
	}
	// Scope declarations take precedence over incidental verbs in review
	// instructions (e.g. "issues the author can fix" or "remove other headings").
	// Restrict this to the opening paragraph so quoted review prompts in repair
	// follow-ups do not turn implementation tasks into successful no-ops.
	opening, _, _ := strings.Cut(text, "\n\n")
	opening = promptPhraseText(opening)
	for _, scope := range []string{"review only task", "read only task", "investigation only task", "analysis only task"} {
		if strings.HasPrefix(opening, " "+scope+" ") || promptPhraseTextContains(opening, "this is a "+scope) {
			return false
		}
	}

	if strings.Contains(text, "?") {
		questionPrefixes := []string{"what ", "why ", "how ", "when ", "where ", "who "}
		for _, prefix := range questionPrefixes {
			if strings.HasPrefix(text, prefix) {
				return false
			}
		}
	}

	if promptAllowsSuccessfulNoOp(text) {
		return false
	}

	changeMarkers := []string{
		"fix", "change", "update", "modify", "refactor", "add", "remove", "create",
		"implement", "make", "rename", "replace", "convert", "style", "color",
		"pink", "build", "ship", "wire", "hook up", "repair",
	}
	for _, marker := range changeMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}

	readOnlyMarkers := []string{
		"review", "investigate", "analysis", "analyze", "summarize", "summary",
		"explain", "inspect", "read", "show", "list", "find", "compare", "audit",
		"why", "what", "how",
	}
	for _, marker := range readOnlyMarkers {
		if strings.Contains(text, marker) {
			return false
		}
	}

	if strings.Contains(text, "?") {
		return false
	}
	return true
}

// isPlaceholderPrompt reports whether text is a bare connectivity/smoke-test
// prompt (e.g. "test", "ping") with no actionable content, as opposed to a
// genuine request that simply avoided the known marker words. Such prompts
// cannot be satisfied with a real diff, so they must not be treated as
// requiring a repository change.
func isPlaceholderPrompt(text string) bool {
	if len(strings.Fields(text)) > 2 {
		return false
	}
	switch strings.Trim(text, ".!? ") {
	case "test", "testing", "ping", "hello", "hi", "hey", "noop", "no-op", "sample", "example", "placeholder":
		return true
	}
	return false
}

func promptAllowsSuccessfulNoOp(text string) bool {
	text = strings.ToLower(strings.TrimSpace(text))
	if text == "" {
		return false
	}
	phraseText := promptPhraseText(text)
	if promptExplicitlyAllowsNoChanges(phraseText) {
		return true
	}

	strongChangeMarkers := []string{
		"fix", "implement", "add", "remove", "create", "replace", "rename",
		"refactor", "repair", "build", "ship", "wire", "hook up",
		"change the", "change this", "modify", "update", "make the",
	}
	for _, marker := range strongChangeMarkers {
		if promptPhraseTextContains(phraseText, marker) {
			return false
		}
	}

	verificationMarkers := []string{
		"make sure", "ensure", "verify", "confirm", "check", "validate", "review",
		"inspect", "audit", "compare",
	}
	consistencyMarkers := []string{
		"up to date", "up-to-date", "current", "latest", "in sync", "out of sync",
		"drift", "no drift", "match", "matches", "matching", "consistent",
		"consistency",
	}

	hasVerification := false
	for _, marker := range verificationMarkers {
		if promptPhraseTextContains(phraseText, marker) {
			hasVerification = true
			break
		}
	}
	if !hasVerification {
		return false
	}
	for _, marker := range consistencyMarkers {
		if promptPhraseTextContains(phraseText, marker) {
			return true
		}
	}
	return false
}

func promptExplicitlyAllowsNoChanges(text string) bool {
	conditions := []string{
		"if there are no changes",
		"if there are no file changes",
		"if there are no repository changes",
		"if no changes",
		"when there are no changes",
		"when there are no file changes",
		"when there are no repository changes",
		"when no changes",
		"if nothing changed",
		"when nothing changed",
	}
	actions := []string{
		"do not produce",
		"do not create",
		"do not modify",
		"do not change",
		"don't produce",
		"don't create",
		"don't modify",
		"don't change",
		"return a no op",
		"produce no output",
		"make no changes",
		"leave unchanged",
		"skip the change",
		"skip creating",
	}

	const maxConditionalNoOpClauseChars = 240
	for _, condition := range conditions {
		condition = promptPhraseText(condition)
		remaining := text
		for {
			conditionIndex := strings.Index(remaining, condition)
			if conditionIndex < 0 {
				break
			}
			clause := remaining[conditionIndex:]
			if len(clause) > maxConditionalNoOpClauseChars {
				clause = clause[:maxConditionalNoOpClauseChars]
			}
			for _, action := range actions {
				if promptPhraseTextContains(clause, action) {
					return true
				}
			}
			remaining = remaining[conditionIndex+len(condition):]
		}
	}
	return false
}

func promptPhraseText(text string) string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(words) == 0 {
		return " "
	}
	return " " + strings.Join(words, " ") + " "
}

func promptPhraseTextContains(text, marker string) bool {
	return strings.Contains(text, promptPhraseText(marker))
}

func failureFollowUpPrompt(logPaths []string, failedResult app.Result, failedRunCfg config.Config) string {
	return failureFollowUpPromptWithContext(logPaths, failureFollowUpFailureContext(failedResult, failedRunCfg))
}

func failureFollowUpPromptWithContext(logPaths []string, failureContext string) string {
	return failurefollowup.ComposePrompt(
		failureFollowUpRequiredPrompt,
		logPaths,
		[]string{
			".log/local/<request timestamp>/<request sequence>",
			".log/local/<request timestamp>/<request sequence>/term",
			".log/local/<request timestamp>/<request sequence>/terminal.log",
		},
		"",
		failureContext,
	)
}

// failureFollowUpFailureContext describes the failed run to a follow-up that
// executes against agent_00. The failed run's workspace path, branch slug,
// repository URLs, pull request URL, and target subdirectory are all derived
// from the customer's task and repository, so none of them may appear here or
// in the pull request body this prompt becomes. Agent reports stay in the
// source logs and other errors have identifiers redacted.
func failureFollowUpFailureContext(failedResult app.Result, failedRunCfg config.Config) string {
	exitCode := ""
	if failedResult.ExitCode != 0 {
		exitCode = fmt.Sprint(failedResult.ExitCode)
	}
	return formatFailureFollowUpContext(exitCode, failedResult.Err, failedRunCfg.Prompt)
}

func formatFailureFollowUpContext(exitCode string, failure error, prompt string) string {
	lines := []string{"Observed failure context:"}
	if exitCode != "" {
		lines = append(lines, "- exit_code="+exitCode)
	}
	if failure != nil {
		if detail := failurefollowup.FailureDetailForPrompt(failure.Error()); detail != "" {
			lines = append(lines, fmt.Sprintf("- error=%q", detail))
		}
	}
	if notice := failurefollowup.RedactTaskPrompt(prompt); notice != "" {
		lines = append(lines, "", notice)
	}
	if len(lines) == 1 {
		return ""
	}
	return strings.Join(lines, "\n")
}

func existingPaths(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}

	existing := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		path = strings.TrimSpace(path)
		if path == "" {
			continue
		}
		if _, ok := seen[path]; ok {
			continue
		}
		if _, err := os.Stat(path); err != nil {
			continue
		}
		seen[path] = struct{}{}
		existing = append(existing, path)
	}
	if len(existing) == 0 {
		return nil
	}
	return existing
}

func followUpTaskLogPaths(logRoot, requestID string) []string {
	paths := taskLogPaths(logRoot, requestID)
	if _, ok := localTaskLogDir(logRoot, requestID); !ok {
		return paths
	}

	archived := archiveLocalTaskLogsForFollowUp(logRoot, requestID)
	if len(archived) > 0 {
		return archived
	}
	return paths
}

func archiveLocalTaskLogsForFollowUp(logRoot, requestID string) []string {
	sourceDir, ok := localTaskLogDir(logRoot, requestID)
	if !ok {
		return nil
	}
	sourceDir = strings.TrimSpace(sourceDir)
	if sourceDir == "" {
		return nil
	}
	if stat, err := os.Stat(sourceDir); err != nil || !stat.IsDir() {
		return nil
	}

	archiveDir, ok := followUpTaskLogArchiveDir(logRoot, requestID)
	if !ok {
		return nil
	}
	if err := os.MkdirAll(archiveDir, 0o755); err != nil {
		return nil
	}

	paths := []string{archiveDir}
	for _, fileName := range []string{legacyTaskLogFileName, logFileName} {
		sourcePath := filepath.Join(sourceDir, fileName)
		archivePath := filepath.Join(archiveDir, fileName)
		copied, err := copyFileIfPresent(sourcePath, archivePath)
		if err != nil || !copied {
			continue
		}
		paths = append(paths, archivePath)
	}
	if len(paths) == 1 {
		return nil
	}
	return paths
}

func copyFileIfPresent(sourcePath, targetPath string) (bool, error) {
	sourcePath = strings.TrimSpace(sourcePath)
	targetPath = strings.TrimSpace(targetPath)
	if sourcePath == "" || targetPath == "" {
		return false, nil
	}

	in, err := os.Open(sourcePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer in.Close()

	out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, maxLogFileOpenMode)
	if err != nil {
		return false, err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return false, err
	}
	if err := out.Close(); err != nil {
		return false, err
	}
	return true, nil
}

func followUpTaskLogArchiveDir(logRoot, requestID string) (string, bool) {
	logRoot = strings.TrimSpace(logRoot)
	if logRoot == "" {
		return "", false
	}
	subdir, ok := failurefollowup.IdentifierSubdir(requestID)
	if !ok {
		return "", false
	}
	subdir = filepath.Clean(subdir)
	if subdir == "." || subdir == "" || subdir == ".." {
		return "", false
	}
	if filepath.IsAbs(subdir) || strings.HasPrefix(subdir, ".."+string(filepath.Separator)) {
		return "", false
	}

	return filepath.Join(logRoot, followUpTaskLogArchiveSubdir, subdir), true
}

func taskLogPaths(logRoot, requestID string) []string {
	return failurefollowup.TaskLogPaths(logRoot, requestID)
}

func taskLogDir(logRoot, requestID string) (string, bool) {
	return failurefollowup.TaskLogDir(logRoot, requestID)
}

func localTaskLogDir(logRoot, requestID string) (string, bool) {
	subdir, ok := failurefollowup.IdentifierSubdir(requestID)
	if !ok {
		return "", false
	}
	subdir = filepath.Clean(subdir)
	localPrefix := "local" + string(filepath.Separator)
	if subdir != "local" && !strings.HasPrefix(subdir, localPrefix) {
		return "", false
	}

	return taskLogDir(logRoot, requestID)
}

func taskWorkspaceDirFromLogDir(logDir, requestID string) string {
	logDir = strings.TrimSpace(logDir)
	requestID = strings.TrimSpace(requestID)
	if logDir == "" || requestID == "" {
		return ""
	}
	for _, fileName := range []string{logFileName, legacyTaskLogFileName} {
		if workspaceDir := taskWorkspaceDirFromLogFile(filepath.Join(logDir, fileName), requestID); workspaceDir != "" {
			return workspaceDir
		}
	}
	return ""
}

func taskWorkspaceDirFromLogFile(logPath, requestID string) string {
	logPath = strings.TrimSpace(logPath)
	requestID = strings.TrimSpace(requestID)
	if logPath == "" || requestID == "" {
		return ""
	}
	content, err := os.ReadFile(logPath)
	if err != nil {
		return ""
	}
	return taskWorkspaceDirFromLogContent(string(content), requestID)
}

func taskWorkspaceDirFromLogContent(content, requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return ""
	}

	lines := splitLogLines(content)
	for i := len(lines) - 1; i >= 0; i-- {
		line := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(line, "task status=") && !strings.HasPrefix(line, "dispatch status=") {
			continue
		}

		fields := parseSimpleKVFields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.TrimSpace(fields["request_id"]) != requestID {
			continue
		}
		status := strings.TrimSpace(fields["status"])
		switch status {
		case "completed", "no_changes", "error", "stopped", "ok":
		default:
			continue
		}

		workspaceDir := strings.TrimSpace(stringsx.FirstNonEmpty(fields["workspace"], fields["workspace_dir"]))
		if workspaceDir == "" {
			continue
		}
		return workspaceDir
	}
	return ""
}

func splitLogLines(content string) []string {
	content = strings.ReplaceAll(content, "\r\n", "\n")
	content = strings.ReplaceAll(content, "\r", "\n")
	return strings.Split(content, "\n")
}

func removeManagedWorkspaceDir(workspaceDir string) (bool, error) {
	workspaceDir = strings.TrimSpace(workspaceDir)
	if workspaceDir == "" {
		return false, nil
	}
	if !workspace.IsManagedRunDir(workspaceDir) {
		return false, nil
	}
	root, err := os.OpenRoot(filepath.Dir(workspaceDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	defer root.Close()
	if err := removeWorkspaceArtifact(root, filepath.Base(workspaceDir)); err != nil {
		return false, fmt.Errorf("remove workspace dir %s: %w", workspaceDir, err)
	}
	return true, nil
}

func removeWorkspaceArtifact(root *os.Root, name string) error {
	err := root.RemoveAll(name)
	if !errors.Is(err, os.ErrPermission) {
		return err
	}
	// Go module caches contain read-only directories. Restore owner write
	// permission only inside the workspace artifact before retrying cleanup.
	err = fs.WalkDir(root.FS(), filepath.ToSlash(name), func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		return root.Chmod(filepath.FromSlash(path), info.Mode().Perm()|0700)
	})
	if err != nil {
		return fmt.Errorf("prepare workspace cleanup: %w", err)
	}
	return root.RemoveAll(name)
}

func monitorURL(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "http://") || strings.HasPrefix(addr, "https://") {
		return addr
	}
	if strings.HasPrefix(addr, ":") {
		return "http://127.0.0.1" + addr
	}
	return "http://" + addr
}

func joinPRURLs(results []app.RepoResult) string {
	if len(results) == 0 {
		return ""
	}
	urls := make([]string, 0, len(results))
	for _, result := range results {
		if !result.Changed || strings.TrimSpace(result.PRURL) == "" {
			continue
		}
		urls = append(urls, strings.TrimSpace(result.PRURL))
	}
	return strings.Join(urls, ",")
}

func joinAllPRURLs(results []app.RepoResult) string {
	if len(results) == 0 {
		return ""
	}
	urls := make([]string, 0, len(results))
	for _, result := range results {
		if strings.TrimSpace(result.PRURL) == "" {
			continue
		}
		urls = append(urls, strings.TrimSpace(result.PRURL))
	}
	return strings.Join(urls, ",")
}

func resultHasPR(result app.Result) bool {
	if strings.TrimSpace(result.PRURL) != "" {
		return true
	}
	return strings.TrimSpace(joinAllPRURLs(result.RepoResults)) != ""
}

func completedPRURLs(result app.Result) string {
	if result.NoChanges {
		return joinAllPRURLs(result.RepoResults)
	}
	return joinPRURLs(result.RepoResults)
}

func countChangedRepos(results []app.RepoResult) int {
	count := 0
	for _, result := range results {
		if result.Changed {
			count++
		}
	}
	return count
}

func marshalRunConfigJSON(cfg config.Config) ([]byte, bool) {
	if strings.TrimSpace(cfg.LibraryTaskName) != "" {
		cfg.Prompt = ""
	}
	payload, err := json.Marshal(cfg)
	if err != nil {
		return nil, false
	}
	return payload, true
}

func taskStartSourceForSubmission(source string, runCfg config.Config) string {
	if runCfg.GitHubIssue != nil {
		return "github_issues"
	}
	switch strings.TrimSpace(source) {
	case reviewWatchSource, prReviewFeedbackSource:
		return "review"
	case localSubmitSource, libraryScheduleSource:
		if strings.TrimSpace(runCfg.LibraryTaskName) != "" {
			return "library"
		}
		return "prompt"
	default:
		return ""
	}
}

func runBootDiagnostics(
	ctx context.Context,
	runner execx.Runner,
	logf func(string, ...any),
	cfg localruntime.InitConfig,
) {
	if runner == nil || logf == nil {
		return
	}
	runtime, err := agentruntime.Resolve(cfg.AgentHarness, cfg.AgentCommand)
	if err != nil {
		logf("boot.diagnosis status=error requirement=agent_runtime err=%q", err)
		return
	}

	checks := []struct {
		requirement string
		cmd         execx.Command
	}{
		{
			requirement: "git_cli",
			cmd:         execx.Command{Name: "git", Args: []string{"--version"}},
		},
		{
			requirement: "gh_cli",
			cmd:         execx.Command{Name: "gh", Args: []string{"--version"}},
		},
		{
			requirement: runtime.RequirementName(),
			cmd:         runtime.PreflightCommand(),
		},
	}
	checkNames := []string{"git_cli", "gh_cli", runtime.RequirementName(), "gh_auth"}
	if runtime.Harness == agentruntime.HarnessCodex {
		checkNames = append(checkNames, "codex_policy_files")
	}
	logf("boot.diagnosis status=start checks=%s", strings.Join(checkNames, ","))

	failedRequiredChecks := 0
	if runtime.Harness == agentruntime.HarnessCodex {
		if policyErr := runtime.CheckApprovalPolicy(ctx, runner); policyErr != nil {
			failedRequiredChecks++
			logf("boot.diagnosis status=error requirement=codex_policy_files err=%q", policyErr)
		} else {
			logf("boot.diagnosis status=ok requirement=codex_policy_files")
		}
	}
	for _, check := range checks {
		checkCtx, cancel := context.WithTimeout(ctx, bootDiagnosticTimeout)
		res, err := runner.Run(checkCtx, check.cmd)
		cancel()
		if err != nil {
			failedRequiredChecks++
			logf("boot.diagnosis status=error requirement=%s err=%q", check.requirement, err)
			continue
		}
		logf(
			"boot.diagnosis status=ok requirement=%s detail=%q",
			check.requirement,
			diagnosticDetailForResult(res),
		)
	}

	authCtx, cancel := context.WithTimeout(ctx, bootDiagnosticTimeout)
	authRes, authErr := runner.Run(authCtx, execx.Command{Name: "gh", Args: []string{"auth", "status"}})
	cancel()
	if authErr != nil {
		logf(
			"boot.diagnosis status=warn requirement=gh_auth detail=%q recommendation=%q",
			diagnosticDetailForResult(authRes),
			gitHubCLIAuthRecommendation,
		)
	} else {
		logf("boot.diagnosis status=ok requirement=gh_auth detail=%q", diagnosticDetailForResult(authRes))
	}

	if failedRequiredChecks == 0 {
		logf("boot.diagnosis status=complete required_checks=ok")
		return
	}
	logf(
		"boot.diagnosis status=warn required_checks=failed count=%d recommendation=%q",
		failedRequiredChecks,
		fmt.Sprintf(
			"Resolve the reported preflight errors before running tasks; required tools: git, %s, %s.",
			gitHubCLIPackageLabel,
			strings.TrimSpace(runtime.Command),
		),
	)
	return
}

func applyDefaultAgentRuntimeConfig(runCfg config.Config, initCfg localruntime.InitConfig) config.Config {
	if strings.TrimSpace(runCfg.AgentHarness) == "" {
		runCfg.AgentHarness = strings.TrimSpace(initCfg.AgentHarness)
	}
	if strings.TrimSpace(runCfg.AgentCommand) == "" {
		runCfg.AgentCommand = strings.TrimSpace(initCfg.AgentCommand)
	}
	return runCfg
}

func checkRunApprovalPolicy(ctx context.Context, runner execx.Runner, runCfg config.Config) error {
	runCfg.ApplyDefaults()
	runtime, err := agentruntime.Resolve(runCfg.AgentHarness, runCfg.AgentCommand)
	if err != nil {
		return err
	}
	return runtime.CheckApprovalPolicy(ctx, runner)
}

func validateRunConfigPromptImages(runCfg config.Config) error {
	if len(runCfg.Images) == 0 {
		return nil
	}
	runtime, err := agentruntime.Resolve(runCfg.AgentHarness, runCfg.AgentCommand)
	if err != nil {
		return err
	}
	if agentruntime.SupportsPromptImages(runtime.Harness) {
		return nil
	}
	return agentruntime.UnsupportedPromptImagesError(runtime.Harness)
}

func maybeStartAgentAuth(ctx context.Context, runtime agentruntime.Runtime, gate agentAuthGate, logf func(string, ...any)) {
	if gate == nil || logf == nil {
		return
	}

	status, err := gate.Status(ctx)
	if err != nil {
		logf("localruntime.auth status=warn harness=%s action=check err=%q", runtime.Harness, err)
		return
	}
	if strings.TrimSpace(runtime.Harness) != agentruntime.HarnessClaude {
		return
	}
	if !status.Required || status.Ready {
		return
	}
	if strings.TrimSpace(status.State) == "pending_browser_login" {
		return
	}
	if strings.TrimSpace(status.State) == "needs_configure" &&
		strings.TrimSpace(status.ConfigureCommand) == claudeGitHubConfigureCommand {
		return
	}
	if strings.TrimSpace(status.AuthURL) != "" {
		return
	}

	started, startErr := gate.StartDeviceAuth(ctx)
	if startErr != nil {
		logf(
			"localruntime.auth status=warn harness=%s action=start_device_auth err=%q detail=%q",
			runtime.Harness,
			startErr,
			stringsx.FirstNonEmpty(started.Message, status.Message),
		)
		return
	}
	logf(
		"localruntime.auth status=start harness=%s action=start_device_auth state=%s",
		runtime.Harness,
		stringsx.FirstNonEmpty(started.State, "pending_browser_login"),
	)
}

func shouldEnableAgentAuthConfigure(harness string) bool {
	switch strings.TrimSpace(strings.ToLower(harness)) {
	case agentruntime.HarnessCodex, agentruntime.HarnessClaude:
		return true
	default:
		return false
	}
}

func diagnosticDetailForResult(res execx.Result) string {
	candidates := []string{res.Stdout, res.Stderr}
	for _, candidate := range candidates {
		for _, line := range strings.Split(candidate, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			line = strings.Join(strings.Fields(line), " ")
			const maxChars = 200
			if len(line) > maxChars {
				return line[:maxChars-3] + "..."
			}
			return line
		}
	}
	return "check completed"
}

func loadStoredRuntimeConfig(path string) (localruntime.InitConfig, bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return localruntime.InitConfig{}, false, nil
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return localruntime.InitConfig{}, false, nil
		}
		return localruntime.InitConfig{}, false, fmt.Errorf("read runtime config: %w", err)
	}

	var runtimeCfg localruntime.RuntimeConfig
	if err := json.Unmarshal(data, &runtimeCfg); err != nil {
		return localruntime.InitConfig{}, false, fmt.Errorf("parse runtime config: %w", err)
	}

	runtimeCfg.RuntimeConfigPath = path
	initCfg := runtimeCfg.Init()
	initCfg.RuntimeConfigPath = path
	return initCfg, true, nil
}

func effectiveRuntimeConfig(cfg localruntime.InitConfig) (localruntime.InitConfig, error) {
	activeCfg := cfg
	activeCfg.ApplyDefaults()

	storedCfg, found, err := loadStoredRuntimeConfig(cfg.RuntimeConfigPath)
	if err != nil {
		return activeCfg, err
	}
	if !found {
		return activeCfg, nil
	}

	if strings.TrimSpace(storedCfg.GitHubToken) == "" {
		storedCfg.GitHubToken = strings.TrimSpace(activeCfg.GitHubToken)
	}
	if strings.TrimSpace(storedCfg.AgentHarness) == "" {
		storedCfg.AgentHarness = strings.TrimSpace(activeCfg.AgentHarness)
	}
	if strings.TrimSpace(storedCfg.AgentCommand) == "" {
		storedCfg.AgentCommand = strings.TrimSpace(activeCfg.AgentCommand)
	}
	storedCfg.ApplyDefaults()
	return storedCfg, nil
}

func currentReviewSettingsState(cfg localruntime.InitConfig) web.ReviewSettingsState {
	state, _ := loadReviewSettingsState(cfg)
	return state
}

func loadReviewSettingsState(cfg localruntime.InitConfig) (web.ReviewSettingsState, error) {
	activeCfg, err := effectiveRuntimeConfig(cfg)
	if err != nil {
		activeCfg = cfg
	}
	activeCfg.ApplyDefaults()
	ui, uiErr := localruntime.LoadRuntimeConfigUISettings(cfg.RuntimeConfigPath)
	return web.ReviewSettingsState{
		AutoMerge:                          activeCfg.ReviewWatch.AutoMergeEnabled(),
		DeleteMergedBranches:               activeCfg.ReviewWatch.DeleteMergedBranchesEnabled(),
		MergeMethod:                        activeCfg.ReviewWatch.MergeMethod,
		ReviewLevel:                        activeCfg.ReviewWatch.ReviewLevel,
		DefaultLibraryEnabled:              ui.DefaultLibraryEnabled,
		ChatEnabled:                        ui.ChatEnabled,
		WorkflowEnabled:                    ui.WorkflowEnabled,
		JSONEnabled:                        ui.JSONEnabled,
		GitHubIssuesEnabled:                ui.GitHubIssuesEnabled,
		GitHubIssueLinkMode:                ui.GitHubIssueLinkMode,
		GitHubIssueRepositories:            ui.GitHubIssueRepositories,
		GitHubIssueAutoStartAssigned:       ui.GitHubIssueAutoStartAssigned,
		GitHubIssueAutoStartEnabled:        ui.GitHubIssueAutoStartAssigned,
		GitHubIssueAutoStartOnlyAssigned:   ui.GitHubIssueAutoStartOnlyAssigned,
		GitHubIssueAutoStartLabels:         ui.GitHubIssueAutoStartLabels,
		GitHubIssueAutoStartExclusionLabel: ui.GitHubIssueAutoStartExclusionLabel,
		DefaultComplexity:                  ui.DefaultComplexity,
		AssignCreator:                      ui.AssignCreator,
		DisabledRepositories:               ui.DisabledRepositories,
	}, errors.Join(err, uiErr)
}

func configureReviewSettings(cfg localruntime.InitConfig, req web.ReviewSettingsRequest) (web.ReviewSettingsState, error) {
	if req.GitHubIssueAutoStartEnabled != nil {
		if req.GitHubIssueAutoStartAssigned != nil && *req.GitHubIssueAutoStartAssigned != *req.GitHubIssueAutoStartEnabled {
			return currentReviewSettingsState(cfg), fmt.Errorf("conflicting issue auto-start settings")
		}
		req.GitHubIssueAutoStartAssigned = req.GitHubIssueAutoStartEnabled
	}
	method := normalizeReviewSettingsMergeMethod(req.MergeMethod)
	if method == "" {
		state := currentReviewSettingsState(cfg)
		return state, fmt.Errorf("review merge method must be merge, squash, or rebase")
	}
	rawReviewLevel := strings.TrimSpace(req.ReviewLevel)
	if rawReviewLevel == "" {
		rawReviewLevel = currentReviewSettingsState(cfg).ReviewLevel
	}
	reviewLevel := localruntime.NormalizeReviewLevel(rawReviewLevel)
	if reviewLevel == "" {
		state := currentReviewSettingsState(cfg)
		return state, fmt.Errorf("review level must be off, low, medium, or high")
	}
	if req.GitHubIssueLinkMode != nil && localruntime.NormalizeGitHubIssueLinkMode(*req.GitHubIssueLinkMode) == "" {
		state := currentReviewSettingsState(cfg)
		return state, fmt.Errorf("GitHub issue link mode must be reference or close")
	}

	autoMerge := req.AutoMerge
	deleteMergedBranches := req.DeleteMergedBranches
	reviewCfg := localruntime.ReviewWatchConfig{
		AutoMerge:            &autoMerge,
		DeleteMergedBranches: &deleteMergedBranches,
		MergeMethod:          method,
		ReviewLevel:          reviewLevel,
	}
	if err := localruntime.SaveRuntimeConfigReviewDefaultLibraryAndGitHubIssuesSettings(cfg.RuntimeConfigPath, cfg, reviewCfg, req.DefaultLibraryEnabled, req.ChatEnabled, req.JSONEnabled, req.GitHubIssuesEnabled, req.GitHubIssueLinkMode, req.GitHubIssueAutoStartAssigned, req.AssignCreator, localruntime.RuntimeConfigUISettingsUpdate{
		DefaultComplexity:         req.DefaultComplexity,
		WorkflowEnabled:           req.WorkflowEnabled,
		OnlyAssigned:              req.GitHubIssueAutoStartOnlyAssigned,
		Labels:                    req.GitHubIssueAutoStartLabels,
		ExclusionLabel:            req.GitHubIssueAutoStartExclusionLabel,
		DisabledRepositories:      req.DisabledRepositories,
		IssueRepositories:         req.GitHubIssueRepositories,
		ExpectedIssueRepositories: req.ExpectedIssueRepositories,
	}); err != nil {
		state := currentReviewSettingsState(cfg)
		return state, err
	}
	state := currentReviewSettingsState(cfg)
	state.Message = "Review settings saved."
	return state, nil
}

func normalizeReviewSettingsMergeMethod(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "squash":
		return "squash"
	case "merge":
		return "merge"
	case "rebase":
		return "rebase"
	default:
		return ""
	}
}

func collectConfigPaths(inputs []string) ([]string, error) {
	if len(inputs) == 0 {
		return nil, nil
	}

	seen := map[string]struct{}{}
	var paths []string
	addPath := func(path string) {
		if _, ok := seen[path]; ok {
			return
		}
		seen[path] = struct{}{}
		paths = append(paths, path)
	}

	for _, input := range inputs {
		in := strings.TrimSpace(input)
		if in == "" {
			continue
		}
		abs, err := filepath.Abs(in)
		if err != nil {
			return nil, fmt.Errorf("resolve path %q: %w", in, err)
		}
		st, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("stat %q: %w", abs, err)
		}

		if !st.IsDir() {
			addPath(abs)
			continue
		}

		var discovered []string
		err = filepath.WalkDir(abs, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				return nil
			}
			if strings.EqualFold(filepath.Ext(path), ".json") {
				discovered = append(discovered, path)
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("walk %q: %w", abs, err)
		}

		sort.Strings(discovered)
		for _, p := range discovered {
			addPath(p)
		}
	}

	return paths, nil
}

func failureMessage(text string) string {
	if strings.TrimSpace(text) == "" {
		text = "unknown error"
	}
	return "Failure: task failed.\nError details: " + strings.TrimSpace(text)
}
