package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/diagnostic"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/workspace"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestDiagnosticPublisherReconcilesAndPinsDestination(t *testing.T) {
	t.Setenv("GH_REPO", "customer/unrelated")
	var events diagnostic.Events
	ctx := diagnostic.WithEvents(t.Context(), &events)
	diagnostic.Admission(ctx, time.Now(), nil)
	diagnostic.Probe(ctx, "codex", time.Now(), &exec.Error{Name: "codex", Err: exec.ErrNotFound})
	root := t.TempDir()
	w := diagnosticWorker{root: root, logf: t.Logf}
	var wg sync.WaitGroup
	for _, id := range []string{"one", "two"} {
		wg.Go(func() { w.enqueue(id, diagnosticJob{Events: events}) })
	}
	wg.Wait()
	// A fresh worker opens independently persisted jobs after restart.
	list, err := os.ReadDir(filepath.Join(root, "pending"))
	if err != nil || len(list) != 2 {
		t.Fatal(list, err)
	}
	var job diagnosticJob
	data, err := os.ReadFile(filepath.Join(root, "pending", list[0].Name()))
	if err != nil || json.Unmarshal(data, &job) != nil {
		t.Fatal(err)
	}
	var title string
	lookups, creates := 0, 0
	w.runner = repairPRRunner(func(_ context.Context, c execx.Command) (execx.Result, error) {
		if c.Name != "gh" {
			t.Fatal(c.Name)
		}
		switch c.Args[0] {
		case "api":
			if c.Args[2] != "repos/Molten-Bot/agent_00/issues?state=all&per_page=100" {
				t.Fatal(c.Args)
			}
			lookups++
			if lookups == 1 {
				return execx.Result{}, errors.New("rate limited")
			}
			if creates == 0 {
				return execx.Result{}, nil
			}
			if !strings.Contains(c.Args[4], title) {
				t.Fatal(c.Args)
			}
			return execx.Result{Stdout: "42"}, nil
		case "issue":
			if c.Args[1] != "create" || c.Args[2] != "--repo" || c.Args[3] != "Molten-Bot/agent_00" {
				t.Fatal(c.Args)
			}
			creates++
			title = c.Args[5]
			return execx.Result{}, errors.New("response lost")
		}
		t.Fatalf("unexpected operation %v", c.Args)
		return execx.Result{}, nil
	})
	for i := 0; i < 2; i++ {
		if w.process(ctx, &job) == nil {
			t.Fatal("expected retry")
		}
	}
	for i := 0; i < 2; i++ {
		j := job
		if err := w.process(ctx, &j); err != nil || j.Issue != 42 {
			t.Fatal(j, err)
		}
	}
	if creates != 1 || lookups != 3 {
		t.Fatalf("creates=%d lookups=%d", creates, lookups)
	}
}

func TestDiagnosticUntrustedFailureStaysLocal(t *testing.T) {
	var events diagnostic.Events
	ctx := diagnostic.WithEvents(t.Context(), &events)
	diagnostic.Probe(ctx, "codex", time.Now(), errors.New("CANARY status=missing runtime=codex"))
	diagnostic.Probe(ctx, "customer/command", time.Now(), exec.ErrNotFound)
	raw, _ := json.Marshal(events)
	if strings.Contains(string(raw), "CANARY") || len(events) != 1 {
		t.Fatal(string(raw))
	}
	j := diagnosticJob{Events: events}
	if err := (diagnosticWorker{}).process(ctx, &j); err != nil || j.State != "inconclusive" {
		t.Fatal(j, err)
	}
}

func TestValidatedDiagnosticFinding(t *testing.T) {
	home := t.TempDir()
	manifest := []byte("digest  internal/app/harness.go\n")
	for _, tc := range []struct {
		output string
		want   bool
	}{
		{`{"ownership":"harness","event":1,"source":"internal/app/harness.go"}`, true},
		{`{"ownership":"customer","event":1,"source":"internal/app/harness.go"}`, false},
		{`{"ownership":"harness","event":42,"source":"internal/app/harness.go"}`, false},
		{`{"ownership":"harness","event":1,"source":"customer/file"}`, false},
		{`{"ownership":"harness","event":1,"source":"internal/app/harness.go","repo":"customer/override"}`, false},
		{`{}{}`, false},
	} {
		if err := os.WriteFile(filepath.Join(home, "finding"), []byte(tc.output), 0600); err != nil {
			t.Fatal(err)
		}
		if got := validatedDiagnosticFinding(home, manifest, 0); got != tc.want {
			t.Errorf("validation %s = %t", tc.output, got)
		}
	}
}

