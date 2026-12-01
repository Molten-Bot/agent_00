package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/githubassets"
	"github.com/Molten-Bot/agent_00/internal/jsonx"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
)

const (
	DefaultRepositoryOwner = "Molten-Bot"
	DefaultRepositoryName  = "agent_00"
	DefaultRepositoryURL   = "git@github.com:" + DefaultRepositoryOwner + "/" + DefaultRepositoryName + ".git"
	DefaultResponseMode    = "caveman-full"
	DisabledResponseMode   = "off"
)

const prBodyGeneratedByLine = "Proposed changes from Agent_00"

// Kept for backward compatibility so legacy/custom PR bodies are normalized.
const prBodyFormatReferenceLine = "Standard PR format reference: https://github.com/" + DefaultRepositoryOwner + "/" + DefaultRepositoryName + "/pull/580"
const prBodyDefaultSummary = "This PR implements the requested changes described below.\nBuilt using AI-assisted engineering and reviewed before submission.\nOnly relevant files were modified."
const prBodyFooter = "Curious how this was built? See how AI agents can help with your own projects: [Agent_00](https://molten.bot/code?source=pr)"
const prBodyPromptHeading = "Original task prompt:"
const githubPRBodyMaxBytes = 65_536 // A byte limit also fits GitHub's character limit.

// InputWorkflowInstructionsSeparator starts the appended app workflow task instructions.
const InputWorkflowInstructionsSeparator = "\n\nWorkflow instructions:\n"

// Config is the v1 public contract for a harness run.
type Config struct {
	Complexity               string               `json:"complexity,omitempty"`
	Version                  string               `json:"version"`
	RepoURL                  string               `json:"repoUrl"`
	Repo                     string               `json:"repo"`
	Repos                    []string             `json:"repos"`
	LibraryTaskName          string               `json:"libraryTaskName,omitempty"`
	LibraryTaskDisplayName   string               `json:"libraryTaskDisplayName,omitempty"`
	RequiresNonDefaultBranch bool                 `json:"requiresNonDefaultBranch,omitempty"`
	ResponseMode             string               `json:"responseMode,omitempty"`
	AgentHarness             string               `json:"agentHarness,omitempty"`
	AgentCommand             string               `json:"agentCommand,omitempty"`
	BaseBranch               string               `json:"baseBranch"`
	TargetSubdir             string               `json:"targetSubdir"`
	Prompt                   string               `json:"prompt"`
	Images                   []PromptImage        `json:"images,omitempty"`
	Assets                   []githubassets.Asset `json:"assets,omitempty"`
	CommitMessage            string               `json:"commitMessage"`
	PRTitle                  string               `json:"prTitle"`
	PRBody                   string               `json:"prBody"`
	Labels                   []string             `json:"labels"`
	GitHubHandle             string               `json:"githubHandle"`
	Reviewers                []string             `json:"reviewers"`
	Draft                    bool                 `json:"draft,omitempty"`
	AssignCreator            *bool                `json:"assignCreator,omitempty"`
	Workflow                 *WorkflowRunConfig   `json:"workflow,omitempty"`
	Review                   *ReviewConfig        `json:"review,omitempty"`
	GitHubIssue              *GitHubIssueConfig   `json:"githubIssue,omitempty"`
}

// AssignCreatorEnabled reports whether newly created pull requests and worked
// GitHub issues should be assigned to the authenticated GitHub user. It is on
// by default so existing run configs retain the default behavior.
func (c Config) AssignCreatorEnabled() bool {
	return c.AssignCreator == nil || *c.AssignCreator
}

// GitHubIssueConfig preserves the GitHub issue that originated a run.
type GitHubIssueConfig struct {
	Repository string            `json:"repository"`
	Number     int               `json:"number"`
	Title      string            `json:"title,omitempty"`
	Priority   string            `json:"priority,omitempty"`
	URL        string            `json:"url"`
	LinkMode   string            `json:"linkMode,omitempty"`
	Claim      *GitHubIssueClaim `json:"claim,omitempty"`
}

// GitHubIssuePriority captures the highest supported priority label.
func GitHubIssuePriority(labels []string) string {
	priority := ""
	for _, label := range labels {
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "priority:p0":
			return "P0"
		case "priority:p1":
			priority = "P1"
		}
	}
	return priority
}

// GitHubIssuePriorityRank orders issue admission, with higher ranks first.
func GitHubIssuePriorityRank(priority string) int {
	switch priority {
	case "P0":
		return 2
	case "P1":
		return 1
	default:
		return 0
	}
}

// GitHubIssuePriority returns the captured priority, including claims saved
// before priority had its own field in the task configuration.
func (c Config) GitHubIssuePriority() string {
	issue := c.GitHubIssue
	if issue == nil {
		return ""
	}
	if issue.Priority != "" || issue.Claim == nil {
		return issue.Priority
	}
	header, _, found := strings.Cut(c.Prompt, "\n## Harness execution context\n")
	if !found || !strings.HasPrefix(header, fmt.Sprintf("Complete GitHub issue %s#%d: ", issue.Repository, issue.Number)) {
		return ""
	}
	for line := range strings.SplitSeq(header, "\n") {
		if labels, ok := strings.CutPrefix(line, "Labels: "); ok {
			return GitHubIssuePriority(strings.Split(labels, ","))
		}
	}
	return ""
}

// GitHubIssueTitle returns the issue title captured when the run was admitted.
func (c Config) GitHubIssueTitle() string {
	issue := c.GitHubIssue
	if issue == nil {
		return ""
	}
	if title := strings.TrimSpace(issue.Title); title != "" {
		return title
	}
	// Older admitted runs captured the title only in the generated prompt.
	firstLine, _, _ := strings.Cut(strings.TrimSpace(c.Prompt), "\n")
	prefix := fmt.Sprintf("Complete GitHub issue %s#%d: ", issue.Repository, issue.Number)
	title, ok := strings.CutPrefix(firstLine, prefix)
	if !ok {
		return ""
	}
	return strings.TrimSpace(title)
}

// GitHubIssueClaim pins an issue task to its reserved remote branch. The claim
// ID identifies durable admission state; it is not an authentication secret.
type GitHubIssueClaim struct {
	ID             string `json:"id"`
	Branch         string `json:"branch"`
	BaseBranch     string `json:"baseBranch"`
	ExclusionLabel string `json:"exclusionLabel"`
	Attempt        int    `json:"attempt"`
}

