package agentruntime

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

const workerRejectedFile = ".agent00-worker-access-rejected"

type codexWorkersKey struct{}

// WithCodexWorkers sets the maximum simultaneous signed-in leases for a service.
func WithCodexWorkers(ctx context.Context, workers int) context.Context {
	return context.WithValue(ctx, codexWorkersKey{}, workers)
}

// Keep the account and issuer metadata Codex needs for workspace routing.
// Only the persistent profile may present a refresh token to the provider.
type workerTokens struct {
	ID         string `json:"id_token"`
	Access     string `json:"access_token"`
	Account    string `json:"account_id"`
	Refresh    string `json:"refresh_token"`
	Owner      string `json:"login_owner_id,omitempty"`
	Provenance *struct {
		Issuer   string `json:"issuer"`
		ClientID string `json:"client_id"`
	} `json:"oauth_provenance,omitempty"`
}

type workerLoginSnapshot struct {
	credential []byte
	generation string
}

func workerLogin(home string) (*workerLoginSnapshot, error) {
	for _, key := range []string{"CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"} {
		if os.Getenv(key) != "" {
			return nil, nil
		}
	}
	// A profile that explicitly selects a credential backend may have an old
	// file from a previous login. Let the CLI resolve that backend itself.
	config, err := os.ReadFile(filepath.Join(home, "config.toml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var settings struct {
		CredentialStore string `toml:"cli_auth_credentials_store"`
	}
	if toml.Unmarshal(config, &settings) != nil || (settings.CredentialStore != "" && settings.CredentialStore != "file") {
		return nil, nil
	}
	path := filepath.Join(home, "auth.json")
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var auth struct {
		Mode        string       `json:"auth_mode"`
		LastRefresh time.Time    `json:"last_refresh"`
		Tokens      workerTokens `json:"tokens"`
	}
	if json.Unmarshal(data, &auth) != nil || auth.Mode != "chatgpt" {
		return nil, nil
	}
	if auth.Tokens.Account == "" || auth.Tokens.ID == "" || auth.Tokens.Refresh == "" {
		return nil, nil
	}
	parts := strings.Split(auth.Tokens.Access, ".")
	if len(parts) != 3 {
		return nil, nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct{ Exp int64 }
	if err != nil || json.Unmarshal(payload, &claims) != nil || time.Until(time.Unix(claims.Exp, 0)) < time.Hour {
		return nil, nil
	}
	rejected, err := os.ReadFile(filepath.Join(home, workerRejectedFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	generation := fmt.Sprintf("%x", sha256.Sum256(data))
	if string(rejected) == generation {
		return nil, nil
	}
	auth.Tokens.Refresh = ""
	credential, err := json.Marshal(auth)
	if err != nil {
		return nil, err
	}
	return &workerLoginSnapshot{credential: credential, generation: generation}, nil
}

func CodexWorkerLoginAvailable(home string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	data, err := workerLogin(home)
	return err == nil && data != nil
}

func tryWorkerSession(home string, workers int) (*CodexSession, error) {
	owner, err := trySessionLock(home, true)
	if err != nil || owner == nil {
		return nil, err
	}
	if err := CheckCodexAuthentication(home); err != nil {
		owner.Release()
		return nil, err
	}
	data, err := workerLogin(home)
	if err != nil {
		owner.Release()
		return nil, err
	}
	// Near expiry or on keyring-backed installations Codex runs with its
	// original credential, under the exclusive refresh lock.
	if data == nil {
		owner.Release()
		return trySession(home)
	}
	slot, err := tryWorkerSlot(home, workers, data.credential)
	if err != nil || slot == nil {
		owner.Release()
		return nil, err
	}
	slot.profileLock = owner.file
	slot.generation = data.generation
	return slot, nil
}

// RejectWorkerAccess routes the next use of this credential generation through
// native Codex renewal without invalidating the operator login.
func (s *CodexSession) RejectWorkerAccess() error {
	home := filepath.Dir(s.profileLock.Name())
	return writeCodexMarker(home, workerRejectedFile, s.generation)
}

func tryWorkerSlot(home string, workers int, data []byte) (*CodexSession, error) {
	profile, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	for i := range workers {
		dir := filepath.Join(home, ".agent00-workers", strconv.Itoa(i))
		canonical, err := resolveSandboxPath(dir)
		if err != nil {
			return nil, err
		}
		if canonical != filepath.Join(profile, ".agent00-workers", strconv.Itoa(i)) {
			return nil, errors.New("Codex worker directory must not be a symlink")
		}
		slot, err := trySession(dir)
		if err != nil {
			return nil, err
		}
		if slot == nil {
			continue
		}
		slot.invocationHome = filepath.Join(dir, "home")
		if err := prepareWorkerHome(home, slot.invocationHome, data); err != nil {
			slot.Release()
			return nil, fmt.Errorf("prepare private Codex worker home: %w", err)
		}
		return slot, nil
	}
	return nil, nil
}

func prepareWorkerHome(source, dest string, login []byte) error {
	// The kernel lease excludes a surviving child after a service restart.
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	if err := os.Mkdir(dest, 0700); err != nil {
		return err
	}
	if err := copyCodexRules(source, dest); err != nil {
		return err
	}
	config, err := os.ReadFile(filepath.Join(source, "config.toml"))
	if err == nil {
		if err = os.WriteFile(filepath.Join(dest, "config.toml"), config, 0600); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	// These are inputs to Codex instructions and policy resolution. Keep the
	// operator's configured skills and global instructions available in each home.
	for _, name := range []string{"AGENTS.md", "AGENTS.override.md", "skills", "agents", "requirements.toml"} {
		path := filepath.Join(source, name)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if err := os.Symlink(path, filepath.Join(dest, name)); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(dest, "auth.json"), login, 0600)
}
