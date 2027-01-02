package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestWorkflowInputHTTPQueuesAtCapacity(t *testing.T) {
	t.Parallel()
	cfg := localruntime.InitConfig{RuntimeConfigPath: filepath.Join(t.TempDir(), "config.json")}
	if err := os.WriteFile(cfg.RuntimeConfigPath, []byte(`{"workflow_enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	broker := web.NewBroker()
	server := web.NewServer("", broker)
	if err := configureWorkflows(t.Context(), cfg, nil, &server, broker, nil, nil); err != nil {
		t.Fatal(err)
	}
	engine := server.Workflows
	w := workflow.Definition{ID: "prompt", Name: "Prompt workflow", Repository: "acme/repo", Enabled: true, TaskCap: new(1),
		Trigger: workflow.Trigger{Event: "app.prompt"}, Filters: workflow.Filters{Mode: "all"},
		Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
	if _, err := engine.Store.Save(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
		t.Fatal(err)
	}
	var submitted []config.Config
	server.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
		c, err := parseWorkflowOrSelection(body)
		if err != nil {
			return "", err
		}
		submitted = append(submitted, c)
		input, _ := ctx.Value(workflowInputSubmission{}).(workflowInputSubmission)
		if input.requestID == "" {
			return "first-task", nil
		}
		return input.requestID, engine.BindInput(c.Workflow.EventID, input.requestID, "first-attempt")
	}
	handler := server.Handler()
	submit := func(prompt string) string {
		t.Helper()
		request := httptest.NewRequest(http.MethodPost, "/api/local-prompt",
			strings.NewReader(fmt.Sprintf(`{"repoUrl":"https://github.com/acme/repo","prompt":%q}`, prompt)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		var result struct {
			RequestID string `json:"request_id"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil ||
			response.Code != http.StatusAccepted || result.RequestID == "" {
			t.Fatalf("submit %q: HTTP %d %s, %v", prompt, response.Code, response.Body, err)
		}
		return result.RequestID
	}
	submit("First task")
	id := submit("Second task")
	queued, ok := broker.Task(id)
	if !ok || queued.Status != "pending" || queued.Prompt != "Second task" || len(submitted) != 1 {
		t.Fatalf("expected visible queued task, got %+v; %d worker submissions", queued, len(submitted))
	}
	if err := engine.Complete(submitted[0].Workflow.EventID, workflow.Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	if err := engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	runs, err := engine.Runs()
	if err != nil || len(runs) != 1 || runs[0].RequestID != id || len(submitted) != 2 || submitted[1].Prompt != queued.Prompt {
		t.Fatalf("expected one dispatch of queued task %q, got %+v; %d worker submissions, %v", id, runs, len(submitted), err)
	}
}

func TestResumePublishedTaskKeepsDefaultPolicyAndOriginalPR(t *testing.T) {
	t.Parallel()
	policy := workflow.ExecutionPolicy{ReviewCycles: 10, ReviewAgent: config.ReviewAgentConfig{Complexity: "easy"}}
	captured := policy.Snapshot()
	cfg := config.Config{RepoURL: "https://github.com/acme/repo", Workflow: captured}
	task := web.Task{Status: "completed", ReviewFindingsRemain: true, PRURL: "https://github.com/acme/repo/pull/7"}
	if !resumePublishedTask(task, &cfg) {
		t.Fatal("published draft was not eligible for in-place review retry")
	}
	id, err := retryWorkflowTask(t.Context(), nil, task, cfg, func(run config.Config) (string, error) {
		if run.Workflow.ResumePRURL != task.PRURL || run.Workflow.ReviewCycles != 10 ||
			run.Workflow.ReviewAgent.Complexity != "easy" || run.Workflow.PolicyHash != captured.PolicyHash {
			t.Fatalf("retry changed the published target or captured policy: %+v", run.Workflow)
		}
		return "existing-task", nil
	})
	if err != nil || id != "existing-task" || captured.ResumePRURL != "" {
		t.Fatalf("retry = %q, %v, original policy = %+v", id, err, captured)
	}
}

func TestResumePublishedMultiRepositoryTaskFromLogs(t *testing.T) {
	t.Parallel()
	const first = "https://github.com/acme/one/pull/1"
	const second = "https://github.com/acme/two/pull/2"
	broker := web.NewBroker()
	broker.IngestLog("task status=start request_id=existing-task explicit_terminal=true")
	broker.IngestLog("task request_id=existing-task stage=pr status=ok pr_url=" + first)
	broker.IngestLog("task request_id=existing-task stage=pr status=ok pr_url=" + second)
	broker.IngestLog("task request_id=existing-task stage=review status=start action=pass pr_url=" + first)
	broker.IngestLog("task status=error request_id=existing-task pr_url=" + first)
	task, ok := broker.Task("existing-task")
	policy := workflow.ExecutionPolicy{ReviewCycles: 10, ReviewAgent: config.ReviewAgentConfig{Complexity: "easy"}}
	cfg := config.Config{Repos: []string{"git@github.com:acme/one.git", "https://github.com/acme/two", "https://github.com/acme/unchanged"}, Workflow: policy.Snapshot()}
	if !ok || !resumePublishedTask(task, &cfg) || !slices.Equal(cfg.Workflow.ResumePRURLs, []string{first, second}) {
		t.Fatalf("retry lost published PR targets: task=%+v policy=%+v", task, cfg.Workflow)
	}
}

func TestReviewRetryRetainsCapturedCustomPolicyWithoutLiveActivation(t *testing.T) {
	t.Parallel()
	captured := workflow.ExecutionPolicy{ReviewCycles: 10, ReviewAgent: config.ReviewAgentConfig{Complexity: "easy"}}
	original := workflow.Definition{ID: "input", Name: "Input", Repository: "acme/repo", Enabled: true,
		Trigger: workflow.Trigger{Event: "app.prompt"}, Filters: workflow.Filters{Mode: "all"},
		Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Enabled: true, Method: "squash"}}
	for _, change := range []string{"edited", "removed", "paused"} {
		t.Run(change, func(t *testing.T) {
			doc := workflow.Document{Version: workflow.Version}
			current := original
			switch change {
			case "edited":
				current.Task.Instructions = "New instructions"
			case "paused":
				current.Enabled = false
			}
			if change != "removed" {
				doc.Workflows = []workflow.Definition{current}
			}
			root := t.TempDir()
			store := &workflow.Store{Path: filepath.Join(root, "workflows.json")}
			if err := store.Initialize(doc); err != nil {
				t.Fatal(err)
			}
			engine := &workflow.Engine{Store: store, StatePath: filepath.Join(root, "state.json"),
				Enabled: func() bool { return true }, Allowed: func(string) bool { return true }}
			policy := captured.Snapshot()
			policy.ID, policy.EventID, policy.Name = original.ID, "original", original.Name
			policy.PolicyHash = original.ExecutionPolicyHash()
			cfg := config.Config{RepoURL: "https://github.com/acme/repo", Workflow: policy}
			task := web.Task{Status: "error", PRURL: "https://github.com/acme/repo/pull/7"}
			if !resumePublishedTask(task, &cfg) {
				t.Fatal("published task was not eligible for repair")
			}
			want := *cfg.Workflow
			want.DetachedReview = true
			id, err := retryWorkflowTask(t.Context(), engine, task, cfg, func(run config.Config) (string, error) {
				if run.Workflow == nil || run.Workflow.ID != want.ID || run.Workflow.EventID != want.EventID ||
					run.Workflow.PolicyHash != want.PolicyHash || run.Workflow.ResumePRURL != want.ResumePRURL ||
					run.Workflow.ReviewCycles != want.ReviewCycles || run.Workflow.ReviewAgent != want.ReviewAgent || !run.Workflow.DetachedReview {
					t.Fatalf("captured review retry = %+v", run.Workflow)
				}
				return "existing-task", nil
			})
			if err != nil || id != "existing-task" {
				t.Fatalf("retry = %q, %v", id, err)
			}
			if runs, err := engine.Runs(); err != nil || len(runs) != 0 {
				t.Fatalf("detached retry scheduled workflow actions: %v, %v", runs, err)
			}
		})
	}
}

func TestWorkflowRunConfigPolicies(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"implement", "review", "repair"} {
		t.Run(kind, func(t *testing.T) {
			w := workflow.Definition{ID: "one", Name: "Workflow", Repository: "acme/repo", ReviewCycles: 3, Task: workflow.Task{Complexity: "advanced", Kind: kind, Instructions: "Do the work", IssueLinkMode: "close", PRAssignee: "maintainer", PRLabels: []string{"tracking"}}}
			w.ReviewAgent = config.ReviewAgentConfig{Complexity: "easy", Instructions: "Check for regressions"}
			i := workflow.Item{Number: 12, Kind: "issue", URL: "https://github.com/acme/repo/issues/12", Title: "A task", HeadBranch: "feature", Labels: []string{"priority:P1"}}
			if kind != "implement" {
				i.Kind = "pr"
				i.URL = "https://github.com/acme/repo/pull/12"
			}
			c, err := workflowRunConfig(workflow.Run{ID: "event", Workflow: w, Item: i})
			if err != nil {
				t.Fatal(err)
			}
			if c.Complexity != "advanced" || c.Workflow.ReviewCycles != 3 || c.Workflow.ReviewAgent != w.ReviewAgent || c.Workflow.EventID != "event" || *c.AssignCreator {
				t.Fatal(c)
			}
			if c.Workflow.PRAssignee != w.Task.PRAssignee || !slices.Equal(c.Workflow.PRLabels, w.Task.PRLabels) {
				t.Fatalf("lost PR routing policy: %+v", c.Workflow)
			}
			if kind == "implement" && (c.GitHubIssue == nil || c.GitHubIssue.Priority != "P1") {
				t.Fatalf("lost workflow issue priority: %+v", c.GitHubIssue)
			}
			if kind == "review" && (c.Review == nil || c.Review.AutoMerge || c.Review.Writeback != "summary-comment") {
				t.Fatal("review must report outcome before merge", c)
			}
			if kind == "repair" && (c.BaseBranch != "feature" || !c.RequiresNonDefaultBranch || c.Workflow.RepairPRURL != i.URL) {
				t.Fatal("repair must reuse existing branch")
			}
		})
	}
}
func TestWorkflowRepositoryAdmission(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	os.WriteFile(path, []byte(`{"disabled_repositories":["acme/blocked"]}`), 0600)
	for _, repo := range []string{"acme/blocked", "https://github.com/acme/blocked.git", "git@github.com:acme/blocked.git"} {
		if workflowRepositoryGate(path, config.Config{RepoURL: repo}) == nil {
			t.Fatalf("accepted %s", repo)
		}
	}
	if err := workflowRepositoryGate(path, config.Config{RepoURL: "acme/allowed"}); err != nil {
		t.Fatal(err)
	}
}
func TestActionFailureRunConfigIncludesDiagnosisContext(t *testing.T) {
	t.Parallel()
	w := workflow.Definition{
		ID: "release", Name: "Repair release", Repository: "acme/repo",
		Trigger: workflow.Trigger{Event: workflow.ActionFailedEvent, Value: "deploy.yml"},
		Task:    workflow.Task{Kind: "implement", LibraryTaskName: "diagnose", BaseBranch: "release"},
	}
	i := workflow.Item{
		Kind: "action", ActionRunID: 123, ActionRunAttempt: 2,
		URL: "https://github.com/acme/repo/actions/runs/123/attempts/2", HeadBranch: "v1.2.3", HeadSHA: "abc",
	}
	c, err := workflowRunConfigWithLibrary(workflow.Run{ID: "event", Workflow: w, Item: i}, func(name, repo, branch, _ string) (config.Config, error) {
		return config.Config{RepoURL: repo, BaseBranch: branch, LibraryTaskName: name, Prompt: "Diagnose release failures."}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.BaseBranch != "release" || c.GitHubIssue != nil || c.Review != nil || c.Workflow.RepairPRURL != "" {
		t.Fatalf("expected a repository implementation task on the configured base: %+v", c)
	}
	for _, want := range []string{"Diagnose release failures.", i.URL, "deploy.yml", "Run ID: 123", "Attempt: 2", "Head branch: v1.2.3", "Head commit: abc"} {
		if !strings.Contains(c.Prompt, want) {
			t.Errorf("prompt missing %q: %s", want, c.Prompt)
		}
	}
}
func TestWorkflowLibraryPromptResolvesPerOccurrenceAndSurvivesSubmission(t *testing.T) {
	t.Parallel()
	revision := 0
	reviewers := []string{"reviewer"}
	resolver := func(name, repo, branch, context string) (config.Config, error) {
		revision++
		return config.Config{RepoURL: repo, LibraryTaskName: name, LibraryTaskDisplayName: "Library task", Prompt: fmt.Sprintf("Library revision %d: %s", revision, context), BaseBranch: branch, CommitMessage: "test: library", TargetSubdir: "library-dir", RequiresNonDefaultBranch: true}, nil
	}
	r := workflow.Run{ID: "occurrence-1", Workflow: workflow.Definition{ID: "scheduled", Name: "Scheduled coverage", Repository: "acme/repo", Task: workflow.Task{Kind: "implement", LibraryTaskName: "unit-test-coverage", Instructions: "Focus on regressions", BaseBranch: "feature", TargetSubdir: "src", Reviewers: &reviewers, Draft: true}}, Item: workflow.Item{Kind: "schedule"}}
	first, err := workflowRunConfigWithLibrary(r, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first.Prompt, "Library revision 1") || strings.Contains(first.Prompt, "GitHub item") || first.TargetSubdir != "src" || !first.Draft || !first.RequiresNonDefaultBranch || first.Workflow.Instructions != first.Prompt {
		t.Fatal(first)
	}
	r.ID = "occurrence-2"
	second, err := workflowRunConfigWithLibrary(r, resolver)
	if err != nil || !strings.Contains(second.Prompt, "Library revision 2") {
		t.Fatal(second, err)
	}
	data, _ := json.Marshal(first)
	parsed, err := parseWorkflowOrSelection(data)
	if err != nil || parsed.Prompt != first.Prompt || parsed.LibraryTaskName != first.LibraryTaskName {
		t.Fatal(parsed, err)
	}
	r.Item = workflow.Item{Kind: "issue", Number: 1, Repository: "acme/repo", URL: "https://github.com/acme/repo/issues/1", Title: "Issue"}
	r.Workflow.Task.IssueLinkMode = "reference"
	issue, err := workflowRunConfigWithLibrary(r, resolver)
	if err != nil || !strings.Contains(issue.Workflow.Instructions, "Library revision 3") {
		t.Fatal(issue, err)
	}
}

func TestConfigureWorkflowsDefaultsOnWithoutWritingRuntimeConfig(t *testing.T) {
	t.Parallel()
	for name, contents := range map[string]string{"missing": "", "read-only": `{"log_level":"info"}`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if contents != "" {
				if err := os.WriteFile(path, []byte(contents), 0o400); err != nil {
					t.Fatal(err)
				}
			}
			cfg, _, err := loadServerBootRuntimeConfigOrDefault(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Scheduler.MaxParallel = 17 // Simulate a one-run --parallel override.
			server := web.NewServer("", web.NewBroker())
			for range 2 {
				if err := configureWorkflows(t.Context(), cfg, nil, &server, server.Broker, nil, nil); err != nil {
					t.Fatal(err)
				}
				if !server.Workflows.Enabled() {
					t.Fatal("Workflow must default to on and stay on across restarts")
				}
				store := server.Workflows.Store
				doc, err := store.Load()
				if err != nil {
					t.Fatal(err)
				}
				// A client can save a workflow document without the migration metadata.
				doc.Migration = ""
				if _, err := store.Save(doc); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(path)
			if contents == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("startup created a runtime config, read error = %v", err)
				}
			} else if err != nil || string(data) != contents {
				t.Fatalf("startup changed the read-only config, read error = %v", err)
			}
		})
	}
}

