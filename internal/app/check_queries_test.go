package app

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
)

func TestDispatchMissingChecksRechecksCurrentHead(t *testing.T) {
	t.Parallel()
	repo := repoWorkspace{Dir: "/repo", PRURL: "https://github.com/acme/repo/pull/42", Branch: "task", BaseBranch: "main"}
	const head = "abc123"
	const link = `"pull_requests":[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"abc123"}}]`
	for _, tc := range []struct {
		name, state, prHead, checks, runs string
		wantErr                           error
	}{
		{name: "pending check", state: "OPEN", prHead: head, checks: `[{"name":"CI"}]`, wantErr: errWorkflowDispatchNotNeeded},
		{name: "passing check", state: "OPEN", prHead: head, checks: `[{"name":"CI","conclusion":"SUCCESS"}]`, wantErr: errWorkflowDispatchNotNeeded},
		{name: "failing status", state: "OPEN", prHead: head, checks: `[{"context":"CI","state":"FAILURE"}]`, wantErr: errWorkflowDispatchNotNeeded},
		{name: "review check only", state: "OPEN", prHead: head, checks: fmt.Sprintf(`[{"name":%q}]`, githubutil.ReviewCheckName)},
		{name: "hidden completed run", state: "OPEN", prHead: head, checks: "[]",
			runs: `{"total_count":1,"check_runs":[{"id":1,"name":"CI","head_sha":"abc123","status":"completed",` + link + `}]}`, wantErr: errCommitChecksReported},
		{name: "hidden pending run", state: "OPEN", prHead: head, checks: "[]",
			runs: `{"total_count":1,"check_runs":[{"id":1,"name":"CI","head_sha":"abc123","status":"in_progress",` + link + `}]}`, wantErr: errCommitChecksPending},
		{name: "push-only run does not suppress dispatch", state: "OPEN", prHead: head, checks: "[]",
			runs: `{"total_count":1,"check_runs":[{"id":1,"name":"CI","head_sha":"abc123","status":"completed","conclusion":"success","pull_requests":[]}]}`},
		{name: "incomplete commit inventory", state: "OPEN", prHead: head, checks: "[]",
			runs: `{"total_count":1,"check_runs":[]}`, wantErr: ErrChecksUnavailable},
		{name: "head changed", state: "OPEN", prHead: "new-head", wantErr: errCheckHeadMismatch},
		{name: "closed", state: "CLOSED", prHead: head, wantErr: ErrChecksUnavailable},
		{name: "merged", state: "MERGED", prHead: head, wantErr: githubutil.ErrReviewInterrupted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fake := &fakeRunner{t: t, exps: []expectedRun{
				{cmd: prStateViewCommand(repo.Dir, repo.PRURL, "id"),
					res: execx.Result{Stdout: fmt.Sprintf(`{"id":"PR_id","state":%q,"baseRefName":"main","headRefName":"task","headRefOid":%q}`, tc.state, tc.prHead)}},
			}}
			if tc.checks != "" {
				fake.exps = append(fake.exps, expectedRun{cmd: fallbackCheckRollupCommand(repo.Dir),
					res: execx.Result{Stdout: checkRollupPageJSON(repo.Branch, head, head, tc.checks, false, "")}})
			}
			if tc.runs != "" {
				fake.exps = append(fake.exps, expectedRun{
					cmd: ghCommand(repo.Dir, "api", "repos/acme/repo/commits/"+head+"/check-runs?per_page=100&page=1"),
					res: execx.Result{Stdout: tc.runs},
				})
			}
			if tc.wantErr == nil {
				reads := emptyCommitCheckReads(repo.Dir, "acme/repo", head)
				if tc.runs == "" {
					fake.exps = append(fake.exps, reads[0])
				}
				fake.exps = append(fake.exps, reads[1])
				fake.exps = append(fake.exps, expectedRun{cmd: workflowDispatchCommand(repo.Dir, repo.Branch)})
			}
			h := New(fake)
			if err := h.dispatchMissingChecks(t.Context(), repo, head); !errors.Is(err, tc.wantErr) {
				t.Fatalf("fallback dispatch error = %v, want %v", err, tc.wantErr)
			}
			if len(fake.exps) != 0 {
				t.Fatalf("unconsumed expectations: %d", len(fake.exps))
			}
		})
	}
}

