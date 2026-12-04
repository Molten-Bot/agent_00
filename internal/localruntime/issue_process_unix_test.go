//go:build !windows

package localruntime

import (
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"
)

func TestIssueProcessesRequireConfirmedTermination(t *testing.T) {
	t.Parallel()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); _ = cmd.Wait() })
	record := IssueClaimRecord{
		State: IssueStateMerged, StoppedAt: time.Now(),
		ProcessGroups: []int{cmd.Process.Pid},
	}
	if runtime.GOOS == "linux" {
		record.ProcessPIDNamespace = issueProcessNamespace(os.DirFS("/proc"))
	}
	if stopped, err := IssueProcessesStopped(record); err != nil || stopped {
		t.Fatalf("live group considered stopped: %v %v", stopped, err)
	}
	if quiesced, err := IssueMergeProcessesQuiesced(record); err != nil || quiesced {
		t.Fatalf("live worker group considered quiesced after merge: %v %v", quiesced, err)
	}
	if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	wantStopped := runtime.GOOS != "linux" || record.ProcessPIDNamespace != ""
	if stopped, err := IssueProcessesStopped(record); err != nil || stopped != wantStopped {
		t.Fatalf("exited group stopped = %t, err = %v, want %t", stopped, err, wantStopped)
	}
	if stopped, err := IssueProcessesStopped(IssueClaimRecord{ProcessUncertain: true}); err == nil || stopped {
		t.Fatal("ambiguous process launch automatically recovered")
	}
	record.ProcessUncertain = true
	if quiesced, err := IssueMergeProcessesQuiesced(record); err == nil || quiesced {
		t.Fatal("merge bypassed ambiguous process launch")
	}
}
