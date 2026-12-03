package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestPromptWorkflowNoChanges(t *testing.T) {
	if len(os.Args) == 6 && os.Args[3] == "serve-fixture" {
		os.Exit(runServer([]string{"--config", os.Args[4], "--ui-listen", os.Args[5], "--parallel", "1"}))
	}

	root := t.TempDir()
	write := func(name, body string, mode os.FileMode) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
		return path
	}
	repo := filepath.Join(root, "repo")
	const repoURL = "https://github.com/acme/repo"
	seed, err := filepath.Abs("../../library/AGENTS.md")
	if err != nil {
		t.Fatal(err)
	}
	env := []string{
		"PATH=" + root + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + root, "TMPDIR=" + root,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ALLOW_PROTOCOL=file",
		"GIT_AUTHOR_NAME=Fixture", "GIT_AUTHOR_EMAIL=fixture@example.test",
		"GIT_COMMITTER_NAME=Fixture", "GIT_COMMITTER_EMAIL=fixture@example.test",
		"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=url." + repo + ".insteadOf", "GIT_CONFIG_VALUE_0=" + repoURL,
		"GITHUB_TOKEN=fixture-token", "OPENAI_API_KEY=fixture-key", "HARNESS_CODEX_AUTH_MODE=api-key",
		"HARNESS_WORKSPACE_RAM_BASE=" + root, "HARNESS_WORKSPACE_DISK_BASE=" + root,
		"HARNESS_AGENTS_SEED_PATH=" + seed,
	}
	git := func(args ...string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), "git", args...)
		cmd.Dir, cmd.Env = root, env
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	git("init", "-q", "-b", "main", repo)
	write("repo/existing.txt", "VERIFIED\n", 0o600)
	git("-C", repo, "add", "existing.txt")
	git("-C", repo, "commit", "-qm", "Base fixture")
	write("gh", `#!/bin/sh
case "$1 $2" in
  "auth status"|"auth setup-git") ;;
  "--version ") echo 'gh version 2.0' ;;
  "pr list") echo '[]' ;;
  "api user") echo '{"login":"fixture"}' ;;
  "repo view") echo '{"nameWithOwner":"acme/repo","isPrivate":true,"defaultBranchRef":{"name":"main"}}' ;;
  *) echo "Unexpected gh arguments: $*" >&2; exit 1 ;;
esac
`, 0o700)
	write("codex", `#!/bin/sh
case "$1" in
  --help|--version) echo 'codex-cli 0.1.0' ;;
  app-server) exit 0 ;;
  *)
    prompt=$(cat)
    case "$prompt" in
      *'Create missing.txt'*)
        test ! -e missing.txt || exit 1
        echo 'Which bytes should the file contain?'
        ;;
      *'Create existing.txt'*)
        test "$(git show HEAD:existing.txt | od -An -tx1 | tr -d ' \n')" = 56455249464945440a || exit 1
        echo "No repository changes required. existing.txt already contains VERIFIED on HEAD commit $(git rev-parse HEAD)."
        ;;
      *) exit 1 ;;
    esac
    ;;
esac
`, 0o700)

	configPath := write("runtime.json", `{"version":"v1","agent_harness":"codex","workflow_enabled":true,"review_watch":{"enabled":false}}`, 0o600)
	journal := &workflow.Engine{StatePath: filepath.Join(root, "workflow-state.json")}
	workflowStore := &workflow.Store{Path: filepath.Join(root, "workflows.json")}
	def := workflow.Definition{ID: "prompt", Name: "Prompt fixture", Repository: "acme/repo", Enabled: true,
		Trigger: workflow.Trigger{Event: "app.prompt"}, Filters: workflow.Filters{Mode: "all"},
		Task: workflow.Task{Kind: "implement", BaseBranch: "main", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
	if err := workflowStore.Initialize(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{def}}); err != nil {
		t.Fatal(err)
	}

	logPath := filepath.Join(root, "server.log")
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	waitFor := func(description string, check func() bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		for !check() {
			select {
			case <-ctx.Done():
				output, _ := os.ReadFile(logPath)
				t.Fatalf("waiting for %s: %v\n%s", description, ctx.Err(), output)
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	client := &http.Client{Timeout: 2 * time.Second}
	request := func(url, method, path, body string, response any) error {
		req, err := http.NewRequestWithContext(t.Context(), method, url+path, strings.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusAccepted {
			var problem map[string]any
			_ = json.NewDecoder(res.Body).Decode(&problem)
			return fmt.Errorf("%s %s: HTTP %d %v", method, path, res.StatusCode, problem)
		}
		return json.NewDecoder(res.Body).Decode(response)
	}
	start := func() (string, func()) {
		t.Helper()
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := listener.Addr().String()
		listener.Close()
		url := "http://" + addr
		cmd := exec.Command(os.Args[0], "-test.run=^TestPromptWorkflowNoChanges$", "--", "serve-fixture", configPath, addr)
		cmd.Env = env
		cmd.Stdout, cmd.Stderr = log, log
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		stop := sync.OnceFunc(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			timer := time.AfterFunc(5*time.Second, func() { _ = cmd.Process.Kill() })
			defer timer.Stop()
			if err := cmd.Wait(); err != nil {
				t.Error(err)
			}
		})
		t.Cleanup(stop)
		waitFor("dashboard startup", func() bool {
			return request(url, http.MethodGet, "/api/status", "", &web.Snapshot{}) == nil
		})
		return url, stop
	}

	url, stop := start()
	submit := func(name string) string {
		t.Helper()
		prompt := "Create " + name + " containing exactly the single line VERIFIED followed by LF."
		var result struct {
			RequestID string `json:"request_id"`
		}
		body := fmt.Sprintf(`{"repoUrl":%q,"prompt":%q}`, repoURL, prompt)
		if err := request(url, http.MethodPost, "/api/local-prompt", body, &result); err != nil || result.RequestID == "" {
			t.Fatalf("submit %s: %+v, %v", name, result, err)
		}
		return result.RequestID
	}
	readTask := func(id string) web.Task {
		t.Helper()
		var snapshot web.Snapshot
		if err := request(url, http.MethodGet, "/api/status", "", &snapshot); err != nil {
			t.Fatal(err)
		}
		for _, task := range snapshot.Tasks {
			if task.RequestID == id {
				return task
			}
		}
		return web.Task{}
	}
	readReceipt := func(id string) workflow.Run {
		t.Helper()
		runs, err := journal.Runs()
		if err != nil {
			t.Fatal(err)
		}
		for _, run := range runs {
			if run.RequestID == id {
				return run
			}
		}
		return workflow.Run{}
	}
	failedID := submit("missing.txt")
	wantReason := noChangesFailureDetail(localSubmitSource)
	assertFailure := func() {
		t.Helper()
		task := readTask(failedID)
		if task.Status != "error" || task.ExitCode != app.ExitCodex || task.Error != wantReason || task.PRURL != "" {
			t.Fatalf("dashboard required-change result = %s, exit %d, diagnostic %q, PR %q", task.Status, task.ExitCode, task.Error, task.PRURL)
		}
		for _, transition := range task.StatusTransitions {
			if transition.Status == "no_changes" || transition.Status == "completed" {
				t.Fatalf("required-change task reported success: %+v", task.StatusTransitions)
			}
		}
		run := readReceipt(failedID)
		if run.Outcome == nil || run.Outcome.Status != "failed" || !run.Outcome.NoChanges || run.Outcome.ExitCode != app.ExitCodex ||
			run.Outcome.Reason != wantReason || run.LinkedPRURL() != "" {
			t.Fatalf("required-change workflow receipt = %+v", run.Outcome)
		}
	}
	waitFor("required-change dashboard error", func() bool { return readTask(failedID).Status == "error" })
	assertFailure()

	validID := submit("existing.txt")
	waitFor("evidence-backed workflow receipt", func() bool { return readReceipt(validID).Outcome != nil })
	validTask, validRun := readTask(validID), readReceipt(validID)
	if validTask.Status != "no_changes" || validTask.ExitCode != 0 || validTask.Error != "" || validTask.PRURL != "" ||
		validRun.Outcome == nil || validRun.Outcome.Status != "succeeded" || !validRun.Outcome.NoChanges || validRun.LinkedPRURL() != "" {
		t.Fatalf("evidence-backed no-op task = %s (exit %d, error %q), workflow = %+v", validTask.Status, validTask.ExitCode, validTask.Error, validRun.Outcome)
	}
	if err := request(url, http.MethodPost, "/api/workflows/scan", "", &map[string]bool{}); err != nil {
		t.Fatal(err)
	}
	waitFor("terminal failed workflow", func() bool { return readReceipt(failedID).Status == "failed" })
	waitFor("terminal succeeded workflow for evidence-backed no-op", func() bool {
		output, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.Lines(string(output)) {
			if strings.HasPrefix(line, "workflow event=transition ") &&
				strings.Contains(line, fmt.Sprintf("request_id=%q ", validID)) && strings.Contains(line, " status=succeeded ") {
				return true
			}
		}
		return false
	})
	stop()

	url, _ = start()
	assertFailure()
	if run := readReceipt(failedID); run.Status != "failed" || run.Reason != wantReason {
		t.Fatalf("restarted workflow = %q, reason %q", run.Status, run.Reason)
	}
}
