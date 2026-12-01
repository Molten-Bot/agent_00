package main

import (
	"encoding/json"
	"errors"
	"io"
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
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestTaskTimingSurvivesTranscriptCleanupAndRestart(t *testing.T) {
	t.Parallel()
	const id = "local-task"
	root := filepath.Join(t.TempDir(), logDirectoryName)
	mirror, err := newTaskLogMirror(root)
	if err != nil {
		t.Fatal(err)
	}
	logger := newTerminalLogger(io.Discard, false)
	logger.sink = mirror
	broker := web.NewBroker()
	router := newRuntimeLogRouter(logger, broker, localruntime.LogLevelInfo)
	router.Printf("task status=start request_id=%s", id)

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	timingCtx := tasktiming.WithRecorder(t.Context(), id, "first", func() time.Time { return now }, router.Printf)
	submission := tasktiming.WithIssueAdmissionStart(t.Context(), now.Add(-41*time.Second))
	tasktiming.Accepted(timingCtx, now, tasktiming.IssueAdmissionStart(submission))
	now = now.Add(2 * time.Second)
	tasktiming.Set(timingCtx, "")
	task, _ := broker.Task(id)
	if task.Status != "running" || !strings.Contains(task.Logs[len(task.Logs)-1].Text, "wall_ms=2000") {
		t.Fatalf("timing did not appear in task output or affected the task state: %+v", task)
	}
	dir, _ := taskLogDir(root, id)
	transcript, err := os.ReadFile(filepath.Join(dir, logFileName))
	if err != nil || !strings.Contains(string(transcript), "wall_ms=2000") {
		t.Fatalf("wall timing missing from transcript: %s, err = %v", transcript, err)
	}
	if err := mirror.removeTaskTranscripts(dir); err != nil {
		t.Fatal(err)
	}
	logger.Close()

	restarted, err := newTaskLogMirror(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { restarted.Close() })
	spans, err := restarted.TaskTiming(t.Context(), id)
	if err != nil || len(spans) != 2 || spans[0].Stage != tasktiming.IssueAdmission || spans[0].WallMS == nil || *spans[0].WallMS != 41000 ||
		spans[1].Stage != tasktiming.Queue || spans[1].WallMS == nil || *spans[1].WallMS != 2000 || spans[0].Attempt != spans[1].Attempt {
		t.Fatalf("restored timeline = %+v, err = %v", spans, err)
	}
}

func TestConfirmedIssueMergeRetainsTaskTiming(t *testing.T) {
	root := t.TempDir()
	// The offline fixture needs app's private test helpers. Run that subtest
	// separately and feed its emitted timing lines into the serve-mode router.
	fixturePath := filepath.Join(root, "handoff.json")
	result, err := (execx.OSRunner{}).Run(t.Context(), execx.Command{
		Name: "go", Args: []string{"test", "-count=1", "../../internal/app",
			"-run", "^TestClaimedIssueDraftHandoff$/^deliver_captured_policy_repair_with_worktree_deletion$",
			"-args", "-draft-handoff-timing-output=" + fixturePath},
	})
	if err != nil {
		t.Fatalf("offline issue handoff: %v\n%s\n%s", err, result.Stdout, result.Stderr)
	}
	body, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Run    workflow.Run
		PR     workflow.Item
		ByApp  bool
		Timing string
	}
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	run, pr := fixture.Run, fixture.PR
	id, prURL, mergedAt := run.RequestID, pr.URL, pr.MergedAt
	if id == "" || run.ID == "" || prURL == "" || !pr.Merged || !fixture.ByApp || mergedAt.IsZero() {
		t.Fatalf("offline handoff did not confirm an app merge: task=%q event=%q byApp=%t PR=%+v", id, run.ID, fixture.ByApp, pr)
	}

	t.Setenv("HARNESS_WORKSPACE_DISK_BASE", root)
	t.Setenv("HARNESS_WORKSPACE_ROOT_NAME", "workspaces")
	workDir := filepath.Join(root, "workspaces", strings.Repeat("a", 32))
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(root, "logs", logDirectoryName)
	claimRoot := filepath.Join(root, "issue-claims")

	start := func() (web.Server, *terminalLogger) {
		t.Helper()
		mirror, err := newTaskLogMirror(logRoot)
		if err != nil {
			t.Fatal(err)
		}
		logger := newTerminalLogger(io.Discard, false)
		logger.sink = mirror
		t.Cleanup(logger.Close)
		server := web.NewServer("", web.NewBroker())
		server.IssueClaims = &localruntime.IssueClaimStore{Root: claimRoot}
		server.Logf = newRuntimeLogRouter(logger, server.Broker, localruntime.LogLevelInfo).Printf
		configureTaskCleanup(&server, mirror, newLocalTaskController(), func() {})
		return server, logger
	}
	readTiming := func(server web.Server) []tasktiming.Span {
		t.Helper()
		resp := httptest.NewRecorder()
		server.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/tasks/"+id+"/timing", nil))
		var spans []tasktiming.Span
		if err := json.Unmarshal(resp.Body.Bytes(), &spans); err != nil || resp.Code != http.StatusOK {
			t.Fatalf("timing HTTP %d: %s (%v)", resp.Code, resp.Body.String(), err)
		}
		return spans
	}
	server, logger := start()
	claimID := strings.Repeat("b", 32)
	record := localruntime.IssueClaimRecord{
		Version: 2, ID: claimID, RequestID: id, State: "fulfilled", Outcome: "completed",
		PRURL: prURL, PRTitle: pr.Title, VerifiedAt: mergedAt.Add(-time.Second),
		CompletedPRVerification: "Verify repaired fixture", WorkspaceDir: workDir,
		Run: config.Config{
			GitHubIssue: &config.GitHubIssueConfig{Repository: "acme/repo", Number: 17, Claim: &config.GitHubIssueClaim{ID: claimID, Attempt: 1}},
			Workflow:    &config.WorkflowRunConfig{ID: run.Workflow.ID, EventID: run.ID},
		},
	}
	if err := server.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	if err := server.IssueClaims.BeginExecution(record); err != nil {
		t.Fatal(err)
	}
	const transcript = "original implementation transcript"
	server.Logf("task status=start request_id=%s", id)
	server.Logf("agent request_id=%s %s", id, transcript)
	server.Logf("task status=completed request_id=%s pr_url=%s workspace=%q", id, prURL, workDir)
	for line := range strings.SplitSeq(fixture.Timing, "\n") {
		server.Logf("%s", line)
	}
	before := readTiming(server)
	want, err := tasktiming.Read(t.Context(), strings.NewReader(fixture.Timing), id)
	if err != nil || !reflect.DeepEqual(before, want) {
		t.Fatalf("timing endpoint returned %+v from %d offline spans, err = %v", before, len(want), err)
	}
	for _, stage := range []tasktiming.Stage{tasktiming.IssueAdmission, tasktiming.Implementation, tasktiming.Checks,
		tasktiming.Review, tasktiming.Repair, tasktiming.Verification, tasktiming.Ready, tasktiming.Merge} {
		if !slices.ContainsFunc(before, func(span tasktiming.Span) bool {
			return span.Stage == stage && span.EndedAt != nil && span.WallMS != nil
		}) {
			t.Errorf("offline handoff timeline missing completed %s span: %+v", stage, before)
		}
	}

	// The workflow saves the app receipt before the PR monitor observes the merge.
	if err := server.RecordIssueMerge(run, pr, fixture.ByApp); err != nil {
		t.Fatal(err)
	}
	task, _ := server.Broker.Task(id)
	if handled, err := server.RecordMonitoredIssueMerge(t.Context(), task, pr.Title, mergedAt); err != nil || !handled {
		t.Fatalf("confirmed issue merge handled = %t, err = %v", handled, err)
	}
	if task, _ := server.Broker.Task(id); task.Status != "merged" {
		t.Fatalf("task status = %q, want merged", task.Status)
	}
	for _, path := range []string{workDir, filepath.Join(claimRoot, ".storage-reserve-"+claimID)} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected merge cleanup to remove %s: %v", path, err)
		}
	}
	logDir, _ := taskLogDir(logRoot, id)
	for _, name := range []string{logFileName, legacyTaskLogFileName} {
		body, err := os.ReadFile(filepath.Join(logDir, name))
		if (err != nil && !errors.Is(err, os.ErrNotExist)) || strings.Contains(string(body), transcript) {
			t.Errorf("original transcript remains in %s: %v", name, err)
		}
	}
	if got := readTiming(server); !reflect.DeepEqual(got, before) {
		t.Errorf("merged timeline = %+v, want all %d original spans", got, len(before))
	}
	logger.Close()

	restarted, _ := start()
	if got := readTiming(restarted); !reflect.DeepEqual(got, before) {
		t.Errorf("restarted timeline = %+v, want all %d original spans", got, len(before))
	}
	got, err := restarted.IssueClaims.Load(claimID)
	if err != nil || !got.PRMerged() || !got.PRMergedByApp || !got.PRMergedAt.Equal(mergedAt) ||
		!got.Fulfilled() || got.ExecutionAgentAttempts != nil || got.CompletedPRVerification != record.CompletedPRVerification {
		t.Fatalf("restarted claim = %+v, err = %v", got, err)
	}
	resp := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var snapshot web.Snapshot
	if err := json.Unmarshal(resp.Body.Bytes(), &snapshot); err != nil || resp.Code != http.StatusOK ||
		len(snapshot.Tasks) != 1 || snapshot.Tasks[0].RequestID != id || snapshot.Tasks[0].Status != "merged" || snapshot.Tasks[0].CanRerun {
		t.Fatalf("restarted status HTTP %d: tasks = %+v, err = %v", resp.Code, snapshot.Tasks, err)
	}

	resp = httptest.NewRecorder()
	server.Handler().ServeHTTP(resp, httptest.NewRequest(http.MethodPost, "/api/tasks/"+id+"/close", nil))
	if got := readTiming(restarted); resp.Code != http.StatusOK || len(got) != 0 {
		t.Fatalf("explicit close HTTP %d left timing spans %+v", resp.Code, got)
	}
}
