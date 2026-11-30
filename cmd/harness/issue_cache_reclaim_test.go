package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

func TestIssueCacheReclaimUnblocksWorkspaceAdmission(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		merged, inherited, moved, failure, legacyBusy bool
	}{
		{name: "verified"},
		{name: "merged with incomplete evidence", merged: true},
		{name: "merged retry with inherited workspace", merged: true, inherited: true},
		{name: "merged retry with moved inherited workspace", merged: true, inherited: true, moved: true},
		{name: "verified with active alternate runtime", legacyBusy: true},
		{name: "merged with active alternate runtime", merged: true, legacyBusy: true},
		{name: "cleanup failure", failure: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, terminal := lifecycleRecord(t)
			root := filepath.Join(filepath.Dir(store.Root), "issue-workspaces")
			now := time.Now()
			cache := filepath.Join(workspace.AgentIODirName, "cache")
			npm := filepath.Join(cache, "npm", "_cacache", "content")
			goBuild := filepath.Join(cache, "go-build", "object")
			files := []string{
				npm, goBuild, filepath.Join(cache, "npm", "_logs", "npm.log"),
				filepath.Join(cache, "go-mod", "module.go"),
				filepath.Join("repo", "tracked.go"), "review.json", "task.log",
			}
			save := func(record localruntime.IssueClaimRecord) {
				t.Helper()
				if err := store.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			seed := func(record localruntime.IssueClaimRecord) {
				t.Helper()
				save(record)
				for _, file := range files {
					path := filepath.Join(root, filepath.Base(record.WorkspaceDir), file)
					if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(file), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			terminal.State, terminal.Outcome, terminal.VerifiedAt = "fulfilled", "completed", now
			terminal.WorkspaceDir = filepath.Join(root, terminal.ID)
			another := func(id string, number int) localruntime.IssueClaimRecord {
				record := terminal
				record.ID = strings.Repeat(id, 32)
				record.WorkspaceDir = filepath.Join(root, record.ID)
				record.Run.GitHubIssue = &config.GitHubIssueConfig{
					Repository: "acme/repo", Number: number, Claim: &config.GitHubIssueClaim{ID: record.ID},
				}
				record.VerifiedAt = now.Add(-time.Hour)
				return record
			}
			active := another("b", 18)
			seed(active)
			lock, err := store.TryLock(localruntime.IssueExecutionKey(active.Run.GitHubIssue))
			if err != nil || lock == nil {
				t.Fatalf("acquire active worker lock: %v", err)
			}
			defer lock.Close()

			retained := another("c", 19)
			if tc.merged {
				retained = mergedIssueWithIncompleteEvidence(retained, retained.VerifiedAt)
			}
			seed(retained)
			retry := another("d", 19)
			retry.WorkspaceDir = retained.WorkspaceDir
			retry.State, retry.Outcome = localruntime.IssueChecksPending, localruntime.IssueChecksPending
			save(retry)

			crossLayout := another("1", 22)
			if tc.merged {
				crossLayout = mergedIssueWithIncompleteEvidence(crossLayout, crossLayout.VerifiedAt)
			}
			seed(crossLayout)
			legacy := &localruntime.IssueClaimStore{Root: filepath.Join(filepath.Dir(store.Root), "issue-queue", "issue-claims")}
			legacyRetry := another("2", 22)
			legacyRetry.WorkspaceDir = filepath.Join(t.TempDir(), "issue-workspaces", crossLayout.ID)
			legacyRetry.State, legacyRetry.Outcome = localruntime.IssueChecksPending, localruntime.IssueChecksPending
			if err := legacy.Save(legacyRetry); err != nil {
				t.Fatal(err)
			}
			if tc.legacyBusy {
				lock, err := legacy.TryControlLock("instance")
				if err != nil || lock == nil {
					t.Fatalf("acquire alternate runtime instance lock: %v", err)
				}
				defer lock.Close()
			}

			workspaceOwnerID := terminal.ID
			if tc.inherited {
				previous := terminal
				previous.State, previous.Outcome = "blocked", "stopped"
				previous.LabelAdded, previous.Control = false, "stopped"
				previous.VerifiedAt = time.Time{}
				if tc.moved {
					previous.WorkspaceDir = filepath.Join(t.TempDir(), "issue-workspaces", workspaceOwnerID)
				}
				save(previous)
				terminal = inheritedIssueRetry(previous, "3")
				terminal.Control = ""
			}
			if tc.merged {
				terminal = mergedIssueWithIncompleteEvidence(terminal, now)
			}
			seed(terminal)
			before, err := store.Load(terminal.ID)
			if err != nil {
				t.Fatal(err)
			}

			outside := t.TempDir()
			symlinked := another("e", 20)
			save(symlinked)
			if err := os.Symlink(retained.WorkspaceDir, symlinked.WorkspaceDir); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(outside, "keep")
			if err := os.WriteFile(sentinel, []byte("outside"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(outside, filepath.Join(root, workspaceOwnerID, filepath.Dir(npm), "outside")); err != nil {
				t.Fatal(err)
			}

			const unit = workspace.MinimumFreeBytes
			var free atomic.Uint64
			free.Store(unit)
			diskSpace := func(string) (string, uint64, uint64, error) { return "disk", free.Load(), 6 * unit, nil }
			logs := make(chan string, 32)
			logf := func(format string, args ...any) { logs <- fmt.Sprintf(format, args...) }
			cleanup := issueCacheReclaimer{
				claims: store, diskSpace: diskSpace, logf: logf,
				remove: func(root *os.Root, name string) error {
					if tc.failure {
						return os.ErrPermission
					}
					if err := root.RemoveAll(name); err != nil {
						return err
					}
					free.Add(unit)
					return nil
				},
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			controller := localruntime.NewAdaptiveScheduler(localruntime.SchedulerConfig{MaxParallel: 1}, logf,
				localruntime.WithSchedulerDiskSpace(diskSpace),
				localruntime.WithSchedulerDiskReclaim(func(path, device string, target uint64) {
					cleanup.reclaim(ctx, path, device, target)
				}),
			)
			next := another("f", 21)
			nextCtx := context.WithValue(ctx, issueExecutionContextKey{}, &issueExecution{record: next})
			key := localruntime.TaskDiskKey(terminal.Run.RepoList())
			history, err := localruntime.OpenTaskDiskHistory("")
			if err != nil {
				t.Fatal(err)
			}
			if err := history.Record(key, 3*unit); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			request := localTaskDiskRequest(nextCtx, history, key)
			// Keep the simulated disk independent of the test's temporary filesystem.
			request.CheckPersistentStorage = func(string) error { return nil }
			go func() {
				_, release, err := controller.AcquireWorkspace(ctx, "next-issue", request, false)
				if err == nil {
					release()
				}
				done <- err
			}()
			var queued, reclaimed bool
			wantReservation := fmt.Sprintf("required_bytes=%d reserved_bytes=0", 3*unit)
			for !queued || !reclaimed {
				select {
				case line := <-logs:
					if !queued && strings.Contains(line, "reason=disk_space") {
						queued = strings.Contains(line, "request_id=next-issue") && strings.Contains(line, wantReservation)
					}
					if strings.Contains(line, "action=reclaim_issue_caches") {
						reclaimed = true
						if tc.failure && (!strings.Contains(line, "status=warn") || !strings.Contains(line, "permission denied")) {
							t.Fatalf("missing cleanup failure: %s", line)
						}
						if !tc.failure && !strings.Contains(line, fmt.Sprintf("reclaimed_bytes=%d", 2*unit)) {
							t.Fatalf("missing reclaimed byte count: %s", line)
						}
					}
				case <-ctx.Done():
					t.Fatalf("missing queue or reclaim log; queue=%t reclaim=%t", queued, reclaimed)
				}
			}
			if tc.failure {
				select {
				case err := <-done:
					t.Fatalf("task left the disk queue after cleanup failed: %v", err)
				case <-time.After(50 * time.Millisecond):
				}
				// Space freed externally must admit the same waiting task.
				free.Add(2 * unit)
				controller.RecheckQueue()
			}
			if err := <-done; err != nil {
				t.Fatalf("admission = %v, cleanup failure = %t", err, tc.failure)
			}
			for _, record := range []localruntime.IssueClaimRecord{terminal, active, retained, crossLayout} {
				for _, file := range files {
					path := filepath.Join(root, filepath.Base(record.WorkspaceDir), file)
					body, err := os.ReadFile(path)
					if !tc.failure && record.ID == terminal.ID && (file == npm || file == goBuild) {
						if !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("terminal cache remains at %s: %v", file, err)
						}
					} else if err != nil || string(body) != file {
						t.Fatalf("claim %s lost %s: %v", record.ID, file, err)
					}
				}
			}
			if body, err := os.ReadFile(sentinel); err != nil || string(body) != "outside" {
				t.Fatalf("cleanup touched nested symlink target: %v", err)
			}
			if after, err := store.Load(terminal.ID); err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("pressure reclaim changed the persisted claim: %v", err)
			}
			if tc.inherited {
				if previous, err := store.Load(workspaceOwnerID); err != nil || previous.Outcome != "stopped" {
					t.Fatalf("lost stopped attempt receipt: %v", err)
				}
			}
		})
	}
}

func TestIssueCacheReclaimProtectsSupersededAttemptsWithRecoveryEvidence(t *testing.T) {
	for _, guard := range []string{
		"draft verification", "uncertain process", "review writeback", "unsettled repair", "workflow recovery", "newer attempt",
		"uncertain process after mount move", "existing saved path", "alternate runtime path",
	} {
		t.Run(guard, func(t *testing.T) {
			t.Parallel()
			store, previous := lifecycleRecord(t)
			base := filepath.Dir(store.Root)
			previous.State, previous.Outcome, previous.LabelAdded = "blocked", "error", false
			previous.WorkspaceDir = filepath.Join(base, "issue-workspaces", previous.ID)
			retry := mergedIssueWithIncompleteEvidence(inheritedIssueRetry(previous, "b"), time.Now())
			switch guard {
			case "draft verification":
				previous.PRVerification = "pending draft verification"
			case "uncertain process":
				previous.ProcessUncertain = true
			case "uncertain process after mount move":
				previous.ProcessUncertain = true
				retry.WorkspaceDir = filepath.Join(t.TempDir(), "issue-workspaces", previous.ID)
			case "existing saved path":
				retry.WorkspaceDir = filepath.Join(t.TempDir(), "issue-workspaces", previous.ID)
				if err := os.MkdirAll(retry.WorkspaceDir, 0700); err != nil {
					t.Fatal(err)
				}
			case "alternate runtime path":
				alternate := filepath.Join(base, "issue-queue")
				if err := os.MkdirAll(alternate, 0700); err != nil {
					t.Fatal(err)
				}
				retry.WorkspaceDir = filepath.Join(alternate, "issue-workspaces", previous.ID)
			case "review writeback":
				if err := workflow.SaveReviewOutcome(base, previous.RequestID, workflow.Outcome{Status: workflow.OutcomeReviewPending}); err != nil {
					t.Fatal(err)
				}
			case "unsettled repair":
				repairs := &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")}
				repair := localruntime.IssueRepairRecord{ID: strings.Repeat("c", 32), SourceClaimID: previous.ID, State: "pending"}
				if err := repairs.Save(repair); err != nil {
					t.Fatal(err)
				}
			case "workflow recovery":
				state := fmt.Sprintf(`{"version":2,"observations":{},"baselines":{},"runs":[{"requestId":%q}]}`, previous.RequestID)
				if err := os.WriteFile(filepath.Join(base, "workflow-state.json"), []byte(state), 0600); err != nil {
					t.Fatal(err)
				}
			case "newer attempt":
				newer := inheritedIssueRetry(previous, "c")
				newer.Run.GitHubIssue.Claim.Attempt++
				newer.WorkspaceDir = ""
				if err := store.Save(newer); err != nil {
					t.Fatal(err)
				}
			}
			for _, record := range []localruntime.IssueClaimRecord{previous, retry} {
				if err := store.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			cache := filepath.Join(previous.WorkspaceDir, workspace.AgentIODirName, "cache", "go-build")
			if err := os.MkdirAll(cache, 0700); err != nil {
				t.Fatal(err)
			}
			cleanup := issueCacheReclaimer{
				claims:    store,
				diskSpace: func(string) (string, uint64, uint64, error) { return "disk", 1, 4, nil },
				remove:    (*os.Root).RemoveAll,
				logf:      t.Logf,
			}
			free, err := cleanup.reclaimCaches(t.Context(), base, "disk", 1, 2)
			if strings.HasPrefix(guard, "uncertain process") {
				if err == nil || !strings.Contains(err.Error(), "termination requires explicit confirmation") {
					t.Fatalf("missing process diagnostic: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(cache); free != 1 || err != nil {
				t.Fatalf("protected cache changed: free=%d stat=%v", free, err)
			}
		})
	}
}
