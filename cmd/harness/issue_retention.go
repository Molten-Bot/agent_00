package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

const issueEvidenceRetention = 30 * 24 * time.Hour

var issueWorkspaceName = regexp.MustCompile(`^[a-f0-9]{32}$`)

type issueRetentionStats struct {
	reclaimedBytes uint64
	protected      int
}

type issueArtifactClaim struct {
	store          *localruntime.IssueClaimStore
	key            string
	expires        time.Time
	pruneWorkspace bool // Allow reclaiming workspace data while keeping audit files.
	publishedHead  string
	mergeRequestID string
	mergePRURL     string
}

// A store with no unlock function means the other runtime is active.
func tryLockOtherIssueRuntime(base string) (*localruntime.IssueClaimStore, func() error, error) {
	other := filepath.Join(base, "issue-queue")
	if filepath.Base(base) == "issue-queue" {
		other = filepath.Dir(base)
	}
	info, err := os.Lstat(other)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.IsDir() {
		return nil, nil, fmt.Errorf("issue queue path %s is not a directory", other)
	}
	store := &localruntime.IssueClaimStore{Root: filepath.Join(other, "issue-claims")}
	journal, err := openIssueArtifactRoot(store.Root)
	if err != nil {
		return nil, nil, err
	}
	if journal != nil {
		journal.Close()
	}
	// A daemon starting in the other layout takes this lock before reading claims.
	lock, err := store.TryControlLock("instance")
	if err != nil {
		return nil, nil, err
	}
	if lock == nil {
		return store, nil, nil
	}
	return store, lock.Close, nil
}

