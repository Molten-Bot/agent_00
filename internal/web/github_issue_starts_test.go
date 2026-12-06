package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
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

func TestManualIssueStartReportsDeferredAdmission(t *testing.T) {
	t.Parallel()
	for _, async := range []bool{false, true} {
		t.Run(fmt.Sprintf("async=%t", async), func(t *testing.T) {
			s, f := recoveryServer(t)
			failReservation := true
			failClaimLookup := false
			sawMissingRef := false
			var handler http.Handler
			assertSetup := func() {
				t.Helper()
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/state", nil))
				var snapshot Snapshot
				if err := json.Unmarshal(res.Body.Bytes(), &snapshot); err != nil || len(snapshot.Tasks) != 1 {
					t.Errorf("setup snapshot = %s, decode error = %v", res.Body.String(), err)
					return
				}
				task := snapshot.Tasks[0]
				if task.Status != "admitting" || task.ExecutionState != "admitting" || task.IssueState != "reserving" ||
					task.RetryAt != "" || task.Error != "" || len(task.IssueAttempts) != 1 || task.IssueAttempts[0].Status != "admitting" {
					t.Errorf("setup task status=%q execution=%q issue=%q retry=%q error=%q attempts=%+v, want active reservation",
						task.Status, task.ExecutionState, task.IssueState, task.RetryAt, task.Error, task.IssueAttempts)
				}
			}
			setupLookups, setupTagWrites, retryReservations := 0, 0, 0
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				args := strings.Join(cmd.Args, " ")
				if failClaimLookup && strings.Contains(args, "/git/matching-refs/tags/") {
					return execx.Result{Stderr: "gh: Bad Gateway (HTTP 502)"}, errors.New("exit status 1")
				}
				if strings.Contains(args, "/git/matching-refs/tags/") {
					records, err := s.IssueClaims.List()
					if err != nil {
						return execx.Result{}, err
					}
					if len(records) == 1 && !records[0].RemoteRecorded {
						setupLookups++
						assertSetup()
					}
				}
				if strings.Contains(args, "--method POST repos/acme/repo/git/tags") ||
					strings.Contains(args, "--method POST repos/acme/repo/git/refs") {
					setupTagWrites++
					assertSetup()
				}
				if failReservation && strings.Contains(args, "createLinkedBranch") {
					return execx.Result{}, context.DeadlineExceeded
				}
				if strings.Contains(args, "createLinkedBranch") {
					retryReservations++
					assertSetup()
				}
				if failReservation && strings.Contains(args, "/git/ref/heads/agent00-issue-17") {
					sawMissingRef = true
					return execx.Result{}, errors.New("gh: Not Found (HTTP 404)")
				}
				return f.Run(ctx, cmd)
			})
			s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
				if _, err := f.submit(ctx, body); err != nil {
					return "", err
				}
				record, err := s.IssueClaims.Load(f.submissions[len(f.submissions)-1].GitHubIssue.Claim.ID)
				if err != nil {
					return "", err
				}
				s.Broker.RecordTaskRunConfig(record.RequestID, body)
				return record.RequestID, nil
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			handler = s.handler(ctx)
			server := httptest.NewServer(handler)
			defer server.Close()
			run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, config.GitHubIssueLinkReference)
			type receipt struct {
				OK           bool
				SubmissionID string `json:"submission_id"`
				RequestID    string `json:"request_id"`
				Status       string
				RetryAt      time.Time `json:"retry_at"`
				WaitReason   string    `json:"wait_reason"`
				Error        string
			}
			send := func(method, path string, body []byte, background bool, wantStatus int, result any) string {
				t.Helper()
				req, err := http.NewRequestWithContext(ctx, method, server.URL+path, strings.NewReader(string(body)))
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set(taskSourceHeader, "github_issues")
				if background {
					req.Header.Set("Prefer", "respond-async")
				}
				res, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				if err := json.NewDecoder(res.Body).Decode(result); err != nil || res.StatusCode != wantStatus {
					t.Fatalf("%s %s = %d %+v, decode error %v", method, path, res.StatusCode, result, err)
				}
				return res.Header.Get("Location")
			}
			body, err := json.Marshal(run)
			if err != nil {
				t.Fatal(err)
			}
			start := func(background bool) receipt {
				t.Helper()
				var got receipt
				location := send(http.MethodPost, "/api/local-prompt", body, background, http.StatusAccepted, &got)
				if !background {
					return got
				}
				if got.SubmissionID == "" || location == "" {
					t.Fatalf("missing background receipt: %+v", got)
				}
				for got.RequestID == "" {
					select {
					case <-ctx.Done():
						t.Fatal("background receipt did not finish")
					case <-time.After(10 * time.Millisecond):
					}
					got = receipt{}
					send(http.MethodGet, location, nil, false, http.StatusAccepted, &got)
				}
				return got
			}
			got := start(async)
			record := latestRecoveryRecord(t, s)
			if !got.OK || got.Status != "pending" || got.RequestID != "issue-"+record.ID ||
				!got.RetryAt.Equal(record.NextAttemptAt) || !got.RetryAt.After(time.Now()) ||
				!strings.Contains(got.WaitReason, "context deadline exceeded") || !strings.Contains(got.WaitReason, "HTTP 404") ||
				!sawMissingRef || record.Failures != 1 || f.branch || len(f.submissions) != 0 {
				t.Fatalf("deferred receipt = %+v, claim state = %q, branch = %t, submissions = %d", got, record.State, f.branch, len(f.submissions))
			}
			if repeat := start(false); repeat != got {
				t.Fatalf("repeat start changed the receipt: %+v, want %+v", repeat, got)
			}
			failClaimLookup = true
			if repeat := start(async); repeat != got {
				t.Fatalf("failed claim lookup changed the receipt: %+v, want %+v", repeat, got)
			}
			failClaimLookup = false
			checkTask := func(deferred bool) Task {
				t.Helper()
				var snapshot Snapshot
				send(http.MethodGet, "/api/state", nil, false, http.StatusOK, &snapshot)
				if len(snapshot.Tasks) != 1 {
					t.Fatalf("expected one issue task, got %+v", snapshot.Tasks)
				}
				task := snapshot.Tasks[0]
				if task.RequestID != got.RequestID || (deferred && (task.Status != "queued" ||
					task.IssueState != "retry_wait" || task.RetryAt == "" || task.Error != got.WaitReason)) {
					t.Fatalf("issue task = %+v, receipt = %+v", task, got)
				}
				return task
			}
			queued := checkTask(true)
			failReservation = false
			expireIssueRetry(t, s, record.ID)
			checkTask(true)
			if err := s.ReconcileIssueWork(ctx); err != nil {
				t.Fatal(err)
			}
			if setupLookups != 1 || setupTagWrites != 2 || retryReservations != 1 {
				t.Fatalf("setup checks = %d ownership lookups, %d tag writes, %d retry reservations", setupLookups, setupTagWrites, retryReservations)
			}
			recovered := latestRecoveryRecord(t, s)
			if recovered.ID != record.ID || recovered.RequestID != got.RequestID || recovered.Phase != "submitted" ||
				len(f.submissions) != 1 || checkTask(false).TaskID != queued.TaskID {
				t.Fatalf("recovery changed the claim or task: state = %q, submissions = %d", recovered.Phase, len(f.submissions))
			}

			invalid := run
			invalid.RepoURL = "https://github.com/acme/other"
			invalidIssue := *run.GitHubIssue
			invalidIssue.Number++
			invalidIssue.URL = fmt.Sprintf("https://github.com/acme/repo/issues/%d", invalidIssue.Number)
			invalid.GitHubIssue = &invalidIssue
			body, err = json.Marshal(invalid)
			if err != nil {
				t.Fatal(err)
			}
			got = receipt{}
			send(http.MethodPost, "/api/local-prompt", body, false, http.StatusBadRequest, &got)
			if got.OK || !strings.Contains(got.Error, "issue tasks require exactly their issue repository") || len(f.submissions) != 1 {
				t.Fatalf("invalid request receipt = %+v", got)
			}
		})
	}
}

