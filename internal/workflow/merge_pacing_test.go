package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func TestMergeRetryDuringSubmission(t *testing.T) {
	for _, queued := range []bool{false, true} {
		name := "discovered issue"
		if queued {
			name = "queued input"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				merge := definition("merge")
				merge.Trigger = Trigger{Event: "app.prompt"}
				merge.Merge.Enabled, merge.Merge.RequireApproval = true, false
				issue := definition("issue")
				issue.IncludeBacklog = true
				e, items, _ := testEngine(t, merge, issue)
				start := time.Now()
				retryAt := start.Add(8 * time.Second)
				if err := e.transaction(func(s *State) error {
					s.Runs = append(s.Runs, Run{
						ID: "merge", RequestID: "merge-task", Workflow: merge, Status: "waiting",
						Item: Item{Kind: "app", Repository: merge.Repository}, PRURL: "https://github.com/acme/repo/pull/1",
						GitHubRetryAt: retryAt, Reason: mergeWritePaced,
					})
					if queued {
						s.Runs = append(s.Runs, Run{ID: "queued", Workflow: merge, Status: pendingInput, Input: &config.Config{},
							Item: Item{Kind: "app", Repository: merge.Repository}})
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if !queued {
					*items = []Item{{Kind: "issue", Repository: issue.Repository, Number: 2, Open: true, Labels: []string{"ready"}}}
				}
				e.InspectPR = func(context.Context, string, string) (Item, error) {
					return Item{Open: true, HeadSHA: "current-head", ChecksPassed: true}, nil
				}
				var mergedAt time.Time
				e.Merge = func(context.Context, Run) error {
					mergedAt = time.Now()
					return nil
				}
				started, release := make(chan Run, 1), make(chan struct{})
				e.Submit = func(ctx context.Context, r Run) (string, error) {
					started <- r
					select {
					case <-release:
						return "new-task", nil
					case <-ctx.Done():
						return "", ctx.Err()
					}
				}
				done := make(chan error, 1)
				go func() { done <- e.Tick(t.Context()) }()
				defer close(release)
				synctest.Wait()
				var submission Run
				select {
				case submission = <-started:
				default:
					t.Fatal("submission did not start")
				}
				time.Sleep(time.Until(retryAt))
				synctest.Wait()
				if !mergedAt.Equal(retryAt) {
					t.Fatalf("merge ran at %v, want %v while submission is blocked", mergedAt, retryAt)
				}
				runs, err := e.Runs()
				if err != nil || len(runs) != 1 || runs[0].ID != submission.ID || runs[0].Status != "dispatching" {
					t.Fatalf("in-flight submission was changed: runs=%+v err=%v", runs, err)
				}
				release <- struct{}{}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				runs, err = e.Runs()
				if err != nil || len(runs) != 1 || runs[0].ID != submission.ID || runs[0].RequestID != "new-task" || runs[0].Status != "running" {
					t.Fatalf("submission lost its binding: runs=%+v err=%v", runs, err)
				}
			})
		})
	}
}