// Run under the daemon's instance lock and issue admission mutex. The older
// queue layout may have its own daemon and journal, so lock it and read both
// journals before acting on workspace IDs shared by the two layouts.
func retainIssueEvidence(ctx context.Context, claims *localruntime.IssueClaimStore, repairs *localruntime.IssueRepairStore, logRoot string, engine *workflow.Engine, now time.Time) (issueRetentionStats, error) {
	var stats issueRetentionStats
	base, err := filepath.Abs(filepath.Dir(claims.Root))
	if err != nil {
		return stats, err
	}
	legacyClaims, unlock, err := tryLockOtherIssueRuntime(base)
	if err != nil {
		return stats, err
	}
	var legacy string
	bases := []string{base}
	stores := []*localruntime.IssueClaimStore{claims}
	repairStores := []*localruntime.IssueRepairStore{repairs}
	engines := []*workflow.Engine{engine}
	if legacyClaims != nil {
		legacy = filepath.Dir(legacyClaims.Root)
		if unlock == nil {
			return stats, fmt.Errorf("issue runtime at %s is in use", legacy)
		}
		defer unlock()
		bases = append(bases, legacy)
		stores = append(stores, legacyClaims)
		repairStores = append(repairStores, &localruntime.IssueRepairStore{Root: filepath.Join(legacy, "issue-repairs")})
		engines = append(engines, &workflow.Engine{StatePath: filepath.Join(legacy, "workflow-state.json")})
	}

	workspaceClaims := map[string][]issueArtifactClaim{}
	logClaims := map[string][]issueArtifactClaim{}
	reviewClaims := map[string][]issueArtifactClaim{}
	protection, err := loadIssueArtifactProtection(repairStores, engines)
	if err != nil {
		return stats, err
	}
	for _, store := range stores {
		records, err := store.List()
		if err != nil {
			return stats, err
		}
		latest := map[string]localruntime.IssueClaimRecord{}
		protectedIssues := map[string]bool{}
		for _, record := range records {
			key := localruntime.IssueExecutionKey(record.Run.GitHubIssue)
			if newerIssueArtifactClaim(record, latest[key]) {
				latest[key] = record
			}
			if protection.protects(record) {
				protectedIssues[key] = true
			}
		}
		for _, record := range records {
			key := localruntime.IssueExecutionKey(record.Run.GitHubIssue)
			last := latest[key]
			ref := issueArtifactClaim{store: store, key: key}
			canExpire := !last.VerifiedAt.IsZero() && last.Fulfilled() &&
				last.Outcome != workflow.OutcomeReviewPending && (!last.ReviewRequired || last.ReviewHead != "")
			superseded := supersededIssueOutcome(record, last)
			// A verified retry settles pending review for the same PR and
			// inherited workspace, even if the earlier outcome still says pending.
			reviewSuperseded := canExpire && last.PRMerged() && record.Outcome == workflow.OutcomeReviewPending &&
				record.Run.GitHubIssue.Claim.Attempt < last.Run.GitHubIssue.Claim.Attempt &&
				record.PRURL != "" && strings.EqualFold(record.PRURL, last.PRURL) &&
				record.WorkspaceDir != "" && filepath.Clean(record.WorkspaceDir) == filepath.Clean(last.WorkspaceDir)
			mergedRetry := last.PRMerged() && last.ExecutionAgentAttempts == nil && superseded
			pruneSuperseded := false
			if !protectedIssues[key] && issueArtifactLifecycleClear(record, last) &&
				((canExpire && (record.Fulfilled() || superseded || reviewSuperseded)) || mergedRetry) {
				stopped, err := localruntime.IssueProcessesStopped(record)
				if err == nil && stopped {
					pending, err := issueReviewRetained(bases, record, last.ID == record.ID)
					if err != nil {
						return stats, err
					}
					if (!pending || reviewSuperseded) && canExpire {
						ref.expires = last.VerifiedAt.Add(issueEvidenceRetention)
					} else if !pending && mergedRetry {
						stopped, err := localruntime.IssueProcessesStopped(last)
						pruneSuperseded = err == nil && stopped
					}
				}
			}
			workspaceRef := ref
			workspaceRef.pruneWorkspace = pruneSuperseded
			if !ref.expires.IsZero() && record.PRMerged() && record.Fulfilled() &&
				!record.VerifiedAt.IsZero() && record.PRURL != "" {
				workspaceRef.mergeRequestID = record.RequestID
				workspaceRef.mergePRURL = record.PRURL
			}
			if last.PRURL != "" {
				workspaceRef.publishedHead = last.ReviewHead
			}
			// A merge ends recovery even when the draft or review is still
			// incomplete. Keep the audit files and prune the stopped workspace.
			if ref.expires.IsZero() && record.PRMerged() && record.ExecutionAgentAttempts == nil {
				stopped, err := localruntime.IssueProcessesStopped(record)
				workspaceRef.pruneWorkspace = err == nil && stopped
			}
			workspaceClaims[record.ID] = append(workspaceClaims[record.ID], workspaceRef)
			// Retries can reference an earlier ID. Match names in both roots,
			// including records written with a different absolute mount path.
			dir, _ := filepath.Abs(record.WorkspaceDir)
			name, parent := filepath.Base(dir), filepath.Dir(dir)
			if name != record.ID && filepath.Base(parent) == "issue-workspaces" && issueWorkspaceName.MatchString(name) {
				knownRoot := slices.Contains(bases, filepath.Dir(parent))
				switch {
				case workspaceRef.expires.IsZero() && (!workspaceRef.pruneWorkspace || !knownRoot):
					// Recovery and audit protection follow the ID after a mount move.
					workspaceClaims[name] = append(workspaceClaims[name], workspaceRef)
				case knownRoot:
					workspaceClaims[dir] = append(workspaceClaims[dir], workspaceRef)
				}
			}
			if path, ok := taskLogDir(".", record.RequestID); ok && path != fallbackLogSubdir {
				logClaims[path] = append(logClaims[path], ref)
			}
			if record.RequestID != "" {
				name := filepath.Base(workflow.ReviewOutcomePath(".", record.RequestID))
				reviewClaims[name] = append(reviewClaims[name], ref)
				history := filepath.Base(workflow.ReviewHistoryPath(".", record.RequestID))
				reviewClaims[history] = append(reviewClaims[history], ref)
			}
		}
	}

	var problems []error
	for _, root := range bases {
		if ctx.Err() != nil {
			break
		}
		problems = append(problems,
			retainIssueWorkspaces(ctx, root, workspaceClaims, now, &stats),
			expireIssueArtifacts(ctx, filepath.Join(root, "review-receipts"), reviewClaims, now, &stats, nil))
	}
	if logRoot != "" {
		problems = append(problems, expireIssueArtifacts(ctx, logRoot, logClaims, now, &stats, []string{logFileName, legacyTaskLogFileName, taskTimingLogFileName}))
	}
	if len(bases) > 1 {
		dir, err := openIssueArtifactRoot(filepath.Join(legacy, "logs"))
		if err != nil {
			problems = append(problems, err)
		} else if dir != nil {
			dir.Close()
			problems = append(problems, expireIssueArtifacts(ctx, filepath.Join(legacy, "logs", ".log"), logClaims, now, &stats, []string{logFileName, legacyTaskLogFileName, taskTimingLogFileName}))
		}
	}
	return stats, errors.Join(problems...)
}

