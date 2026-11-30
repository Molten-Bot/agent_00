package agentruntime

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

// CheckApprovalPolicy checks managed Codex rules before admitting tasks.
// Older CLIs still get the filesystem corruption check.
func (r Runtime) CheckApprovalPolicy(ctx context.Context, runner execx.Runner) error {
	if r.Harness != HarnessCodex {
		return nil
	}
	home, err := CodexHome(nil)
	if err != nil {
		return err
	}
	dir := filepath.Join(home, "rules")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Codex policy directory: %w", err)
	}
	var paths []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rules") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read Codex policy file: %w", err)
		}
		if offset := bytes.IndexByte(data, 0); offset >= 0 {
			line := bytes.Count(data[:offset], []byte{'\n'}) + 1
			return fmt.Errorf("Codex policy file %s:%d contains a NUL byte; restore the policy file before running tasks (no rules were changed)", path, line)
		}
		paths = append(paths, path)
	}
	if len(paths) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	// The help subcommand reports unknown commands explicitly. With --help,
	// Codex can fall back to top-level help if execpolicy is absent.
	help, err := runner.Run(ctx, execx.Command{
		Name: r.Command, Args: []string{"help", "execpolicy", "check"}, OmitFailureDetails: true,
	})
	if ctx.Err() != nil {
		return fmt.Errorf("probe Codex approval policy validator: %w", ctx.Err())
	}
	if err != nil {
		for line := range strings.Lines(help.Stderr) {
			switch strings.TrimSpace(line) {
			case "error: unrecognized subcommand 'execpolicy'", "error: unrecognized subcommand 'check'":
				return nil
			}
		}
		return fmt.Errorf("probe Codex approval policy validator: %w", err)
	}
	if !strings.Contains(help.Stdout, "execpolicy check") || !strings.Contains(help.Stdout, "--rules") {
		return fmt.Errorf("probe Codex approval policy validator: unexpected help output")
	}
	for _, path := range paths {
		// The last argument is only evaluated against the rules. Codex does
		// not execute it. Parser output can contain private policy text.
		_, err := runner.Run(ctx, execx.Command{
			Name: r.Command, Args: []string{"execpolicy", "check", "--rules", path, "--", "agent00-policy-validation"},
			OmitFailureDetails: true,
		})
		if ctx.Err() != nil {
			return fmt.Errorf("validate Codex approval policy file %q: %w", path, ctx.Err())
		}
		if err != nil {
			return fmt.Errorf("Codex approval policy file %q failed validation; fix or restore the file before running tasks", path)
		}
	}
	return nil
}
