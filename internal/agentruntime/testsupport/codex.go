// Package testsupport provides fixtures for opt-in Codex integration tests.
package testsupport

import (
	"debug/elf"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// InstallSymlinkedCodex sets PATH to a symlinked standalone Linux Codex and
// system tools. It returns the canonical executable outside those mounts.
// HARNESS_TEST_CODEX_BINARY can point to the native binary when the installed
// launcher is a script.
func InstallSymlinkedCodex(t *testing.T) string {
	t.Helper()
	source := os.Getenv("HARNESS_TEST_CODEX_BINARY")
	if source == "" {
		var err error
		source, err = exec.LookPath("codex")
		if err != nil {
			t.Fatal(err)
		}
	}
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		t.Fatal(err)
	}
	elfFile, err := elf.Open(source)
	if err != nil {
		t.Fatalf("set HARNESS_TEST_CODEX_BINARY to a standalone Linux Codex executable: %v", err)
	}
	if err := elfFile.Close(); err != nil {
		t.Fatal(err)
	}

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	launcherDir := filepath.Join(root, "launchers", "bin")
	executable := filepath.Join(root, "release", "bin", "codex")
	for _, dir := range []string{launcherDir, filepath.Dir(executable)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := copyExecutable(source, executable); err != nil {
		t.Fatal(err)
	}
	// Keep bundled Bubblewrap in its original position relative to Codex.
	resource := filepath.Join("codex-resources", "bwrap")
	for _, relativePath := range []string{resource, filepath.Join("..", resource), "bwrap"} {
		helper := filepath.Join(filepath.Dir(source), relativePath)
		info, err := os.Stat(helper)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o111 == 0 {
			continue
		}
		target := filepath.Join(filepath.Dir(executable), relativePath)
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := copyExecutable(helper, target); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(executable, filepath.Join(launcherDir, "codex")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", launcherDir+string(os.PathListSeparator)+"/usr/bin:/bin")
	return executable
}

func copyExecutable(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o700)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(output, input)
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}
