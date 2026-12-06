package githubutil

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
)

type cliRunner func(context.Context, execx.Command) (execx.Result, error)

func (f cliRunner) Run(ctx context.Context, cmd execx.Command) (execx.Result, error) {
	return f(ctx, cmd)
}

func TestCLIWriteCancellationBeforeAndAfterPermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Cooldown{Logf: t.Logf}
		cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/repo/git/refs"}}
		release := make(chan struct{})
		holderDone := make(chan struct{})
		defer func() {
			close(release)
			<-holderDone
		}()
		go func() {
			defer close(holderDone)
			holder := cliRunner(func(context.Context, execx.Command) (execx.Result, error) {
				<-release
				return execx.Result{}, nil
			})
			_, _ = c.Run(t.Context(), holder, cmd, false)
		}()
		synctest.Wait()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			write := cliRunner(func(context.Context, execx.Command) (execx.Result, error) {
				t.Error("write started while permit was held")
				return execx.Result{}, nil
			})
			_, err := c.RunWriteWithTimeout(ctx, write, cmd, false, time.Minute)
			done <- err
		}()
		synctest.Wait()
		cancel()
		err := <-done
		var paced *WritePacingError
		if !errors.As(err, &paced) || !errors.Is(err, context.Canceled) || !paced.RetryAt.After(time.Now()) {
			t.Fatalf("canceled permit wait = %v", err)
		}
	})

	t.Run("during command", func(t *testing.T) {
		c := &Cooldown{Logf: t.Logf}
		cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/repo/git/refs"}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		write := cliRunner(func(ctx context.Context, _ execx.Command) (execx.Result, error) {
			cancel()
			return execx.Result{}, ctx.Err()
		})
		_, err := c.RunWriteWithTimeout(ctx, write, cmd, false, time.Minute)
		var paced *WritePacingError
		if !errors.Is(err, context.Canceled) || errors.As(err, &paced) {
			t.Fatalf("canceled write execution = %v", err)
		}
	})
}

func TestCanceledWriteWaiterReleasesQueueTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &Cooldown{Logf: t.Logf, writeNext: start.Add(writeInterval)}
		cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/repo/git/refs"}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		canceled := make(chan error, 1)
		go func() {
			_, err := c.Run(ctx, cliRunner(func(context.Context, execx.Command) (execx.Result, error) {
				t.Error("canceled write reached GitHub")
				return execx.Result{}, nil
			}), cmd, false)
			canceled <- err
		}()
		synctest.Wait()
		next := make(chan error, 1)
		go func() {
			_, err := c.Run(t.Context(), cliRunner(func(context.Context, execx.Command) (execx.Result, error) {
				if at := time.Now(); !at.Equal(start.Add(writeInterval)) {
					t.Errorf("next write started at %v, want %v", at, start.Add(writeInterval))
				}
				return execx.Result{}, nil
			}), cmd, false)
			next <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-canceled; !errors.Is(err, context.Canceled) {
			t.Fatalf("waiting writer returned %v", err)
		}
		if err := <-next; err != nil {
			t.Fatal(err)
		}
	})
}

func TestSlowMergeRevalidationPreservesEarlierRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &Cooldown{Logf: t.Logf, writeNext: start.Add(writeInterval)}
		var writes []string
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			writes = append(writes, cmd.Args[3])
			return execx.Result{Stderr: "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		merge := func(id string, admitted bool) {
			t.Helper()
			cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", id}}
			_, err := c.RunOrDeferAfterWriteSlot(WithWriteReservation(t.Context(), id), runner, cmd, false, nil, time.Minute)
			var pacing *WritePacingError
			if admitted && err != nil || !admitted && !errors.As(err, &pacing) {
				t.Fatalf("merge %s admitted=%t, got %v", id, admitted, err)
			}
			if admitted {
				c.CancelWriteReservation(id)
			}
		}
		for _, id := range []string{"first", "second", "third"} {
			merge(id, false)
		}
		time.Sleep(writeInterval)
		c.HoldWriteReservation("first")
		merge("first", true)
		c.HoldWriteReservation("second")
		merge("second", false)
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		waiting := make(chan error, 1)
		go func() {
			cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "issue"}}
			_, err := c.Run(ctx, runner, cmd, false)
			waiting <- err
		}()
		synctest.Wait()
		c.HoldWriteReservation("third")
		time.Sleep(17 * time.Second)
		synctest.Wait()
		if len(writes) != 1 {
			t.Fatalf("write bypassed the earlier reservation during revalidation: %v", writes)
		}
		merge("third", false)
		c.HoldWriteReservation("second")
		merge("second", true)
		time.Sleep(writeInterval)
		c.HoldWriteReservation("third")
		merge("third", true)
		if err := <-waiting; err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(writes, ","); got != "first,second,third,issue" {
			t.Fatalf("write order = %s", got)
		}
	})
}

