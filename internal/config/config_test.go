package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadSupportsJSONCAndSimplifiedFields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	jsonWithComments := `{
  // "version": "v1",
  "repo": "git@github.com:acme/repo.git",
  // "repoUrl": "git@github.com:acme/repo.git",
  "prompt": "Implement API change and update tests"
}

this can contain extra notes after the object`
	if err := os.WriteFile(path, []byte(jsonWithComments), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Version != "v1" {
		t.Fatalf("Version = %q, want v1", cfg.Version)
	}
	if cfg.RepoURL != "git@github.com:acme/repo.git" {
		t.Fatalf("RepoURL = %q", cfg.RepoURL)
	}
	if len(cfg.Repos) != 1 || cfg.Repos[0] != "git@github.com:acme/repo.git" {
		t.Fatalf("Repos = %#v", cfg.Repos)
	}
	if cfg.BaseBranch != "" {
		t.Fatalf("BaseBranch = %q, want empty for remote default", cfg.BaseBranch)
	}
	if cfg.TargetSubdir != "." {
		t.Fatalf("TargetSubdir = %q, want .", cfg.TargetSubdir)
	}
	if cfg.CommitMessage == "" || cfg.PRTitle == "" || cfg.PRBody == "" {
		t.Fatalf("expected defaults for commit/pr metadata, got: %+v", cfg)
	}
}

func TestLoadLeavesBaseBranchEmptyForRemoteDefault(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repoUrl": "git@github.com:acme/repo.git",
  "prompt": "fix tests"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.BaseBranch != "" {
		t.Fatalf("BaseBranch = %q, want empty for remote default", cfg.BaseBranch)
	}
}

func TestLoadRejectsSnakeCaseRunConfigAliases(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo_url": "git@github.com:acme/repo.git",
  "base_branch": "release",
  "target_subdir": ".",
  "prompt": "inspect screenshot",
  "github_handle": "@octocat",
  "images": [
    {"name":"shot.png","media_type":"image/png","data_base64":"aGVsbG8="}
  ]
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "unsupported field") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadRejectsSnakeCaseImageFields(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "inspect screenshot",
  "images": [
    {"name":"shot.png","media_type":"image/png","dataBase64":"aGVsbG8="}
  ]
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "images[0].media_type") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadPreservesDoubleSlashInsideStrings(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repoUrl": "https://github.com/acme/repo.git",
  "prompt": "Update docs that reference https://example.com/docs"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.RepoURL != "https://github.com/acme/repo.git" {
		t.Fatalf("RepoURL = %q", cfg.RepoURL)
	}
}

func TestLoadRejectsMissingRepo(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "prompt": "fix tests"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "repo, repoUrl, or repos[] is required") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadSupportsReposArray(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repos": [
    "git@github.com:acme/repo-one.git",
    "git@github.com:acme/repo-two.git"
  ],
  "prompt": "update both repos"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := len(cfg.Repos), 2; got != want {
		t.Fatalf("len(Repos) = %d, want %d", got, want)
	}
	if cfg.RepoURL != "git@github.com:acme/repo-one.git" {
		t.Fatalf("RepoURL = %q", cfg.RepoURL)
	}
}

func TestLoadSupportsAgentHarnessAndCommand(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "run task",
  "agentHarness": "CLAUDE",
  "agentCommand": "claude-custom"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := cfg.AgentHarness, "claude"; got != want {
		t.Fatalf("AgentHarness = %q, want %q", got, want)
	}
	if got, want := cfg.AgentCommand, "claude-custom"; got != want {
		t.Fatalf("AgentCommand = %q, want %q", got, want)
	}
}

func TestLoadSupportsGitHubHandleAsReviewer(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "ship change",
  "githubHandle": "@octocat"
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if got, want := cfg.GitHubHandle, "octocat"; got != want {
		t.Fatalf("GitHubHandle = %q, want %q", got, want)
	}
	if len(cfg.Reviewers) != 1 || cfg.Reviewers[0] != "octocat" {
		t.Fatalf("Reviewers = %#v, want [octocat]", cfg.Reviewers)
	}
}

func TestLoadTreatsNoneReviewerAsUnset(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "ship change",
  "reviewers": ["none"]
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Reviewers != nil {
		t.Fatalf("Reviewers = %#v, want nil", cfg.Reviewers)
	}
}