func TestMergeRetrySharesWriteSlots(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := definition("merge")
		w.Trigger = Trigger{Event: "app.prompt"}
		w.Merge.Enabled, w.Merge.RequireApproval = true, false
		e, _, _ := testEngine(t, w, definition("discovery"))
		cooldown := &githubutil.Cooldown{Logf: t.Logf}
		e.MergeCooldown = cooldown
		start := time.Now()
		retryAt := start.Add(8 * time.Second)
		const inspectDuration = 250 * time.Millisecond
		const verifyDuration = 500 * time.Millisecond
		const firstRevalidationDelay = 9 * time.Second
		inspectionStarted := make(chan time.Time, 1)
		inspectionYielded := make(chan time.Time, 1)
		slowInspection := true
		firstRevalidation := true
		e.InspectPR = func(ctx context.Context, _ string, url string) (Item, error) {
			if url == "https://github.com/acme/repo/pull/5" {
				if slowInspection {
					slowInspection = false
					inspectionStarted <- time.Now()
					select {
					case <-ctx.Done():
						inspectionYielded <- time.Now()
						return Item{}, ctx.Err()
					case <-time.After(20 * time.Second):
					}
				}
				return Item{Open: false}, nil
			}
			if !time.Now().Before(retryAt) {
				// A competing write can reach admission before these reads finish.
				time.Sleep(inspectDuration)
				if firstRevalidation && url == "https://github.com/acme/repo/pull/1" {
					firstRevalidation = false
					time.Sleep(firstRevalidationDelay)
				}
			}
			return Item{Open: true, HeadSHA: "reviewed-head", ChecksPassed: true}, nil
		}
		var mu sync.Mutex
		var writes []string
		writeTimes := make(map[string]time.Time)
		receipts := make(map[string]int)
		observed := func() ([]string, map[string]time.Time, map[string]int) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(writes), maps.Clone(writeTimes), maps.Clone(receipts)
		}
		runner := fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			id := cmd.Args[3]
			mu.Lock()
			writes = append(writes, id)
			writeTimes[id] = time.Now()
			mu.Unlock()
			return execx.Result{Stderr: "* Request to https://api.github.com/repos/acme/repo/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		command := func(id string) execx.Command {
			return execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", id}}
		}
		firstScan, discoveryWritten := true, false
		discoveryAttempt := make(chan error, 1)
		e.Fetch = func(ctx context.Context, _ string, _ ScanNeeds) ([]Item, error) {
			if !discoveryWritten {
				_, err := cooldown.Run(ctx, runner, command("discovery"), false)
				discoveryWritten = err == nil
				if firstScan {
					firstScan = false
					discoveryAttempt <- err
				}
			}
			return nil, nil
		}
		e.Merge = func(ctx context.Context, r Run) error {
			_, err := cooldown.RunOrDeferAfterWriteSlot(ctx, runner, command(r.ID), false, func(context.Context) error {
				// Give competing writes time to contend during final verification.
				time.Sleep(verifyDuration)
				return nil
			}, time.Minute)
			return err
		}
		e.RecordMerge = func(r Run, _ time.Time) error {
			mu.Lock()
			receipts[r.ID]++
			mu.Unlock()
			return nil
		}
		queue := func(id string, number int) {
			t.Helper()
			if err := e.transaction(func(s *State) error {
				s.Runs = append(s.Runs, Run{ID: id, RequestID: id, Workflow: w, Status: "waiting",
					Item:  Item{Kind: "app", Repository: w.Repository},
					PRURL: fmt.Sprintf("https://github.com/acme/repo/pull/%d", number)})
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		queue("first", 1)
		queue("second", 2)
		if _, err := cooldown.Run(t.Context(), runner, command("seed"), false); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			e.Run(ctx)
		}()
		defer func() {
			cancel()
			<-stopped
		}()
		synctest.Wait()
		runs, err := e.Runs()
		if err != nil || len(runs) != 2 || !runs[0].GitHubRetryAt.Equal(retryAt) || !runs[1].GitHubRetryAt.Equal(retryAt) {
			t.Fatalf("expected both merges to wait until %v: runs=%+v err=%v", retryAt, runs, err)
		}
		// Task creation order can differ from the order in which merges reserve writes.
		if err := e.transaction(func(s *State) error {
			slices.Reverse(s.Runs)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-discoveryAttempt:
			var pacing *githubutil.WritePacingError
			if !errors.As(err, &pacing) || !pacing.RetryAt.Equal(retryAt) {
				t.Fatalf("work sharing the reconciler did not yield to a paced merge: %v", err)
			}
		default:
			t.Fatal("competing work blocked the reconciler")
		}
		competing := make(chan error, 1)
		go func() {
			_, err := cooldown.RunWriteWithTimeout(ctx, runner, command("competing"), false, time.Minute)
			competing <- err
		}()
		time.Sleep(4 * time.Second)
		queue("later", 3)
		queue("slow-inspection", 5)
		e.RequestScan()
		time.Sleep(4 * time.Second)
		synctest.Wait()
		if writes, _, _ := observed(); !slices.Equal(writes, []string{"seed"}) {
			t.Fatalf("write ran before slot and verification: %v", writes)
		}
		select {
		case at := <-inspectionStarted:
			if !at.Equal(start.Add(4 * time.Second)) {
				t.Fatalf("unrelated inspection started at %v", at)
			}
		default:
			t.Fatal("unrelated inspection never started")
		}
		select {
		case at := <-inspectionYielded:
			if !at.Equal(retryAt) {
				t.Fatalf("unrelated inspection yielded at %v, want %v", at, retryAt)
			}
		default:
			t.Fatal("unrelated inspection did not yield at the retry deadline")
		}
		time.Sleep(37*time.Second + firstRevalidationDelay)
		synctest.Wait()
		if err := <-competing; err != nil {
			t.Fatal(err)
		}
		order, times, counts := observed()
		if !slices.Equal(order, []string{"seed", "first", "second", "discovery", "competing", "later"}) {
			t.Fatalf("write order = %v", order)
		}
		for i, id := range []string{"first", "second", "later"} {
			want := retryAt.Add(firstRevalidationDelay + time.Duration(i)*8*time.Second + time.Duration(i+1)*(inspectDuration+verifyDuration))
			if id == "later" {
				want = want.Add(16 * time.Second)
			}
			if !times[id].Equal(want) || counts[id] != 1 {
				t.Fatalf("%s merged at %v, want %v, receipts=%d", id, times[id], want, counts[id])
			}
			if receipt, ok, err := e.AppMerge(id); err != nil || !ok || receipt.ActivationID != id || receipt.Head != "reviewed-head" {
				t.Fatalf("%s app merge receipt = %+v, %t, %v", id, receipt, ok, err)
			}
		}
		if times["discovery"].Sub(times["second"]) != 8*time.Second || times["competing"].Sub(times["discovery"]) != 8*time.Second {
			t.Fatalf("competing write skipped the shared write interval: %v", times)
		}

		queue("quota", 4)
		e.RequestScan()
		time.Sleep(time.Second)
		synctest.Wait()
		runs, err = e.Runs()
		if err != nil || len(runs) != 1 || !runs[0].pacedMerge() {
			t.Fatalf("merge was not paced before cooldown: runs=%+v err=%v", runs, err)
		}
		quotaReset := time.Now().Add(20 * time.Second)
		cooldown.ClassifyFailure(http.StatusTooManyRequests, http.Header{"Retry-After": {"20"}}, "", nil)
		time.Sleep(19 * time.Second)
		synctest.Wait()
		runs, err = e.Runs()
		_, _, counts = observed()
		if err != nil || len(runs) != 1 || !runs[0].GitHubRetryAt.Equal(quotaReset) || counts["quota"] != 0 {
			t.Fatalf("paced merge bypassed cooldown: runs=%+v err=%v", runs, err)
		}
		time.Sleep(time.Until(quotaReset))
		go func() {
			_, err := cooldown.RunWriteWithTimeout(ctx, runner, command("after-quota"), false, time.Minute)
			competing <- err
		}()
		time.Sleep(9 * time.Second)
		synctest.Wait()
		select {
		case err := <-competing:
			if err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatal("competing write did not resume after cooldown and merge")
		}
		order, times, counts = observed()
		if counts["quota"] != 1 || !times["quota"].Equal(quotaReset.Add(inspectDuration+verifyDuration)) {
			t.Fatalf("merge failed to resume after cooldown: writes=%v receipts=%v", times, counts)
		}
		if !slices.Equal(order[len(order)-2:], []string{"quota", "after-quota"}) || times["after-quota"].Sub(times["quota"]) != 8*time.Second {
			t.Fatalf("write order or pacing changed after cooldown: order=%v times=%v", order, times)
		}
	})
}

