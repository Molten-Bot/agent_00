package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/failurefollowup"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
)

type transientCloneRunner struct{}

func (transientCloneRunner) Run(context.Context, execx.Command) (execx.Result, error) {
	return execx.Result{Stderr: "connection reset by peer"}, errors.New("clone transient failure")
}

func TestHarnessStringAndCheckHelpers(t *testing.T) {
	t.Parallel()

	if got := mergeStreamedOutput("existing\n", ""); got != "existing" {
		t.Fatalf("mergeStreamedOutput(blank captured) = %q", got)
	}
	if got := mergeStreamedOutput("", "captured\n"); got != "captured" {
		t.Fatalf("mergeStreamedOutput(blank existing) = %q", got)
	}
	if got := mergeStreamedOutput("alpha\nbeta", "beta"); got != "alpha\nbeta" {
		t.Fatalf("mergeStreamedOutput(duplicate) = %q", got)
	}
	if got := truncateForPrompt("abcdef", 3); !strings.Contains(got, "...(truncated)") {
		t.Fatalf("truncateForPrompt() = %q, want truncation marker", got)
	}
	if got := stringsx.FirstNonEmpty(" value ", "fallback"); got != "value" {
		t.Fatalf("stringsx.FirstNonEmpty() = %q, want value", got)
	}
	if got := stringsx.FirstNonEmpty(" ", "\n", " value "); got != "value" {
		t.Fatalf("stringsx.FirstNonEmpty() = %q, want value", got)
	}
	if !isNoChecksReported(execx.Result{Stdout: "no checks reported"}, errors.New("boom")) {
		t.Fatal("isNoChecksReported() = false, want true")
	}
	if !isNoRequiredChecksReported(execx.Result{Stderr: "NO REQUIRED CHECKS"}, errors.New("boom")) {
		t.Fatal("isNoRequiredChecksReported() = false, want true")
	}
	if !shouldReconcileChecksAfterFailure(execx.Result{Stdout: "job\tpass\tone\njob\tfail\ttwo"}, errors.New("boom")) {
		t.Fatal("shouldReconcileChecksAfterFailure() = false, want true")
	}
}

func TestHarnessURLCloneAndSandboxHelpers(t *testing.T) {
	t.Parallel()

	url, ok := existingPRURLFromCreateFailure(execx.Result{Stderr: "pull request already exists https://github.com/acme/repo/pull/1"}, errors.New("create failed"))
	if !ok || url != "https://github.com/acme/repo/pull/1" {
		t.Fatalf("existingPRURLFromCreateFailure() = (%q, %v)", url, ok)
	}
	if shouldRetryClone(nil, execx.Result{}) {
		t.Fatal("shouldRetryClone(nil) = true, want false")
	}
	if shouldRetryClone(errors.New("repo not found"), execx.Result{Stderr: "repository not found"}) {
		t.Fatal("shouldRetryClone(repo not found) = true, want false")
	}
	if shouldRetryClone(errors.New("missing branch"), execx.Result{Stderr: "could not find remote branch"}) {
		t.Fatal("shouldRetryClone(missing branch) = true, want false")
	}
	if !shouldRetryClone(errors.New("transient"), execx.Result{Stderr: "connection reset"}) {
		t.Fatal("shouldRetryClone(transient) = false, want true")
	}
	if !shouldFallbackCloneToDefaultBranch("agent00-topic", execx.Result{Stderr: "remote branch agent00-topic not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch() = false, want true")
	}
	if !shouldFallbackCloneToDefaultBranch("moltenbot000:agent00-topic", execx.Result{Stderr: "remote branch moltenbot000:agent00-topic not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch(owner-qualified agent00 branch) = false, want true")
	}
	if !shouldFallbackCloneToDefaultBranch("main", execx.Result{Stderr: "remote branch main not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch(main) = false, want true")
	}
	if !shouldFallbackCloneToDefaultBranch("master", execx.Result{Stderr: "remote branch master not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch(master) = false, want true")
	}
	if shouldFallbackCloneToDefaultBranch("release", execx.Result{Stderr: "remote branch release not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch(non-agent00) = true, want false")
	}
	if shouldFallbackCloneToDefaultBranch("octocat:release", execx.Result{Stderr: "remote branch octocat:release not found"}, errors.New("missing")) {
		t.Fatal("shouldFallbackCloneToDefaultBranch(owner-qualified non-agent00) = true, want false")
	}
	if !shouldBootstrapUninitializedMainBranch("main", execx.Result{Stderr: "remote branch main not found"}, errors.New("missing")) {
		t.Fatal("shouldBootstrapUninitializedMainBranch(main) = false, want true")
	}
	if shouldBootstrapUninitializedMainBranch("release", execx.Result{Stderr: "remote branch release not found"}, errors.New("missing")) {
		t.Fatal("shouldBootstrapUninitializedMainBranch(non-main) = true, want false")
	}
	if shouldBootstrapUninitializedMainBranch("main", execx.Result{}, nil) {
		t.Fatal("shouldBootstrapUninitializedMainBranch(nil err) = true, want false")
	}

}

