package agentruntime

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pelletier/go-toml/v2"
)

var ErrCodexAuthRequired = errors.New("Codex authentication required; sign in again in the harness runtime")

const codexAuthFailureFile = ".agent00-auth-required"

// CodexHome resolves the operator's persistent home before task HOME isolation.
func CodexHome(environ []string) (string, error) {
	if len(environ) == 0 {
		environ = os.Environ()
	}
	values := make(map[string]string)
	for _, entry := range environ {
		if key, value, ok := strings.Cut(entry, "="); ok {
			values[key] = strings.TrimSpace(value)
		}
	}
	home := values["CODEX_HOME"]
	if home == "" {
		if values["HOME"] == "" {
			return "", fmt.Errorf("CODEX_HOME or HOME is required for persistent Codex credentials")
		}
		home = filepath.Join(values["HOME"], ".codex")
	}
	return filepath.Abs(home)
}

// CodexSession owns the credential lock. On Unix, pass ChildFiles to the child
// so it retains the lock if the harness exits while Codex is still running.
type CodexSession struct {
	file           *os.File
	profileLock    *os.File
	release        sync.Once
	invocationHome string
	generation     string
	pooled         bool
}

func (s *CodexSession) Isolated() bool { return s.invocationHome != "" }

func (s *CodexSession) Home() string {
	if s.Isolated() {
		return s.invocationHome
	}
	return filepath.Dir(s.file.Name())
}

// Environment pins the child to its leased profile and, in pool mode,
// prevents ambient credential or state overrides from crossing profiles.
func (s *CodexSession) Environment(env []string) []string {
	if len(env) == 0 {
		env = os.Environ()
	}
	pooled := s.Isolated() || s.pooled
	env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "CODEX_HOME":
			return true
		case "CODEX_SQLITE_HOME", "OPENAI_API_KEY", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN":
			return pooled
		}
		return false
	})
	return append(env, "CODEX_HOME="+s.Home())
}

func (s *CodexSession) Release() {
	s.release.Do(func() {
		if s.Isolated() {
			_ = os.RemoveAll(s.invocationHome)
		}
		_ = s.file.Close()
		if s.profileLock != nil {
			_ = s.profileLock.Close()
		}
	})
}

func (s *CodexSession) ChildFiles() []*os.File {
	if runtime.GOOS == "windows" {
		return nil
	}
	if s.profileLock != nil {
		return []*os.File{s.file, s.profileLock}
	}
	return []*os.File{s.file}
}

// AcquireCodexSession serializes Codex processes sharing a login, including
// device login. A kernel lock is released even if the harness crashes. Hold it
// until the child has exited; normal Codex execution rotates and saves tokens.
func AcquireCodexSession(ctx context.Context, home string) (*CodexSession, error) {
	return AcquireCodexSessionWithAdmission(ctx, home, nil, nil)
}

// AcquireCodexSessionWithAdmission yields workspace admission while waiting for a login.
func AcquireCodexSessionWithAdmission(ctx context.Context, home string, yield func(), admit func(context.Context) error) (*CodexSession, error) {
	return acquireAvailableSession(ctx, home, trySession, func() ([]string, error) { return []string{home}, nil }, nil, yield, admit)
}

func trySession(home string) (*CodexSession, error) { return trySessionLock(home, false) }

func trySessionLock(home string, shared bool) (*CodexSession, error) {
	if err := os.MkdirAll(home, 0o700); err != nil {
		return nil, fmt.Errorf("prepare persistent Codex home: %w", err)
	}
	file, err := os.OpenFile(filepath.Join(home, ".agent00-session.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open Codex session lock: %w", err)
	}
	locked, err := tryCodexFileLock(file, shared)
	if err != nil || !locked {
		file.Close()
		if err != nil {
			return nil, fmt.Errorf("lock Codex session: %w", err)
		}
		return nil, nil
	}
	return &CodexSession{file: file}, nil
}

// SignedInHomes lists eligible independent logins. Pool mode requires file-backed
// credentials so each slot can be associated with a distinct refresh token.
func SignedInHomes(primary string) ([]string, error) {
	homes, _, err := signedInHomes(primary)
	return homes, err
}

// SignedInSlots reports eligible signed-in leases up to the worker limit.
func SignedInSlots(primary string, workers int) int {
	homes, pooled, err := signedInHomes(primary)
	if err != nil {
		return 0
	}
	if !pooled && CodexWorkerLoginAvailable(primary) {
		return workers
	}
	return min(workers, len(homes))
}