func TestManualIssueStartWaitsForSharedWritePermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		s.GitHubCooldown = &githubutil.Cooldown{Logf: t.Logf}
		s.Broker.IngestLog("task status=start request_id=other-worker explicit_terminal=true")
		s.Broker.IngestLog("task request_id=other-worker stage=review status=start")
		var handler http.Handler
		var taskID, requestID string
		assertTask := func(status, execution, issueState string, retryAt time.Time, running, pending int) Task {
			t.Helper()
			res := httptest.NewRecorder()
			handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/state", nil))
			var snapshot Snapshot
			if err := json.Unmarshal(res.Body.Bytes(), &snapshot); res.Code != http.StatusOK || err != nil || len(snapshot.Tasks) != 2 {
				t.Fatalf("state HTTP %d = %s, decode error = %v", res.Code, res.Body, err)
			}
			if stats := snapshot.Stats; stats.ActiveTasks != 2 || stats.RunningTasks != running || stats.PendingTasks != pending {
				t.Errorf("counts active=%d running=%d pending=%d, want 2/%d/%d", stats.ActiveTasks, stats.RunningTasks, stats.PendingTasks, running, pending)
			}
			for _, task := range snapshot.Tasks {
				if task.RequestID != requestID {
					continue
				}
				if taskID == "" {
					taskID = task.TaskID
				}
				if task.TaskID == "" || task.TaskID != taskID || task.Status != status || task.ExecutionState != execution ||
					task.IssueState != issueState || task.RetryAt != formatTimeOrEmpty(retryAt) {
					t.Errorf("task = %+v, want %q in %s/%s/%s with retry %v", task, taskID, status, execution, issueState, retryAt)
				}
				return task
			}
			t.Fatalf("request %s is missing from state", requestID)
			return Task{}
		}
		s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
			if _, err := f.submit(ctx, body); err != nil {
				return "", err
			}
			record := latestRecoveryRecord(t, s)
			if err := s.IssueClaims.BeginExecution(record); err != nil {
				return "", err
			}
			s.Broker.RecordTaskRunConfig(record.RequestID, body)
			return record.RequestID, nil
		}
		hold := 2*githubIssueCommandTimeout + 10*time.Second
		permitDone := make(chan error, 1)
		lookups, lookupsAtTag, refWrites := 0, 0, 0
		var releasedAt time.Time
		var labelRetryAt time.Time
		labelWrites := 0
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			args := strings.Join(cmd.Args, " ")
			switch {
			case strings.Contains(args, "/git/matching-refs/tags/"):
				lookups++
			case strings.Contains(args, "--method POST repos/acme/repo/git/tags"):
				lookupsAtTag = lookups
				go func() {
					competing := githubIssueRunnerFunc(func(context.Context, execx.Command) (execx.Result, error) {
						time.Sleep(hold)
						releasedAt = time.Now()
						return execx.Result{}, nil
					})
					write := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/other/git/refs"}}
					_, err := s.GitHubCooldown.RunWriteWithTimeout(t.Context(), competing, write, true, 2*time.Minute)
					permitDone <- err
				}()
				// Queue the competing write while the tag still holds the permit.
				synctest.Wait()
			case strings.Contains(args, "--method POST repos/acme/repo/git/refs"):
				refWrites++
				deadline, ok := ctx.Deadline()
				if !ok || deadline.Sub(time.Now()) != githubIssueCommandTimeout || releasedAt.IsZero() {
					t.Errorf("ref write started at %s with deadline %s, competing write finished at %s", time.Now(), deadline, releasedAt)
				}
				time.Sleep(20 * time.Second)
				if err := ctx.Err(); err != nil {
					return execx.Result{}, err
				}
			case strings.Contains(args, "--method POST repos/acme/repo/issues/17/labels"):
				labelWrites++
				task := assertTask("admitting", "admitting", "reserving", time.Time{}, 1, 1)
				if task.StartedAt != "" || task.Stage != "" || task.Error != "" ||
					len(task.IssueAttempts) != 1 || task.IssueAttempts[0].Status != "admitting" {
					t.Errorf("active label setup = %+v", task)
				}
				if labelWrites == 1 {
					labelRetryAt = time.Now().Add(time.Minute)
					return execx.Result{}, &githubutil.WritePacingError{RetryAt: labelRetryAt}
				}
			}
			res, err := f.Run(ctx, cmd)
			// Supply response headers for paginated reads with tracing enabled.
			res.Stderr = "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"
			if strings.Contains(args, "--method POST repos/acme/repo/git/tags") {
				// Keep the permit handoff deterministic. The competing write is
				// already queued and shared write spacing is tested separately.
				res.Stderr = ""
			}
			return res, err
		})
		handler = s.handler(t.Context())
		run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, config.GitHubIssueLinkReference)
		body, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/api/local-prompt", strings.NewReader(string(body)))
		req.Header.Set(taskSourceHeader, "github_issues")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		var receipt struct {
			RequestID  string    `json:"request_id"`
			Status     string    `json:"status"`
			WaitReason string    `json:"wait_reason"`
			RetryAt    time.Time `json:"retry_at"`
		}
		if err := json.Unmarshal(res.Body.Bytes(), &receipt); err != nil || res.Code != http.StatusAccepted {
			t.Fatalf("manual start = %d %s, decode error = %v", res.Code, res.Body, err)
		}
		record := latestRecoveryRecord(t, s)
		if receipt.Status != "pending" || receipt.RequestID != "issue-"+record.ID || !receipt.RetryAt.Equal(record.NextAttemptAt) ||
			!receipt.RetryAt.After(time.Now()) || !strings.Contains(receipt.WaitReason, "Local GitHub write pacing: context deadline exceeded before command start") ||
			record.Failures != 0 || record.LastRecoveryFailure == nil || record.LastRecoveryFailure.Disposition != "waiting_for_write_pacing" ||
			lookups != lookupsAtTag || refWrites != 0 || len(f.submissions) != 0 ||
			record.AttemptTagSHA == "" || len(f.tags) != 1 || f.tags[record.AttemptTagSHA] == "" {
			t.Fatalf("receipt = %+v, failures = %d, recovery = %+v, lookups after tag = %d, ref writes = %d, submissions = %d",
				receipt, record.Failures, record.LastRecoveryFailure, lookups-lookupsAtTag, refWrites, len(f.submissions))
		}
		requestID = receipt.RequestID
		assertTask("queued", "", "retry_wait", receipt.RetryAt, 1, 1)

		time.Sleep(time.Until(receipt.RetryAt))
		err = s.ReconcileIssueWork(t.Context())
		var deferred *githubutil.ReadPacingError
		waiting := latestRecoveryRecord(t, s)
		if !errors.As(err, &deferred) || !errors.Is(err, context.DeadlineExceeded) ||
			waiting.ID != record.ID || waiting.RequestID != receipt.RequestID || waiting.Failures != 0 ||
			!waiting.NextAttemptAt.Equal(deferred.RetryAt) || !waiting.NextAttemptAt.After(time.Now()) ||
			!strings.Contains(waiting.Error, "Local GitHub read pacing: context deadline exceeded before command start") ||
			waiting.LastRecoveryFailure == nil || waiting.LastRecoveryFailure.Disposition != "waiting_for_read_pacing" ||
			lookups != lookupsAtTag || refWrites != 0 || len(f.submissions) != 0 {
			t.Fatalf("ownership lookup under contention: state=%q, failures=%d, retry=%v, lookups after tag=%d, ref writes=%d, submissions=%d, err=%v",
				waiting.State, waiting.Failures, waiting.NextAttemptAt, lookups-lookupsAtTag, refWrites, len(f.submissions), err)
		}
		if err := <-permitDone; err != nil {
			t.Fatal(err)
		}

		err = s.ReconcileIssueWork(t.Context())
		var labelDeferred *githubutil.WritePacingError
		if !errors.As(err, &labelDeferred) || labelWrites != 1 || !labelRetryAt.After(waiting.NextAttemptAt) {
			t.Fatalf("label retry = %v at %v after ownership retry at %v, writes = %d", err, labelRetryAt, waiting.NextAttemptAt, labelWrites)
		}
		assertTask("queued", "", "retry_wait", labelRetryAt, 1, 1)
		time.Sleep(time.Until(labelRetryAt))
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
		recovered := latestRecoveryRecord(t, s)
		if recovered.ID != record.ID || recovered.RequestID != receipt.RequestID || recovered.Phase != "submitted" ||
			recovered.Failures != 0 || refWrites != 1 || labelWrites != 2 || len(f.tags) != 1 || len(f.submissions) != 1 ||
			f.refs["refs/tags/agent00-issue-17-claim-1"] != record.AttemptTagSHA {
			t.Fatalf("recovery changed the claim or task: state = %q, failures = %d, tag writes = %d, ref writes = %d, submissions = %d",
				recovered.Phase, recovered.Failures, len(f.tags), refWrites, len(f.submissions))
		}
		assertTask("pending", "queued", "queued", time.Time{}, 1, 1)
		recovered.State, recovered.StartedAt = "running", time.Now()
		if err := s.IssueClaims.Save(recovered); err != nil {
			t.Fatal(err)
		}
		s.Broker.IngestLog("task status=start request_id=" + requestID)
		task := assertTask("running", "running", "running", time.Time{}, 2, 0)
		if task.HistoryOnly || task.StartedAt == "" {
			t.Errorf("started worker = %+v", task)
		}
	})
}

func TestManualIssueStartRejectsMissingBase(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "/git/ref/heads/missing-base") {
			return execx.Result{Stderr: "gh: Not Found (HTTP 404)"}, errors.New("exit status 1")
		}
		return f.Run(ctx, cmd)
	})
	run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "missing-base"}, f.issue, config.GitHubIssueLinkReference)
	body, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/local-prompt", strings.NewReader(string(body)))
	req.Header.Set(taskSourceHeader, "github_issues")
	res := httptest.NewRecorder()
	s.handler(t.Context()).ServeHTTP(res, req)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "missing-base") {
		t.Fatalf("missing base response = %d %s", res.Code, res.Body)
	}
	records, err := s.IssueClaims.List()
	if err != nil || len(records) != 0 || len(f.submissions) != 0 {
		t.Fatalf("missing base left %d claims and %d submissions, list error = %v", len(records), len(f.submissions), err)
	}
}
