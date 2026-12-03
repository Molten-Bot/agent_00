package web

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
)

func openStreamReader(t testing.TB, url string) *bufio.Reader {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return bufio.NewReader(resp.Body)
}

func readStreamFrame(t testing.TB, reader *bufio.Reader) (Snapshot, int) {
	t.Helper()
	line, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	var snapshot Snapshot
	if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &snapshot); err != nil {
		t.Fatal(err)
	}
	if end, err := reader.ReadString('\n'); err != nil || end != "\n" {
		t.Fatalf("frame terminator %q, %v", end, err)
	}
	return snapshot, len(line) + 1
}

func TestStreamSharesProjectionAndPreservesTaskState(t *testing.T) {
	s := NewServer("", NewBroker())
	s.Broker.SetGitHubRepositories([]GitHubRepo{{FullName: "example/project"}})
	s.Broker.IngestLog("dispatch status=start request_id=worker")
	var stopped atomic.Bool
	s.ResolveTaskControls = func(string) TaskControls { return TaskControls{Stop: !stopped.Load()} }
	server := httptest.NewServer(s.Handler())
	t.Cleanup(server.Close)
	url := server.URL + "/api/stream"
	dashboard := openStreamReader(t, url+"?catalog=initial")
	legacy := openStreamReader(t, url)
	for _, reader := range []*bufio.Reader{dashboard, legacy} {
		frame, _ := readStreamFrame(t, reader)
		if len(frame.Repositories) != 1 || len(frame.Tasks) != 1 || !frame.Tasks[0].Controls.Stop {
			t.Fatalf("incomplete initial frame: %+v", frame)
		}
	}
	stopped.Store(true)
	s.Broker.IngestLog("dispatch status=completed request_id=worker")
	update, _ := readStreamFrame(t, dashboard)
	full, _ := readStreamFrame(t, legacy)
	if update.GeneratedAt != full.GeneratedAt || len(update.Repositories) != 0 || len(full.Repositories) != 1 || len(update.Tasks) != 1 || update.Tasks[0].Controls.Stop || update.Tasks[0].Status != "completed" {
		t.Fatalf("unexpected update %+v, full %+v", update, full)
	}
	reconnected, _ := readStreamFrame(t, openStreamReader(t, url+"?catalog=initial"))
	if len(reconnected.Repositories) != 1 || len(reconnected.Tasks) != 1 || reconnected.Tasks[0].Status != "completed" {
		t.Fatalf("incomplete reconnect: %+v", reconnected)
	}
}

// Run with -benchtime=30x. Each iteration delivers one worker log to both
// readers while a third goroutine updates a retained claim on disk.
func BenchmarkDashboardStream(b *testing.B) {
	s := NewServer("", NewBroker())
	s.IssueClaims = &localruntime.IssueClaimStore{Root: b.TempDir()}
	for i := 1; i <= 128; i++ {
		id := fmt.Sprintf("%032x", i)
		record := localruntime.IssueClaimRecord{
			ID: id, RequestID: fmt.Sprintf("claim-%d", i), State: "queued",
			Run: config.Config{GitHubIssue: &config.GitHubIssueConfig{
				Repository: "example/project", Number: i,
				Claim: &config.GitHubIssueClaim{ID: id},
			}},
		}
		if err := s.IssueClaims.Save(record); err != nil {
			b.Fatal(err)
		}
	}
	var repos []GitHubRepo
	for i := range 408 {
		repos = append(repos, GitHubRepo{FullName: fmt.Sprintf("example/project-%d", i)})
	}
	s.Broker.SetGitHubRepositories(repos)
	s.Broker.IngestLog("dispatch status=start request_id=worker")
	// The sentinel task is visited once per projection, which calls List once.
	var projections atomic.Int64
	s.ResolveTaskControls = func(id string) TaskControls {
		if id == "worker" {
			projections.Add(1)
		}
		return TaskControls{}
	}
	server := httptest.NewServer(s.Handler())
	b.Cleanup(server.Close)
	var readers []*bufio.Reader
	for range 2 {
		reader := openStreamReader(b, server.URL+"/api/stream?catalog=initial")
		readStreamFrame(b, reader)
		readers = append(readers, reader)
	}
	ctx, cancel := context.WithCancel(b.Context())
	defer cancel()
	latencies := make(chan []time.Duration, 1)
	go func() {
		var samples []time.Duration
		ticker := time.NewTicker(2 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				latencies <- samples
				return
			case <-ticker.C:
				start := time.Now()
				err := s.IssueClaims.Update("00000000000000000000000000000001", func(r *localruntime.IssueClaimRecord) error {
					r.Step = "review"
					return nil
				})
				if err != nil {
					b.Error(err)
					latencies <- samples
					return
				}
				samples = append(samples, time.Since(start))
			}
		}
	}()
	startCount := projections.Load()
	totalBytes := 0
	b.ResetTimer()
	for i := range b.N {
		s.Broker.IngestLog(fmt.Sprintf("task request_id=worker stage=codex status=running elapsed_s=%d", i))
		for _, reader := range readers {
			_, n := readStreamFrame(b, reader)
			totalBytes += n
		}
	}
	b.StopTimer()
	cancel()
	samples := <-latencies
	slices.Sort(samples)
	if len(samples) > 0 {
		b.ReportMetric(float64(samples[(len(samples)-1)*95/100].Microseconds()), "us/claim-update-p95")
	}
	b.ReportMetric(float64(totalBytes)/float64(2*b.N), "bytes/client-update")
	b.ReportMetric(float64(projections.Load()-startCount)/float64(b.N), "scans/update")
}