func TestHarnessFilesystemAndPromptHelpers(t *testing.T) {
	t.Parallel()

	cleanup := combineCleanupFns(func() error { return errors.New("one") }, nil, func() error { return errors.New("two") })
	if err := cleanup(); err == nil || !strings.Contains(err.Error(), "one") || !strings.Contains(err.Error(), "two") {
		t.Fatalf("combineCleanupFns() error = %v, want joined errors", err)
	}
	if got := promptPathForCodex("/tmp/repo", "/tmp/repo/AGENTS.md"); got != "./AGENTS.md" {
		t.Fatalf("promptPathForCodex(within target) = %q", got)
	}
	if got := promptPathForCodex("/tmp/repo", "/outside/AGENTS.md"); got != "/outside/AGENTS.md" {
		t.Fatalf("promptPathForCodex(outside target) = %q", got)
	}
	withAgents := withAgentsPrompt("ship fix", "/tmp/repo/AGENTS.md")
	if !strings.Contains(withAgents, "read and follow the shared implementation guide at /tmp/repo/AGENTS.md") {
		t.Fatalf("withAgentsPrompt(path) missing AGENTS directive: %q", withAgents)
	}
	withBothAgents := withAgentsPrompt("ship fix", "/run/shared/AGENTS.md", "./AGENTS.md")
	if !strings.Contains(withBothAgents, "/run/shared/AGENTS.md") || !strings.Contains(withBothAgents, "repository-specific instructions at ./AGENTS.md") {
		t.Fatalf("withAgentsPrompt() missing shared or repository instructions: %q", withBothAgents)
	}
	if !strings.Contains(withAgents, agentsCredentialGuardInstruction) {
		t.Fatalf("withAgentsPrompt(path) missing credential guard instruction: %q", withAgents)
	}
	if _, err := resolveTargetDir("/tmp/repo", "../escape"); err == nil {
		t.Fatal("resolveTargetDir(escape) error = nil, want non-nil")
	}
	if got, err := resolveTargetDir("/tmp/repo", "./subdir"); err != nil || !strings.HasSuffix(got, "/tmp/repo/subdir") {
		t.Fatalf("resolveTargetDir(valid) = (%q, %v)", got, err)
	}
	if got := stripSkillFrontMatter("---\nname: caveman\n---\nbody"); got != "body" {
		t.Fatalf("stripSkillFrontMatter() = %q, want body", got)
	}
	if got := cavemanIntensityLabel("caveman-wenyan-ultra"); got != "wenyan-ultra" {
		t.Fatalf("cavemanIntensityLabel() = %q, want wenyan-ultra", got)
	}
	if got, err := withResponseModePrompt("ship fix", "default"); err != nil || !strings.Contains(got, "Caveman response mode is enabled for this run only.") {
		t.Fatalf("withResponseModePrompt(default) = (%q, %v), want caveman overlay", got, err)
	}
	if got, err := withResponseModePrompt("ship fix", "off"); err != nil || got != "ship fix" {
		t.Fatalf("withResponseModePrompt(off) = (%q, %v), want original prompt", got, err)
	}
}