func TestMergeRetryGivesOverdueReviewFullWriteInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := &Cooldown{Logf: t.Logf, writeNext: time.Now().Add(writeInterval)}
		var writes []string
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			writes = append(writes, cmd.Args[3])
			return execx.Result{Stderr: "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		reviewCtx := WithWorkflowWriteRetryScope(WithWriteReservation(t.Context(), ""), "review")
		review := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "review"}}
		mergeCtx := WithWriteReservation(t.Context(), "merge")
		merge := execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", "merge"}}
		var pacing *WritePacingError
		firstMergeCtx := WithWriteReservation(t.Context(), "first-merge")
		if _, err := c.RunOrDeferAfterWriteSlot(firstMergeCtx, runner, merge, false, nil, time.Minute); !errors.As(err, &pacing) {
			t.Fatalf("first merge did not defer: %v", err)
		}
		if _, err := c.Run(reviewCtx, runner, review, false); !errors.As(err, &pacing) {
			t.Fatalf("review did not park: %v", err)
		}
		reviewExpiry := pacing.RetryAt.Add(writeRetryGrace)
		if _, err := c.RunOrDeferAfterWriteSlot(mergeCtx, runner, merge, false, nil, time.Minute); !errors.As(err, &pacing) {
			t.Fatalf("merge did not reserve a turn: %v", err)
		}
		c.CancelWriteReservation("first-merge")
		time.Sleep(time.Until(pacing.RetryAt))
		c.HoldWriteReservation("merge")
		time.Sleep(time.Until(reviewExpiry) + time.Second)
		wantRetry := time.Now().Add(writeInterval)
		if _, err := c.RunOrDeferAfterWriteSlot(mergeCtx, runner, merge, false, nil, time.Minute); !errors.As(err, &pacing) || !pacing.RetryAt.Equal(wantRetry) {
			t.Fatalf("merge did not yield for a full write interval: pacing=%+v err=%v want=%v", pacing, err, wantRetry)
		}
		if _, err := c.Run(reviewCtx, runner, review, false); err != nil {
			t.Fatalf("overdue review lost its turn: %v", err)
		}
		time.Sleep(time.Until(wantRetry))
		c.HoldWriteReservation("merge")
		if _, err := c.RunOrDeferAfterWriteSlot(mergeCtx, runner, merge, false, nil, time.Minute); err != nil {
			t.Fatalf("merge did not proceed after review: %v", err)
		}
		if got := strings.Join(writes, ","); got != "review,merge" {
			t.Fatalf("write order = %s", got)
		}
	})
}