func TestLoadSupportsStructuredReviewConfig(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "review pull request",
  "review": {
    "prNumber": 42,
    "headBranch": "feature/improve-tests",
    "trigger": "github_notification",
    "notificationThreadId": "thread-123",
    "requestedReviewer": "@octocat",
    "writeback": "summary",
    "autoMerge": true
  }
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Review == nil {
		t.Fatal("Review = nil, want non-nil")
	}
	if got, want := cfg.Review.PRNumber, 42; got != want {
		t.Fatalf("Review.PRNumber = %d, want %d", got, want)
	}
	if got, want := cfg.Review.HeadBranch, "feature/improve-tests"; got != want {
		t.Fatalf("Review.HeadBranch = %q, want %q", got, want)
	}
	if got, want := cfg.Review.Trigger, "github-notification"; got != want {
		t.Fatalf("Review.Trigger = %q, want %q", got, want)
	}
	if got, want := cfg.Review.NotificationThreadID, "thread-123"; got != want {
		t.Fatalf("Review.NotificationThreadID = %q, want %q", got, want)
	}
	if got, want := cfg.Review.RequestedReviewer, "octocat"; got != want {
		t.Fatalf("Review.RequestedReviewer = %q, want %q", got, want)
	}
	if !cfg.Review.RequireRequestedReviewer {
		t.Fatal("Review.RequireRequestedReviewer = false, want true for github-notification trigger")
	}
	if got, want := cfg.Review.Writeback, "summary-comment"; got != want {
		t.Fatalf("Review.Writeback = %q, want %q", got, want)
	}
	if !cfg.Review.AutoMerge {
		t.Fatal("Review.AutoMerge = false, want true")
	}
	if got, want := cfg.Review.MergeMethod, "squash"; got != want {
		t.Fatalf("Review.MergeMethod = %q, want %q", got, want)
	}
}

func TestLoadTreatsEmptyReviewConfigAsUnset(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "review pull request",
  "review": {}
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Review != nil {
		t.Fatalf("Review = %#v, want nil", cfg.Review)
	}
}

func TestLoadSupportsReviewTaskHeadBranchSelector(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	json := `{
  "repo": "git@github.com:acme/repo.git",
  "prompt": "review pull request",
  "review": {
    "headBranch": "feature/improve-tests"
  }
}`
	if err := os.WriteFile(path, []byte(json), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if cfg.Review == nil {
		t.Fatal("Review = nil, want non-nil")
	}
	if got, want := cfg.Review.HeadBranch, "feature/improve-tests"; got != want {
		t.Fatalf("Review.HeadBranch = %q, want %q", got, want)
	}
}

func TestApplyDefaultsCombinesRepoURLAndRepos(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/primary.git",
		Repos: []string{
			"git@github.com:acme/secondary.git",
		},
		Prompt: "x",
	}
	cfg.ApplyDefaults()
	if got, want := len(cfg.Repos), 2; got != want {
		t.Fatalf("len(Repos) = %d, want %d", got, want)
	}
	if cfg.Repos[0] != "git@github.com:acme/primary.git" {
		t.Fatalf("Repos[0] = %q", cfg.Repos[0])
	}
	if cfg.RepoURL != "git@github.com:acme/primary.git" {
		t.Fatalf("RepoURL = %q", cfg.RepoURL)
	}
}

func TestApplyDefaultsNormalizesPromptImages(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "x",
		Images: []PromptImage{
			{Name: " shot.png ", MediaType: " image/png ", DataBase64: " Zm9v "},
			{},
		},
	}
	cfg.ApplyDefaults()

	if got, want := len(cfg.Images), 1; got != want {
		t.Fatalf("len(Images) = %d, want %d", got, want)
	}
	if got, want := cfg.Images[0].Name, "shot.png"; got != want {
		t.Fatalf("Images[0].Name = %q, want %q", got, want)
	}
	if got, want := cfg.Images[0].MediaType, "image/png"; got != want {
		t.Fatalf("Images[0].MediaType = %q, want %q", got, want)
	}
	if got, want := cfg.Images[0].DataBase64, "Zm9v"; got != want {
		t.Fatalf("Images[0].DataBase64 = %q, want %q", got, want)
	}
}

