package app

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/workspace"
)

func TestCodexAPIKeyExecution(t *testing.T) {
	t.Setenv("HARNESS_CODEX_AUTH_MODE", "api-key")
	oldKey := "fixture-key-before-" + rand.Text()
	newKey := "fixture-key-after-" + rand.Text()
	t.Setenv("OPENAI_API_KEY", oldKey)
	persistent := t.TempDir()
	t.Setenv("CODEX_HOME", persistent)
	authPath := filepath.Join(persistent, "auth.json")
	const login = "persistent-login-fixture"
	if err := os.WriteFile(authPath, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(persistent, "rules"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(persistent, "rules", "default.rules"), []byte("# fixture rule"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := agentruntime.MarkCodexAuthenticationRequired(persistent); err != nil {
		t.Fatal(err)
	}
	lock, err := agentruntime.AcquireCodexSession(t.Context(), persistent)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	program := filepath.Join(t.TempDir(), "fixture-codex")
	if err := os.WriteFile(program, []byte(`#!/bin/sh
set -eu
test "$1" = exec
test -z "${OPENAI_API_KEY:-}${CODEX_ACCESS_TOKEN:-}${CODEX_SQLITE_HOME:-}"
test ! -e "$CODEX_HOME/auth.json"
test "$(cat "$CODEX_HOME/rules/default.rules")" = '# fixture rule'
printf '%s\n' 'invocation-auth-fixture' > "$CODEX_HOME/auth.json"
cat > /dev/null
printf '%s\n%s\n' "$$" "$CODEX_HOME" > "$TMPDIR/started"
while [ ! -e "$TMPDIR/finish" ]; do sleep 0.01; done
case "$CODEX_API_KEY" in
    fixture-key-after-*) printf '%s\n' "$PWD";;
    *) printf 'ERROR: unexpected status 401 Unauthorized: Incorrect API key provided: %s\n' "$CODEX_API_KEY" >&2; exit 1;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	runtime, err := agentruntime.Resolve(agentruntime.HarnessCodex, program)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	type result struct {
		output execx.Result
		err    error
	}
	type task struct {
		repo, tmp string
		done      chan result
		pid, home string
	}
	var mu sync.Mutex
	var logs strings.Builder
	h := New(execx.OSRunner{})
	h.Logf = func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		fmt.Fprintf(&logs, format+"\n", args...)
	}
	h.OnCodexSessionWait = func() func() {
		t.Error("API-key tasks waited for device login")
		return func() {}
	}
	start := func(n int) []*task {
		t.Helper()
		var tasks []*task
		for i := range n {
			root := t.TempDir()
			repo := filepath.Join(root, fmt.Sprintf("repo-%d", i))
			if err := os.Mkdir(repo, 0o700); err != nil {
				t.Fatal(err)
			}
			env, err := prepareAgentIOEnv(root, os.Environ())
			if err != nil {
				t.Fatal(err)
			}
			task := &task{repo: repo, tmp: envValue(env, "TMPDIR"), done: make(chan result, 1)}
			tasks = append(tasks, task)
			go func() {
				invocation := newAgentInvocationLogMetadata(runtime, "implementation", 1, repo, "", "")
				output, err := h.runCodexWithHeartbeat(ctx, runtime, repo, "fixture", codexRunOptions{WorkspaceDir: root, Env: env}, invocation)
				task.done <- result{output, err}
			}()
		}
		pids, homes := map[string]bool{}, map[string]bool{}
		for _, task := range tasks {
			for task.home == "" {
				select {
				case <-ctx.Done():
					t.Fatal("Codex fixtures did not overlap")
				case result := <-task.done:
					t.Fatalf("fixture exited before barrier: %v", result.err)
				case <-time.After(10 * time.Millisecond):
				}
				fields := strings.Fields(readFixtureMarker(t, filepath.Join(task.tmp, "started")))
				if len(fields) == 2 {
					task.pid, task.home = fields[0], fields[1]
				}
			}
			if pids[task.pid] || homes[task.home] || task.home == persistent {
				t.Fatal("fixtures shared process or invocation state")
			}
			wantParent := filepath.Join(filepath.Dir(task.repo), workspace.AgentIODirName, "config")
			if filepath.Dir(task.home) != wantParent {
				t.Fatalf("invocation home = %q, want a private directory under %q", task.home, wantParent)
			}
			pids[task.pid], homes[task.home] = true, true
		}
		t.Logf("Observed %d Codex fixture children at the same barrier", len(tasks))
		return tasks
	}
	finish := func(tasks []*task, wantErr error) {
		t.Helper()
		for _, task := range tasks {
			if err := os.WriteFile(filepath.Join(task.tmp, "finish"), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, task := range tasks {
			result := <-task.done
			if !errors.Is(result.err, wantErr) {
				t.Fatalf("fixture error = %v, want %v", result.err, wantErr)
			}
			if wantErr == nil && strings.TrimSpace(result.output.Stdout) != task.repo {
				t.Fatal("output associated with the wrong checkout")
			}
			if _, err := os.Stat(task.home); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invocation home survived exit: %v", err)
			}
		}
	}
	expiring := start(2)
	t.Setenv("OPENAI_API_KEY", newKey)
	finish(expiring, agentruntime.ErrCodexAPIKeyRejected)
	if err := agentruntime.CheckCodexAPIKey(); err != nil {
		t.Fatalf("old child rejected the new credential generation: %v", err)
	}
	finish(start(3), nil)
	t.Setenv("OPENAI_API_KEY", oldKey)
	if err := agentruntime.CheckCodexAPIKey(); !errors.Is(err, agentruntime.ErrCodexAPIKeyRejected) {
		t.Fatalf("expired key status = %v", err)
	}
	if data, err := os.ReadFile(authPath); err != nil || string(data) != login {
		t.Fatal("API-key tasks changed the persistent login")
	}
	mu.Lock()
	defer mu.Unlock()
	for line := range strings.Lines(logs.String()) {
		if _, encoded, ok := strings.Cut(line, " b64="); ok {
			decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
			if err != nil {
				t.Fatal(err)
			}
			line += string(decoded)
		}
		if strings.Contains(line, "fixture-key-") {
			t.Fatal("credential leaked to logs")
		}
	}
	if !strings.Contains(logs.String(), "auth_mode=api-key active_codex=3") {
		t.Fatal("active execution telemetry did not record three overlapping invocations")
	}
}

func readFixtureMarker(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}