func TestYieldingIssueWriteKeepsPriorityAcrossAdmissionTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		c := &Cooldown{Logf: t.Logf, writeNext: start.Add(writeInterval)}
		var writes []string
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			writes = append(writes, cmd.Args[3])
			return execx.Result{Stderr: "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		command := func(id string) execx.Command {
			return execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", id}}
		}
		merge := func(id string, admitted bool) {
			t.Helper()
			_, err := c.RunOrDeferAfterWriteSlot(WithWriteReservation(t.Context(), id), runner, command(id), false, nil, time.Minute)
			var pacing *WritePacingError
			if admitted && err != nil || !admitted && !errors.As(err, &pacing) {
				t.Fatalf("merge %s admitted=%t, got %v", id, admitted, err)
			}
			if admitted {
				c.CancelWriteReservation(id)
			}
		}
		earlier := []string{"one", "two", "three", "four"}
		for _, id := range earlier {
			merge(id, false)
		}
		issue := command("issue")
		issueResult := make(chan error, 1)
		go func() {
			ctx := WithWriteRetryScope(WithCaller(t.Context(), "issue_admission"), "issue-admission:fixture")
			_, err := c.RunWriteWithTimeout(ctx, runner, issue, false, 30*time.Second)
			issueResult <- err
		}()
		synctest.Wait()
		merge("later", false)
		for i, id := range earlier {
			time.Sleep(writeInterval)
			c.HoldWriteReservation(id)
			merge(id, true)
			for _, waiting := range earlier[i+1:] {
				c.HoldWriteReservation(waiting)
				merge(waiting, false)
			}
			c.HoldWriteReservation("later")
			merge("later", false)
		}
		var pacing *WritePacingError
		if err := <-issueResult; !errors.As(err, &pacing) {
			t.Fatalf("issue write did not yield at the admission timeout: %v", err)
		}
		time.Sleep(writeInterval)
		c.HoldWriteReservation("later")
		merge("later", false)
		// Recovery can pick up a write originally attempted during admission.
		recovery := WithWriteRetryScope(WithCaller(t.Context(), "issue_recovery"), "issue-admission:fixture")
		if _, err := c.RunWriteWithTimeout(recovery, runner, issue, false, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		time.Sleep(writeInterval)
		c.HoldWriteReservation("later")
		merge("later", true)
		if got := strings.Join(writes, ","); got != "one,two,three,four,issue,later" {
			t.Fatalf("write order = %s", got)
		}
	})
}

func TestCLIThrottleSharesObservedQuotaAcrossCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reset := time.Now().Add(time.Minute)
		var calls atomic.Int32
		runner := cliRunner(func(_ context.Context, _ execx.Command) (execx.Result, error) {
			remaining := 0
			if calls.Add(1) > 1 {
				remaining = 4999
				reset = time.Now().Add(time.Hour)
			}
			return execx.Result{Stdout: "[]", Stderr: fmt.Sprintf(
				"* Request to https://api.github.com/repos/acme/repo/issues\n< HTTP/2.0 200 OK\n< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: %d\n< X-RateLimit-Reset: %d\n\n[]\n* Request took 1ms\n",
				remaining, reset.Unix())}, nil
		})
		c := &Cooldown{Logf: t.Logf}
		cmd := execx.Command{Name: "gh", Args: []string{"api", "repos/acme/repo/issues"}}
		failures := make(chan error, 3)
		var workers sync.WaitGroup
		for _, caller := range []string{"issue_admission", "workflow_review", "worker_checks"} {
			workers.Go(func() {
				_, err := c.Run(WithCaller(t.Context(), caller), runner, cmd, false)
				failures <- err
			})
		}
		workers.Wait()
		close(failures)
		var limited int
		for err := range failures {
			if err == nil {
				continue
			}
			var rate *RateLimitError
			if !errors.As(err, &rate) || !rate.RetryAt.Equal(reset) {
				t.Fatal(err)
			}
			limited++
		}
		if limited != 2 || calls.Load() != 1 || c.Status().Core.Remaining != 0 {
			t.Fatalf("rate-limited workers=%d HTTP requests=%d quota=%+v", limited, calls.Load(), c.Status().Core)
		}
		time.Sleep(time.Minute)
		if _, err := c.Run(t.Context(), runner, cmd, false); err != nil || calls.Load() != 2 {
			t.Fatalf("request after reset calls=%d err=%v", calls.Load(), err)
		}
	})
}