func TestCheckQueryHonorsSharedRateLimitDeadline(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Second)
	reset := now.Add(7 * time.Minute)
	cooldown := &githubutil.Cooldown{Now: func() time.Time { return now }}
	calls := 0
	h := New(issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
		calls++
		if calls == 1 {
			return execx.Result{Stdout: fmt.Sprintf("HTTP/2.0 403 Forbidden\r\nX-RateLimit-Remaining: 0\r\nX-RateLimit-Reset: %d\r\n\r\n{}", reset.Unix())}, errors.New("exit status 1")
		}
		return execx.Result{Stdout: "CI\tpass\n"}, nil
	}))
	h.GitHubCooldown = cooldown
	h.Sleep = func(context.Context, time.Duration) error {
		t.Fatal("rate-limited worker held its slot waiting for the reset")
		return nil
	}
	watch := func() error {
		const url = "https://github.com/acme/repo/pull/42"
		_, err := h.runPRChecksWatch(t.Context(), prChecksCommand("/repo", url), newCheckPoll("checks", url))
		return err
	}
	var rate *githubutil.RateLimitError
	if err := watch(); !errors.Is(err, ErrChecksUnavailable) || !errors.As(err, &rate) || !rate.RetryAt.Equal(reset) {
		t.Fatalf("first query = %v, want check wait until %v", err, reset)
	}
	if err := watch(); !errors.Is(err, ErrChecksUnavailable) || calls != 1 || !cooldown.RetryAt().Equal(reset) {
		t.Fatalf("query repeated before reset: err=%v calls=%d", err, calls)
	}
	now = reset
	if err := watch(); err != nil || calls != 2 {
		t.Fatalf("watch did not recover after reset: err=%v calls=%d", err, calls)
	}
}

func TestDraftRestorationConfirmsAmbiguousWrite(t *testing.T) {
	t.Parallel()
	commands := 0
	h := New(issueBranchRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		commands++
		if len(cmd.Args) >= 4 && cmd.Args[0] == "pr" && cmd.Args[1] == "ready" && cmd.Args[3] == "--undo" {
			return execx.Result{}, errors.New("connection lost after write")
		}
		if len(cmd.Args) >= 2 && cmd.Args[0] == "pr" && cmd.Args[1] == "view" {
			return execx.Result{Stdout: `{"isDraft":true,"state":"OPEN","headRefOid":"current"}`}, nil
		}
		return execx.Result{}, fmt.Errorf("unexpected command: %v", cmd.Args)
	}))
	repo := repoWorkspace{Dir: t.TempDir(), PRURL: "https://github.com/acme/repo/pull/42"}
	if err := h.ensurePullRequestDraft(t.Context(), repo, "pr_verification", "current"); err != nil || commands != 3 {
		t.Fatalf("ambiguous draft restoration = %v after %d calls", err, commands)
	}
}

func TestDraftRestorationIsRetryableAfterDefiniteRateLimitRejection(t *testing.T) {
	t.Parallel()
	cmd := prDraftCommand("/repo", "https://github.com/acme/repo/pull/42")
	if !isIndependentGitHubWrite(cmd) {
		t.Fatalf("draft restoration is not classified as a retryable write: %v", cmd.Args)
	}
}

