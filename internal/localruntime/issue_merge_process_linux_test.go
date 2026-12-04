package localruntime

import (
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"golang.org/x/sys/unix"
)

func TestOnlyOrphanedIssueSandboxes(t *testing.T) {
	t.Parallel()
	stat := func(pid, parent, group int, state string, threads, start int) *fstest.MapFile {
		fields := make([]string, 20)
		for i := range fields {
			fields[i] = "0"
		}
		fields[0], fields[1], fields[2] = state, strconv.Itoa(parent), strconv.Itoa(group)
		fields[17], fields[19] = strconv.Itoa(threads), strconv.Itoa(start)
		return &fstest.MapFile{Data: fmt.Appendf(nil, "%d (command ) name) %s\n", pid, strings.Join(fields, " "))}
	}
	link := func(target string) *fstest.MapFile {
		return &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(target)}
	}
	const namespace = "pid:[4026531836]"
	self := strconv.Itoa(os.Getpid())
	monitor := &fstest.MapFile{Data: fmt.Appendf(nil, "flags:\t%#o\nsigmask:\t%x\n",
		unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_RDWR, 1<<(unix.SIGCHLD-1))}
	for _, tc := range []struct {
		name    string
		changes fstest.MapFS
		want    bool
	}{
		{name: "sleeping orphan adopted by user systemd", want: true},
		{name: "orphan adopted by init", changes: fstest.MapFS{"43/stat": stat(43, 1, 42, "S", 1, 100)}, want: true},
		{name: "live group leader", changes: fstest.MapFS{"42/stat": stat(42, 1, 42, "S", 1, 50)}},
		{name: "pid reused outside group", changes: fstest.MapFS{"42/stat": stat(42, 1, 50, "S", 1, 350)}},
		{name: "live peer", changes: fstest.MapFS{"44/stat": stat(44, 1, 42, "S", 1, 120)}},
		{name: "child in another group", changes: fstest.MapFS{"44/stat": stat(44, 43, 44, "S", 1, 120)}},
		{name: "child created during scan", changes: fstest.MapFS{"43/task/43/children": {Data: []byte("44 ")}}},
		{name: "unknown parent", changes: fstest.MapFS{"11/exe": link("/usr/bin/agent")}},
		{name: "other executable", changes: fstest.MapFS{"43/exe": link("/usr/bin/codex")}},
		{name: "running sandbox", changes: fstest.MapFS{"43/stat": stat(43, 11, 42, "R", 1, 100)}},
		{name: "multithreaded survivor", changes: fstest.MapFS{"43/stat": stat(43, 11, 42, "S", 2, 100)}},
		{name: "childless prelaunch sandbox", changes: fstest.MapFS{"43/fdinfo/4": nil}},
		{name: "inherited signalfd", changes: fstest.MapFS{"43/fdinfo/4": {Data: fmt.Appendf(nil, "flags:\t%#o\nsigmask:\t%x\n",
			unix.O_NONBLOCK|unix.O_RDWR, 1<<(unix.SIGCHLD-1))}}},
		{name: "reused group with reused member PID", changes: fstest.MapFS{"43/stat": stat(43, 11, 42, "S", 1, 150)}},
		{name: "reused group with different member PID", changes: fstest.MapFS{
			"43/stat": nil, "44/stat": stat(44, 11, 42, "S", 1, 150), "44/exe": link("/usr/bin/bwrap"),
			"44/fdinfo/4": monitor, "44/task/44/children": {},
		}},
		{name: "different PID namespace", changes: fstest.MapFS{self + "/ns/pid": link("pid:[4026531837]")}},
		{name: "missing process information", changes: fstest.MapFS{"43/task/43/children": nil}},
		{name: "missing group", changes: fstest.MapFS{"43/stat": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := fstest.MapFS{
				"11/stat":                   stat(11, 1, 11, "S", 1, 30),
				"11/exe":                    link("/usr/lib/systemd/systemd"),
				"43/stat":                   stat(43, 11, 42, "S", 1, 100),
				"43/exe":                    link("/usr/bin/bwrap"),
				"43/task/43/children":       {},
				"43/fdinfo/4":               monitor,
				"sys/kernel/random/boot_id": {Data: []byte("fixture-boot\n")},
				"self":                      link(self),
				self + "/ns/pid":            link(namespace),
			}
			proc["42/stat"] = stat(42, os.Getpid(), 42, "Z", 1, 50)
			sandbox := observeIssueGroupSandbox(proc, 42)
			if sandbox != (IssueSandboxProcess{PID: "43", StartTicks: 100, PIDNamespace: namespace}) {
				t.Fatalf("snapshot before reaping group leader = %+v", sandbox)
			}
			delete(proc, "42/stat")
			for name, file := range tc.changes {
				if file == nil {
					delete(proc, name)
				} else {
					proc[name] = file
				}
			}
			probe := IssueProcessProbe{Proc: proc, GroupAlive: func(int) (bool, error) { return true, nil }}
			record := IssueClaimRecord{
				State: IssueStateMerged, StoppedAt: time.Now(), ProcessBootID: "fixture-boot", ProcessGroups: []int{42},
			}
			if got, err := probe.MergeProcessesQuiesced(record); err != nil || got {
				t.Fatalf("group without captured identity quiesced = %t, err = %v", got, err)
			}
			record.ProcessSandboxes = map[int]IssueSandboxProcess{42: sandbox}
			if got, err := probe.MergeProcessesQuiesced(record); err != nil || got != tc.want {
				t.Fatalf("sandbox quiesced = %t, err = %v, want %t", got, err, tc.want)
			}
		})
	}
}
