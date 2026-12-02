package agentruntime

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

func TestCodexHome(t *testing.T) {
	t.Parallel()
	operatorHome := t.TempDir()
	persistentHome := t.TempDir()
	for _, tc := range []struct {
		env  []string
		want string
	}{
		{[]string{"HOME=" + operatorHome}, filepath.Join(operatorHome, ".codex")},
		{[]string{"HOME=" + operatorHome, "CODEX_HOME=/old", "CODEX_HOME=" + persistentHome}, persistentHome},
		{[]string{"HOME=" + operatorHome, "CODEX_HOME= "}, filepath.Join(operatorHome, ".codex")},
	} {
		got, err := CodexHome(tc.env)
		if err != nil || got != tc.want {
			t.Fatalf("CodexHome = %q, %v; want %q", got, err, tc.want)
		}
	}
	if _, err := CodexHome([]string{"PATH=/bin"}); err == nil {
		t.Fatal("missing home must fail")
	}
}

func TestCodexSessionCancellationAndIndependentHomes(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	release, err := AcquireCodexSession(context.Background(), home)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Release()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := AcquireCodexSession(ctx, home); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second acquisition = %v", err)
	}
	otherRelease, err := AcquireCodexSession(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	otherRelease.Release()
}

func TestCodexSessionSubprocess(t *testing.T) {
	if home := os.Getenv("AGENT00_LOCK_TEST_HOME"); home != "" {
		if os.Getenv("AGENT00_LOCK_TEST_INHERITED") == "" {
			release, err := AcquireCodexSession(context.Background(), home)
			if err != nil {
				t.Fatal(err)
			}
			defer release.Release()
		}
		fmt.Fprintln(os.Stdout, "locked")
		if signalFile := os.Getenv("AGENT00_LOCK_TEST_SIGNAL_FILE"); signalFile != "" {
			for {
				if _, err := os.Stat(signalFile); err == nil {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		var data [1]byte
		_, _ = os.Stdin.Read(data[:])
		return
	}
	t.Parallel()
	home := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCodexSessionSubprocess$")
	cmd.Env = append(os.Environ(), "AGENT00_LOCK_TEST_HOME="+home)
	var parentSession *CodexSession
	if runtime.GOOS != "windows" {
		var err error
		parentSession, err = AcquireCodexSession(context.Background(), home)
		if err != nil {
			t.Fatal(err)
		}
		defer parentSession.Release()
		cmd.ExtraFiles = parentSession.ChildFiles()
		cmd.Env = append(cmd.Env, "AGENT00_LOCK_TEST_INHERITED=1")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan bool, 1)
	go func() { scanner := bufio.NewScanner(stdout); ready <- scanner.Scan() && scanner.Text() == "locked" }()
	select {
	case ok := <-ready:
		if !ok {
			t.Fatal("child did not acquire lock")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("child startup timed out")
	}
	if parentSession != nil {
		// Simulate the harness exiting. The inherited descriptor must protect
		// credentials until its still-running child exits too.
		parentSession.Release()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := AcquireCodexSession(ctx, home); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cross-process acquisition = %v", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	release, err := AcquireCodexSession(ctx, home)
	if err != nil {
		t.Fatalf("crashed child retained lock: %v", err)
	}
	release.Release()
}

func TestCodexSessionInheritedThroughSubprocessRunner(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not inherit Unix lock file descriptors")
	}
	t.Parallel()
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	session, err := AcquireCodexSession(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		_, err := (execx.OSRunner{}).RunStream(ctx, execx.Command{
			Name: os.Args[0], Args: []string{"-test.run=^TestCodexSessionSubprocess$"},
			Env: append(os.Environ(), "AGENT00_LOCK_TEST_HOME="+home, "AGENT00_LOCK_TEST_INHERITED=1",
				"AGENT00_LOCK_TEST_SIGNAL_FILE="+filepath.Join(home, "finish")),
			InheritedFiles: session.ChildFiles(),
		}, func(stream, line string) {
			if stream == "stdout" && line == "locked" {
				started <- struct{}{}
			}
		})
		done <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("subprocess runner did not start the child")
	}
	session.Release()
	waitCtx, waitCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer waitCancel()
	if nextSession, err := AcquireCodexSession(waitCtx, home); err == nil {
		nextSession.Release()
		t.Error("subprocess runner failed to pass the session lock to its child")
	} else if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("waiting for inherited session: %v", err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Fatal("canceled subprocess unexpectedly completed")
	}
	recoveryCtx, recoveryCancel := context.WithTimeout(context.Background(), time.Second)
	defer recoveryCancel()
	nextSession, err := AcquireCodexSession(recoveryCtx, home)
	if err != nil {
		t.Fatalf("terminated child retained its session lock: %v", err)
	}
	nextSession.Release()
}

func TestCodexAuthenticationFailureRecovery(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	authPath := filepath.Join(home, "auth.json")
	old := `{"tokens":{"refresh_token":"fake-old-token"}}`
	if err := os.WriteFile(authPath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := MarkCodexAuthenticationRequired(home); err != nil {
		t.Fatal(err)
	}
	if err := CheckCodexAuthentication(home); !errors.Is(err, ErrCodexAuthRequired) {
		t.Fatalf("failed generation allowed: %v", err)
	}
	marker, err := os.ReadFile(filepath.Join(home, codexAuthFailureFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(marker), "fake-old-token") {
		t.Fatal("marker contains credentials")
	}
	if err := os.WriteFile(authPath, []byte(`{"tokens":{"refresh_token":"fake-new-token"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckCodexAuthentication(home); err != nil {
		t.Fatalf("fresh login blocked: %v", err)
	}
	if err := MarkCodexAuthenticationRequired(home); err != nil {
		t.Fatal(err)
	}
	if err := ClearCodexAuthenticationRequired(home); err != nil {
		t.Fatal(err)
	}
	if err := CheckCodexAuthentication(home); err != nil {
		t.Fatal(err)
	}
}

func TestCodexAuthenticationFailureClassification(t *testing.T) {
	t.Parallel()
	for _, message := range []string{
		"refresh_token_reused", "Your refresh token has already been used to generate a new access token.",
		"Your access token could not be refreshed because your refresh token was already used.",
		"refresh_token_expired", "refresh_token_invalidated", "Could not parse your authentication token.",
	} {
		if !CodexAuthenticationFailure(message) {
			t.Errorf("unrecognized auth failure: %s", message)
		}
	}
	for _, message := range []string{"MCP server: HTTP 401 Unauthorized", "bubblewrap not found", "test failed"} {
		if CodexAuthenticationFailure(message) {
			t.Errorf("misclassified failure: %s", message)
		}
	}
}

func TestIndependentSignedInSlots(t *testing.T) {
	t.Parallel()
	primary := filepath.Join(t.TempDir(), "codex")
	second := filepath.Join(primary+"-profiles", "second")
	third := filepath.Join(primary+"-profiles", "third")
	for _, home := range []string{primary, second, third, filepath.Join(primary+"-profiles", "unsigned")} {
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
	}
	login := func(home, token string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"refresh_token":"`+token+`"}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	login(primary, "first")
	login(second, "second")
	login(third, "third")
	for _, want := range []string{primary, second, third} {
		session, err := AcquireSignedInSession(t.Context(), primary, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Release()
		if session.Home() != want {
			t.Fatalf("leased %s, want %s", session.Home(), want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := AcquireSignedInSession(ctx, primary, cancel, func(context.Context) error { t.Fatal("readmitted canceled waiter"); return nil })
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	login(second, "first")
	if _, err := SignedInHomes(primary); err == nil {
		t.Fatal("accepted a copied login")
	}
}

func TestSignedInHomesStaysWithinProfileDirectory(t *testing.T) {
	t.Parallel()
	primary := filepath.Join(t.TempDir(), "codex")
	outside := t.TempDir()
	for _, home := range []string{outside, filepath.Join(outside, "extra")} {
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{"tokens":{"refresh_token":"outside"}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	profiles := primary + "-profiles"
	expectPrimary := func() {
		t.Helper()
		homes, err := SignedInHomes(primary)
		if err != nil || len(homes) != 1 || homes[0] != primary {
			t.Fatalf("SignedInHomes = %v, %v, want only the primary home", homes, err)
		}
		session, err := AcquireSignedInSession(t.Context(), primary, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Release()
		if session.Home() != primary {
			t.Fatalf("leased %s, want %s", session.Home(), primary)
		}
	}
	if err := os.WriteFile(profiles, nil, 0600); err != nil {
		t.Fatal(err)
	}
	expectPrimary()
	if err := os.Remove(profiles); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, profiles); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	expectPrimary()
	if err := os.Remove(profiles); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(profiles, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(profiles, "outside")); err != nil {
		t.Fatal(err)
	}
	expectPrimary()
}

func TestSignedInHomesKeepsPrimaryUntilExtraLogin(t *testing.T) {
	t.Parallel()
	primary := filepath.Join(t.TempDir(), "codex")
	if err := os.Mkdir(primary, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "config.toml"), []byte(`cli_auth_credentials_store = "keyring"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "auth.json"), []byte(`{"tokens":{"refresh_token":"stale-primary"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	extra := filepath.Join(primary+"-profiles", "extra")
	if err := os.MkdirAll(extra, 0700); err != nil {
		t.Fatal(err)
	}
	expectHome := func(want string) {
		t.Helper()
		homes, err := SignedInHomes(primary)
		if err != nil || len(homes) != 1 || homes[0] != want {
			t.Fatalf("SignedInHomes = %v, %v, want only %s", homes, err, want)
		}
	}
	writeAuth := func(auth string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(extra, "auth.json"), []byte(auth), 0600); err != nil {
			t.Fatal(err)
		}
	}
	expectHome(primary)
	authPath := filepath.Join(extra, "auth.json")
	if err := os.Mkdir(authPath, 0700); err != nil {
		t.Fatal(err)
	}
	expectHome(primary)
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}
	writeAuth(`{}`)
	expectHome(primary)
	writeAuth(`{"tokens":{"refresh_token":"extra"}}`)
	configPath := filepath.Join(extra, "config.toml")
	if err := os.Mkdir(configPath, 0700); err != nil {
		t.Fatal(err)
	}
	expectHome(primary)
	session, err := AcquireSignedInSession(t.Context(), primary, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	session.Release()
	if session.Home() != primary {
		t.Fatalf("leased %s, want %s", session.Home(), primary)
	}
	if err := os.Remove(configPath); err != nil {
		t.Fatal(err)
	}
	writeStore := func(store string) {
		t.Helper()
		config := fmt.Sprintf("cli_auth_credentials_store = %q", store)
		if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeStore("keyring")
	expectHome(primary)
	writeStore("auto")
	expectHome(primary)
	writeStore("file")
	if err := MarkCodexAuthenticationRequired(extra); err != nil {
		t.Fatal(err)
	}
	expectHome(primary)
	if err := ClearCodexAuthenticationRequired(extra); err != nil {
		t.Fatal(err)
	}
	expectHome(extra)
	primaryConfig := filepath.Join(primary, "config.toml")
	if err := os.Remove(primaryConfig); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(primaryConfig, 0700); err != nil {
		t.Fatal(err)
	}
	expectHome(extra)
	if got := SignedInSlots(primary, 2); got != 1 {
		t.Fatalf("SignedInSlots = %d, want 1", got)
	}
}

func TestAcquireSignedInSessionSkipsBrokenLock(t *testing.T) {
	t.Parallel()
	primary := filepath.Join(t.TempDir(), "codex")
	broken := filepath.Join(primary+"-profiles", "broken")
	healthy := filepath.Join(primary+"-profiles", "healthy")
	for _, home := range []string{primary, broken, healthy} {
		if err := os.MkdirAll(home, 0700); err != nil {
			t.Fatal(err)
		}
		auth := fmt.Sprintf(`{"tokens":{"refresh_token":%q}}`, filepath.Base(home))
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(auth), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(broken, ".agent00-session.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	primarySession, err := AcquireCodexSession(t.Context(), primary)
	if err != nil {
		t.Fatal(err)
	}
	defer primarySession.Release()
	homes, err := SignedInHomes(primary)
	if err != nil || len(homes) != 2 || homes[0] != primary || homes[1] != healthy {
		t.Fatalf("eligible homes with busy primary and broken extra = %v, %v", homes, err)
	}
	session, err := AcquireSignedInSession(t.Context(), primary, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	if session.Home() != healthy {
		t.Fatalf("leased %s, want %s", session.Home(), healthy)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if _, err := AcquireSignedInSession(ctx, primary, cancel, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for busy profiles with a broken lock: %v, want context cancellation", err)
	}
}

func TestAcquireSignedInSessionFallsBackToKeyringAfterBrokenLock(t *testing.T) {
	t.Parallel()
	primary := filepath.Join(t.TempDir(), "codex")
	extra := filepath.Join(primary+"-profiles", "extra")
	if err := os.Mkdir(primary, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(primary, "config.toml"), []byte(`cli_auth_credentials_store = "keyring"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(extra, ".agent00-session.lock"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra, "auth.json"), []byte(`{"tokens":{"refresh_token":"extra"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx := WithCodexWorkers(t.Context(), 2)
	session, err := AcquireSignedInSession(ctx, primary, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	if session.Home() != primary || session.pooled {
		t.Fatalf("leased %s in pool mode %v, want native session in %s", session.Home(), session.pooled, primary)
	}
	waiting, cancel := context.WithCancel(ctx)
	defer cancel()
	if _, err := AcquireSignedInSession(waiting, primary, cancel, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("waiting for busy primary: %v, want context cancellation", err)
	}
	if err := MarkCodexAuthenticationRequired(primary); err != nil {
		t.Fatal(err)
	}
	session.Release()
	if _, err := AcquireSignedInSession(ctx, primary, nil, nil); !errors.Is(err, ErrCodexAuthRequired) {
		t.Fatalf("acquiring rejected primary: %v, want ErrCodexAuthRequired", err)
	}
}

func TestSessionWaitersRetainOrderAcrossReadmission(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	holder, err := AcquireCodexSession(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan int, 5)
	readmitting := make(chan struct{})
	resume := make(chan struct{})
	start := time.Now()
	startWaiter := func(id int) {
		yielded := make(chan struct{})
		go func() {
			lease, err := AcquireCodexSessionWithAdmission(ctx, home, func() { close(yielded) }, func(ctx context.Context) error {
				t.Logf("waiter %d readmission at %v", id, time.Since(start))
				if id == 0 {
					close(readmitting)
					select {
					case <-resume:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				return nil
			})
			if err != nil {
				return
			}
			t.Logf("waiter %d acquired at %v", id, time.Since(start))
			acquired <- id
			lease.Release()
		}()
		select {
		case <-yielded:
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	for i := range 3 {
		startWaiter(i)
	}
	holder.Release()
	select {
	case <-readmitting:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	startWaiter(3)
	startWaiter(4)
	close(resume)
	for want := range 5 {
		select {
		case got := <-acquired:
			if got != want {
				t.Fatalf("got waiter %d, want %d", got, want)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
