package execx

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/diagnostic"
)

// Command describes a subprocess execution.
type Command struct {
	Dir  string
	Name string
	Args []string
	// Env optionally replaces the subprocess environment. When empty, the
	// subprocess inherits the current process environment.
	Env []string
	// InheritedFiles keeps Unix session locks alive in a child even if its
	// parent harness exits. These handles are not exposed to command output.
	InheritedFiles []*os.File
	// Stdin is optional input piped to the command's stdin.
	Stdin string
	// StdinFile supplies interactive protocol input instead of a fixed prompt.
	StdinFile *os.File
	// StdoutWriter receives raw stdout in place of capturing or streaming it.
	StdoutWriter io.Writer
	// OmitFailureDetails keeps arguments and buffered output out of errors.
	// The caller can extract a diagnostic after stripping sensitive output.
	OmitFailureDetails bool
	// OmitOutputLogs asks the caller to keep stdout and stderr out of activity logs.
	OmitOutputLogs bool
	// Started persists process identity before execution is acknowledged. A
	// failure terminates the process group. Exited runs after Wait completes.
	Started func(int) error
	Exited  func(int)
	// BeforeReap runs on Linux after the child exits, while its PID is still reserved.
	BeforeReap  func(int)
	StartFailed func()
}

// Result is subprocess output.
type Result struct {
	Stdout string
	Stderr string
}

// StreamLineHandler receives one output line from a subprocess stream.
type StreamLineHandler func(stream, line string)

// Runner executes subprocesses.
type Runner interface {
	Run(ctx context.Context, cmd Command) (Result, error)
}

// StreamRunner is an optional runner that can stream line-by-line output.
type StreamRunner interface {
	RunStream(ctx context.Context, cmd Command, handler StreamLineHandler) (Result, error)
}

// OSRunner executes commands via os/exec.
type OSRunner struct{}

// Run executes cmd and captures output.
func (OSRunner) Run(ctx context.Context, cmd Command) (Result, error) {
	return runWithStream(ctx, cmd, nil)
}

// RunStream executes cmd, streams output lines to handler, and captures output.
func (OSRunner) RunStream(ctx context.Context, cmd Command, handler StreamLineHandler) (Result, error) {
	return runWithStream(ctx, cmd, handler)
}

func runWithStream(ctx context.Context, cmd Command, handler StreamLineHandler) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	c := exec.CommandContext(ctx, cmd.Name, cmd.Args...)
	c.WaitDelay = 5 * time.Second
	c.ExtraFiles = cmd.InheritedFiles
	configureCommandProcessGroup(c)
	if cmd.Dir != "" {
		c.Dir = cmd.Dir
	}
	if len(cmd.Env) > 0 {
		c.Env = append([]string(nil), cmd.Env...)
	} else {
		c.Env = os.Environ()
	}
	if cmd.StdinFile != nil {
		c.Stdin = cmd.StdinFile
	} else if cmd.Stdin != "" {
		c.Stdin = strings.NewReader(cmd.Stdin)
	}

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	stdoutEmitter := lineEmitter{stream: "stdout", handler: handler}
	stderrEmitter := lineEmitter{stream: "stderr", handler: handler}
	c.Stdout = cmd.StdoutWriter
	if c.Stdout == nil {
		c.Stdout = io.MultiWriter(&stdout, &stdoutEmitter)
	}
	c.Stderr = io.MultiWriter(&stderr, &stderrEmitter)

	startAt := time.Now()
	err := c.Start()
	diagnostic.Started(ctx, cmd.Name, startAt, err)
	if err != nil && cmd.StartFailed != nil {
		cmd.StartFailed()
	}
	if err == nil {
		var startErr error
		if cmd.Started != nil {
			startErr = cmd.Started(c.Process.Pid)
			if startErr != nil {
				terminateCommandProcessGroup(c)
			}
		}
		// Start initializes c.Process. A cancellation watcher must not read it
		// while Start is still writing it, or survive after this run returns.
		done := make(chan struct{})
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			select {
			case <-ctx.Done():
				terminateCommandProcessGroup(c)
			case <-done:
			}
		}()
		if startErr == nil && cmd.BeforeReap != nil {
			beforeProcessReap(c.Process.Pid, cmd.BeforeReap)
		}
		err = c.Wait()
		close(done)
		<-watcherDone
		if cmd.Exited != nil {
			cmd.Exited(c.Process.Pid)
		}
		if startErr != nil {
			err = startErr
		}
	}
	stdoutEmitter.Flush()
	stderrEmitter.Flush()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String()}
	if err != nil {
		if cmd.OmitFailureDetails {
			return res, fmt.Errorf("run %s: %w", cmd.Name, err)
		}
		if detail := commandFailureDetail(res); detail != "" {
			return res, fmt.Errorf("run %s %v: %w (%s)", cmd.Name, cmd.Args, err, detail)
		}
		return res, fmt.Errorf("run %s %v: %w", cmd.Name, cmd.Args, err)
	}
	return res, nil
}

func commandFailureDetail(res Result) string {
	if detail := summarizeOutputTail(res.Stderr); detail != "" {
		return detail
	}
	return summarizeOutputTail(res.Stdout)
}

func summarizeOutputTail(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSpace(text)
	if text == "" {
		return ""
	}

	lines := strings.Split(text, "\n")
	tail := make([]string, 0, 3)
	for i := len(lines) - 1; i >= 0 && len(tail) < 3; i-- {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			continue
		}
		tail = append(tail, line)
	}
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}

	summary := strings.Join(tail, " | ")
	const maxSummaryChars = 320
	if len(summary) > maxSummaryChars {
		summary = summary[:maxSummaryChars-3] + "..."
	}
	return summary
}

type lineEmitter struct {
	stream  string
	handler StreamLineHandler
	pending bytes.Buffer
}

func (w *lineEmitter) Write(p []byte) (int, error) {
	if w == nil || w.handler == nil {
		return len(p), nil
	}

	w.pending.Write(p)
	for {
		data := w.pending.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}

		line := string(data[:idx])
		if strings.HasSuffix(line, "\r") {
			line = strings.TrimSuffix(line, "\r")
		}
		w.handler(w.stream, line)
		w.pending.Next(idx + 1)
	}

	return len(p), nil
}

func (w *lineEmitter) Flush() {
	if w == nil || w.handler == nil || w.pending.Len() == 0 {
		return
	}
	line := w.pending.String()
	if strings.HasSuffix(line, "\r") {
		line = strings.TrimSuffix(line, "\r")
	}
	w.pending.Reset()
	w.handler(w.stream, line)
}