const (
	GitHubIssueLinkReference = "reference"
	GitHubIssueLinkClose     = "close"
)

// PromptImage captures one prompt image attachment.
type PromptImage struct {
	Name       string `json:"name,omitempty"`
	MediaType  string `json:"mediaType,omitempty"`
	DataBase64 string `json:"dataBase64,omitempty"`
}

// UnmarshalJSON accepts the canonical object shape and legacy base64 data URI
// strings emitted by older task producers.
func (p *PromptImage) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if bytes.Equal(data, []byte("null")) {
		*p = PromptImage{}
		return nil
	}
	if len(data) > 0 && data[0] == '"' {
		var raw string
		if err := json.Unmarshal(data, &raw); err != nil {
			return err
		}
		image, err := promptImageFromDataURI(raw)
		if err != nil {
			return err
		}
		*p = image
		return nil
	}

	type promptImageAlias PromptImage
	var parsed promptImageAlias
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*p = PromptImage(parsed)
	return nil
}

func promptImageFromDataURI(value string) (PromptImage, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return PromptImage{}, nil
	}
	if len(value) < len("data:") || !strings.EqualFold(value[:len("data:")], "data:") {
		return PromptImage{}, fmt.Errorf("prompt image string must be a base64 data URI")
	}

	metadata, dataBase64, ok := strings.Cut(value[len("data:"):], ",")
	if !ok {
		return PromptImage{}, fmt.Errorf("prompt image data URI is missing base64 data")
	}

	mediaType := ""
	hasBase64 := false
	for idx, part := range strings.Split(metadata, ";") {
		part = strings.TrimSpace(part)
		if idx == 0 {
			mediaType = strings.ToLower(part)
			continue
		}
		if strings.EqualFold(part, "base64") {
			hasBase64 = true
		}
	}
	if !hasBase64 {
		return PromptImage{}, fmt.Errorf("prompt image data URI must be base64 encoded")
	}
	if mediaType == "" {
		return PromptImage{}, fmt.Errorf("prompt image data URI must include an image MIME type")
	}

	return PromptImage{
		MediaType:  mediaType,
		DataBase64: strings.TrimSpace(dataBase64),
	}, nil
}

const DefaultExecutionWorkflowID = "default-execution"

// WorkflowRunConfig records the captured execution policy.
type WorkflowRunConfig struct {
	// OriginalInputPrompt preserves the app submission before workflow task instructions.
	OriginalInputPrompt string `json:"originalInputPrompt,omitempty"`

	DefaultApplied bool              `json:"defaultApplied,omitempty"`
	Instructions   string            `json:"instructions,omitempty"`
	ID             string            `json:"id"`
	EventID        string            `json:"eventId"`
	Name           string            `json:"name"`
	ReviewCycles   int               `json:"reviewCycles"`
	ReviewAgent    ReviewAgentConfig `json:"reviewAgent,omitzero"`
	PolicyHash     string            `json:"policyHash,omitempty"`
	RepairPRURL    string            `json:"repairPrUrl,omitempty"`
	PRAssignee     string            `json:"prAssignee,omitempty"`
	PRLabels       []string          `json:"prLabels,omitempty"`
	ResumePRURL    string            `json:"resumePrUrl,omitempty"`
	ResumePRURLs   []string          `json:"resumePrUrls,omitempty"`
	DetachedReview bool              `json:"detachedReview,omitempty"`
}

func (w *WorkflowRunConfig) IsDefaultExecution() bool {
	return w != nil && w.ID == DefaultExecutionWorkflowID
}

type ReviewAgentConfig struct {
	Instructions string `json:"instructions,omitempty"`
	Complexity   string `json:"complexity,omitempty"`
}

func (c ReviewAgentConfig) Validate() error {
	if c.Complexity != "" && !agentruntime.ValidComplexity(c.Complexity) {
		return fmt.Errorf("review agent complexity must be easy, standard, or advanced")
	}
	return nil
}

// ReviewConfig captures structured pull-request review context for review tasks.
type ReviewConfig struct {
	PRNumber                 int    `json:"prNumber,omitempty"`
	PRURL                    string `json:"prUrl,omitempty"`
	HeadBranch               string `json:"headBranch,omitempty"`
	Trigger                  string `json:"trigger,omitempty"`
	NotificationThreadID     string `json:"notificationThreadId,omitempty"`
	RequestedReviewer        string `json:"requestedReviewer,omitempty"`
	RequireRequestedReviewer bool   `json:"requireRequestedReviewer,omitempty"`
	Writeback                string `json:"writeback,omitempty"`
	AutoMerge                bool   `json:"autoMerge,omitempty"`
	MergeMethod              string `json:"mergeMethod,omitempty"`
}

// UnmarshalJSON supports canonical camelCase keys plus the "branch" alias for baseBranch.
func (c *Config) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if err := rejectSnakeCaseRunConfigFields(raw); err != nil {
		return err
	}
	if err := rejectNonCanonicalGuardFields(raw); err != nil {
		return err
	}

	type configAlias Config
	var parsed configAlias
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	*c = Config(parsed)

	var aliases struct {
		Branch string `json:"branch"`
	}
	if err := json.Unmarshal(data, &aliases); err != nil {
		return err
	}

	if strings.TrimSpace(c.BaseBranch) == "" {
		c.BaseBranch = stringsx.FirstNonEmpty(aliases.Branch)
	}

	return nil
}

func rejectSnakeCaseRunConfigFields(raw map[string]json.RawMessage) error {
	forbidden := map[string]string{
		"repo_url":                    "repoUrl",
		"base_branch":                 "baseBranch",
		"target_subdir":               "targetSubdir",
		"agent_harness":               "agentHarness",
		"agent_command":               "agentCommand",
		"commit_message":              "commitMessage",
		"pr_title":                    "prTitle",
		"pr_body":                     "prBody",
		"github_handle":               "githubHandle",
		"github_issue":                "githubIssue",
		"library_task_name":           "libraryTaskName",
		"library_task_display_name":   "libraryTaskDisplayName",
		"response_mode":               "responseMode",
		"requires_non_default_branch": "requiresNonDefaultBranch",
	}
	for legacy, canonical := range forbidden {
		if _, ok := raw[legacy]; ok {
			return fmt.Errorf("json: unsupported field %q; use %q", legacy, canonical)
		}
	}
	if err := rejectSnakeCaseImageFields(raw["images"]); err != nil {
		return err
	}
	return rejectSnakeCaseGitHubIssueFields(raw["githubIssue"])
}

