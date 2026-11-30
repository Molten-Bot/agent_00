package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

func TestRunRejectsCorruptCodexRulesBeforeExternalCommands(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := os.Mkdir(filepath.Join(home, "rules"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "rules", "default.rules"), []byte("# policy\n\x00"), 0600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{t: t}
	h := New(runner)
	result := h.Run(context.Background(), sampleConfig())
	if result.ExitCode != ExitPreflight || result.Err == nil || !strings.Contains(result.Err.Error(), "NUL byte") {
		t.Fatalf("expected preflight corruption failure: %+v", result)
	}
	if len(runner.calls) != 0 {
		t.Fatal("corrupt policy reached external commands")
	}
}

func TestRunRejectsMalformedCodexRulesBeforeWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	dir := filepath.Join(home, "rules")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "default.rules")
	const malformed = "prefix_rule(pattern=[\"private-command\"], decision=\n"
	if err := os.WriteFile(path, []byte(malformed), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := sampleConfig()
	cfg.AgentCommand = "custom-codex"
	runner := &fakeRunner{t: t, exps: []expectedRun{
		{
			cmd: execx.Command{Name: cfg.AgentCommand, Args: []string{"execpolicy", "check", "--help"}},
			res: execx.Result{Stdout: "Usage: codex execpolicy check --rules <PATH> <COMMAND>..."},
		},
		{
			cmd: execx.Command{Name: cfg.AgentCommand, Args: []string{"execpolicy", "check", "--rules", path, "--", "agent00-policy-validation"}},
			res: execx.Result{Stderr: "Parse error on private-command"},
			err: errors.New("execpolicy parse error"),
		},
	}}
	result := New(runner).Run(t.Context(), cfg)
	if result.ExitCode != ExitPreflight || result.WorkspaceDir != "" || result.Err == nil {
		t.Fatalf("expected policy preflight failure: %+v", result)
	}
	if message := result.Err.Error(); !strings.Contains(message, path) || !strings.Contains(message, "fix or restore") || strings.Contains(message, "private-command") {
		t.Fatalf("expected actionable diagnostic without policy contents: %s", message)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != malformed {
		t.Fatalf("policy changed: %v", err)
	}
}
