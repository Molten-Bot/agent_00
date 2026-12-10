package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func TestWorkflowPollingPreservesRunsAndObservationsDuringMemoryPressure(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	w.IncludeBacklog = true
	e, items, submitted := testEngine(t, w)
	*items = []Item{{Number: 1, Repository: w.Repository, Kind: "issue", Open: true, Labels: []string{"ready"}}}
	fetch := e.Fetch
	polls := 0
	e.Fetch = func(ctx context.Context, repo string, needs ScanNeeds) ([]Item, error) {
		polls++
		return fetch(ctx, repo, needs)
	}
	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 {
		t.Fatalf("initial runs = %+v, %v", runs, err)
	}
	paused := true
	e.MemoryPressure = func() bool { return paused }
	*items = append(*items, Item{Number: 2, Repository: w.Repository, Kind: "issue", Open: true, Labels: []string{"ready"}})
	tick(t, e)
	if polls != 1 || *submitted != 1 {
		t.Fatalf("paused workflow: %d polls, %d submissions", polls, *submitted)
	}
	if err := e.Complete(runs[0].ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	runs, err = e.Runs()
	if err != nil || len(runs) != 1 || runs[0].Outcome == nil || runs[0].Outcome.Status != "succeeded" {
		t.Fatalf("recording the outcome while paused: runs=%+v, err=%v", runs, err)
	}
	paused = false
	tick(t, e)
	tick(t, e)
	runs, err = e.Runs()
	if err != nil || len(runs) != 1 || runs[0].Item.Number != 2 || *submitted != 2 {
		t.Fatalf("resumed workflow: runs=%+v, submissions=%d, err=%v", runs, *submitted, err)
	}
}

func TestIssueTriggerContinuesWhenPullRequestSnapshotFails(t *testing.T) {
	t.Parallel()
	issueWorkflow := definition("issue")
	prWorkflow := definition("pr")
	prWorkflow.Trigger = Trigger{Event: "pr.opened"}
	prWorkflow.Task.Kind = "review"
	prWorkflow.IncludeBacklog = true
	e, _, _ := testEngine(t, issueWorkflow, prWorkflow)
	ctx := context.Background()
	viewErr := errors.New("temporary pull request inspection failure")
	broken := false
	polls := 0
	var submitted []string
	e.Submit = func(_ context.Context, r Run) (string, error) {
		submitted = append(submitted, r.Workflow.ID)
		return r.Workflow.ID, nil
	}
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, command execx.Command) (execx.Result, error) {
		args := strings.Join(command.Args, " ")
		switch {
		case strings.Contains(args, "/pulls?"):
			return execx.Result{Stdout: `[{"number":2}]`}, nil
		case strings.Contains(args, "/issues?"):
			polls++
			if broken {
				return execx.Result{Stdout: `[{"number":2,"pull_request":{}},{"number":1,"labels":[{"name":"ready"}]}]`}, nil
			}
			return execx.Result{Stdout: `[{"number":2,"pull_request":{}}]`}, nil
		case strings.HasPrefix(args, "pr view"):
			if broken {
				return execx.Result{}, viewErr
			}
			return execx.Result{Stdout: `{"number":2,"state":"OPEN","headRefOid":"abc"}`}, nil
		case strings.Contains(args, openIssueQuery):
			return execx.Result{Stdout: "[]"}, nil
		case strings.HasPrefix(args, "api graphql"):
			return execx.Result{Stdout: "0"}, nil
		case strings.Contains(args, "/reviews?"):
			return execx.Result{Stdout: "[]"}, nil
		case strings.HasPrefix(args, "api user"):
			return execx.Result{Stdout: "agent"}, nil
		default:
			t.Fatalf("unexpected GitHub command: %s", args)
			return execx.Result{}, nil
		}
	})}).Fetch

	tick(t, e)
	runs, err := e.Runs()
	if err != nil || len(runs) != 1 || runs[0].Workflow.ID != prWorkflow.ID {
		t.Fatalf("initial runs = %+v, %v", runs, err)
	}
	if err := e.Complete(runs[0].ID, Outcome{Status: "succeeded"}); err != nil {
		t.Fatal(err)
	}
	broken = true
	if err := e.Tick(ctx); !errors.Is(err, viewErr) {
		t.Fatalf("tick error = %v, want pull request inspection failure", err)
	}
	if polls != 2 || strings.Join(submitted, ",") != "pr,issue" {
		t.Fatalf("polls = %d, submitted workflows = %v", polls, submitted)
	}
	if decisions, err := e.Preview(ctx, issueWorkflow); err != nil || len(decisions) != 1 || !decisions[0].Matches {
		t.Fatalf("issue preview = %+v, %v", decisions, err)
	}
	if _, err := e.Preview(ctx, prWorkflow); !errors.Is(err, viewErr) {
		t.Fatalf("pull request preview error = %v", err)
	}
	broken = false
	tick(t, e)
	if strings.Join(submitted, ",") != "pr,issue" {
		t.Fatalf("pull request recovery duplicated work: %v", submitted)
	}
}