func rejectSnakeCaseGitHubIssueFields(rawIssue json.RawMessage) error {
	if len(rawIssue) == 0 {
		return nil
	}
	var issue map[string]json.RawMessage
	if err := json.Unmarshal(rawIssue, &issue); err != nil {
		return nil
	}
	if _, ok := issue["link_mode"]; ok {
		return fmt.Errorf("json: unsupported field %q; use %q", "githubIssue.link_mode", "githubIssue.linkMode")
	}
	return nil
}

func rejectNonCanonicalGuardFields(raw map[string]json.RawMessage) error {
	for _, canonical := range []string{"libraryTaskName", "requiresNonDefaultBranch"} {
		for key := range raw {
			if key != canonical && strings.EqualFold(key, canonical) {
				return fmt.Errorf("json: unsupported field %q; use %q", key, canonical)
			}
		}
	}
	return nil
}

func rejectSnakeCaseImageFields(rawImages json.RawMessage) error {
	if len(rawImages) == 0 {
		return nil
	}
	var images []map[string]json.RawMessage
	if err := json.Unmarshal(rawImages, &images); err != nil {
		return nil
	}
	for idx, image := range images {
		if _, ok := image["media_type"]; ok {
			return fmt.Errorf("json: unsupported field %q; use %q", fmt.Sprintf("images[%d].media_type", idx), fmt.Sprintf("images[%d].mediaType", idx))
		}
		if _, ok := image["data_base64"]; ok {
			return fmt.Errorf("json: unsupported field %q; use %q", fmt.Sprintf("images[%d].data_base64", idx), fmt.Sprintf("images[%d].dataBase64", idx))
		}
	}
	return nil
}

// Load reads and validates a JSON/JSONC config from disk.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	cleaned := jsonx.StripLineComments(data)
	var cfg Config
	dec := json.NewDecoder(bytes.NewReader(cleaned))
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config json: %w", err)
	}

	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ApplyDefaults normalizes aliases and fills optional values.
func (c *Config) ApplyDefaults() {
	c.Version = strings.TrimSpace(c.Version)
	if c.Version == "" {
		c.Version = "v1"
	}

	repos := c.RepoList()
	c.Repos = repos
	if len(repos) > 0 {
		c.RepoURL = repos[0]
		c.Repo = repos[0]
	}
	c.LibraryTaskName = strings.TrimSpace(c.LibraryTaskName)
	c.LibraryTaskDisplayName = strings.TrimSpace(c.LibraryTaskDisplayName)
	rawResponseMode := strings.TrimSpace(c.ResponseMode)
	if normalized, ok := normalizeResponseMode(rawResponseMode); ok {
		c.ResponseMode = normalized
	} else {
		c.ResponseMode = strings.ToLower(rawResponseMode)
	}

	c.BaseBranch = strings.TrimSpace(c.BaseBranch)

	c.TargetSubdir = strings.TrimSpace(c.TargetSubdir)
	if c.TargetSubdir == "" {
		c.TargetSubdir = "."
	}

	c.AgentHarness = strings.ToLower(strings.TrimSpace(c.AgentHarness))
	if c.AgentHarness == "" {
		c.AgentHarness = strings.ToLower(strings.TrimSpace(os.Getenv("HARNESS_AGENT_HARNESS")))
	}

	c.AgentCommand = strings.TrimSpace(c.AgentCommand)
	if c.AgentCommand == "" {
		c.AgentCommand = strings.TrimSpace(os.Getenv("HARNESS_AGENT_COMMAND"))
	}

	c.Prompt = strings.TrimSpace(c.Prompt)
	c.Images = normalizePromptImages(c.Images)
	c.GitHubHandle = normalizeReviewer(c.GitHubHandle)
	c.Reviewers = mergeReviewers(c.Reviewers, c.GitHubHandle)
	c.Review = normalizeReviewConfig(c.Review)

	if strings.TrimSpace(c.CommitMessage) == "" {
		c.CommitMessage = defaultCommitMessage(c.Prompt)
	}
	if issueTitle := c.GitHubIssueTitle(); issueTitle != "" {
		c.PRTitle = issueTitle
	} else if strings.TrimSpace(c.PRTitle) == "" {
		c.PRTitle = defaultPRTitle(c.Prompt)
	} else {
		c.PRTitle = normalizePRTitle(c.PRTitle)
	}
	c.PRBody = NormalizePRBody(c.PRBody, c.Prompt)
}

