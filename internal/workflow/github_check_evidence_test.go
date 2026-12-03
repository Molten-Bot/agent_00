package workflow

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func TestMergeReconcilesMissingPRChecks(t *testing.T) {
	t.Parallel()
	const (
		repo          = "acme/repo"
		prURL         = "https://github.com/acme/repo/pull/42"
		state         = `"id":"PR_id","number":42,"state":"OPEN","baseRefName":"main","headRefName":"task","headRefOid":"current"`
		green         = `{"id":1,"node_id":"CR_green","name":"CI","head_sha":"current","status":"completed","conclusion":"success","app":{"id":15368},"check_suite":{"id":42},"pull_requests":[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"current"}}]}`
		overview      = `[{"name":"CI","conclusion":"SUCCESS"}]`
		rule          = `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"CI","integration_id":15368}]}}]`
		required      = `[{"id":"CR_green","name":"CI","conclusion":"SUCCESS","isRequired":true,"checkSuite":{"app":{"databaseId":15368}}}]`
		passingRuns   = `{"total_count":1,"check_runs":[` + green + `]}`
		linkedCIRun   = `{"head_sha":"current","check_suite_id":42,"status":"completed","conclusion":"success","pull_requests":[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"current"}}]}`
		ciRuns        = `{"total_count":1,"workflow_runs":[` + linkedCIRun + `]}`
		pushCIRuns    = `{"total_count":1,"workflow_runs":[{"head_sha":"current","head_branch":"task","head_repository":{"full_name":"acme/repo"},"event":"push","check_suite_id":42,"status":"completed","conclusion":"success","pull_requests":[]}]}`
		cancelledPush = `{"head_sha":"current","head_branch":"other-branch","head_repository":{"full_name":"acme/repo"},"event":"push","check_suite_id":43,"status":"completed","conclusion":"cancelled","pull_requests":[]}`
		mixedCIRuns   = `{"total_count":2,"workflow_runs":[` + cancelledPush + "," + linkedCIRun + `]}`
		failedSibling = `{"total_count":2,"check_runs":[` + green + `,{"id":2,"name":"lint","head_sha":"current","status":"completed","conclusion":"failure","app":{"id":15368},"pull_requests":[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"current"}}]}]}`
	)
	const customWorkflows = `{"total_count":2,"workflows":[{"id":16,"name":"Lint","path":".github/workflows/lint.yml","state":"active"},{"id":17,"name":"CI","path":".github/workflows/build.yml","state":"active"}]}`
	withStatus := `[{"context":"lint","state":"SUCCESS"},` + required[1:]
	lintRun := strings.NewReplacer(`"CI"`, `"lint"`, `"id":1,`, `"id":2,`, "CR_green", "CR_lint").Replace(green)
	pushCheck := strings.Replace(green, `[{"number":42,"url":"https://api.github.com/repos/acme/repo/pulls/42","head":{"sha":"current"}}]`, "[]", 1)
	pushCheckRuns := `{"total_count":1,"check_runs":[` + pushCheck + `]}`
	lintPushCheck := strings.NewReplacer(`"CI"`, `"lint"`, `"id":1,`, `"id":2,`, "CR_green", "CR_lint", `"id":42`, `"id":43`).Replace(pushCheck)
	for _, tc := range []struct {
		name, runs, rules, flat, paginated, finalHead string
		protection404, fullProtection, contexts       string
		mergeState, commitStatus, configuredWorkflows string
		workflowRuns, lintRuns, workflows, customPath string
		want, lowQuota, fork                          bool
		exactReads                                    int
	}{
		{name: "normal poll", flat: overview, want: true},
		{name: "paginated PR evidence first", paginated: required, runs: passingRuns, exactReads: 2, want: true},
		{name: "clean paginated rollup omits failed optional sibling", paginated: required, runs: failedSibling, exactReads: 2},
		{name: "commit inventory omits required check in paginated rollup",
			paginated: `[{"id":"CR_lint","name":"lint","conclusion":"SUCCESS"},` + required[1:],
			runs:      `{"total_count":1,"check_runs":[` + lintRun + `]}`, exactReads: 2},
		{name: "linked Actions evidence for a required check", runs: passingRuns, want: true, exactReads: 2},
		{name: "linked Actions evidence with configured CI on an unprotected branch", runs: passingRuns, workflowRuns: ciRuns,
			protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "discover conventional CI among several workflows", runs: passingRuns, workflowRuns: ciRuns,
			workflows:     `{"total_count":2,"workflows":[{"id":16,"path":".github/workflows/lint.yml","state":"active"},{"id":17,"path":".github/workflows/ci.yml","state":"active"}]}`,
			protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "custom CI among several workflows", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			workflows: customWorkflows, protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "explicit custom CI path", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			workflows: strings.Replace(customWorkflows, `"CI"`, `"Build and Test"`, 1), customPath: ".github/workflows/build.yml", protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "passing sibling push check has separate suite linkage", runs: `{"total_count":2,"check_runs":[` + pushCheck + "," + lintPushCheck + `]}`,
			workflowRuns: pushCIRuns, lintRuns: strings.Replace(pushCIRuns, `"check_suite_id":42`, `"check_suite_id":43`, 1), workflows: customWorkflows, protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "unrelated cancelled workflow cannot block required push check", runs: pushCheckRuns, workflowRuns: pushCIRuns, lintRuns: strings.Replace(mixedCIRuns, "other-branch", "task", 1), workflows: customWorkflows, want: true, exactReads: 2},
		{name: "successful lint does not identify custom CI", runs: passingRuns, lintRuns: ciRuns,
			workflows: strings.Replace(customWorkflows, `"CI"`, `"Build"`, 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "successful lint cannot substitute for named CI", runs: passingRuns, lintRuns: ciRuns, workflows: customWorkflows,
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "cancelled run on another branch does not block linked CI", runs: passingRuns, workflowRuns: mixedCIRuns,
			protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "cancelled run on the PR branch blocks CI alongside a success", runs: passingRuns,
			workflowRuns: strings.Replace(mixedCIRuns, "other-branch", "task", 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "same-repository push CI supplies missing PR linkage", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			protection404: "false", rules: "[]", want: true, exactReads: 2},
		{name: "same-repository push CI supplies missing linkage for required checks", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			want: true, exactReads: 2},
		{name: "push linkage does not override required app", runs: strings.Replace(pushCheckRuns, "15368", "777", 1),
			workflowRuns: pushCIRuns, exactReads: 2},
		{name: "wrong-branch push cannot satisfy a required check", runs: pushCheckRuns,
			workflowRuns: strings.Replace(pushCIRuns, `"task"`, `"another-branch"`, 1), exactReads: 2},
		{name: "PR head moves after configured CI passes", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			protection404: "false", rules: "[]", finalHead: "newer", exactReads: 2},
		{name: "push CI from another branch cannot supply PR linkage", runs: pushCheckRuns,
			workflowRuns: strings.Replace(pushCIRuns, `"task"`, `"another-branch"`, 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "paginated rollup cannot qualify wrong-branch CI", runs: pushCheckRuns,
			paginated:    `[{"id":"CR_green","name":"CI","conclusion":"SUCCESS"}]`,
			workflowRuns: strings.Replace(pushCIRuns, `"task"`, `"another-branch"`, 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "same-repository push cannot supply linkage for a fork", runs: pushCheckRuns, workflowRuns: pushCIRuns,
			fork: true, protection404: "false", rules: "[]", exactReads: 2},
		{name: "paginated rollup showing only lint does not bypass configured CI",
			paginated: `[{"id":"CR_lint","name":"lint","conclusion":"SUCCESS"}]`,
			runs:      `{"total_count":1,"check_runs":[` + lintRun + `]}`, configuredWorkflows: "1",
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "unrelated app succeeds before configured CI registers", runs: strings.Replace(passingRuns, "15368", "777", 1), configuredWorkflows: "1",
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "same app and check name from a different workflow suite", runs: passingRuns,
			workflowRuns: strings.Replace(ciRuns, `"check_suite_id":42`, `"check_suite_id":43`, 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "configured workflow ran on an older head", runs: passingRuns, workflowRuns: strings.Replace(ciRuns, "current", "older", 1),
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "configured workflow still running after its job passed", runs: passingRuns,
			workflowRuns: strings.Replace(ciRuns, "completed", "in_progress", 1), protection404: "false", rules: "[]", exactReads: 2},
		{name: "configured workflow failed after its job passed", runs: passingRuns, workflowRuns: strings.Replace(ciRuns, "success", "failure", 1),
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "configured CI has not registered", runs: `{"total_count":0,"check_runs":[]}`, configuredWorkflows: "1",
			protection404: "false", rules: "[]", exactReads: 2},
		{name: "partial rollup omits a required sibling", flat: overview, mergeState: "BLOCKED",
			paginated: required,
			runs:      `{"total_count":2,"check_runs":[` + green + "," + lintRun + `]}`,
			rules:     strings.Replace(rule, `"CI"`, `"lint"`, 1), exactReads: 2, want: true},
		{name: "pending run", runs: `{"total_count":1,"check_runs":[` + strings.Replace(green, `"completed"`, `"in_progress"`, 1) + `]}`, exactReads: 2},
		{name: "missing required context", runs: `{"total_count":1,"check_runs":[` + green + `]}`, rules: strings.Replace(rule, `"CI"`, `"lint"`, 1), exactReads: 2},
		{name: "same context from different app", runs: `{"total_count":1,"check_runs":[` + strings.Replace(green, "15368", "777", 1) + `]}`, exactReads: 2},
		{name: "failed sibling", runs: failedSibling, exactReads: 2},
		{name: "blocked rollups both omit failed optional sibling", flat: overview, mergeState: "BLOCKED",
			paginated: required, runs: failedSibling, exactReads: 2},
		{name: "unstable rollups both omit failed optional sibling", flat: overview, mergeState: "UNSTABLE",
			paginated: required, runs: failedSibling, exactReads: 2},
		{name: "blocked rollup with complete passing inventory", flat: overview, mergeState: "BLOCKED",
			paginated: required, runs: `{"total_count":1,"check_runs":[` + green + `]}`, exactReads: 2, want: true},
		{name: "blocked rollup agrees with current commit status", flat: overview, mergeState: "BLOCKED",
			paginated: withStatus, runs: passingRuns, commitStatus: "success", exactReads: 2, want: true},
		{name: "blocked rollup has stale green status over current failure", flat: overview, mergeState: "BLOCKED",
			paginated: withStatus, runs: passingRuns, commitStatus: "failure", exactReads: 2},
		{name: "paginated rollup alone has stale green status over current pending",
			paginated: withStatus, runs: passingRuns, commitStatus: "pending", exactReads: 2},
		{name: "blocked rollup has stale green status over current pending", flat: overview, mergeState: "BLOCKED",
			paginated: withStatus, runs: passingRuns, commitStatus: "pending", exactReads: 2},
		{name: "unstable rollup with complete passing inventory", flat: overview, mergeState: "UNSTABLE",
			paginated: required, runs: `{"total_count":1,"check_runs":[` + green + `]}`, exactReads: 2, want: true},
		{name: "unstable rollup agrees with current commit status", flat: overview, mergeState: "UNSTABLE",
			paginated: withStatus, runs: passingRuns, commitStatus: "success", exactReads: 2, want: true},
		{name: "name-only required policy cannot promote a known optional check", flat: overview, mergeState: "BLOCKED",
			paginated: strings.Replace(required, `"isRequired":true`, `"isRequired":false`, 1),
			contexts:  `{"contexts":["CI"]}`, rules: "[]", runs: `{"total_count":1,"check_runs":[` + green + `]}`},
		{name: "incomplete pagination", runs: `{"total_count":101,"check_runs":[` + green + `]}`, exactReads: 2},
		{name: "ambiguous duplicate context", runs: `{"total_count":2,"check_runs":[` + green + "," + strings.NewReplacer(`"id":1,`, `"id":2,`, "CR_green", "CR_second").Replace(green) + `]}`, exactReads: 2},
		{name: "unlinked run", runs: strings.Replace(passingRuns, "/pulls/42", "/pulls/43", 1), exactReads: 2},
		{name: "wrong-head run", runs: strings.Replace(passingRuns, `"head_sha":"current"`, `"head_sha":"older"`, 1), exactReads: 2},
		{name: "moved head", runs: `{"total_count":1,"check_runs":[` + green + `]}`, finalHead: "newer", exactReads: 2},
		{name: "generic protection 404 on unprotected branch without CI", protection404: "false",
			rules: "[]", runs: `{"total_count":0,"check_runs":[]}`, want: true, exactReads: 2},
		{name: "generic protection 404 with protected branch", protection404: "true",
			rules: "[]", runs: `{"total_count":0,"check_runs":[]}`},
		{name: "protected branch has no CI requirements", protection404: "true", fullProtection: "false",
			rules: "[]", runs: `{"total_count":0,"check_runs":[]}`, want: true, exactReads: 2},
		{name: "protected branch exposes required checks after generic 404", protection404: "true", fullProtection: "true",
			rules: "[]", runs: `{"total_count":0,"check_runs":[]}`},
		{name: "unprotected branch still gates failed runs", protection404: "false",
			rules: "[]", runs: `{"total_count":1,"check_runs":[` + strings.Replace(green, "success", "failure", 1) + `]}`, exactReads: 2},
		{name: "low quota", lowQuota: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now()
			reset := now.Add(time.Hour).Truncate(time.Second)
			var calls, exactReads, graphReads, merges int
			gh := GitHub{Runner: fakeRunner(func(_ context.Context, cmd execx.Command) (execx.Result, error) {
				calls++
				reply := func(body string) (execx.Result, error) { return execx.Result{Stdout: body}, nil }
				args := strings.Join(cmd.Args, " ")
				switch {
				case strings.Contains(args, "statusCheckRollup,mergeStateStatus"):
					flat := tc.flat
					if flat == "" {
						flat = "[]"
					}
					mergeState := tc.mergeState
					if mergeState == "" {
						mergeState = "CLEAN"
					}
					return reply(`{` + state + `,"statusCheckRollup":` + flat + fmt.Sprintf(`,"isCrossRepository":%t,"mergeStateStatus":%q}`, tc.fork, mergeState))
				case strings.Contains(args, "closingIssuesReferences"):
					if tc.lowQuota {
						return execx.Result{Stdout: "0", Stderr: fmt.Sprintf(
							"* Request to https://api.github.com/repos/acme/repo/fixture\n< HTTP/2.0 200 OK\n< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: 24\n< X-RateLimit-Reset: %d\n\n* Request took 1ms\n", reset.Unix())}, nil
					}
					return reply("0")
				case strings.Contains(args, "isRequired(pullRequestId: $id)"):
					graphReads++
					checks := tc.paginated
					if checks == "" {
						checks = "[]"
					}
					return reply(`{"data":{"node":{` + state + `,"commits":{"nodes":[{"commit":{"oid":"current","statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":` + checks + `}}}}]}}}}`)
				case strings.Contains(args, "/protection/required_status_checks"):
					if tc.protection404 != "" {
						return execx.Result{}, errors.New("gh: Not Found (HTTP 404)")
					}
					if tc.contexts != "" {
						return reply(tc.contexts)
					}
					return reply(`{"contexts":[]}`)
				case strings.Contains(args, "/branches/main --jq .protected"):
					return reply(tc.protection404)
				case strings.Contains(args, "/branches/main/protection --jq"):
					if tc.fullProtection == "" {
						return execx.Result{}, errors.New("gh: Not Found (HTTP 404)")
					}
					return reply(tc.fullProtection)
				case args == "api repos/acme/repo/actions/workflows?per_page=1 --jq .total_count":
					if tc.configuredWorkflows != "" {
						return reply(tc.configuredWorkflows)
					}
					return reply("0")
				case args == "api repos/acme/repo/actions/workflows?per_page=100":
					if tc.workflows != "" {
						return reply(tc.workflows)
					}
					if tc.configuredWorkflows == "1" || tc.workflowRuns != "" {
						return reply(`{"total_count":1,"workflows":[{"id":17,"name":"CI","path":".github/workflows/build.yml","state":"active"}]}`)
					}
					return reply(`{"total_count":0,"workflows":[]}`)
				case strings.Contains(args, "/actions/variables/HARNESS_CI_WORKFLOW_PATH"):
					return reply(tc.customPath)
				case strings.Contains(args, "/actions/runs?check_suite_id=43"):
					return reply(tc.lintRuns)
				case strings.Contains(args, "/actions/runs?check_suite_id=42") || args == "api repos/acme/repo/actions/workflows/17/runs?head_sha=current&per_page=100":
					if tc.workflowRuns == "" {
						return reply(`{"total_count":0,"workflow_runs":[]}`)
					}
					return reply(tc.workflowRuns)
				case args == "api repos/acme/repo/actions/workflows/16/runs?head_sha=current&per_page=100":
					if tc.lintRuns != "" {
						return reply(tc.lintRuns)
					}
					return reply(`{"total_count":0,"workflow_runs":[]}`)
				case strings.Contains(args, "/rules/branches/main?"):
					if tc.rules != "" {
						return reply(tc.rules)
					}
					return reply(rule)
				case strings.Contains(args, "/commits/current/check-runs?per_page=100&page=1"):
					exactReads++
					return reply(tc.runs)
				case strings.Contains(args, "/commits/current/status?per_page=100&page=1"):
					return reply(fmt.Sprintf(`{"sha":"current","total_count":1,"statuses":[{"context":"lint","state":%q}]}`, tc.commitStatus))
				case strings.Contains(args, "/commits/current/status?per_page=1"):
					return reply(`{"sha":"current","total_count":0,"statuses":[]}`)
				case strings.Contains(args, "--json state,headRefOid,baseRefName,headRefName"):
					got := state
					if tc.finalHead != "" {
						got = strings.Replace(got, "current", tc.finalHead, 1)
					}
					return reply("{" + got + "}")
				case strings.Contains(args, "/reviews?"):
					return reply("[]")
				case strings.Contains(args, "reviewThreads(first:100"):
					return reply(`{"data":{"repository":{"pullRequest":{"state":"OPEN","headRefOid":"current","isMergeQueueEnabled":false,"reviewThreads":{"nodes":[],"pageInfo":{"hasNextPage":false}}}}}}`)
				case strings.HasPrefix(args, "pr merge "):
					if !strings.Contains(args, "--match-head-commit current") {
						t.Fatalf("merge command lacks expected head: %v", cmd.Args)
					}
					merges++
					return reply("")
				case strings.HasPrefix(args, "pr view ") && strings.HasSuffix(args, "--json state"):
					return reply(`{"state":"MERGED"}`)
				default:
					t.Fatalf("unexpected GitHub command: %s", args)
					return execx.Result{}, nil
				}
			})}
			if tc.lowQuota {
				gh.Cooldown = &githubutil.Cooldown{Logf: t.Logf, Now: func() time.Time { return now }}
			}
			item, inspectErr := gh.Inspect(t.Context(), repo, prURL)
			if tc.lowQuota {
				var rate *githubutil.RateLimitError
				if !errors.As(inspectErr, &rate) || !rate.RetryAt.Equal(reset) || calls != 2 {
					t.Fatalf("low-quota inspection: calls=%d err=%v", calls, inspectErr)
				}
				return
			}
			mergeErr := gh.Merge(t.Context(), Run{Item: Item{Repository: repo}, PRURL: prURL, MergeHead: "current", Workflow: Definition{Merge: Merge{Method: "squash"}}})
			if tc.finalHead != "" {
				if !errors.Is(inspectErr, githubutil.ErrReviewHeadChanged) || !errors.Is(mergeErr, githubutil.ErrReviewHeadChanged) {
					t.Fatalf("moved head: inspection=%v merge=%v", inspectErr, mergeErr)
				}
			} else if inspectErr != nil || item.ChecksPassed != tc.want || (mergeErr == nil) != tc.want {
				t.Fatalf("checks passed=%v, inspection=%v, merge=%v; want eligible=%v", item.ChecksPassed, inspectErr, mergeErr, tc.want)
			}
			wantMerges, wantGraph := 0, 2
			if tc.want {
				wantMerges = 1
			}
			if tc.flat != "" && tc.mergeState == "" {
				wantGraph = 0
			}
			if merges != wantMerges || exactReads != tc.exactReads || graphReads != wantGraph {
				t.Fatalf("writes=%d/%d, exact checks=%d/%d, paginated checks=%d/%d", merges, wantMerges, exactReads, tc.exactReads, graphReads, wantGraph)
			}
		})
	}
}
