package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func TestDashboardStreamSharesUpdatesAndRestoresCompleteSnapshots(t *testing.T) {
	t.Parallel()

	const requestID = "stream-task"
	const claimID = "00000000000000000000000000000001"
	b := NewBroker()
	b.SetGitHubRepositories([]GitHubRepo{{Name: "catalog-only", FullName: "example/catalog-only"}})
	b.IngestLog("task status=start request_id=" + requestID)

	s := NewServer("", b)
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	if err := s.IssueClaims.Save(localruntime.IssueClaimRecord{
		ID: claimID, Version: 2, State: "running", RequestID: requestID,
		Run: config.Config{GitHubIssue: &config.GitHubIssueConfig{
			Repository: "example/work", Number: 1, Claim: &config.GitHubIssueClaim{ID: claimID},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	var canPause atomic.Bool
	s.ResolveTaskControls = func(string) TaskControls { return TaskControls{Pause: canPause.Load()} }
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	open := func() func() (Snapshot, string) { return openDashboardStream(ctx, t, ts) }

	assertFull := func(snap Snapshot, payload string) {
		t.Helper()
		if len(snap.Tasks) != 1 || snap.Tasks[0].TaskID == "" ||
			len(snap.Repositories) != 1 || snap.Repositories[0].FullName != "example/catalog-only" ||
			!strings.Contains(payload, `"stats":`) {
			t.Fatalf("incomplete stream baseline: %s", payload)
		}
	}

	first, second := open(), open()
	snap, initial := first()
	assertFull(snap, initial)
	snap, payload := second()
	assertFull(snap, payload)
	if initial != payload {
		t.Fatal("simultaneous clients received independently generated baselines")
	}

	canPause.Store(true)
	b.IngestLog("task request_id=" + requestID + " cmd phase=codex stream=stdout text=stream-update")
	nextWithLog := func(read func() (Snapshot, string)) string {
		t.Helper()
		for {
			snap, payload := read()
			if !strings.Contains(payload, "stream-update") {
				continue
			}
			if len(snap.Tasks) != 1 || !snap.Tasks[0].Controls.Pause || strings.Contains(payload, `"repositories":`) {
				t.Fatalf("expected compact task update with live controls: %s", payload)
			}
			return payload
		}
	}
	if nextWithLog(first) != nextWithLog(second) {
		t.Fatal("simultaneous clients received independently generated updates")
	}
	// A new connection amid compact updates still starts with a full frame.
	snap, payload = open()()
	assertFull(snap, payload)
	if !snap.Tasks[0].Controls.Pause || !strings.Contains(payload, "stream-update") {
		t.Fatalf("reconnect baseline lost current task state: %s", payload)
	}

	// A worker can persist a change without a dedicated issue notification.
	if err := s.IssueClaims.Update(claimID, func(record *localruntime.IssueClaimRecord) error {
		record.Control = "paused"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.IngestLog("task request_id=" + requestID + " cmd phase=codex stream=stdout text=worker-paused")
	for _, read := range []func() (Snapshot, string){first, second} {
		for {
			snap, payload := read()
			if len(snap.Tasks) == 1 && snap.Tasks[0].Status == "paused" {
				if !strings.Contains(payload, `"stats":`) {
					t.Fatal("missing dashboard refresh after journal change")
				}
				break
			}
		}
	}

	if err := s.IssueClaims.Update(claimID, func(record *localruntime.IssueClaimRecord) error {
		record.State = localruntime.IssueStateMerged
		record.PRURL = "https://github.com/example/work/pull/1"
		record.PRMergedAt = time.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	b.notifyIssueTaskUpdate()
	snap, payload = open()()
	if len(snap.Tasks) != 1 || snap.Tasks[0].Status != "merged" || len(snap.Repositories) == 0 {
		t.Fatalf("reconnect missed pending merge or catalog: %s", payload)
	}
	for _, read := range []func() (Snapshot, string){first, second} {
		for {
			snap, payload := read()
			if len(snap.Tasks) != 1 || snap.Tasks[0].Status != "merged" {
				continue
			}
			if snap.Tasks[0].Controls != (TaskControls{}) {
				t.Fatalf("merged issue retained live controls: %s", payload)
			}
			break
		}
	}
}

func openDashboardStream(ctx context.Context, t *testing.T, ts *httptest.Server) func() (Snapshot, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	reader := bufio.NewReader(resp.Body)
	return func() (Snapshot, string) {
		t.Helper()
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			end, err := reader.ReadString('\n')
			if err != nil || end != "\n" {
				t.Fatalf("invalid SSE frame delimiter %q: %v", end, err)
			}
			var snapshot Snapshot
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &snapshot); err != nil {
				t.Fatal(err)
			}
			return snapshot, line + end
		}
	}
}

func TestDashboardStreamOmitsCatalogOnSpacedWorkerLogs(t *testing.T) {
	t.Parallel()
	b := NewBroker()
	b.IngestLog("task status=start request_id=active repo=git@github.com:example/work.git")
	ts := httptest.NewServer(NewServer("", b).Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	read := openDashboardStream(ctx, t, ts)
	snapshot, _ := read()
	if len(snapshot.Repositories) != 1 || snapshot.Repositories[0].Stats.ActiveTasks != 1 {
		t.Fatalf("expected catalog with an active task, got %v", snapshot.Repositories)
	}
	for _, marker := range []string{"first-spaced-log", "second-spaced-log"} {
		time.Sleep(streamDashboardInterval + streamSnapshotInterval)
		b.IngestLog("task request_id=active cmd phase=codex stream=stdout text=" + marker)
		_, frame := read()
		if !strings.Contains(frame, marker) || !strings.Contains(frame, `"stats":`) ||
			strings.Contains(frame, `"repositories":`) {
			t.Fatalf("expected refreshed stats and logs without catalog: %s", frame)
		}
	}

	b.SetGitHubRepositories([]GitHubRepo{{Name: "another", FullName: "example/another"}})
	for {
		snapshot, frame := read()
		if strings.Contains(frame, `"repositories":`) {
			if len(snapshot.Repositories) != 2 || snapshot.Repositories[0].FullName != "example/another" {
				t.Fatalf("catalog change missing from frame: %s", frame)
			}
			break
		}
	}
	b.IngestLog("task status=completed request_id=active")
	for {
		snapshot, frame := read()
		if snapshot.Tasks[0].Status == "completed" {
			if strings.Contains(frame, `"stats":`) {
				t.Fatalf("expected compact completion before the trailing refresh: %s", frame)
			}
			break
		}
	}
	reconnected, frame := openDashboardStream(ctx, t, ts)()
	if len(reconnected.Repositories) != 2 || len(reconnected.Tasks) != 1 ||
		reconnected.Tasks[0].Status != "completed" || reconnected.Stats.CompletedTasks != 1 {
		t.Fatalf("reconnect missed broker completion: %s", frame)
	}
}

// Compare the shared producer with the previous per-reader full projection
// and encoding path using the same broker, on-disk journals, and SSE readers.
func TestDashboardStreamOfflineComparison(t *testing.T) {
	const repoCount, claimCount, logCount = 408, 80, 4
	const requestID = "active-worker"
	type result struct {
		bytes          []int
		scans, frames  int64
		meanClaimWrite time.Duration
	}
	run := func(t *testing.T, readers int, shared bool) result {
		b := NewBroker()
		repos := make([]GitHubRepo, repoCount)
		for i := range repos {
			name := fmt.Sprintf("fixture-%03d", i)
			repos[i] = GitHubRepo{
				Name: name, FullName: "example/" + name, HTMLURL: "https://github.com/example/" + name,
				Description: "Offline dashboard catalog fixture", DefaultBranch: "main", Language: "Go", Public: true,
			}
		}
		b.SetGitHubRepositories(repos)
		b.IngestLog("task status=start request_id=" + requestID + " repo=git@github.com:example/fixture-000.git")

		s := NewServer("", b)
		s.stream = &snapshotStream{}
		s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
		s.Workflows = &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "runtime.json")}
		if err := os.WriteFile(s.Workflows.StatePath, []byte(`{"version":2,"observations":{},"baselines":{},"runs":[]}`), 0o600); err != nil {
			t.Fatal(err)
		}
		for i := range claimCount {
			id := fmt.Sprintf("%032x", i+1)
			if err := s.IssueClaims.Save(localruntime.IssueClaimRecord{
				ID: id, Version: 2, State: localruntime.IssueStateMerged,
				RequestID: "retained-" + id, PRMergedAt: time.Now(),
				Run: config.Config{GitHubIssue: &config.GitHubIssueConfig{
					Repository: repos[i].FullName, Number: i + 1, Claim: &config.GitHubIssueClaim{ID: id},
				}},
			}); err != nil {
				t.Fatal(err)
			}
		}

		var scans, frames atomic.Int64
		load := func() issueTaskProjector {
			scans.Add(1) // Each projection scans both journals.
			return s.issueTaskProjector(nil)
		}
		s.ResolveTaskControls = func(id string) TaskControls {
			if id == requestID {
				frames.Add(1) // Once per snapshot prepared for encoding.
			}
			return TaskControls{}
		}
		mux := http.NewServeMux()
		mux.HandleFunc("/api/stream", func(w http.ResponseWriter, r *http.Request) {
			if shared {
				s.serveStream(w, r, load)
				return
			}
			updates, unsubscribe := b.Subscribe()
			defer unsubscribe()
			w.Header().Set("Content-Type", "text/event-stream")
			for {
				snapshot := s.withTaskControls(b.snapshot(snapshotOptions{
					logs: snapshotLogsStream, aggregates: true, issueTasks: load(),
				}))
				body, err := json.Marshal(snapshot)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := fmt.Fprintf(w, "data: %s\n\n", body); err != nil {
					return
				}
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-updates:
				}
			}
		})
		ts := httptest.NewServer(mux)
		defer ts.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		streams := make([]func() (Snapshot, string), readers)
		for i := range streams {
			streams[i] = openDashboardStream(ctx, t, ts)
			snapshot, _ := streams[i]()
			if len(snapshot.Repositories) != repoCount || len(snapshot.Tasks) != claimCount+1 {
				t.Fatalf("incomplete baseline: %d repositories, %d tasks", len(snapshot.Repositories), len(snapshot.Tasks))
			}
		}
		initialScans, initialFrames := scans.Load(), frames.Load()

		type claimWrites struct {
			total time.Duration
			count int
			err   error
		}
		writes := make(chan claimWrites, 1)
		writeCtx, stopWrites := context.WithCancel(ctx)
		defer stopWrites()
		go func() {
			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			var sample claimWrites
			defer func() { writes <- sample }()
			for {
				select {
				case <-writeCtx.Done():
					return
				case <-ticker.C:
					start := time.Now()
					sample.err = s.IssueClaims.Update(fmt.Sprintf("%032x", 1), func(*localruntime.IssueClaimRecord) error { return nil })
					if sample.err != nil {
						return
					}
					sample.total += time.Since(start)
					sample.count++
				}
			}
		}()

		measured := result{bytes: make([]int, readers)}
		refreshed := make([]bool, readers)
		ticker := time.NewTicker(150 * time.Millisecond)
		defer ticker.Stop()
		for i := range logCount {
			<-ticker.C
			marker := fmt.Sprintf("worker-line-%d", i)
			b.IngestLog("task request_id=" + requestID + " cmd phase=codex stream=stdout text=" + marker)
			for j, read := range streams {
				for {
					_, frame := read()
					measured.bytes[j] += len(frame)
					refreshed[j] = refreshed[j] || strings.Contains(frame, `"stats":`)
					if strings.Contains(frame, marker) {
						break
					}
				}
			}
		}
		// Include the shared producer's trailing refresh in the comparison.
		for i, read := range streams {
			for !refreshed[i] {
				_, frame := read()
				measured.bytes[i] += len(frame)
				refreshed[i] = strings.Contains(frame, `"stats":`)
			}
		}
		stopWrites()
		sample := <-writes
		if sample.err != nil || sample.count == 0 {
			t.Fatalf("claim update sampling failed after %d writes: %v", sample.count, sample.err)
		}
		measured.meanClaimWrite = sample.total / time.Duration(sample.count)
		measured.scans = scans.Load() - initialScans
		measured.frames = frames.Load() - initialFrames
		return measured
	}

	for _, readers := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d-readers", readers), func(t *testing.T) {
			before := run(t, readers, false)
			after := run(t, readers, true)
			t.Logf("steady-state SSE bytes by client: %v -> %v; scans per journal: %d -> %d; snapshot encodes: %d -> %d; mean claim update: %v -> %v",
				before.bytes, after.bytes, before.scans, after.scans, before.frames, after.frames, before.meanClaimWrite, after.meanClaimWrite)
			for i, size := range after.bytes {
				if size >= before.bytes[i] {
					t.Errorf("reader %d: expected fewer SSE bytes, got %d vs %d", i, size, before.bytes[i])
				}
			}
			if before.scans != int64(readers*logCount) || after.scans != 1 {
				t.Errorf("expected one full scan per old reader per update and one shared refresh, got %d -> %d", before.scans, after.scans)
			}
			if before.frames != int64(readers*logCount) || after.frames != logCount+1 {
				t.Errorf("expected one shared encode per log and one trailing refresh, got %d -> %d", before.frames, after.frames)
			}
		})
	}
}