// Validate checks required values and path safety.
func (c Config) Validate() error {
	if c.Complexity != "" && !agentruntime.ValidComplexity(c.Complexity) {
		return fmt.Errorf("complexity must be easy, standard, or advanced")
	}
	if c.Workflow != nil {
		if c.Workflow.ID == "" || c.Workflow.EventID == "" || c.Workflow.ReviewCycles < 0 || c.Workflow.ReviewCycles > 10 {
			return fmt.Errorf("invalid workflow run snapshot")
		}
		if (c.Workflow.ResumePRURL != "" || len(c.Workflow.ResumePRURLs) > 0) && (c.Workflow.RepairPRURL != "" || c.Review != nil) {
			return fmt.Errorf("a workflow PR metadata retry cannot also be a repair or review task")
		}
		if c.Workflow.ResumePRURL != "" && len(c.RepoList()) != 1 {
			return fmt.Errorf("single pull request retry requires one repository")
		}
		if len(c.Workflow.ResumePRURLs) > 0 && (!c.Workflow.IsDefaultExecution() || c.Workflow.ResumePRURL != "" || c.GitHubIssue != nil || len(c.RepoList()) < 2) {
			return fmt.Errorf("multi-repository review retry requires a default execution policy and its published targets")
		}
		if c.Workflow.DetachedReview && (!c.Workflow.DefaultApplied || c.Workflow.ResumePRURL == "" || c.GitHubIssue != nil) {
			return fmt.Errorf("detached workflow review requires a captured policy and its original pull request")
		}
		if err := c.Workflow.ReviewAgent.Validate(); err != nil {
			return err
		}
		if c.Workflow.DefaultApplied && (c.Workflow.ReviewCycles == 0 || c.Workflow.ReviewAgent.Complexity == "") {
			return fmt.Errorf("invalid default execution policy snapshot")
		}
	}
	if strings.TrimSpace(c.Version) == "" {
		return fmt.Errorf("version is required")
	}
	if c.Version != "v1" {
		return fmt.Errorf("unsupported version %q", c.Version)
	}
	repos := c.RepoList()
	if len(repos) == 0 {
		return fmt.Errorf("one of repo, repoUrl, or repos[] is required")
	}
	for _, repo := range repos {
		if err := validateRepoRef(repo); err != nil {
			return err
		}
	}
	if strings.TrimSpace(c.TargetSubdir) == "" {
		return fmt.Errorf("targetSubdir is required")
	}
	if err := validateSubdir(c.TargetSubdir); err != nil {
		return err
	}
	if strings.TrimSpace(c.Prompt) == "" {
		return fmt.Errorf("prompt is required")
	}
	if c.RequiresNonDefaultBranch {
		branch := normalizeRequiredNonDefaultBranch(c.BaseBranch)
		if branch == "" {
			return fmt.Errorf("baseBranch is required when requiresNonDefaultBranch is true")
		}
		if isProtectedDefaultBranchName(branch) {
			return fmt.Errorf("baseBranch %q is a protected default branch name and cannot be used when requiresNonDefaultBranch is true", branch)
		}
	}
	if err := validateReviewConfig(c.Review, repos); err != nil {
		return err
	}
	if err := validateGitHubIssueConfig(c.GitHubIssue); err != nil {
		return err
	}
	if _, ok := normalizeResponseMode(c.ResponseMode); !ok {
		return fmt.Errorf(
			"unsupported responseMode %q; supported values: %s",
			c.ResponseMode,
			strings.Join(SupportedResponseModesWithDefault(), ", "),
		)
	}
	if _, err := agentruntime.Resolve(c.AgentHarness, c.AgentCommand); err != nil {
		return err
	}
	for i, image := range c.Images {
		if err := validatePromptImage(image, i); err != nil {
			return err
		}
	}
	if err := githubassets.Validate(c.Assets); err != nil {
		return err
	}
	if strings.TrimSpace(c.CommitMessage) == "" {
		return fmt.Errorf("commitMessage is required")
	}
	if strings.TrimSpace(c.PRTitle) == "" {
		return fmt.Errorf("prTitle is required")
	}
	if strings.TrimSpace(c.PRBody) == "" {
		return fmt.Errorf("prBody is required")
	}
	return nil
}

func validateGitHubIssueConfig(issue *GitHubIssueConfig) error {
	if issue == nil {
		return nil
	}
	repository := strings.TrimSpace(issue.Repository)
	parts := strings.Split(repository, "/")
	if !ValidGitHubRepository(repository) {
		return fmt.Errorf("githubIssue.repository must be OWNER/REPO")
	}
	if issue.Number <= 0 {
		return fmt.Errorf("githubIssue.number must be positive")
	}
	if claim := issue.Claim; claim != nil {
		if claim.ID == "" || claim.Branch != fmt.Sprintf("agent00-issue-%d", issue.Number) || strings.TrimSpace(claim.BaseBranch) == "" || claim.BaseBranch == claim.Branch || strings.TrimSpace(claim.ExclusionLabel) == "" || claim.Attempt < 1 {
			return fmt.Errorf("githubIssue.claim requires an ID, deterministic issue branch, distinct base branch, exclusion label, and positive attempt")
		}
	}
	parsedURL, err := url.Parse(strings.TrimSpace(issue.URL))
	if err != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" || parsedURL.User != nil {
		return fmt.Errorf("githubIssue.url must be an absolute HTTPS issue URL")
	}
	urlParts := strings.Split(strings.Trim(parsedURL.Path, "/"), "/")
	if len(urlParts) != 4 || urlParts[0] != parts[0] || urlParts[1] != parts[1] || urlParts[2] != "issues" || urlParts[3] != fmt.Sprint(issue.Number) {
		return fmt.Errorf("githubIssue.url must identify githubIssue.repository and githubIssue.number")
	}
	mode := strings.ToLower(strings.TrimSpace(issue.LinkMode))
	if mode != "" && mode != GitHubIssueLinkReference && mode != GitHubIssueLinkClose {
		return fmt.Errorf("githubIssue.linkMode must be reference or close")
	}
	return nil
}

// ValidGitHubRepository reports whether value is an OWNER/REPO path.
func ValidGitHubRepository(value string) bool {
	owner, repo, ok := strings.Cut(value, "/")
	return ok && validGitHubIssuePathPart(owner) && validGitHubIssuePathPart(repo)
}

func validGitHubIssuePathPart(value string) bool {
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, char := range value {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || char == '-' || char == '_' || char == '.') {
			return false
		}
	}
	return true
}

func normalizeRequiredNonDefaultBranch(branch string) string {
	branch = strings.TrimSpace(branch)
	branch = strings.TrimPrefix(branch, "refs/heads/")
	branch = strings.TrimPrefix(branch, "origin/")
	return branch
}

func isProtectedDefaultBranchName(branch string) bool {
	switch normalizeRequiredNonDefaultBranch(branch) {
	case "main", "master", "trunk":
		return true
	default:
		return false
	}
}

// RepoList returns the normalized list of repositories for this run.
func (c Config) RepoList() []string {
	repoURL := strings.TrimSpace(c.RepoURL)
	if repoURL == "" && strings.TrimSpace(c.Repo) != "" {
		repoURL = strings.TrimSpace(c.Repo)
	}

	repos := normalizeNonEmptyStrings(c.Repos)
	if repoURL != "" {
		repos = prependIfMissing(repos, repoURL)
	}
	return repos
}

func normalizePromptImages(images []PromptImage) []PromptImage {
	if len(images) == 0 {
		return nil
	}
	out := make([]PromptImage, 0, len(images))
	for _, image := range images {
		image.Name = strings.TrimSpace(image.Name)
		image.MediaType = strings.TrimSpace(image.MediaType)
		image.DataBase64 = strings.TrimSpace(image.DataBase64)
		if image.Name == "" && image.MediaType == "" && image.DataBase64 == "" {
			continue
		}
		out = append(out, image)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

var supportedResponseModes = []string{
	DisabledResponseMode,
	"caveman-lite",
	"caveman-full",
	"caveman-ultra",
	"caveman-wenyan-lite",
	"caveman-wenyan-full",
	"caveman-wenyan-ultra",
}

// SupportedResponseModes returns the canonical non-default response modes.
func SupportedResponseModes() []string {
	return append([]string(nil), supportedResponseModes...)
}

// SupportedResponseModesWithDefault returns canonical response modes plus the default alias.
func SupportedResponseModesWithDefault() []string {
	return append([]string{"default"}, supportedResponseModes...)
}

// NormalizeResponseMode returns the canonical response mode. "off" disables caveman compression.
func NormalizeResponseMode(mode string) string {
	normalized, ok := normalizeResponseMode(mode)
	if !ok {
		return ""
	}
	return normalized
}

func normalizeResponseMode(mode string) (string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(mode))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case "", "default":
		return DefaultResponseMode, true
	case DisabledResponseMode, "none", "normal":
		return DisabledResponseMode, true
	case "caveman":
		return DefaultResponseMode, true
	case "caveman-lite", "caveman-full", "caveman-ultra":
		return normalized, true
	case "wenyan", "wenyan-full", "caveman-wenyan", "caveman-wenyan-full":
		return "caveman-wenyan-full", true
	case "wenyan-lite", "caveman-wenyan-lite":
		return "caveman-wenyan-lite", true
	case "wenyan-ultra", "caveman-wenyan-ultra":
		return "caveman-wenyan-ultra", true
	default:
		return "", false
	}
}

