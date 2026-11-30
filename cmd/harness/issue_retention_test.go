package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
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
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	before, err := store.Load(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	logRoot := filepath.Join(base, "logs", ".log")
	logDir, _ := taskLogDir(logRoot, record.RequestID)
	checkout := filepath.Join(record.WorkspaceDir, "repo", "cache")
	evidence := []string{
		filepath.Join(logDir, logFileName), filepath.Join(logDir, taskTimingLogFileName),
		filepath.Join(record.WorkspaceDir, "review-pass.pending.json"),
		filepath.Join(record.WorkspaceDir, "review-repair.json"),
	}
	for _, path := range append([]string{checkout}, evidence...) {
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
			checkout := filepath.Join(previous.WorkspaceDir, "repo", "cache")
			timing := filepath.Join(logDir, taskTimingLogFileName)
			for _, path := range []string{checkout, timing} {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte("saved"), 0600); err != nil {
					t.Fatal(err)
				}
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
	for _, record := range []localruntime.IssueClaimRecord{owner, retry} {
		if err := store.Save(record); err != nil {
			t.Fatal(err)
		}
	}
	checkpoint := filepath.Join(owner.WorkspaceDir, "review-repair.json")
	checkout := filepath.Join(owner.WorkspaceDir, "repo", "tracked.go")
	for _, path := range []string{checkpoint, checkout} {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("evidence"), 0600); err != nil {
			t.Fatal(err)
		}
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
		return filepath.Join(root, id, "repo", "cache")
	}

	merged := mergedIssueWithIncompleteEvidence(claim("a", 1, "fulfilled", "completed", ""), now)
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
