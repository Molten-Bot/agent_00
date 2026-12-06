package agentruntime

import (
	"github.com/Molten-Bot/agent_00/internal/execx"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Run the compiled test binary in the shipped Compose service. It needs no login.
func TestDiagnosticImage(t *testing.T) {
	if os.Getenv("AGENT00_DIAGNOSTIC_IMAGE_TEST") != "1" {
		t.Skip("requires runtime image")
	}
	if os.Getuid() != 1000 {
		t.Fatal("expected image user node")
	}
	dir := t.TempDir()
	var paths []string
	for _, name := range []string{"events.json", "auth.json", "signing", "other-task"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("canary"), 0600); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	r := execx.OSRunner{}
	verify := execx.Command{Name: "sh", Dir: DiagnosticSource, Args: []string{"-ec", "sha256sum -c DIGEST && sha256sum -c SHA256SUMS >/dev/null"}}
	if _, err := r.Run(t.Context(), verify); err != nil {
		t.Fatal(err)
	}
	cmd := DiagnosticCodex(dir, paths[0])
	var policy string
	for _, arg := range cmd.Args {
		if strings.HasPrefix(arg, "permissions.diagnostic=") {
			policy = arg
		}
	}
	script := `test "$(cat "$1")" = canary
 rg -q 'func .*Run' internal/app/harness.go
 ! (echo bad >> "$1") || exit 21
 ! (echo bad >> internal/app/harness.go) || exit 22
 for f in "$2" "$3" "$4"; do if cat "$f"; then exit 23; fi; done
python3 -V
test ! -r /proc/1/environ
 python3 -c 'import socket; s=socket.socket(); s.bind(("0.0.0.0",0)); s.listen()' && exit 24
 exit 0`
	cmd.Args = append([]string{"sandbox", "-P", "diagnostic", "-c", policy, "--", "/bin/sh", "-ec", script, "sh"}, paths...)
	cmd.Stdin = ""
	cmd.OmitFailureDetails = false
	if res, err := r.Run(t.Context(), cmd); err != nil {
		t.Fatalf("%v: %s", err, res.Stderr)
	}
}