func TestGitHubWritesHonorPauseAfterAdmission(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		dispatch        bool
		duringOwnership bool
		headMoves       bool
		wantErr         error
	}{
		{name: "restore same head"},
		{name: "reject changed draft head", headMoves: true, wantErr: ErrReviewHeadChanged},
		{name: "dispatch missing checks", dispatch: true},
		{name: "reject changed dispatch head", dispatch: true, headMoves: true, wantErr: errCheckHeadMismatch},
		{name: "pause during issue ownership lookup", duringOwnership: true},
		{name: "reject head changed during issue ownership lookup", duringOwnership: true, headMoves: true, wantErr: ErrReviewHeadChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				cooldown := &githubutil.Cooldown{Logf: t.Logf}
				seed := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/example/repo/issues/1/labels"}}
				seedRunner := issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
					return execx.Result{Stderr: "* Request to https://api.github.com/repos/example/repo/issues/1/labels\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
				})
				if _, err := cooldown.Run(ctx, seedRunner, seed, false); err != nil {
					t.Fatal(err)
				}

				repo := repoWorkspace{Dir: "/repo", PRURL: "https://github.com/example/repo/pull/42", BaseBranch: "main", Branch: "task"}
				head := "current"
				reads, writes := 0, 0
				var paused atomic.Bool
				h := New(issueBranchRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
					if paused.Load() {
						t.Fatalf("GitHub command ran while paused: %v", cmd.Args)
					}
					switch {
					case commandsEqual(cmd, prStateViewCommand(repo.Dir, repo.PRURL, "isDraft")),
						commandsEqual(cmd, prStateViewCommand(repo.Dir, repo.PRURL, "id")):
						reads++
						return execx.Result{Stdout: fmt.Sprintf(`{"id":"PR_id","state":"OPEN","baseRefName":"main","headRefName":"task","headRefOid":%q}`, head)}, nil
					case tc.dispatch && commandsEqual(cmd, fallbackCheckRollupCommand(repo.Dir)):
						return execx.Result{Stdout: checkRollupPageJSON(repo.Branch, head, head, "[]", false, "")}, nil
					case tc.dispatch && slices.Equal(cmd.Args, []string{"api", "repos/example/repo/commits/" + head + "/check-runs?per_page=100&page=1"}):
						return execx.Result{Stdout: `{"total_count":0,"check_runs":[]}`}, nil
					case tc.dispatch && slices.Equal(cmd.Args, []string{"api", "repos/example/repo/commits/" + head + "/status?per_page=1"}):
						return execx.Result{Stdout: fmt.Sprintf(`{"sha":%q,"total_count":0,"statuses":[]}`, head)}, nil
					case tc.dispatch && commandsEqual(cmd, workflowDispatchCommand(repo.Dir, repo.Branch)),
						!tc.dispatch && commandsEqual(cmd, prDraftCommand(repo.Dir, repo.PRURL)):
						writes++
						return execx.Result{}, nil
					default:
						return execx.Result{}, fmt.Errorf("unexpected command: %v", cmd.Args)
					}
				}))
				h.GitHubCooldown = cooldown
				resume := make(chan struct{})
				h.TaskPaused = paused.Load
				if tc.duringOwnership {
					checks := 0
					h.Runner = localruntime.IssueRunner{Runner: h.Runner, Check: func(context.Context) error {
						checks++
						if checks == 1 {
							paused.Store(true)
						}
						return nil
					}}
				}
				h.WaitForGitHubPoll = func(ctx context.Context) error {
					if !paused.Load() {
						return nil
					}
					select {
					case <-resume:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				done := make(chan error, 1)
				go func() {
					if tc.dispatch {
						done <- h.dispatchMissingChecks(ctx, repo, "current")
					} else {
						done <- h.ensurePullRequestDraft(ctx, repo, "pr_verification", "current")
					}
				}()
				synctest.Wait()
				if reads != 0 || writes != 0 {
					t.Fatal("write preflight bypassed pacing")
				}
				if !tc.duringOwnership {
					paused.Store(true)
				}
				time.Sleep(10 * time.Second)
				synctest.Wait()
				if reads != 0 || writes != 0 {
					t.Fatal("write preflight advanced while paused")
				}
				select {
				case err := <-done:
					t.Fatalf("restoration returned while paused: %v", err)
				default:
				}
				otherCtx, cancelOther := context.WithTimeout(ctx, time.Second)
				defer cancelOther()
				if _, err := cooldown.Run(otherCtx, seedRunner, seed, false); err != nil {
					t.Fatalf("paused task blocked another write: %v", err)
				}
				if tc.headMoves {
					head = "new-head"
				}
				paused.Store(false)
				close(resume)
				wantWrites := 1
				if tc.wantErr != nil {
					wantWrites = 0
				}
				if err := <-done; !errors.Is(err, tc.wantErr) || reads != 1 || writes != wantWrites {
					t.Fatalf("resumed operation = %v after %d reads and %d writes, want %v and %d writes", err, reads, writes, tc.wantErr, wantWrites)
				}
			})
		})
	}
}