func TestHarnessRuntimeAndCheckSnapshotHelpers(t *testing.T) {
	t.Parallel()

	if len(preflightCommands()) != 3 {
		t.Fatalf("len(preflightCommands()) = %d, want 3", len(preflightCommands()))
	}
	if got := runtimeLogStage(agentruntime.Runtime{Harness: "Claude Code!"}); got != "agent" {
		t.Fatalf("runtimeLogStage(invalid) = %q, want agent", got)
	}
	if got := summarizeCheckOutput(execx.Result{}); got != "No check output was provided by gh." {
		t.Fatalf("summarizeCheckOutput(empty) = %q", got)
	}
	long := strings.Repeat("x", maxCheckSummaryChars+5)
	if got := summarizeCheckOutput(execx.Result{Stdout: long}); !strings.Contains(got, "...(truncated)") {
		t.Fatalf("summarizeCheckOutput(long) = %q", got)
	}
	prefix := strings.Repeat("x", maxCheckSummaryChars-1)
	if got := summarizeCheckOutput(execx.Result{Stdout: prefix + "é"}); got != prefix+"...(truncated)" {
		t.Fatal("check summary did not truncate at the last complete rune within the byte budget")
	}
	if ts := checkSnapshotTime(ghPRCheck{StartedAt: "2026-04-09T10:11:12Z"}); ts.IsZero() {
		t.Fatal("checkSnapshotTime(valid startedAt) = zero, want parsed time")
	}
	if !shouldReplaceCheckSnapshot(latestCheckState{Index: 1}, latestCheckState{Index: 2}) {
		t.Fatal("shouldReplaceCheckSnapshot(later index) = false, want true")
	}
	if got := remediationCommitMessage("  chore: test  ", 2); got != "chore: test (ci remediation 2)" {
		t.Fatalf("remediationCommitMessage() = %q", got)
	}
	if got := remediationCommitMessage("", 1); got != "chore: automated update (ci remediation 1)" {
		t.Fatalf("remediationCommitMessage(empty) = %q", got)
	}
	if got := reviewFixCommitMessage("  fix: thing  ", 2); got != "fix: thing (review fix pass 2)" {
		t.Fatalf("reviewFixCommitMessage() = %q", got)
	}
	if got := reviewFixCommitMessage("", 1); got != "fix: address review findings (review fix pass 1)" {
		t.Fatalf("reviewFixCommitMessage(empty) = %q", got)
	}
	multiLineBase := "fix: thing\n\nCo-Authored-By: Claude <noreply@anthropic.com>"
	wantMultiLine := "fix: thing (review fix pass 3)\n\nCo-Authored-By: Claude <noreply@anthropic.com>"
	if got := reviewFixCommitMessage(multiLineBase, 3); got != wantMultiLine {
		t.Fatalf("reviewFixCommitMessage(multi-line) = %q, want %q", got, wantMultiLine)
	}
	if got := workflowDispatchConclusionBucket("completed", "success"); got != "pass" {
		t.Fatalf("workflowDispatchConclusionBucket(success) = %q, want pass", got)
	}
	if got := workflowDispatchConclusionBucket("completed", "skipped"); got != "skipping" {
		t.Fatalf("workflowDispatchConclusionBucket(skipped) = %q, want skipping", got)
	}
	if got := workflowDispatchConclusionBucket("queued", ""); got != "pending" {
		t.Fatalf("workflowDispatchConclusionBucket(queued) = %q, want pending", got)
	}
	if got := workflowDispatchConclusionBucket("completed", "failure"); got != "fail" {
		t.Fatalf("workflowDispatchConclusionBucket(failure) = %q, want fail", got)
	}
	names, err := parseRequiredStatusCheckNames(`{"contexts":["ci/test","lint"],"checks":[{"context":"ci/test"},{"context":"build"}]}`)
	if err != nil {
		t.Fatalf("parseRequiredStatusCheckNames() error = %v", err)
	}
	if got := strings.Join(names, ","); got != "build,ci/test,lint" {
		t.Fatalf("parseRequiredStatusCheckNames() = %q, want sorted unique names", got)
	}
	if !isRequiredStatusChecksNotConfigured(execx.Result{Stderr: "HTTP 404: Branch not protected"}, errors.New("not found")) {
		t.Fatal("isRequiredStatusChecksNotConfigured(branch not protected) = false, want true")
	}
	if !isRequiredStatusChecksNotConfigured(execx.Result{Stderr: "gh: Upgrade to GitHub Pro or make this repository public to enable this feature. (HTTP 403)"}, errors.New("exit status 1")) {
		t.Fatal("isRequiredStatusChecksNotConfigured(github pro required) = false, want true")
	}
	if got := requiredStatusChecksRepo(repoWorkspace{URL: "git@github.com:acme/repo.git"}); got != "acme/repo" {
		t.Fatalf("requiredStatusChecksRepo(url) = %q, want acme/repo", got)
	}
	if got := requiredStatusChecksRepo(repoWorkspace{URL: "git@github.com:acme/repo.git", PRTargetRepo: "fork/repo"}); got != "fork/repo" {
		t.Fatalf("requiredStatusChecksRepo(target) = %q, want fork/repo", got)
	}
}

