package agentruntime

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

type catalogRunner struct {
	t           *testing.T
	reject      bool
	unavailable bool
	checkProbe  func(execx.Command)
}

func (r catalogRunner) Run(_ context.Context, cmd execx.Command) (execx.Result, error) {
	if !slices.Equal(cmd.Args, []string{"--version"}) {
		r.t.Fatalf("unexpected version probe %v", cmd.Args)
	}
	return execx.Result{Stdout: "cli 1.2.3\n"}, nil
}
func (r catalogRunner) RunStream(_ context.Context, cmd execx.Command, line execx.StreamLineHandler) (execx.Result, error) {
	if r.checkProbe != nil {
		r.checkProbe(cmd)
	}
	if cmd.StdinFile == nil || cmd.Args[0] != "app-server" {
		r.t.Fatal("expected app-server session")
	}
	if err := cmd.StdinFile.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		r.t.Fatal(err)
	}
	scanner := bufio.NewScanner(cmd.StdinFile)
	request := func(method string) map[string]any {
		r.t.Helper()
		if !scanner.Scan() {
			r.t.Fatal("missing request", method)
		}
		var m map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &m); err != nil || m["method"] != method {
			r.t.Fatal(m, err)
		}
		return m
	}
	request("initialize")
	line("stdout", `{"id":1,"result":{}}`)
	request("initialized")
	request("model/list")
	if r.unavailable {
		line("stdout", `{"id":2,"error":{"code":-32601,"message":"method unavailable"}}`)
		return execx.Result{}, nil
	}
	if r.reject {
		line("stdout", `{"id":2,"error":{"code":-32600,"message":"provider unavailable"}}`)
		return execx.Result{}, nil
	}
	line("stdout", `{"id":2,"result":{"data":[{"model":"text-only","isDefault":true,"inputModalities":["text"]},{"model":"fast","supportedReasoningEfforts":[{"reasoningEffort":"low"}]}],"nextCursor":"page2"}}`)
	m := request("model/list")
	if m["params"].(map[string]any)["cursor"] != "page2" {
		r.t.Fatalf("missing cursor: %v", m)
	}
	line("stdout", `{"id":3,"result":{"data":[{"model":"deep","supportedReasoningEfforts":[{"reasoningEffort":"xhigh"},{"reasoningEffort":"max"},{"reasoningEffort":"ultra"}]}]}}`)
	return execx.Result{}, context.Canceled
}

func TestCodexAPIKeyModelDiscovery(t *testing.T) {
	t.Setenv("HARNESS_CODEX_AUTH_MODE", "api-key")
	t.Setenv("OPENAI_API_KEY", "model-discovery-fixture")
	persistent := t.TempDir()
	opts := RunOptions{
		Env: []string{"CODEX_HOME=" + persistent, "CODEX_API_KEY=ignored", "OPENAI_API_KEY=ignored", "CODEX_ACCESS_TOKEN=ignored"},
		AcquireCodexSession: func(context.Context, string) (*CodexSession, error) {
			return nil, errors.New("model discovery tried to acquire the device login")
		},
	}
	var home string
	runner := catalogRunner{t: t, checkProbe: func(cmd execx.Command) {
		var err error
		home, err = CodexHome(cmd.Env)
		if err != nil || home == persistent || len(cmd.InheritedFiles) != 0 {
			t.Fatal("probe did not use isolated state")
		}
		if strings.Contains(strings.Join(cmd.Env, "\n"), "ignored") {
			t.Fatal("probe inherited provider credentials")
		}
	}}
	selection, err := Default().ResolveModel(t.Context(), runner, persistent, opts, "easy")
	if err != nil || selection.Model != "fast" || selection.Effort != "low" {
		t.Fatalf("model selection = %+v, %v", selection, err)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("model probe state survived exit: %v", err)
	}
}

func TestComplexitySelectionReachesRuntimeCommand(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		harness, level, wantModel, wantEffort, opusOverride string
		image                                               bool
	}{
		{harness: "codex", level: "easy", wantModel: "fast", wantEffort: "low"},
		{harness: "codex", level: "standard", wantModel: "text-only"},
		{harness: "codex", level: "advanced", wantModel: "deep", wantEffort: "ultra", image: true},
		{harness: "claude", level: "easy", wantModel: "haiku"},
		{harness: "claude", level: "standard", wantModel: "sonnet"},
		{harness: "claude", level: "advanced", wantModel: "opus"},
		{harness: "claude", level: "advanced", wantModel: "provider-model", opusOverride: "provider-model"},
	} {
		name := tc.harness + "/" + tc.level
		if tc.opusOverride != "" {
			name += "/provider-override"
		}
		t.Run(name, func(t *testing.T) {
			rt, _ := Resolve(tc.harness, "test-cli")
			dir := t.TempDir()
			opts := RunOptions{Env: []string{"CODEX_HOME=" + dir}}
			if tc.opusOverride != "" {
				opts.Env = append(opts.Env, "ANTHROPIC_DEFAULT_OPUS_MODEL="+tc.opusOverride)
			}
			if tc.image {
				opts.ImagePaths = []string{"image.png"}
			}
			sel, err := rt.ResolveModel(t.Context(), catalogRunner{t: t}, dir, opts, tc.level)
			if err != nil || sel.Model != tc.wantModel || sel.Effort != tc.wantEffort || sel.Version != "cli 1.2.3" {
				t.Fatalf("selection=%+v err=%v", sel, err)
			}
			opts.Model, opts.ReasoningEffort = sel.Model, sel.Effort
			cmd, err := rt.BuildCommand(dir, "task prompt", opts)
			i := slices.Index(cmd.Args, "--model")
			if err != nil || i < 0 || i+1 >= len(cmd.Args) || cmd.Args[i+1] != tc.wantModel || cmd.Stdin != "task prompt" {
				t.Fatal(cmd.Args, err)
			}
			effortIndex := slices.IndexFunc(cmd.Args, func(arg string) bool {
				return strings.HasPrefix(arg, "model_reasoning_effort=")
			})
			if tc.wantEffort == "" {
				if effortIndex >= 0 {
					t.Fatalf("unexpected reasoning effort override in %v", cmd.Args)
				}
			} else if effortIndex < 1 || cmd.Args[effortIndex-1] != "-c" || cmd.Args[effortIndex] != fmt.Sprintf("model_reasoning_effort=%q", tc.wantEffort) {
				t.Fatalf("missing reasoning effort %q in %v", tc.wantEffort, cmd.Args)
			}
		})
	}
}

func TestCatalogRejectionAndCancellation(t *testing.T) {
	t.Parallel()
	rt := Default()
	dir := t.TempDir()
	opts := RunOptions{Env: []string{"CODEX_HOME=" + dir}}
	if _, err := rt.ResolveModel(t.Context(), catalogRunner{t: t, reject: true}, dir, opts, "easy"); err == nil {
		t.Fatal("provider rejection was ignored")
	}
	selection, err := rt.ResolveModel(t.Context(), catalogRunner{t: t, unavailable: true}, dir, opts, "standard")
	if err != nil || selection.Model != "" || selection.Source != "cli-default-fallback" {
		t.Fatal(selection, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := rt.ResolveModel(ctx, catalogRunner{t: t}, dir, opts, "easy"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