func TestGitHubReadsHonorPauseAfterAdmission(t *testing.T) {
	t.Parallel()
	for _, retained := range []bool{false, true} {
		name := "CI checks"
		if retained {
			name = "retained draft"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				cooldown := &githubutil.Cooldown{Logf: t.Logf}
				other := ghCommand("", "api", "repos/example/other")
				otherStarted, releaseOther, otherDone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				go func() {
					_, err := cooldown.Run(ctx, issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
						close(otherStarted)
						<-releaseOther
						return execx.Result{}, nil
					}), other, false)
					otherDone <- err
				}()
				<-otherStarted

				const url = "https://github.com/example/repo/pull/42"
				reads := 0
				var paused atomic.Bool
				h := New(issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
					if paused.Load() {
						t.Error("GitHub read started while paused")
					}
					reads++
					return execx.Result{Stdout: `{"url":"https://github.com/example/repo/pull/42","state":"OPEN","baseRefName":"main","headRefName":"task","headRefOid":"current","isDraft":true}`}, nil
				}))
				h.GitHubCooldown = cooldown
				h.IssuePRVerification = "verify draft"
				h.TaskPaused = paused.Load
				resume := make(chan struct{})
				h.WaitForGitHubPoll = func(ctx context.Context) error {
					if !paused.Load() {
						return nil
					}
					select {
					case <-resume:
						return nil
					case <-ctx.Done():
						return ctx.Err()
					}
				}
				done := make(chan error, 1)
				go func() {
					if retained {
						_, err := h.loadWorkflowPRToResume(ctx, config.Config{}, url)
						done <- err
					} else {
						_, err := h.runCheckQuery(ctx, "checks", prChecksCommand("/repo", url), checkQueryTimeout)
						done <- err
					}
				}()
				synctest.Wait()
				paused.Store(true)
				close(releaseOther)
				if err := <-otherDone; err != nil {
					t.Fatal(err)
				}
				synctest.Wait()
				if reads != 0 {
					t.Fatalf("read started before Resume: %d calls", reads)
				}
				otherCtx, cancel := context.WithTimeout(ctx, time.Second)
				defer cancel()
				if _, err := cooldown.Run(otherCtx, issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
					return execx.Result{}, nil
				}), other, false); err != nil {
					t.Errorf("paused read blocked a different request: %v", err)
				}
				paused.Store(false)
				close(resume)
				if err := <-done; err != nil || reads != 1 {
					t.Fatalf("resumed read = %v after %d calls", err, reads)
				}
			})
		})
	}
}

func TestCheckQueryWaitsForResumeAfterTransientBackoff(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reads := 0
		h := New(issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
			reads++
			if reads == 1 {
				return execx.Result{Stderr: "HTTP 503"}, errors.New("exit status 1")
			}
			return execx.Result{Stdout: "CI\tpass\n"}, nil
		}))
		backoff, resume := make(chan struct{}), make(chan struct{})
		h.Sleep = func(ctx context.Context, delay time.Duration) error {
			close(backoff)
			return sleepWithContext(ctx, delay)
		}
		var paused atomic.Bool
		h.WaitForGitHubPoll = func(ctx context.Context) error {
			if !paused.Load() {
				return nil
			}
			select {
			case <-resume:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		done := make(chan error, 1)
		go func() {
			_, err := h.runCheckQuery(t.Context(), "checks", prChecksCommand("/repo", "42"), checkQueryTimeout)
			done <- err
		}()
		<-backoff
		synctest.Wait()
		paused.Store(true)
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if reads != 1 {
			t.Fatalf("check query retried during Pause, reads = %d", reads)
		}
		close(resume)
		if err := <-done; err != nil || reads != 2 {
			t.Fatalf("query after Resume = %v, reads = %d", err, reads)
		}
	})
}

