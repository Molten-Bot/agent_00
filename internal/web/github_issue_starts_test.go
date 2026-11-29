package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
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
			run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, config.GitHubIssueLinkReference)
			post := func(run config.Config) *httptest.ResponseRecorder {
				body, err := json.Marshal(run)
				if err != nil {
					t.Fatal(err)
				}
				reqCtx, disconnect := context.WithTimeout(ctx, time.Second)
				defer disconnect()
				req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/local-prompt", strings.NewReader(string(body)))
				req.Header.Set(taskSourceHeader, "github_issues")
				req.Header.Set("Prefer", "respond-async")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				return res
			}
			first := post(run)
			location := first.Header().Get("Location")
			if first.Code != http.StatusAccepted || location == "" || strings.Contains(first.Body.String(), "request_id") {
				t.Fatalf("start = %d %s, location = %q", first.Code, first.Body, location)
			}
			select {
			case <-githubStarted:
			case <-ctx.Done():
				t.Fatal("background GitHub command did not start after submit returned")
			}
			equivalent := run
			equivalent.BaseBranch = " main "
			if again := post(equivalent); again.Code != http.StatusAccepted || again.Header().Get("Location") != location {
				t.Fatalf("repeat = %d %s, location = %q", again.Code, again.Body, again.Header().Get("Location"))
			}
			differentBranch := run
			differentBranch.BaseBranch = "release"
			differentLinkMode := run
			issue := *run.GitHubIssue
			issue.LinkMode = config.GitHubIssueLinkClose
			differentLinkMode.GitHubIssue = &issue
			for _, different := range []config.Config{differentBranch, differentLinkMode} {
				if res := post(different); res.Code != http.StatusConflict || res.Header().Get("Location") != "" || strings.Contains(res.Body.String(), "submission_id") {
					t.Errorf("conflicting start = %d %s, location = %q", res.Code, res.Body, res.Header().Get("Location"))
				}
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

func TestBackgroundIssueStartCancelsAdmissionWait(t *testing.T) {
	t.Parallel()
	f := newAutomationGitHub()
	s := automationServer(t, f)
	settingsRead := make(chan struct{})
	reviewSettingsStatus := s.ReviewSettingsStatus
	s.ReviewSettingsStatus = func(ctx context.Context) (ReviewSettingsState, error) {
		close(settingsRead)
		return reviewSettingsStatus(ctx)
	}
	run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, config.GitHubIssueLinkReference)
	body, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}

	// Hold admission until after the receipt reports the canceled start.
	if err := s.issueAutomation.lockAdmission(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer s.issueAutomation.unlockAdmission()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := s.handler(ctx)
	req := httptest.NewRequest(http.MethodPost, "/api/local-prompt", strings.NewReader(string(body)))
	req.Header.Set(taskSourceHeader, "github_issues")
	req.Header.Set("Prefer", "respond-async")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	location := res.Header().Get("Location")
	if res.Code != http.StatusAccepted || location == "" {
		t.Fatalf("start = %d %s, location = %q", res.Code, res.Body, location)
	}

	timeout, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	select {
	case <-settingsRead:
		cancel()
	case <-timeout.Done():
		t.Fatal("background start did not reach admission")
	}
	for {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, location, nil))
		if res.Code == http.StatusBadRequest && strings.Contains(res.Body.String(), "context canceled") {
			break
		}
		if res.Code != http.StatusAccepted {
			t.Fatalf("receipt = %d %s", res.Code, res.Body)
		}
		select {
		case <-timeout.Done():
			t.Fatal("receipt stayed pending while admission was locked")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if len(f.trace) != 0 || len(f.submissions) != 0 {
		t.Fatal("canceled start reached GitHub or queued a worker")
	}
}