func TestApplyDefaultsMergesGitHubHandleIntoReviewers(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL:       "git@github.com:acme/repo.git",
		Prompt:        "x",
		GitHubHandle:  " @octocat ",
		Reviewers:     []string{"", "@octocat", "Acme/Platform", "acme/platform"},
		CommitMessage: "commit",
		PRTitle:       "title",
		PRBody:        "body",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.GitHubHandle, "octocat"; got != want {
		t.Fatalf("GitHubHandle = %q, want %q", got, want)
	}
	if got, want := len(cfg.Reviewers), 2; got != want {
		t.Fatalf("len(Reviewers) = %d, want %d (%#v)", got, want, cfg.Reviewers)
	}
	if got, want := cfg.Reviewers[0], "octocat"; got != want {
		t.Fatalf("Reviewers[0] = %q, want %q", got, want)
	}
	if got, want := cfg.Reviewers[1], "Acme/Platform"; got != want {
		t.Fatalf("Reviewers[1] = %q, want %q", got, want)
	}
}

func TestApplyDefaultsTreatsNoneReviewerAsUnset(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL:       "git@github.com:acme/repo.git",
		Prompt:        "x",
		GitHubHandle:  "@none",
		Reviewers:     []string{"none", "@octocat"},
		CommitMessage: "commit",
		PRTitle:       "title",
		PRBody:        "body",
	}
	cfg.ApplyDefaults()

	if got := cfg.GitHubHandle; got != "" {
		t.Fatalf("GitHubHandle = %q, want empty", got)
	}
	if got, want := len(cfg.Reviewers), 1; got != want {
		t.Fatalf("len(Reviewers) = %d, want %d (%#v)", got, want, cfg.Reviewers)
	}
	if got, want := cfg.Reviewers[0], "octocat"; got != want {
		t.Fatalf("Reviewers[0] = %q, want %q", got, want)
	}
}

func TestValidateRejectsUnsafeSubdir(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:       "v1",
		RepoURL:       "git@github.com:acme/repo.git",
		BaseBranch:    "main",
		TargetSubdir:  "../escape",
		Prompt:        "fix tests",
		CommitMessage: "commit",
		PRTitle:       "title",
		PRBody:        "body",
	}
	if err := cfg.Validate(); err == nil {
		t.Fatal("expected validation error, got nil")
	}
}

func TestValidateRejectsUnknownAgentHarness(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:      "v1",
		RepoURL:      "git@github.com:acme/repo.git",
		BaseBranch:   "main",
		TargetSubdir: ".",
		Prompt:       "fix tests",
		AgentHarness: "not-real",
	}
	cfg.ApplyDefaults()
	err := cfg.Validate()
	if err == nil {
		t.Fatal("Validate() error = nil, want unsupported agent harness error")
	}
	if !strings.Contains(err.Error(), "unsupported agentHarness") {
		t.Fatalf("Validate() error = %v, want unsupported agentHarness", err)
	}
}

