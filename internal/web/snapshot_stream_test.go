package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
	s.RunTask = func(_ context.Context, id string) error {
		if id != requestID {
			return ErrTaskNotFound
		}
		if err := s.IssueClaims.Update(claimID, func(record *localruntime.IssueClaimRecord) error {
			record.Control = ""
			return nil
		}); err != nil {
			return err
		}
		b.IngestLog("task status=resumed request_id=" + id)
		return nil
	}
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

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/tasks/"+requestID+"/run", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("resume returned %s", resp.Status)
	}
	for _, read := range []func() (Snapshot, string){first, second} {
		snap, payload := read()
		if len(snap.Tasks) != 1 || snap.Tasks[0].Status != "running" || snap.Tasks[0].IssueState != "running" {
			t.Fatalf("first update after resume retained the cached pause: %s", payload)
		}
	}

	// Reconnect within the refresh interval without a broker notification.
	if err := s.IssueClaims.Update(claimID, func(record *localruntime.IssueClaimRecord) error {
		record.State = localruntime.IssueStateMerged
		record.PRURL = "https://github.com/example/work/pull/1"
		record.PRMergedAt = time.Now()
		return nil
	}); err != nil {
		t.Fatal(err)
	}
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

func TestDashboardStreamJoiningReadersReuseJournalProjection(t *testing.T) {
	t.Parallel()

	b := NewBroker()
	b.IngestLog("task status=start request_id=active repo=git@github.com:example/work.git")
	s := NewServer("", b)
	s.stream = &snapshotStream{}
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	s.Workflows = &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "runtime.json")}
	var scans atomic.Int64
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveStream(w, r, func() issueTaskProjector {
			scans.Add(1)
			return s.issueTaskProjector(nil)
		})
	}))
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	read := openDashboardStream(ctx, t, ts)
	read()
	// Hold off the periodic refresh so only the new connections can cause
	// a reload, even if the producer's next tick takes longer than expected.
	s.stream.mu.Lock()
	s.stream.session.refreshAt = time.Now().Add(time.Minute)
	s.stream.mu.Unlock()

	for _, marker := range []string{"before-update", "after-update"} {
		b.IngestLog("task request_id=active cmd phase=codex stream=stdout text=" + marker)
		if marker == "after-update" {
			for {
				_, frame := read()
				if strings.Contains(frame, marker) {
					break
				}
			}
		}
		snapshot, frame := openDashboardStream(ctx, t, ts)()
		if len(snapshot.Repositories) != 1 || !strings.Contains(frame, marker) {
			t.Fatalf("joining reader missed current log or catalog: %s", frame)
		}
	}
	if got := scans.Load(); got != 1 {
		t.Fatalf("journal scans = %d, want one initial scan", got)
	}
}

