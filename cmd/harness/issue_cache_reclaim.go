package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

type issueCacheReclaimer struct {
	claims    *localruntime.IssueClaimStore
	diskSpace func(string) (string, uint64, uint64, error)
	remove    func(*os.Root, string) error
	logf      func(string, ...any)
}

func (r issueCacheReclaimer) reclaim(ctx context.Context, path, device string, targetFree uint64) {
	pool, before, _, err := r.diskSpace(path)
	if err != nil {
		r.logf("workspace_storage status=warn action=reclaim_issue_caches device=%q err=%q", device, err)
		return
	}
	if pool != device || before >= targetFree {
		return
	}
	free, err := r.reclaimCaches(ctx, path, device, before, targetFree)
	status := "ok"
	detail := ""
	if free < targetFree {
		status = "insufficient"
	}
	if err != nil {
		status = "warn"
		detail = fmt.Sprintf(" err=%q", err)
	}
	r.logf("workspace_storage status=%s action=reclaim_issue_caches device=%q free_bytes=%d reclaimed_bytes=%d target_free_bytes=%d%s",
		status, device, free, free-min(free, before), targetFree, detail)
}

func (r issueCacheReclaimer) reclaimCaches(ctx context.Context, path, device string, free, targetFree uint64) (uint64, error) {
	rootPath, err := filepath.Abs(filepath.Join(filepath.Dir(r.claims.Root), "issue-workspaces"))
	if err != nil {
		return free, err
	}
	info, err := os.Lstat(rootPath)
	if errors.Is(err, os.ErrNotExist) {
		return free, nil
	}
	if err != nil {
		return free, err
	}
	if !info.IsDir() {
		return free, fmt.Errorf("issue workspace root is not a directory")
	}
	pool, _, _, err := r.diskSpace(rootPath)
	if err != nil || pool != device {
		return free, err
	}
	rootPathResolved, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return free, err
	}
	root, err := os.OpenRoot(rootPathResolved)
	if err != nil {
		return free, err
	}
	defer root.Close()
	records, err := r.claims.List()
	if err != nil {
		return free, err
	}
	base := filepath.Dir(rootPath)
	bases := []string{base}
	other, unlock, err := tryLockOtherIssueRuntime(base)
	if err != nil {
		return free, err
	}
	var otherRecords []localruntime.IssueClaimRecord
	if other != nil {
		bases = append(bases, filepath.Dir(other.Root))
		if unlock != nil {
			defer unlock()
		}
		// An active runtime creates workspaces in its own layout. A retry can
		// inherit another layout's workspace only from an existing claim in
		// its journal, so exclude those references even without the lock.
		otherRecords, err = other.List()
		if err != nil {
			return free, err
		}
	}
	slices.SortStableFunc(records, func(a, b localruntime.IssueClaimRecord) int {
		return issueCacheReclaimTime(a).Compare(issueCacheReclaimTime(b))
	})
	var problems []error
	visited := make(map[string]bool)
	for _, record := range records {
		if ctx.Err() != nil || free >= targetFree {
			break
		}
		if !canReclaimIssueCaches(record) {
			continue
		}
		name := issueCacheWorkspaceName(bases, record.WorkspaceDir)
		if name == "" || visited[name] {
			continue
		}
		shared := slices.ContainsFunc(otherRecords, func(other localruntime.IssueClaimRecord) bool {
			return referencesIssueWorkspace(other, name)
		})
		if shared {
			continue // Let the cross-journal retention sweep handle shared data.
		}
		visited[name] = true
		free, err = r.reclaimWorkspace(ctx, root, bases, name, path, device, free, targetFree, record)
		if err != nil {
			problems = append(problems, fmt.Errorf("claim %s: %w", record.ID, err))
		}
	}
	return free, errors.Join(problems...)
}

// A missing workspace under a former mount can be found by its ID in the
// current runtime's root. A path in the alternate layout belongs to that runtime.
func issueCacheWorkspaceName(bases []string, savedDir string) string {
	dir, err := filepath.Abs(savedDir)
	if savedDir == "" || err != nil {
		return ""
	}
	name, parent := filepath.Base(dir), filepath.Dir(dir)
	if filepath.Base(parent) != "issue-workspaces" || !issueWorkspaceName.MatchString(name) {
		return ""
	}
	if filepath.Dir(parent) == bases[0] {
		return name
	}
	if !filepath.IsAbs(savedDir) || slices.Contains(bases[1:], filepath.Dir(parent)) {
		return ""
	}
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return name
	}
	return ""
}

// Match IDs and inherited workspace names across mount paths.
func referencesIssueWorkspace(record localruntime.IssueClaimRecord, name string) bool {
	if record.ID == name {
		return true
	}
	dir, err := filepath.Abs(record.WorkspaceDir)
	return record.WorkspaceDir != "" && err == nil && filepath.Base(filepath.Dir(dir)) == "issue-workspaces" && filepath.Base(dir) == name
}

func issueCacheReclaimTime(record localruntime.IssueClaimRecord) time.Time {
	if record.PRMerged() && record.VerifiedAt.IsZero() {
		return record.MergeHistoryTime()
	}
	return record.VerifiedAt
}

func canReclaimIssueCaches(record localruntime.IssueClaimRecord) bool {
	return record.Version == 2 && (record.PRMerged() || (record.Fulfilled() && !record.VerifiedAt.IsZero())) &&
		record.WorkspaceDir != "" && record.ExecutionAgentAttempts == nil &&
		record.Outcome != localruntime.IssueChecksPending
}