func TestCheckQueryKeepsConfirmedFailureDistinctFromUnavailable(t *testing.T) {
	t.Parallel()
	failure := errors.New("exit status 1")
	h := New(issueBranchRunner(func(context.Context, execx.Command) (execx.Result, error) {
		return execx.Result{Stdout: "CI\tfail\t1s\n"}, failure
	}))
	h.Sleep = func(context.Context, time.Duration) error {
		t.Fatal("a check failure was retried as a query error")
		return nil
	}
	const url = "https://github.com/acme/repo/pull/42"
	result, err := h.runPRChecksWatch(t.Context(), prChecksCommand("/repo", url), newCheckPoll("checks", url))
	snapshot, parseErr := latestCheckSnapshotFromText(result.Stdout)
	if parseErr != nil || !snapshot.HasFailures || !errors.Is(err, failure) || errors.Is(err, ErrChecksUnavailable) {
		t.Fatalf("got snapshot=%+v query error=%v parse error=%v", snapshot, err, parseErr)
	}
}

func TestCheckQueryFailsOnUnauthorizedRecoveryRead(t *testing.T) {
	t.Parallel()
	cmd := prStateViewCommand("/repo", "https://github.com/acme/repo/pull/42", "statusCheckRollup", "id", "mergeable")
	cmd.Env = []string{"GH_CONFIG_DIR=/offline-test", "GH_PROMPT_DISABLED=1"}
	probe := ghCommand(cmd.Dir, "api", "user", "--jq", ".login // empty")
	queryErr := errors.New("exit status 1")
	unauthorized := expectedRun{cmd: cmd, res: execx.Result{Stderr: "HTTP 401: Bad credentials"}, err: queryErr}
	runner := &fakeRunner{t: t, exps: []expectedRun{
		{cmd: cmd, res: execx.Result{Stderr: "HTTP 503: Service Unavailable"}, err: queryErr},
		unauthorized,
		{cmd: probe, res: execx.Result{Stdout: "test-user"}},
		unauthorized,
	}}
	h := New(runner)
	h.ResumeIssueWorkspace = true
	h.Sleep = func(context.Context, time.Duration) error { return nil }
	if _, err := h.runCheckQuery(t.Context(), "checks", cmd, checkQueryTimeout); !errors.Is(err, ErrChecksUnavailable) {
		t.Fatalf("401 during outage with valid login = %v, want checks unavailable", err)
	}
	if !slices.Equal(runner.calls[2].Env, runner.calls[1].Env) {
		t.Fatal("probe used a different environment from the failed query")
	}
	if _, err := h.runCheckQuery(t.Context(), "checks", cmd, checkQueryTimeout); !errors.Is(err, errCheckQueryAuthRequired) ||
		errors.Is(err, ErrChecksUnavailable) || len(runner.exps) != 0 {
		t.Fatalf("persistent 401 must fail closed with an authentication error: %v, remaining commands=%d", err, len(runner.exps))
	}
}

