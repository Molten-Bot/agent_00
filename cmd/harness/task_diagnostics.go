package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/restart"
)

const diagnosticRepo = "Molten-Bot/agent_00"
const diagnosticPrefix = "[Harness diagnostic] "

var diagnosticDigest string // embedded from the build-stage manifest

type diagnosticJob struct {
	Events  diagnostic.Events
	Timeout bool
	Claim   string
	Attempt int
	Digest  string
	State   string
	Issue   int
	Retries int
	Next    time.Time
}
type diagnosticWorker struct {
	drain  *restart.Drain
	root   string
	runner execx.Runner
	claims *localruntime.IssueClaimStore
	logf   func(string, ...any)
}

func saveRuntimeJSON(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// Called after task controls, the workspace lease and claim receipt are released.
func (w diagnosticWorker) recordFailure(ctx context.Context, attempt, state, source string, result app.Result, cfg config.Config, events diagnostic.Events, claimed bool) {
	if state != "error" || ctx.Err() != nil || result.Err == nil || result.PRAlreadyMerged || source == failureFollowUpSource || source == noChangesEscalationSource {
		return
	}
	job := diagnosticJob{Events: events}
	if item := cfg.GitHubIssue; item != nil {
		if strings.EqualFold(item.Repository, diagnosticRepo) && strings.HasPrefix(item.Title, diagnosticPrefix) {
			return
		}
		if claimed && item.Claim != nil {
			job.Claim = item.Claim.ID
			job.Attempt = item.Claim.Attempt
		}
	}
	w.enqueue(attempt, job)
}

// Timeout receipts can be replayed by claim recovery after a restart.
var timeoutDiagnosticMu sync.Mutex

func (w diagnosticWorker) recordTimeout(id string, claim localruntime.IssueClaimRecord, events diagnostic.Events) error {
	if len(claim.TimeoutEvents) != 0 {
		events = claim.TimeoutEvents
	}
	if issue := claim.Run.GitHubIssue; issue != nil && strings.EqualFold(issue.Repository, diagnosticRepo) &&
		strings.HasPrefix(issue.Title, diagnosticPrefix) {
		return nil
	}
	timeoutDiagnosticMu.Lock()
	defer timeoutDiagnosticMu.Unlock()
	name := fmt.Sprintf("%x.json", sha256.Sum256([]byte(id)))
	// Check pending first. The worker moves it atomically to finished.
	for _, dir := range []string{"pending", "finished"} {
		if _, err := os.Stat(filepath.Join(w.root, dir, name)); !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return saveRuntimeJSON(filepath.Join(w.root, "pending", name), diagnosticJob{
		Claim: claim.ID, Timeout: true, Digest: diagnosticDigest,
		Events: append(events, diagnostic.Event{Attempt: 1, Stage: "task", Operation: "task_deadline", Outcome: "expired"}),
	})
}

func (w diagnosticWorker) enqueue(id string, j diagnosticJob) {
	path := filepath.Join(w.root, "pending", fmt.Sprintf("%x.json", sha256.Sum256([]byte(id))))
	j.Digest = diagnosticDigest
	if err := saveRuntimeJSON(path, j); err != nil {
		w.logf("diagnostic status=error operation=enqueue")
	}
}
func (w diagnosticWorker) run(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		entries, err := os.ReadDir(filepath.Join(w.root, "pending"))
		if err != nil && !os.IsNotExist(err) {
			w.logf("diagnostic status=error operation=list")
		}
		for _, entry := range entries {
			if ctx.Err() != nil {
				return
			}
			if filepath.Ext(entry.Name()) != ".json" {
				continue
			}
			path := filepath.Join(w.root, "pending", entry.Name())
			var j diagnosticJob
			data, err := os.ReadFile(path)
			if err != nil || json.Unmarshal(data, &j) != nil || time.Now().Before(j.Next) {
				continue
			}
			finish := w.drain.Begin("diagnostic")
			if finish == nil {
				break
			}
			timed, cancel := context.WithTimeout(ctx, 2*time.Minute)
			err = w.process(timed, &j)
			cancel()
			if ctx.Err() != nil {
				finish()
				return
			}
			if err != nil {
				j.Retries++
				j.Next = time.Now().Add(time.Minute << min(j.Retries, 8))
			}
			if err = saveRuntimeJSON(path, j); err == nil && j.State != "" {
				done := filepath.Join(w.root, "finished")
				if err = os.MkdirAll(done, 0700); err == nil {
					err = os.Rename(path, filepath.Join(done, entry.Name()))
				}
			}
			if err != nil {
				w.logf("diagnostic status=error operation=persist")
			}
			finish()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w diagnosticWorker) process(ctx context.Context, j *diagnosticJob) error {
	if j.State != "" {
		return nil
	}
	if j.Claim != "" {
		r, err := w.claims.Load(j.Claim)
		if os.IsNotExist(err) {
			j.State = "superseded"
			return nil
		}
		if err != nil {
			return err
		}
		if r.Fulfilled() || r.PRMerged() || r.PRAlreadyMerged || r.Outcome == "completed" ||
			(j.Timeout && r.TimeoutReason == "") ||
			(!j.Timeout && (r.Control != "" || r.Outcome == "stopped" || r.Run.GitHubIssue == nil ||
				r.Run.GitHubIssue.Claim == nil || r.Run.GitHubIssue.Claim.Attempt != j.Attempt)) {
			j.State = "superseded"
			return nil
		}
		if r.State != "blocked" {
			j.Next = time.Now().Add(time.Minute)
			return nil
		}
	}
	index := -1
	for i, e := range j.Events {
		if e.Outcome != "ok" {
			if e.Stage == "preflight" && e.Operation == "runtime_lookup" && e.Outcome == "missing" && (e.Runtime == "codex" || e.Runtime == "claude" || e.Runtime == "gh" || e.Runtime == "git") {
				index = i
			}
			break
		}
	}
	supported, err := w.diagnose(ctx, j, index)
	if err != nil {
		return err
	}
	if !supported || index < 0 {
		j.State = "inconclusive"
		return nil
	}
	issue, err := w.publish(ctx, j.Events, index)
	if err != nil {
		return err
	}
	j.Issue = issue
	j.State = "reported"
	return nil
}

func (w diagnosticWorker) diagnose(ctx context.Context, j *diagnosticJob, index int) (bool, error) {
	// Direct trusted observations can use the fixed template when no matching image is available.
	if diagnosticDigest == "" || j.Digest != diagnosticDigest {
		return index >= 0, nil
	}
	manifest, err := os.ReadFile(filepath.Join(agentruntime.DiagnosticSource, "SHA256SUMS"))
	if err != nil || fmt.Sprintf("%x", sha256.Sum256(manifest)) != diagnosticDigest {
		return index >= 0, nil
	}
	home, err := os.MkdirTemp("", "agent00-diagnosis-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(home)
	log := filepath.Join(home, "events.json")
	if err = saveRuntimeJSON(log, j.Events); err != nil {
		return false, err
	}
	cmd := agentruntime.DiagnosticCodex(home, log)
	if err = agentruntime.PrepareDiagnosticAuth(&cmd, home); err != nil {
		return index >= 0, nil
	}
	if _, err = w.runner.Run(ctx, cmd); err != nil {
		return index >= 0, nil
	}
	return validatedDiagnosticFinding(home, manifest, index), nil
}

func validatedDiagnosticFinding(home string, manifest []byte, index int) bool {
	output, err := os.Open(filepath.Join(home, "finding"))
	if err != nil {
		return false
	}
	defer output.Close()
	data, err := io.ReadAll(io.LimitReader(output, 4097))
	if err != nil || len(data) > 4096 {
		return false
	}
	var finding struct {
		Ownership string
		Event     int
		Source    string
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&finding) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return false
	}
	return index >= 0 && finding.Ownership == "harness" && finding.Event == index+1 && finding.Source == "internal/app/harness.go" && strings.Contains(string(manifest), "  internal/app/harness.go\n")
}

func (w diagnosticWorker) publish(ctx context.Context, events diagnostic.Events, index int) (int, error) {
	e := events[index]
	title := diagnosticPrefix + "Required " + e.Runtime + " executable missing during preflight"
	receipt := filepath.Join(w.root, "receipts", e.Runtime+".json")
	var number int
	if data, err := os.ReadFile(receipt); err == nil && json.Unmarshal(data, &number) == nil && number > 0 {
		return number, nil
	}
	gh := func(args ...string) (string, error) {
		res, err := w.runner.Run(ctx, execx.Command{Name: "gh", Args: args, OmitFailureDetails: true})
		return strings.TrimSpace(res.Stdout), err
	}
	// The issues collection includes closed issues immediately. Search uses a
	// separately indexed view and can miss a create whose response was lost.
	found, err := gh("api", "--paginate", "repos/"+diagnosticRepo+"/issues?state=all&per_page=100", "--jq",
		".[] | select(.pull_request == null and .title == "+strconv.Quote(title)+") | .number", "--hostname", "github.com")
	if err != nil {
		return 0, err
	}
	if found != "" {
		first, _, _ := strings.Cut(found, "\n")
		number, err = strconv.Atoi(first)
		if err != nil || number < 1 {
			return 0, errors.New("invalid reconciled issue receipt")
		}
	}
	if number == 0 {
		duration := "unavailable"
		for _, ev := range events[:index] {
			if ev.Operation == "workspace_admission" && ev.Milliseconds != nil {
				duration = fmt.Sprintf("%d ms", *ev.Milliseconds)
			}
		}
		probeDuration := "unavailable"
		if e.Milliseconds != nil {
			probeDuration = fmt.Sprintf("%d ms", *e.Milliseconds)
		}
		body := fmt.Sprintf("Preflight could not resolve the required %s executable on PATH. The subprocess lookup returned executable-not-found. Queue and workspace admission duration: %s. Runtime lookup duration: %s. Trusted event %d, source `internal/app/harness.go`.\n\nVerify by running the packaged harness preflight as the runtime user and confirming that the executable starts.", e.Runtime, duration, probeDuration, index+1)
		url, err := gh("issue", "create", "--repo", diagnosticRepo, "--title", title, "--body", body)
		if err != nil {
			return 0, err
		}
		suffix, ok := strings.CutPrefix(url, "https://github.com/"+diagnosticRepo+"/issues/")
		number, err = strconv.Atoi(suffix)
		if !ok || err != nil || number <= 0 {
			return 0, errors.New("invalid issue receipt")
		}
	}
	return number, saveRuntimeJSON(receipt, number)
}
