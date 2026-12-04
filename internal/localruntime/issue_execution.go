package localruntime

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

type IssueRecoveryConfig struct {
	MaxAttempts        int `json:"max_attempts,omitempty"`
	StepTimeoutSeconds int `json:"step_timeout_seconds,omitempty"`
	RetryDelaySeconds  int `json:"retry_delay_seconds,omitempty"`
	MaxBackoffSeconds  int `json:"max_backoff_seconds,omitempty"`
}

func (c IssueRecoveryConfig) Defaults() IssueRecoveryConfig {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.StepTimeoutSeconds <= 0 {
		c.StepTimeoutSeconds = 7200
	}
	if c.RetryDelaySeconds <= 0 {
		c.RetryDelaySeconds = 60
	}
	if c.MaxBackoffSeconds <= 0 {
		c.MaxBackoffSeconds = 3600
	}
	return c
}

func (c IssueRecoveryConfig) RetryDeadline(now time.Time, id string, failures int, cause error) time.Time {
	deadline := now.Add(c.RetryDelay(id, failures))
	var rate *githubutil.RateLimitError
	if errors.As(cause, &rate) && rate.RetryAt.After(deadline) {
		return rate.RetryAt
	}
	return deadline
}

func (c IssueRecoveryConfig) RetryDelay(id string, failures int) time.Duration {
	seconds := c.RetryDelaySeconds
	for i := 1; i < failures && seconds < c.MaxBackoffSeconds; i++ {
		if seconds > c.MaxBackoffSeconds/5 {
			seconds = c.MaxBackoffSeconds
		} else {
			seconds *= 5
		}
	}
	seconds = min(seconds, c.MaxBackoffSeconds)
	// Stable jitter survives restarts and makes tests deterministic.
	jitter := 0
	if len(id) > 0 {
		jitter = int(id[0]) % max(1, seconds/5)
	}
	return time.Duration(min(seconds+jitter, c.MaxBackoffSeconds)) * time.Second
}

func IssueExecutionKey(issue *config.GitHubIssueConfig) string {
	return fmt.Sprintf("issue-%x", sha256.Sum256([]byte(fmt.Sprintf("%s#%d", strings.ToLower(issue.Repository), issue.Number))))
}

