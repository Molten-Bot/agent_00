package localruntime

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/workspace"
	"golang.org/x/sys/unix"
)

func (p IssueProcessProbe) orphanedSandboxGroups(record IssueClaimRecord) (bool, error) {
	bootID, err := fs.ReadFile(p.Proc, "sys/kernel/random/boot_id")
	if err != nil || record.ProcessBootID == "" || strings.TrimSpace(string(bootID)) != record.ProcessBootID {
		return false, nil
	}
	namespace := issueProcessNamespace(p.Proc)
	if namespace == "" {
		return false, nil
	}
	var liveGroups []int
	for _, group := range record.ProcessGroups {
		if group <= 1 {
			return false, nil
		}
		savedNamespace := record.groupPIDNamespace(group)
		if savedNamespace != "" && savedNamespace != namespace {
			return false, nil
		}
		if sandbox, ok := record.ProcessSandboxes[group]; ok && sandbox.PIDNamespace != namespace {
			return false, nil
		}
		alive, err := p.GroupAlive(group)
		if err != nil {
			return false, err
		}
		if alive {
			if savedNamespace == "" && record.LegacyProcessStopConfirmed {
				return false, nil
			}
			liveGroups = append(liveGroups, group)
		} else if savedNamespace == "" && !record.LegacyProcessStopConfirmed {
			// ESRCH cannot settle a legacy group in an unknown namespace.
			// The operator must verify termination in the worker's namespace.
			return false, nil
		}
	}
	return onlyOrphanedIssueSandboxes(p.Proc, liveGroups, record), nil
}

func issueProcessNamespace(proc fs.FS) string {
	// Group IDs from waitid/kill must match the procfs PID namespace.
	self, err := fs.ReadLink(proc, "self")
	if err != nil || self != strconv.Itoa(os.Getpid()) {
		return ""
	}
	namespace, err := fs.ReadLink(proc, path.Join(self, "ns/pid"))
	if err != nil {
		return ""
	}
	return namespace
}

func issueGroupSandbox(group int) IssueSandboxProcess {
	return observeIssueGroupSandbox(os.DirFS("/proc"), group)
}

func observeIssueGroupSandbox(proc fs.FS, group int) IssueSandboxProcess {
	namespace := issueProcessNamespace(proc)
	if namespace == "" {
		return IssueSandboxProcess{}
	}
	leaderPID := strconv.Itoa(group)
	processes, err := readIssueProcesses(proc)
	leader := processes[leaderPID]
	// The unreaped leader pins the group ID throughout the scan.
	if err != nil || leader.state != "Z" || leader.group != group {
		return IssueSandboxProcess{}
	}
	var sandbox IssueSandboxProcess
	for pid, info := range processes {
		if pid == leaderPID || info.group != group || info.startTicks <= 0 {
			continue
		}
		exe, err := fs.ReadLink(proc, path.Join(pid, "exe"))
		if err == nil && path.Base(exe) == "bwrap" {
			if sandbox.PID != "" {
				return IssueSandboxProcess{}
			}
			sandbox = IssueSandboxProcess{PID: pid, StartTicks: info.startTicks, PIDNamespace: namespace}
		}
	}
	return sandbox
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

func readIssueProcesses(proc fs.FS) (map[string]issueProcess, error) {
	entries, err := fs.ReadDir(proc, ".")
	if err != nil {
		return nil, err
	}
	processes := make(map[string]issueProcess, len(entries))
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
			return nil, err
		}
		processes[pid] = info
	}
	return processes, nil
}

func onlyOrphanedIssueSandboxes(proc fs.FS, groups []int, record IssueClaimRecord) bool {
	if len(groups) == 0 {
		return true
	}
	processes, err := readIssueProcesses(proc)
	if err != nil {
		return false
	}
	members := make(map[int]string, len(groups))
	for _, group := range groups {
		members[group] = ""
	}
	parents := make(map[string]bool)
	for pid, info := range processes {
		parents[info.parent] = true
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
		if pid == "" || leaderPresent || parents[pid] || info.state != "S" || info.threads != "1" || info.startTicks <= 0 {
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
		if sandbox, ok := record.ProcessSandboxes[group]; ok {
			if sandbox.PID != pid || info.startTicks != sandbox.StartTicks {
				return false
			}
		} else if !legacyIssueSandboxMatchesClaim(proc, pid, info.startTicks, record) {
			return false
		}
		// Check monitor phase before checking children. Setup can block with
		// no children, but the monitor only waits and propagates exit status.
		if !issueSandboxMonitoring(proc, pid) {
			return false
		}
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

func legacyIssueSandboxMatchesClaim(proc fs.FS, pid string, startTicks int64, record IssueClaimRecord) bool {
	// Retries can reuse the workspace. The monitor must also have started
	// during this claim's worker lifetime.
	if record.StartedAt.IsZero() || !record.StoppedAt.After(record.StartedAt) ||
		!issueProcessStartedDuring(proc, startTicks, record.StartedAt, record.StoppedAt) {
		return false
	}
	dir := strings.TrimSpace(record.WorkspaceDir)
	if dir == "" {
		return false
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return false
	}
	env, err := fs.ReadFile(proc, path.Join(pid, "environ"))
	if err != nil {
		return false
	}
	want := []byte("AGENT00_AGENT_IO_DIR=" + filepath.Join(dir, workspace.AgentIODirName))
	for entry := range bytes.SplitSeq(env, []byte{0}) {
		if bytes.Equal(entry, want) {
			return true
		}
	}
	return false
}

func issueProcessStartedDuring(proc fs.FS, ticks int64, started, stopped time.Time) bool {
	// Linux exposes starttime in hundredths of a second on supported Go
	// architectures. Allow for truncation in both starttime and btime by
	// requiring the entire possible start interval to fit.
	const ticksPerSecond = 100
	const tick = time.Second / ticksPerSecond
	stat, err := fs.ReadFile(proc, "stat")
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(stat), "\n") {
		value, ok := strings.CutPrefix(line, "btime ")
		if !ok {
			continue
		}
		boot, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || boot <= 0 {
			return false
		}
		earliest := time.Unix(boot+ticks/ticksPerSecond, (ticks%ticksPerSecond)*int64(tick))
		return !earliest.Before(started) && !earliest.Add(time.Second+tick).After(stopped)
	}
	return false
}

func issueSandboxMonitoring(proc fs.FS, pid string) bool {
	// Bubblewrap creates its close-on-exec SIGCHLD signalfd in monitor_child,
	// after releasing the sandbox child. An inherited descriptor cannot
	// supply that evidence because exec closes it.
	dir := path.Join(pid, "fdinfo")
	fds, err := fs.ReadDir(proc, dir)
	if err != nil {
		return false
	}
	for _, fd := range fds {
		data, err := fs.ReadFile(proc, path.Join(dir, fd.Name()))
		if err != nil {
			return false
		}
		var flags, mask uint64
		for line := range strings.SplitSeq(string(data), "\n") {
			key, value, _ := strings.Cut(line, ":")
			switch key {
			case "flags":
				flags, err = strconv.ParseUint(strings.TrimSpace(value), 8, 64)
			case "sigmask":
				mask, err = strconv.ParseUint(strings.TrimSpace(value), 16, 64)
			}
			if err != nil {
				return false
			}
		}
		if flags&(unix.O_CLOEXEC|unix.O_NONBLOCK) == unix.O_CLOEXEC|unix.O_NONBLOCK && mask == 1<<(unix.SIGCHLD-1) {
			return true
		}
	}
	return false
}