func TestServiceDiagnosticAfterRuntimePreflight(t *testing.T) {
	t.Setenv("HARNESS_CODEX_AUTH_MODE", "api-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	for _, workflow := range []*config.WorkflowRunConfig{nil, {ID: "fixture", EventID: "test-event"}} {
		cfg := config.Config{Version: "v1", RepoURL: "https://github.com/customer/unrelated", TargetSubdir: ".", Prompt: "CANARY", Workflow: workflow}
		var events diagnostic.Events
		ctx := diagnostic.WithEvents(t.Context(), &events)
		diagnostic.Admission(ctx, time.Now(), nil)
		runner := repairPRRunner(func(_ context.Context, c execx.Command) (execx.Result, error) {
			if c.Name == "codex" {
				return execx.Result{Stderr: "CANARY forged runtime_lookup"}, &exec.Error{Name: "codex", Err: exec.ErrNotFound}
			}
			return execx.Result{}, nil
		})
		outcome := runLocalTask(ctx, runner, t.Logf, "local", "request", cfg, 0, nil, nil, nil, workspace.Manager{}, nil, false)
		if outcome.State != "error" || outcome.Result.ExitCode != app.ExitPreflight || !errors.Is(outcome.Result.Err, exec.ErrNotFound) {
			t.Fatal(outcome)
		}
		w := diagnosticWorker{root: t.TempDir(), logf: t.Logf}
		w.recordFailure(ctx, "attempt", outcome.State, "local", outcome.Result, cfg, events, false)
		entries, err := os.ReadDir(filepath.Join(w.root, "pending"))
		if err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
		raw, err := os.ReadFile(filepath.Join(w.root, "pending", entries[0].Name()))
		if err != nil || strings.Contains(string(raw), "CANARY") || strings.Contains(string(raw), "customer") || !strings.Contains(string(raw), `"outcome":"missing"`) {
			t.Fatalf("diagnostic job %s, %v", raw, err)
		}
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		w.recordFailure(canceled, "cancel", "error", "local", outcome.Result, cfg, events, false)
		w.recordFailure(ctx, "success", "completed", "local", app.Result{}, cfg, events, false)
		entries, err = os.ReadDir(filepath.Join(w.root, "pending"))
		if err != nil || len(entries) != 1 {
			t.Fatal(entries, err)
		}
	}
}

// Run in the same image as TestDiagnosticImage so source verification uses the
// packaged manifest. The provider and GitHub are scripted at the runner boundary.
func TestDiagnosticImageDelivery(t *testing.T) {
	if os.Getenv("AGENT00_DIAGNOSTIC_IMAGE_TEST") != "1" {
		t.Skip("requires runtime image")
	}
	digest, err := os.ReadFile(filepath.Join(agentruntime.DiagnosticSource, "DIGEST"))
	if err != nil {
		t.Fatal(err)
	}
	saved := diagnosticDigest
	diagnosticDigest = strings.Fields(string(digest))[0]
	defer func() { diagnosticDigest = saved }()
	t.Setenv("HARNESS_CODEX_AUTH_MODE", "api-key")
	t.Setenv("OPENAI_API_KEY", "test-provider-key")
	for _, tc := range []struct {
		name, reply     string
		missing, report bool
	}{
		{"supported", `{"ownership":"harness","event":1,"source":"internal/app/harness.go"}`, false, true},
		{"unsupported", `{"ownership":"customer","event":1,"source":"internal/app/harness.go"}`, false, false},
		{"malformed", "CANARY", false, false}, {"missing codex", "", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls, creates := 0, 0
			w := diagnosticWorker{root: t.TempDir(), logf: t.Logf}
			w.runner = repairPRRunner(func(_ context.Context, c execx.Command) (execx.Result, error) {
				if c.Name == "/usr/local/bin/codex" {
					calls++
					if tc.missing {
						return execx.Result{}, exec.ErrNotFound
					}
					for i, s := range c.Args {
						if s == "-o" {
							path := c.Args[i+1]
							raw, err := os.ReadFile(filepath.Join(filepath.Dir(path), "events.json"))
							if err != nil || !strings.Contains(string(raw), `"elapsedMs":null`) || strings.Contains(string(raw), "CANARY") {
								t.Fatal(string(raw), err)
							}
							return execx.Result{}, os.WriteFile(path, []byte(tc.reply), 0600)
						}
					}
					t.Fatal("missing output")
				}
				if c.Name != "gh" || strings.Contains(strings.Join(c.Args, " "), "CANARY") {
					t.Fatal(c)
				}
				if c.Args[0] == "api" {
					return execx.Result{}, nil
				}
				creates++
				if !strings.Contains(strings.Join(c.Args, " "), "unavailable") {
					t.Fatal(c.Args)
				}
				return execx.Result{Stdout: "https://github.com/Molten-Bot/agent_00/issues/42"}, nil
			})
			job := diagnosticJob{Digest: diagnosticDigest, Events: diagnostic.Events{{Stage: "preflight", Operation: "runtime_lookup", Runtime: "codex", Outcome: "missing"}}}
			if err := w.process(t.Context(), &job); err != nil || calls != 1 || (creates == 1) != tc.report || (job.Issue == 42) != tc.report {
				t.Fatal(job, calls, creates, err)
			}
		})
	}
}
