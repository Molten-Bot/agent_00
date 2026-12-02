package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

func TestPathIsDirAndSleepWithContext(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	if !pathIsDir(dir) {
		t.Fatalf("pathIsDir(%q) = false, want true", dir)
	}

	filePath := filepath.Join(dir, "file.txt")
	if err := os.WriteFile(filePath, []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if pathIsDir(filePath) {
		t.Fatalf("pathIsDir(%q) = true, want false", filePath)
	}
	if pathIsDir(filepath.Join(dir, "missing")) {
		t.Fatal("pathIsDir(missing) = true, want false")
	}

	if err := sleepWithContext(context.Background(), 0); err != nil {
		t.Fatalf("sleepWithContext(0) error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleepWithContext(ctx, 10*time.Millisecond); err == nil {
		t.Fatal("sleepWithContext(canceled) error = nil, want non-nil")
	}
}

func TestPromptImageExtensionMappings(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mediaType string
		want      string
	}{
		{mediaType: "image/jpeg", want: ".jpg"},
		{mediaType: "image/jpg", want: ".jpg"},
		{mediaType: "image/gif", want: ".gif"},
		{mediaType: "image/webp", want: ".webp"},
		{mediaType: "image/png", want: ".png"},
		{mediaType: "", want: ".png"},
		{mediaType: "application/octet-stream", want: ".img"},
	}
	for _, tt := range tests {
		if got := promptImageExtension(tt.mediaType); got != tt.want {
			t.Fatalf("promptImageExtension(%q) = %q, want %q", tt.mediaType, got, tt.want)
		}
	}
}

func TestRunRenamesGeneratedWorkBranchWhenRemoteBranchAlreadyDiverged(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	renamedBranch := "agent00-build-api-abcdef12"
	prURL := "https://github.com/acme/repo/pull/42"
	pushRejected := execx.Result{Stderr: "! [rejected] HEAD -> " + branch + " (fetch first)\n"}

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch), res: pushRejected, err: errors.New("push rejected")},
		{cmd: branchMoveCommand(repoDir, renamedBranch)},
		{cmd: pushDryRunCommand(repoDir, renamedBranch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + renamedBranch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, renamedBranch)},
		{cmd: prCreateCommand(repoDir, cfg, renamedBranch), res: execx.Result{Stdout: prURL + "\n"}},
		{cmd: prChecksCommand(repoDir, prURL)},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }

	res := h.Run(context.Background(), cfg)
	if res.Err != nil {
		t.Fatalf("Run() err = %v", res.Err)
	}
	if got, want := res.Branch, renamedBranch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got, want := res.PRURL, prURL; got != want {
		t.Fatalf("PRURL = %q, want %q", got, want)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRunRenamesGeneratedWorkBranchWhenPushCollidesAfterCommit(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	renamedBranch := "agent00-build-api-abcdef12"
	prURL := "https://github.com/acme/repo/pull/42"
	pushRejected := execx.Result{Stderr: "! [rejected] " + branch + " -> " + branch + " (fetch first)\n"}

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + branch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, branch), res: pushRejected, err: errors.New("push rejected")},
		{cmd: branchMoveCommand(repoDir, renamedBranch)},
		{cmd: pushCommand(repoDir, renamedBranch)},
		{cmd: prCreateCommand(repoDir, cfg, renamedBranch), res: execx.Result{Stdout: prURL + "\n"}},
		{cmd: prChecksCommand(repoDir, prURL)},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }

	res := h.Run(context.Background(), cfg)
	if res.Err != nil {
		t.Fatalf("Run() err = %v", res.Err)
	}
	if got, want := res.Branch, renamedBranch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got, want := res.PRURL, prURL; got != want {
		t.Fatalf("PRURL = %q, want %q", got, want)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRunRecreatesPRWhenNoChecksReportedOnMergedPR(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	renamedBranch := "agent00-build-api-abcdef12"
	oldPRURL := "https://github.com/acme/repo/pull/42"
	newPRURL := "https://github.com/acme/repo/pull/43"
	noChecks := "no checks reported on the 'agent00-build-api' branch"

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + branch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, branch)},
		{cmd: prCreateCommand(repoDir, cfg, branch), res: execx.Result{Stdout: oldPRURL + "\n"}},
		{cmd: prChecksCommand(repoDir, oldPRURL), res: execx.Result{Stderr: noChecks + "\n"}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, oldPRURL), res: execx.Result{Stdout: `{"url":"` + oldPRURL + `","state":"MERGED","mergedAt":"2026-04-02T15:05:00Z"}`}},
		{cmd: branchMoveCommand(repoDir, renamedBranch)},
		{cmd: pushCommand(repoDir, renamedBranch)},
		{cmd: prCreateCommand(repoDir, cfg, renamedBranch), res: execx.Result{Stdout: newPRURL + "\n"}},
		{cmd: prChecksCommand(repoDir, newPRURL)},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }

	res := h.Run(context.Background(), cfg)
	if res.Err != nil {
		t.Fatalf("Run() err = %v", res.Err)
	}
	if got, want := res.Branch, renamedBranch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got, want := res.PRURL, newPRURL; got != want {
		t.Fatalf("PRURL = %q, want %q", got, want)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRunFallsBackToNoChecksWorkflowDispatchWhenRecreateStateLookupFails(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	prURL := "https://github.com/acme/repo/pull/42"
	noChecks := "no checks reported on the 'agent00-build-api' branch"

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + branch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, branch)},
		{cmd: prCreateCommand(repoDir, cfg, branch), res: execx.Result{Stdout: prURL + "\n"}},
		{cmd: prChecksCommand(repoDir, prURL), res: execx.Result{Stderr: noChecks + "\n"}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, prURL), err: errors.New("pr view failed")},
		{cmd: headCommitSHACommand(repoDir), res: execx.Result{Stdout: "abcdef123456"}},
		{cmd: prChecksCommand(repoDir, prURL), res: execx.Result{Stderr: noChecks}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, prURL, "id"), res: execx.Result{Stdout: fallbackPRStateJSON(branch, "abcdef123456")}},
		{cmd: fallbackCheckRollupCommand(repoDir), res: execx.Result{Stdout: checkRollupPageJSON(branch, "abcdef123456", "abcdef123456", "[]", false, "")}},
		emptyCommitCheckReads(repoDir, "acme/repo", "abcdef123456")[0],
		emptyCommitCheckReads(repoDir, "acme/repo", "abcdef123456")[1],
		{cmd: workflowDispatchCommand(repoDir, branch)},
		{cmd: prChecksCommand(repoDir, prURL)},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }
	h.Sleep = func(context.Context, time.Duration) error { return nil }

	res := h.Run(context.Background(), cfg)
	if res.Err != nil {
		t.Fatalf("Run() err = %v", res.Err)
	}
	if got, want := res.Branch, branch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got, want := res.PRURL, prURL; got != want {
		t.Fatalf("PRURL = %q, want %q", got, want)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRunFallsBackToNoChecksWorkflowDispatchWhenRecreateStateDecodeFails(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	prURL := "https://github.com/acme/repo/pull/42"
	noChecks := "no checks reported on the 'agent00-build-api' branch"

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + branch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, branch)},
		{cmd: prCreateCommand(repoDir, cfg, branch), res: execx.Result{Stdout: prURL + "\n"}},
		{cmd: prChecksCommand(repoDir, prURL), res: execx.Result{Stderr: noChecks + "\n"}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, prURL), res: execx.Result{Stdout: `{`}},
		{cmd: headCommitSHACommand(repoDir), res: execx.Result{Stdout: "abcdef123456"}},
		{cmd: prChecksCommand(repoDir, prURL), res: execx.Result{Stderr: noChecks}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, prURL, "id"), res: execx.Result{Stdout: fallbackPRStateJSON(branch, "abcdef123456")}},
		{cmd: fallbackCheckRollupCommand(repoDir), res: execx.Result{Stdout: checkRollupPageJSON(branch, "abcdef123456", "abcdef123456", "[]", false, "")}},
		emptyCommitCheckReads(repoDir, "acme/repo", "abcdef123456")[0],
		emptyCommitCheckReads(repoDir, "acme/repo", "abcdef123456")[1],
		{cmd: workflowDispatchCommand(repoDir, branch)},
		{cmd: prChecksCommand(repoDir, prURL)},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }
	h.Sleep = func(context.Context, time.Duration) error { return nil }

	res := h.Run(context.Background(), cfg)
	if res.Err != nil {
		t.Fatalf("Run() err = %v", res.Err)
	}
	if got, want := res.Branch, branch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got, want := res.PRURL, prURL; got != want {
		t.Fatalf("PRURL = %q, want %q", got, want)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRunClearsOldPRURLWhenRecreateFailsAfterBranchRename(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	guid := "abcdef123456"
	runDir := testRunDir(guid)
	agentsPath := filepath.Join(runDir, "AGENTS.md")
	repoDir := filepath.Join(runDir, "repo")
	targetDir := filepath.Join(repoDir, cfg.TargetSubdir)
	branch := "agent00-build-api"
	renamedBranch := "agent00-build-api-abcdef12"
	oldPRURL := "https://github.com/acme/repo/pull/42"
	noChecks := "no checks reported on the 'agent00-build-api' branch"
	createErr := errors.New("pr create failed")

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: execx.Command{Name: "git", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"--version"}}},
		{cmd: execx.Command{Name: "codex", Args: []string{"--help"}}},
		{cmd: execx.Command{Name: "gh", Args: []string{"auth", "status"}}},
		{cmd: cloneCommand(cfg, repoDir)},
		{cmd: branchCommand(repoDir, branch)},
		{cmd: pushDryRunCommand(repoDir, branch)},
		{cmd: codexCommand(targetDir, withAgentsPrompt(cfg.Prompt, agentsPath))},
		{cmd: statusCommand(repoDir), res: execx.Result{Stdout: "## " + branch + "\n M file.go\n"}},
		{cmd: addCommand(repoDir)},
		{cmd: commitCommand(repoDir, cfg.CommitMessage)},
		{cmd: pushCommand(repoDir, branch)},
		{cmd: prCreateCommand(repoDir, cfg, branch), res: execx.Result{Stdout: oldPRURL + "\n"}},
		{cmd: prChecksCommand(repoDir, oldPRURL), res: execx.Result{Stderr: noChecks + "\n"}, err: errors.New("checks unavailable")},
		{cmd: prStateViewCommand(repoDir, oldPRURL), res: execx.Result{Stdout: `{"url":"` + oldPRURL + `","state":"MERGED","mergedAt":"2026-04-02T15:05:00Z"}`}},
		{cmd: branchMoveCommand(repoDir, renamedBranch)},
		{cmd: pushCommand(repoDir, renamedBranch)},
		{cmd: prCreateCommand(repoDir, cfg, renamedBranch), err: createErr},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	h.Workspace = testWorkspaceManager(guid)
	h.TargetDirOK = func(path string) bool { return path == targetDir }

	res := h.Run(context.Background(), cfg)
	if res.Err == nil {
		t.Fatal("Run() err = nil, want non-nil")
	}
	if got, want := res.ExitCode, ExitPR; got != want {
		t.Fatalf("ExitCode = %d, want %d", got, want)
	}
	if got, want := res.Branch, renamedBranch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got := res.PRURL; got != "" {
		t.Fatalf("PRURL = %q, want empty", got)
	}
	if got := res.RepoResults[0].PRURL; got != "" {
		t.Fatalf("RepoResults[0].PRURL = %q, want empty", got)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}