func TestOnlyEnabledTriggersRequestGitHubData(t *testing.T) {
	t.Parallel()
	issues := definition("issues")
	disabled := definition("disabled")
	disabled.Enabled = false
	disabled.Trigger = Trigger{Event: "pr.review_requested", Value: "@me"}
	disabled.Task.Kind = "review"
	e, _, _ := testEngine(t, issues, disabled)
	calls := 0
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		calls++
		args := strings.Join(cmd.Args, " ")
		if strings.Contains(args, openIssueQuery) {
			return execx.Result{Stdout: "[]"}, nil
		}
		if !strings.Contains(args, "/issues?") {
			t.Fatalf("unneeded GitHub call %v", cmd.Args)
		}
		return execx.Result{Stdout: `[{"number":1,"pull_request":{}}]`}, nil
	})}).Fetch
	tick(t, e)
	if calls != 2 {
		t.Fatalf("issue-only poll made %d GitHub calls", calls)
	}
	e.Enabled = func() bool { return false }
	tick(t, e)
	if calls != 2 {
		t.Fatal("disabled feature polled GitHub")
	}
}

func TestBasicPRTriggerUsesOnlyPullsCollection(t *testing.T) {
	t.Parallel()
	w := definition("prs")
	w.Trigger = Trigger{Event: "pr.review_requested", Value: "reviewer"}
	w.Task.Kind = "review"
	w.IncludeBacklog = true
	e, _, submitted := testEngine(t, w)
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		if !strings.Contains(strings.Join(cmd.Args, " "), "/pulls?") {
			t.Fatalf("extra GitHub lookup: %v", cmd.Args)
		}
		return execx.Result{Stdout: `[{"number":4,"head":{"ref":"topic","sha":"abc"},"base":{"ref":"main"},"requested_reviewers":[{"login":"reviewer"}]}]`}, nil
	})}).Fetch
	tick(t, e)
	if *submitted != 1 {
		t.Fatal("missed review request")
	}
}

func TestIssueLabelScanCost(t *testing.T) {
	t.Parallel()
	for _, count := range []int{1, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			t.Parallel()
			w := definition("issues")
			w.Trigger.Value = "@me" // A literal label, even when it resembles a login.
			e, _, _ := testEngine(t, w)
			var rows []string
			for n := 1; n <= count; n++ {
				rows = append(rows, fmt.Sprintf(`{"number":%d,"pull_request":{}}`, n))
			}
			calls := 0
			e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
				calls++
				args := strings.Join(cmd.Args, " ")
				if strings.Contains(args, openIssueQuery) {
					return execx.Result{Stdout: "[]"}, nil
				}
				if args != "api --paginate repos/acme/repo/issues?state=open&per_page=100 -H X-GitHub-Api-Version: 2026-03-10" {
					t.Fatalf("unexpected lookup %v", cmd.Args)
				}
				return execx.Result{Stdout: "[" + strings.Join(rows, ",") + "]"}, nil
			})}).Fetch
			ds, err := e.Preview(context.Background(), w)
			if err != nil || len(ds) != 0 || calls != 2 {
				t.Fatalf("preview decisions=%v calls=%d err=%v", ds, calls, err)
			}
			tick(t, e)
			if calls != 4 {
				t.Fatalf("poll made %d calls", calls-2)
			}
		})
	}
}

