package execx

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestOSRunnerObservesLeaderBeforeReaping(t *testing.T) {
	t.Parallel()
	var observed bool
	_, err := (OSRunner{}).Run(t.Context(), Command{
		Name: "sh",
		Args: []string{"-c", "exit 0"},
		BeforeReap: func(pid int) {
			var info unix.Siginfo
			if err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT|unix.WNOHANG, nil); err != nil || info.Signo != int32(unix.SIGCHLD) {
				t.Errorf("child exit was not pending before reaping: info = %+v, err = %v", info, err)
			}
			observed = true
		},
	})
	if err != nil || !observed {
		t.Fatalf("run error = %v, observed exit before reaping = %t", err, observed)
	}
}