func normalizeReviewConfig(review *ReviewConfig) *ReviewConfig {
	if review == nil {
		return nil
	}

	rawTrigger := strings.TrimSpace(review.Trigger)
	trigger := normalizeReviewTrigger(rawTrigger)
	if trigger == "" && rawTrigger != "" {
		trigger = strings.ReplaceAll(strings.ToLower(rawTrigger), "_", "-")
	}
	rawWriteback := strings.TrimSpace(review.Writeback)
	writeback := normalizeReviewWriteback(rawWriteback)
	if writeback == "" && rawWriteback != "" {
		writeback = strings.ReplaceAll(strings.ToLower(rawWriteback), "_", "-")
	}
	rawMergeMethod := strings.TrimSpace(review.MergeMethod)
	mergeMethod := normalizeReviewMergeMethod(rawMergeMethod)
	if mergeMethod == "" && rawMergeMethod != "" {
		mergeMethod = strings.ToLower(rawMergeMethod)
	}

	normalized := &ReviewConfig{
		PRNumber:                 review.PRNumber,
		PRURL:                    strings.TrimSpace(review.PRURL),
		HeadBranch:               strings.TrimSpace(review.HeadBranch),
		Trigger:                  trigger,
		NotificationThreadID:     strings.TrimSpace(review.NotificationThreadID),
		RequestedReviewer:        normalizeReviewer(review.RequestedReviewer),
		RequireRequestedReviewer: review.RequireRequestedReviewer,
		Writeback:                writeback,
		AutoMerge:                review.AutoMerge,
		MergeMethod:              mergeMethod,
	}
	if normalized.Trigger == "github-notification" {
		normalized.RequireRequestedReviewer = true
	}
	if normalized.AutoMerge && normalized.MergeMethod == "" {
		normalized.MergeMethod = "squash"
	}
	if !reviewConfigHasMeaningfulValue(normalized) {
		return nil
	}
	return normalized
}

func validateReviewConfig(review *ReviewConfig, repos []string) error {
	if review == nil {
		return nil
	}
	if len(repos) != 1 {
		return fmt.Errorf("review tasks support exactly one repository")
	}
	if review.PRNumber < 0 {
		return fmt.Errorf("review.prNumber must be greater than zero")
	}
	if review.PRNumber <= 0 && review.PRURL == "" && review.HeadBranch == "" {
		return fmt.Errorf("review.prNumber, review.prUrl, or review.headBranch is required")
	}
	if review.PRURL != "" {
		parsed, err := url.Parse(review.PRURL)
		if err != nil {
			return fmt.Errorf("invalid review.prUrl %q: %v", review.PRURL, err)
		}
		if strings.TrimSpace(parsed.Scheme) == "" || strings.TrimSpace(parsed.Host) == "" {
			return fmt.Errorf("invalid review.prUrl %q", review.PRURL)
		}
	}
	if review.Trigger != "" && normalizeReviewTrigger(review.Trigger) == "" {
		return fmt.Errorf("unsupported review.trigger %q; supported values: github-notification, manual", review.Trigger)
	}
	if review.Trigger == "github-notification" && review.RequireRequestedReviewer && review.RequestedReviewer == "" {
		return fmt.Errorf("review.requestedReviewer is required when review.trigger is github-notification")
	}
	if review.Writeback != "" && normalizeReviewWriteback(review.Writeback) == "" {
		return fmt.Errorf("unsupported review.writeback %q; supported values: summary-comment, off", review.Writeback)
	}
	if review.MergeMethod != "" && normalizeReviewMergeMethod(review.MergeMethod) == "" {
		return fmt.Errorf("unsupported review.mergeMethod %q; supported values: merge, squash, rebase", review.MergeMethod)
	}
	return nil
}

func reviewConfigHasMeaningfulValue(review *ReviewConfig) bool {
	if review == nil {
		return false
	}
	return review.PRNumber > 0 ||
		strings.TrimSpace(review.PRURL) != "" ||
		strings.TrimSpace(review.HeadBranch) != "" ||
		strings.TrimSpace(review.Trigger) != "" ||
		strings.TrimSpace(review.NotificationThreadID) != "" ||
		strings.TrimSpace(review.RequestedReviewer) != "" ||
		review.RequireRequestedReviewer ||
		strings.TrimSpace(review.Writeback) != "" ||
		review.AutoMerge ||
		strings.TrimSpace(review.MergeMethod) != ""
}

func normalizeReviewTrigger(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case "":
		return ""
	case "github-notification", "github-notifications", "notification", "notifications":
		return "github-notification"
	case "manual", "local":
		return "manual"
	default:
		return ""
	}
}

func normalizeReviewWriteback(value string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = strings.ReplaceAll(normalized, "_", "-")
	switch normalized {
	case "":
		return ""
	case "summary", "comment", "summary-comment":
		return "summary-comment"
	case "off", "none", "disabled":
		return "off"
	default:
		return ""
	}
}

func normalizeReviewMergeMethod(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "":
		return ""
	case "merge", "squash", "rebase":
		return strings.ToLower(strings.TrimSpace(value))
	default:
		return ""
	}
}

func validatePromptImage(image PromptImage, index int) error {
	if image.DataBase64 == "" {
		return fmt.Errorf("images[%d].dataBase64 is required", index)
	}
	if image.MediaType != "" && !strings.HasPrefix(strings.ToLower(image.MediaType), "image/") {
		return fmt.Errorf("images[%d].mediaType must be an image MIME type", index)
	}
	if _, err := base64.StdEncoding.DecodeString(image.DataBase64); err != nil {
		return fmt.Errorf("images[%d].dataBase64 is invalid base64: %w", index, err)
	}
	return nil
}