func TestMixedWorkflowsShareCollectionListings(t *testing.T) {
	t.Parallel()
	issue := definition("issues")
	pr := definition("prs")
	pr.Trigger = Trigger{Event: "pr.ready"}
	pr.Task.Kind = "review"
	issue.IncludeBacklog, pr.IncludeBacklog = true, true
	other := pr
	other.ID = "other"
	e, _, submitted := testEngine(t, issue, pr, other)
	var calls []string
	var logs []string
	e.Fetch = (GitHub{Logf: func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }, Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		args := strings.Join(cmd.Args, " ")
		switch {
		case strings.Contains(args, "/issues?"):
			calls = append(calls, "issues")
			return execx.Result{Stdout: `[{"number":1,"labels":[{"name":"ready"}]},{"number":2,"pull_request":{}}]`}, nil
		case strings.Contains(args, openIssueQuery):
			calls = append(calls, "graphql")
			return execx.Result{Stdout: openIssuePage(`{"number":1}`)}, nil
		case strings.Contains(args, "/pulls?"):
			calls = append(calls, "pulls")
			return execx.Result{Stdout: `[{"number":2,"head":{"ref":"topic","sha":"abc"}}]`}, nil
		default:
			t.Fatalf("unexpected detail lookup %v", cmd.Args)
			return execx.Result{}, nil
		}
	})}).Fetch
	tick(t, e)
	if strings.Join(calls, ",") != "issues,graphql,pulls" || *submitted != 2 {
		t.Fatalf("calls=%v submissions=%d", calls, *submitted)
	}
	if len(logs) != 1 || !strings.Contains(logs[0], "gh_calls=3 duration_ms=") {
		t.Fatalf("scan logs=%v", logs)
	}
}

func TestWorkflowDiscoveryDoesNotConsumeEventDuringQuotaPause(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := definition("quota-discovery")
		e, _, submitted := testEngine(t, w)
		reset := time.Now().Add(time.Minute)
		cooldown := &githubutil.Cooldown{Logf: t.Logf}
		calls := 0
		runner := fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
			if strings.Contains(strings.Join(cmd.Args, " "), openIssueQuery) {
				return execx.Result{Stdout: openIssuePage(`{"number":1}`)}, nil
			}
			calls++
			remaining, deadline := 100, reset
			items := `[{"number":1,"labels":[{"name":"ready"}]}]`
			switch calls {
			case 2:
				remaining = 0
			case 3, 4:
				deadline = reset.Add(time.Hour)
				items = `[{"number":1,"labels":[{"name":"ready"}]},{"number":2,"labels":[{"name":"ready"}]}]`
			}
			return execx.Result{Stdout: items, Stderr: fmt.Sprintf(
				"* Request to https://api.github.com/repos/acme/repo/issues\n< HTTP/2.0 200 OK\n< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: %d\n< X-RateLimit-Reset: %d\n\n* Request took 1ms\n",
				remaining, deadline.Unix())}, nil
		})
		e.Fetch = (GitHub{Runner: runner, Cooldown: cooldown}).Fetch
		tick(t, e)
		time.Sleep(30 * time.Second)
		for range 2 {
			var rate *githubutil.RateLimitError
			if err := e.Tick(t.Context()); !errors.As(err, &rate) || !rate.RetryAt.Equal(reset) {
				t.Fatalf("discovery cooldown = %v", err)
			}
		}
		if calls != 2 || *submitted != 1 {
			t.Fatalf("during quota pause: calls=%d submitted=%d", calls, *submitted)
		}
		time.Sleep(time.Until(reset))
		tick(t, e)
		// The new window has 100 requests left across the next hour.
		time.Sleep(time.Hour / 100)
		tick(t, e)
		runs, err := e.Runs()
		if *submitted != 2 || len(runs) != 2 || runs[1].Item.Number != 2 || err != nil {
			t.Fatalf("resumed discovery: submitted=%d runs=%+v err=%v", *submitted, runs, err)
		}
	})
}