func TestValidateAllowsRootSubdir(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:      "v1",
		RepoURL:      "git@github.com:acme/repo.git",
		BaseBranch:   "main",
		TargetSubdir: ".",
		Prompt:       "fix tests",
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestValidateAllowsSSHURLForm(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:      "v1",
		RepoURL:      "ssh://git@github.com/acme/repo.git",
		BaseBranch:   "main",
		TargetSubdir: ".",
		Prompt:       "fix tests",
	}
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestValidateRejectsMixedSSHURLStyles(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:      "v1",
		RepoURL:      "ssh://git@github.com:acme/repo.git",
		BaseBranch:   "main",
		TargetSubdir: ".",
		Prompt:       "fix tests",
	}
	cfg.ApplyDefaults()
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "mixed SSH URL styles") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateRejectsNestedRepositoryURL(t *testing.T) {
	t.Parallel()

	cfg := Config{
		Version:      "v1",
		Repos:        []string{"git@github.com:Molten-Bot/git@github.com:Molten-Bot/runtime-plugin.git"},
		BaseBranch:   "main",
		TargetSubdir: ".",
		Prompt:       "fix tests",
	}
	cfg.ApplyDefaults()
	err := cfg.Validate()
	if err == nil {
		t.Fatal("expected validation error, got nil")
	}
	if !strings.Contains(err.Error(), "nested repository URL") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestApplyDefaultsKeepsDefaultPRTitleUnprefixed(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "fix tests"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsKeepsCustomPRTitleUnprefixed(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRTitle: "release cleanup",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "release cleanup"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsRemovesExistingPRTitlePrefix(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRTitle: "agent00-release cleanup",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "release cleanup"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsTrimsGeneratedSuffixFromCustomPRTitle(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRTitle: "agent00-queue-dedup-needs-to-be-repo-base-branc-20260406-233219-575aeb56",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "queue-dedup-needs-to-be-repo-base-branc"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsTrimsGeneratedSuffixWithShortHashFromCustomPRTitle(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRTitle: "agent00-if-repo-history-is-being-used-the-text-b-20260407-002959-2fc3c",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "if-repo-history-is-being-used-the-text-b"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsTrimsGeneratedSuffixFromDefaultPRTitle(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "queue-dedup-needs-to-be-repo-base-branc-20260406-233219-575aeb56",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "queue-dedup-needs-to-be-repo-base-branc"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsTrimsGeneratedSuffixWithoutHashFromCustomPRTitle(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRTitle: "agent00-release-cleanup-20260407-002959",
	}
	cfg.ApplyDefaults()

	if got, want := cfg.PRTitle, "release-cleanup"; got != want {
		t.Fatalf("PRTitle = %q, want %q", got, want)
	}
}

func TestApplyDefaultsAppendsAgent00FooterToDefaultPRBody(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
	}
	cfg.ApplyDefaults()

	if !strings.Contains(cfg.PRBody, prBodyGeneratedByLine) {
		t.Fatalf("PRBody = %q, want Agent_00 header", cfg.PRBody)
	}
	if strings.Contains(cfg.PRBody, prBodyFormatReferenceLine) {
		t.Fatalf("PRBody = %q, want to omit deprecated PR format reference line", cfg.PRBody)
	}
	if !strings.Contains(cfg.PRBody, prBodyDefaultSummary) {
		t.Fatalf("PRBody = %q, want standardized summary text", cfg.PRBody)
	}
	if !strings.HasSuffix(cfg.PRBody, prBodyFooter) {
		t.Fatalf("PRBody = %q, want footer %q at the end", cfg.PRBody, prBodyFooter)
	}
	if !strings.Contains(cfg.PRBody, "Original task prompt:\n```text\nfix tests\n```") {
		t.Fatalf("PRBody = %q, want original prompt block", cfg.PRBody)
	}
}

func TestApplyDefaultsAppendsAgent00FooterToCustomPRBody(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRBody:  "Custom PR body.",
	}
	cfg.ApplyDefaults()

	if !strings.Contains(cfg.PRBody, "Custom PR body.") {
		t.Fatalf("PRBody = %q, want to preserve the custom body", cfg.PRBody)
	}
	if strings.Contains(cfg.PRBody, prBodyFormatReferenceLine) {
		t.Fatalf("PRBody = %q, want to omit deprecated PR format reference line", cfg.PRBody)
	}
	if !strings.Contains(cfg.PRBody, prBodyDefaultSummary+"\n\nCustom PR body.") {
		t.Fatalf("PRBody = %q, want custom body preserved after standardized summary text", cfg.PRBody)
	}
	if !strings.Contains(cfg.PRBody, "Original task prompt:\n```text\nfix tests\n```") {
		t.Fatalf("PRBody = %q, want original prompt block", cfg.PRBody)
	}
	if !strings.HasSuffix(cfg.PRBody, prBodyFooter) {
		t.Fatalf("PRBody = %q, want footer %q at the end", cfg.PRBody, prBodyFooter)
	}
}

func TestApplyDefaultsDoesNotDuplicateAgent00Footer(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRBody:  "Custom PR body.\n\n" + prBodyFooter,
	}
	cfg.ApplyDefaults()

	if got := strings.Count(cfg.PRBody, "https://molten.bot/agent_00?source=pr"); got != 1 {
		t.Fatalf("PRBody contains %d CTA links, want exactly 1: %q", got, cfg.PRBody)
	}
}

func TestApplyDefaultsRemovesLegacyPRFormatReferenceLine(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRBody: strings.Join([]string{
			prBodyFormatReferenceLine,
			"Custom PR body.",
			"Original task prompt:\n```text\nold prompt\n```",
			prBodyFooter,
		}, "\n\n"),
	}
	cfg.ApplyDefaults()

	if got := strings.Count(cfg.PRBody, prBodyGeneratedByLine); got != 1 {
		t.Fatalf("PRBody contains %d generated-by markers, want 1: %q", got, cfg.PRBody)
	}
	if got := strings.Count(cfg.PRBody, prBodyFormatReferenceLine); got != 0 {
		t.Fatalf("PRBody contains %d format-reference markers, want 0: %q", got, cfg.PRBody)
	}
	if strings.Contains(cfg.PRBody, "Agent summary of issue resolution:") {
		t.Fatalf("PRBody retained legacy summary heading: %q", cfg.PRBody)
	}
	if !strings.Contains(cfg.PRBody, prBodyDefaultSummary+"\n\nCustom PR body.") {
		t.Fatalf("PRBody = %q, want default summary followed by custom body", cfg.PRBody)
	}
}

func TestApplyDefaultsDoesNotDuplicateOriginalPromptInCustomPRBody(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "fix tests",
		PRBody:  "Custom PR body.\n\nOriginal task prompt:\n```text\nfix tests\n```",
	}
	cfg.ApplyDefaults()

	if got := strings.Count(cfg.PRBody, "Original task prompt:"); got != 1 {
		t.Fatalf("PRBody contains %d original prompt headings, want 1: %q", got, cfg.PRBody)
	}
	if got := strings.Count(cfg.PRBody, "fix tests"); got != 1 {
		t.Fatalf("PRBody contains %d prompt copies, want 1: %q", got, cfg.PRBody)
	}
}

func TestApplyDefaultsReplacesStaleOriginalPromptBlock(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "review the pull request",
		PRBody:  "Custom PR body.\n\nOriginal task prompt:\n```text\nfix tests\n```",
	}
	cfg.ApplyDefaults()

	if strings.Contains(cfg.PRBody, "fix tests") {
		t.Fatalf("PRBody retained stale prompt block: %q", cfg.PRBody)
	}
	if !strings.Contains(cfg.PRBody, "Original task prompt:\n```text\nreview the pull request\n```") {
		t.Fatalf("PRBody = %q, want updated prompt block", cfg.PRBody)
	}
}