func validateSubdir(subdir string) error {
	clean := filepath.Clean(subdir)
	if clean == "" {
		return fmt.Errorf("targetSubdir must be a relative path")
	}
	if filepath.IsAbs(clean) {
		return fmt.Errorf("targetSubdir must be relative")
	}
	if strings.HasPrefix(clean, "..") {
		return fmt.Errorf("targetSubdir cannot escape repository root")
	}
	if strings.Contains(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("targetSubdir cannot contain parent traversals")
	}
	return nil
}

func validateRepoRef(repo string) error {
	repo = strings.TrimSpace(repo)
	if repo == "" {
		return fmt.Errorf("repository URL is required")
	}
	if strings.ContainsAny(repo, " \t\r\n") {
		return fmt.Errorf("invalid repository URL %q: whitespace is not allowed", repo)
	}

	// scp-like git SSH syntax is valid and intentionally does not parse as a URL:
	// git@github.com:owner/repo.git
	if !strings.Contains(repo, "://") {
		if containsNestedSCPRepoRef(repo) {
			return fmt.Errorf("invalid repository URL %q: nested repository URL is not allowed", repo)
		}
		return nil
	}

	parsed, err := url.Parse(repo)
	if err != nil {
		msg := strings.ToLower(strings.TrimSpace(err.Error()))
		if strings.HasPrefix(strings.ToLower(repo), "ssh://") && strings.Contains(msg, "invalid port") {
			return fmt.Errorf(
				"invalid repository URL %q: mixed SSH URL styles. Use either git@host:owner/repo.git or ssh://git@host/owner/repo.git",
				repo,
			)
		}
		return fmt.Errorf("invalid repository URL %q: %v", repo, err)
	}

	switch strings.ToLower(parsed.Scheme) {
	case "ssh", "http", "https", "git":
		if strings.TrimSpace(parsed.Host) == "" {
			return fmt.Errorf("invalid repository URL %q: missing host", repo)
		}
		if strings.TrimSpace(parsed.Path) == "" || parsed.Path == "/" {
			return fmt.Errorf("invalid repository URL %q: missing repository path", repo)
		}
		if containsNestedSCPRepoRef(parsed.Path) {
			return fmt.Errorf("invalid repository URL %q: nested repository URL is not allowed", repo)
		}
	case "file":
		if strings.TrimSpace(parsed.Path) == "" {
			return fmt.Errorf("invalid repository URL %q: missing filesystem path", repo)
		}
	}

	return nil
}

var scpLikeRepoRefRE = regexp.MustCompile(`(?i)(^|/)[^/@:\s]+@[^/:\s]+:[^/\s]+/[^/\s]+`)

func containsNestedSCPRepoRef(repo string) bool {
	repo = strings.TrimSpace(repo)
	search := repo
	if colon := strings.Index(search, ":"); colon >= 0 && strings.Contains(search[:colon], "@") && !strings.Contains(search[:colon], "/") {
		search = search[colon+1:]
	}
	return scpLikeRepoRefRE.MatchString(search)
}

func defaultCommitMessage(prompt string) string {
	summary := summarize(prompt, 64)
	if summary == "" {
		return "chore: automated update"
	}
	return "chore: " + summary
}

func defaultPRTitle(prompt string) string {
	summary := summarize(prompt, 72)
	if summary == "" {
		summary = "Automated update"
	}
	return normalizePRTitle(summary)
}

// NormalizePRBody enforces the standardized pull-request body format.
func NormalizePRBody(body, prompt string) string {
	return ensurePRBodyPromptAndFooter(body, prompt)
}

// NormalizePRBodyForGitHubIssue prepares a body for GitHub's size limit and
// adds the configured issue reference before the standard footer.
func NormalizePRBodyForGitHubIssue(body, prompt string, issue *GitHubIssueConfig) string {
	return formatPRBody(body, prompt, issue, githubPRBodyMaxBytes)
}

var wsRE = regexp.MustCompile(`\s+`)
var generatedPRTitleSuffixRE = regexp.MustCompile(`-[0-9]{8}-[0-9]{6}(?:-[0-9a-fA-F]{1,8})?$`)
var generatedPRPromptOpeningRE = regexp.MustCompile(`^` + prBodyPromptHeading + "\n(`{3,})text\n")
var prPromptFenceLineRE = regexp.MustCompile("(?m)^[ \t]*(`{3,})")
var prSummaryFenceLineRE = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})(.*)$")
var prSummaryListMarkerRE = regexp.MustCompile(`^ {0,3}(?:[-+*]|[0-9]{1,9}[.)])( +)`)
var prSummaryPreOpeningRE = regexp.MustCompile(`(?i)^<pre(?:[ \t\r>]|$)`)
var prSummaryPreClosingRE = regexp.MustCompile(`(?i)</pre>`)

func normalizePRTitle(title string) string {
	title = trimGeneratedPRTitleSuffix(strings.TrimSpace(title))
	if title == "" {
		return "Automated update"
	}
	if strings.HasPrefix(strings.ToLower(title), "agent00-") {
		title = strings.TrimSpace(title[len("agent00-"):])
	}
	if title == "" {
		return "Automated update"
	}
	return title
}

func trimGeneratedPRTitleSuffix(title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return ""
	}
	trimmed := generatedPRTitleSuffixRE.ReplaceAllString(title, "")
	trimmed = strings.TrimSpace(strings.TrimRight(trimmed, "-_."))
	if trimmed == "" {
		return title
	}
	return trimmed
}

func ensurePRBodyFooter(body string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return prBodyFooter
	}
	if strings.HasSuffix(body, prBodyFooter) {
		return body
	}
	return body + "\n\n" + prBodyFooter
}

func ensurePRBodyPromptAndFooter(body, prompt string) string {
	return formatPRBody(body, prompt, nil, 0)
}

