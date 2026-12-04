package execx

import (
	"errors"

	"golang.org/x/sys/unix"
)

func beforeProcessReap(pid int, observe func(int)) {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err == nil {
			observe(pid)
		}
		return
	}
}