func TestDashboardStreamOmitsCatalogOnSpacedWorkerLogs(t *testing.T) {
	t.Parallel()
	b := NewBroker()
	started := time.Now()
	var elapsed atomic.Int64
	b.now = func() time.Time { return started.Add(time.Duration(elapsed.Load())) }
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
	for i, marker := range []string{"first-spaced-log", "second-spaced-log"} {
		time.Sleep(streamDashboardInterval + streamSnapshotInterval)
		elapsed.Store(int64(time.Duration(i+1) * time.Minute))
		b.IngestLog("task request_id=active cmd phase=codex stream=stdout text=" + marker)
		_, frame := read()
		if !strings.Contains(frame, marker) || !strings.Contains(frame, `"stats":`) ||
			strings.Contains(frame, `"repositories":`) {
			t.Fatalf("expected refreshed stats and logs without catalog: %s", frame)
		}
	}
	reconnected, frame := openDashboardStream(ctx, t, ts)()
	if len(reconnected.Repositories) != 1 || reconnected.Repositories[0].Stats.TotalDurationSeconds != 120 {
		t.Fatalf("reconnect missed refreshed repository duration: %s", frame)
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
	reconnected, frame = openDashboardStream(ctx, t, ts)()
	if len(reconnected.Repositories) != 2 || len(reconnected.Tasks) != 1 ||
		reconnected.Tasks[0].Status != "completed" || reconnected.Stats.CompletedTasks != 1 {
		t.Fatalf("reconnect missed broker completion: %s", frame)
	}
}

func TestDashboardStreamReconnectReadsNewWorkflowReceipt(t *testing.T) {
	t.Parallel()

	const claimID = "00000000000000000000000000000001"
	s := NewServer("", NewBroker())
	s.Workflows = &workflow.Engine{StatePath: filepath.Join(t.TempDir(), "runtime.json")}
	s.IssueClaims = &localruntime.IssueClaimStore{Root: t.TempDir()}
	if err := s.IssueClaims.Save(localruntime.IssueClaimRecord{
		ID: claimID, Version: 2, State: "running", RequestID: "workflow-task",
		Run: config.Config{
			GitHubIssue: &config.GitHubIssueConfig{
				Repository: "example/work", Number: 1, Claim: &config.GitHubIssueClaim{ID: claimID},
			},
			Workflow: &config.WorkflowRunConfig{ID: "delivery", EventID: "activation"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.Workflows.StatePath, []byte(`{"version":2,"runs":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	snapshot, frame := openDashboardStream(ctx, t, ts)()
	if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Status != "running" {
		t.Fatalf("expected an active claim at baseline: %s", frame)
	}
	receipt := []byte(`{"version":2,"runs":[{"id":"activation","requestId":"workflow-task","status":"merged","prUrl":"https://github.com/example/work/pull/1"}]}`)
	replacement := s.Workflows.StatePath + ".new"
	if err := os.WriteFile(replacement, receipt, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, s.Workflows.StatePath); err != nil {
		t.Fatal(err)
	}
	snapshot, frame = openDashboardStream(ctx, t, ts)()
	if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Status != "merged" || snapshot.Tasks[0].PRURL == "" {
		t.Fatalf("reconnect missed the workflow merge receipt: %s", frame)
	}
}

func TestDashboardStreamKeepsCatalogWithFractionalCompletedDurations(t *testing.T) {
	t.Parallel()

	b := NewBroker()
	started := time.Now()
	attempts := make(map[string]taskAttemptState)
	for i := range 8 {
		id := fmt.Sprintf("completed-%d", i)
		attempts[id] = taskAttemptState{
			RequestID: id, Status: "completed", Repos: []string{"https://github.com/example/work"},
			StartedAt: started, UpdatedAt: started.Add(time.Duration(i+1) * 100 * time.Millisecond),
		}
	}
	encode := func(dashboard *streamDashboardPayload) *streamFrame {
		t.Helper()
		b.updateRepositoryStatsLocked(started, attempts)
		frame, err := encodeStreamFrame(Snapshot{Repositories: b.repositoriesSnapshotLocked()}, dashboard, true, json.Marshal)
		if err != nil {
			t.Fatal(err)
		}
		return frame
	}
	initial := encode(nil).dashboard
	for range 64 {
		if frame := encode(initial); frame.dashboard.catalog != initial.catalog {
			t.Fatal("unchanged completed attempts invalidated the catalog")
		}
	}
}

// Compare the shared producer with the previous per-reader full projection
// and encoding path using the same broker, on-disk journals, and SSE readers.
// One local run (before → after, 200 claim writes per sample):
//   - One reader: 1,044,722 → 281,292 SSE bytes, 1.823 → 1.787 ms mean claim update.
//   - Two readers: [1,044,742, 1,044,752] → [281,365, 281,365] SSE bytes by
//     client, 2.102 → 1.854 ms mean claim update.
//
// Reproduce with go test -count=1 -v ./internal/web -run '^TestDashboardStreamOfflineComparison$'.
func TestDashboardStreamOfflineComparison(t *testing.T) {
	const repoCount, claimCount, logCount = 408, 80, 4
	const requestID = "active-worker"
	type encodes struct{ full, updates, dashboard, catalog int64 }
	type result struct {
		bytes          []int
		scans          int64
		encodes        encodes
		claimWrites    int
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

		var scans, full, updates, dashboard, catalog atomic.Int64
		encodeCounts := func() encodes {
			return encodes{full.Load(), updates.Load(), dashboard.Load(), catalog.Load()}
		}
		load := func() issueTaskProjector {
			scans.Add(1) // Each projection scans both journals.
			return s.issueTaskProjector(nil)
		}
		marshal := func(value any) ([]byte, error) {
			switch value.(type) {
			case Snapshot:
				full.Add(1)
			case streamUpdate:
				updates.Add(1)
			case streamDashboard:
				dashboard.Add(1)
			case streamRepositories:
				catalog.Add(1)
			default:
				return nil, errors.New("unexpected stream payload type")
			}
			return json.Marshal(value)
		}
		s.stream.marshal = marshal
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
				body, err := marshal(snapshot)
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
		initialScans, initialEncodes := scans.Load(), encodeCounts()
		wantInitial := encodes{full: int64(readers)}
		if shared {
			wantInitial = encodes{updates: 1, dashboard: 1, catalog: 1}
		}
		if initialEncodes != wantInitial {
			t.Fatalf("initial encodes = %+v, want %+v", initialEncodes, wantInitial)
		}

		type claimWrites struct {
			total time.Duration
			count int
			err   error
		}
		writes := make(chan claimWrites, 1)
		writeCtx, stopWrites := context.WithCancel(ctx)
		defer stopWrites()
		// Use the same sampling window in both runs, with time for the shared
		// producer's trailing scan while claim updates are still in progress.
		writeWindow := time.NewTimer(2 * streamDashboardInterval)
		defer writeWindow.Stop()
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
		// Include the shared producer's trailing refresh in all measurements.
		for i, read := range streams {
			for !refreshed[i] {
				_, frame := read()
				measured.bytes[i] += len(frame)
				refreshed[i] = strings.Contains(frame, `"stats":`)
			}
		}
		select {
		case <-writeWindow.C:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		stopWrites()
		sample := <-writes
		if sample.err != nil || sample.count == 0 {
			t.Fatalf("claim update sampling failed after %d writes: %v", sample.count, sample.err)
		}
		measured.claimWrites = sample.count
		measured.meanClaimWrite = sample.total / time.Duration(sample.count)
		measured.scans = scans.Load() - initialScans
		finalEncodes := encodeCounts()
		measured.encodes = encodes{
			full: finalEncodes.full - initialEncodes.full, updates: finalEncodes.updates - initialEncodes.updates,
			dashboard: finalEncodes.dashboard - initialEncodes.dashboard, catalog: finalEncodes.catalog - initialEncodes.catalog,
		}
		return measured
	}

	for _, readers := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d-readers", readers), func(t *testing.T) {
			before := run(t, readers, false)
			after := run(t, readers, true)
			t.Logf("steady-state SSE bytes by client: %v -> %v; scans per journal: %d -> %d; JSON encodes: %+v -> %+v; mean claim update: %v (%d writes) -> %v (%d writes)",
				before.bytes, after.bytes, before.scans, after.scans, before.encodes, after.encodes,
				before.meanClaimWrite, before.claimWrites, after.meanClaimWrite, after.claimWrites)
			for i, size := range after.bytes {
				if size >= before.bytes[i] {
					t.Errorf("reader %d: expected fewer SSE bytes, got %d vs %d", i, size, before.bytes[i])
				}
			}
			if before.scans != int64(readers*logCount) || after.scans != 1 {
				t.Errorf("expected one full scan per old reader per update and one shared refresh, got %d -> %d", before.scans, after.scans)
			}
			if before.encodes != (encodes{full: int64(readers * logCount)}) ||
				after.encodes != (encodes{updates: logCount + 1, dashboard: 1}) {
				t.Errorf("expected shared update encodes and one dashboard encode with no catalog encode, got %+v -> %+v", before.encodes, after.encodes)
			}
		})
	}
}