type issueArtifactProtection struct {
	protectedRuns  map[string]bool
	settledRepairs map[string]bool
	repairSources  map[string]bool
}

func (p issueArtifactProtection) protects(record localruntime.IssueClaimRecord) bool {
	policy := record.Run.Workflow
	return (record.RepairRequestID != "" && !p.settledRepairs[record.RepairRequestID]) ||
		p.repairSources[record.ID] || p.protectedRuns[record.RequestID] ||
		(policy != nil && p.protectedRuns[policy.EventID])
}

func loadIssueArtifactProtection(repairStores []*localruntime.IssueRepairStore, engines []*workflow.Engine) (issueArtifactProtection, error) {
	protectedRuns := map[string]bool{}
	for _, engine := range engines {
		if engine == nil {
			continue
		}
		runs, err := engine.Runs()
		if err != nil {
			return issueArtifactProtection{}, fmt.Errorf("read workflow recovery state: %w", err)
		}
		for _, run := range runs {
			protectedRuns[run.ID] = true
			if run.RequestID != "" {
				protectedRuns[run.RequestID] = true
			}
		}
	}
	settledRepairs := map[string]bool{}
	repairSources := map[string]bool{}
	for _, store := range repairStores {
		repairs, err := store.List()
		if err != nil {
			return issueArtifactProtection{}, err
		}
		for _, repair := range repairs {
			settled := repair.State == "completed" || isSkippedRolloutRepair(repair) ||
				(repair.State == "blocked" && repair.Error == issueRepairSourceFulfilledReason)
			if previous, exists := settledRepairs[repair.RequestID]; exists {
				settled = settled && previous
			}
			settledRepairs[repair.RequestID] = settled
			if !settled {
				repairSources[repair.SourceClaimID] = true
			}
		}
	}
	return issueArtifactProtection{protectedRuns: protectedRuns, settledRepairs: settledRepairs, repairSources: repairSources}, nil
}

func newerIssueArtifactClaim(record, old localruntime.IssueClaimRecord) bool {
	attempt := record.Run.GitHubIssue.Claim.Attempt
	return old.ID == "" || attempt > old.Run.GitHubIssue.Claim.Attempt ||
		(attempt == old.Run.GitHubIssue.Claim.Attempt && record.UpdatedAt.After(old.UpdatedAt))
}

func issueArtifactLifecycleClear(record, last localruntime.IssueClaimRecord) bool {
	// A confirmed merge settles a task even if an operator had stopped it.
	return (last.Control == "" || last.PRMerged()) && !last.UnlockPending && !last.LabelAdded &&
		record.PRVerification == "" && !record.UnlockPending && !record.LabelAdded && record.ExecutionAgentAttempts == nil
}

