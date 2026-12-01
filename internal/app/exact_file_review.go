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

// Accept explicit directives at the start of a sentence or line.
var exactFileDirective = regexp.MustCompile(
	"(?im)(?:^|[.!?][ \t]+)[ \t]*(?:create|write|replace) (?:the file )?(`[a-z0-9_./-]+`|[a-z0-9_./-]+)" +
		" (?:containing|with) exactly (?:(?:the single|a single|one) line )?" +
		"(?:(?:the )?literal word )?(?:`([^`\\r\\n]*)`|\"([^\"\\\\\\r\\n]*)\"|([a-z0-9_-]+))" +
		" (?:followed by|and) (?:(?:a single|a|an|one|single) )?(lf|crlf|(?:final |trailing )?newline)",
)

// Check the terminator separately so adjacent matches can share a boundary.
var exactFileDirectiveEnd = regexp.MustCompile(`^(?:\.(?:[[:space:]]|$)|[ \t]*\r?\n|$)`)

type exactFileRequirement struct {
	name, expected string
}

type exactFileReviewScope uint8

const (
	exactFileReviewUnchanged exactFileReviewScope = iota
	exactFileReviewMismatch
	exactFileReviewExtended
)

const exactFilePolicyFindingTitle = "Restore the exact file content specified in the captured review instructions, including its required line ending"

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

func parseExactFileDirectives(prompt, targetSubdir string) []exactFileRequirement {
	prompt = strings.TrimSpace(prompt)
	var requirements []exactFileRequirement
	for _, match := range exactFileDirective.FindAllStringSubmatchIndex(prompt, -1) {
		if !exactFileDirectiveEnd.MatchString(prompt[match[1]:]) {
			continue
		}
		group := func(n int) string {
			start, end := match[2*n], match[2*n+1]
			if start < 0 {
				return ""
			}
			return prompt[start:end]
		}
		name := strings.TrimPrefix(strings.Trim(group(1), "`"), "./")
		if !fs.ValidPath(name) || name == "." {
			continue
		}
		expected := group(2) + group(3) + group(4)
		if strings.EqualFold(group(5), "CRLF") {
			expected += "\r"
		}
		requirements = append(requirements, exactFileRequirement{path.Join(filepath.ToSlash(targetSubdir), name), expected + "\n"})
	}
	return requirements
}

func (h Harness) exactFileFindings(ctx context.Context, repo repoWorkspace, head, prompt, policy, targetSubdir string) ([]reviewFinding, exactFileReviewScope, error) {
	requirements := parseExactFileDirectives(prompt, targetSubdir)
	if len(requirements) == 0 {
		return nil, exactFileReviewUnchanged, nil
	}
	overrides := make(map[string]string)
	// Workflow instructions follow the defaults in a composed policy.
	for _, requirement := range parseExactFileDirectives(policy, targetSubdir) {
		overrides[requirement.name] = requirement.expected
	}
	var findings []reviewFinding
	var overridden bool
	for _, requirement := range requirements {
		name, expected := requirement.name, requirement.expected
		title := "Restore the exact file content specified in the original task, including its required line ending"
		if override, ok := overrides[name]; ok && override != expected {
			expected = override
			overridden = true
			title = exactFilePolicyFindingTitle
		}
		matches, err := h.exactFileMatches(ctx, repo, head, name, expected)
		if err != nil {
			return nil, exactFileReviewUnchanged, err
		}
		if !matches {
			findings = append(findings, reviewFinding{Severity: "High", Path: name, Line: 1, Title: title})
		}
	}
	// Older journals may reflect only the first directive or the original
	// bytes. Keep those verdicts out of reconciliation when the check changes.
	switch {
	case overridden || (len(requirements) > 1 && len(findings) > 0):
		return findings, exactFileReviewExtended, nil
	case len(findings) > 0:
		return findings, exactFileReviewMismatch, nil
	default:
		return nil, exactFileReviewUnchanged, nil
	}
}

func (h Harness) exactFileMatches(ctx context.Context, repo repoWorkspace, head, name, expected string) (bool, error) {
	// Compare Git object IDs so checkout filters and worktree files cannot affect
	// the result. Neither the expected literal nor the blob enters command logs.
	entry, err := h.runCommand(ctx, "review", gitCommand(repo.Dir, "--no-replace-objects", "ls-tree",
		"--full-tree", head, "--", ":(literal)"+name))
	if err != nil {
		return false, fmt.Errorf("inspect exact file requirement for %q: %w", name, err)
	}
	// Standard ls-tree records use "mode type object\tpath".
	metadata, _, ok := strings.Cut(entry.Stdout, "\t")
	fields := strings.Fields(metadata)
	if ok && len(fields) == 3 && fields[1] == "blob" && (fields[0] == "100644" || fields[0] == "100755") {
		return h.exactFileBlobMatches(ctx, repo, name, fields[2], expected)
	}
	return false, nil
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