func formatPRBody(body, prompt string, issue *GitHubIssueConfig, maxBytes int) string {
	prompt = strings.TrimSpace(prompt)
	fenceLength := 3
	for _, line := range prPromptFenceLineRE.FindAllStringSubmatch(prompt, -1) {
		fenceLength = max(fenceLength, len(line[1])+1)
	}
	fence := strings.Repeat("`", fenceLength)
	summary := extractPRBodySummary(body, prompt)
	issueLine := ""
	if issue != nil && issue.Number > 0 {
		issueLine = fmt.Sprintf("Related to #%d", issue.Number)
		if strings.EqualFold(strings.TrimSpace(issue.LinkMode), GitHubIssueLinkClose) {
			issueLine = fmt.Sprintf("Closes #%d", issue.Number)
		}
	}
	summary, hasIssueLine := preparePRBodySummary(summary, issueLine)
	promptOmitted := false
	if maxBytes > 0 {
		summary = strings.ToValidUTF8(summary, "\uFFFD")
		prompt = strings.ToValidUTF8(prompt, "\uFFFD")
		// Reserve space for generated sections and the issue link. An oversized
		// custom summary is omitted whole so it cannot leave Markdown unclosed.
		maxBytes -= len(prBodyGeneratedByLine) + len(prBodyDefaultSummary) + len(prBodyFooter) + 4
		if issueLine != "" {
			maxBytes -= len(issueLine) + 2
		}
		summaryBudget := maxBytes - 2
		if prompt != "" {
			summaryBudget -= len(prPromptOmissionNotice) + 2
		}
		if len(summary) > summaryBudget {
			summary = "[Custom PR summary omitted because it exceeds GitHub's body limit.]"
			hasIssueLine = false
		}
		if summary != "" {
			maxBytes -= len(summary) + 2
		}
		if prompt != "" {
			blockOverhead := len(prBodyPromptHeading) + len("\ntext\n\n") + 2*len(fence)
			prompt = limitPRPrompt(prompt, maxBytes-2-blockOverhead)
			promptOmitted = prompt == ""
		}
	}

	sections := []string{
		prBodyGeneratedByLine,
		prBodyDefaultSummary,
	}
	if summary != "" {
		sections = append(sections, summary)
	}
	if prompt != "" {
		sections = append(sections, prBodyPromptHeading+"\n"+fence+"text\n"+prompt+"\n"+fence)
	} else if promptOmitted {
		sections = append(sections, prPromptOmissionNotice)
	}
	if issueLine != "" && !hasIssueLine {
		sections = append(sections, issueLine)
	}
	return ensurePRBodyFooter(strings.Join(sections, "\n\n"))
}

func preparePRBodySummary(summary, issueLine string) (string, bool) {
	var fences prSummaryFences
	var hasIssueLine bool
	atSectionStart := true
	for rest := summary; rest != ""; {
		line, after, _ := strings.Cut(rest, "\n")
		fences.advance(line)
		if fences.outsideLiteral() && issueLine != "" && line == issueLine {
			if atSectionStart && after == "" {
				// Keep a trailing issue section after the prompt on repeated normalization.
				return strings.TrimRight(summary[:len(summary)-len(rest)], "\n"), hasIssueLine
			}
			hasIssueLine = true
		}
		atSectionStart = line == ""
		rest = after
	}
	if fences.fence != "" {
		summary += "\n" + strings.Repeat(" ", fences.indent()) + fences.fence
	}
	if fences.inPre {
		summary += "\n" + strings.Repeat(" ", fences.indent()) + "</pre>"
	}
	return summary, hasIssueLine
}

const prPromptOmissionNotice = "[Original task prompt omitted because it exceeds GitHub's body limit.]"

func limitPRPrompt(prompt string, budget int) string {
	const notice = "\n[Prompt truncated to fit GitHub's body limit.]"
	if len(prompt) <= budget {
		return prompt
	}
	if budget < len(notice) {
		return ""
	}
	end := budget - len(notice)
	for end > 0 && !utf8.RuneStart(prompt[end]) {
		end--
	}
	return strings.TrimRight(prompt[:end], " \t\r\n") + notice
}

func extractPRBodySummary(body, prompt string) string {
	body = strings.TrimSpace(body)
	if body == "" {
		return ""
	}

	body = strings.TrimSpace(strings.ReplaceAll(body, prBodyFooter, ""))
	for {
		start, content, fence, found := findPRPromptOpening(body)
		if !found {
			break
		}
		after, found := afterPRPromptFence(content, fence, prompt)
		if !found {
			break
		}
		body = strings.TrimSpace(strings.TrimRight(body[:start], "\n") + "\n\n" + strings.TrimPrefix(after, "\n"))
	}
	body = strings.TrimSpace(strings.ReplaceAll(body, prBodyGeneratedByLine, ""))
	body = strings.TrimSpace(strings.ReplaceAll(body, prBodyFormatReferenceLine, ""))
	body = strings.TrimSpace(strings.ReplaceAll(body, "Agent summary of issue resolution:", ""))
	body = strings.TrimSpace(strings.ReplaceAll(body, prBodyDefaultSummary, ""))
	return strings.TrimSpace(body)
}

func findPRPromptOpening(body string) (start int, content, fence string, found bool) {
	atSectionStart := true
	var fences prSummaryFences
	for rest := body; rest != ""; {
		line, after, _ := strings.Cut(rest, "\n")
		fences.advance(line)
		if fences.outsideLiteral() && atSectionStart {
			if opening := generatedPRPromptOpeningRE.FindStringSubmatchIndex(rest); opening != nil {
				return len(body) - len(rest), rest[opening[1]:], rest[opening[2]:opening[3]], true
			}
		}
		atSectionStart = line == ""
		rest = after
	}
	return 0, "", "", false
}

type prSummaryFences struct {
	listIndents []int
	fence       string
	inComment   bool
	inPre       bool
}

func (f *prSummaryFences) outsideLiteral() bool {
	return f.fence == "" && !f.inComment && !f.inPre
}

func (f *prSummaryFences) indent() int {
	if len(f.listIndents) == 0 {
		return 0
	}
	return f.listIndents[len(f.listIndents)-1]
}