func TestApplyDefaultsRemovesStalePromptWithTrailingFenceWhitespace(t *testing.T) {
	t.Parallel()

	cfg := Config{
		RepoURL: "git@github.com:acme/repo.git",
		Prompt:  "review the pull request",
		PRBody:  "Custom summary.\n\nOriginal task prompt:\n````text\n``` \nStale prompt.\n```` \t\n\nAdditional summary.",
	}
	cfg.ApplyDefaults()

	want := prBodyGeneratedByLine + "\n\n" + prBodyDefaultSummary +
		"\n\nCustom summary.\n\nAdditional summary.\n\nOriginal task prompt:\n```text\nreview the pull request\n```\n\n" + prBodyFooter
	if cfg.PRBody != want {
		t.Fatalf("PRBody = %q, want %q", cfg.PRBody, want)
	}
}

func TestGitHubIssuePriorityFromLegacyClaim(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GitHubIssue: &GitHubIssueConfig{Repository: "example/repo", Number: 42, Claim: &GitHubIssueClaim{}},
		Prompt:      "Complete GitHub issue example/repo#42: Example\n\nLabels: ready-for-agent, priority:P1, priority:P0\n\n## Harness execution context\n\n## Issue description\nLabels: priority:P0",
	}
	if got := cfg.GitHubIssuePriority(); got != "P0" {
		t.Fatalf("legacy claim priority = %q, want P0", got)
	}
	cfg.GitHubIssue.Priority = "P1"
	if got := cfg.GitHubIssuePriority(); got != "P1" {
		t.Fatalf("captured priority = %q, want P1", got)
	}
	cfg.GitHubIssue.Priority = ""
	cfg.Prompt = strings.Replace(cfg.Prompt, "Labels: ready-for-agent, priority:P1, priority:P0\n", "Labels: ready-for-agent\n", 1)
	if got := cfg.GitHubIssuePriority(); got != "" {
		t.Fatalf("issue body supplied priority %q", got)
	}
}
