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

// Accept an explicit leading directive, bounded by a sentence or line ending.
var exactFileDirective = regexp.MustCompile(
	"(?i)^(?:create|write|replace) (?:the file )?(`[a-z0-9_./-]+`|[a-z0-9_./-]+)" +
		" (?:containing|with) exactly (?:(?:the single|a single|one) line )?" +
		"(?:(?:the )?literal word )?(?:`([^`\\r\\n]*)`|\"([^\"\\\\\\r\\n]*)\"|([a-z0-9_-]+))" +
		" (?:followed by|and) (?:(?:a single|a|an|one|single) )?(lf|crlf|(?:final |trailing )?newline)" +
		"(?:\\.(?:[[:space:]]|$)|[ \\t]*\\r?\\n|$)",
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

func parseExactFileDirective(prompt, targetSubdir string) (name, expected string) {
	match := exactFileDirective.FindStringSubmatch(strings.TrimSpace(prompt))
	if match == nil {
		return "", ""
	}
	name = strings.TrimPrefix(strings.Trim(match[1], "`"), "./")
	if !fs.ValidPath(name) || name == "." {
		return "", ""
	}
	name = path.Join(filepath.ToSlash(targetSubdir), name)
	expected = match[2] + match[3] + match[4]
	if strings.EqualFold(match[5], "CRLF") {
		expected += "\r"
	}
	return name, expected + "\n"
}

// The original mismatch identifies the journal, even when the captured policy
// requires different bytes and the reviewed head satisfies that requirement.
func (h Harness) exactFileFinding(ctx context.Context, repo repoWorkspace, head, prompt, policy, targetSubdir string) (finding *reviewFinding, originalMismatch bool, err error) {
	name, expected := parseExactFileDirective(prompt, targetSubdir)
	if name == "" {
		return nil, false, nil
	}

	// Compare Git object IDs so checkout filters and worktree files cannot affect
	// the result. Neither the expected literal nor the blob enters command logs.
	entry, err := h.runCommand(ctx, "review", gitCommand(repo.Dir, "--no-replace-objects", "ls-tree",
		"--full-tree", head, "--", ":(literal)"+name))
	if err != nil {
		return nil, false, fmt.Errorf("inspect exact file requirement for %q: %w", name, err)
	}
	// Standard ls-tree records use "mode type object\tpath".
	metadata, _, ok := strings.Cut(entry.Stdout, "\t")
	fields := strings.Fields(metadata)
	if ok && len(fields) == 3 && fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755") {
		matches, err := h.exactFileBlobMatches(ctx, repo, name, fields[2], expected)
		if err != nil || matches {
			return nil, false, err
		}
		policyName, policyBytes := parseExactFileDirective(policy, targetSubdir)
		if policyName == name && policyBytes != expected {
			matches, err := h.exactFileBlobMatches(ctx, repo, name, fields[2], policyBytes)
			if err != nil || matches {
				return nil, true, err
			}
		}
	}
	return &reviewFinding{
		Severity: "High", Path: name, Line: 1,
		Title: "Restore the exact file content specified in the original task, including its required line ending",
	}, true, nil
}

func (h Harness) exactFileBlobMatches(ctx context.Context, repo repoWorkspace, name, blob, expected string) (bool, error) {
	cmd := gitCommand(repo.Dir, "hash-object", "--stdin")
	cmd.Stdin = expected
	hash, err := h.runCommand(ctx, "review", cmd)
	if err != nil {
		return false, fmt.Errorf("hash exact file requirement for %q: %w", name, err)
	}
	return blob == strings.TrimSpace(hash.Stdout), nil
}
