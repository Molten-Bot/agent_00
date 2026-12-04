package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
	"golang.org/x/sys/unix"
)

func TestMergedIssueReleasesReservationsWithOrphanedSandbox(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	// Replay the confirmed merge from the offline issue, repair and delivery
	// fixture through the controller that owns the claim and exclusion label.
	handoffPath := filepath.Join(t.TempDir(), "handoff.json")
	result, err := (execx.OSRunner{}).Run(ctx, execx.Command{
		Name: "go", Args: []string{"test", "-count=1", "../app",
			"-run", "^TestClaimedIssueDraftHandoff$/^deliver_captured_policy_repair_with_worktree_deletion$",
			"-args", "-draft-handoff-timing-output=" + handoffPath},
	})
	if err != nil {
		t.Fatalf("offline issue handoff: %v\n%s\n%s", err, result.Stdout, result.Stderr)
	}
	body, err := os.ReadFile(handoffPath)
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Run   workflow.Run
		PR    workflow.Item
		ByApp bool
	}
	if err := json.Unmarshal(body, &fixture); err != nil {
		t.Fatal(err)
	}
	run, pr := fixture.Run, fixture.PR
	if !fixture.ByApp || !pr.Merged || run.AppMerge == nil || pr.MergedAt.IsZero() || run.MergeCompletionTime().IsZero() {
		t.Fatalf("offline handoff missing app merge or timing: %+v", fixture)
	}
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	record.StartedAt = record.StoppedAt.Add(-time.Minute)
	record.PRURL = pr.URL
	record.ReviewHead = run.MergeHead
	record.CompletedPRVerification = "Verify the repaired draft."
	workspaceDir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	record.WorkspaceDir, err = filepath.Rel(cwd, workspaceDir)
	if err != nil {
		t.Fatal(err)
	}
	const (
		group     = 42
		pid       = "43"
		bootID    = "fixture-boot"
		namespace = "pid:[4026531836]"
	)
	record.ProcessGroups = []int{group}
	record.ProcessBootID = bootID
	record.Run.Workflow.EventID = run.ID
	run.RequestID = record.RequestID
	if err := s.IssueClaims.BeginExecution(record); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordIssueMerge(run, pr, fixture.ByApp); err != nil {
		t.Fatal(err)
	}
	s.Broker.IngestLog("task status=completed request_id=" + record.RequestID + " pr_url=" + pr.URL)
	f.issue.State = "CLOSED"
	reserve := filepath.Join(s.IssueClaims.Root, ".storage-reserve-"+record.ID)
	self := strconv.Itoa(os.Getpid())
	proc := fstest.MapFS{
		"sys/kernel/random/boot_id":        {Data: []byte(bootID + "\n")},
		"stat":                             {Data: fmt.Appendf(nil, "btime %d\n", record.StartedAt.Unix())},
		"self":                             {Mode: fs.ModeSymlink, Data: []byte(self)},
		self + "/ns/pid":                   {Mode: fs.ModeSymlink, Data: []byte(namespace)},
		pid + "/stat":                      {Data: []byte("43 (bwrap) S 1 42 0 0 0 0 0 0 0 0 0 0 0 0 0 0 1 0 100\n")},
		pid + "/exe":                       {Mode: fs.ModeSymlink, Data: []byte("/usr/bin/bwrap")},
		pid + "/environ":                   {Data: []byte("AGENT00_AGENT_IO_DIR=" + filepath.Join(workspaceDir, workspace.AgentIODirName) + "\x00")},
		pid + "/task/" + pid + "/children": {},
		pid + "/fdinfo/3":                  {Data: []byte("flags:\t02000000\n")},
	}
	s.issueProcessProbe = localruntime.IssueProcessProbe{
		Proc: proc,
		GroupAlive: func(id int) (bool, error) {
			if id != group {
				t.Fatalf("unexpected process group probe: %d", id)
			}
			return true, nil
		},
	}
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(reserve); err != nil || f.deletes != 0 {
		t.Fatalf("cleanup without monitor evidence: reserve=%v, label removals=%d", err, f.deletes)
	}
	// The group stays live while its only member reaches the monitor phase.
	proc[pid+"/fdinfo/4"] = &fstest.MapFile{Data: fmt.Appendf(nil, "flags:\t%#o\nsigmask:\t%x\n",
		unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_RDWR, 1<<(unix.SIGCHLD-1))}
	for range 2 {
		if err := s.ReconcileIssueWork(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.ID != record.ID || got.RequestID != record.RequestID ||
		!got.PRMergedByApp || !got.Fulfilled() || !got.PRMergedAt.Equal(pr.MergedAt) ||
		!got.MergeCompletedAt.Equal(run.MergeCompletionTime()) || !got.StoppedAt.Equal(record.StoppedAt) ||
		got.ReviewHead != record.ReviewHead || got.CompletedPRVerification != record.CompletedPRVerification ||
		!slices.Equal(got.ProcessGroups, record.ProcessGroups) || len(got.ProcessSandboxes) != 0 ||
		got.ExecutionAgentAttempts != nil ||
		got.LabelAdded || got.UnlockPending || f.deletes != 1 || len(f.submissions) != 1 ||
		githubIssueHasAnyLabel(f.issue, []string{record.Run.GitHubIssue.Claim.ExclusionLabel}) {
		t.Fatalf("merged claim cleanup lost evidence or left reservations: %+v, label removals=%d, dispatches=%d", got, f.deletes, len(f.submissions))
	}
	if _, err := os.Stat(reserve); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("execution reserve after cleanup: %v", err)
	}
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), "pull request is already merged") {
		t.Fatalf("retry after merge: HTTP %d, %s", response.Code, response.Body.String())
	}
	snapshot := s.Broker.Snapshot()
	if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].RequestID != record.RequestID ||
		snapshot.Tasks[0].Status != "merged" || len(snapshot.Releases) != 1 {
		t.Fatalf("expected one terminal merged task and release: tasks=%+v releases=%+v", snapshot.Tasks, snapshot.Releases)
	}
}