func TestIssueSnapshotStaysUsableDuringGraphQLFailure(t *testing.T) {
	t.Parallel()
	for _, graphErr := range []error{
		errors.New("GraphQL unavailable"),
		&githubutil.RateLimitError{RetryAt: time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)},
	} {
		t.Run(graphErr.Error(), func(t *testing.T) {
			t.Parallel()
			labeled := definition("labeled")
			assigned := definition("assigned")
			assigned.Trigger = Trigger{Event: "issue.assigned", Value: "operator"}
			pr := definition("pr")
			pr.Trigger = Trigger{Event: "pr.ready"}
			pr.Task.Kind = "review"
			e, _, _ := testEngine(t, labeled, assigned, pr)
			outage := false
			recovered := openIssuePage(graphqlIssue(1, "OPEN", "ready", `{"name":"Todo"}`))
			rest := `[{"number":4,"pull_request":{}}]`
			pulls := `[]`
			var submitted []int
			e.Submit = func(_ context.Context, r Run) (string, error) {
				submitted = append(submitted, r.Item.Number)
				return r.Workflow.ID, nil
			}
			e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
				switch args := strings.Join(cmd.Args, " "); {
				case strings.Contains(args, "/issues?"):
					return execx.Result{Stdout: rest}, nil
				case strings.Contains(args, openIssueQuery):
					if outage {
						return execx.Result{}, graphErr
					}
					return execx.Result{Stdout: recovered}, nil
				case strings.Contains(args, "/pulls?"):
					return execx.Result{Stdout: pulls}, nil
				default:
					t.Fatalf("unexpected command: %s", args)
					return execx.Result{}, nil
				}
			})}).Fetch
			tick(t, e) // Issue #1 matches before the outage.
			outage = true
			rest = `[{"number":2,"labels":[{"name":"ready"}]},{"number":3,"assignees":[{"login":"operator"}]},{"number":4,"pull_request":{}}]`
			pulls = `[{"number":4,"head":{"ref":"topic","sha":"abc"}}]`
			if err := e.Tick(t.Context()); !errors.Is(err, graphErr) {
				t.Fatalf("tick error = %v, want %v", err, graphErr)
			}
			if decisions, err := e.Preview(t.Context(), labeled); !errors.Is(err, graphErr) || len(decisions) != 0 {
				t.Fatalf("partial preview = %+v, err = %v", decisions, err)
			}
			outage = false
			tick(t, e)
			if fmt.Sprint(submitted) != "[1 2 3 4]" {
				t.Fatalf("outage blocked REST rows or replayed issue 1: submissions = %v", submitted)
			}
		})
	}
}

func TestPartialIssueScanIncludesMatchesWithoutResettingMissingIssues(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	e, _, _ := testEngine(t, w)
	discoveryErr := errors.New("GraphQL unavailable")
	var nodes []string
	rest := `[{"number":3,"state":"open"},{"number":4,"state":"open","labels":[{"name":"ready"}]}]`
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		if cmd.Args[1] == "graphql" {
			if nodes == nil {
				return execx.Result{}, discoveryErr
			}
			return execx.Result{Stdout: openIssuePage(nodes...)}, nil
		}
		return execx.Result{Stdout: rest}, nil
	})}).Fetch
	var submitted []int
	e.Submit = func(_ context.Context, run Run) (string, error) {
		submitted = append(submitted, run.Item.Number)
		return run.ID, nil
	}
	e.Status = func(string) Outcome { return Outcome{Status: "failed"} }
	if err := e.Tick(t.Context()); !errors.Is(err, discoveryErr) {
		t.Fatalf("initial tick error = %v", err)
	}
	if decisions, err := e.Preview(t.Context(), w); !errors.Is(err, discoveryErr) || len(decisions) != 0 {
		t.Fatalf("partial preview = %+v, err = %v", decisions, err)
	}
	if fmt.Sprint(submitted) != "[4]" {
		t.Fatalf("first partial scan submissions = %v, want existing matching issue 4", submitted)
	}
	rest = `[
		{"number":3,"state":"open","labels":[{"name":"ready"}]},
		{"number":5,"state":"open","labels":[{"name":"ready"}]}
	]`
	if err := e.Tick(t.Context()); !errors.Is(err, discoveryErr) {
		t.Fatalf("second tick error = %v", err)
	}
	if fmt.Sprint(submitted) != "[4 3 5]" {
		t.Fatalf("partial scan submissions = %v, want the newly matching issues 3 and 5", submitted)
	}
	nodes = []string{
		graphqlIssue(4, "OPEN", "ready", `{"name":"Todo"}`),
		graphqlIssue(1, "OPEN", "ready", `{"name":"Todo"}`),
	}
	tick(t, e)
	nodes = append(nodes, graphqlIssue(2, "OPEN", "ready", `{"name":"Todo"}`))
	tick(t, e)
	if fmt.Sprint(submitted) != "[4 3 5 1 2]" {
		t.Fatalf("submissions = %v, want new issues without replaying issue 4", submitted)
	}
}

