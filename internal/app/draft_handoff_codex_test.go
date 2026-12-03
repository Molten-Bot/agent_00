package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

// Keep the reviewer and its shell sandbox real. The loopback model returns a
// clean verdict only after Codex sends back evidence from the tool call.
func runSymlinkedCodexReview(t *testing.T, ctx context.Context, cmd execx.Command, base, head string, outcome reviewOutcome) (execx.Result, error) {
	t.Helper()
	const toolID = "call_inspect_checkout"
	const proof = "verified repaired checkout"
	verdict, err := json.Marshal(outcome)
	if err != nil {
		return execx.Result{}, err
	}
	command := fmt.Sprintf(`set -eu
test "$(git rev-parse HEAD)" = %[2]s
test "$(git diff --name-only %[1]s...%[2]s)" = work.txt
test "$(git show %[2]s:work.txt)" = VERIFIED
printf '%%s\n' '%[3]s'`, base, head, proof)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Input []struct {
				Type   string          `json:"type"`
				CallID string          `json:"call_id"`
				Output json.RawMessage `json:"output"`
			} `json:"input"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		}
		if r.Method != http.MethodPost || r.URL.Path != "/responses" || json.NewDecoder(r.Body).Decode(&request) != nil {
			http.Error(w, "expected a Responses API request", http.StatusBadRequest)
			return
		}
		for _, input := range request.Input {
			if input.Type == "function_call_output" && input.CallID == toolID {
				output := strings.TrimSpace(codexToolOutput(input.Output))
				if output[strings.LastIndexByte(output, '\n')+1:] != proof {
					t.Errorf("Codex shell did not verify the repaired checkout: %s", input.Output)
					http.Error(w, "checkout inspection failed", http.StatusBadRequest)
					return
				}
				writeCodexReviewResponse(w, "resp_verified", map[string]any{
					"type": "message", "id": "msg_review", "role": "assistant", "status": "completed",
					"content": []map[string]any{{"type": "output_text", "text": string(verdict), "annotations": []any{}}},
				})
				return
			}
		}
		for _, tool := range request.Tools {
			if tool.Name == "exec_command" || tool.Name == "shell_command" {
				key := "cmd"
				if tool.Name == "shell_command" {
					key = "command"
				}
				args, _ := json.Marshal(map[string]any{key: command, "login": false})
				writeCodexReviewResponse(w, "resp_inspect", map[string]any{
					"type": "function_call", "id": "fc_inspect", "call_id": toolID,
					"name": tool.Name, "arguments": string(args), "status": "completed",
				})
				return
			}
		}
		t.Error("Codex did not offer a shell tool")
		http.Error(w, "shell tool unavailable", http.StatusBadRequest)
	}))
	defer server.Close()

	// Use a fresh Codex home and a local provider without authentication.
	// Preserve the harness-generated review permissions and checkout directory.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "CODEX_HOME=" + t.TempDir(), "NO_PROXY=127.0.0.1"}
	cmd.Args = append(cmd.Args, "--model", "gpt-5.4",
		"-c", `model_provider="fixture"`,
		"-c", `model_providers.fixture={name="Fixture",wire_api="responses",base_url=`+strconv.Quote(server.URL)+`}`)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := (execx.OSRunner{}).Run(ctx, cmd)
	if err != nil {
		return res, fmt.Errorf("symlinked Codex review failed: %w\n%s", err, res.Stderr)
	}
	return res, nil
}

func writeCodexReviewResponse(w http.ResponseWriter, id string, item map[string]any) {
	w.Header().Set("Content-Type", "text/event-stream")
	for _, event := range []map[string]any{
		{"type": "response.output_item.done", "output_index": 0, "item": item},
		{"type": "response.completed", "response": map[string]any{"id": id}},
	} {
		data, _ := json.Marshal(event)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
}

// Codex tool output can be a string or a single text content item.
func codexToolOutput(data json.RawMessage) string {
	var text string
	if json.Unmarshal(data, &text) == nil {
		return text
	}
	var items []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(data, &items) == nil && len(items) == 1 && items[0].Type == "input_text" {
		return items[0].Text
	}
	return ""
}