func TestMergeRetryDeadlineDoesNotCancelAdmittedWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := definition("merge")
		w.Trigger = Trigger{Event: "app.prompt"}
		w.Merge.Enabled, w.Merge.RequireApproval = true, false
		e, _, _ := testEngine(t, w)
		cooldown := &githubutil.Cooldown{Logf: t.Logf}
		e.MergeCooldown = cooldown
		start := time.Now()
		if err := e.transaction(func(s *State) error {
			s.Runs = []Run{
				{ID: "first", RequestID: "first", Workflow: w, Status: "waiting",
					Item: Item{Kind: "app", Repository: w.Repository}, PRURL: "https://github.com/acme/repo/pull/1"},
				{ID: "second", RequestID: "second", Workflow: w, Status: "waiting",
					Item: Item{Kind: "app", Repository: w.Repository}, PRURL: "https://github.com/acme/repo/pull/2",
					GitHubRetryAt: start.Add(time.Second), Reason: mergeWritePaced},
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		firstAccepted := false
		e.InspectPR = func(_ context.Context, _, url string) (Item, error) {
			merged := firstAccepted && url == "https://github.com/acme/repo/pull/1"
			return Item{Open: !merged, Merged: merged, HeadSHA: "current-head", ChecksPassed: true}, nil
		}
		var writes []string
		var receipts []string
		e.InspectPRState = func(ctx context.Context, _, _ string) (Item, error) {
			if err := ctx.Err(); err != nil {
				return Item{}, err
			}
			return Item{Merged: true, MergedAt: time.Now()}, nil
		}
		e.Merge = func(ctx context.Context, r Run) error {
			cmd := execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", r.ID}}
			runner := fakeRunner(func(ctx context.Context, _ execx.Command) (execx.Result, error) {
				writes = append(writes, r.ID)
				if r.ID == "first" {
					firstAccepted = true
					select {
					case <-time.After(2 * time.Second):
					case <-ctx.Done():
						return execx.Result{}, ctx.Err()
					}
				}
				return execx.Result{Stderr: "* Request to https://api.github.com/repos/acme/repo/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
			})
			_, err := cooldown.RunOrDeferAfterWriteSlot(ctx, runner, cmd, false, nil, time.Minute)
			return err
		}
		e.RecordMerge = func(r Run, _ time.Time) error {
			if r.AppMerge == nil || r.AppMerge.PendingVerification || r.MergeRequested {
				t.Errorf("merge %s did not record a confirmed app receipt on the admitted attempt", r.ID)
			}
			receipts = append(receipts, r.ID)
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			e.Run(ctx)
		}()
		defer func() {
			cancel()
			<-stopped
		}()
		time.Sleep(11 * time.Second)
		synctest.Wait()
		want := []string{"first", "second"}
		if !slices.Equal(writes, want) || !slices.Equal(receipts, want) {
			t.Fatalf("writes=%v receipts=%v, want %v for both", writes, receipts, want)
		}
	})
}

func TestMergePreflightYieldsToNewRetryDeadline(t *testing.T) {
	testMergePreflightYield(t, false)
}

func TestMergeBaseReadYieldsToNewRetryDeadline(t *testing.T) {
	testMergePreflightYield(t, true)
}

func testMergePreflightYield(t *testing.T, readBase bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		w := definition("merge")
		w.Trigger = Trigger{Event: "app.prompt"}
		w.Merge.Enabled, w.Merge.RequireApproval = true, false
		e, _, _ := testEngine(t, w)
		cooldown := &githubutil.Cooldown{Logf: t.Logf}
		e.MergeCooldown = cooldown
		const slot = 8 * time.Second
		command := func(id string) execx.Command {
			return execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", id}}
		}
		var writes []string
		runner := fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			writes = append(writes, cmd.Args[3])
			return execx.Result{Stderr: "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		e.Merge = func(ctx context.Context, r Run) error {
			_, err := cooldown.RunOrDeferAfterWriteSlot(ctx, runner, command(r.ID), false, nil, time.Minute)
			return err
		}
		start := time.Now()
		if _, err := cooldown.Run(t.Context(), runner, command("seed"), false); err != nil {
			t.Fatal(err)
		}
		const thirdPR = "https://github.com/acme/repo/pull/3"
		var yielded time.Time
		slowPreflight := func(ctx context.Context, url string) error {
			if url == thirdPR && time.Now().Equal(start.Add(slot)) {
				select {
				case <-ctx.Done():
					yielded = time.Now()
					return fmt.Errorf("read pull request evidence: %w", ctx.Err())
				case <-time.After(3 * slot):
				}
			}
			return nil
		}
		e.InspectPR = func(ctx context.Context, _, url string) (Item, error) {
			if !readBase {
				if err := slowPreflight(ctx, url); err != nil {
					return Item{}, err
				}
			}
			return Item{Open: true, HeadSHA: "current-head", ChecksPassed: true}, nil
		}
		if readBase {
			e.CheckReviewBase = func(ctx context.Context, receipt githubutil.ReviewReceipt) error {
				return slowPreflight(ctx, receipt.PRURL)
			}
		}
		if err := e.transaction(func(s *State) error {
			for i, id := range []string{"first", "second", "third"} {
				r := Run{
					ID: id, RequestID: id, Workflow: w, Status: "waiting",
					Item: Item{Kind: "app", Repository: w.Repository}, PRURL: fmt.Sprintf("https://github.com/acme/repo/pull/%d", i+1),
				}
				if readBase && r.PRURL == thirdPR {
					receipt := fixtureRunReviewReceipt(r, r.PRURL)
					receipt.Head, receipt.Base, receipt.BaseBranch = "current-head", "reviewed-base", "main"
					r.Outcome = &Outcome{Status: "succeeded", ReviewRequired: true, ReviewReceipt: receipt}
				}
				s.Runs = append(s.Runs, r)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		tick(t, e)
		competing := make(chan error, 1)
		go func() {
			_, err := cooldown.RunWriteWithTimeout(t.Context(), runner, command("competing"), false, time.Minute)
			competing <- err
		}()
		synctest.Wait()
		time.Sleep(time.Until(start.Add(slot)))
		tick(t, e)
		if !yielded.Equal(start.Add(2*slot)) || !slices.Equal(writes, []string{"seed", "first"}) {
			t.Fatalf("third preflight yielded at %v, writes=%v", yielded, writes)
		}
		runs, err := e.Runs()
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(runs, func(r Run) bool { return r.ID == "third" })
		if i < 0 || !runs[i].pacedMerge() || !runs[i].GitHubRetryAt.Equal(yielded) {
			t.Fatalf("third merge did not retain its paced retry at %v: %+v", yielded, runs)
		}
		tick(t, e)
		time.Sleep(time.Until(start.Add(3 * slot)))
		tick(t, e)
		if err := <-competing; err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(writes, []string{"seed", "first", "second", "third", "competing"}) {
			t.Fatalf("writes=%v", writes)
		}
		for _, id := range []string{"first", "second", "third"} {
			if receipt, ok, err := e.AppMerge(id); err != nil || !ok || receipt.ActivationID != id {
				t.Fatalf("missing merge receipt for %s: %+v, %v", id, receipt, err)
			}
		}
	})
}

func TestReviewWritebackReleasesSkippedReadyReservation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := definition("review")
		w.Task.Kind, w.Trigger.Event = "review", "pr.opened"
		e, _, _ := testEngine(t, w)
		cooldown := &githubutil.Cooldown{Logf: t.Logf}
		e.MergeCooldown = cooldown
		const prURL = "https://github.com/acme/repo/pull/42"
		receipt := fixtureReviewReceipt(w, prURL)
		if err := e.transaction(func(s *State) error {
			s.Runs = []Run{{ID: "review-run", RequestID: "review-task", Workflow: w,
				Item: Item{Kind: "pr", Repository: w.Repository}, Status: awaitingReview, PRURL: prURL,
				Outcome: &Outcome{Status: "succeeded", ReviewReceipt: receipt, PendingReviewGate: &githubutil.PendingReviewGate{MarkReady: true}}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		runner := fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			if slices.Contains(cmd.Args, "ready") {
				t.Error("skipped mark-ready reached GitHub")
			}
			return execx.Result{Stderr: "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"}, nil
		})
		write := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/repo/issues/1/comments"}}
		if _, err := cooldown.Run(t.Context(), runner, write, false); err != nil {
			t.Fatal(err)
		}
		mergeCtx := githubutil.WithWriteReservation(t.Context(), "other-merge")
		_, err := cooldown.RunOrDeferAfterWriteSlot(mergeCtx, runner, write, false, nil, time.Minute)
		var pacing *githubutil.WritePacingError
		if !errors.As(err, &pacing) {
			t.Fatalf("expected a paced merge reservation, got %v", err)
		}
		draft := true
		e.InspectPR = func(context.Context, string, string) (Item, error) {
			return Item{Open: true, Draft: draft, HeadSHA: receipt.Head}, nil
		}
		e.FinishReview = func(ctx context.Context, _ githubutil.ReviewReceipt, gate *githubutil.PendingReviewGate) error {
			if !gate.MarkReady {
				return nil
			}
			_, err := cooldown.Run(ctx, runner, execx.Command{Name: "gh", Args: []string{"pr", "ready", prURL}}, false)
			return err
		}
		tick(t, e)
		runs, err := e.Runs()
		if err != nil || len(runs) != 1 || !runs[0].GitHubRetryAt.Equal(pacing.RetryAt) {
			t.Fatalf("expected deferred mark-ready: runs=%+v err=%v", runs, err)
		}
		cooldown.CancelWriteReservation("other-merge")
		draft = false
		time.Sleep(time.Until(pacing.RetryAt))
		tick(t, e)
		if _, err := cooldown.RunWriteWithTimeout(t.Context(), runner, write, false, time.Second); err != nil {
			t.Fatalf("parked mark-ready blocked a subsequent write: %v", err)
		}
	})
}

func TestMergeRetryResumesRequestedDiscovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		merge := definition("merge")
		merge.Trigger = Trigger{Event: "app.prompt"}
		merge.Merge.Enabled, merge.Merge.RequireApproval = true, false
		e, _, _ := testEngine(t, merge, definition("discovery"))
		start := time.Now()
		retryAt := start.Add(8 * time.Second)
		var events []string
		e.Fetch = func(ctx context.Context, _ string, _ ScanNeeds) ([]Item, error) {
			if time.Now().Equal(start.Add(time.Second)) {
				events = append(events, "requested scan")
				<-ctx.Done()
				return nil, ctx.Err()
			}
			events = append(events, "scan")
			return nil, nil
		}
		e.InspectPR = func(context.Context, string, string) (Item, error) {
			return Item{Open: true, HeadSHA: "current-head", ChecksPassed: true}, nil
		}
		e.Merge = func(context.Context, Run) error {
			events = append(events, "merge")
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			e.Run(ctx)
		}()
		defer func() {
			cancel()
			<-stopped
		}()
		time.Sleep(time.Second)
		synctest.Wait()
		if err := e.transaction(func(s *State) error {
			s.Runs = append(s.Runs, Run{
				ID: "merge", RequestID: "merge-task", Workflow: merge, Status: "waiting",
				Item: Item{Kind: "app", Repository: merge.Repository}, PRURL: "https://github.com/acme/repo/pull/1",
				GitHubRetryAt: retryAt, Reason: mergeWritePaced,
			})
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		e.RequestScan()
		synctest.Wait()
		time.Sleep(time.Until(retryAt))
		synctest.Wait()
		want := []string{"scan", "requested scan", "merge", "scan"}
		if !slices.Equal(events, want) {
			t.Fatalf("events = %v, want %v by retry deadline", events, want)
		}
	})
}

