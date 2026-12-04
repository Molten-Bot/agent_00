package localruntime

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorkflowSettingsDefaultAndPersistence(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if !ReadRuntimeConfigUISettings(path).WorkflowEnabled {
		t.Fatal("Workflow must default to on")
	}
	if err := SaveRuntimeConfigReviewDefaultLibraryAndGitHubIssuesSettings(path, InitConfig{}, ReviewWatchConfig{}, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !ReadRuntimeConfigUISettings(path).WorkflowEnabled {
		t.Fatal("first settings save must persist the Workflow default")
	}
	for _, enabled := range []bool{false, true} {
		err := SaveRuntimeConfigReviewDefaultLibraryAndGitHubIssuesSettings(path, InitConfig{}, ReviewWatchConfig{}, nil, nil, nil, nil, nil, nil, nil, RuntimeConfigUISettingsUpdate{WorkflowEnabled: &enabled})
		if err != nil {
			t.Fatal(err)
		}
		if got := ReadRuntimeConfigUISettings(path).WorkflowEnabled; got != enabled {
			t.Fatalf("Workflow = %v, want %v", got, enabled)
		}
		// Older clients omitting the toggle must preserve its saved value.
		if err := SaveRuntimeConfigReviewDefaultLibraryAndGitHubIssuesSettings(path, InitConfig{}, ReviewWatchConfig{}, nil, nil, nil, nil, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if got := ReadRuntimeConfigUISettings(path).WorkflowEnabled; got != enabled {
			t.Fatalf("omitted Workflow changed to %v", got)
		}
	}
}

func TestWorkflowSettingsPreserveLegacyPause(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"log_level":"info"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	assertPaused := func() {
		t.Helper()
		if settings, err := LoadRuntimeConfigUISettings(path); err != nil || settings.WorkflowEnabled {
			t.Fatalf("Workflow = %v, load error = %v, want paused", settings.WorkflowEnabled, err)
		}
	}
	assertPaused()
	if err := SaveRuntimeConfigReviewDefaultLibraryAndGitHubIssuesSettings(path, InitConfig{}, ReviewWatchConfig{}, nil, nil, nil, nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	assertPaused()
}