func TestIssuePlanningStatusGatesWorkflowMatch(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	items, err := (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), openIssueQuery) {
			return execx.Result{Stdout: openIssuePage()}, nil
		}
		return execx.Result{Stdout: `[
			{"number":1,"labels":[{"name":"ready"}],"status":{"name":"Backlog"}},
			{"number":2,"labels":[{"name":"ready"}],"status":{"name":"Todo"}},
			{"number":3,"labels":[{"name":"ready"}],"status":{"name":"In progress"}},
			{"number":4,"labels":[{"name":"ready"}],"status":null},
			{"number":5,"labels":[{"name":"ready"}]}
		]`}, nil
	})}).Fetch(t.Context(), w.Repository, ScanNeeds{Issues: true})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		want := item.Number == 2 || item.Number == 5
		if got, reason := Match(w, item); got != want {
			t.Errorf("issue #%d matched = %v (%s), want %v", item.Number, got, reason, want)
		}
	}
}

// openIssuePage models gh's --jq '[.data.repository]' output for each page.
func openIssuePage(nodes ...string) string {
	return `[{"planningStatuses":{"totalCount":5},"issues":{"nodes":[` + strings.Join(nodes, ",") + `]}}]`
}

func graphqlIssue(number int, state, label, status string) string {
	return fmt.Sprintf(`{"number":%d,"state":%q,"status":%s,"labelConnection":{"totalCount":1,"nodes":[{"name":%q}]},"assigneeConnection":{"totalCount":0,"nodes":[]}}`,
		number, state, status, label)
}

func TestLabeledIssueRecoveredFromIncompleteCollection(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	w.IncludeBacklog = true
	e, _, submitted := testEngine(t, w)
	const unrelated = `{"number":1,"state":"open"}`
	const eligible = `{"number":42,"state":"open","labels":[{"name":"ready"}],"status":{"name":"Todo"}}`
	listing := "[" + unrelated + "]"
	first := graphqlIssue(1, "OPEN", "other", "null")
	match := graphqlIssue(42, "OPEN", "ready", `{"name":"Todo"}`)
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		switch {
		case strings.Contains(strings.Join(cmd.Args, " "), "/issues?"):
			return execx.Result{Stdout: listing}, nil
		case cmd.Args[1] == "graphql":
			return execx.Result{Stdout: openIssuePage(first, match) + "\n" + openIssuePage(
				match, "null",
				graphqlIssue(43, "OPEN", "ready", `{"name":"Backlog"}`),
				graphqlIssue(44, "OPEN", "other", `{"name":"Todo"}`),
				graphqlIssue(45, "CLOSED", "ready", `{"name":"Todo"}`),
				graphqlIssue(46, "OPEN", "ready", "null"),
			)}, nil
		default:
			t.Fatalf("unexpected GitHub call %v", cmd.Args)
			return execx.Result{}, nil
		}
	})}).Fetch

	decisions, err := e.Preview(t.Context(), w)
	if err != nil || len(decisions) != 5 {
		t.Fatalf("preview = %+v, err = %v", decisions, err)
	}
	for _, decision := range decisions {
		if decision.Matches != (decision.Item.Number == 42) {
			t.Errorf("unexpected preview decision: %+v", decision)
		}
	}
	if *submitted != 0 {
		t.Fatal("preview submitted work")
	}
	tick(t, e)
	listing = "[" + unrelated + "," + eligible + "]"
	tick(t, e)
	listing = "[]"
	tick(t, e)
	runs, err := e.Runs()
	if err != nil || *submitted != 1 || len(runs) != 1 || runs[0].Item.Number != 42 || runs[0].Item.IssueStatus != "Todo" {
		t.Fatalf("submissions = %d, runs = %+v, err = %v", *submitted, runs, err)
	}
}