func TestMergeReceiptFailureAllowsOtherDueRuns(t *testing.T) {
	w := definition("merge")
	w.Merge.Enabled = true
	e, _, _ := testEngine(t, w)
	now := time.Now()
	e.Now = func() time.Time { return now }
	if err := e.transaction(func(s *State) error {
		for _, id := range []string{"first", "second"} {
			s.Runs = append(s.Runs, Run{ID: id, RequestID: id, Workflow: w, Status: "waiting", Item: Item{Kind: "issue", Repository: w.Repository}, PRURL: "https://github.com/acme/repo/pull/1", GitHubRetryAt: now, ObservedMerge: &mergeReceipt{MergedAt: now}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var receipts []string
	failure := errors.New("receipt unavailable")
	e.RecordIssueMerge = func(r Run, _ Item, _ bool) error {
		receipts = append(receipts, r.ID)
		if r.ID == "first" && len(receipts) == 1 {
			return failure
		}
		return nil
	}
	if err := e.tick(t.Context(), true); !errors.Is(err, failure) {
		t.Fatalf("first retry = %v", err)
	}
	if !slices.Equal(receipts, []string{"first", "second"}) {
		t.Fatalf("receipt attempts = %v", receipts)
	}
	if err := e.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(receipts) != 2 {
		t.Fatalf("early receipt retry: %v", receipts)
	}
	now = now.Add(30 * time.Second)
	if err := e.tick(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(receipts, []string{"first", "second", "first"}) {
		t.Fatalf("receipt retries = %v", receipts)
	}
}
