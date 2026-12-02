package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/agentruntime"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/stringsx"
	"github.com/Molten-Bot/agent_00/internal/web"
)

const codexAuthProbeTimeout = 12 * time.Second
const codexAuthAutoStartRetryInterval = 3 * time.Second

var (
	deviceAuthURLPattern  = regexp.MustCompile(`https://auth\.openai\.com/[^\s]+`)
	deviceAuthCodePattern = regexp.MustCompile(`\b[A-Z0-9]{4,}-[A-Z0-9]{4,}\b`)
)

type codexAuthGate struct {
	mu sync.Mutex

	baseCtx context.Context
	runner  execx.Runner
	logf    func(string, ...any)

	command string

	runtimeConfigPath  string
	initCfg            localruntime.InitConfig
	requireGitHubToken bool

	required  bool
	ready     bool
	readyHome string
	state     string
	message   string

	authURL    string
	deviceCode string
	updatedAt  time.Time

	procRunning bool
	procCancel  context.CancelFunc
	procRelease func()
	authBlocked bool

	lastAutoStartAttempt time.Time
}

func newCodexAuthGateWithConfig(
	ctx context.Context,
	runner execx.Runner,
	command string,
	runtimeConfigPath string,
	initCfg localruntime.InitConfig,
	requireGitHubToken bool,
	logf func(string, ...any),
) *codexAuthGate {
	if runner == nil {
		runner = execx.OSRunner{}
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}

	command = strings.TrimSpace(command)
	if command == "" {
		command = agentruntime.HarnessCodex
	}

	g := &codexAuthGate{
		baseCtx:            ctx,
		runner:             runner,
		logf:               logf,
		command:            command,
		runtimeConfigPath:  strings.TrimSpace(runtimeConfigPath),
		initCfg:            initCfg,
		requireGitHubToken: requireGitHubToken,
		required:           true,
		ready:              false,
		state:              "needs_device_auth",
		message:            "Codex authorization is required before running tasks.",
		updatedAt:          time.Now().UTC(),
	}

	if blocked, state := g.githubTokenRequirementState(); blocked {
		g.mu.Lock()
		g.required = state.Required
		g.ready = state.Ready
		g.state = state.State
		g.message = state.Message
		g.updatedAt = time.Now().UTC()
		g.mu.Unlock()
		return g
	}
	if agentruntime.CodexAPIKeyMode() {
		return g
	}

	ready, probeMessage, home, probeErr := g.probe(ctx)
	autoStartDeviceAuth := false
	g.mu.Lock()
	if probeErr != nil {
		g.state = "error"
		g.message = probeErr.Error()
		g.updatedAt = time.Now().UTC()
		g.mu.Unlock()
		return g
	}
	if ready {
		g.ready = true
		g.readyHome = home
		g.state = "ready"
		if strings.TrimSpace(probeMessage) == "" {
			g.message = "Codex authorization is ready."
		} else {
			g.message = probeMessage
		}
	} else if strings.TrimSpace(probeMessage) != "" {
		g.message = probeMessage
		autoStartDeviceAuth = true
	} else {
		autoStartDeviceAuth = true
	}
	g.updatedAt = time.Now().UTC()
	g.mu.Unlock()

	if autoStartDeviceAuth {
		if _, err := g.StartDeviceAuth(context.Background()); err != nil {
			if g.logf != nil {
				g.logf("localruntime.auth status=warn action=start_codex_device_auth err=%q", err)
			}
		}
	}

	return g
}

