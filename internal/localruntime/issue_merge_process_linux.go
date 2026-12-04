package localruntime

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"strconv"
	"strings"
	"time"
)

func issueOrphanedSandboxGroups(record IssueClaimRecord) (bool, error) {
	proc := os.DirFS("/proc")
	bootID, err := fs.ReadFile(proc, "sys/kernel/random/boot_id")
	if err != nil || record.ProcessBootID == "" || strings.TrimSpace(string(bootID)) != record.ProcessBootID {
		return false, nil
	}
	// Saved group IDs and procfs must refer to the same PID namespace.
	self, err := fs.ReadLink(proc, "self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return false, nil
	}
	uptime, err := fs.ReadFile(proc, "uptime")
	fields := strings.Fields(string(uptime))
	if err != nil || len(fields) == 0 {
		return false, nil
	}
	elapsed, err := time.ParseDuration(fields[0] + "s")
	if err != nil || elapsed <= 0 {
		return false, nil
	}
	bootedAt := time.Now().Add(-elapsed)
	var liveGroups []int
	for _, group := range record.ProcessGroups {
		alive, err := processGroupAlive(group)
		if err != nil || group <= 1 {
			return false, err
		}
		if alive {
			liveGroups = append(liveGroups, group)
		}
	}
	return onlyOrphanedIssueSandboxes(proc, liveGroups, bootedAt, record.StoppedAt), nil
}

type issueProcess struct {
	state, parent string
	group         int
	threads       string
	startTicks    int64
}

func readIssueProcess(proc fs.FS, pid string) (issueProcess, error) {
	stat, err := fs.ReadFile(proc, path.Join(pid, "stat"))
	if err != nil {
		return issueProcess{}, err
	}
	// The parenthesized command name can itself contain spaces and parentheses.
	end := strings.LastIndexByte(string(stat), ')')
	if end < 0 {
		return issueProcess{}, errors.New("invalid process stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 20 {
		return issueProcess{}, errors.New("invalid process stat")
	}
	group, groupErr := strconv.Atoi(fields[2])
	start, startErr := strconv.ParseInt(fields[19], 10, 64)
	return issueProcess{fields[0], fields[1], group, fields[17], start}, errors.Join(groupErr, startErr)
}

func onlyOrphanedIssueSandboxes(proc fs.FS, groups []int, bootedAt, stoppedAt time.Time) bool {
	if len(groups) == 0 {
		return true
	}
	entries, err := fs.ReadDir(proc, ".")
	if err != nil {
		return false
	}
	members := make(map[int]string, len(groups))
	for _, group := range groups {
		members[group] = ""
	}
	parents := make(map[string]bool)
	processes := make(map[string]issueProcess)
	for _, entry := range entries {
		pid := entry.Name()
		if _, err := strconv.Atoi(pid); err != nil || !entry.IsDir() {
			continue
		}
		info, err := readIssueProcess(proc, pid)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		parents[info.parent] = true
		processes[pid] = info
		if member, tracked := members[info.group]; tracked {
			if member != "" {
				return false
			}
			members[info.group] = pid
		}
	}
	for group, pid := range members {
		_, leaderPresent := processes[strconv.Itoa(group)]
		info := processes[pid]
		// Linux exports start time in hundredths of a second on Go's
		// Linux architectures. Include the tick to bound rounding.
		const tick = time.Second / 100
		if pid == "" || leaderPresent || parents[pid] || info.state != "S" || info.threads != "1" ||
			info.startTicks <= 0 || info.startTicks >= int64(stoppedAt.Sub(bootedAt)/tick) {
			return false
		}
		if info.parent != "1" {
			parentExe, err := fs.ReadLink(proc, path.Join(info.parent, "exe"))
			if err != nil || path.Base(parentExe) != "systemd" {
				return false
			}
		}
		exe, err := fs.ReadLink(proc, path.Join(pid, "exe"))
		if err != nil || path.Base(exe) != "bwrap" {
			return false
		}
		// A sandbox with a payload in another group also remains protected.
		children, err := fs.ReadFile(proc, path.Join(pid, "task", pid, "children"))
		if err != nil || strings.TrimSpace(string(children)) != "" {
			return false
		}
		if current, err := readIssueProcess(proc, pid); err != nil || current != info {
			return false
		}
	}
	return true
}
