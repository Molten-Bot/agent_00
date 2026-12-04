//go:build !linux

package localruntime

import "io/fs"

func issueProcessNamespace(fs.FS) string {
	return ""
}

func (IssueProcessProbe) orphanedSandboxGroups(IssueClaimRecord) (bool, error) {
	return false, nil
}

func issueGroupSandbox(int) IssueSandboxProcess {
	return IssueSandboxProcess{}
}