func issueReviewRetained(bases []string, record localruntime.IssueClaimRecord, latest bool) (bool, error) {
	if record.RequestID == "" {
		return false, nil
	}
	policy := record.Run.Workflow
	for _, root := range bases {
		outcome, err := workflow.LoadReviewOutcome(root, record.RequestID)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, fmt.Errorf("read review outcome for %s: %w", record.ID, err)
		}
		// The workflow journal tracks outstanding writeback. Its older task
		// receipt can still say writeback is pending after the engine finished.
		if (policy == nil || policy.IsDefaultExecution()) &&
			(outcome.Status == workflow.OutcomeReviewPending || outcome.PendingReviewGate != nil) {
			return true, nil
		}
		if latest && outcome.ReviewRequired && (outcome.ReviewReceipt == nil || !outcome.ReviewReceipt.Clean()) {
			return true, nil
		}
	}
	return false, nil
}

func supersededIssueOutcome(record, last localruntime.IssueClaimRecord) bool {
	if record.Run.GitHubIssue.Claim.Attempt >= last.Run.GitHubIssue.Claim.Attempt || record.PRMerged() {
		return false
	}
	switch record.Outcome {
	case "completed", "error", "interrupted", "no_changes", "stopped":
		return true
	default:
		return false
	}
}

// Hold each referring issue's worker lock through deletion. The admission
// mutex prevents a retry from adding or reusing a reference during the sweep.
func withTerminalIssueArtifacts(refs []issueArtifactClaim, clean func(time.Time) error) (bool, error) {
	if len(refs) == 0 {
		return false, nil
	}
	var expires time.Time
	keepAudit := false
	for _, ref := range refs {
		if ref.expires.IsZero() {
			if !ref.pruneWorkspace {
				return false, nil
			}
			keepAudit = true
		}
		if ref.expires.After(expires) {
			expires = ref.expires
		}
	}
	locked := map[*localruntime.IssueClaimStore]map[string]bool{}
	for _, ref := range refs {
		if locked[ref.store] == nil {
			locked[ref.store] = map[string]bool{}
		}
		if locked[ref.store][ref.key] {
			continue
		}
		lock, err := ref.store.TryControlLock(ref.key)
		if err != nil || lock == nil {
			return false, err
		}
		defer lock.Close()
		locked[ref.store][ref.key] = true
	}
	if keepAudit {
		expires = time.Time{}
	}
	return true, clean(expires)
}

func retainIssueWorkspaces(ctx context.Context, base string, claims map[string][]issueArtifactClaim, now time.Time, stats *issueRetentionStats) error {
	root, err := openIssueArtifactRoot(filepath.Join(base, "issue-workspaces"))
	if err != nil || root == nil {
		return err
	}
	defer root.Close()
	entries, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return err
	}
	var problems []error
	for _, entry := range entries {
		if ctx.Err() != nil {
			break
		}
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		path := filepath.Join(root.Name(), name)
		refs := append(append([]issueArtifactClaim(nil), claims[name]...), claims[path]...)
		cleaned, err := withTerminalIssueArtifacts(refs, func(expires time.Time) error {
			if err := workspace.CheckNoMountsWithin(path); err != nil {
				return err
			}
			if !issueCheckoutReproducible(ctx, root, name, refs) {
				stats.protected++
				return pruneIssueCaches(ctx, root, name, stats)
			}
			if !expires.IsZero() && !now.Before(expires) {
				return reclaimIssueArtifact(root, name, stats)
			}
			// An expiring workspace has no live or recovery-only references.
			// Archive submitted reviews before removing any recovery journals.
			if !expires.IsZero() {
				var merge issueArtifactClaim
				for _, ref := range refs {
					if ref.mergeRequestID != "" && ref.expires.After(merge.expires) {
						merge = ref
					}
				}
				if merge.mergeRequestID != "" {
					if err := archiveIssueWorkspaceReviews(root, name, merge); err != nil {
						return err
					}
					return reclaimIssueArtifact(root, name, stats)
				}
			}
			contents, err := fs.ReadDir(root.FS(), name)
			if err != nil {
				return err
			}
			var problems []error
			keepWorkspace := false
			for _, child := range contents {
				childName := child.Name()
				if !child.IsDir() && strings.HasPrefix(childName, "review-") &&
					(childName == "review-repair.json" || strings.HasSuffix(childName, ".receipt.json") || strings.HasSuffix(childName, ".pending.json")) {
					keepWorkspace = true
					continue
				}
				problems = append(problems, reclaimIssueArtifact(root, filepath.Join(name, childName), stats))
			}
			if err := errors.Join(problems...); err != nil {
				return err
			}
			if !keepWorkspace {
				return reclaimIssueArtifact(root, name, stats)
			}
			return nil
		})
		if err != nil {
			problems = append(problems, fmt.Errorf("clean issue workspace %s: %w", filepath.Join(root.Name(), name), err))
		}
		if !cleaned {
			stats.protected++
		}
	}
	return errors.Join(problems...)
}

