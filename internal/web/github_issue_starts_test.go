package web

import (
	"context"
	"encoding/json"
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
