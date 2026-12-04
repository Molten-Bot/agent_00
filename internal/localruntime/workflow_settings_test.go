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
	for name, contents := range map[string]string{"missing config": "", "legacy config": `{"log_level":"info"}`} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if contents != "" {
				if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(WorkflowStorePath(path), []byte(`{"version":1,"workflows":[]}`), 0o600); err != nil {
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
		})
	}
}