func TestResumedCheckQueryAfterUnauthorizedOutage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		probe    execx.Result
		probeErr error
		want     error
	}{
		{"valid login after prior deferral", execx.Result{Stdout: "operator"}, nil, errCheckQueryAuthRequired},
		{"unavailable probe", execx.Result{Stderr: "HTTP 503"}, errors.New("exit status 1"), ErrChecksUnavailable},
		{"probe timeout", execx.Result{}, context.DeadlineExceeded, ErrChecksUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := prStateViewCommand("/repo", "https://github.com/acme/repo/pull/42")
			unavailable := expectedRun{cmd: cmd, res: execx.Result{Stderr: "HTTP 503"}, err: errors.New("exit status 1")}
			h := New(&fakeRunner{t: t, exps: []expectedRun{
				unavailable, unavailable,
				{cmd: cmd, res: execx.Result{Stderr: "HTTP 401"}, err: errors.New("exit status 1")},
				{cmd: ghCommand(cmd.Dir, "api", "user", "--jq", ".login // empty"), res: tc.probe, err: tc.probeErr},
			}})
			h.ResumeIssueWorkspace, h.CheckAccessRetryUsed = true, true
			h.Sleep = func(context.Context, time.Duration) error { return nil }
			_, err := h.runCheckQuery(t.Context(), "checks", cmd, checkQueryTimeout)
			if !errors.Is(err, tc.want) || errors.Is(err, ErrCheckAccessRetry) {
				t.Fatalf("resumed check error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRequiredCheckConfirmationUsesCurrentHeadAndRules(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, head, rollup, want string
		nextPage                 string
		more                     bool
		unavailable              bool
		ready, noRequired        bool
		hiddenProtection         bool
		unprotected              bool
		pinnedBuild              bool
	}{
		{name: "current required results", head: "current", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`},
		{name: "changed head", head: "older", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`, want: "head changed", unavailable: true},
		{name: "missing ruleset check", head: "current", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true}]`, want: "required check \"lint\"", unavailable: true},
		{name: "same-name optional pass with missing required check", head: "current", pinnedBuild: true, rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":false},{"context":"lint","state":"SUCCESS","isRequired":true}]`, want: "required check \"build\" is missing or from a different GitHub App", unavailable: true},
		{name: "same-name optional pass with pending required check", head: "current", rollup: `[{"name":"build","isRequired":true},{"name":"build","conclusion":"SUCCESS","isRequired":false},{"context":"lint","state":"SUCCESS","isRequired":true}]`, want: "required check \"build\"", unavailable: true},
		{name: "same-name optional pending with passing required check", head: "current", rollup: `[{"name":"build","isRequired":false},{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`},
		{name: "optional failures with passing required checks", head: "current", rollup: `[{"name":"build","conclusion":"FAILURE","isRequired":false},{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true},{"context":"preview","state":"FAILURE","isRequired":false}]`},
		{name: "same-name optional failure with missing required check", head: "current", rollup: `[{"name":"build","conclusion":"FAILURE","isRequired":false},{"context":"lint","state":"SUCCESS","isRequired":true}]`, want: "pull request check \"build\" has not passed", unavailable: true},
		{name: "required check on later page", head: "current", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true}]`,
			more: true, nextPage: checkRollupPageJSON("task", "current", "current", `[{"context":"lint","state":"SUCCESS","isRequired":true}]`, false, "")},
		{name: "later required failure blocks passing results from first page", head: "current",
			rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`,
			more:   true, nextPage: checkRollupPageJSON("task", "current", "current", `[{"name":"build","conclusion":"FAILURE","isRequired":true}]`, false, ""),
			want: `check "build" failed on the current pull request head`},
		{name: "later page reports a different commit", head: "current", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true}]`,
			more: true, nextPage: checkRollupPageJSON("task", "current", "older", `[{"context":"lint","state":"SUCCESS","isRequired":true}]`, false, ""),
			want: "rollup did not match", unavailable: true},
		{name: "later page missing despite passing first page", head: "current",
			rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`,
			more:   true, want: "decode pull request check rollup", unavailable: true},
		{name: "later page repeats cursor", head: "current", rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true}]`,
			more: true, nextPage: checkRollupPageJSON("task", "current", "current", `[{"context":"lint","state":"SUCCESS","isRequired":true}]`, true, "page-2"),
			want: "pagination cursor repeated", unavailable: true},
		{name: "actual failed check", head: "current", rollup: `[{"name":"build","conclusion":"FAILURE","isRequired":true}]`, want: "failed on the current pull request head"},
		{name: "ready with all requirements present", head: "current", ready: true, rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true},{"context":"lint","state":"SUCCESS","isRequired":true}]`},
		{name: "ready with no configured checks", head: "current", ready: true, noRequired: true, rollup: "[]"},
		{name: "ready blocked when branch protection is unavailable", head: "current", ready: true, hiddenProtection: true,
			want: "verify branch protection: HTTP 404"},
		{name: "ready reconciles missing watched result after generic protection 404", head: "current", ready: true,
			unprotected: true, noRequired: true, rollup: "[]"},
		{name: "ready with empty rollup and configured checks", head: "current", ready: true, rollup: "[]", want: `required check "build"`, unavailable: true},
		{name: "ready with review-only rollup and configured checks", head: "current", ready: true,
			rollup: `[{"name":"` + githubutil.ReviewCheckName + `","conclusion":"SUCCESS","isRequired":true}]`, want: `required check "build"`, unavailable: true},
		{name: "ready with only classic requirement present", head: "current", ready: true,
			rollup: `[{"name":"build","conclusion":"SUCCESS","isRequired":true}]`, want: `required check "lint"`, unavailable: true},
		{name: "ready with optional check still pending", head: "current", ready: true, noRequired: true,
			rollup: `[{"name":"preview","isRequired":false}]`, want: `check "preview" is still pending`, unavailable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			repo := repoWorkspace{Dir: "/repo", PRURL: "https://github.com/acme/repo/pull/42", Branch: "task", BaseBranch: "main"}
			rollupReads := 0
			h := New(issueBranchRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
				args := strings.Join(cmd.Args, " ")
				switch {
				case strings.HasPrefix(args, "pr view "):
					return execx.Result{Stdout: fmt.Sprintf(`{"id":"PR_id","state":"OPEN","headRefName":"task","baseRefName":"main","headRefOid":%q}`, tc.head)}, nil
				case strings.HasPrefix(args, "api graphql -f id=PR_id ") &&
					strings.Contains(args, "isRequired(pullRequestId: $id)"):
					rollupReads++
					if rollupReads == 1 && !strings.Contains(args, "endCursor=") {
						return execx.Result{Stdout: checkRollupPageJSON("task", tc.head, tc.head, tc.rollup, tc.more, "page-2")}, nil
					}
					if rollupReads == 2 && tc.more && strings.HasSuffix(args, " -f endCursor=page-2") {
						return execx.Result{Stdout: tc.nextPage}, nil
					}
				case strings.Contains(args, "/protection/required_status_checks"):
					if tc.hiddenProtection || tc.unprotected {
						return execx.Result{}, errors.New("required_status_checks HTTP 404")
					}
					if tc.noRequired {
						return execx.Result{Stdout: `{"contexts":[]}`}, nil
					}
					if tc.pinnedBuild {
						return execx.Result{Stdout: `{"checks":[{"context":"build","app_id":2}]}`}, nil
					}
					return execx.Result{Stdout: `{"contexts":["build"]}`}, nil
				case args == "api repos/acme/repo/branches/main --jq .protected":
					if tc.unprotected {
						return execx.Result{Stdout: "false"}, nil
					}
					return execx.Result{}, errors.New("HTTP 404")
				case strings.Contains(args, "/commits/current/check-runs?"):
					if tc.unprotected || strings.Contains(tc.rollup, `"name":"build"`) {
						return execx.Result{Stdout: `{"total_count":1,"check_runs":[{"id":1,"name":"build","head_sha":"current","status":"completed","conclusion":"success","app":{"id":1},"pull_requests":[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"current"}}]}]}`}, nil
					}
					return execx.Result{Stdout: `{"total_count":0,"check_runs":[]}`}, nil
				case tc.unprotected && args == "api repos/acme/repo/commits/current/status?per_page=1":
					return execx.Result{Stdout: `{"sha":"current","total_count":0,"statuses":[]}`}, nil
				case strings.Contains(args, "/rules/branches/"):
					if tc.noRequired {
						return execx.Result{Stdout: `[]`}, nil
					}
					return execx.Result{Stdout: `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"lint"}]}}]`}, nil
				}
				t.Fatalf("unexpected check read: %s", args)
				return execx.Result{}, nil
			}))
			var err error
			if tc.ready {
				repo.BaseBranch, repo.Branch = "", ""
				if tc.unprotected {
					repo.ReviewReceipt = &githubutil.ReviewReceipt{PRURL: repo.PRURL, Head: "current", DraftCheckNames: []string{"build"}}
				}
				err = h.confirmHeadChecks(t.Context(), &repo, "current", true, false)
			} else {
				err = h.confirmHeadChecks(t.Context(), &repo, "current", false, false)
			}
			if (err != nil) != (tc.want != "") || (err != nil && !strings.Contains(err.Error(), tc.want)) ||
				errors.Is(err, ErrChecksUnavailable) != tc.unavailable {
				t.Fatalf("confirmation error = %v, want %q (retryable=%t)", err, tc.want, tc.unavailable)
			}
		})
	}
}

func checkRollupPageJSON(branch, head, commit, rollup string, hasNextPage bool, endCursor string) string {
	return fmt.Sprintf(`{"data":{"node":{"state":"OPEN","baseRefName":"main","headRefName":%q,"headRefOid":%q,
		"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{
			"pageInfo":{"hasNextPage":%t,"endCursor":%q},"nodes":%s}}}}]}}}}`,
		branch, head, commit, hasNextPage, endCursor, rollup)
}
