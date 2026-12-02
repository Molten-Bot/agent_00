package agentruntime

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestSignedInWorkerRenewalAndAdmission(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("worker lock inheritance requires Unix")
	}
	home, save := newWorkerTestProfile(t)
	if err := os.MkdirAll(filepath.Join(home+"-profiles", "pending"), 0700); err != nil {
		t.Fatal(err)
	}
	setStore := func(store string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(fmt.Sprintf("cli_auth_credentials_store = %q", store)), 0600); err != nil {
			t.Fatal(err)
		}
	}
	setStore("keyring")
	if CodexWorkerLoginAvailable(home) {
		t.Fatal("keyring profile with stale auth.json must remain exclusive")
	}
	setStore("file")
	if got := SignedInSlots(home, 4); got != 4 {
		t.Fatalf("SignedInSlots with an unsigned extra profile = %d, want 4", got)
	}
	ctx := WithCodexWorkers(t.Context(), 4)
	acquire := func() *CodexSession {
		t.Helper()
		bounded, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		s, err := AcquireSignedInSession(bounded, home, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	var leases []*CodexSession
	homes := map[string]bool{}
	for range 4 {
		s := acquire()
		if !s.Isolated() || homes[s.Home()] || len(s.ChildFiles()) != 2 {
			t.Fatal("expected separate worker homes and inherited profile and slot leases")
		}
		homes[s.Home()] = true
		data, err := os.ReadFile(filepath.Join(s.Home(), "auth.json"))
		if err != nil || bytes.Contains(data, []byte("only-in-primary")) || !bytes.Contains(data, []byte(`"login_owner_id":"owner"`)) {
			t.Fatal("worker must have routing metadata and no refresh credential")
		}
		leases = append(leases, s)
	}
	bounded, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	yielded := false
	if _, err := AcquireSignedInSession(bounded, home, func() { yielded = true }, nil); !errors.Is(err, context.DeadlineExceeded) || !yielded {
		t.Fatal("fifth worker must yield and cancel")
	}
	if owner, err := trySession(home); err != nil || owner != nil {
		t.Fatal("device login must wait for active workers")
	}
	if err := leases[0].RejectWorkerAccess(); err != nil {
		t.Fatal(err)
	}
	for _, s := range leases {
		s.Release()
		if _, err := os.Stat(s.Home()); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("worker home survived completion")
		}
	}
	// A rejected generation and then a near-expiry generation both get an
	// exclusive lease. Rotation while holding it must unblock waiting workers.
	rejected := acquire()
	if rejected.Home() != home || CodexWorkerLoginAvailable(home) {
		t.Fatal("rejected snapshot did not select native login")
	}
	save(10 * time.Minute)
	rejected.Release()
	renewing := acquire()
	if renewing.Home() != home || CodexWorkerLoginAvailable(home) {
		t.Fatal("near-expiry login must renew exclusively")
	}
	yieldedRenewal := make(chan struct{})
	result := make(chan error, 1)
	go func() {
		waiting, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		s, err := AcquireSignedInSession(waiting, home, func() { close(yieldedRenewal) }, nil)
		if err == nil {
			if !s.Isolated() {
				err = errors.New("waiting task missed renewed generation")
			}
			s.Release()
		}
		result <- err
	}()
	select {
	case <-yieldedRenewal:
	case <-time.After(time.Second):
		t.Fatal("renewal waiter did not yield")
	}
	save(8 * time.Hour)
	renewing.Release()
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	s := acquire()
	defer s.Release()
	if !s.Isolated() {
		t.Fatal("renewed login must restore parallelism")
	}
}

func newWorkerTestProfile(t *testing.T) (string, func(time.Duration)) {
	t.Helper()
	for _, key := range []string{"OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN"} {
		t.Setenv(key, "")
	}
	home := t.TempDir()
	save := func(lifetime time.Duration) {
		t.Helper()
		claims := fmt.Sprintf(`{"exp":%d}`, time.Now().Add(lifetime).Unix())
		bearer := "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture"
		body := fmt.Sprintf(`{"auth_mode":"chatgpt","tokens":{"access_token":%q,"id_token":"id","refresh_token":"only-in-primary","account_id":"account","login_owner_id":"owner"}}`, bearer)
		if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(4 * time.Hour)
	return home, save
}

func TestWorkerSurvivesServiceRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires inherited file descriptors")
	}
	home, _ := newWorkerTestProfile(t)
	ctx, cancel := context.WithTimeout(WithCodexWorkers(t.Context(), 2), 5*time.Second)
	defer cancel()
	old, err := AcquireSignedInSession(ctx, home, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestCodexSessionSubprocess$")
	child.ExtraFiles = old.ChildFiles()
	child.Env = append(os.Environ(), "AGENT00_LOCK_TEST_HOME="+home, "AGENT00_LOCK_TEST_INHERITED=1", "AGENT00_LOCK_TEST_SIGNAL_FILE="+filepath.Join(home, "finish"))
	ready, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	if scanner := bufio.NewScanner(ready); !scanner.Scan() || scanner.Text() != "locked" {
		t.Fatal("child failed to start")
	}
	// Lose just the parent descriptors, as on abrupt service termination.
	_ = old.file.Close()
	_ = old.profileLock.Close()
	next, err := AcquireSignedInSession(ctx, home, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Release()
	if next.Home() == old.Home() {
		t.Fatal("restarted service reused a live child home")
	}
	if s, err := trySession(home); err != nil || s != nil {
		t.Fatal("native renewal overlapped restarted workers")
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = child.Wait()
	reclaimed, err := AcquireSignedInSession(ctx, home, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reclaimed.Release()
	if reclaimed.Home() != old.Home() {
		t.Fatal("terminated child retained its worker slot")
	}
}