func (g *codexAuthGate) Status(ctx context.Context) (web.AgentAuthState, error) {
	if g == nil {
		return readyAgentAuthState(), nil
	}

	if blocked, state := g.githubTokenRequirementState(); blocked {
		return state, nil
	}
	if agentruntime.CodexAPIKeyMode() {
		return g.apiKeyStatus(), nil
	}

	home, err := g.updateAuthenticationFailure()
	if err != nil {
		return web.AgentAuthState{}, err
	}
	needsProbe := false
	g.mu.Lock()
	// A fallback home needs its own login check before admitting work.
	if g.ready && g.readyHome != "" && g.readyHome != home {
		g.ready = false
		g.authBlocked = true
	}
	if !g.ready && !g.procRunning && (strings.TrimSpace(g.state) == "needs_configure" || g.authBlocked) {
		needsProbe = true
	}
	g.mu.Unlock()

	if needsProbe {
		ready, probeMessage, home, probeErr := g.probe(ctx)
		g.mu.Lock()
		if probeErr != nil {
			g.ready = false
			g.state = "error"
			g.message = probeErr.Error()
			g.updatedAt = time.Now().UTC()
		} else if ready {
			g.authBlocked = false
			g.ready = true
			g.readyHome = home
			g.state = "ready"
			g.message = normalizeCodexStatusMessage(probeMessage)
			g.updatedAt = time.Now().UTC()
		} else {
			g.ready = false
			g.state = "needs_device_auth"
			g.message = stringsx.FirstNonEmpty(probeMessage, "Codex is not logged in. Device authorization is required.")
			g.updatedAt = time.Now().UTC()
		}
		g.mu.Unlock()
	}

	autoStartDeviceAuth := false
	g.mu.Lock()
	if strings.TrimSpace(g.command) != "" &&
		!g.ready && !g.procRunning && strings.TrimSpace(g.state) == "needs_device_auth" &&
		strings.TrimSpace(g.authURL) == "" && strings.TrimSpace(g.deviceCode) == "" {
		now := time.Now().UTC()
		if g.lastAutoStartAttempt.IsZero() || now.Sub(g.lastAutoStartAttempt) >= codexAuthAutoStartRetryInterval {
			g.lastAutoStartAttempt = now
			autoStartDeviceAuth = true
		}
	}
	g.mu.Unlock()

	if autoStartDeviceAuth {
		if _, err := g.StartDeviceAuth(context.Background()); err != nil {
			if g.logf != nil {
				g.logf("localruntime.auth status=warn action=start_codex_device_auth err=%q", err)
			}
		}
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snapshotLocked(), nil
}

func (g *codexAuthGate) StartDeviceAuth(ctx context.Context) (web.AgentAuthState, error) {
	return g.startDeviceAuth(ctx, false)
}

func (g *codexAuthGate) Reauthenticate(ctx context.Context) (web.AgentAuthState, error) {
	return g.startDeviceAuth(ctx, true)
}

func (g *codexAuthGate) startDeviceAuth(ctx context.Context, reauthenticate bool) (web.AgentAuthState, error) {
	if g == nil {
		return readyAgentAuthState(), nil
	}

	if ctx == nil {
		ctx = context.Background()
	}
	if blocked, state := g.githubTokenRequirementState(); blocked {
		return state, fmt.Errorf("github token is required")
	}
	if agentruntime.CodexAPIKeyMode() {
		return g.apiKeyStatus(), nil
	}

	if _, err := g.updateAuthenticationFailure(); err != nil {
		return web.AgentAuthState{}, err
	}
	g.mu.Lock()
	if g.ready && !reauthenticate {
		snap := g.snapshotLocked()
		g.mu.Unlock()
		return snap, nil
	}
	if g.state == "error" && !reauthenticate {
		snap := g.snapshotLocked()
		err := fmt.Errorf("cannot start codex device auth: %s", strings.TrimSpace(g.message))
		g.mu.Unlock()
		return snap, err
	}
	if g.procRunning {
		if g.state == "" {
			g.state = "pending_device_auth"
		}
		snap := g.snapshotLocked()
		g.mu.Unlock()
		return snap, nil
	}
	g.procRunning = true // Reserve startup so concurrent UI polls cannot launch two logins.
	g.mu.Unlock()

	started := false
	defer func() {
		if !started {
			g.mu.Lock()
			g.procRunning = false
			g.mu.Unlock()
		}
	}()
	home, err := agentruntime.CodexHome(os.Environ())
	if err != nil {
		return web.AgentAuthState{}, err
	}
	lockCtx, lockCancel := context.WithTimeout(ctx, codexAuthProbeTimeout)
	defer lockCancel()
	release, err := agentruntime.AcquireCodexSession(lockCtx, home)
	if err != nil {
		return web.AgentAuthState{}, fmt.Errorf("wait for Codex login session: %w", err)
	}
	defer func() {
		if !started {
			release.Release()
		}
	}()

	if reauthenticate {
		// Keep cached login-status probes from accepting the old credentials.
		// The marker is cleared by successful login (or a fresh auth.json).
		if err := agentruntime.MarkCodexAuthenticationRequired(home); err != nil {
			return web.AgentAuthState{}, err
		}
		g.mu.Lock()
		g.ready = false
		g.authBlocked = true
		g.state = "needs_device_auth"
		g.authURL = ""
		g.deviceCode = ""
		g.mu.Unlock()
	}

	tmpDir, err := os.MkdirTemp("", "agent_00-codex-auth-*")
	if err != nil {
		snap, _ := g.Status(context.Background())
		return snap, fmt.Errorf("create codex device auth temp dir: %w", err)
	}

	baseCtx := g.baseCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	procCtx, cancel := context.WithCancel(baseCtx)
	cmd := exec.CommandContext(procCtx, g.command, "login", "--device-auth")
	cmd.Dir = tmpDir
	cmd.Env = append(os.Environ(), "CODEX_HOME="+home)
	cmd.ExtraFiles = release.ChildFiles()

	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		cancel()
		snap, _ := g.Status(context.Background())
		return snap, fmt.Errorf("open codex device auth stdout: %w", err)
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = os.RemoveAll(tmpDir)
		cancel()
		snap, _ := g.Status(context.Background())
		return snap, fmt.Errorf("open codex device auth stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(tmpDir)
		cancel()
		g.mu.Lock()
		g.state = "error"
		g.message = fmt.Sprintf("start codex device auth: %v", err)
		g.updatedAt = time.Now().UTC()
		snap := g.snapshotLocked()
		g.mu.Unlock()
		return snap, err
	}

	g.mu.Lock()
	started = true
	g.procRunning = true
	g.procRelease = release.Release
	g.procCancel = cancel
	g.state = "pending_device_auth"
	g.message = "Waiting for device authorization. Use the link and code, then click Done."
	g.updatedAt = time.Now().UTC()
	snap := g.snapshotLocked()
	g.mu.Unlock()

	go g.readDeviceAuthStream(stdoutPipe)
	go g.readDeviceAuthStream(stderrPipe)
	go g.waitDeviceAuth(cmd, tmpDir)

	return snap, nil
}

func (g *codexAuthGate) Verify(ctx context.Context) (web.AgentAuthState, error) {
	if g == nil {
		return readyAgentAuthState(), nil
	}

	if blocked, state := g.githubTokenRequirementState(); blocked {
		return state, nil
	}
	if agentruntime.CodexAPIKeyMode() {
		return g.apiKeyStatus(), nil
	}

	// A local login-status probe can still report the previous cached login.
	// Only successful completion of the current device login may make it ready.
	g.mu.Lock()
	if g.procRunning {
		g.state = "pending_device_auth"
		g.message = "Still waiting for authorization. Complete browser auth, then click Done."
		snap := g.snapshotLocked()
		g.mu.Unlock()
		return snap, nil
	}
	g.mu.Unlock()

	ready, probeMessage, home, probeErr := g.probe(ctx)

	g.mu.Lock()
	defer g.mu.Unlock()

	if probeErr != nil {
		g.ready = false
		g.state = "error"
		g.message = probeErr.Error()
		g.updatedAt = time.Now().UTC()
		return g.snapshotLocked(), probeErr
	}

	if ready {
		g.ready = true
		g.readyHome = home
		g.state = "ready"
		if strings.TrimSpace(probeMessage) == "" {
			g.message = "Codex authorization is ready."
		} else {
			g.message = probeMessage
		}
		g.updatedAt = time.Now().UTC()
		return g.snapshotLocked(), nil
	}

	if g.procRunning {
		g.state = "pending_device_auth"
		g.message = "Still waiting for authorization. Complete browser auth, then click Done."
	} else {
		g.state = "needs_device_auth"
		if strings.TrimSpace(probeMessage) == "" {
			g.message = "Codex is not logged in. Device authorization is required."
		} else {
			g.message = probeMessage
		}
	}
	g.ready = false
	g.updatedAt = time.Now().UTC()
	return g.snapshotLocked(), nil
}

func (g *codexAuthGate) Configure(ctx context.Context, rawInput string) (web.AgentAuthState, error) {
	if g == nil {
		return readyAgentAuthState(), nil
	}

	g.mu.Lock()
	runtimeConfigPath := g.runtimeConfigPath
	initCfg := g.initCfg
	runner := g.runner
	g.mu.Unlock()

	return configureGitHubTokenAndApply(
		ctx,
		agentruntime.HarnessCodex,
		runtimeConfigPath,
		initCfg,
		runner,
		rawInput,
		nil,
		func(token string) (web.AgentAuthState, error) {
			g.mu.Lock()
			g.initCfg.GitHubToken = token
			g.mu.Unlock()
			return g.Verify(context.Background())
		},
	)
}

func (g *codexAuthGate) readDeviceAuthStream(r io.ReadCloser) {
	scanProcessLines(r, g.ingestDeviceAuthLine)
}

func (g *codexAuthGate) ingestDeviceAuthLine(line string) {
	if g == nil {
		return
	}
	line = strings.TrimSpace(stripANSI(line))
	if line == "" {
		return
	}

	urlMatch := deviceAuthURLPattern.FindString(line)
	codeMatch := deviceAuthCodePattern.FindString(strings.ToUpper(line))
	if urlMatch == "" && codeMatch == "" {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	if urlMatch != "" {
		g.authURL = strings.TrimSpace(urlMatch)
	}
	if codeMatch != "" {
		g.deviceCode = strings.TrimSpace(codeMatch)
	}
	if !g.ready {
		g.state = "pending_device_auth"
		g.message = "Use the link and code above, then click Done."
	}
	g.updatedAt = time.Now().UTC()
}

func (g *codexAuthGate) waitDeviceAuth(cmd *exec.Cmd, tempDir string) {
	err := cmd.Wait()
	_ = os.RemoveAll(strings.TrimSpace(tempDir))

	g.mu.Lock()
	defer g.mu.Unlock()

	if g.procRelease != nil {
		defer g.procRelease()
		g.procRelease = nil
	}
	g.procRunning = false
	g.procCancel = nil

	if err == nil {
		home, homeErr := agentruntime.CodexHome(cmd.Env)
		if homeErr == nil {
			homeErr = agentruntime.ClearCodexAuthenticationRequired(home)
		}
		if homeErr != nil {
			g.ready = false
			g.state = "error"
			g.message = "Codex signed in but could not clear authentication failure state."
			g.updatedAt = time.Now().UTC()
			return
		}
		g.authBlocked = false
		g.readyHome = home
	}
	if g.ready {
		return
	}
	if err == nil {
		g.ready = true
		g.state = "ready"
		g.message = "Codex authorization is ready."
		g.updatedAt = time.Now().UTC()
		return
	}
	if g.baseCtx != nil && g.baseCtx.Err() != nil {
		return
	}
	if strings.TrimSpace(g.authURL) == "" || strings.TrimSpace(g.deviceCode) == "" {
		g.state = "needs_device_auth"
		g.message = "Device authorization did not complete. Click Done to retry."
		g.updatedAt = time.Now().UTC()
	}
}

func (g *codexAuthGate) apiKeyStatus() web.AgentAuthState {
	g.mu.Lock()
	defer g.mu.Unlock()
	ready, state, message := true, "ready", "Codex API-key mode configured. Parallel execution is subject to worker and provider capacity."
	if err := agentruntime.CheckCodexAPIKey(); err != nil {
		ready, state, message = false, "error", err.Error()
	}
	if g.ready != ready || g.state != state || g.message != message {
		g.ready, g.state, g.message = ready, state, message
		g.updatedAt = time.Now().UTC()
	}
	return g.snapshotLocked()
}

func (g *codexAuthGate) probe(ctx context.Context) (ready bool, message, home string, err error) {
	if g == nil {
		return true, "Codex authorization is ready.", "", nil
	}

	home, err = selectedCodexAuthHome()
	if errors.Is(err, agentruntime.ErrCodexAuthRequired) {
		return false, agentruntime.ErrCodexAuthRequired.Error(), "", nil
	}
	if err != nil {
		return false, "", "", err
	}
	ready, message, err = g.probeHome(ctx, home)
	return ready, message, home, err
}

func (g *codexAuthGate) probeHome(ctx context.Context, home string) (bool, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	tmpDir, err := os.MkdirTemp("", "agent_00-codex-auth-probe-*")
	if err != nil {
		return false, "", fmt.Errorf("create auth probe dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	probeCtx, cancel := context.WithTimeout(ctx, codexAuthProbeTimeout)
	defer cancel()

	res, runErr := g.runner.Run(probeCtx, execx.Command{
		Dir:  tmpDir,
		Name: g.command,
		Args: []string{"login", "status"},
		Env:  append(os.Environ(), "CODEX_HOME="+home),
	})

	combined := strings.TrimSpace(strings.Join([]string{res.Stdout, res.Stderr}, "\n"))
	combined = strings.TrimSpace(stripANSI(combined))
	combinedLower := strings.ToLower(combined)
	errLower := ""
	if runErr != nil {
		errLower = strings.ToLower(runErr.Error())
	}
	fullLower := strings.TrimSpace(combinedLower + " " + errLower)

	if runErr != nil && !strings.Contains(fullLower, "not logged in") && agentruntime.CodexAuthenticationFailure(fullLower) {
		return false, agentruntime.ErrCodexAuthRequired.Error(), nil
	}
	if runErr == nil {
		return true, normalizeCodexStatusMessage(combined), nil
	}
	if strings.Contains(fullLower, "not logged in") {
		return false, "Codex is not logged in. Device authorization is required.", nil
	}
	if strings.Contains(fullLower, "executable file not found") || strings.Contains(fullLower, "command not found") {
		return false, "", fmt.Errorf("codex CLI is not available on PATH")
	}
	if strings.Contains(fullLower, "logged in") {
		return true, normalizeCodexStatusMessage(combined), nil
	}
	if strings.Contains(fullLower, "api key") {
		return true, normalizeCodexStatusMessage(combined), nil
	}
	return false, stringsx.FirstNonEmpty(combined, "Unable to verify Codex authorization status."), nil
}

func selectedCodexAuthHome() (string, error) {
	home, err := agentruntime.CodexHome(os.Environ())
	if err != nil {
		return "", err
	}
	homes, err := agentruntime.SignedInHomes(home)
	if err != nil {
		return "", err
	}
	return homes[0], nil
}

// Re-read the shared failure marker even when the cached login status is ready.
// Task execution is the authority on whether the cached credentials still work.
func (g *codexAuthGate) updateAuthenticationFailure() (string, error) {
	home, err := selectedCodexAuthHome()
	if err == nil {
		return home, nil
	}
	if !errors.Is(err, agentruntime.ErrCodexAuthRequired) {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ready = false
	g.authBlocked = true
	if !g.procRunning {
		g.state = "needs_device_auth"
		g.message = agentruntime.ErrCodexAuthRequired.Error()
	}
	g.updatedAt = time.Now().UTC()
	return "", nil
}

func (g *codexAuthGate) snapshotLocked() web.AgentAuthState {
	state := strings.TrimSpace(g.state)
	if state == "" {
		if g.ready {
			state = "ready"
		} else {
			state = "needs_device_auth"
		}
	}
	return web.AgentAuthState{
		Harness:    agentruntime.HarnessCodex,
		Required:   g.required,
		Ready:      g.ready,
		State:      state,
		Message:    strings.TrimSpace(g.message),
		AuthURL:    strings.TrimSpace(g.authURL),
		DeviceCode: strings.TrimSpace(g.deviceCode),
		UpdatedAt:  g.updatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func (g *codexAuthGate) githubTokenRequirementState() (bool, web.AgentAuthState) {
	if g == nil || !g.requireGitHubToken {
		return false, web.AgentAuthState{}
	}

	g.mu.Lock()
	baseCtx := g.baseCtx
	runner := g.runner
	runtimeConfigPath := g.runtimeConfigPath
	initCfg := g.initCfg
	g.mu.Unlock()

	return githubTokenRequirementState(baseCtx, runner, agentruntime.HarnessCodex, runtimeConfigPath, initCfg)
}

func normalizeCodexStatusMessage(raw string) string {
	raw = strings.TrimSpace(stripANSI(raw))
	if raw == "" {
		return "Codex authorization is ready."
	}
	lower := strings.ToLower(raw)
	switch {
	case strings.Contains(lower, "logged in using an api key"):
		return "Logged in with OpenAI API key."
	case strings.Contains(lower, "logged in"):
		return "Codex login is ready."
	default:
		return "Codex authorization is ready."
	}
}

// codexSlots reports eligible signed-in leases up to the worker limit.
func codexSlots(workers int) int {
	if agentruntime.CodexAPIKeyMode() {
		if agentruntime.CheckCodexAPIKey() == nil {
			return workers
		}
		return 0
	}
	home, err := agentruntime.CodexHome(os.Environ())
	if err != nil {
		return 0
	}
	return agentruntime.SignedInSlots(home, workers)
}

func codexCapacityMessage(workers int, ready bool) string {
	slots := 0
	if ready {
		slots = codexSlots(workers)
	}
	return fmt.Sprintf("Codex execution slots: %d. Configured workers: %d.", slots, workers)
}