func TestConfigureWorkflowsNeverImportsLegacyConfiguration(t *testing.T) {
	t.Parallel()
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			root := t.TempDir()
			cfg := localruntime.InitConfig{Version: "v1", RuntimeConfigPath: filepath.Join(root, "config.json")}
			cfg.ApplyDefaults()
			original := []byte(`{"workflow_enabled":true,"github_issues_enabled":true,"github_issue_repositories":{"acme/repo":{"auto_start":true,"trigger_labels":["ready"],"exclusion_label":"agent_00-in-progress"}},"review_watch":{"enabled":true,"review_level":"high","auto_merge":true},"library_schedules":{"unit-test-coverage@acme/repo":{"libraryTaskName":"unit-test-coverage","repo":"acme/repo","intervalHours":24,"nextRunAt":"2026-01-01T00:00:00Z"}}}`)
			if err := os.WriteFile(cfg.RuntimeConfigPath, original, 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(cfg.RuntimeConfigPath)
			if err != nil {
				t.Fatal(err)
			}
			store := &workflow.Store{Path: filepath.Join(root, "workflows.json")}
			if existing {
				w := workflow.Definition{ID: "mine", Name: "My workflow", Repository: "acme/repo", Trigger: workflow.Trigger{Event: "app.prompt"}, Filters: workflow.Filters{Mode: "all"}, Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
				if err := store.Initialize(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
					t.Fatal(err)
				}
			}
			server := web.NewServer("", web.NewBroker())
			for range 2 {
				if err := configureWorkflows(context.Background(), cfg, nil, &server, server.Broker, nil, func(string, ...any) {}); err != nil {
					t.Fatal(err)
				}
			}
			server.Workflows.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) {
				t.Fatal("startup scanned GitHub without an enabled workflow")
				return nil, nil
			}
			if err := server.Workflows.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			doc, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			want := 0
			if existing {
				want = 1
			}
			if len(doc.Workflows) != want || (existing && doc.Workflows[0].ID != "mine") {
				t.Fatal("startup created or replaced workflows", doc)
			}
			after, err := os.ReadFile(cfg.RuntimeConfigPath)
			if err != nil || string(after) != string(before) {
				t.Fatal("startup changed legacy settings", err)
			}
		})
	}
}