func TestMergedIssueConfirmsAbsentLegacyWorkerThroughRecovery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.ProcessGroups = []int{42}
	record.ProcessBootID = "fixture-boot"
	if err := s.IssueClaims.BeginExecution(record); err != nil {
		t.Fatal(err)
	}
	pr := issuePullRequest{URL: record.PRURL, Merged: true, MergedAt: time.Now().UTC()}
	if err := s.saveMergedIssuePR(record, pr, "", true); err != nil {
		t.Fatal(err)
	}
	f.issue.State = "CLOSED"
	self := strconv.Itoa(os.Getpid())
	alive := true
	s.issueProcessProbe = localruntime.IssueProcessProbe{
		Proc: fstest.MapFS{
			"sys/kernel/random/boot_id": {Data: []byte("fixture-boot\n")},
			"self":                      {Mode: fs.ModeSymlink, Data: []byte(self)},
			self + "/ns/pid":            {Mode: fs.ModeSymlink, Data: []byte("pid:[4026531836]")},
		},
		GroupAlive: func(int) (bool, error) { return alive, nil },
	}
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusConflict {
		t.Fatalf("live group confirmation: HTTP %d, %s", response.Code, response.Body.String())
	}
	alive = false
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	reserve := filepath.Join(s.IssueClaims.Root, ".storage-reserve-"+record.ID)
	if _, err := os.Stat(reserve); err != nil || f.deletes != 0 || latestRecoveryRecord(t, s).LegacyProcessStopConfirmed {
		t.Fatalf("cleanup without confirmation: reserve=%v, label removals=%d", err, f.deletes)
	}
	if response := retryIssue(t, s, record.ID, false); response.Code != http.StatusConflict {
		t.Fatalf("missing confirmation: HTTP %d, %s", response.Code, response.Body.String())
	}
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusOK {
		t.Fatalf("absent legacy group confirmation: HTTP %d, %s", response.Code, response.Body.String())
	}
	got := latestRecoveryRecord(t, s)
	if !got.LegacyProcessStopConfirmed || !got.PRMergedByApp || !got.PRMergedAt.Equal(pr.MergedAt) ||
		!got.StoppedAt.Equal(record.StoppedAt) || !slices.Equal(got.ProcessGroups, record.ProcessGroups) ||
		got.LabelAdded || got.UnlockPending || got.ExecutionAgentAttempts != nil ||
		f.deletes != 1 || len(f.submissions) != 1 {
		t.Fatalf("merged claim cleanup lost evidence or left reservations: %+v, label removals=%d, dispatches=%d", got, f.deletes, len(f.submissions))
	}
	if _, err := os.Stat(reserve); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("execution reserve after cleanup: %v", err)
	}
}