func TestCLIWorkflowDiscoveryPacesEachRESTPage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var times []time.Time
		var logs []string
		c := &Cooldown{Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }}
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			times = append(times, time.Now())
			endpoint := cmd.Args[1]
			link, bucket := "", "core"
			switch endpoint {
			case "repos/acme/repo/pulls?per_page=100":
				link = "< Link: <https://api.github.com/repositories/42/pulls?per_page=100&page=2>; rel=\"next\"\n"
			case "repositories/42/pulls?per_page=100&page=2":
			case "graphql":
				bucket = "graphql"
			default:
				t.Fatalf("unexpected request %v", cmd.Args)
			}
			return execx.Result{Stdout: "[]", Stderr: fmt.Sprintf(
				"* Request to https://api.github.com/%s\n< HTTP/2.0 200 OK\n< X-RateLimit-Resource: %s\n%s\n[]\n* Request took 1ms\n",
				endpoint, bucket, link)}, nil
		})
		ctx := WithCaller(t.Context(), "workflow_discovery")
		result, err := c.Run(ctx, runner, execx.Command{Name: "gh", Args: []string{"api", "--paginate", "repos/acme/repo/pulls?per_page=100"}}, true)
		if err != nil || result.Stdout != "[]\n[]\n" {
			t.Fatalf("pages = %+v, %v", result, err)
		}
		for range 2 {
			if _, err := c.Run(ctx, runner, execx.Command{Name: "gh", Args: []string{"api", "graphql", "-f", "query={viewer{login}}"}}, false); err != nil {
				t.Fatal(err)
			}
		}
		want := []time.Duration{0, 2 * time.Second, 4 * time.Second, 5 * time.Second}
		for i, when := range times {
			if got := when.Sub(start); got != want[i] {
				t.Fatalf("request %d started at %s, want %s", i, got, want[i])
			}
		}
		if len(logs) != 4 || !strings.Contains(logs[0], "caller=workflow_discovery bucket=core") ||
			!strings.Contains(logs[2], "caller=workflow_discovery bucket=graphql") {
			t.Fatalf("request counters: %v", logs)
		}
	})
}

