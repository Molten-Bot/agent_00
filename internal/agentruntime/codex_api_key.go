package agentruntime

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/Molten-Bot/agent_00/internal/workspace"
)

var (
	ErrCodexAPIKeyMissing  = errors.New("Codex API-key mode requires OPENAI_API_KEY in the harness runtime")
	ErrCodexAPIKeyRejected = errors.New("Codex API key rejected; replace OPENAI_API_KEY and restart the harness")
	rejectedCodexAPIKeys   sync.Map
)

// CodexAPIKeyMode is explicit because API usage and device login have different
// billing, capabilities, and authentication lifecycles.
func CodexAPIKeyMode() bool { return os.Getenv("HARNESS_CODEX_AUTH_MODE") == "api-key" }

func CheckCodexAPIKey() error {
	_, err := codexAPIKey()
	return err
}

func codexAPIKey() (string, error) {
	key := strings.TrimSpace(os.Getenv("OPENAI_API_KEY"))
	if key == "" {
		return "", ErrCodexAPIKeyMissing
	}
	if _, rejected := rejectedCodexAPIKeys.Load(sha256.Sum256([]byte(key))); rejected {
		return "", ErrCodexAPIKeyRejected
	}
	return key, nil
}

// RecordCodexAPIKeyRejection blocks this generation in the running harness.
// The child environment identifies the failed generation even during rotation.
func RecordCodexAPIKeyRejection(key string) {
	rejectedCodexAPIKeys.Store(sha256.Sum256([]byte(key)), struct{}{})
}

func CodexAPIKeyRejection(line string) bool {
	line = strings.ToLower(line)
	return strings.Contains(line, "invalid_api_key") ||
		strings.Contains(line, "incorrect api key provided") ||
		strings.Contains(line, "api key has been revoked")
}

// PrepareCodexAPIInvocation gives an exec or model probe a private state
// directory. Only exec accepts the native CODEX_API_KEY environment override.
func PrepareCodexAPIInvocation(opts RunOptions, forExecution bool) (RunOptions, func(), error) {
	key, err := codexAPIKey()
	if err != nil {
		return opts, nil, err
	}
	env := opts.Env
	if len(env) == 0 {
		env = os.Environ()
	}
	persistent, err := CodexHome(env)
	if err != nil {
		return opts, nil, err
	}
	var parent string
	if root := strings.TrimSpace(opts.WorkspaceDir); root != "" {
		absolute, err := resolveSandboxPath(root)
		if err != nil {
			return opts, nil, fmt.Errorf("resolve agent workspace: %w", err)
		}
		// Keep invocation state inside the sandbox's task-local IO root.
		parent = filepath.Join(absolute, workspace.AgentIODirName, "config")
		resolved, err := resolveSandboxPath(parent)
		if err != nil {
			return opts, nil, fmt.Errorf("resolve Codex invocation parent: %w", err)
		}
		if resolved != parent {
			return opts, nil, fmt.Errorf("Codex invocation parent must not be a symlink")
		}
		if err := os.MkdirAll(parent, 0o700); err != nil {
			return opts, nil, fmt.Errorf("prepare Codex invocation parent: %w", err)
		}
	}
	home, err := os.MkdirTemp(parent, "agent00-codex-invocation-")
	if err != nil {
		return opts, nil, fmt.Errorf("prepare isolated Codex home: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(home) }
	if err := copyCodexRules(persistent, home); err != nil {
		cleanup()
		return opts, nil, err
	}
	opts.Env = slices.DeleteFunc(slices.Clone(env), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "CODEX_HOME", "CODEX_SQLITE_HOME", "CODEX_API_KEY", "CODEX_ACCESS_TOKEN", "OPENAI_API_KEY":
			return true
		}
		return false
	})
	opts.Env = append(opts.Env, "CODEX_HOME="+home)
	if forExecution {
		opts.Env = append(opts.Env, "CODEX_API_KEY="+key)
		opts.codexAPIKey = true
	} else {
		// Model discovery uses the CLI's local catalog with this empty login.
		// It has no reason to connect to a provider or have provider secrets.
		opts.Env = slices.DeleteFunc(opts.Env, func(entry string) bool {
			return strings.HasPrefix(entry, "OPENAI_BASE_URL=")
		})
	}
	return opts, cleanup, nil
}

func copyCodexRules(source, destination string) error {
	source = filepath.Join(source, "rules")
	entries, err := os.ReadDir(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read Codex rules for isolated invocation: %w", err)
	}
	destination = filepath.Join(destination, "rules")
	if err := os.Mkdir(destination, 0o700); err != nil {
		return fmt.Errorf("prepare isolated Codex rules: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".rules") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(source, entry.Name()))
		if err != nil {
			return fmt.Errorf("read Codex rule for isolated invocation: %w", err)
		}
		if err := os.WriteFile(filepath.Join(destination, entry.Name()), data, 0o600); err != nil {
			return fmt.Errorf("write isolated Codex rule: %w", err)
		}
	}
	return nil
}
