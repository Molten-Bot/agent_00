package library

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestAgentsSeedSharesRuntimeToolingAndSafety(t *testing.T) {
	t.Parallel()

	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}

	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	agentsPath := filepath.Join(repoRoot, "library", "AGENTS.md")

	data, err := os.ReadFile(agentsPath)
	if err != nil {
		t.Fatalf("ReadFile(%q) error = %v", agentsPath, err)
	}

	content := string(data)
	for _, want := range []string{
		"Playwright is installed",
		"`npm` is available",
		"Python, `pip`, and `virtualenv`",
		"Go is available",
		"`git-changes-by-day` is available",
		"`railsmith` is available",
		"railsmith doctor --root .",
		"Git metadata read-only",
		"`rm -- <path>`",
		"Do not use `git rm`, `git add`",
		"The harness stages your edits and deletions",
		"`Failure:` and `Error details:`",
		"When the current run ends with an unresolved failure",
		"Describe earlier failures fixed during the run under `Resolved issue:`.",
		"`gh repo view OWNER/REPO --json isPrivate,nameWithOwner`",
		"retry the connection attempt a few times",
		"concrete repository evidence",
	} {
		if !strings.Contains(content, want) {
			t.Fatalf("%s missing AGENTS seed instruction %q", agentsPath, want)
		}
	}
}
