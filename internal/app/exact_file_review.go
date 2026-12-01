package app

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Molten-Bot/agent_00/internal/config"
)

// Accept a standalone directive with an explicit literal and line ending.
// Leave free-form requirements and examples in longer prompts to the reviewer.
var exactFileDirective = regexp.MustCompile(
	"(?i)^(?:create|write|replace) (?:the file )?(`[a-z0-9_./-]+`|[a-z0-9_./-]+)" +
		" (?:containing|with) exactly (?:(?:the single|a single|one) line )?" +
		"(?:(?:the )?literal word )?(?:`([^`\\r\\n]*)`|\"([^\"\\\\\\r\\n]*)\"|([a-z0-9_-]+))" +
		" (?:followed by|and) (?:(?:a single|a|an|one|single) )?(lf|crlf|(?:final |trailing )?newline)\\.?$",
)

func exactFileTaskPrompt(cfg config.Config) string {
	if w := cfg.Workflow; w != nil {
		if w.OriginalInputPrompt != "" {
			return w.OriginalInputPrompt
		}
		// Older app runs saved the combined prompt in the workflow snapshot.
		if cfg.GitHubIssue == nil && w.DefaultApplied && !w.IsDefaultExecution() && w.Instructions == cfg.Prompt {
			prompt, _, _ := strings.Cut(cfg.Prompt, config.InputWorkflowInstructionsSeparator)
			return prompt
		}
	}
	return cfg.Prompt
}

func (h Harness) exactFileFinding(ctx context.Context, repo repoWorkspace, head, prompt, targetSubdir string) (*reviewFinding, error) {
	match := exactFileDirective.FindStringSubmatch(strings.TrimSpace(prompt))
	if match == nil {
		return nil, nil
	}
	name := strings.TrimPrefix(strings.Trim(match[1], "`"), "./")
	if !fs.ValidPath(name) || name == "." {
		return nil, nil
	}
	name = path.Join(filepath.ToSlash(targetSubdir), name)
	expected := match[2] + match[3] + match[4]
	if strings.EqualFold(match[5], "CRLF") {
		expected += "\r"
	}
	expected += "\n"

	// Compare Git object IDs so checkout filters and worktree files cannot affect
	// the result. Neither the expected literal nor the blob enters command logs.
	entry, err := h.runCommand(ctx, "review", gitCommand(repo.Dir, "--no-replace-objects", "ls-tree",
		"--full-tree", head, "--", ":(literal)"+name))
	if err != nil {
		return nil, fmt.Errorf("inspect exact file requirement for %q: %w", name, err)
	}
	// Standard ls-tree records use "mode type object\tpath".
	metadata, _, ok := strings.Cut(entry.Stdout, "\t")
	fields := strings.Fields(metadata)
	if ok && len(fields) == 3 && fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755") {
		cmd := gitCommand(repo.Dir, "hash-object", "--stdin")
		cmd.Stdin = expected
		hash, err := h.runCommand(ctx, "review", cmd)
		if err != nil {
			return nil, fmt.Errorf("hash exact file requirement for %q: %w", name, err)
		}
		if fields[2] == strings.TrimSpace(hash.Stdout) {
			return nil, nil
		}
	}
	return &reviewFinding{
		Severity: "High", Path: name, Line: 1,
		Title: "Restore the exact file content specified in the original task, including its required line ending",
	}, nil
}