func archiveIssueWorkspaceReviews(root *os.Root, name string, merge issueArtifactClaim) error {
	entries, err := fs.ReadDir(root.FS(), name)
	if err != nil {
		return err
	}
	var receipts []githubutil.ReviewReceipt
	for _, entry := range entries {
		key, ok := strings.CutPrefix(entry.Name(), "review-")
		if !ok {
			continue
		}
		key, ok = strings.CutSuffix(key, ".receipt.json")
		if !ok {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("expected a regular review receipt at %s", entry.Name())
		}
		data, err := root.ReadFile(filepath.Join(name, entry.Name()))
		if err != nil {
			return err
		}
		var receipt githubutil.ReviewReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return fmt.Errorf("decode review receipt %s: %w", entry.Name(), err)
		}
		if receipt.ReviewID <= 0 || receipt.Head == "" || receipt.Pass < 1 || receipt.URL == "" || len(receipt.Result) == 0 ||
			receipt.Run != name || receipt.Marker != "<!-- agent00-review "+key+" -->" ||
			!strings.EqualFold(receipt.PRURL, merge.mergePRURL) {
			return fmt.Errorf("invalid submitted review receipt %s", entry.Name())
		}
		receipts = append(receipts, receipt)
	}
	if len(receipts) == 0 {
		return nil
	}
	auditRoot := filepath.Dir(merge.store.Root)
	dir, err := openIssueArtifactRoot(filepath.Dir(workflow.ReviewHistoryPath(auditRoot, merge.mergeRequestID)))
	if err != nil {
		return err
	}
	if dir != nil {
		dir.Close()
	}
	if err := workflow.ArchiveReviewHistory(auditRoot, merge.mergeRequestID, receipts); err != nil {
		return fmt.Errorf("archive submitted reviews: %w", err)
	}
	return nil
}

// A terminal PR settles delivery. A checkout can still hold independent local
// work, so require positive publication evidence before deleting it.
func issueCheckoutReproducible(ctx context.Context, root *os.Root, name string, refs []issueArtifactClaim) bool {
	checkout := filepath.Join(name, "repo")
	info, err := root.Lstat(checkout)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	if err != nil || !info.IsDir() {
		return false
	}
	gitDir, err := root.Lstat(filepath.Join(checkout, ".git"))
	if err != nil || !gitDir.IsDir() {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var env []string
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "GIT_") {
			env = append(env, value)
		}
	}
	env = append(env, "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_SYSTEM="+os.DevNull, "GIT_NO_REPLACE_OBJECTS=1")
	git := func(args ...string) (string, error) {
		res, err := (execx.OSRunner{}).Run(ctx, execx.Command{
			Name: "git", Dir: filepath.Join(root.Name(), checkout), Env: env,
			Args: append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false"}, args...),
		})
		return strings.TrimSpace(res.Stdout), err
	}
	head, err := git("rev-parse", "--verify", "HEAD")
	if err != nil || head == "" {
		return false
	}
	published := false
	for _, ref := range refs {
		published = published || ref.publishedHead == head
	}
	if !published {
		return false
	}
	status, err := git("status", "--porcelain=v1", "--untracked-files=normal", "--ignored=matching", "--ignore-submodules=none")
	if err != nil || status != "" {
		return false
	}
	index, err := git("ls-files", "-v")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(index, "\n") {
		// Git status deliberately ignores skip-worktree and assume-unchanged paths.
		if line != "" && (line[0] == 'S' || (line[0] >= 'a' && line[0] <= 'z')) {
			return false
		}
	}
	localRefs, err := git("for-each-ref", "--no-merged=HEAD", "--format=%(refname)")
	if err != nil {
		return false
	}
	for ref := range strings.SplitSeq(localRefs, "\n") {
		if ref != "" && !strings.HasPrefix(ref, "refs/remotes/") {
			return false
		}
	}
	stash, err := git("for-each-ref", "--format=%(refname)", "refs/stash")
	return err == nil && stash == ""
}

