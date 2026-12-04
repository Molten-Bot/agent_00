//go:build !linux

package localruntime

func issueOrphanedSandboxGroups(IssueClaimRecord) (bool, error) {
	return false, nil
}
