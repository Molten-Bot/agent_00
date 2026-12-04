package localruntime

import (
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"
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
		{name: "started after completion", changes: fstest.MapFS{"43/stat": stat(43, 11, 42, "S", 1, 300)}},
		{name: "missing process information", changes: fstest.MapFS{"43/task/43/children": nil}},
		{name: "missing group", changes: fstest.MapFS{"43/stat": nil}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := fstest.MapFS{
				"11/stat":             stat(11, 1, 11, "S", 1, 30),
				"11/exe":              link("/usr/lib/systemd/systemd"),
				"43/stat":             stat(43, 11, 42, "S", 1, 100),
				"43/exe":              link("/usr/bin/bwrap"),
				"43/task/43/children": {},
			}
			for name, file := range tc.changes {
				if file == nil {
					delete(proc, name)
				} else {
					proc[name] = file
				}
			}
			booted := time.Unix(1000, 0)
			if got := onlyOrphanedIssueSandboxes(proc, []int{42}, booted, booted.Add(2*time.Second)); got != tc.want {
				t.Fatalf("sandbox quiesced = %t, want %t", got, tc.want)
			}
		})
	}
}