func (r issueCacheReclaimer) reclaimWorkspace(ctx context.Context, root *os.Root, bases []string, name, path, device string, free, targetFree uint64, record localruntime.IssueClaimRecord) (uint64, error) {
	key := localruntime.IssueExecutionKey(record.Run.GitHubIssue)
	lock, err := r.claims.TryControlLock(key)
	if err != nil || lock == nil {
		return free, err
	}
	defer lock.Close()
	caches := issueCachePaths(name)
	// Avoid rereading the journal for workspaces whose caches are already gone.
	caches = slices.DeleteFunc(caches, func(rel string) bool {
		return errors.Is(checkIssueCachePath(root, rel), os.ErrNotExist)
	})
	if len(caches) == 0 {
		return free, nil
	}

	// A retry can inherit another attempt's directory. Recheck every reference
	// after taking the same lock used by execution and recovery.
	records, err := r.claims.List()
	if err != nil {
		return free, err
	}
	found := false
	var attempts, predecessors []localruntime.IssueClaimRecord
	var latest localruntime.IssueClaimRecord
	for _, current := range records {
		sameIssue := localruntime.IssueExecutionKey(current.Run.GitHubIssue) == key
		if sameIssue {
			attempts = append(attempts, current)
			if newerIssueArtifactClaim(current, latest) {
				latest = current
			}
		}
		if !referencesIssueWorkspace(current, name) {
			continue
		}
		if !sameIssue {
			return free, nil
		}
		if !canReclaimIssueCaches(current) {
			predecessors = append(predecessors, current)
			continue
		}
		stopped, err := localruntime.IssueProcessesStopped(current)
		if err != nil || !stopped {
			return free, err
		}
		if current.ID == record.ID {
			found = issueCacheWorkspaceName(bases, current.WorkspaceDir) == name
		}
	}
	if !found {
		return free, nil
	}
	if len(predecessors) > 0 {
		ok, err := canReclaimSupersededIssueCaches(bases, name, attempts, predecessors, latest)
		if err != nil || !ok {
			return free, err
		}
	}

	var problems []error
	// npm stores diagnostic logs next to _cacache. Keep those and all other
	// tool state, including module downloads, outside the deletion allowlist.
	for _, rel := range caches {
		if ctx.Err() != nil || free >= targetFree {
			break
		}
		if err := checkIssueCachePath(root, rel); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			problems = append(problems, err)
			continue
		}
		cachePath := filepath.Join(root.Name(), rel)
		cacheDevice, _, _, err := r.diskSpace(cachePath)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		if cacheDevice != device {
			continue
		}
		if err := workspace.CheckCacheMounts(root.Name(), cachePath); err != nil {
			problems = append(problems, err)
			continue
		}
		if err := r.remove(root, rel); err != nil {
			problems = append(problems, fmt.Errorf("remove cache %s: %w", rel, err))
		} else {
			r.logf("workspace_storage status=ok action=remove_issue_cache claim_id=%s cache=%q", record.ID, filepath.Base(rel))
		}
		pool, after, _, err := r.diskSpace(path)
		if err != nil || pool != device {
			if err == nil {
				err = fmt.Errorf("workspace filesystem changed during cache cleanup")
			}
			return free, errors.Join(append(problems, err)...)
		}
		free = after
	}
	return free, errors.Join(problems...)
}

func issueCachePaths(name string) []string {
	cache := filepath.Join(name, workspace.AgentIODirName, "cache")
	return []string{
		filepath.Join(cache, "npm", "_cacache"),
		filepath.Join(cache, "go-build"),
		filepath.Join(cache, "ms-playwright"),
		filepath.Join(cache, "python"),
	}
}

func canReclaimSupersededIssueCaches(bases []string, name string, attempts, predecessors []localruntime.IssueClaimRecord, latest localruntime.IssueClaimRecord) (bool, error) {
	if !latest.PRMerged() || !canReclaimIssueCaches(latest) || issueCacheWorkspaceName(bases, latest.WorkspaceDir) != name {
		return false, nil
	}
	for _, previous := range predecessors {
		if previous.Version != 2 || !supersededIssueOutcome(previous, latest) || !issueArtifactLifecycleClear(previous, latest) {
			return false, nil
		}
		stopped, err := localruntime.IssueProcessesStopped(previous)
		if err != nil || !stopped {
			return false, err
		}
		pending, err := issueReviewRetained(bases, previous, false)
		if err != nil || pending {
			return false, err
		}
	}
	// Read the same durable recovery state as retention, including the other
	// layout. Pressure reclaim runs even when the workflow engine is offline.
	var repairStores []*localruntime.IssueRepairStore
	var engines []*workflow.Engine
	for _, base := range bases {
		repairStores = append(repairStores, &localruntime.IssueRepairStore{Root: filepath.Join(base, "issue-repairs")})
		engines = append(engines, &workflow.Engine{StatePath: filepath.Join(base, "workflow-state.json")})
	}
	protection, err := loadIssueArtifactProtection(repairStores, engines)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(attempts, protection.protects), nil
}

func checkIssueCachePath(root *os.Root, rel string) error {
	var path string
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		path = filepath.Join(path, component)
		info, err := root.Lstat(path)
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("cache path %s is not a directory", path)
		}
	}
	return nil
}