func TestIssueRecoveryBatchesOmissionsAndPreservesPlanningStatus(t *testing.T) {
	t.Parallel()
	w := definition("issues")
	e, _, _ := testEngine(t, w)
	var nodes []string
	deleted := strings.Replace(graphqlIssue(1, "OPEN", "ready", `{"name":"Todo"}`), `"totalCount":1`, `"totalCount":101`, 1)
	backlog := strings.Replace(graphqlIssue(2, "OPEN", "different", `{"name":"Backlog"}`), `"totalCount":1`, `"totalCount":101`, 1)
	nodes = append(nodes, deleted, backlog)
	for n := 3; n <= 100; n++ {
		nodes = append(nodes, graphqlIssue(n, "OPEN", "ready", `{"name":"Todo"}`))
	}
	var commands []string
	e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
		switch {
		case strings.Contains(strings.Join(cmd.Args, " "), "/issues?"):
			commands = append(commands, "REST")
			return execx.Result{Stdout: "[]"}, nil
		case cmd.Args[1] == "graphql":
			commands = append(commands, "GraphQL")
			return execx.Result{Stdout: openIssuePage(nodes...)}, nil
		case cmd.Args[1] == "repos/acme/repo/issues/1":
			commands = append(commands, "detail 1")
			return execx.Result{Stderr: "gh: Not Found (HTTP 404)"}, errors.New("exit status 1")
		case cmd.Args[1] == "repos/acme/repo/issues/2":
			commands = append(commands, "detail 2")
			return execx.Result{Stdout: `{"number":2,"state":"open","labels":[{"name":"ready"}]}`}, nil
		default:
			t.Fatalf("unexpected detail request for issue %s", cmd.Args[1])
			return execx.Result{}, nil
		}
	})}).Fetch
	decisions, err := e.Preview(t.Context(), w)
	if err != nil || len(decisions) != 99 || strings.Join(commands, ",") != "REST,GraphQL,detail 1,detail 2" {
		t.Fatalf("preview count=%d, commands=%v, err=%v", len(decisions), commands, err)
	}
	for n, decision := range decisions {
		if decision.Matches != (n != 0) || decision.Item.Number != n+2 ||
			(n == 0 && (!decision.Item.HasIssueStatus || decision.Item.IssueStatus != "Backlog" || !contains(decision.Item.Labels, "ready"))) {
			t.Fatalf("unexpected decision for issue %d: %+v", n+2, decision)
		}
	}
}

func TestExistingIssueBecomesEligibleAfterLabelChange(t *testing.T) {
	for _, event := range []string{"issue.opened", "issue.labeled"} {
		t.Run(event, func(t *testing.T) {
			w := definition("issues")
			if event == "issue.opened" {
				w.Trigger = Trigger{Event: event}
				w.Filters.Rules = []Rule{{Field: "label", Operator: "is", Value: "ready"}}
			}
			e, _, submitted := testEngine(t, w)
			label := "triage"
			e.Fetch = (GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
				if strings.Contains(strings.Join(cmd.Args, " "), openIssueQuery) {
					return execx.Result{Stdout: openIssuePage(graphqlIssue(42, "OPEN", label, `{"name":"Todo"}`))}, nil
				}
				return execx.Result{Stdout: "[]"}, nil
			})}).Fetch
			tick(t, e)
			if *submitted != 0 {
				t.Fatal("submitted before issue matched")
			}
			label = "ready"
			tick(t, e)
			runs, err := e.Runs()
			if err != nil || len(runs) != 1 || runs[0].Item.Number != 42 {
				t.Fatalf("runs after labeling = %+v, err = %v", runs, err)
			}
			if err := e.Complete(runs[0].ID, Outcome{Status: "succeeded"}); err != nil {
				t.Fatal(err)
			}
			tick(t, e)
			if *submitted != 1 {
				t.Fatalf("submitted %d times, want once", *submitted)
			}
		})
	}
}
