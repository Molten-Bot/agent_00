package localruntime

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/gitsigning"
	"golang.org/x/crypto/ssh"
)

func signingTestPrivateKey(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(key, "test", []byte("test-passphrase"))
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(block))
}

func TestSigningSettingsLifecycle(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	registered := []map[string]string{}
	login := "test-bot"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path == "/user" {
			json.NewEncoder(w).Encode(map[string]any{"login": login, "id": 123, "name": "Test Bot"})
			return
		}
		json.NewEncoder(w).Encode(registered)
	}))
	defer server.Close()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "config.json")
	store := SigningSettings{Path: path, Runner: execx.OSRunner{}, GitHub: func() gitsigning.GitHub { return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()} }}
	if snapshot, err := store.Snapshot(ctx); err != nil || snapshot != nil {
		t.Fatalf("default not disabled: %v", err)
	}
	raw := signingTestPrivateKey(t)
	state, err := store.Configure(ctx, CommitSigningRequest{PrivateKey: raw, Passphrase: "test-passphrase"})
	if err != nil || !state.Configured || state.Enabled || state.Registered {
		t.Fatalf("import: %+v %v", state, err)
	}
	initialPublic := state.PublicKey
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "PRIVATE KEY") || strings.Contains(string(data), "test-passphrase") {
		t.Fatal("secret in config")
	}
	if _, err := store.Configure(ctx, CommitSigningRequest{Enabled: true}); !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("enabled unregistered: %v", err)
	}
	mu.Lock()
	registered = append(registered, map[string]string{"key": state.PublicKey})
	mu.Unlock()
	if state, err = store.Verify(ctx); err != nil || !state.Registered {
		t.Fatalf("verify: %+v %v", state, err)
	}
	if state, err = store.Configure(ctx, CommitSigningRequest{Enabled: true}); err != nil || !state.Enabled {
		t.Fatalf("enable: %+v %v", state, err)
	}
	snapshot, err := store.Snapshot(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Recreate the store and preserve unrelated runtime settings across saves.
	restarted := store
	restarted.Initial = InitConfig{}
	if err := SaveRuntimeConfigGitHubToken(path, InitConfig{}, "token-test-only"); err != nil {
		t.Fatal(err)
	}
	if state, err = restarted.Status(ctx); err != nil || !state.Enabled {
		t.Fatalf("restart: %+v %v", state, err)
	}
	if _, err = store.Configure(ctx, CommitSigningRequest{Enabled: true, PrivateKey: "bad-secret"}); !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("invalid replacement: %v", err)
	}
	state, _ = store.Status(ctx)
	if state.PublicKey != initialPublic || !state.Enabled {
		t.Fatal("failed replacement changed settings")
	}
	// Import a second key while disabled. The old immutable snapshot still signs.
	newKey := signingTestPrivateKey(t)
	state, err = store.Configure(ctx, CommitSigningRequest{PrivateKey: newKey, Passphrase: "test-passphrase"})
	if err != nil || state.PublicKey == initialPublic || state.Enabled {
		t.Fatalf("replacement: %+v %v", state, err)
	}
	if err := snapshot.Test(ctx, execx.OSRunner{}); err != nil {
		t.Fatalf("old running snapshot broken: %v", err)
	}
	if value := ReadRuntimeConfigString(path, "github_token"); value != "token-test-only" {
		t.Fatal("unrelated setting lost")
	}
	mu.Lock()
	registered = append(registered, map[string]string{"key": state.PublicKey})
	mu.Unlock()
	if _, err = store.Configure(ctx, CommitSigningRequest{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	login = "different-user"
	mu.Unlock()
	if _, err = store.Snapshot(ctx); !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("account change accepted: %v", err)
	}
	if _, err = store.Configure(ctx, CommitSigningRequest{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	state, _ = store.Status(ctx)
	if state.Enabled || !state.Configured {
		t.Fatal("disable did not retain key")
	}
}

func TestSigningSubmissionRevalidatesBeforeValidatedSnapshot(t *testing.T) {
	t.Parallel()
	var requests atomic.Int64
	registered := []map[string]string{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path == "/user" {
			json.NewEncoder(w).Encode(map[string]any{"login": "test-bot", "id": 123, "name": "Test Bot"})
			return
		}
		json.NewEncoder(w).Encode(registered)
	}))
	defer server.Close()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "config.json")
	store := SigningSettings{
		Path:   path,
		Runner: execx.OSRunner{},
		GitHub: func() gitsigning.GitHub {
			return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()}
		},
	}
	state, err := store.Configure(ctx, CommitSigningRequest{
		PrivateKey: signingTestPrivateKey(t),
		Passphrase: "test-passphrase",
	})
	if err != nil {
		t.Fatalf("Configure(import) error = %v", err)
	}
	registered = append(registered, map[string]string{"key": state.PublicKey})
	if _, err := store.Configure(ctx, CommitSigningRequest{Enabled: true}); err != nil {
		t.Fatalf("Configure(enable) error = %v", err)
	}

	requests.Store(0)
	if err := store.SubmissionRequirement(ctx); err != nil {
		t.Fatalf("SubmissionRequirement() error = %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("SubmissionRequirement() made %d GitHub requests, want 2", got)
	}

	requests.Store(0)
	snapshot, err := store.ValidatedSnapshot(ctx)
	if err != nil || snapshot == nil {
		t.Fatalf("ValidatedSnapshot() = (%v, %v), want non-nil snapshot", snapshot, err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("ValidatedSnapshot() made %d GitHub requests, want 0", got)
	}
	if refreshed, ready, err := store.TryValidatedSnapshot(ctx, snapshot); err != nil || !ready || refreshed != snapshot {
		t.Fatalf("TryValidatedSnapshot() = (%v, %t, %v), want current snapshot", refreshed, ready, err)
	}

	registered = nil
	if err := store.SubmissionRequirement(ctx); !errors.Is(err, ErrSigningSetupRequired) {
		t.Fatalf("SubmissionRequirement() accepted revoked key: %v", err)
	}
	if got := requests.Load(); got != 2 {
		t.Fatalf("revoked-key submission made %d GitHub requests, want 2", got)
	}

	requests.Store(0)
	if snapshot, err := store.ValidatedSnapshot(ctx); snapshot != nil || !errors.Is(err, ErrSigningSetupRequired) {
		t.Fatalf("ValidatedSnapshot() after revocation = (%v, %v), want setup hold", snapshot, err)
	}
	if got := requests.Load(); got != 0 {
		t.Fatalf("held ValidatedSnapshot() made %d GitHub requests, want 0", got)
	}
}

func TestSigningSettingsConcurrentUpdates(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	store := SigningSettings{Path: path}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := store.Configure(context.Background(), CommitSigningRequest{}); err != nil {
				t.Error(err)
			}
			if err := SaveRuntimeConfigGitHubToken(path, InitConfig{}, "token-test-only"); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if _, err := store.Status(context.Background()); err != nil {
		t.Fatal(err)
	}
	if ReadRuntimeConfigString(path, "github_token") != "token-test-only" {
		t.Fatal("concurrent update lost")
	}
}

func TestSigningSettingsImportSurvivesIdentityFailure(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	// Avoid a real API request: an unavailable local transport is a setup error too.
	store := SigningSettings{Path: path, GitHub: func() gitsigning.GitHub { return gitsigning.GitHub{BaseURL: "://invalid"} }}
	raw := signingTestPrivateKey(t)
	state, err := store.Configure(context.Background(), CommitSigningRequest{PrivateKey: raw, Passphrase: "test-passphrase"})
	if !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("expected a setup error when GitHub identity cannot be resolved, got %v", err)
	}
	if !state.Configured || state.PublicKey == "" {
		t.Fatalf("imported key should remain visible even if identity resolution fails: %+v", state)
	}
	// The key must also be persisted, not just returned in this one response.
	status, err := store.Status(context.Background())
	if err != nil || !status.Configured || status.PublicKey != state.PublicKey {
		t.Fatalf("imported key was not persisted: %+v %v", status, err)
	}
}

