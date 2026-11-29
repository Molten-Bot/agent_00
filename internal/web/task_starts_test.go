package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIssueStartContinuesAfterRequestEnds(t *testing.T) {
	t.Parallel()
	fixture := newAutomationGitHub()
	s := automationServer(t, fixture)
	serviceCtx, stop := context.WithCancel(context.Background())
	defer stop()
	release := make(chan struct{})
	settings := s.ReviewSettingsStatus
	s.ReviewSettingsStatus = func(ctx context.Context) (ReviewSettingsState, error) {
		select {
		case <-release:
			if err := ctx.Err(); err != nil {
				return ReviewSettingsState{}, err
			}
			return settings(ctx)
		case <-ctx.Done():
			return ReviewSettingsState{}, ctx.Err()
		}
	}
	handler := s.handler(serviceCtx)
	requestCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	const body = `{"repo":"https://github.com/acme/repo","prompt":"Fix backlog","githubIssue":{"repository":"acme/repo","number":17,"url":"https://github.com/acme/repo/issues/17"}}`
	request := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/api/local-prompt", strings.NewReader(body))
	request.Header.Set("Prefer", "respond-async")
	request.Header.Set(taskSourceHeader, "github_issues")
	accepted := httptest.NewRecorder()
	handler.ServeHTTP(accepted, request)
	cancel()

	location := accepted.Header().Get("Location")
	if accepted.Code != http.StatusAccepted || location == "" || strings.Contains(accepted.Body.String(), "request_id") {
		t.Fatalf("expected issue start receipt, got %d %s", accepted.Code, accepted.Body.String())
	}
	status := func() *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, location, nil))
		return response
	}
	if pending := status(); pending.Code != http.StatusAccepted || !strings.Contains(pending.Body.String(), `"pending":true`) {
		t.Fatalf("expected pending start, got %d %s", pending.Code, pending.Body.String())
	}
	close(release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		result := status()
		if result.Code == http.StatusAccepted && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		var queued struct {
			RequestID string `json:"request_id"`
		}
		if result.Code != http.StatusOK || json.Unmarshal(result.Body.Bytes(), &queued) != nil || queued.RequestID != "request-1" {
			t.Fatalf("expected queued task, got %d %s", result.Code, result.Body.String())
		}
		break
	}
	records, err := s.IssueClaims.List()
	if err != nil || len(records) != 1 || records[0].RequestID != "request-1" {
		t.Fatalf("expected durable issue claim for dispatched task, got %v (%v)", records, err)
	}
}

func TestTaskStartReceiptsFromStudioAndChat(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		source         string
		path           string
		settingsError  error
		expectedStatus int
	}{
		{name: "prompt", source: "prompt", path: "/api/local-prompt", expectedStatus: http.StatusOK},
		{name: "library", source: "library", path: "/api/library/run", expectedStatus: http.StatusOK},
		{name: "json", source: "json", path: "/api/local-prompt", expectedStatus: http.StatusOK},
		{name: "chat", source: "chat", path: "/api/local-prompt", expectedStatus: http.StatusOK},
		{
			name: "unavailable settings", source: "chat", path: "/api/local-prompt",
			settingsError: errors.New("settings unavailable"), expectedStatus: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			release := make(chan struct{})
			waitForRelease := func(ctx context.Context) error {
				select {
				case <-release:
					return ctx.Err()
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			s := Server{
				Broker: NewBroker(),
				ReviewSettingsStatus: func(ctx context.Context) (ReviewSettingsState, error) {
					if err := waitForRelease(ctx); err != nil {
						return ReviewSettingsState{}, err
					}
					return ReviewSettingsState{ChatEnabled: true, JSONEnabled: true}, tc.settingsError
				},
				SubmitLocalPrompt: func(ctx context.Context, _ []byte) (string, error) {
					return "task-" + tc.source, waitForRelease(ctx)
				},
			}
			ts := httptest.NewServer(s.handler(ctx))
			defer ts.Close()
			client := ts.Client()
			client.Timeout = 5 * time.Second
			request, err := http.NewRequest(http.MethodPost, ts.URL+tc.path, strings.NewReader(
				`{"repo":"https://github.com/acme/repo","prompt":"Example task"}`))
			if err != nil {
				t.Fatal(err)
			}
			request.Header.Set("Prefer", "respond-async")
			request.Header.Set(taskSourceHeader, tc.source)
			accepted, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			accepted.Body.Close()
			location := accepted.Header.Get("Location")
			if accepted.StatusCode != http.StatusAccepted || !strings.HasPrefix(location, taskStartsPath) {
				t.Fatalf("expected async receipt, got status %d and Location %q", accepted.StatusCode, location)
			}

			poll := func() (int, map[string]any) {
				t.Helper()
				result, err := client.Get(ts.URL + location)
				if err != nil {
					t.Fatal(err)
				}
				defer result.Body.Close()
				var body map[string]any
				if err := json.NewDecoder(result.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				return result.StatusCode, body
			}
			if status, body := poll(); status != http.StatusAccepted || body["pending"] != true {
				t.Fatalf("expected pending task, got %d %v", status, body)
			}
			close(release)
			deadline := time.After(5 * time.Second)
			for {
				status, body := poll()
				if status != http.StatusAccepted {
					if status != tc.expectedStatus || body["pending"] != false {
						t.Fatalf("expected final result with status %d, got %d %v", tc.expectedStatus, status, body)
					}
					if tc.settingsError != nil {
						if body["error"] != "chat settings are unavailable" || body["request_id"] != nil {
							t.Fatalf("expected settings error without a task ID, got %v", body)
						}
					} else if body["request_id"] != "task-"+tc.source {
						t.Fatalf("expected queued task, got %v", body)
					}
					break
				}
				select {
				case <-deadline:
					t.Fatal("task remained pending")
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	}
}