func (f *prSummaryFences) advance(line string) {
	if strings.TrimSpace(line) == "" {
		return
	}
	leading := len(line) - len(strings.TrimLeft(line, " "))
	for leading < f.indent() {
		// A dedent ends the list item and its Markdown blocks.
		f.listIndents = f.listIndents[:len(f.listIndents)-1]
		f.fence = ""
		f.inComment = false
		f.inPre = false
	}
	line = line[f.indent():]
	if f.inComment {
		f.inComment = !strings.Contains(line, "-->")
		return
	}
	if f.inPre {
		f.inPre = !prSummaryPreClosingRE.MatchString(line)
		return
	}
	if f.fence == "" {
		for {
			marker := prSummaryListMarkerRE.FindStringSubmatchIndex(line)
			if marker == nil {
				break
			}
			width := marker[1]
			if marker[3]-marker[2] > 4 {
				width = marker[2] + 1
			}
			f.listIndents = append(f.listIndents, f.indent()+width)
			line = line[width:]
		}
		trimmed := strings.TrimLeft(line, " ")
		if len(line)-len(trimmed) <= 3 {
			if strings.HasPrefix(trimmed, "<!--") {
				f.inComment = !strings.Contains(trimmed[len("<!--"):], "-->")
				return
			}
			if prSummaryPreOpeningRE.MatchString(trimmed) {
				f.inPre = !prSummaryPreClosingRE.MatchString(trimmed)
				return
			}
		}
	}
	f.fence = prSummaryFenceAfterLine(f.fence, line)
}

func prSummaryFenceAfterLine(fence, line string) string {
	match := prSummaryFenceLineRE.FindStringSubmatch(line)
	if match == nil {
		return fence
	}
	delimiter, info := match[1], match[2]
	if fence == "" && (delimiter[0] == '~' || !strings.Contains(info, "`")) {
		return delimiter
	}
	if fence != "" && strings.HasPrefix(delimiter, fence) && strings.TrimSpace(info) == "" {
		return ""
	}
	return fence
}

func afterPRPromptFence(body, fence, prompt string) (string, bool) {
	legacy := fence == "```"
	if legacy && prompt != "" {
		// The known prompt can contain the same fence as its wrapper.
		if rest, found := strings.CutPrefix(body, prompt+"\n"); found {
			line, after, _ := strings.Cut(rest, "\n")
			if strings.TrimRight(line, " \t\r") == fence {
				return after, true
			}
		}
	}

	// Legacy wrappers and unlabeled code blocks can share a fence. The
	// formatter closes the wrapper after trimmed prompt content and separates
	// the next section with a blank line.
	innerFenceLength := 0
	previousLineBlank := true
	var fallback string
	var foundFallback bool
	for {
		rawLine, after, more := strings.Cut(body, "\n")
		line := strings.TrimRight(rawLine, " \t\r")
		if line == fence && innerFenceLength == 0 {
			nextLine, _, _ := strings.Cut(after, "\n")
			sectionEnd := !previousLineBlank && strings.TrimSpace(nextLine) == ""
			candidatePadded := line != strings.TrimSuffix(rawLine, "\r")
			if !legacy || !more || after == "" || (sectionEnd && !legacyPromptHasBareCodeClose(after, fence, candidatePadded)) {
				return after, true
			}
			if !foundFallback {
				fallback, foundFallback = after, true
			}
			innerFenceLength = len(fence)
		} else if legacy {
			// The prompt may end with an unclosed code example.
			if line == fence && !foundFallback {
				fallback, foundFallback = after, true
			}
			if match := prPromptFenceLineRE.FindStringSubmatchIndex(line); match != nil {
				length := match[3] - match[2]
				info := line[match[3]:]
				if innerFenceLength == 0 && info != "" && !strings.Contains(info, "`") {
					innerFenceLength = length
				} else if innerFenceLength > 0 && info == "" && length >= innerFenceLength {
					innerFenceLength = 0
				}
			}
		}
		if !more {
			return fallback, foundFallback
		}
		previousLineBlank = strings.TrimSpace(line) == ""
		body = after
	}
}

func legacyPromptHasBareCodeClose(body, fence string, candidatePadded bool) bool {
	previousLineBlank := true
	var fences prSummaryFences
	for body != "" {
		line, after, _ := strings.Cut(body, "\n")
		fences.advance(line)
		if fences.fence != "" {
			// Prefer the section break unless this fence looks like the end of
			// an example followed by more prompt text or the wrapper's close.
			nextLine, _, _ := strings.Cut(after, "\n")
			nextLine = strings.TrimRight(nextLine, " \t\r")
			if previousLineBlank || strings.TrimRight(line, " \t\r") != fence {
				return false
			}
			if nextLine != "" {
				return nextLine == fence
			}
			// An attached summary example can start with a blank line. Consume
			// complete examples before treating an unmatched fence as a wrapper.
			firstExample := true
			bareExampleOpen := true
			for after != "" {
				line, after, _ = strings.Cut(after, "\n")
				wasOutside := fences.outsideLiteral()
				fences.advance(line)
				if fences.fence == "" {
					if firstExample && !candidatePadded && strings.TrimSuffix(line, "\r") != fence && strings.TrimRight(line, " \t\r") == fence {
						// Padding at a section break can distinguish the wrapper
						// from the prompt's literal bare delimiters.
						nextLine, _, _ := strings.Cut(after, "\n")
						followingLine, _, _ := strings.Cut(strings.TrimLeft(after, " \t\r\n"), "\n")
						if strings.TrimSpace(nextLine) == "" && followingLine != "" && prSummaryFenceAfterLine("", followingLine) == "" {
							return true
						}
					}
					firstExample = false
					bareExampleOpen = false
				} else if wasOutside {
					bareExampleOpen = fences.fence == fence && strings.TrimRight(line, " \t\r") == fence
				}
			}
			return bareExampleOpen
		}
		previousLineBlank = strings.TrimSpace(line) == ""
		body = after
	}
	return false
}

func summarize(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = wsRE.ReplaceAllString(s, " ")
	if len(s) <= max {
		return strings.Trim(s, ",.;:-")
	}

	s = s[:max]
	if i := strings.LastIndexByte(s, ' '); i > 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	s = strings.Trim(s, ",.;:-")
	return s
}

func normalizeNonEmptyStrings(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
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
	if len(out) == 0 {
		return nil
	}
	return out
}

func prependIfMissing(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" {
		return values
	}
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append([]string{value}, values...)
}

func mergeReviewers(reviewers []string, githubHandle string) []string {
	normalized := normalizeReviewerList(reviewers)
	handle := normalizeReviewer(githubHandle)
	if handle == "" {
		return normalized
	}
	for _, reviewer := range normalized {
		if strings.EqualFold(reviewer, handle) {
			return normalized
		}
	}
	return append([]string{handle}, normalized...)
}

func normalizeReviewerList(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		normalized := normalizeReviewer(value)
		if normalized == "" {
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

func normalizeReviewer(value string) string {
	value = strings.TrimSpace(value)
	value = strings.TrimPrefix(value, "@")
	value = strings.TrimSpace(value)
	if strings.EqualFold(value, "none") {
		return ""
	}
	return value
}
