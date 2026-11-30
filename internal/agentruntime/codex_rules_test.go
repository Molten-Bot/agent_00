package agentruntime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

type policyCheckRunner func(context.Context, execx.Command) (execx.Result, error)

func (f policyCheckRunner) Run(ctx context.Context, cmd execx.Command) (execx.Result, error) {
	return f(ctx, cmd)
}

func TestCheckApprovalPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, filename, contents string
		help                     execx.Result
		helpErr                  error
		wantCalls                int
		wantError                string
	}{
		{
			name: "valid", filename: "default.rules",
			contents:  "prefix_rule(pattern=[\"git\"], decision=\"prompt\")\n",
			help:      execx.Result{Stdout: "Usage: codex execpolicy check --rules <PATH> <COMMAND>..."},
			wantCalls: 2,
		},
		{
			name: "older CLI", filename: "default.rules",
			contents:  "prefix_rule(pattern=[\"git\"], decision=\n",
			help:      execx.Result{Stderr: "error: unrecognized subcommand 'execpolicy'"},
			helpErr:   errors.New("exit status 2"),
			wantCalls: 1,
		},
		{
			name: "top-level help", filename: "default.rules",
			contents:  "prefix_rule(pattern=[\"git\"], decision=\n",
			help:      execx.Result{Stdout: "Usage: codex [OPTIONS] [PROMPT]"},
			wantCalls: 1,
		},
		{
			name: "corrupt", filename: "default.rules",
			contents: "# Policy\n\n\x00\x00\n# Private policy content\n", wantError: ":3 contains a NUL byte",
		},
		{name: "backup ignored", filename: "default.rules.backup", contents: "\x00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("CODEX_HOME", home)
			dir := filepath.Join(home, "rules")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, tc.filename)
			if err := os.WriteFile(path, []byte(tc.contents), 0600); err != nil {
				t.Fatal(err)
			}
			calls := 0
			runner := policyCheckRunner(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				calls++
				if _, ok := ctx.Deadline(); !ok {
					t.Fatal("unbounded policy check")
				}
				if slices.Equal(cmd.Args, []string{"execpolicy", "check", "--help"}) {
					return tc.help, tc.helpErr
				}
				if !slices.Equal(cmd.Args, []string{"execpolicy", "check", "--rules", path, "--", "agent00-policy-validation"}) {
					t.Fatalf("unexpected policy validation command: %v", cmd.Args)
				}
				return execx.Result{}, nil
			})
			err := Default().CheckApprovalPolicy(t.Context(), runner)
			if (err != nil) != (tc.wantError != "") {
				t.Fatalf("CheckApprovalPolicy() = %v", err)
			}
			if err != nil && (!strings.Contains(err.Error(), path+tc.wantError) || strings.Contains(err.Error(), "Private policy content")) {
				t.Fatalf("error must identify line without leaking rules: %v", err)
			}
			if calls != tc.wantCalls {
				t.Fatalf("validator calls = %d, want %d", calls, tc.wantCalls)
			}
			data, err := os.ReadFile(path)
			if err != nil || string(data) != tc.contents {
				t.Fatal("policy was modified", err)
			}
		})
	}
}

func TestCheckApprovalPolicyMissingAndUnreadable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	if err := Default().CheckApprovalPolicy(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "rules"), []byte("not a directory"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := Default().CheckApprovalPolicy(t.Context(), nil); err == nil {
		t.Fatal("invalid policy directory accepted")
	}
}