// signingTestRunner stands in for git so signing checks stay hermetic.
type signingTestRunner struct{}

func (signingTestRunner) Run(context.Context, execx.Command) (execx.Result, error) {
	return execx.Result{}, nil
}

func TestSigningSettingsFailedEnableKeepsTasksHeld(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			json.NewEncoder(w).Encode(map[string]any{"login": "test-bot", "id": 123, "name": "Test Bot"})
			return
		}
		// No registered signing key, so enabling must fail after the import.
		json.NewEncoder(w).Encode([]map[string]string{})
	}))
	defer server.Close()

	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "config.json")
	store := SigningSettings{
		Path:   path,
		Runner: signingTestRunner{},
		GitHub: func() gitsigning.GitHub {
			return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()}
		},
	}
	if err := store.save(gitsigning.Config{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	req := CommitSigningRequest{Enabled: true, PrivateKey: signingTestPrivateKey(t), Passphrase: "test-passphrase"}
	if _, err := store.Configure(ctx, req); !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("unregistered key accepted: %v", err)
	}
	state, err := store.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Enabled {
		t.Fatal("failed enable turned signing off; tasks would run unsigned")
	}
	if !state.Configured {
		t.Fatal("imported key was not retained")
	}
	// The key is saved but GitHub does not list it, so it cannot sign a task
	// commit. A saved key alone satisfies the local check, so the failed enable
	// has to keep holding submissions instead of reopening them.
	held := store.SetupRequirement()
	if !errors.Is(held, ErrSigningSetupRequired) {
		t.Fatalf("an imported but unregistered key reopened submissions: %v", held)
	}
	if annotated := store.ApplySetupRequirement(CommitSigningState{}); !annotated.SetupRequired {
		t.Fatalf("ui state should carry the hold: %+v", annotated)
	}
}