// TryLock is nonblocking. The open descriptor, not a PID or a timestamp, owns
// the lock. Never unlink lock files: a surviving child may still hold the inode.
func (s *IssueClaimStore) TryLock(key string) (*os.File, error) {
	if s == nil || s.Root == "" || strings.ContainsAny(key, "/\\.") || key == "" {
		return nil, fmt.Errorf("invalid issue lock")
	}
	root := filepath.Join(s.Root, "locks")
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(root, key), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	ok, err := tryIssueLock(f)
	if !ok || err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

type issueControlLock struct {
	file *os.File
}

// TryControlLock acquires the worker's lock for recovery or a liveness probe.
// The returned handle stays in the controller and is never passed to workers.
func (s *IssueClaimStore) TryControlLock(key string) (*issueControlLock, error) {
	file, err := s.TryLock(key)
	if file == nil {
		return nil, err
	}
	return &issueControlLock{file: file}, nil
}

func (l *issueControlLock) Close() error {
	return ReleaseUnhandedIssueLock(l.file)
}

// ReleaseUnhandedIssueLock releases a lock that has never been handed to a
// worker. Workers close their descriptors so surviving subprocesses retain it.
func ReleaseUnhandedIssueLock(file *os.File) error {
	// A concurrent fork can retain the open file description until exec.
	// Unlock explicitly so that reference cannot delay recovery or dispatch.
	return errors.Join(unlockIssueLock(file), file.Close())
}

// IssueRunner keeps the worker lock in every subprocess, including agents.
// It also bounds pipe draining after process exit in OSRunner.
type IssueRunner struct {
	Runner   execx.Runner
	Lock     *os.File
	Check    func(context.Context) error
	Store    *IssueClaimStore
	RecordID string

	preflight func(context.Context) error
}

// WithCommandPreflight adds a command guard that runs after ownership verification.
func (r IssueRunner) WithCommandPreflight(preflight func(context.Context) error) execx.Runner {
	r.preflight = preflight
	return r
}

func (r IssueRunner) Run(ctx context.Context, cmd execx.Command) (execx.Result, error) {
	if err := r.check(ctx, cmd); err != nil {
		return execx.Result{}, err
	}
	var err error
	cmd, err = r.track(cmd)
	if err != nil {
		return execx.Result{}, err
	}
	cmd.InheritedFiles = append(cmd.InheritedFiles, r.Lock)
	return r.Runner.Run(ctx, cmd)
}
func (r IssueRunner) RunStream(ctx context.Context, cmd execx.Command, line execx.StreamLineHandler) (execx.Result, error) {
	if err := r.check(ctx, cmd); err != nil {
		return execx.Result{}, err
	}
	var trackErr error
	cmd, trackErr = r.track(cmd)
	if trackErr != nil {
		return execx.Result{}, trackErr
	}
	cmd.InheritedFiles = append(cmd.InheritedFiles, r.Lock)
	if stream, ok := r.Runner.(execx.StreamRunner); ok {
		return stream.RunStream(ctx, cmd, line)
	}
	res, err := r.Runner.Run(ctx, cmd)
	if res.Stdout != "" {
		line("stdout", res.Stdout)
	}
	if res.Stderr != "" {
		line("stderr", res.Stderr)
	}
	return res, err
}

func (r IssueRunner) track(cmd execx.Command) (execx.Command, error) {
	if r.Store == nil {
		return cmd, nil
	}
	boot, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	bootID := strings.TrimSpace(string(boot))
	namespace := issueProcessNamespace(os.DirFS("/proc"))
	if err := r.Store.Update(r.RecordID, func(record *IssueClaimRecord) error {
		if bootID != "" && record.ProcessBootID != "" && bootID != record.ProcessBootID {
			record.ProcessGroups = nil
		}
		if len(record.ProcessGroups) == 0 {
			record.ProcessBootID = bootID
			record.ProcessPIDNamespace = namespace
			record.ProcessSandboxes = nil
		} else if record.requiresProcessPIDNamespace() && (namespace == "" || namespace != record.ProcessPIDNamespace) {
			return errors.New("tracked subprocesses are in an unverified PID namespace")
		}
		record.ProcessUncertain = true
		return nil
	}); err != nil {
		return cmd, err
	}
	cmd.Started = func(pid int) error {
		return r.Store.Update(r.RecordID, func(record *IssueClaimRecord) error {
			record.ProcessGroups = append(record.ProcessGroups, pid)
			delete(record.ProcessSandboxes, pid)
			record.ProcessUncertain = false
			return nil
		})
	}
	cmd.StartFailed = func() {
		_ = r.Store.Update(r.RecordID, func(record *IssueClaimRecord) error { record.ProcessUncertain = false; return nil })
	}
	var sandbox IssueSandboxProcess
	cmd.BeforeReap = func(pid int) {
		sandbox = issueGroupSandbox(pid)
	}
	cmd.Exited = func(pid int) {
		alive, err := processGroupAlive(pid)
		stopped := err == nil && !alive
		if !stopped && (sandbox.PID == "" || bootID == "") {
			return
		}
		// A failed update leaves conservative evidence of a possibly live group.
		_ = r.Store.Update(r.RecordID, func(record *IssueClaimRecord) error {
			if stopped {
				record.ProcessGroups = slices.DeleteFunc(record.ProcessGroups, func(group int) bool { return group == pid })
				delete(record.ProcessSandboxes, pid)
				record.ProcessUncertain = false
			} else if record.ProcessBootID == bootID {
				if record.ProcessSandboxes == nil {
					record.ProcessSandboxes = make(map[int]IssueSandboxProcess)
				}
				record.ProcessSandboxes[pid] = sandbox
			}
			return nil
		})
	}
	return cmd, nil
}

// IssueProcessesStopped distinguishes proven termination from an orphaned
// process group or a crash between dispatch intent and process registration.
func IssueProcessesStopped(record IssueClaimRecord) (bool, error) {
	return (IssueProcessProbe{}).withDefaults().stopped(record)
}

// IssueProcessProbe reads process evidence. The zero value uses the host.
type IssueProcessProbe struct {
	Proc       fs.FS
	GroupAlive func(int) (bool, error)
}

// IssueSandboxProcess identifies a sandbox observed before its group leader was reaped.
type IssueSandboxProcess struct {
	PID          string `json:"pid"`
	StartTicks   int64  `json:"startTicks"`
	PIDNamespace string `json:"pidNamespace"`
}

func (p IssueProcessProbe) stopped(record IssueClaimRecord) (bool, error) {
	if !record.ProcessUncertain && len(record.ProcessGroups) == 0 {
		return true, nil
	}
	boot, err := fs.ReadFile(p.Proc, "sys/kernel/random/boot_id")
	if currentBoot := strings.TrimSpace(string(boot)); err == nil && currentBoot != "" &&
		record.ProcessBootID != "" && currentBoot != record.ProcessBootID {
		return true, nil
	}
	if record.ProcessUncertain {
		return false, fmt.Errorf("subprocess start was interrupted; termination requires explicit confirmation")
	}
	// ESRCH only proves absence in the caller's PID namespace.
	if record.requiresProcessPIDNamespace() {
		namespace := issueProcessNamespace(p.Proc)
		for _, group := range record.ProcessGroups {
			if namespace == "" || record.groupPIDNamespace(group) != namespace {
				return false, nil
			}
		}
	}
	for _, pid := range record.ProcessGroups {
		alive, err := p.GroupAlive(pid)
		if err != nil {
			return false, err
		}
		if alive {
			return false, nil
		}
	}
	return true, nil
}

func (record IssueClaimRecord) requiresProcessPIDNamespace() bool {
	return runtime.GOOS == "linux" || record.ProcessPIDNamespace != "" || len(record.ProcessSandboxes) != 0
}

func (record IssueClaimRecord) groupPIDNamespace(group int) string {
	if record.ProcessPIDNamespace != "" {
		return record.ProcessPIDNamespace
	}
	return record.ProcessSandboxes[group].PIDNamespace
}

// IssueMergeProcessesQuiesced checks the host for quiescence after a confirmed merge.
// The caller must hold the issue control lock.
func IssueMergeProcessesQuiesced(record IssueClaimRecord) (bool, error) {
	return (IssueProcessProbe{}).MergeProcessesQuiesced(record)
}

// MergeProcessesQuiesced allows reservation cleanup if the worker finished and
// only orphaned sandbox monitors remain. The caller must hold the issue control lock.
func (p IssueProcessProbe) MergeProcessesQuiesced(record IssueClaimRecord) (bool, error) {
	p = p.withDefaults()
	stopped, err := p.stopped(record)
	if stopped || err != nil || !record.PRMerged() || record.StoppedAt.IsZero() {
		return stopped, err
	}
	return p.orphanedSandboxGroups(record)
}

func (p IssueProcessProbe) withDefaults() IssueProcessProbe {
	if p.Proc == nil {
		p.Proc = os.DirFS("/proc")
	}
	if p.GroupAlive == nil {
		p.GroupAlive = processGroupAlive
	}
	return p
}

func (r IssueRunner) check(ctx context.Context, cmd execx.Command) error {
	if r.Check != nil {
		for _, arg := range cmd.Args {
			if arg == "push" || arg == "create" || arg == "merge" || arg == "edit" || arg == "ready" {
				if err := r.Check(ctx); err != nil {
					return err
				}
				break
			}
		}
	}
	if r.preflight != nil {
		return r.preflight(ctx)
	}
	return nil
}

type StepTimeoutError struct {
	Step    string
	Timeout time.Duration
}

func (e *StepTimeoutError) Error() string {
	return fmt.Sprintf("workflow step %s exceeded %s", e.Step, e.Timeout)
}

// StepWatchdog resets only on a different semantic workflow step. Output and
// heartbeats never reset it. A generation prevents a racing old timer from
// canceling a task that has already advanced.
type StepWatchdog struct {
	mu         sync.Mutex
	step       string
	generation uint64
	timer      *time.Timer
	deadline   time.Time
	timeout    time.Duration
	cancel     context.CancelCauseFunc
	closed     bool
}

func NewStepWatchdog(timeout time.Duration, cancel context.CancelCauseFunc) *StepWatchdog {
	return &StepWatchdog{timeout: timeout, cancel: cancel}
}
func (w *StepWatchdog) Advance(step string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.step == step {
		return false
	}
	w.step = step
	w.startTimer(w.timeout)
	return true
}

// Pause excludes workspace admission from the current step's time budget.
// The returned function resumes the remaining budget for that same step.
func (w *StepWatchdog) Pause() func() {
	w.mu.Lock()
	defer w.mu.Unlock()
	remaining := time.Until(w.deadline)
	if w.closed || w.timer == nil || remaining <= 0 || !w.timer.Stop() {
		return func() {}
	}
	w.timer = nil
	w.generation++
	generation := w.generation
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.closed && generation == w.generation {
			w.startTimer(remaining)
		}
	}
}

func (w *StepWatchdog) startTimer(remaining time.Duration) {
	w.generation++
	generation := w.generation
	step := w.step
	if w.timer != nil {
		w.timer.Stop()
	}
	w.deadline = time.Now().Add(remaining)
	w.timer = time.AfterFunc(remaining, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if !w.closed && generation == w.generation {
			w.cancel(&StepTimeoutError{Step: step, Timeout: w.timeout})
		}
	})
}
func (w *StepWatchdog) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.timer != nil {
		w.timer.Stop()
	}
}