func TestWorkflowWritebackClearsPendingReviewArchive(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfg := localruntime.InitConfig{RuntimeConfigPath: filepath.Join(root, "config.json")}
	if err := os.WriteFile(cfg.RuntimeConfigPath, []byte(`{"workflow_enabled":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	broker := web.NewBroker()
	server := web.NewServer("", broker)
	if err := configureWorkflows(t.Context(), cfg, nil, &server, broker, nil, nil); err != nil {
		t.Fatal(err)
	}
	engine := server.Workflows
	w := workflow.Definition{ID: "review-writeback", Name: "Review writeback", Repository: "acme/repo", Enabled: true,
		Trigger: workflow.Trigger{Event: "app.prompt"}, Filters: workflow.Filters{Mode: "all"},
		Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
	if _, err := engine.Store.Save(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
		t.Fatal(err)
	}
	const requestID, prURL, head = "local-review", "https://github.com/acme/repo/pull/42", "abc"
	finishedAt := time.Now().UTC()
	engine.Now = func() time.Time { return finishedAt }
	outcome := workflow.Outcome{Status: "succeeded", PRURL: prURL, CompletedAt: finishedAt.Add(-time.Minute),
		ReviewReceipt: &githubutil.ReviewReceipt{PRURL: prURL, Head: head, Run: requestID, Pass: 1, ReviewID: 42,
			Marker: "<!-- test review -->", URL: prURL + "#pullrequestreview-42",
			Policy: githubutil.ReviewPolicy{Hash: w.ExecutionPolicyHash()},
			Result: json.RawMessage(`{"status":"clean","mergeReady":true,"findings":[]}`)},
		PendingReviewGate: &githubutil.PendingReviewGate{MarkReady: true},
	}
	var activationID string
	_, err := engine.DispatchInput(t.Context(), w, config.Config{}, func(run workflow.Run) (string, error) {
		activationID = run.ID
		policy := run.ReviewPolicy()
		outcome.ReviewReceipt.Policy.FixPasses = policy.ReviewCycles
		outcome.ReviewReceipt.Policy.Complexity = policy.ReviewAgent.Complexity
		return requestID, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := archiveTaskReviewOutcome(root, requestID, false, outcome); err != nil {
		t.Fatal(err)
	}
	if err := engine.Complete(activationID, outcome); err != nil {
		t.Fatal(err)
	}
	engine.InspectPR = func(context.Context, string, string) (workflow.Item, error) {
		return workflow.Item{Open: true, Draft: true, HeadSHA: head}, nil
	}
	engine.FinishReview = func(context.Context, githubutil.ReviewReceipt, *githubutil.PendingReviewGate) error {
		return githubutil.ErrReviewThreadsPending
	}
	if err := engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if retain, err := retainMergedReviewLogs(root, requestID); err != nil || !retain {
		t.Fatalf("pending writeback should keep logs: retain=%t, err=%v", retain, err)
	}
	engine.FinishReview = func(context.Context, githubutil.ReviewReceipt, *githubutil.PendingReviewGate) error {
		return nil
	}
	if err := engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if runs, err := engine.Runs(); err != nil || len(runs) != 0 {
		t.Fatalf("completed writeback left an active workflow: %+v, %v", runs, err)
	}
	if retain, err := retainMergedReviewLogs(root, requestID); err != nil || retain {
		t.Fatalf("completed writeback should allow cleanup: retain=%t, err=%v", retain, err)
	}
	archived, err := workflow.LoadReviewOutcome(root, requestID)
	if err != nil || archived.ReviewReceipt == nil || archived.ReviewReceipt.Head != head || !archived.CompletedAt.Equal(finishedAt) {
		t.Fatalf("completed archive lost review evidence or timing: %+v, %v", archived, err)
	}
}

func TestWorkflowMetadataRetryKeepsOriginalPullRequest(t *testing.T) {
	t.Parallel()
	store := &workflow.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	w := workflow.Definition{ID: "input", Name: "Input", Repository: "acme/repo", Trigger: workflow.Trigger{Event: "app.prompt"},
		Filters: workflow.Filters{Mode: "all"}, Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference", PRAssignee: "maintainer"},
		Merge: workflow.Merge{Enabled: true, Method: "squash"}}
	if err := store.Initialize(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
		t.Fatal(err)
	}
	engine := &workflow.Engine{Store: store, StatePath: filepath.Join(t.TempDir(), "state.json")}
	cfg := config.Config{RepoURL: "https://github.com/acme/repo", Workflow: &config.WorkflowRunConfig{
		ID: w.ID, EventID: "original", PolicyHash: w.ExecutionPolicyHash(), PRAssignee: w.Task.PRAssignee,
	}}
	task := web.Task{Status: "error", PRURL: "https://github.com/acme/repo/pull/42",
		Error: "pr: workflow PR metadata update failed: GitHub did not apply assignee"}
	id, err := retryWorkflowTask(t.Context(), engine, task, cfg, func(retry config.Config) (string, error) {
		if retry.Workflow.ResumePRURL != task.PRURL || retry.Workflow.PolicyHash != cfg.Workflow.PolicyHash ||
			retry.Workflow.EventID == cfg.Workflow.EventID || retry.Workflow.PRAssignee != cfg.Workflow.PRAssignee {
			t.Fatalf("retry lost target or policy: %+v", retry.Workflow)
		}
		return "retry-request", nil
	})
	if err != nil || id != "retry-request" || cfg.Workflow.ResumePRURL != "" {
		t.Fatalf("retry = %q, %v, original policy = %+v", id, err, cfg.Workflow)
	}
}

func TestStoppedWorkflowMetadataRetryKeepsPersistedPullRequest(t *testing.T) {
	t.Parallel()
	store := &workflow.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	w := workflow.Definition{ID: "input", Name: "Input", Repository: "acme/repo", Trigger: workflow.Trigger{Event: "app.prompt"},
		Filters: workflow.Filters{Mode: "all"}, Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference", PRAssignee: "maintainer"},
		Merge: workflow.Merge{Enabled: true, Method: "squash"}}
	if err := store.Initialize(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
		t.Fatal(err)
	}
	engine := &workflow.Engine{Store: store, StatePath: filepath.Join(t.TempDir(), "state.json")}
	cfg := config.Config{RepoURL: "https://github.com/acme/repo", Workflow: &config.WorkflowRunConfig{
		ID: w.ID, EventID: "original", PolicyHash: w.ExecutionPolicyHash(), PRAssignee: w.Task.PRAssignee,
	}}
	cfg.Workflow.ResumePRURL = "https://github.com/acme/repo/pull/42"
	task := web.Task{Status: "stopped", PRURL: "https://github.com/acme/repo/pull/42",
		Error: "operator stopped task"}
	id, err := retryWorkflowTask(t.Context(), engine, task, cfg, func(retry config.Config) (string, error) {
		if retry.Workflow.ResumePRURL != task.PRURL || retry.Workflow.PolicyHash != cfg.Workflow.PolicyHash ||
			retry.Workflow.EventID == cfg.Workflow.EventID || retry.Workflow.PRAssignee != cfg.Workflow.PRAssignee {
			t.Fatalf("retry lost target or policy: %+v", retry.Workflow)
		}
		return "retry-request", nil
	})
	if err != nil || id != "retry-request" || cfg.Workflow.ResumePRURL != task.PRURL {
		t.Fatalf("retry = %q, %v, original policy = %+v", id, err, cfg.Workflow)
	}
}

func TestFailedAppDraftRetryHTTPAfterRestart(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, source string
	}{
		{"prompt", "prompt"}, {"json", "json"}, {"library", "library"},
		{"legacy", "prompt"}, {"first draft on retry", "prompt"},
		{"archived success", "prompt"}, {"stale archive", "prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := tc.source
			const id = "original-task"
			const prURL = "https://github.com/acme/repo/pull/42"
			const failure = "fetch pull request head for #42: temporary outage"
			init := localruntime.InitConfig{RuntimeConfigPath: filepath.Join(t.TempDir(), "config.json")}
			if err := os.WriteFile(init.RuntimeConfigPath, []byte(`{"workflow_enabled":true}`), 0600); err != nil {
				t.Fatal(err)
			}
			newServer := func() (web.Server, *web.Broker) {
				broker := web.NewBroker()
				server := web.NewServer("", broker)
				server.ReviewSettingsStatus = func(context.Context) (web.ReviewSettingsState, error) {
					return web.ReviewSettingsState{JSONEnabled: true}, nil
				}
				if err := configureWorkflows(t.Context(), init, nil, &server, broker, nil, nil); err != nil {
					t.Fatal(err)
				}
				return server, broker
			}
			server, initialBroker := newServer()
			policy := workflow.ExecutionPolicy{ReviewCycles: 1, ReviewAgent: config.ReviewAgentConfig{Complexity: "easy", Instructions: "Verify fixture bytes."}}
			def := workflow.Definition{ID: "fixture", Name: "Fixture", Repository: "acme/repo", Enabled: true, TaskCap: new(1),
				Trigger: workflow.Trigger{Event: "app." + source}, Filters: workflow.Filters{Mode: "all"},
				Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Enabled: true, Method: "squash"}}
			if _, err := server.Workflows.Store.Save(workflow.Document{Version: workflow.Version, DefaultExecution: &policy, Workflows: []workflow.Definition{def}}); err != nil {
				t.Fatal(err)
			}
			var captured config.Config
			const eventArchiveAttempt = "archived-attempt"
			attempt := eventArchiveAttempt
			if tc.name == "stale archive" {
				attempt = "new-attempt"
			}
			server.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
				var err error
				captured, err = parseWorkflowOrSelection(body)
				if err != nil {
					return "", err
				}
				return id, server.Workflows.BindInput(captured.Workflow.EventID, id, attempt)
			}
			path, body := "/api/local-prompt", `{"repoUrl":"https://github.com/acme/repo","prompt":"Update fixture."}`
			if source == "library" {
				path, body = "/api/library/run", `{"repoUrl":"https://github.com/acme/repo","libraryTaskName":"unit-test-coverage"}`
			}
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("X-Agent-Task-Source", source)
			resp := httptest.NewRecorder()
			server.Handler().ServeHTTP(resp, req)
			if resp.Code != http.StatusAccepted {
				t.Fatalf("input HTTP %d: %s", resp.Code, resp.Body)
			}
			switch tc.name {
			case "archived success", "stale archive":
				if err := server.Workflows.RecordInputPR(captured.Workflow.EventID, id, prURL); err != nil {
					t.Fatal(err)
				}
				if err := workflow.SaveReviewOutcome(filepath.Dir(init.RuntimeConfigPath), id, workflow.Outcome{
					Status: "succeeded", PRURL: prURL, TimingAttempt: eventArchiveAttempt, ReviewRequired: true,
				}); err != nil {
					t.Fatal(err)
				}
			case "first draft on retry":
				data, err := json.Marshal(captured)
				if err != nil {
					t.Fatal(err)
				}
				initialBroker.RecordTaskRunConfigWithSource(id, data, source)
				initialBroker.IngestLog("task status=error request_id=" + id)
				if err := server.Workflows.Complete(captured.Workflow.EventID, workflow.Outcome{Status: "failed"}); err != nil {
					t.Fatal(err)
				}
				if err := server.Workflows.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				submit := taskRerunSubmitter(initialBroker, newLocalTaskController(), server.Workflows, func(config.Config) {},
					func(ctx context.Context, cfg config.Config, _ string, _ bool) (string, error) {
						retry, _ := ctx.Value(sameTaskRetryKey{}).(sameTaskRetry)
						if retry.requestID != id || retry.resumePR || cfg.Workflow.EventID == captured.Workflow.EventID {
							t.Fatalf("pre-publication retry lost original task: %+v, %+v", retry, cfg.Workflow)
						}
						captured = cfg
						return id, server.Workflows.BindInput(cfg.Workflow.EventID, id, "pre-publication-retry")
					})
				if got, err := submit(t.Context(), id, data, true); err != nil || got != id {
					t.Fatalf("pre-publication retry = %q, %v", got, err)
				}
				if err := server.Workflows.RecordInputPR(captured.Workflow.EventID, id, prURL); err != nil {
					t.Fatal(err)
				}
				if err := server.Workflows.Complete(captured.Workflow.EventID, workflow.Outcome{Status: "failed", Reason: failure}); err != nil {
					t.Fatal(err)
				}
			default:
				if err := server.Workflows.Complete(captured.Workflow.EventID, workflow.Outcome{Status: "failed", PRURL: prURL, Reason: failure}); err != nil {
					t.Fatal(err)
				}
				if tc.name == "legacy" {
					data, err := os.ReadFile(server.Workflows.StatePath)
					if err != nil {
						t.Fatal(err)
					}
					var journal workflow.State
					if err := json.Unmarshal(data, &journal); err != nil {
						t.Fatal(err)
					}
					journal.Runs[0].Input = nil
					data, err = json.Marshal(journal)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(server.Workflows.StatePath, data, 0600); err != nil {
						t.Fatal(err)
					}
				}
			}

			restarted, broker := newServer()
			doc, err := restarted.Workflows.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			doc.DefaultExecution.ReviewCycles, doc.DefaultExecution.ReviewAgent.Complexity = 4, "advanced"
			if _, err := restarted.Workflows.Store.Save(doc); err != nil {
				t.Fatal(err)
			}
			if err := restoreFailedInputTasks(restarted.Workflows, broker); err != nil {
				t.Fatal(err)
			}
			if tc.name == "archived success" {
				runs, err := restarted.Workflows.Runs()
				if err != nil || len(runs) != 1 || runs[0].Outcome == nil ||
					runs[0].Outcome.Status != "succeeded" || runs[0].Outcome.TimingAttempt != eventArchiveAttempt {
					t.Fatalf("restart lost successful archive: %+v, %v", runs, err)
				}
				if task, exists := broker.Task(id); exists && task.Status == "error" {
					t.Fatalf("restart downgraded successful worker: %+v", task)
				}
				return
			}
			wantPrompt, wantError := captured.Prompt, failure
			if tc.name == "legacy" {
				wantPrompt = "Review the changes already published on this pull request."
			}
			if tc.name == "stale archive" {
				wantError = "Workflow worker interrupted by service restart"
			}
			controller := newLocalTaskController()
			defer controller.Complete(id)
			retries := 0
			restarted.SubmitTaskRerun = taskRerunSubmitter(broker, controller, restarted.Workflows, func(config.Config) {},
				func(ctx context.Context, cfg config.Config, _ string, _ bool) (string, error) {
					retry, _ := ctx.Value(sameTaskRetryKey{}).(sameTaskRetry)
					if retry.requestID != id || !retry.resumePR || cfg.Workflow.ResumePRURL != prURL ||
						cfg.Workflow.ReviewCycles != 1 || cfg.Workflow.ReviewAgent != captured.Workflow.ReviewAgent ||
						cfg.Workflow.PolicyHash != captured.Workflow.PolicyHash || cfg.Prompt != wantPrompt ||
						cfg.LibraryTaskName != captured.LibraryTaskName {
						t.Fatalf("retry dropped saved task input or policy: %+v, %+v", retry, cfg)
					}
					if err := restarted.Workflows.BindInput(cfg.Workflow.EventID, id, "draft-retry"); err != nil {
						return "", err
					}
					retries++
					controller.Register(id, func(error) {})
					broker.IngestLog("task status=queued request_id=" + id + " action=resume_draft_verification")
					return id, nil
				})
			handler := restarted.Handler()
			resp = httptest.NewRecorder()
			handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			var snapshot struct{ Tasks []web.Task }
			if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); err != nil || len(snapshot.Tasks) != 1 {
				t.Fatalf("restart status: %s, %v", resp.Body, err)
			}
			task := snapshot.Tasks[0]
			if task.RequestID != id || task.Source != source || task.PRURL != prURL || task.Status != "error" ||
				task.Error != wantError || !task.CanRerun {
				t.Fatalf("restored task has no retry: %+v", task)
			}
			for _, want := range []int{http.StatusAccepted, http.StatusBadRequest} {
				resp = httptest.NewRecorder()
				handler.ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/tasks/"+id+"/rerun?force=true", nil))
				if resp.Code != want || retries != 1 {
					t.Fatalf("retry HTTP %d, want %d, workers=%d: %s", resp.Code, want, retries, resp.Body)
				}
			}
			runs, err := restarted.Workflows.Runs()
			if err != nil || len(runs) != 1 || runs[0].RequestID != id || runs[0].LinkedPRURL() != prURL ||
				runs[0].Input == nil || runs[0].RetryOf != captured.Workflow.EventID || runs[0].Workflow.Merge != def.Merge {
				t.Fatalf("retry journal lost draft or merge policy: %+v, %v", runs, err)
			}
		})
	}
}

func TestWorkflowInputHTTPRestartAtAdmission(t *testing.T) {
	t.Parallel()
	for _, source := range []string{"prompt", "chat", "json", "library"} {
		for _, boundary := range []string{"waiting", "started", "stopped"} {
			t.Run(source+"/"+boundary, func(t *testing.T) {
				init := localruntime.InitConfig{RuntimeConfigPath: filepath.Join(t.TempDir(), "config.json")}
				if err := os.WriteFile(init.RuntimeConfigPath, []byte(`{"workflow_enabled":true}`), 0600); err != nil {
					t.Fatal(err)
				}
				const id = "original-task"
				var captured config.Config
				var submissions, publications int
				var release func()
				newServer := func() *web.Server {
					broker := web.NewBroker()
					server := web.NewServer("", broker)
					if err := configureWorkflows(t.Context(), init, nil, &server, broker, nil, nil); err != nil {
						t.Fatal(err)
					}
					server.Workflows.InspectPRState = func(context.Context, string, string) (workflow.Item, error) { return workflow.Item{Merged: true}, nil }
					controller := newLocalTaskController()
					server.ActiveTasks = controller.ActiveTasks
					server.StopTask = func(_ context.Context, id string) error { return controller.Stop(id) }
					server.ReviewSettingsStatus = func(context.Context) (web.ReviewSettingsState, error) {
						return web.ReviewSettingsState{ChatEnabled: true, JSONEnabled: true}, nil
					}
					server.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
						c, err := parseWorkflowOrSelection(body)
						if err != nil {
							return "", err
						}
						if submissions == 0 {
							captured = c
						} else {
							input, _ := ctx.Value(workflowInputSubmission{}).(workflowInputSubmission)
							if input.requestID != id || input.source != source || !reflect.DeepEqual(c, captured) {
								t.Fatal("recovery changed request, route, input or policy")
							}
						}
						submissions++
						attempt := fmt.Sprint(submissions)
						if err := server.Workflows.BindInput(c.Workflow.EventID, id, attempt); err != nil {
							return "", err
						}
						_, cancel := context.WithCancelCause(t.Context())
						t.Cleanup(func() { cancel(nil) })
						handle := controller.registerWithStop(id, cancel, server.Workflows.StopWaitingInput)
						broker.RecordTaskRunConfigWithSource(id, body, source)
						broker.IngestLog("task status=queued request_id=" + id)
						release = func() {
							handle.SetRunning(true)
							if err := server.Workflows.StartInput(c.Workflow.EventID, id, attempt); err != nil {
								t.Fatal(err)
							}
							if boundary == "waiting" {
								if err := server.Workflows.RecordInputPR(c.Workflow.EventID, id, "https://github.com/acme/repo/pull/42"); err != nil {
									t.Fatal(err)
								}
								publications++
							}
						}
						return id, nil
					}
					return &server
				}
				server := newServer()
				w := workflow.Definition{ID: "fixture", Name: "Fixture", Repository: "acme/repo", Enabled: true, TaskCap: new(1),
					Trigger: workflow.Trigger{Event: "app." + source}, Filters: workflow.Filters{Mode: "all"},
					Task: workflow.Task{Kind: "implement", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
				policy := workflow.ExecutionPolicy{ReviewCycles: 1, ReviewAgent: config.ReviewAgentConfig{Complexity: "easy", Instructions: "Verify fixture bytes."}}
				doc := workflow.Document{Version: workflow.Version, DefaultExecution: &policy, Workflows: []workflow.Definition{w}}
				if _, err := server.Workflows.Store.Save(doc); err != nil {
					t.Fatal(err)
				}
				path, body := "/api/local-prompt", `{"repoUrl":"https://github.com/acme/repo","prompt":"Update fixture."}`
				if source == "library" {
					path, body = "/api/library/run", `{"repoUrl":"https://github.com/acme/repo","libraryTaskName":"unit-test-coverage"}`
				}
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("X-Agent-Task-Source", source)
				resp := httptest.NewRecorder()
				server.Handler().ServeHTTP(resp, req)
				if resp.Code != 202 || submissions != 1 {
					t.Fatalf("HTTP %d: %s", resp.Code, resp.Body)
				}
				checkQueued := func() {
					resp := httptest.NewRecorder()
					server.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
					var status struct {
						Stats map[string]any `json:"stats"`
					}
					if json.Unmarshal(resp.Body.Bytes(), &status) != nil || status.Stats["active_tasks"] != float64(0) || status.Stats["pending_tasks"] != float64(1) {
						t.Fatalf("stats = %v", status.Stats)
					}
				}
				checkQueued()
				doc, err := server.Workflows.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				doc.Workflows[0].Task.Instructions = "New instructions for future submissions."
				doc.DefaultExecution.ReviewCycles = 3
				if _, err := server.Workflows.Store.Save(doc); err != nil {
					t.Fatal(err)
				}
				switch boundary {
				case "started":
					release()
				case "stopped":
					if err := server.StopTask(t.Context(), id); err != nil {
						t.Fatal(err)
					}
				}
				restart := func() {
					server = newServer()
					for range 2 {
						if err := server.Workflows.Tick(t.Context()); err != nil {
							t.Fatal(err)
						}
					}
				}
				restart()
				want := 1
				if boundary == "waiting" {
					want = 2
					checkQueued()
					release()
					if publications != 1 {
						t.Fatal("expected one PR")
					}
				}
				restart()
				if submissions != want {
					t.Fatalf("submissions = %d, want %d", submissions, want)
				}
			})
		}
	}
}