func TestSigningSubmissionWaitsForReplacementValidation(t *testing.T) {
	t.Parallel()
	raw, public := signingTestKeyPair(t)
	replacement := signingTestPrivateKey(t)
	var block atomic.Bool
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			if block.CompareAndSwap(true, false) {
				close(reached)
				<-release
			}
			json.NewEncoder(w).Encode(map[string]any{"login": "test-bot", "id": 123})
			return
		}
		// Only the original key is registered; replacement must keep tasks held.
		json.NewEncoder(w).Encode([]map[string]string{{"key": public}})
	}))
	t.Cleanup(server.Close)
	t.Cleanup(unblock)
	store := SigningSettings{
		Path: filepath.Join(t.TempDir(), "config.json"), Runner: signingTestRunner{},
		GitHub: func() gitsigning.GitHub { return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()} },
	}
	ctx := t.Context()
	if _, err := store.Configure(ctx, CommitSigningRequest{Enabled: true, PrivateKey: raw, Passphrase: "test-passphrase"}); err != nil {
		t.Fatal(err)
	}
	// Keep the watchdog separate from the callers so a slow race run cannot
	// cancel them while the test deliberately holds validation open.
	watchdog, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	block.Store(true)
	configured := make(chan error, 1)
	go func() {
		_, err := store.Configure(ctx, CommitSigningRequest{Enabled: true, PrivateKey: replacement, Passphrase: "test-passphrase"})
		configured <- err
	}()
	select {
	case <-reached:
	case err := <-configured:
		t.Fatalf("replacement returned before reaching validation: %v", err)
	case <-watchdog.Done():
		t.Fatal("replacement never reached validation")
	}
	submitted := make(chan error, 1)
	go func() { submitted <- store.SubmissionRequirement(ctx) }()
	snapshotLoaded := make(chan error, 1)
	go func() {
		_, err := store.ValidatedSnapshot(ctx)
		snapshotLoaded <- err
	}()
	select {
	case err := <-submitted:
		t.Fatalf("submission returned before replacement validation finished: %v", err)
	case err := <-snapshotLoaded:
		t.Fatalf("snapshot loaded before replacement validation finished: %v", err)
	case <-time.After(200 * time.Millisecond):
	case <-watchdog.Done():
		t.Fatal("timed out while checking that callers wait for validation")
	}
	if snapshot, ready, err := store.TryValidatedSnapshot(ctx, nil); snapshot != nil || ready || err != nil {
		t.Fatalf("TryValidatedSnapshot() during replacement = (%v, %t, %v), want unavailable", snapshot, ready, err)
	}
	canceledCtx, cancelCaller := context.WithCancel(ctx)
	cancelCaller()
	if err := store.SubmissionRequirement(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled SubmissionRequirement() = %v, want context cancellation", err)
	}
	if snapshot, err := store.ValidatedSnapshot(canceledCtx); snapshot != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ValidatedSnapshot() = (%v, %v), want context cancellation", snapshot, err)
	}
	unblock()
	select {
	case err := <-configured:
		if !errors.Is(err, gitsigning.ErrSetup) {
			t.Fatalf("unregistered replacement = %v, want setup error", err)
		}
	case <-watchdog.Done():
		t.Fatal("replacement did not finish after validation was released")
	}
	select {
	case err := <-submitted:
		if !errors.Is(err, ErrSigningSetupRequired) {
			t.Fatalf("unregistered replacement admitted task: %v", err)
		}
	case <-watchdog.Done():
		t.Fatal("submission did not finish after replacement validation")
	}
	select {
	case err := <-snapshotLoaded:
		if !errors.Is(err, ErrSigningSetupRequired) {
			t.Fatalf("unregistered replacement loaded into snapshot: %v", err)
		}
	case <-watchdog.Done():
		t.Fatal("snapshot load did not finish after replacement validation")
	}
}

