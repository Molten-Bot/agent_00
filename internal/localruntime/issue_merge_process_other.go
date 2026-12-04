//go:build !linux

package localruntime

func (IssueProcessProbe) orphanedSandboxGroups(IssueClaimRecord) (bool, error) {
	return false, nil
}

func issueGroupSandbox(int) IssueSandboxProcess {
	return IssueSandboxProcess{}
}