// A profile can retain auth.json after switching credential stores.
func codexUsesFileCredentials(home string) (bool, error) {
	config, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("read Codex credential store configuration: %w", err)
	}
	var settings struct {
		CredentialStore string `toml:"cli_auth_credentials_store"`
	}
	if toml.Unmarshal(config, &settings) != nil {
		return false, nil
	}
	return settings.CredentialStore == "" || settings.CredentialStore == "file", nil
}

func signedInHomes(primary string) ([]string, bool, error) {
	// Keep independent profiles beside the primary home so granting access
	// to a selected profile does not grant access to other profiles.
	profiles := filepath.Clean(primary) + "-profiles"
	// Unavailable optional profiles leave the native primary login usable.
	info, err := os.Lstat(profiles)
	if err != nil || !info.IsDir() {
		return []string{primary}, false, CheckCodexAuthentication(primary)
	}
	entries, err := os.ReadDir(profiles)
	if err != nil {
		return []string{primary}, false, CheckCodexAuthentication(primary)
	}
	var extras []string
	for _, entry := range entries {
		if entry.IsDir() {
			extras = append(extras, filepath.Join(profiles, entry.Name()))
		}
	}
	var homes []string
	generations := map[[sha256.Size]byte]bool{}
	// Check the extras first so a profile awaiting login leaves the primary
	// on its usual worker or native authentication path.
	for _, home := range append(extras, primary) {
		if home == primary && len(homes) == 0 {
			return []string{primary}, false, CheckCodexAuthentication(primary)
		}
		fileBacked, err := codexUsesFileCredentials(home)
		if err != nil || !fileBacked {
			continue
		}
		authPath := filepath.Join(home, "auth.json")
		info, err := os.Lstat(authPath)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if err := CheckCodexAuthentication(home); err != nil {
			continue
		}
		data, err := os.ReadFile(authPath)
		if err != nil {
			continue
		}
		var auth struct {
			Tokens struct {
				RefreshToken string `json:"refresh_token"`
			} `json:"tokens"`
		}
		if json.Unmarshal(data, &auth) != nil || auth.Tokens.RefreshToken == "" {
			continue
		}
		// A busy login remains eligible. A permanent lock error would
		// prevent a worker from using this home even after admission.
		session, err := trySession(home)
		if err != nil {
			continue
		}
		if session != nil {
			session.Release()
		}
		generation := sha256.Sum256([]byte(auth.Tokens.RefreshToken))
		if generations[generation] {
			return nil, true, errors.New("pooled Codex homes share a refresh token; sign in independently in each home")
		}
		generations[generation] = true
		if home == primary {
			homes = slices.Insert(homes, 0, home)
		} else {
			homes = append(homes, home)
		}
	}
	return homes, true, nil
}

// AcquireSignedInSession checks every eligible login before yielding admission.
func AcquireSignedInSession(ctx context.Context, primary string, yield func(), admit func(context.Context) error) (*CodexSession, error) {
	var workers int
	if runtime.GOOS != "windows" && ctx != nil {
		workers, _ = ctx.Value(codexWorkersKey{}).(int)
	}
	var pooled bool
	tryPrimary := func() (*CodexSession, error) {
		if err := CheckCodexAuthentication(primary); err != nil {
			return nil, err
		}
		if workers > 1 {
			return tryWorkerSession(primary, workers)
		}
		return trySession(primary)
	}
	try := func(home string) (*CodexSession, error) {
		if !pooled {
			return tryPrimary()
		}
		session, err := trySession(home)
		if session != nil {
			session.pooled = true
		}
		return session, err
	}
	eligible := func() ([]string, error) {
		homes, independent, err := signedInHomes(primary)
		pooled = independent
		return homes, err
	}
	return acquireAvailableSession(ctx, primary, try, eligible, tryPrimary, yield, admit)
}

// Serialize slot selection in arrival order within each service pool. The
// kernel lock still protects credentials across processes and restarts.
var sessionTurns = struct {
	sync.Mutex
	pools map[string][]chan struct{}
}{pools: make(map[string][]chan struct{})}