func TestHarnessContextSleepHelper(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepWithContext(ctx, time.Millisecond); !errors.Is(err, context.Canceled) {
		t.Fatalf("sleepWithContext(canceled) error = %v, want context.Canceled", err)
	}
	if err := sleepWithContext(context.Background(), 0); err != nil {
		t.Fatalf("sleepWithContext(zero) error = %v", err)
	}
}

func TestHarnessAdditionalHelperBranches(t *testing.T) {
	t.Parallel()

	if got := cloneRetryBranchLabel(" \n\t "); got != "default" {
		t.Fatalf("cloneRetryBranchLabel(blank) = %q, want default", got)
	}
	if got := cloneRetryBranchLabel("release/2026.04-hotfix"); got != "release/2026.04-hotfix" {
		t.Fatalf("cloneRetryBranchLabel(value) = %q, want branch", got)
	}

	if err := commandErrorWithDetails("prefix", nil, execx.Result{}, 120); err != nil {
		t.Fatalf("commandErrorWithDetails(nil err) = %v, want nil", err)
	}
	withDefaultPrefix := commandErrorWithDetails("", errors.New("boom"), execx.Result{}, 120)
	if withDefaultPrefix == nil || !strings.Contains(withDefaultPrefix.Error(), "command failed: boom") {
		t.Fatalf("commandErrorWithDetails(default prefix) = %v", withDefaultPrefix)
	}
	withDetail := commandErrorWithDetails("probe", errors.New("boom"), execx.Result{Stderr: "remote denied"}, 120)
	if withDetail == nil || !strings.Contains(withDetail.Error(), "probe: boom: remote denied") {
		t.Fatalf("commandErrorWithDetails(detail) = %v", withDetail)
	}

	if isNothingToCommitResult(execx.Result{}, nil) {
		t.Fatal("isNothingToCommitResult(nil err) = true, want false")
	}
	if !isNothingToCommitResult(execx.Result{Stderr: "nothing added to commit but untracked files present"}, errors.New("exit status 1")) {
		t.Fatal("isNothingToCommitResult(nothing added marker) = false, want true")
	}

	if got := stringsx.FirstNonEmpty(" \n ", " fallback "); got != "fallback" {
		t.Fatalf("stringsx.FirstNonEmpty(fallback) = %q, want fallback", got)
	}
	if got := stringsx.FirstNonEmpty(" ", "\n"); got != "" {
		t.Fatalf("stringsx.FirstNonEmpty(all empty) = %q, want empty", got)
	}
	if got := truncateForPrompt("hello", 0); got != "hello" {
		t.Fatalf("truncateForPrompt(no limit) = %q, want hello", got)
	}
	if got := truncateForPrompt(" \n\t ", 10); got != "" {
		t.Fatalf("truncateForPrompt(blank) = %q, want empty", got)
	}

	if isNoChecksReported(execx.Result{Stdout: "no checks reported"}, nil) {
		t.Fatal("isNoChecksReported(nil err) = true, want false")
	}
	if isNoRequiredChecksReported(execx.Result{Stdout: "no required checks"}, nil) {
		t.Fatal("isNoRequiredChecksReported(nil err) = true, want false")
	}
	if shouldReconcileChecksAfterFailure(execx.Result{Stdout: "pass/fail"}, nil) {
		t.Fatal("shouldReconcileChecksAfterFailure(nil err) = true, want false")
	}

	if url, ok := existingPRURLFromCreateFailure(execx.Result{Stderr: "pull request already exists"}, errors.New("already exists")); ok || url != "" {
		t.Fatalf("existingPRURLFromCreateFailure(no url) = (%q, %v), want empty,false", url, ok)
	}

	if got := withCompletionGatePrompt(""); !strings.Contains(got, "Improve this repository in a minimal, production-ready way.") {
		t.Fatalf("withCompletionGatePrompt(empty) missing default prompt: %q", got)
	}
	if got := withCompletionGatePrompt("ship fix"); !strings.Contains(got, failurefollowup.RemoteOperationsInstruction) {
		t.Fatalf("withCompletionGatePrompt() missing remote-operations guidance: %q", got)
	}

	cmd := codexCommandWithOptions("/tmp/repo", "ship fix", codexRunOptions{SkipGitRepoCheck: true})
	if got, want := cmd.Name, "codex"; got != want {
		t.Fatalf("codexCommandWithOptions().Name = %q, want %q", got, want)
	}
	if !slicesContains(cmd.Args, "--skip-git-repo-check") {
		t.Fatalf("codexCommandWithOptions().Args = %v, want --skip-git-repo-check", cmd.Args)
	}
}

