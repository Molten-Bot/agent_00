package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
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

	open := func() func() (Snapshot, string) {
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
				payload, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				var snapshot Snapshot
				if err := json.Unmarshal([]byte(payload), &snapshot); err != nil {
					t.Fatal(err)
				}
				return snapshot, payload
			}
		}
	}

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
				assertFull(snap, payload)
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
	for _, read := range []func() (Snapshot, string){first, second} {
		for {
			snap, payload := read()
			if len(snap.Tasks) != 1 || snap.Tasks[0].Status != "merged" {
				continue
			}
			assertFull(snap, payload)
			if snap.Tasks[0].Controls != (TaskControls{}) {
				t.Fatalf("merged issue retained live controls: %s", payload)
			}
			break
		}
	}
}
