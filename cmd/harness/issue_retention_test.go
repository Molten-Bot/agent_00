package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

func mergedIssueWithIncompleteEvidence(record localruntime.IssueClaimRecord, mergedAt time.Time) localruntime.IssueClaimRecord {
	record.State, record.Outcome = localruntime.IssueStateMergedUnverified, "completed"
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.PRAlreadyMerged, record.PRMergedAt = true, mergedAt.UTC()
	record.LabelAdded = false
	record.VerifiedAt = time.Time{}
	record.PRVerification = "check draft evidence"
	record.RunError = "draft verification failed"
	record.ReviewRequired = true
	record.ReviewDetail = "Review findings remain in history"
	return record
}

func inheritedIssueRetry(previous localruntime.IssueClaimRecord, id string) localruntime.IssueClaimRecord {
	retry := previous
	retry.ID = strings.Repeat(id, 32)
	retry.RequestID = "issue-" + retry.ID
	issue, claim := *previous.Run.GitHubIssue, *previous.Run.GitHubIssue.Claim
	claim.ID = retry.ID
	claim.Attempt++
	issue.Claim = &claim
	retry.Run.GitHubIssue = &issue
	return retry
}

func TestIssueRetentionPrunesMergedWorkspaceWithIncompleteEvidence(t *testing.T) {
	t.Parallel()
	store, record := lifecycleRecord(t)
	base := filepath.Dir(store.Root)
	repairs := &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")}
	now := time.Now()
	record = mergedIssueWithIncompleteEvidence(record, now.Add(-2*issueEvidenceRetention))
	record.WorkspaceDir = filepath.Join(base, "issue-workspaces", record.ID)
	record.ReviewHead = initIssueRetentionCheckout(t, record.WorkspaceDir)
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(base, "logs", ".log")
	logDir, _ := taskLogDir(logRoot, record.RequestID)
	checkout := filepath.Join(record.WorkspaceDir, "repo")
	evidence := []string{
		filepath.Join(logDir, logFileName), filepath.Join(logDir, taskTimingLogFileName),
		filepath.Join(record.WorkspaceDir, "review-pass.pending.json"),
		filepath.Join(record.WorkspaceDir, "review-repair.json"),
	}
	for _, path := range evidence {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("saved"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := workflow.SaveReviewOutcome(base, record.RequestID, workflow.Outcome{Status: workflow.OutcomeReviewPending}); err != nil {
		t.Fatal(err)
	}
	if _, err := retainIssueEvidence(t.Context(), store, repairs, logRoot, nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(checkout); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout remains after confirmed merge: %v", err)
	}
	for _, path := range evidence {
		if body, err := os.ReadFile(path); err != nil || string(body) != "saved" {
			t.Errorf("lost audit evidence at %s: %v", path, err)
		}
	}
	if outcome, err := workflow.LoadReviewOutcome(base, record.RequestID); err != nil || outcome.Status != workflow.OutcomeReviewPending {
		t.Errorf("lost archived review outcome: %v", err)
	}
	if after, err := store.Load(record.ID); err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("retention changed the persisted claim: %v", err)
	}
}

func TestIssueRetentionPrunesWorkspaceInheritedByMergedRetry(t *testing.T) {
	for _, tc := range []struct {
		name           string
		protectAttempt func(*localruntime.IssueClaimRecord)
	}{
		{name: "superseded attempt"},
		{name: "pending verification", protectAttempt: func(record *localruntime.IssueClaimRecord) {
			record.PRVerification = "pending draft verification"
		}},
		{name: "worker termination uncertain", protectAttempt: func(record *localruntime.IssueClaimRecord) {
			record.ProcessUncertain = true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store, previous := lifecycleRecord(t)
			base := filepath.Dir(store.Root)
			repairs := &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")}
			logRoot := filepath.Join(base, "logs", ".log")
			now := time.Now()
			previous.State, previous.Outcome, previous.LabelAdded = "blocked", "error", false
			previous.WorkspaceDir = filepath.Join(base, "issue-workspaces", previous.ID)
			retry := mergedIssueWithIncompleteEvidence(inheritedIssueRetry(previous, "b"), now.Add(-2*issueEvidenceRetention))
			if tc.protectAttempt != nil {
				tc.protectAttempt(&previous)
			}
			logDir, _ := taskLogDir(logRoot, previous.RequestID)
			retry.ReviewHead = initIssueRetentionCheckout(t, previous.WorkspaceDir)
			checkout := filepath.Join(previous.WorkspaceDir, "repo")
			timing := filepath.Join(logDir, taskTimingLogFileName)
			if err := os.MkdirAll(filepath.Dir(timing), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(timing, []byte("saved"), 0600); err != nil {
				t.Fatal(err)
			}
			for _, record := range []localruntime.IssueClaimRecord{previous, retry} {
				if err := store.Save(record); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := retainIssueEvidence(t.Context(), store, repairs, logRoot, nil, now); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(checkout); tc.protectAttempt == nil && !errors.Is(err, os.ErrNotExist) ||
				tc.protectAttempt != nil && err != nil {
				t.Errorf("checkout stat = %v, want protected=%t", err, tc.protectAttempt != nil)
			}
			if body, err := os.ReadFile(timing); err != nil || string(body) != "saved" {
				t.Errorf("lost prior attempt timing: %v", err)
			}
		})
	}
}

func TestIssueRetentionPreservesInheritedAuditAfterMountMove(t *testing.T) {
	t.Parallel()
	store, owner := lifecycleRecord(t)
	base := filepath.Dir(store.Root)
	repairs := &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")}
	now := time.Now()
	owner.State, owner.Outcome, owner.LabelAdded = "fulfilled", "completed", false
	owner.VerifiedAt = now.Add(-2 * issueEvidenceRetention)
	owner.WorkspaceDir = filepath.Join(base, "issue-workspaces", owner.ID)
	retry := mergedIssueWithIncompleteEvidence(inheritedIssueRetry(owner, "b"), now)
	retry.Run.GitHubIssue.Number++ // Independent recovery chain sharing the directory.
	retry.WorkspaceDir = filepath.Join(t.TempDir(), "issue-workspaces", owner.ID)
	retry.ReviewHead = initIssueRetentionCheckout(t, owner.WorkspaceDir)
	for _, record := range []localruntime.IssueClaimRecord{owner, retry} {
		if err := store.Save(record); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := filepath.Join(owner.WorkspaceDir, "review-repair.json")
	checkout := filepath.Join(owner.WorkspaceDir, "repo")
	if err := os.WriteFile(checkpoint, []byte("evidence"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := retainIssueEvidence(t.Context(), store, repairs, "", nil, now); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(checkout); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("checkout remains after pruning: %v", err)
	}
	if body, err := os.ReadFile(checkpoint); err != nil || string(body) != "evidence" {
		t.Errorf("lost inherited audit checkpoint: %v", err)
	}
}

func TestIssueRetentionBothLayouts(t *testing.T) {
	t.Parallel()
	store, template := lifecycleRecord(t)
	repairs := &localruntime.IssueRepairStore{Root: t.TempDir()}
	base := filepath.Dir(store.Root)
	queue := filepath.Join(base, "issue-queue")
	legacy := &localruntime.IssueClaimStore{Root: filepath.Join(queue, "issue-claims")}
	roots := []string{filepath.Join(base, "issue-workspaces"), filepath.Join(queue, "issue-workspaces")}
	logRoot := filepath.Join(base, "logs", ".log")
	now := time.Now()

	write := func(path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("evidence"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path string, present bool) {
		t.Helper()
		_, err := os.Stat(path)
		if (present && err != nil) || (!present && !errors.Is(err, os.ErrNotExist)) {
			t.Errorf("stat %s = %v, want present=%t", path, err, present)
		}
	}
	claim := func(ch string, number int, state, outcome, control string) localruntime.IssueClaimRecord {
		r := template
		r.ID = strings.Repeat(ch, 32)
		r.RequestID = "issue-" + r.ID
		r.State, r.Outcome, r.Control = state, outcome, control
		issue, metadata := *r.Run.GitHubIssue, *r.Run.GitHubIssue.Claim
		metadata.ID, issue.Number = r.ID, number
		issue.Claim, r.Run.GitHubIssue = &metadata, &issue
		r.LabelAdded = false
		r.VerifiedAt = now
		return r
	}
	cache := func(root, id string) string {
		return filepath.Join(root, id, "generated", "cache")
	}

	merged := mergedIssueWithIncompleteEvidence(claim("a", 1, "fulfilled", "completed", ""), now)
	merged.State, merged.PRVerification, merged.VerifiedAt = localruntime.IssueStateMerged, "", now
	failed := claim("b", 2, "blocked", "error", "")
	stopped := claim("c", 3, "blocked", "stopped", "stopped")
	retrying := claim("d", 4, "retry_wait", "error", "")
	review := claim("e", 5, "fulfilled", "completed", "")
	verifying := claim("f", 6, "fulfilled", "completed", "")
	verifying.PRVerification = "pending verifier"
	stoppedSuccessor := claim("1", 3, "fulfilled", "completed", "")
	stoppedSuccessor.Run.GitHubIssue.Claim.Attempt++
	active := claim("2", 7, "running", "", "")
	active.WorkspaceDir = filepath.Join(roots[0], merged.ID)
	unresolvedStop := claim("3", 8, "blocked", "stopped", "stopped")
	unknown := strings.Repeat("9", 32)
	for _, r := range []localruntime.IssueClaimRecord{merged, failed, stopped, stoppedSuccessor, review, verifying} {
		if err := store.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range []localruntime.IssueClaimRecord{retrying, active, unresolvedStop} {
		if err := legacy.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	for _, root := range roots {
		write(filepath.Join(root, merged.ID, "review-repair.json"))
		for _, id := range []string{merged.ID, failed.ID, stopped.ID, retrying.ID, review.ID, verifying.ID, active.ID, unresolvedStop.ID, unknown} {
			write(cache(root, id))
		}
	}
	if err := workflow.SaveReviewOutcome(base, review.RequestID, workflow.Outcome{Status: workflow.OutcomeReviewPending}); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(roots[1], stopped.ID, "review-pass.receipt.json")
	write(receipt)
	logDir, _ := taskLogDir(filepath.Join(queue, "logs", ".log"), stopped.RequestID)
	log := filepath.Join(logDir, legacyTaskLogFileName)
	write(log)
	archive := workflow.ReviewOutcomePath(base, stopped.RequestID)
	if err := workflow.SaveReviewOutcome(base, stopped.RequestID, workflow.Outcome{Status: "failed"}); err != nil {
		t.Fatal(err)
	}

	sweep := func(at time.Time) issueRetentionStats {
		t.Helper()
		stats, err := retainIssueEvidence(t.Context(), store, repairs, logRoot, nil, at)
		if err != nil {
			t.Fatal(err)
		}
		return stats
	}
	if stats := sweep(now); stats.reclaimedBytes == 0 || stats.protected != 16 {
		t.Errorf("unexpected cleanup summary %+v", stats)
	}
	for _, root := range roots {
		check(cache(root, stopped.ID), false)
		for _, id := range []string{merged.ID, failed.ID, retrying.ID, review.ID, verifying.ID, active.ID, unresolvedStop.ID, unknown} {
			check(cache(root, id), true)
		}
	}
	check(receipt, true)
	check(log, true)
	check(archive, true)
	sweep(now.Add(issueEvidenceRetention))
	for _, root := range roots {
		check(filepath.Join(root, merged.ID, "review-repair.json"), true)
	}
	check(receipt, false)
	check(log, false)
	check(archive, false)
	if r, err := store.Load(stopped.ID); err != nil || r.Outcome != "stopped" {
		t.Fatalf("stopped audit record changed: outcome=%q err=%v", r.Outcome, err)
	}
	if stats := sweep(now.Add(issueEvidenceRetention)); stats.reclaimedBytes != 0 {
		t.Errorf("repeat cleanup reclaimed bytes %+v", stats)
	}
}

func TestIssueRetentionReclaimsCachesWithoutDiscardingLocalWork(t *testing.T) {
	for _, kind := range []string{"unstaged", "staged", "untracked", "ignored", "skip_worktree", "unpublished_head", "unpublished_branch", "unknown_published_head"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			store, record := lifecycleRecord(t)
			base := filepath.Dir(store.Root)
			now := time.Now()
			record = mergedIssueWithIncompleteEvidence(record, now)
			record.State, record.PRVerification, record.VerifiedAt = localruntime.IssueStateMerged, "", now
			record.WorkspaceDir = filepath.Join(base, "issue-workspaces", record.ID)
			record.ReviewHead = initIssueRetentionCheckout(t, record.WorkspaceDir)
			repo := filepath.Join(record.WorkspaceDir, "repo")
			changed := filepath.Join(repo, "fixture.txt")
			switch kind {
			case "untracked", "ignored":
				changed = filepath.Join(repo, "unpublished.txt")
				if kind == "ignored" {
					if err := os.WriteFile(filepath.Join(repo, ".git", "info", "exclude"), []byte("unpublished.txt\n"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			case "skip_worktree":
				issueRetentionGit(t, repo, "update-index", "--skip-worktree", "fixture.txt")
			case "unpublished_branch":
				issueRetentionGit(t, repo, "checkout", "-b", "unpublished")
			case "unknown_published_head":
				record.ReviewHead = ""
				record.ReviewRequired = false
			}
			if kind != "unknown_published_head" {
				if err := os.WriteFile(changed, []byte("unpublished\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			switch kind {
			case "staged":
				issueRetentionGit(t, repo, "add", "fixture.txt")
			case "unpublished_head", "unpublished_branch":
				issueRetentionGit(t, repo, "commit", "-am", "unpublished")
				if kind == "unpublished_branch" {
					issueRetentionGit(t, repo, "checkout", "main")
				}
			}

			cache := filepath.Join(record.WorkspaceDir, workspace.AgentIODirName, "cache", "go-build", "object")
			if err := os.MkdirAll(filepath.Dir(cache), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cache, []byte("rebuildable"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := store.Save(record); err != nil {
				t.Fatal(err)
			}
			repairs := &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")}
			for _, at := range []time.Time{now, now.Add(2 * issueEvidenceRetention)} {
				if _, err := retainIssueEvidence(t.Context(), store, repairs, "", nil, at); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(cache); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("generated cache still present: %v", err)
				}
				want := "unpublished\n"
				if kind == "unknown_published_head" || kind == "unpublished_branch" {
					want = "published\n"
				}
				if body, err := os.ReadFile(changed); err != nil || string(body) != want {
					t.Fatalf("checkout content = %q, %v, want %q", body, err, want)
				}
				if kind == "unpublished_branch" && issueRetentionGit(t, repo, "show", "unpublished:fixture.txt") != "unpublished" {
					t.Fatal("lost the unpublished branch")
				}
				if kind == "staged" && issueRetentionGit(t, repo, "show", ":fixture.txt") != "unpublished" {
					t.Fatal("lost the staged change")
				}
			}
		})
	}
}

func initIssueRetentionCheckout(t *testing.T, workspaceDir string) string {
	t.Helper()
	repo := filepath.Join(workspaceDir, "repo")
	if err := os.MkdirAll(repo, 0700); err != nil {
		t.Fatal(err)
	}
	issueRetentionGit(t, repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "fixture.txt"), []byte("published\n"), 0600); err != nil {
		t.Fatal(err)
	}
	issueRetentionGit(t, repo, "add", "fixture.txt")
	issueRetentionGit(t, repo, "commit", "-m", "published")
	return issueRetentionGit(t, repo, "rev-parse", "HEAD")
}

func issueRetentionGit(t *testing.T, repo string, args ...string) string {
	t.Helper()
	result, err := (execx.OSRunner{}).Run(t.Context(), execx.Command{
		Name: "git", Dir: repo,
		Args: append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false"}, args...),
	})
	if err != nil {
		t.Fatalf("git %v: %v (%s)", args, err, result.Stderr)
	}
	return strings.TrimSpace(result.Stdout)
}

func TestIssueRetentionRetriesUnsafeRoot(t *testing.T) {
	t.Parallel()
	store, record := lifecycleRecord(t)
	repairs := &localruntime.IssueRepairStore{Root: t.TempDir()}
	base := filepath.Dir(store.Root)
	workspaceRoot := filepath.Join(base, "issue-workspaces")
	external := t.TempDir()
	cache := filepath.Join(external, record.ID, "cache")
	if err := os.MkdirAll(cache, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, workspaceRoot); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	record.State, record.Outcome, record.LabelAdded = "fulfilled", "completed", false
	record.VerifiedAt = time.Now()
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	sweep := func() error {
		_, err := retainIssueEvidence(t.Context(), store, repairs, "", nil, time.Now())
		return err
	}
	if err := sweep(); err == nil {
		t.Fatal("expected cleanup error for symlink workspace root")
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(workspaceRoot); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(external, workspaceRoot); err != nil {
		t.Fatal(err)
	}
	if err := sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspaceRoot, record.ID)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cleanup retry left workspace: %v", err)
	}
	if r, err := store.Load(record.ID); err != nil || !r.Fulfilled() {
		t.Fatalf("maintenance changed delivery result: state=%q err=%v", r.State, err)
	}
}