// A held submission revalidates the saved key against GitHub, so a queue of
// them must share one check per interval and must never let a concurrent
// recheck publish its verdict over a newer failing one.
func TestSigningSubmissionRequirementThrottlesRechecks(t *testing.T) {
	t.Parallel()
	var checks atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		checks.Add(1)
		// A different account than the saved one, so every check fails and the
		// hold stays in place for the whole test.
		json.NewEncoder(w).Encode(map[string]any{"login": "test-bot", "id": 123, "name": "Test Bot"})
	}))
	defer server.Close()

	var clock sync.Mutex
	now := time.Now()
	store := SigningSettings{
		Path:   filepath.Join(t.TempDir(), "config.json"),
		Runner: signingTestRunner{},
		GitHub: func() gitsigning.GitHub {
			return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()}
		},
		Now: func() time.Time {
			clock.Lock()
			defer clock.Unlock()
			return now
		},
	}
	if err := store.save(gitsigning.Config{Enabled: true, KeyID: "abc123"}); err != nil {
		t.Fatal(err)
	}
	// The state a held submission starts from: a saved key this boot rejected.
	store.holdBoot(errors.New("startup signing check failed"))

	ctx := context.Background()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := store.SubmissionRequirement(ctx); err == nil {
				t.Error("submission admitted while the saved key still fails its checks")
			}
		}()
	}
	wg.Wait()
	if got := checks.Load(); got != 1 {
		t.Fatalf("held submissions ran %d GitHub checks, want 1 within the recheck interval", got)
	}

	clock.Lock()
	now = now.Add(signingRecheckInterval)
	clock.Unlock()
	if err := store.SubmissionRequirement(ctx); err == nil {
		t.Fatal("submission admitted after the interval while the key still fails")
	}
	if got := checks.Load(); got != 2 {
		t.Fatalf("checks after the recheck interval = %d, want 2", got)
	}
}

// A runtime configuration that cannot be read or parsed is not something the
// signing form can fix, so it must not be reported as the saved-key hold.
func TestApplySetupRequirementSeparatesConfigErrorsFromTheHold(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"commit_signing":`), 0600); err != nil {
		t.Fatal(err)
	}
	state := SigningSettings{Path: path}.ApplySetupRequirement(CommitSigningState{})
	if state.SetupRequired {
		t.Fatalf("unreadable configuration reported as a missing-key hold: %+v", state)
	}
	if !strings.Contains(state.Message, "invalid runtime configuration") {
		t.Fatalf("configuration failure not explained: %+v", state)
	}
}

func TestSigningSettingsMissingKeyFailsClosed(t *testing.T) {
	t.Parallel()
	store := SigningSettings{Path: filepath.Join(t.TempDir(), "config.json")}
	if err := store.save(gitsigning.Config{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	// Avoid a real API request: an unavailable local transport is a setup error too.
	store.GitHub = func() gitsigning.GitHub { return gitsigning.GitHub{BaseURL: "://invalid"} }
	if _, err := store.Snapshot(context.Background()); !errors.Is(err, gitsigning.ErrSetup) {
		t.Fatalf("enabled missing config accepted: %v", err)
	}
}

func TestSigningQuotaHoldRecoversWithSavedKey(t *testing.T) {
	t.Parallel()
	raw, public := signingTestKeyPair(t)
	var limited atomic.Bool
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path == "/user" {
			json.NewEncoder(w).Encode(map[string]any{"login": "test-bot", "id": 123})
			return
		}
		if limited.Load() {
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			return
		}
		json.NewEncoder(w).Encode([]map[string]string{{"key": public}})
	}))
	defer server.Close()
	now := time.Now()
	store := SigningSettings{Path: filepath.Join(t.TempDir(), "config.json"), Runner: signingTestRunner{}, Now: func() time.Time { return now }, GitHub: func() gitsigning.GitHub { return gitsigning.GitHub{BaseURL: server.URL, Client: server.Client()} }}
	ctx := t.Context()
	if _, err := store.Configure(ctx, CommitSigningRequest{Enabled: true, PrivateKey: raw, Passphrase: "test-passphrase"}); err != nil {
		t.Fatal(err)
	}
	before, err := store.config()
	if err != nil {
		t.Fatal(err)
	}
	limited.Store(true)
	if err := store.SubmissionRequirement(ctx); !errors.Is(err, ErrSigningSetupRequired) {
		t.Fatalf("missing hold: %v", err)
	}
	state := store.ApplySetupRequirement(signingState(before))
	if !state.SetupRequired || state.Registration != "pending" || !strings.Contains(state.Message, "signing key registration verification pending") {
		t.Fatalf("unexpected state: %+v", state)
	}
	count := calls.Load()
	now = now.Add(time.Minute)
	if err := store.SubmissionRequirement(ctx); err == nil {
		t.Fatal("submission accepted during cooldown")
	}
	if snapshot, err := store.ValidatedSnapshot(ctx); snapshot != nil || err == nil {
		t.Fatal("held task received signing material")
	}
	if _, err := store.Verify(ctx); err == nil {
		t.Fatal("verification succeeded during cooldown")
	}
	if calls.Load() != count {
		t.Fatal("GitHub contacted before retry deadline")
	}
	limited.Store(false)
	now = now.Add(time.Minute)
	if err := store.SubmissionRequirement(ctx); err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.ValidatedSnapshot(ctx)
	if err != nil || snapshot == nil || snapshot.Config != before {
		t.Fatalf("saved signing key did not recover: %v", err)
	}
}
