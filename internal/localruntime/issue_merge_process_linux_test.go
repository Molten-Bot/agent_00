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

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/workspace"
	"golang.org/x/sys/unix"
)

func TestIssueRunnerPersistsNamespaceBeforeSandboxSnapshot(t *testing.T) {
	t.Parallel()
	namespace := issueProcessNamespace(os.DirFS("/proc"))
	if namespace == "" {
		t.Skip("requires procfs in the current PID namespace")
	}
	store := &IssueClaimStore{Root: t.TempDir()}
	id := strings.Repeat("a", 32)
	record := IssueClaimRecord{
		ID:  id,
		Run: config.Config{GitHubIssue: &config.GitHubIssueConfig{Claim: &config.GitHubIssueClaim{ID: id}}},
	}
	if err := store.Save(record); err != nil {
		t.Fatal(err)
	}
	runner := IssueRunner{Store: store, RecordID: id}
	cmd, err := runner.track(execx.Command{})
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Started(42); err != nil {
		t.Fatal(err)
	}
	restarted := IssueClaimStore{Root: store.Root}
	saved, err := restarted.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ProcessPIDNamespace != namespace || len(saved.ProcessGroups) != 1 || saved.ProcessGroups[0] != 42 ||
		len(saved.ProcessSandboxes) != 0 || saved.ProcessUncertain {
		t.Fatalf("wrong process tracking after launch: %+v", saved)
	}
}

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
	const workspaceDir = "/var/lib/harness/task-workspace"
	const bootTime = 1700000000
	self := strconv.Itoa(os.Getpid())
	monitor := &fstest.MapFile{Data: fmt.Appendf(nil, "flags:\t%#o\nsigmask:\t%x\n",
		unix.O_CLOEXEC|unix.O_NONBLOCK|unix.O_RDWR, 1<<(unix.SIGCHLD-1))}
	for _, tc := range []struct {
		name             string
		changes          fstest.MapFS
		want             bool
		legacy           bool
		started, stopped time.Time
	}{
		{name: "sleeping orphan adopted by user systemd", want: true, legacy: true},
		{name: "orphan adopted by init", changes: fstest.MapFS{"43/stat": stat(43, 1, 42, "S", 1, 100)}, want: true, legacy: true},
		{name: "same workspace reused from earlier attempt", started: time.Unix(bootTime+3, 0), stopped: time.Unix(bootTime+5, 0), want: true},
		{name: "same workspace reused by later attempt", started: time.Unix(bootTime, 0), stopped: time.Unix(bootTime+1, 0), want: true},
		{name: "start time overlaps stop boundary", started: time.Unix(bootTime, 0), stopped: time.Unix(bootTime+2, 0), want: true},
		{name: "missing boot time", changes: fstest.MapFS{"stat": nil}, want: true},
		{name: "different workspace", changes: fstest.MapFS{"43/environ": {Data: []byte("AGENT00_AGENT_IO_DIR=" + workspaceDir + "-other/" + workspace.AgentIODirName + "\x00")}}, want: true},
		{name: "unreadable workspace evidence", changes: fstest.MapFS{"43/environ": nil}, want: true},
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
		{name: "reused group with reused member PID", changes: fstest.MapFS{
			"43/stat": stat(43, 11, 42, "S", 1, 150), "43/environ": nil,
		}},
		{name: "reused group with different member PID", changes: fstest.MapFS{
			"43/stat": nil, "44/stat": stat(44, 11, 42, "S", 1, 150), "44/exe": link("/usr/bin/bwrap"),
			"44/fdinfo/4": monitor, "44/task/44/children": {},
		}},
		{name: "different PID namespace", changes: fstest.MapFS{self + "/ns/pid": link("pid:[4026531837]"), "43/environ": nil}},
		{name: "missing process information", changes: fstest.MapFS{"43/task/43/children": nil}},
		{name: "missing group", changes: fstest.MapFS{"43/stat": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := fstest.MapFS{
				"11/stat":                   stat(11, 1, 11, "S", 1, 30),
				"11/exe":                    link("/usr/lib/systemd/systemd"),
				"43/stat":                   stat(43, 11, 42, "S", 1, 100),
				"43/exe":                    link("/usr/bin/bwrap"),
				"43/environ":                {Data: []byte("TMPDIR=/tmp\x00AGENT00_AGENT_IO_DIR=" + workspaceDir + "/" + workspace.AgentIODirName + "\x00")},
				"43/task/43/children":       {},
				"43/fdinfo/4":               monitor,
				"stat":                      {Data: fmt.Appendf(nil, "btime %d\n", bootTime)},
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
			started, stopped := tc.started, tc.stopped
			if started.IsZero() {
				started, stopped = time.Unix(bootTime, 0), time.Unix(bootTime+5, 0)
			}
			record := IssueClaimRecord{
				State: IssueStateMerged, StartedAt: started, StoppedAt: stopped, ProcessBootID: "fixture-boot", ProcessGroups: []int{42},
				WorkspaceDir: workspaceDir,
			}
			if got, err := probe.MergeProcessesQuiesced(record); err != nil || got != tc.legacy {
				t.Fatalf("legacy group quiesced = %t, err = %v, want %t", got, err, tc.legacy)
			}
			record.ProcessSandboxes = map[int]IssueSandboxProcess{42: sandbox}
			if got, err := probe.MergeProcessesQuiesced(record); err != nil || got != tc.want {
				t.Fatalf("sandbox quiesced = %t, err = %v, want %t", got, err, tc.want)
			}
		})
	}
}

