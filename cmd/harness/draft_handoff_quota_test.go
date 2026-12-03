package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/web"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

var draftHandoffQuota = flag.String("draft-handoff-quota", "", "exercise CLI persistence and idle recovery for the app quota fixture")

func TestDraftHandoffQuotaRecovery(t *testing.T) {
	if *draftHandoffQuota == "" {
		t.Skip("driven by TestClaimedIssueDraftHandoff")
	}
	var input struct {
		Claim                   localruntime.IssueClaimRecord
		PRURL, Error, Workflows string
		ExitCode                int
		Scope                   githubutil.WatchedChecks
		Now, RetryAt            time.Time
	}
	body, err := os.ReadFile(*draftHandoffQuota)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &input); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(input.Now))
		store := &localruntime.IssueClaimStore{Root: filepath.Join(t.TempDir(), "claims")}
		original := input.Claim
		original.InstanceID, err = store.Identity()
		if err != nil {
			t.Fatal(err)
		}
		if err := store.Save(original); err != nil {
			t.Fatal(err)
		}
		policy := localruntime.IssueRecoveryConfig{}.Defaults()
		worker, _, err := prepareIssueExecution(store, original.Run, policy)
		if err != nil || worker == nil {
			t.Fatalf("prepare active worker: %v", err)
		}
		rate := &githubutil.RateLimitError{RetryAt: input.RetryAt}
		prefix, ok := strings.CutSuffix(input.Error, rate.Error())
		if !ok {
			t.Fatalf("worker error lost quota detail: %q", input.Error)
		}
		result := app.Result{PRURL: input.PRURL, ExitCode: input.ExitCode,
			Err: &app.WatchedChecksWait{Scope: input.Scope, Cause: fmt.Errorf("%s%w", prefix, rate)}}
		outcome := classifyLocalTaskResult(t.Context(), worker, original.RequestID, result, t.Logf)
		if err := worker.finish(t.Context(), outcome.State, outcome.Result, nil); err != nil {
			t.Fatal(err)
		}

		server := web.NewServer("", web.NewBroker())
		server.IssueClaims = &localruntime.IssueClaimStore{Root: store.Root}
		server.IssueRecovery = &policy
		server.Workflows = &workflow.Engine{Store: &workflow.Store{Path: input.Workflows},
			Enabled: func() bool { return true }, Allowed: func(string) bool { return true }}
		waiting, err := server.IssueClaims.Load(original.ID)
		if err != nil {
			t.Fatal(err)
		}
		if failure := waiting.LastRecoveryFailure; waiting.State != localruntime.IssueChecksPending ||
			waiting.PRURL != input.PRURL || !reflect.DeepEqual(waiting.WatchedChecks, &input.Scope) ||
			!waiting.NextAttemptAt.Equal(input.RetryAt) || waiting.UnlockPending || !waiting.LabelAdded ||
			failure == nil || failure.Error != input.Error || failure.Disposition != "waiting_for_quota" ||
			!failure.At.Equal(input.Now) || !failure.RetryAt.Equal(input.RetryAt) {
			t.Fatalf("worker exit did not persist the watched draft: %+v", waiting)
		}
		issue := original.Run.GitHubIssue
		tag, err := json.Marshal(map[string]any{"claim": issue.Claim, "instanceId": original.InstanceID})
		if err != nil {
			t.Fatal(err)
		}
		head, branch := input.Scope.Head, issue.Claim.Branch
		rollups := 0
		server.GitHubIssueRunner = quotaHandoffRunner(func(cmd execx.Command) (string, error) {
			args := strings.Replace(strings.Join(cmd.Args, " "), "api --include ", "api ", 1)
			switch {
			case args == "api repos/acme/repo/pulls/42":
				return fmt.Sprintf(`{"number":42,"state":"open","base":{"ref":"main"},"head":{"sha":%q}}`, head), nil
			case args == "api repos/acme/repo/git/matching-refs/tags/agent00-issue-17-claim-":
				return `[{"ref":"refs/tags/agent00-issue-17-claim-1","object":{"sha":"claim-tag","type":"tag"}}]`, nil
			case args == "api repos/acme/repo/git/tags/claim-tag":
				return fmt.Sprintf(`{"message":%q}`, tag), nil
			case strings.HasPrefix(args, "issue view 17 "):
				return `{"number":17,"state":"OPEN"}`, nil
			case strings.HasPrefix(args, "pr view 42 ") && strings.HasSuffix(args, " --repo acme/repo"):
				return fmt.Sprintf(`{"id":"PR_id","state":"OPEN","headRefOid":%q,"baseRefName":"main","headRefName":%q,"mergeable":"MERGEABLE"}`, head, branch), nil
			case strings.HasPrefix(args, "api graphql -f id=PR_id "):
				rollups++
				return fmt.Sprintf(`{"data":{"node":{"state":"OPEN","headRefOid":%q,"baseRefName":"main","headRefName":%q,"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{"pageInfo":{"hasNextPage":false},"nodes":[{"name":"CI","conclusion":"SUCCESS","isRequired":true}]}}}}]}}}}`, head, branch, head), nil
			case strings.HasPrefix(args, "run list "), strings.Contains(args, "/rules/branches/"):
				return "[]", nil
			case args == "api repos/acme/repo/branches/main/protection/required_status_checks":
				return `{"contexts":["CI"]}`, nil
			}
			return "", fmt.Errorf("unexpected GitHub command: %s", args)
		})
		var resumed *issueExecution
		server.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
			var run config.Config
			if err := json.Unmarshal(body, &run); err != nil {
				return "", err
			}
			if resumed != nil || !reflect.DeepEqual(run, original.Run) || rollups != 1 {
				return "", fmt.Errorf("recovery submitted a duplicate or changed run, or skipped check observation")
			}
			var err error
			resumed, _, err = prepareIssueExecution(server.IssueClaims, run, policy)
			return original.RequestID, err
		}
		time.Sleep(time.Until(input.RetryAt) - time.Nanosecond)
		if err := server.ReconcileIssueWork(t.Context()); err != nil || rollups != 0 || resumed != nil {
			t.Fatalf("recovery proceeded before quota reset: rollups=%d, err=%v", rollups, err)
		}
		time.Sleep(time.Nanosecond)
		if err := server.ReconcileIssueWork(t.Context()); err != nil || resumed == nil {
			t.Fatalf("idle recovery did not dispatch the retained worker: %v", err)
		}
		defer resumed.lock.Close()
		record := resumed.record
		if record.ID != original.ID || record.RequestID != original.RequestID || record.PRURL != input.PRURL ||
			record.WorkspaceDir != original.WorkspaceDir || record.PRVerification != original.PRVerification ||
			record.AgentAttempts != waiting.AgentAttempts || record.Failures != waiting.Failures ||
			!reflect.DeepEqual(record.WatchedChecks, &input.Scope) {
			t.Fatalf("continuation lost the retained task: %+v", record)
		}
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(*draftHandoffQuota, body, 0600); err != nil {
			t.Fatal(err)
		}
	})
}

type quotaHandoffRunner func(execx.Command) (string, error)

func (f quotaHandoffRunner) Run(_ context.Context, cmd execx.Command) (execx.Result, error) {
	body, err := f(cmd)
	return execx.Result{Stdout: body}, err
}
