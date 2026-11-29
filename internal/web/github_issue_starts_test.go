package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

func TestBackgroundIssueStart(t *testing.T) {
	t.Parallel()
	for _, scenario := range []struct {
		name   string
		fail   string
		status int
		want   string
	}{
		{"success", "", http.StatusAccepted, `"request_id":"request-1"`},
		{"failure", "matching-refs/tags/", http.StatusBadRequest, "temporary GitHub failure"},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			f := newAutomationGitHub()
			f.fail = scenario.fail
			s := automationServer(t, f)
			githubStarted := make(chan struct{}, 1)
			releaseGitHub := make(chan struct{})
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				select {
				case githubStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseGitHub:
					return f.Run(ctx, cmd)
				case <-ctx.Done():
					return execx.Result{}, ctx.Err()
				}
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			handler := s.handler(ctx)
			body, err := json.Marshal(issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, "reference"))
			if err != nil {
				t.Fatal(err)
			}
			post := func() *httptest.ResponseRecorder {
				reqCtx, disconnect := context.WithTimeout(ctx, time.Second)
				defer disconnect()
				req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/local-prompt", strings.NewReader(string(body)))
				req.Header.Set(taskSourceHeader, "github_issues")
				req.Header.Set("Prefer", "respond-async")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				return res
			}
			first := post()
			location := first.Header().Get("Location")
			if first.Code != http.StatusAccepted || location == "" || strings.Contains(first.Body.String(), "request_id") {
				t.Fatalf("start = %d %s, location = %q", first.Code, first.Body, location)
			}
			select {
			case <-githubStarted:
			case <-ctx.Done():
				t.Fatal("background GitHub command did not start after submit returned")
			}
			if again := post(); again.Code != http.StatusAccepted || again.Header().Get("Location") != location {
				t.Fatalf("repeat = %d %s, location = %q", again.Code, again.Body, again.Header().Get("Location"))
			}
			status := func() *httptest.ResponseRecorder {
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, location, nil))
				return res
			}
			if res := status(); res.Code != http.StatusAccepted || !strings.Contains(res.Body.String(), "submission_id") {
				t.Fatalf("pending = %d %s", res.Code, res.Body)
			}

			close(releaseGitHub)
			for {
				res := status()
				if !strings.Contains(res.Body.String(), "submission_id") {
					if res.Code != scenario.status || !strings.Contains(res.Body.String(), scenario.want) {
						t.Fatalf("result = %d %s", res.Code, res.Body)
					}
					if scenario.fail == "" && len(f.submissions) != 1 {
						t.Fatalf("submitted %d workers for one issue", len(f.submissions))
					}
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("background issue start stayed pending")
				case <-time.After(10 * time.Millisecond):
				}
			}
		})
	}
}