func joinSessionQueue(pool string) (chan struct{}, func()) {
	turn := make(chan struct{})
	sessionTurns.Lock()
	if len(sessionTurns.pools[pool]) == 0 {
		close(turn)
	}
	sessionTurns.pools[pool] = append(sessionTurns.pools[pool], turn)
	sessionTurns.Unlock()
	return turn, func() {
		sessionTurns.Lock()
		defer sessionTurns.Unlock()
		queue := sessionTurns.pools[pool]
		i := slices.Index(queue, turn)
		queue = slices.Delete(queue, i, i+1)
		if len(queue) == 0 {
			delete(sessionTurns.pools, pool)
			return
		}
		sessionTurns.pools[pool] = queue
		if i == 0 {
			close(queue[0])
		}
	}
}

func acquireAvailableSession(ctx context.Context, primary string, try func(string) (*CodexSession, error), eligible func() ([]string, error), tryPrimary func() (*CodexSession, error), yield func(), admit func(context.Context) error) (*CodexSession, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	turn, leave := joinSessionQueue(filepath.Clean(primary))
	leave = sync.OnceFunc(leave)
	defer leave()
	waited := false
	yieldOnce := func() {
		if !waited && yield != nil {
			yield()
			waited = true
		}
	}
	select {
	case <-turn:
	default:
		yieldOnce()
		select {
		case <-turn:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		homes, err := eligible()
		if err != nil {
			return nil, err
		}
		var lockErr error
		var session *CodexSession
		busy := false
		for _, home := range homes {
			candidate, err := try(home)
			if err != nil {
				if lockErr == nil {
					lockErr = err
				}
				continue
			}
			if candidate == nil {
				busy = true
				continue
			}
			session = candidate
			break
		}
		if session == nil && !busy && lockErr != nil {
			if tryPrimary == nil || slices.Contains(homes, primary) {
				return nil, lockErr
			}
			// Pool mode can exclude a primary with native credentials.
			session, err = tryPrimary()
			if err != nil {
				return nil, errors.Join(lockErr, err)
			}
		}
		if session != nil {
			// Other waiters may now claim other homes. Keep this lease across
			// readmission so a later arrival cannot force another workspace yield.
			leave()
			if waited && admit != nil {
				if err := admit(ctx); err != nil {
					session.Release()
					return nil, err
				}
			}
			return session, nil
		}
		yieldOnce()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// CodexAuthenticationFailure recognizes provider login failures, not arbitrary
// MCP HTTP 401s. Call only when the Codex invocation has actually failed.
func CodexAuthenticationFailure(text string) bool {
	text = strings.ToLower(text)
	for _, marker := range []string{
		"refresh_token_reused", "refresh_token_expired", "refresh_token_invalidated",
		"refresh token was already used", "refresh token has already been used",
		"refresh token has expired", "refresh token has been revoked",
		"could not parse your authentication token", "unauthorized_unknown",
		"codex authentication required", "not logged in",
	} {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

// CheckCodexAuthentication remembers a failed credential generation across
// tasks and restarts. A fresh auth.json from an external login recovers it.
// Only a digest is stored; tokens never enter the marker, task tree, or logs.
func CheckCodexAuthentication(home string) error {
	marker, err := os.ReadFile(filepath.Join(home, codexAuthFailureFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Codex authentication state: %w", err)
	}
	fingerprint, err := codexAuthFingerprint(home)
	if err != nil {
		return err
	}
	if string(marker) == fingerprint {
		return ErrCodexAuthRequired
	}
	return nil
}

// MarkCodexAuthenticationRequired must be called while holding the session lock.
func MarkCodexAuthenticationRequired(home string) error {
	fingerprint, err := codexAuthFingerprint(home)
	if err != nil {
		return err
	}
	return writeCodexMarker(home, codexAuthFailureFile, fingerprint)
}

func writeCodexMarker(home, name, fingerprint string) error {
	file, err := os.CreateTemp(home, name+"-*")
	if err != nil {
		return fmt.Errorf("record Codex authentication failure: %w", err)
	}
	defer os.Remove(file.Name())
	_, writeErr := file.WriteString(fingerprint)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		return fmt.Errorf("write Codex authentication state: %w", err)
	}
	return os.Rename(file.Name(), filepath.Join(home, name))
}

// ClearCodexAuthenticationRequired is used after a successful device login.
func ClearCodexAuthenticationRequired(home string) error {
	err := os.Remove(filepath.Join(home, codexAuthFailureFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func codexAuthFingerprint(home string) (string, error) {
	content, err := os.ReadFile(filepath.Join(home, "auth.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "keyring-or-missing", nil
	}
	if err != nil {
		return "", fmt.Errorf("read Codex credential generation: %w", err)
	}
	return fmt.Sprintf("%x", sha256.Sum256(content)), nil
}