func pruneIssueCaches(ctx context.Context, root *os.Root, name string, stats *issueRetentionStats) error {
	var problems []error
	for _, rel := range issueCachePaths(name) {
		if ctx.Err() != nil {
			break
		}
		if err := checkIssueCachePath(root, rel); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			problems = append(problems, err)
			continue
		}
		problems = append(problems, reclaimIssueArtifact(root, rel, stats))
	}
	return errors.Join(problems...)
}

func expireIssueArtifacts(ctx context.Context, path string, claims map[string][]issueArtifactClaim, now time.Time, stats *issueRetentionStats, files []string) error {
	if ctx.Err() != nil {
		return nil
	}
	root, err := openIssueArtifactRoot(path)
	if err != nil || root == nil {
		return err
	}
	defer root.Close()
	var problems []error
	for name, refs := range claims {
		if ctx.Err() != nil {
			break
		}
		// Request IDs map to directory paths that can share prefixes. Remove
		// only the known task log files, so another request's logs stay intact.
		_, err := withTerminalIssueArtifacts(refs, func(expires time.Time) error {
			if now.Before(expires) {
				return nil
			}
			if len(files) == 0 {
				return reclaimIssueFile(root, name, stats)
			}
			// Reject symlinks in the task-log path even if they stay within
			// the log root. A symlink can redirect into another task's logs.
			for dir := name; dir != "."; dir = filepath.Dir(dir) {
				info, err := root.Lstat(dir)
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
				if !info.IsDir() {
					return fmt.Errorf("issue log path %s is not a directory", dir)
				}
			}
			var problems []error
			for _, file := range files {
				problems = append(problems, reclaimIssueFile(root, filepath.Join(name, file), stats))
			}
			if err := errors.Join(problems...); err != nil {
				return err
			}
			entries, err := fs.ReadDir(root.FS(), filepath.ToSlash(name))
			if err != nil || len(entries) != 0 {
				return err
			}
			return root.Remove(name)
		})
		if err != nil {
			problems = append(problems, fmt.Errorf("expire issue evidence at %s: %w", filepath.Join(path, name), err))
		}
	}
	return errors.Join(problems...)
}

func openIssueArtifactRoot(path string) (*os.Root, error) {
	exists, err := issueArtifactRootExists(path)
	if err != nil || !exists {
		return nil, err
	}
	return os.OpenRoot(path)
}

func issueArtifactRootExists(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("%w: issue artifact path %s is a symlink; use a real directory on persistent disk", workspace.ErrUnsuitableStorage, path)
	}
	if !info.IsDir() {
		return false, fmt.Errorf("%w: issue artifact path %s is not a directory", workspace.ErrUnsuitableStorage, path)
	}
	return true, nil
}

func reclaimIssueFile(root *os.Root, name string, stats *issueRetentionStats) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return fmt.Errorf("expected a file at %s", name)
	}
	return reclaimIssueArtifact(root, name, stats)
}

func reclaimIssueArtifact(root *os.Root, name string, stats *issueRetentionStats) error {
	if _, err := root.Lstat(name); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	path := filepath.Join(root.Name(), name)
	bytes, err := workspace.DiskUsage(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrPermission) {
		return err
	}
	if err := removeWorkspaceArtifact(root, name); err != nil {
		remaining, _ := workspace.DiskUsage(path)
		stats.reclaimedBytes += bytes - min(bytes, remaining)
		return err
	}
	stats.reclaimedBytes += bytes
	return nil
}