func TestRecreatePullRequestClearsOldPRURLWhenCreateFailsAfterBranchRename(t *testing.T) {
	t.Parallel()

	cfg := sampleConfig()
	now := time.Date(2026, 4, 2, 15, 4, 5, 0, time.UTC)
	repoDir := filepath.Join(t.TempDir(), "repo")
	branch := "agent00-build-api"
	renamedBranch := "agent00-build-api-abcdef12"
	oldPRURL := "https://github.com/acme/repo/pull/42"
	createErr := errors.New("create failed")

	fake := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: prStateViewCommand(repoDir, oldPRURL), res: execx.Result{Stdout: `{"url":"` + oldPRURL + `","state":"MERGED","mergedAt":"2026-04-02T15:05:00Z"}`}},
		{cmd: branchMoveCommand(repoDir, renamedBranch)},
		{cmd: pushCommand(repoDir, renamedBranch)},
		{cmd: prCreateCommand(repoDir, cfg, renamedBranch), err: createErr},
	}}

	h := New(fake)
	h.Now = func() time.Time { return now }
	repo := &repoWorkspace{
		URL:                   cfg.RepoURL,
		Dir:                   repoDir,
		Branch:                branch,
		PRURL:                 oldPRURL,
		BaseBranch:            cfg.BaseBranch,
		CreateWorkBranch:      true,
		BranchCollisionSuffix: runBranchCollisionSuffix(now, "abcdef123456"),
	}

	recreated, err := h.recreatePullRequestIfClosed(context.Background(), repo, cfg)
	if !errors.Is(err, createErr) {
		t.Fatalf("recreatePullRequestIfClosed() error = %v, want %v", err, createErr)
	}
	if recreated {
		t.Fatal("recreatePullRequestIfClosed() recreated = true, want false")
	}
	if got, want := repo.Branch, renamedBranch; got != want {
		t.Fatalf("Branch = %q, want %q", got, want)
	}
	if got := repo.PRURL; got != "" {
		t.Fatalf("PRURL = %q, want empty after create failure", got)
	}
	if len(fake.exps) != 0 {
		t.Fatalf("unconsumed expectations: %d", len(fake.exps))
	}
}