func TestCLITraceRedactsSubprocessFailureAndCountsSecondaryLimit(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("gh"); err != nil {
		t.Skip("gh CLI unavailable")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Unrelated-Header", "fixture-private-header")
		w.Header().Set("X-RateLimit-Resource", "core")
		w.Header().Set("Retry-After", "23")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"message":"secondary rate limit"}`)
	}))
	defer server.Close()
	now := time.Now()
	c := &Cooldown{Logf: t.Logf, Now: func() time.Time { return now }}
	cmd := execx.Command{Name: "gh", Args: []string{"api", server.URL + "/fixture-private-url"},
		Env: []string{"PATH=" + os.Getenv("PATH"), "GH_CONFIG_DIR=" + t.TempDir(), "GH_TOKEN=local-fixture"}}
	result, err := c.Run(WithCaller(t.Context(), "worker_review"), execx.OSRunner{}, cmd, false)
	var rate *RateLimitError
	if !errors.As(err, &rate) || !rate.Rejected || !rate.RetryAt.Equal(now.Add(23*time.Second)) {
		t.Fatalf("retry = %v, stdout=%q stderr=%q", err, result.Stdout, result.Stderr)
	}
	visible := fmt.Sprint(result.Stderr, rate.Cause)
	if strings.Contains(visible, "fixture-private") || strings.Contains(visible, "local-fixture") {
		t.Fatalf("raw request trace escaped: %s", visible)
	}
	if _, err := c.Run(t.Context(), execx.OSRunner{}, cmd, false); !errors.As(err, &rate) || calls.Load() != 1 {
		t.Fatalf("got %v after %d calls", err, calls.Load())
	}
}

func TestCLIPacesActiveReadsAndWritesAcrossCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var starts []time.Duration
		c := &Cooldown{Logf: t.Logf}
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			starts = append(starts, time.Since(start))
			trace := "* Request to https://api.github.com/repos/acme/repo/pulls\n< HTTP/2.0 200 OK\n\n[]\n* Request took 1ms\n"
			if cmd.Args[0] == "pr" {
				trace += trace
			}
			return execx.Result{Stdout: "[]", Stderr: trace}, nil
		})
		run := func(caller string, args ...string) {
			t.Helper()
			if _, err := c.Run(WithCaller(t.Context(), caller), runner, execx.Command{Name: "gh", Args: args}, false); err != nil {
				t.Fatal(err)
			}
		}

		run("issue_admission", "api", "--method", "POST", "repos/acme/repo/issues/1/labels")
		run("worker_checks", "pr", "checks", "1")
		run("workflow_review", "api", "repos/acme/repo/pulls/1/reviews")
		run("workflow_merge", "api", "graphql", "-f", "query=mutation{example}")
		want := []time.Duration{0, requestInterval, 3 * requestInterval, writeInterval}
		for i, got := range starts {
			if got != want[i] {
				t.Errorf("command %d started at %s, want %s", i, got, want[i])
			}
		}
	})
}

func TestCLIUsesObservedRESTQuotaForActivePacing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		reset := start.Add(time.Minute)
		var starts []time.Duration
		c := &Cooldown{Logf: t.Logf}
		runner := cliRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			starts = append(starts, time.Since(start))
			endpoint := cmd.Args[1]
			trace := fmt.Sprintf("* Request to https://api.github.com/%s\n< HTTP/2.0 200 OK\n", endpoint)
			if endpoint != "graphql" {
				remaining := 2
				if len(starts) > 1 {
					remaining = 1
				}
				trace += fmt.Sprintf("< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: %d\n< X-RateLimit-Reset: %d\n", remaining, reset.Unix())
			}
			return execx.Result{Stdout: "[]", Stderr: trace + "* Request took 1ms\n"}, nil
		})
		for _, args := range [][]string{
			{"api", "repos/acme/repo/issues"},
			{"api", "graphql", "-f", "query={viewer{login}}"},
			{"api", "repos/acme/repo/pulls"},
			{"api", "repos/acme/repo/pulls"},
		} {
			if _, err := c.Run(WithCaller(t.Context(), "worker_checks"), runner, execx.Command{Name: "gh", Args: args}, false); err != nil {
				t.Fatal(err)
			}
		}
		want := []time.Duration{0, requestInterval, 30 * time.Second, time.Minute}
		for i, got := range starts {
			if got != want[i] {
				t.Errorf("command %d started at %s, want %s", i, got, want[i])
			}
		}
	})
}

func TestCLIResumesSlowerAfterSecondaryLimitWithRESTQuotaRemaining(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var starts []time.Duration
		c := &Cooldown{Logf: t.Logf}
		runner := cliRunner(func(_ context.Context, _ execx.Command) (execx.Result, error) {
			starts = append(starts, time.Since(start))
			const request = "* Request to https://api.github.com/repos/acme/repo/issues\n"
			quota := fmt.Sprintf("< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: 4943\n< X-RateLimit-Reset: %d\n", start.Add(time.Hour).Unix())
			if len(starts) == 1 {
				return execx.Result{Stderr: request + "< HTTP/2.0 403 Forbidden\n< Retry-After: 20\n" + quota + "\n* Request took 1ms\ngh: secondary rate limit"}, errors.New("exit status 1")
			}
			return execx.Result{Stdout: "[]", Stderr: request + "< HTTP/2.0 200 OK\n" + quota + "\n* Request took 1ms"}, nil
		})
		cmd := execx.Command{Name: "gh", Args: []string{"api", "repos/acme/repo/issues"}}
		for _, caller := range []string{"issue_admission", "workflow_review", "worker_checks"} {
			_, err := c.Run(WithCaller(t.Context(), caller), runner, cmd, false)
			var rate *RateLimitError
			if !errors.As(err, &rate) || !rate.Rejected || !rate.RetryAt.Equal(start.Add(20*time.Second)) {
				t.Fatalf("%s: got %v, want definite secondary limit rejection", caller, err)
			}
		}
		if status := c.Status(); len(starts) != 1 || status.Core == nil || status.Core.Remaining != 4943 || status.DiscoveryPaused {
			t.Fatalf("started %d requests, status %+v", len(starts), status)
		}
		time.Sleep(20 * time.Second)
		for range 2 {
			if _, err := c.Run(t.Context(), runner, cmd, false); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(slowWindow)
		for range 2 {
			if _, err := c.Run(t.Context(), runner, cmd, false); err != nil {
				t.Fatal(err)
			}
		}
		restSpacing := (time.Hour - starts[3]) / 4943
		if starts[1] != 20*time.Second || starts[2]-starts[1] != slowInterval || starts[4]-starts[3] != restSpacing {
			t.Fatalf("request start times: %v", starts)
		}
	})
}