func TestIssueMergeProcessesChecksNamespaceBeforeAbsentGroup(t *testing.T) {
	t.Parallel()
	self := strconv.Itoa(os.Getpid())
	const namespace = "pid:[4026531836]"
	for _, tc := range []struct {
		name, currentNamespace, bootID string
		legacy, snapshot, confirmed    bool
		wantStopped, wantProbe         bool
	}{
		{name: "same namespace", currentNamespace: namespace, bootID: "fixture-boot", wantStopped: true, wantProbe: true},
		{name: "different namespace", currentNamespace: "pid:[4026531837]", bootID: "fixture-boot"},
		{name: "missing namespace", bootID: "fixture-boot"},
		{name: "different boot", currentNamespace: "pid:[4026531837]", bootID: "new-boot", wantStopped: true},
		{name: "legacy snapshot in same namespace", currentNamespace: namespace, bootID: "fixture-boot", legacy: true, snapshot: true, wantStopped: true, wantProbe: true},
		{name: "legacy snapshot in different namespace", currentNamespace: "pid:[4026531837]", bootID: "fixture-boot", legacy: true, snapshot: true},
		{name: "legacy group without namespace", currentNamespace: namespace, bootID: "fixture-boot", legacy: true, wantProbe: true},
		{name: "confirmed legacy group without namespace", currentNamespace: namespace, bootID: "fixture-boot", legacy: true, confirmed: true, wantStopped: true, wantProbe: true},
		{name: "confirmation cannot override saved namespace", currentNamespace: "pid:[4026531837]", bootID: "fixture-boot", legacy: true, snapshot: true, confirmed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := fstest.MapFS{
				"self":                      {Mode: fs.ModeSymlink, Data: []byte(self)},
				"sys/kernel/random/boot_id": {Data: []byte(tc.bootID)},
			}
			if tc.currentNamespace != "" {
				proc[self+"/ns/pid"] = &fstest.MapFile{Mode: fs.ModeSymlink, Data: []byte(tc.currentNamespace)}
			}
			var probed bool
			probe := IssueProcessProbe{
				Proc: proc,
				GroupAlive: func(int) (bool, error) {
					probed = true
					return false, nil
				},
			}
			record := IssueClaimRecord{
				State: IssueStateMerged, StoppedAt: time.Now(), ProcessBootID: "fixture-boot", ProcessGroups: []int{42},
				LegacyProcessStopConfirmed: tc.confirmed,
			}
			if !tc.legacy {
				record.ProcessPIDNamespace = namespace
			}
			if tc.snapshot {
				record.ProcessSandboxes = map[int]IssueSandboxProcess{42: {PID: "43", StartTicks: 100, PIDNamespace: namespace}}
			}
			if got, err := probe.MergeProcessesQuiesced(record); err != nil || got != tc.wantStopped || probed != tc.wantProbe {
				t.Fatalf("quiesced = %t, probed = %t, err = %v, want quiesced = %t, probed = %t", got, probed, err, tc.wantStopped, tc.wantProbe)
			}
		})
	}
}
