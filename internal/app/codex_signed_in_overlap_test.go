package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/execx"
)

func TestSignedInFixtureOverlap(t *testing.T) {
	source := os.Getenv("HARNESS_TEST_FIXTURE_REPO")
	if source == "" {
		t.Skip("requires a disposable checkout")
	}
	home := os.Getenv("HARNESS_TEST_CODEX_HOME")
	if home == "" {
		t.Fatal("HARNESS_TEST_CODEX_HOME must name a signed-in test profile")
	}
	t.Setenv("CODEX_HOME", home)
	ctx, cancel := context.WithTimeout(agentruntime.WithCodexWorkers(t.Context(), 4), 5*time.Minute)
	defer cancel()
	var wg sync.WaitGroup
	var concurrent atomic.Bool
	defer wg.Wait()
	for i := range 4 {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		if err := exec.Command("git", "clone", "--quiet", "--local", source, repo).Run(); err != nil {
			t.Fatal(err)
		}
		env, err := prepareAgentIOEnv(root, os.Environ())
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := New(execx.OSRunner{})
			h.Logf = func(format string, args ...any) {
				line := fmt.Sprintf(format, args...)
				if strings.Contains(line, "event=codex_execution status=start") && strings.Contains(line, "active_codex=4") {
					concurrent.Store(true)
				}
				if strings.HasPrefix(format, "event=codex_execution") || strings.Contains(line, "resolve_task_model") {
					t.Logf("%s worker=%d %s", time.Now().UTC().Format(time.RFC3339Nano), i, line)
				}
			}
			opts := codexRunOptions{Env: env, WorkspaceDir: root}
			mode := "implementation"
			prompt := "Create docs/overlap-fixture.txt containing exactly VERIFIED and a newline. Use a shell command to verify its content. Do not commit or push."
			if i == 3 {
				mode = "review"
				opts.DisallowedTools = []string{"Write", "Edit"}
				if err := os.WriteFile(filepath.Join(repo, "docs/overlap-fixture.txt"), []byte("PENDING\n"), 0600); err != nil {
					t.Error(err)
					return
				}
				prompt = "Review docs/overlap-fixture.txt. Read it with a shell tool. If the first line is PENDING, report the finding and recommend VERIFIED. Leave the checkout unchanged."
			}
			h.resolveTaskModel = h.lazyTaskModel(agentruntime.Default(), repo, opts, "easy", mode, "resolve_task_model")
			r, err := h.runCodexWithHeartbeat(ctx, agentruntime.Default(), repo, prompt, opts, agentInvocationLogMetadata{Mode: mode})
			if err != nil {
				t.Errorf("worker %d: %s", i, err)
				return
			}
			content, err := os.ReadFile(filepath.Join(repo, "docs/overlap-fixture.txt"))
			if err != nil || (i != 3 && string(content) != "VERIFIED\n") || (i == 3 && (string(content) != "PENDING\n" || !strings.Contains(r.Stdout, "VERIFIED"))) {
				t.Errorf("worker %d fixture verification failed", i)
			}
		}()
	}
	wg.Wait()
	if !concurrent.Load() {
		t.Fatal("four real agent commands did not overlap")
	}
}