func TestHarnessRunCloneWithRetryInterrupted(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	repoDir := filepath.Join(dir, "repo")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(repoDir) error = %v", err)
	}

	h := Harness{
		Runner: transientCloneRunner{},
		Logf:   func(string, ...any) {},
		Sleep: func(context.Context, time.Duration) error {
			return context.Canceled
		},
	}

	_, err := h.runCloneWithRetry(
		context.Background(),
		"git@github.com:acme/repo.git",
		"main",
		repoDir,
		"repo",
		execx.Command{Name: "git", Args: []string{"clone"}},
	)
	if err == nil || !strings.Contains(err.Error(), "clone retry interrupted") {
		t.Fatalf("runCloneWithRetry() error = %v, want interrupted retry error", err)
	}
}

func TestShouldReplaceCheckSnapshotBranches(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 4, 11, 10, 0, 0, 0, time.UTC)
	later := now.Add(time.Minute)

	if !shouldReplaceCheckSnapshot(latestCheckState{Time: now, Index: 1}, latestCheckState{Time: later, Index: 0}) {
		t.Fatal("shouldReplaceCheckSnapshot(newer time) = false, want true")
	}
	if shouldReplaceCheckSnapshot(latestCheckState{Time: later, Index: 1}, latestCheckState{Time: now, Index: 2}) {
		t.Fatal("shouldReplaceCheckSnapshot(older time) = true, want false")
	}
	if !shouldReplaceCheckSnapshot(latestCheckState{Time: time.Time{}, Index: 1}, latestCheckState{Time: now, Index: 0}) {
		t.Fatal("shouldReplaceCheckSnapshot(prev zero time, candidate non-zero) = false, want true")
	}
	if shouldReplaceCheckSnapshot(latestCheckState{Time: now, Index: 1}, latestCheckState{Time: time.Time{}, Index: 2}) {
		t.Fatal("shouldReplaceCheckSnapshot(prev non-zero, candidate zero time) = true, want false")
	}
	if shouldReplaceCheckSnapshot(latestCheckState{Time: now, Index: 3}, latestCheckState{Time: now, Index: 2}) {
		t.Fatal("shouldReplaceCheckSnapshot(equal time lower index) = true, want false")
	}
	if !shouldReplaceCheckSnapshot(latestCheckState{Time: now, Index: 1}, latestCheckState{Time: now, Index: 2}) {
		t.Fatal("shouldReplaceCheckSnapshot(equal time higher index) = false, want true")
	}
}

func TestPrepareAgentIOEnvRelativeWorkspaceSurvivesAgentWorkingDirectory(t *testing.T) {
	t.Parallel()
	runDir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(cwd, runDir)
	if err != nil {
		t.Fatal(err)
	}
	env, err := prepareAgentIOEnv(relative, []string{"PATH=/bin:/usr/bin", "HOME=" + t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	repoDir := filepath.Join(runDir, "repo")
	if err := os.Mkdir(repoDir, 0700); err != nil {
		t.Fatal(err)
	}
	// Agents execute inside the checkout, not the harness's working directory.
	// Their shell and sandbox setup must still resolve every volatile path.
	cmd := execx.Command{Name: "/bin/sh", Dir: repoDir, Env: env, Args: []string{"-c", `set -eu
for path in "$HOME" "$TMPDIR" "$XDG_CONFIG_HOME" "$XDG_CACHE_HOME" "$XDG_STATE_HOME" "$XDG_RUNTIME_DIR"; do
    case "$path" in /*) ;; *) exit 1 ;; esac
    test -d "$path"
done
printf ready > "$TMPDIR/sandbox-probe"
`}}
	if res, err := (execx.OSRunner{}).Run(t.Context(), cmd); err != nil {
		t.Fatalf("agent cannot use its IO paths from checkout: %v\n%s", err, res.Stderr)
	}
	if _, err := os.Stat(filepath.Join(runDir, ".agent00-agent-io", "tmp", "sandbox-probe")); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareAgentIOEnvRootsVolatilePathsInRunDir(t *testing.T) {
	t.Parallel()

	runDir := t.TempDir()
	homeDir := filepath.Join(t.TempDir(), "home")
	codexConfigDir := filepath.Join(t.TempDir(), "codex-config")
	claudeConfigDir := filepath.Join(t.TempDir(), "claude-config")
	codexAuthPath := filepath.Join(homeDir, ".codex", "auth.json")
	claudeAuthPath := filepath.Join(homeDir, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(codexAuthPath), 0o700); err != nil {
		t.Fatalf("MkdirAll(codex auth dir) error = %v", err)
	}
	if err := os.WriteFile(codexAuthPath, []byte(`{"codex":"ok"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(codex auth) error = %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(claudeAuthPath), 0o700); err != nil {
		t.Fatalf("MkdirAll(claude auth dir) error = %v", err)
	}
	if err := os.WriteFile(claudeAuthPath, []byte(`{"claude":"ok"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(claude auth) error = %v", err)
	}
	if err := os.MkdirAll(codexConfigDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(codex config dir) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(codexConfigDir, "auth.json"), []byte(`{"codex":"ok"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(codex config auth) error = %v", err)
	}
	if err := os.MkdirAll(claudeConfigDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(claude config dir) error = %v", err)
	}
	if err := os.WriteFile(filepath.Join(claudeConfigDir, ".credentials.json"), []byte(`{"claude":"ok"}`), 0o600); err != nil {
		t.Fatalf("WriteFile(claude config auth) error = %v", err)
	}

	env, err := prepareAgentIOEnv(runDir, []string{
		"PATH=/bin",
		"HOME=" + homeDir,
		"CODEX_HOME=/disk/codex-old",
		"TMPDIR=/disk/tmp",
		"CODEX_HOME=" + codexConfigDir,
		"XDG_CONFIG_HOME=/disk/config",
		"CLAUDE_CONFIG_DIR=/disk/claude-old",
		"CLAUDE_CONFIG_DIR=" + claudeConfigDir,
		"GH_TOKEN=keep",
		"PLAYWRIGHT_BROWSERS_PATH=/opt/ms-playwright",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.askPass",
		"GIT_CONFIG_VALUE_0=true",
	})
	if err != nil {
		t.Fatalf("prepareAgentIOEnv() error = %v", err)
	}

	wantRoot := filepath.Join(runDir, ".agent00-agent-io")
	for _, rel := range []string{"home", "tmp", "config", "cache", "state", "log", "runtime"} {
		if st, err := os.Stat(filepath.Join(wantRoot, rel)); err != nil || !st.IsDir() {
			t.Fatalf("agent io dir %s stat = (%v, %v), want directory", rel, st, err)
		}
	}
	if got, want := envValue(env, "HOME"), filepath.Join(wantRoot, "home"); got != want {
		t.Fatalf("HOME = %q, want %q", got, want)
	}
	if got, want := envValue(env, "TMPDIR"), filepath.Join(wantRoot, "tmp"); got != want {
		t.Fatalf("TMPDIR = %q, want %q", got, want)
	}
	if got, want := envValue(env, "XDG_CONFIG_HOME"), filepath.Join(wantRoot, "config"); got != want {
		t.Fatalf("XDG_CONFIG_HOME = %q, want %q", got, want)
	}
	if got, want := envValue(env, "XDG_CACHE_HOME"), filepath.Join(wantRoot, "cache"); got != want {
		t.Fatalf("XDG_CACHE_HOME = %q, want %q", got, want)
	}
	if got, want := envValue(env, "PYTHONPYCACHEPREFIX"), filepath.Join(wantRoot, "cache", "python"); got != want {
		t.Fatalf("PYTHONPYCACHEPREFIX = %q, want %q", got, want)
	}
	if got, want := envValue(env, "CODEX_HOME"), codexConfigDir; got != want {
		t.Fatalf("CODEX_HOME = %q, want %q", got, want)
	}
	if got := countEnvKey(env, "CODEX_HOME"); got != 1 {
		t.Fatalf("CODEX_HOME entries = %d, want 1", got)
	}
	if got, want := envValue(env, "CLAUDE_CONFIG_DIR"), claudeConfigDir; got != want {
		t.Fatalf("CLAUDE_CONFIG_DIR = %q, want %q", got, want)
	}
	if got := countEnvKey(env, "CLAUDE_CONFIG_DIR"); got != 1 {
		t.Fatalf("CLAUDE_CONFIG_DIR entries = %d, want 1", got)
	}
	if _, err := os.Stat(filepath.Join(wantRoot, "config", "codex", "auth.json")); !os.IsNotExist(err) {
		t.Fatalf("Codex credentials must not be copied into the task tree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wantRoot, "config", "claude", ".credentials.json")); !os.IsNotExist(err) {
		t.Fatalf("Claude credentials must not be copied into the task tree: %v", err)
	}
	if got, want := envValue(env, "AGENT00_AGENT_IO_DIR"), wantRoot; got != want {
		t.Fatalf("AGENT00_AGENT_IO_DIR = %q, want %q", got, want)
	}
	if got := envValue(env, "GH_TOKEN"); got != "keep" {
		t.Fatalf("GH_TOKEN = %q, want preserved", got)
	}
	if got := envValue(env, "PLAYWRIGHT_BROWSERS_PATH"); got != "/opt/ms-playwright" {
		t.Fatalf("PLAYWRIGHT_BROWSERS_PATH = %q, want preinstalled browser path preserved", got)
	}
	if got := envValue(env, "GIT_CONFIG_COUNT"); got != "3" {
		t.Fatalf("GIT_CONFIG_COUNT = %q, want existing config plus two GitHub entries", got)
	}
	if got := envValue(env, "GIT_CONFIG_KEY_1"); got != "url.https://github.com/.insteadOf" {
		t.Fatalf("GIT_CONFIG_KEY_1 = %q, want GitHub SSH rewrite", got)
	}
	if got := envValue(env, "GIT_CONFIG_VALUE_1"); got != "git@github.com:" {
		t.Fatalf("GIT_CONFIG_VALUE_1 = %q, want GitHub SSH prefix", got)
	}
	if got := envValue(env, "GIT_CONFIG_KEY_2"); got != "credential.https://github.com.helper" {
		t.Fatalf("GIT_CONFIG_KEY_2 = %q, want GitHub credential helper", got)
	}
	if got := envValue(env, "GIT_CONFIG_VALUE_2"); got != "!gh auth git-credential" {
		t.Fatalf("GIT_CONFIG_VALUE_2 = %q, want gh credential helper", got)
	}
}

func slicesContains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func envValue(environ []string, key string) string {
	for _, entry := range environ {
		name, value, ok := strings.Cut(entry, "=")
		if ok && name == key {
			return value
		}
	}
	return ""
}

func countEnvKey(environ []string, key string) int {
	count := 0
	for _, entry := range environ {
		name, _, ok := strings.Cut(entry, "=")
		if ok && name == key {
			count++
		}
	}
	return count
}
