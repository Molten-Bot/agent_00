package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Molten-Bot/agent_00/internal/app"
	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/execx"
	"github.com/Molten-Bot/agent_00/internal/failurefollowup"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/tasktiming"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

type recoveryGitHub struct {
	*automationGitHub
	prs             string
	pendingPR       string
	deleteError     bool
	deletes         int
	loseTagResponse bool
	closingPRURL    string
}

func (f *recoveryGitHub) Run(ctx context.Context, cmd execx.Command) (execx.Result, error) {
	args := strings.Join(cmd.Args, " ")
	if strings.Contains(args, "/pulls?") {
		return execx.Result{Stdout: f.prs}, nil
	}
	if _, number, ok := strings.Cut(args, "/pulls/"); ok {
		if f.pendingPR != "" && number == "42" {
			return execx.Result{Stdout: f.pendingPR}, nil
		}
		var prs []json.RawMessage
		if err := json.Unmarshal([]byte(f.prs), &prs); err != nil {
			return execx.Result{}, err
		}
		for _, raw := range prs {
			var pr struct{ Number int }
			if json.Unmarshal(raw, &pr) == nil && fmt.Sprint(pr.Number) == number {
				return execx.Result{Stdout: string(raw)}, nil
			}
		}
		return execx.Result{Stdout: "{}"}, nil
	}
	if strings.Contains(args, "--method DELETE") {
		f.deletes++
		if f.deleteError {
			return execx.Result{}, errors.New("temporary label removal failure")
		}
		labels := []GitHubIssueLabel{}
		for _, label := range f.issue.Labels {
			if label.Name != localruntime.DefaultGitHubIssueExclusionLabel {
				labels = append(labels, label)
			}
		}
		f.issue.Labels = labels
		return execx.Result{Stdout: `[]`}, nil
	}
	if strings.Contains(args, "/git/ref/heads/") && len(f.submissions) == 0 {
		return execx.Result{Stdout: `{"object":{"sha":"base"}}`}, nil
	}
	res, err := f.automationGitHub.Run(ctx, cmd)
	if f.closingPRURL != "" {
		closing := fmt.Sprintf(`"closedByPullRequestsReferences":{"totalCount":1,"nodes":[{"url":%q,"state":"OPEN","merged":false}]}`, f.closingPRURL)
		res.Stdout = strings.Replace(res.Stdout, `"closedByPullRequestsReferences":{"totalCount":0}`, closing, 1)
	}
	if err == nil && f.loseTagResponse && strings.Contains(args, "--method POST") && strings.Contains(args, "/git/refs") {
		return execx.Result{}, errors.New("lost tag response")
	}
	return res, err
}
func recoveryServer(t *testing.T) (Server, *recoveryGitHub) {
	t.Helper()
	f := &recoveryGitHub{automationGitHub: newAutomationGitHub(), prs: `[]`}
	s := automationServer(t, f.automationGitHub)
	s.GitHubIssueRunner = f
	s.IssueRecovery = &localruntime.IssueRecoveryConfig{}
	store := &workflow.Store{Path: filepath.Join(t.TempDir(), "workflows.json")}
	w := workflow.Definition{ID: "issues", Name: "Issues", Repository: "acme/repo", Enabled: true, Trigger: workflow.Trigger{Event: "issue.opened"}, Filters: workflow.Filters{Mode: "all"}, Task: workflow.Task{Kind: "implement", Instructions: "Implement issue", IssueLinkMode: "reference"}, Merge: workflow.Merge{Method: "squash"}}
	if err := store.Initialize(workflow.Document{Version: workflow.Version, Workflows: []workflow.Definition{w}}); err != nil {
		t.Fatal(err)
	}
	s.Workflows = &workflow.Engine{Store: store, StatePath: filepath.Join(t.TempDir(), "state.json"), Enabled: func() bool { return true }, Allowed: func(string) bool { return true }}
	return s, f
}
func latestRecoveryRecord(t *testing.T, s Server) localruntime.IssueClaimRecord {
	t.Helper()
	records, err := s.IssueClaims.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(records) == 0 {
		t.Fatal("no durable records")
	}
	latest := records[0]
	for _, record := range records {
		if record.Run.GitHubIssue.Claim.Attempt > latest.Run.GitHubIssue.Claim.Attempt {
			latest = record
		}
	}
	return latest
}
func completeRecoveryRecord(t *testing.T, s Server, outcome string, attempts int) localruntime.IssueClaimRecord {
	t.Helper()
	record := latestRecoveryRecord(t, s)
	record.Outcome = outcome
	record.State = "verifying"
	record.AgentAttempts = attempts
	record.StoppedAt = time.Now()
	record.UnlockPending = true
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	return record
}

const recoveryPRTitle = "Manually opened PR"

func recoveryPR(state, merged, head, base string) string {
	return `[{"number":42,"title":"` + recoveryPRTitle + `","state":"` + state + `","merged_at":` + merged + `,"head":{"ref":"` + head + `","sha":"existing-commits","repo":{"full_name":"acme/repo"}},"base":{"ref":"` + base + `","repo":{"full_name":"acme/repo"}}}]`
}

func TestIssueRecoveryWithEmptyClaimStoreLeavesGitHubIdle(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	s.Workflows = nil
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if f.calls != 0 || len(f.submissions) != 0 {
		t.Fatalf("empty claim store triggered %d GitHub calls and %d submissions", f.calls, len(f.submissions))
	}
}

func TestIssueRecoveryPreservesRetryBudgetDuringPacing(t *testing.T) {
	for _, lowQuota := range []bool{false, true} {
		t.Run(fmt.Sprintf("low quota=%t", lowQuota), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, f := recoveryServer(t)
				f.labels = nil
				doc, err := s.Workflows.Store.Load()
				if err != nil {
					t.Fatal(err)
				}
				w := doc.Workflows[0]
				run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, GitHubIssue{Number: 17}, "reference")
				run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: "issue-17", PolicyHash: w.ExecutionPolicyHash()}
				claim := &config.GitHubIssueClaim{ID: newIssueClaimID(), Branch: "agent00-issue-17", BaseBranch: "main",
					ExclusionLabel: localruntime.DefaultGitHubIssueExclusionLabel, Attempt: 1}
				run.GitHubIssue.Claim = claim
				record := localruntime.IssueClaimRecord{Version: 2, ID: claim.ID, InstanceID: s.instanceID(), Phase: "observed", State: "observed", Run: run}
				if err := s.IssueClaims.Save(record); err != nil {
					t.Fatal(err)
				}

				reset := time.Now().Add(2 * time.Minute)
				var writes []time.Time
				s.GitHubCooldown = &githubutil.Cooldown{Logf: t.Logf}
				s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if !githubutil.IsReadCommand(cmd) {
						writes = append(writes, time.Now())
					}
					res, err := f.Run(ctx, cmd)
					resource, path := "core", "fixture"
					if cmd.Args[1] == "graphql" {
						resource, path = "graphql", "graphql"
					}
					res.Stderr = fmt.Sprintf("* Request to https://api.github.com/%s\n< HTTP/2.0 200 OK\n", path)
					if lowQuota && resource == "core" && time.Now().Before(reset) {
						res.Stderr += fmt.Sprintf("< X-RateLimit-Resource: core\n< X-RateLimit-Limit: 5000\n< X-RateLimit-Remaining: 1\n< X-RateLimit-Reset: %d\n", reset.Unix())
					}
					res.Stderr += "* Request took 1ms\n"
					return res, err
				})
				err = s.ReconcileIssueWork(t.Context())
				if lowQuota {
					var pacing *githubutil.ReadPacingError
					got := latestRecoveryRecord(t, s)
					if !errors.As(err, &pacing) || !got.NextAttemptAt.Equal(reset) || got.Failures != 0 {
						t.Fatalf("local pacing should defer without a failure: retry=%v, failures=%d, err=%v", got.NextAttemptAt, got.Failures, err)
					}
					time.Sleep(time.Until(reset))
					err = s.ReconcileIssueWork(t.Context())
				}
				got := latestRecoveryRecord(t, s)
				if err != nil || got.ID != record.ID || got.Failures != 0 || len(f.submissions) != 1 || len(writes) != 5 {
					t.Fatalf("paced recovery should submit the same claim once: writes=%v, submissions=%d, same claim=%t, failures=%d, err=%v",
						writes, len(f.submissions), got.ID == record.ID, got.Failures, err)
				}
				if elapsed := writes[4].Sub(writes[0]); elapsed < 32*time.Second {
					t.Fatalf("five writes completed after %s, want at least 32s", elapsed)
				}
			})
		})
	}
}

func TestIssueRecoveryBacksOffUnconfirmedMutationWhenReadIsPaced(t *testing.T) {
	for _, mutation := range []string{"--method POST repos/acme/repo/git/refs", "createLinkedBranch"} {
		t.Run(mutation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, f := recoveryServer(t)
				s.GitHubCooldown = &githubutil.Cooldown{Logf: t.Logf}
				run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, config.GitHubIssueLinkReference)
				claim := &config.GitHubIssueClaim{
					ID: newIssueClaimID(), Branch: "agent00-issue-17", BaseBranch: "main",
					ExclusionLabel: localruntime.DefaultGitHubIssueExclusionLabel, Attempt: 1,
				}
				run.GitHubIssue.Claim = claim
				record := localruntime.IssueClaimRecord{
					Version: 2, ID: claim.ID, InstanceID: s.instanceID(), Phase: "reserving", State: "reserving",
					Run: run, IssueNodeID: "I_17", ReservationSHA: "base",
				}
				if err := s.IssueClaims.Save(record); err != nil {
					t.Fatal(err)
				}
				release := make(chan struct{})
				defer close(release)
				writes := 0
				s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if !strings.Contains(strings.Join(cmd.Args, " "), mutation) {
						return f.Run(ctx, cmd)
					}
					writes++
					go func() {
						holder := githubIssueRunnerFunc(func(context.Context, execx.Command) (execx.Result, error) {
							<-release
							return execx.Result{}, nil
						})
						read := execx.Command{Name: "gh", Args: []string{"api", "repos/acme/other"}}
						_, _ = s.GitHubCooldown.Run(t.Context(), holder, read, false)
					}()
					// Queue the competing request while the mutation holds the permit.
					synctest.Wait()
					<-ctx.Done()
					return execx.Result{}, ctx.Err()
				})

				ctx := githubutil.WithCaller(t.Context(), "issue_recovery")
				_, err := s.resumeIssueAdmission(ctx, record, s.SubmitLocalPrompt)
				got := latestRecoveryRecord(t, s)
				wantRetry := got.LastRecoveryAt.Add(s.IssueRecovery.Defaults().RetryDelay(record.ID, 1))
				if !errors.Is(err, context.DeadlineExceeded) || writes != 1 || len(f.submissions) != 0 ||
					got.ID != record.ID || got.Failures != 1 || !got.NextAttemptAt.Equal(wantRetry) ||
					got.LastRecoveryFailure == nil || got.LastRecoveryFailure.Disposition != "retry_scheduled" ||
					!strings.Contains(got.Error, "Local GitHub read pacing: context deadline exceeded before command start") {
					t.Fatalf("unconfirmed mutation: writes=%d, failures=%d, retry=%v (want %v), recovery=%+v, err=%v",
						writes, got.Failures, got.NextAttemptAt, wantRetry, got.LastRecoveryFailure, err)
				}
			})
		})
	}
}

func TestIssueRecoveryDefersWithoutChangingEvidenceDuringMemoryPressure(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.WorkspaceDir = t.TempDir()
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	evidence := filepath.Join(record.WorkspaceDir, "validation.log")
	if err := os.WriteFile(evidence, []byte("saved evidence"), 0o600); err != nil {
		t.Fatal(err)
	}
	receipt := filepath.Join(s.IssueClaims.Root, record.ID+".json")
	before, err := os.ReadFile(receipt)
	if err != nil {
		t.Fatal(err)
	}
	calls := f.calls
	paused := true
	s.MemoryPressure = func() bool { return paused }
	for range 3 {
		if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, errIssueRecoveryDeferred) {
			t.Fatal(err)
		}
	}
	after, err := os.ReadFile(receipt)
	if err != nil || string(after) != string(before) || f.calls != calls || f.deletes != 0 || len(f.submissions) != 1 {
		t.Fatalf("paused reconciliation changed claim or contacted GitHub: read err=%v, calls=%d, deletes=%d, submissions=%d",
			err, f.calls-calls, f.deletes, len(f.submissions))
	}
	paused = false
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if got.UnlockPending || got.AgentAttempts != 1 || f.deletes != 1 {
		t.Fatalf("recovery did not resume from saved claim: pending=%t, attempts=%d, deletes=%d", got.UnlockPending, got.AgentAttempts, f.deletes)
	}
	if data, err := os.ReadFile(evidence); err != nil || string(data) != "saved evidence" {
		t.Fatalf("workspace evidence changed: %q, %v", data, err)
	}
}

func TestExplicitIssueRecoveryUsesPersistentOwner(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"start", "recover"} {
		t.Run(action, func(t *testing.T) {
			s, f := recoveryServer(t)
			doc, err := s.Workflows.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			w := &doc.Workflows[0]
			w.Merge.Enabled = true
			w.ReviewCycles = 2
			if doc, err = s.Workflows.Store.Save(doc); err != nil {
				t.Fatal(err)
			}
			reconcileOrAdmitTestIssue(context.Background(), s)
			previous := completeRecoveryRecord(t, s, "stopped", 3)
			previous.PriorRunFailures = 2
			previous.NextAttemptAt = time.Now().Add(time.Hour)
			if err := s.IssueClaims.Save(previous); err != nil {
				t.Fatal(err)
			}
			// Simulate a cached identity left behind by an earlier server configuration.
			s.issueAutomation.instanceID = strings.Repeat("f", 32)
			s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
				run, err := localruntime.ParseRunConfigJSON(body)
				if err != nil {
					return "", err
				}
				record, err := s.IssueClaims.Load(run.GitHubIssue.Claim.ID)
				if err != nil {
					return "", err
				}
				owner, err := s.IssueClaims.Identity()
				if err != nil {
					return "", err
				}
				if record.InstanceID != owner {
					return "", errors.New("issue ownership changed")
				}
				if err := s.ValidateIssueOwnership(ctx, run); err != nil {
					return "", err
				}
				return f.submit(ctx, body)
			}
			if action == "recover" {
				response := retryIssue(t, s, previous.ID, true)
				if response.Code != http.StatusAccepted {
					t.Fatalf("recovery=%d %s", response.Code, response.Body.String())
				}
			} else {
				body, err := json.Marshal(previous.Run)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := s.submitWithIssueClaim(context.Background(), body, s.SubmitLocalPrompt); err != nil {
					t.Fatalf("explicit start: %v", err)
				}
			}
			latest := latestRecoveryRecord(t, s)
			if len(f.submissions) != 2 || latest.ID == previous.ID || latest.Run.GitHubIssue.Claim.Attempt != previous.Run.GitHubIssue.Claim.Attempt+1 {
				t.Fatal("explicit recovery did not submit a fresh attempt")
			}
			if action == "recover" {
				engine := s.Workflows
				event := latest.Run.Workflow.EventID
				prior := previous.Run.Workflow
				runs, err := engine.Runs()
				if err != nil || len(runs) != 1 || event == prior.EventID || runs[0].ID != event ||
					runs[0].RetryOf != prior.EventID || runs[0].Workflow.ExecutionPolicyHash() != prior.PolicyHash {
					t.Fatalf("recovered task lost its workflow run: %+v, %v", runs, err)
				}
				if err := engine.Complete(prior.EventID, workflow.Outcome{Status: "failed"}); !errors.Is(err, workflow.ErrActivationNotFound) {
					t.Fatalf("stale completion reached retry: %v", err)
				}
				engine.Reconcile = func(id string) (string, error) {
					for i, submission := range f.submissions {
						if submission.Workflow.EventID == id {
							return fmt.Sprintf("request-%d", i+1), nil
						}
					}
					return "", nil
				}
				engine.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) { return nil, nil }
				engine.Status = func(id string) workflow.Outcome {
					if id != latest.RequestID {
						t.Fatalf("journal queried old request %s", id)
					}
					return workflow.Outcome{Status: "running"}
				}
				if err := engine.Tick(t.Context()); err != nil {
					t.Fatal(err)
				}
				runs, err = engine.Runs()
				if err != nil || len(runs) != 1 || runs[0].RequestID != latest.RequestID || runs[0].Status != "running" {
					t.Fatalf("retry did not attach to the current task: %+v, %v", runs, err)
				}
				const prURL = "https://github.com/acme/repo/pull/42"
				if err := engine.Complete(event, workflow.Outcome{Status: "succeeded", PRURL: prURL, ReviewReceipt: recoveredWorkflowReview(*w, prURL)}); err != nil {
					t.Fatal(err)
				}
				engine.InspectPR = func(context.Context, string, string) (workflow.Item, error) {
					return workflow.Item{Open: true, ChecksPassed: true, HeadSHA: "reviewed-head"}, nil
				}
				merged := false
				engine.Merge = func(_ context.Context, r workflow.Run) error {
					merged = r.RequestID == latest.RequestID && r.ID == event && r.MergeHead == "reviewed-head" && r.Workflow.Merge.Method == "squash"
					return nil
				}
				if err := engine.Tick(t.Context()); err != nil || !merged {
					t.Fatalf("successful replacement did not reach merge controller: merged=%t, %v", merged, err)
				}
			}
			if latest.Run.GitHubIssue.Claim.Branch != previous.Run.GitHubIssue.Claim.Branch || latest.AgentAttempts != 0 || issueRunFailures(latest) != 0 || latest.Outcome != "" {
				t.Fatal("explicit recovery lost the branch or retained the previous retry limit")
			}
		})
	}
}

func TestIssueRecoveryRetryAfterDurableBranchReservationFailure(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"matching intent", "different owner", "previously reserved"} {
		t.Run(scenario, func(t *testing.T) {
			s, f := recoveryServer(t)
			f.fail = "query=mutation"
			reconcileOrAdmitTestIssue(context.Background(), s)
			record := latestRecoveryRecord(t, s)
			if !record.RemoteRecorded || record.BranchReserved || f.branch || len(f.submissions) != 0 {
				t.Fatalf("expected ownership without branch: %+v", record)
			}
			f.fail = ""
			switch scenario {
			case "different owner":
				record.InstanceID = "another-instance"
			case "previously reserved":
				record.BranchReserved = true
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			response := retryIssue(t, s, record.ID, true)
			if response.Code != http.StatusAccepted || !f.branch || len(f.submissions) != 1 {
				t.Fatalf("recovery: %d %s", response.Code, response.Body.String())
			}
			if claim := f.submissions[0].GitHubIssue.Claim; claim.Attempt != 2 || claim.ID == record.ID {
				t.Fatalf("expected new serialized attempt: %+v", claim)
			}
		})
	}
}

func TestIssueRecoveryBlocksStaleAdmissionUntilExplicitRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
		return "", errors.New("issue owner is unavailable or changed: %!w(<nil>)")
	}
	reconcileOrAdmitTestIssue(ctx, s)
	previous := latestRecoveryRecord(t, s)
	if previous.State != "retry_wait" || !previous.UnlockPending || previous.AgentAttempts != 0 {
		t.Fatalf("unexpected failed admission state: %s, unlock pending=%t, agent attempts=%d", previous.State, previous.UnlockPending, previous.AgentAttempts)
	}
	previous.Failures = 4
	previous.NextAttemptAt = time.Now().Add(time.Hour)
	if err := s.IssueClaims.Save(previous); err != nil {
		t.Fatal(err)
	}
	owner := strings.Repeat("f", 32)
	if err := os.WriteFile(filepath.Join(s.IssueClaims.Root, "instance"), []byte(`"`+owner+`"`), 0600); err != nil {
		t.Fatal(err)
	}
	s.SubmitLocalPrompt = f.submit
	commands := len(f.trace)
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked := latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != localruntime.ErrIssueOwnershipChanged.Error() || !blocked.NextAttemptAt.IsZero() || !blocked.UnlockPending {
		t.Fatalf("stale admission state=%s error=%q retry=%v unlock pending=%t", blocked.State, blocked.Error, blocked.NextAttemptAt, blocked.UnlockPending)
	}
	if len(f.trace) != commands || len(f.submissions) != 0 {
		t.Fatal("stale admission accessed GitHub or submitted a worker")
	}
	response := retryIssue(t, s, previous.ID, true)
	if response.Code != http.StatusAccepted {
		t.Fatalf("explicit recovery=%d %s", response.Code, response.Body.String())
	}
	recovered := latestRecoveryRecord(t, s)
	if recovered.InstanceID != owner || recovered.Run.GitHubIssue.Claim.Attempt != 2 || len(f.submissions) != 1 {
		t.Fatal("explicit recovery did not dispatch a new attempt with the current identity")
	}
	if recovered.Run.GitHubIssue.Claim.Branch != previous.Run.GitHubIssue.Claim.Branch || len(f.refs) != 2 {
		t.Fatal("explicit recovery did not preserve the reserved branch and prior ownership tag")
	}
}

func TestIssueRecoveryStopsRetryWhenDispatchRejectsOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
		return "", errors.New("temporary dispatch failure")
	}
	reconcileOrAdmitTestIssue(ctx, s)
	expireIssueRetry(t, s, latestRecoveryRecord(t, s).ID)
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
		return "", localruntime.ErrIssueOwnershipChanged
	}
	if err := s.ReconcileIssueWork(ctx); !errors.Is(err, localruntime.ErrIssueOwnershipChanged) {
		t.Fatalf("expected dispatch rejection, got %v", err)
	}
	record := latestRecoveryRecord(t, s)
	if record.State != "blocked" || !record.NextAttemptAt.IsZero() {
		t.Fatalf("rejected dispatch state=%s retry=%v error=%q", record.State, record.NextAttemptAt, record.Error)
	}
	s.SubmitLocalPrompt = f.submit
	if err := s.ReconcileIssueWork(ctx); err != nil || len(f.submissions) != 0 {
		t.Fatalf("rejected claim retried without confirmation: submissions=%d, error=%v", len(f.submissions), err)
	}
}

func TestIssueRecoveryFinalizesCompletedAttemptAfterOwnerRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	identityPath := filepath.Join(s.IssueClaims.Root, "instance")
	writeOwner := func(owner string) {
		t.Helper()
		if err := os.WriteFile(identityPath, []byte(`"`+owner+`"`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeOwner(strings.Repeat("f", 32))
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked := latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != localruntime.ErrIssueOwnershipChanged.Error() || !blocked.UnlockPending || f.deletes != 0 {
		t.Fatalf("completed attempt was not fenced while owner differed: state=%s error=%q unlock pending=%t deletes=%d", blocked.State, blocked.Error, blocked.UnlockPending, f.deletes)
	}

	writeOwner(record.InstanceID)
	f.deleteError = true
	if err := s.ReconcileIssueWork(ctx); err == nil || !strings.Contains(err.Error(), "temporary label removal failure") {
		t.Fatalf("expected label removal failure after owner restored, got %v", err)
	}
	blocked = latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != localruntime.ErrIssueOwnershipChanged.Error() || !blocked.NextAttemptAt.IsZero() || blocked.NextUnlockAt.IsZero() {
		t.Fatalf("label removal failure lost the dispatch block or cleanup deadline: state=%s error=%q dispatch=%v cleanup=%v", blocked.State, blocked.Error, blocked.NextAttemptAt, blocked.NextUnlockAt)
	}
	blocked.NextUnlockAt = time.Now().Add(-time.Second)
	if err := s.IssueClaims.Save(blocked); err != nil {
		t.Fatal(err)
	}
	f.deleteError = false
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked = latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.UnlockPending || blocked.LabelAdded || f.deletes != 2 || len(f.submissions) != 1 {
		t.Fatalf("cleanup without PR: state=%s unlock pending=%t label added=%t deletes=%d submissions=%d", blocked.State, blocked.UnlockPending, blocked.LabelAdded, f.deletes, len(f.submissions))
	}

	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	final := latestRecoveryRecord(t, s)
	if final.State != "fulfilled" || final.PRURL != "https://github.com/acme/repo/pull/42" || final.VerifiedAt.IsZero() || !final.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
		t.Fatalf("unexpected final state=%s PR=%q verified=%v retry=%v submissions=%d", final.State, final.PRURL, final.VerifiedAt, final.NextAttemptAt, len(f.submissions))
	}
}

func initRecoveryCheckout(t *testing.T, workspace, branch string) (func(...string) string, string) {
	t.Helper()
	dir := filepath.Join(workspace, "repo")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		res, err := (execx.OSRunner{}).Run(t.Context(), execx.Command{Dir: dir, Name: "git", Args: args})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(res.Stdout)
	}
	git("init", "-b", branch)
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--no-gpg-sign", "--allow-empty", "-m", "recovered work")
	return git, git("rev-parse", "HEAD")
}

func TestInterruptedIssueRecoveryBlocksUnpublishedWork(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "", 1)
	record.StoppedAt = time.Time{}
	record.WorkspaceDir = t.TempDir()
	branch := record.Run.GitHubIssue.Claim.Branch
	git, _ := initRecoveryCheckout(t, record.WorkspaceDir, branch)
	git("branch", "-m", "renamed")
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", branch, "main")
	if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, app.ErrIssueBranchRecovery) {
		t.Fatalf("reconcile unpublished work: %v", err)
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.Incident != localruntime.IssueIncidentBranchRecovery || got.PRURL != "" || len(f.submissions) != 1 {
		t.Fatalf("state=%s incident=%s pr=%q submissions=%d", got.State, got.Incident, got.PRURL, len(f.submissions))
	}
}

func TestIssueRecoveryFinalizesInterruptedAttemptAfterOwnerRestored(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	record.WorkspaceDir = t.TempDir()
	_, head := initRecoveryCheckout(t, record.WorkspaceDir, record.Run.GitHubIssue.Claim.Branch)
	record.StoppedAt = time.Time{}
	record.Outcome = ""
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(s.IssueClaims.Root, "instance")
	writeOwner := func(owner string) {
		t.Helper()
		if err := os.WriteFile(identityPath, []byte(`"`+owner+`"`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeOwner(strings.Repeat("f", 32))
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked := latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != localruntime.ErrIssueOwnershipChanged.Error() || !blocked.UnlockPending || f.deletes != 0 {
		t.Fatalf("completed attempt was not fenced while owner differed: state=%s error=%q unlock pending=%t deletes=%d", blocked.State, blocked.Error, blocked.UnlockPending, f.deletes)
	}

	writeOwner(record.InstanceID)
	f.deleteError = true
	if err := s.ReconcileIssueWork(ctx); err == nil || !strings.Contains(err.Error(), "temporary label removal failure") {
		t.Fatalf("expected label removal failure after owner restored, got %v", err)
	}
	blocked = latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != localruntime.ErrIssueOwnershipChanged.Error() || !blocked.NextAttemptAt.IsZero() || blocked.NextUnlockAt.IsZero() {
		t.Fatalf("label removal failure lost the dispatch block or cleanup deadline: state=%s error=%q dispatch=%v cleanup=%v", blocked.State, blocked.Error, blocked.NextAttemptAt, blocked.NextUnlockAt)
	}
	blocked.NextUnlockAt = time.Now().Add(-time.Second)
	if err := s.IssueClaims.Save(blocked); err != nil {
		t.Fatal(err)
	}
	f.deleteError = false
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked = latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.UnlockPending || blocked.LabelAdded || f.deletes != 2 || len(f.submissions) != 1 {
		t.Fatalf("cleanup without PR: state=%s unlock pending=%t label added=%t deletes=%d submissions=%d", blocked.State, blocked.UnlockPending, blocked.LabelAdded, f.deletes, len(f.submissions))
	}

	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	f.prs = strings.Replace(f.prs, "existing-commits", head, 1)
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "/git/ref/heads/agent00-issue-17") {
			return execx.Result{Stdout: `{"object":{"sha":"` + head + `"}}`}, nil
		}
		return f.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	final := latestRecoveryRecord(t, s)
	if final.State != "fulfilled" || final.PRURL != "https://github.com/acme/repo/pull/42" || final.VerifiedAt.IsZero() || !final.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
		t.Fatalf("unexpected final state=%s PR=%q verified=%v retry=%v submissions=%d", final.State, final.PRURL, final.VerifiedAt, final.NextAttemptAt, len(f.submissions))
	}
}

func TestIssueRecoveryUnlocksOnlyAfterWorkerExit(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"completed", "error", "no_changes", "stopped", "warn"} {
		t.Run(outcome, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(context.Background(), s)
			record := completeRecoveryRecord(t, s, outcome, 1)
			// This fixture has no worker children; explicitly release the lock so
			// unrelated parallel subprocess launches cannot inherit it until exec.
			lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
			if err != nil || lock == nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(context.Background()); err != nil {
				t.Fatal(err)
			}
			if f.deletes != 0 {
				t.Fatal("unlocked while worker was alive")
			}
			lock.Close()
			if err := s.ReconcileIssueWork(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if f.deletes != 1 || got.UnlockPending || got.LabelAdded {
				t.Fatalf("unlock failed: %+v deletes=%d", got, f.deletes)
			}
			if got.State == "fulfilled" {
				t.Fatal("missing PR counted as success")
			}
			if !f.branch || len(f.refs) != 1 {
				t.Fatal("unlock destroyed branch or ownership")
			}
			if outcome == "stopped" || outcome == "no_changes" {
				if got.State != "blocked" {
					t.Fatalf("state=%s", got.State)
				}
			}
		})
	}
}

func TestIssueRecoveryVerifiesPRDespiteFailure(t *testing.T) {
	t.Parallel()
	const prURL = "https://github.com/acme/repo/pull/42"
	for _, tc := range []struct {
		name, state, merged, head, base string
		fulfilled                       bool
	}{
		{"open draft allowed", "open", "null", "agent00-issue-17", "main", true},
		{"merged", "closed", `"2026-01-01T00:00:00Z"`, "agent00-issue-17", "main", true},
		{"closed unmerged", "closed", "null", "agent00-issue-17", "main", false},
		{"closed after retarget", "closed", "null", "agent00-issue-17", "other", false},
		{"wrong head", "open", "null", "other", "main", false},
		{"wrong base", "open", "null", "agent00-issue-17", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(context.Background(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			s.Broker.IngestLog("task status=error request_id=" + record.RequestID)
			f.prs = recoveryPR(tc.state, tc.merged, tc.head, tc.base)
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				if tc.base != "main" && strings.Contains(strings.Join(cmd.Args, " "), "/pulls?base=main&") {
					return execx.Result{Stdout: `[]`}, nil
				}
				return f.Run(ctx, cmd)
			})
			if err := s.ReconcileIssueWork(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if (got.Fulfilled() || got.PRMerged()) != tc.fulfilled || got.PRMerged() != (tc.merged != "null") {
				t.Fatalf("state=%s", got.State)
			}
			if tc.fulfilled && got.PRURL != prURL {
				t.Fatal("missing verified PR")
			}
			task, ok := s.Broker.Task(record.RequestID)
			if !ok {
				t.Fatal("missing task")
			}
			if tc.fulfilled {
				if task.PRURL != prURL || task.PRTitleURL != prURL || task.PRTitle != recoveryPRTitle {
					t.Fatalf("task PR = (%q, %q, %q), want (%q, %q, %q)",
						task.PRURL, task.PRTitleURL, task.PRTitle, prURL, prURL, recoveryPRTitle)
				}
			} else if task.PRURL != "" || task.PRTitle != "" {
				t.Fatalf("unverified PR published to task: (%q, %q)", task.PRURL, task.PRTitle)
			}
			if tc.state == "closed" && tc.merged == "null" {
				response := retryIssue(t, s, record.ID, true)
				if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "reopen the existing pull request") || len(f.submissions) != 1 {
					t.Fatalf("closed PR retry: status=%d body=%s submissions=%d", response.Code, response.Body.String(), len(f.submissions))
				}
				if err := s.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatalf("automatic retry with closed PR: %v", err)
				}
				if blocked := latestRecoveryRecord(t, s); blocked.ID != record.ID || blocked.PRURL != prURL ||
					!strings.Contains(blocked.PRRecoveryBlocker, "reopen the existing pull request") ||
					!blocked.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
					t.Fatalf("closed PR did not stop retries: blocker=%q next attempt=%v submissions=%d", blocked.PRRecoveryBlocker, blocked.NextAttemptAt, len(f.submissions))
				}
				if tc.base != "main" {
					f.prs = recoveryPR("open", "null", tc.head, tc.base)
					response := retryIssue(t, s, record.ID, true)
					if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "retarget the existing pull request") ||
						len(f.submissions) != 1 {
						t.Fatalf("PR reopened on wrong base: status=%d body=%s submissions=%d", response.Code, response.Body.String(), len(f.submissions))
					}
				}
			}
		})
	}
}

func TestIssueRecoveryKeepsExistingMergeTarget(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	const trackedURL = "https://github.com/acme/repo/pull/41"
	s.Broker.IngestLog("task status=completed request_id=" + record.RequestID + " pr_url=" + trackedURL)

	f.prs = recoveryPR("closed", `"2026-01-01T00:00:00Z"`, "agent00-issue-17", "main")
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if got := latestRecoveryRecord(t, s); got.PRMerged() || (got.PRURL != "" && got.PRURL != trackedURL) {
		t.Fatalf("recovery adopted sibling PR: state = %q, PR = %q", got.State, got.PRURL)
	}
	task, ok := s.Broker.Task(record.RequestID)
	if !ok || task.PRURL != trackedURL || task.Status != "completed" {
		t.Fatalf("task after recovery = %+v, want completed with PR %q", task, trackedURL)
	}
	f.prs = strings.Replace(f.prs, `"number":42`, `"number":41`, 1)
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	releases := s.Broker.Snapshot().Releases
	if !got.PRMerged() || got.PRURL != trackedURL || len(releases) != 1 || releases[0].PRURL != trackedURL ||
		releases[0].MergedAt != "2026-01-01T00:00:00Z" {
		t.Fatalf("tracked merge or release missing: state=%q PR=%q releases=%+v", got.State, got.PRURL, releases)
	}
}

func TestIssueRecoveryPublishesVerifiedPRAfterTaskExpires(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "error", 1)
	now := time.Now().Add(-defaultTerminalTaskTimeout)
	s.Broker.now = func() time.Time { return now }
	s.Broker.IngestLog("task status=error request_id=" + record.RequestID)
	now = time.Now()
	if _, ok := s.Broker.Task(record.RequestID); ok {
		t.Fatal("terminal task should have expired")
	}

	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	check := func(snapshot Snapshot) {
		t.Helper()
		pr := snapshot.VerifiedTaskPRs[record.RequestID]
		if pr.URL != "https://github.com/acme/repo/pull/42" || pr.Title != recoveryPRTitle || pr.VerifiedAt.IsZero() {
			t.Fatalf("verified PR metadata = %+v", pr)
		}
		if len(snapshot.Tasks) != 0 {
			t.Fatalf("snapshot resurrected expired task: %+v", snapshot.Tasks)
		}
	}
	check(s.Broker.StreamSnapshot())

	s.Broker = NewBroker()
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	check(s.Broker.Snapshot())
}

func TestIssueRecoveryReleasesInterruptedExecutionReserve(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, _ := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := latestRecoveryRecord(t, s)
	if err := s.IssueClaims.BeginExecution(record); err != nil {
		t.Fatal(err)
	}
	reserve := filepath.Join(s.IssueClaims.Root, ".storage-reserve-"+record.ID)
	if _, err := os.Stat(reserve); err != nil {
		t.Fatal(err)
	}

	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.IssueClaims.Load(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != "interrupted" || got.StoppedAt.IsZero() || got.ExecutionAgentAttempts != nil {
		t.Fatalf("recovered outcome = %q, stopped at %v, execution baseline = %v", got.Outcome, got.StoppedAt, got.ExecutionAgentAttempts)
	}
	if _, err := os.Stat(reserve); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("execution reserve still present or inaccessible: %v", err)
	}
}

func TestIssueRecoveryRetriesUnlockAndAdmissionAfterRestart(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	f.deleteError = true
	if err := s.ReconcileIssueWork(context.Background()); err == nil {
		t.Fatal("unlock failure hidden")
	}
	if !latestRecoveryRecord(t, s).UnlockPending {
		t.Fatal("lost pending unlock")
	}
	restarted := NewServer("", NewBroker())
	restarted.IssueClaims = s.IssueClaims
	restarted.IssueRecovery = s.IssueRecovery
	restarted.Workflows = s.Workflows
	restarted.GitHubIssueRunner = f
	restarted.SubmitLocalPrompt = f.submit
	restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
	if restarted.instanceID() != s.instanceID() {
		t.Fatal("instance identity changed on restart")
	}
	f.deleteError = false
	if err := restarted.ReconcileIssueWork(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.deletes != 1 {
		t.Fatalf("retried cleanup before its deadline: deletes=%d", f.deletes)
	}
	if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
		r.NextUnlockAt = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReconcileIssueWork(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := latestRecoveryRecord(t, restarted); got.UnlockPending || got.NextAttemptAt.IsZero() || f.deletes != 2 {
		t.Fatalf("cleanup did not finish and start the run cooldown: pending=%t deadline=%v deletes=%d", got.UnlockPending, got.NextAttemptAt, f.deletes)
	}
	if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
		r.NextAttemptAt = time.Now().Add(-time.Second)
		r.PublicationReady = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReconcileIssueWork(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if len(f.submissions) != 2 || got.AgentAttempts != 1 || got.Run.GitHubIssue.Claim.Attempt != 2 || !got.PublicationReady || !got.CheckoutComplete {
		t.Fatalf("retry lost lineage: %+v submissions=%d", got, len(f.submissions))
	}
}

func TestLabeledIssueDraftVerificationRetryKeepsWorkflowPolicy(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"error", "completed", workflow.OutcomeReviewPending, "stale base", "stale head", "legacy receipt", "worker stale base", "worker stale PR metadata", "worker ambiguous conflict", "worker stale head", "stale base without saved prompt"} {
		t.Run(outcome, func(t *testing.T) {
			testLabeledIssueDraftVerificationRetry(t, outcome)
		})
	}
}

func TestIssueCheckRecoveryWaitsForRateResetThenResubmitsSameClaim(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, localruntime.IssueChecksPending, s.IssueRecovery.Defaults().MaxAttempts)
	record.State = localruntime.IssueChecksPending
	record.UnlockPending = false
	record.PRVerification = "Verify CI and clean review on the draft."
	record.PRURL = "https://github.com/acme/repo/pull/42"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
	now := time.Now().UTC().Truncate(time.Second)
	s.GitHubCooldown = &githubutil.Cooldown{Now: func() time.Time { return now }}
	rate := s.GitHubCooldown.ClassifyFailure(http.StatusTooManyRequests, http.Header{"Retry-After": {"600"}}, "", errors.New("rate limited"))
	before := f.calls
	if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, rate) && !strings.Contains(fmt.Sprint(err), "GitHub API rate limited") {
		t.Fatalf("reconcile during rate limit = %v", err)
	}
	pending := latestRecoveryRecord(t, s)
	if pending.State != localruntime.IssueChecksPending || !pending.NextAttemptAt.Equal(now.Add(10*time.Minute)) || f.calls != before ||
		len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("rate limit changed claim or polled GitHub: %+v, calls=%d submissions=%d deletes=%d", pending, f.calls-before, len(f.submissions), f.deletes)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil || f.calls != before {
		t.Fatalf("reconciler ignored retry deadline: calls=%d err=%v", f.calls-before, err)
	}
	now = pending.NextAttemptAt
	expireIssueRetry(t, s, record.ID)
	submitted := 0
	s.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
		submitted++
		var run config.Config
		if err := json.Unmarshal(body, &run); err != nil {
			return "", err
		}
		if *run.GitHubIssue.Claim != *record.Run.GitHubIssue.Claim || run.Workflow.EventID != record.Run.Workflow.EventID ||
			run.Workflow.PolicyHash != record.Run.Workflow.PolicyHash {
			t.Fatalf("resumed run changed the claim or activation: %+v", run)
		}
		return record.RequestID, nil
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil || submitted != 1 || f.deletes != 0 || len(f.refs) != 1 {
		t.Fatalf("retry after reset: submissions=%d deletes=%d tags=%d err=%v", submitted, f.deletes, len(f.refs), err)
	}
	records, err := s.IssueClaims.List()
	if err != nil || len(records) != 1 || records[0].RequestID != record.RequestID {
		t.Fatalf("retry created another claim or task: %+v, %v", records, err)
	}
}

func savedWatchedIssue(t *testing.T, s Server, f *recoveryGitHub) localruntime.IssueClaimRecord {
	t.Helper()
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, localruntime.IssueChecksPending, 1)
	record.State, record.UnlockPending = localruntime.IssueChecksPending, false
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.PRVerification = "Verify CI on the current draft head."
	record.WatchedChecks = &githubutil.WatchedChecks{Head: "existing-commits", Names: []string{"Browser", "CI"}}
	record.NextAttemptAt = time.Now().Add(15 * time.Second)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
	return record
}

func watchedIssueRunner(f *recoveryGitHub, branch string, head, checks, required func() string) execx.Runner {
	return githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		args := strings.Join(cmd.Args, " ")
		switch {
		case strings.HasPrefix(args, "pr view"):
			return execx.Result{Stdout: fmt.Sprintf(`{"id":"PR_id","state":"OPEN","headRefOid":%q,"baseRefName":"main","headRefName":%q,"mergeable":"MERGEABLE"}`, head(), branch)}, nil
		case strings.Contains(args, "id=PR_id"):
			return execx.Result{Stdout: fmt.Sprintf(`{"data":{"node":{"state":"OPEN","baseRefName":"main","headRefName":%q,"headRefOid":%q,
				"commits":{"nodes":[{"commit":{"oid":%q,"statusCheckRollup":{"contexts":{
					"pageInfo":{"hasNextPage":false},"nodes":%s}}}}]}}}}`, branch, head(), head(), checks())}, nil
		case strings.HasPrefix(args, "run list"), strings.Contains(args, "/rules/branches/"):
			return execx.Result{Stdout: "[]"}, nil
		case strings.Contains(args, "/protection/required_status_checks"):
			return execx.Result{Stdout: `{"contexts":` + required() + `}`}, nil
		default:
			return f.Run(ctx, cmd)
		}
	})
}

const watchedIssueGreen = `[{"name":"Browser","conclusion":"SUCCESS","isRequired":true},{"name":"CI","conclusion":"SUCCESS","isRequired":true}]`

func TestIdleIssueRecoveryPicksUpScheduledCheckObservation(t *testing.T) {
	t.Setenv("HARNESS_CODEX_AUTH_MODE", "api-key")
	t.Setenv("OPENAI_API_KEY", "fixture-key")
	t.Setenv("CODEX_HOME", t.TempDir())
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		record := savedWatchedIssue(t, s, f)
		branch := record.Run.GitHubIssue.Claim.Branch
		var mu sync.Mutex
		var observed []time.Time
		var submitted, admissions int
		preflight := map[string]int{}
		var timingLog strings.Builder
		s.Logf = func(format string, args ...any) {
			line := fmt.Sprintf(format, args...)
			s.Broker.IngestLog(line)
			if strings.HasPrefix(line, "task_timing ") {
				fmt.Fprintln(&timingLog, line)
			}
		}
		// Seed the prior worker's timing on disk only, as after a restart.
		tasktiming.Start("original", "queue", tasktiming.Queue, time.Now()).End(time.Now()).Write(func(format string, args ...any) {
			fmt.Fprintln(&timingLog, fmt.Sprintf(format, args...))
		}, record.RequestID)
		s.LoadTaskTiming = func(ctx context.Context, requestID string) ([]tasktiming.Span, error) {
			return tasktiming.Read(ctx, strings.NewReader(timingLog.String()), requestID)
		}
		s.Broker.IngestLog("task status=queued request_id=" + record.RequestID + " action=wait_for_github_checks")
		runner := watchedIssueRunner(f, branch, func() string { return record.WatchedChecks.Head }, func() string {
			mu.Lock()
			defer mu.Unlock()
			if submitted == 0 {
				observed = append(observed, time.Now())
			}
			if len(observed) <= 3 {
				return strings.Replace(watchedIssueGreen, `"conclusion":"SUCCESS"`, `"state":"PENDING"`, 1)
			}
			return watchedIssueGreen
		}, func() string { return `["Browser","CI"]` })
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			args := strings.Join(cmd.Args, " ")
			switch {
			case args == "--version", args == "auth status", args == "auth setup-git", cmd.Name == "codex":
				mu.Lock()
				preflight[cmd.Name+" "+args]++
				mu.Unlock()
				return execx.Result{}, nil
			}
			return runner.Run(ctx, cmd)
		})
		var workerLock *os.File
		s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
			mu.Lock()
			submitted++
			mu.Unlock()
			lock, err := s.IssueClaims.TryLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
			if err != nil || lock == nil {
				t.Errorf("continuation could not acquire the issue lock: %v", err)
				return "", err
			}
			workerLock = lock
			var run config.Config
			if err := json.Unmarshal(body, &run); err != nil {
				return "", err
			}
			if *run.GitHubIssue.Claim != *record.Run.GitHubIssue.Claim || !reflect.DeepEqual(run.Workflow, record.Run.Workflow) {
				t.Errorf("continuation changed the claim or workflow: %+v", run)
			}
			run.AgentHarness, run.AgentCommand = "codex", "codex"
			h := app.New(s.GitHubIssueRunner)
			h.ResumeIssueWorkspace = true
			h.IssueChecksPRURL, h.IssueWatchedChecks = record.PRURL, record.WatchedChecks
			h.IssuePRVerification = record.PRVerification
			h.AcquireWorkspace = func(ctx context.Context) error {
				mu.Lock()
				admissions++
				mu.Unlock()
				if !app.IsReviewContinuation(ctx) {
					t.Error("green head did not enter current-head review admission")
				}
				return errors.New("fixture stops at review workspace admission")
			}
			if result := h.Run(ctx, run); result.ExitCode != app.ExitWorkspace {
				t.Errorf("continuation failed before review admission: %v", result.Err)
			}
			return record.RequestID, nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runIssueRecovery(ctx)
		}()
		defer func() {
			cancel()
			<-done
			if workerLock != nil {
				localruntime.ReleaseUnhandedIssueLock(workerLock)
			}
		}()
		synctest.Wait()
		s.WakeIssueRecovery() // Worker teardown can wake recovery before the saved deadline.
		for i := range 4 {
			want := record.NextAttemptAt.Add(time.Duration(i) * 15 * time.Second)
			time.Sleep(time.Until(want) + time.Nanosecond)
			synctest.Wait()
			mu.Lock()
			times, submissions, commands, workspaceAdmissions := slices.Clone(observed), submitted, maps.Clone(preflight), admissions
			mu.Unlock()
			if len(times) != i+1 {
				t.Fatalf("after deadline %d, observations = %v", i+1, times)
			}
			if !times[i].Equal(want) {
				t.Fatalf("observation %d was %s past its deadline", i+1, times[i].Sub(want))
			}
			if i < 3 && (submissions != 0 || len(commands) != 0 || workspaceAdmissions != 0) {
				t.Fatalf("pending observation started work: submissions=%d preflight=%v admissions=%d", submissions, commands, workspaceAdmissions)
			}
		}
		cancel()
		<-done
		if submitted != 1 || admissions != 1 || preflight["git --version"] != 1 ||
			preflight["codex --help"] != 1 || preflight["gh --version"] != 1 || preflight["gh auth status"] != 1 || preflight["gh auth setup-git"] != 1 {
			t.Fatalf("green observation: submissions=%d preflight=%v admissions=%d", submitted, preflight, admissions)
		}
		task, ok := s.Broker.Task(record.RequestID)
		progress := 0
		for _, entry := range task.Logs {
			if strings.Contains(entry.Text, `pending_checks="Browser"`) && strings.Contains(entry.Text, "last_github_refresh=") {
				progress++
			}
		}
		if !ok || progress != 3 {
			t.Fatalf("pending observations in task progress = %d, want 3", progress)
		}
		response := httptest.NewRecorder()
		s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/tasks/"+record.RequestID+"/timing", nil))
		var spans []tasktiming.Span
		if err := json.Unmarshal(response.Body.Bytes(), &spans); response.Code != http.StatusOK || err != nil || len(spans) != 5 {
			t.Fatalf("timing API: status=%d spans=%+v err=%v", response.Code, spans, err)
		}
		for i, span := range spans[1:] {
			if span.Stage != tasktiming.Checks || span.Attempt != "original" || span.StartedAt == nil || !span.StartedAt.Equal(observed[i]) ||
				span.EndedAt == nil || span.WallMS == nil || span.AgentMS != nil {
				t.Fatalf("observation %d timing = %+v", i+1, span)
			}
		}
		records, err := s.IssueClaims.List()
		if err != nil || len(records) != 1 || records[0].RequestID != record.RequestID || records[0].PRURL != record.PRURL ||
			records[0].AgentAttempts != record.AgentAttempts || records[0].Failures != record.Failures ||
			!reflect.DeepEqual(records[0].WatchedChecks, record.WatchedChecks) || f.deletes != 0 || len(f.refs) != 1 {
			t.Fatalf("idle recovery changed task, claim, PR, or budgets: %+v, err=%v", records, err)
		}
	})
}

func TestWatchedIssueCheckRecoveryOutcomes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, head, checks, required, dispatch, wantError string
		wantSubmit                                        bool
	}{
		{name: "moved head starts a new scope", head: "new-head", checks: `[{"name":"New CI","state":"PENDING"}]`, required: `["New CI"]`},
		{name: "moved head still needs required checks", head: "new-head", checks: `[{"name":"Optional","conclusion":"SUCCESS"}]`, required: `["CI"]`, wantError: `required check "CI" is missing`},
		{name: "moved head with fallback failure can proceed to repair", head: "new-head", checks: `[]`, required: `["CI"]`,
			dispatch: `[{"headSha":"new-head","status":"completed","conclusion":"failure"}]`, wantSubmit: true},
		{name: "missing required check", checks: watchedIssueGreen, required: `["CI","Lint"]`, wantError: `required check "Lint" is missing`},
		{name: "failed check can proceed to repair", checks: strings.Replace(watchedIssueGreen, "SUCCESS", "FAILURE", 1), required: `["CI"]`, wantSubmit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			record := savedWatchedIssue(t, s, f)
			expireIssueRetry(t, s, record.ID)
			head := record.WatchedChecks.Head
			if tc.head != "" {
				head = tc.head
				f.prs = strings.ReplaceAll(f.prs, record.WatchedChecks.Head, head)
			}
			runner := watchedIssueRunner(f, record.Run.GitHubIssue.Claim.Branch,
				func() string { return head }, func() string { return tc.checks }, func() string { return tc.required })
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				if tc.dispatch != "" && strings.HasPrefix(strings.Join(cmd.Args, " "), "run list") {
					return execx.Result{Stdout: tc.dispatch}, nil
				}
				return runner.Run(ctx, cmd)
			})
			submitted := 0
			s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
				submitted++
				return record.RequestID, nil
			}
			err := s.ReconcileIssueWork(t.Context())
			if (err != nil) != (tc.wantError != "") || (err != nil && !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("reconcile error = %v, want %q", err, tc.wantError)
			}
			if (submitted == 1) != tc.wantSubmit || submitted > 1 {
				t.Fatalf("submissions = %d, want one = %t", submitted, tc.wantSubmit)
			}
			saved := latestRecoveryRecord(t, s)
			if saved.AgentAttempts != record.AgentAttempts || saved.RequestID != record.RequestID || saved.PRURL != record.PRURL {
				t.Fatalf("observation changed claim identity or repair budget: %+v", saved)
			}
			if tc.head != "" && tc.wantSubmit {
				if saved.WatchedChecks.Head != head || len(saved.WatchedChecks.Names) != 0 {
					t.Fatalf("continuation retained old head check names: %+v", saved.WatchedChecks)
				}
			}
			if tc.head != "" && tc.wantError == "" && !tc.wantSubmit {
				if saved.WatchedChecks.Head != head || !reflect.DeepEqual(saved.WatchedChecks.Names, []string{"New CI"}) ||
					!saved.NextAttemptAt.After(time.Now()) || saved.Failures != record.Failures {
					t.Fatalf("moved head did not establish a fresh pending observation: %+v", saved)
				}
			}
		})
	}
}

func TestWatchedIssueRecoveryGivesEachCheckQueryItsOwnTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		record := savedWatchedIssue(t, s, f)
		expireIssueRetry(t, s, record.ID)
		runner := watchedIssueRunner(f, record.Run.GitHubIssue.Claim.Branch,
			func() string { return record.WatchedChecks.Head }, func() string { return watchedIssueGreen },
			func() string { return `["Browser","CI"]` })
		queries, submissions := 0, 0
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			args := strings.Join(cmd.Args, " ")
			rollup := strings.Contains(args, "id=PR_id")
			if rollup || strings.HasPrefix(args, "pr view") || strings.HasPrefix(args, "run list") ||
				strings.Contains(args, "/protection/required_status_checks") || strings.Contains(args, "/rules/branches/") {
				queries++
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) != 30*time.Second {
					t.Errorf("query %d got %s until deadline, want 30s", queries, time.Until(deadline))
				}
				admissionCtx, cancel := context.WithTimeout(ctx, time.Second)
				if err := s.issueAutomation.lockAdmission(admissionCtx); err != nil {
					t.Errorf("query %d blocked unrelated issue admission: %v", queries, err)
				} else {
					s.issueAutomation.unlockAdmission()
				}
				cancel()
				time.Sleep(10 * time.Second)
			}
			res, err := runner.Run(ctx, cmd)
			if rollup && !strings.Contains(args, "endCursor=") {
				res.Stdout = strings.Replace(res.Stdout, `"hasNextPage":false`, `"hasNextPage":true,"endCursor":"page-2"`, 1)
			}
			return res, err
		})
		s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
			submissions++
			return record.RequestID, nil
		}
		if err := s.ReconcileIssueWork(t.Context()); err != nil || queries != 6 || submissions != 1 {
			t.Fatalf("green observation: queries=%d submissions=%d err=%v", queries, submissions, err)
		}
	})
}

func TestWatchedIssueRecoveryReschedulesClaimsSkippedByScanLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		first := savedWatchedIssue(t, s, f)
		second := first
		issue, claim := *first.Run.GitHubIssue, *first.Run.GitHubIssue.Claim
		issue.Number, issue.Claim = 18, &claim
		claim.ID, claim.Branch = newIssueClaimID(), "agent00-issue-18"
		second.Run.GitHubIssue = &issue
		second.ID, second.RequestID = claim.ID, "request-2"
		second.PRURL = "https://github.com/acme/repo/pull/43"
		if err := s.IssueClaims.Save(second); err != nil {
			t.Fatal(err)
		}
		if err := s.publishIssueAttempt(t.Context(), &issue, "base", second.InstanceID); err != nil {
			t.Fatal(err)
		}
		f.prs = strings.TrimSuffix(f.prs, "]") + "," +
			strings.Replace(strings.TrimPrefix(recoveryPR("open", "null", claim.Branch, "main"), "["), `"number":42`, `"number":43`, 1)
		pending := func() string {
			return strings.Replace(watchedIssueGreen, `"conclusion":"SUCCESS"`, `"state":"PENDING"`, 1)
		}
		head := func() string { return first.WatchedChecks.Head }
		required := func() string { return `["Browser","CI"]` }
		firstRunner := watchedIssueRunner(f, first.Run.GitHubIssue.Claim.Branch, head, pending, required)
		secondRunner := watchedIssueRunner(f, claim.Branch, head, pending, required)
		var firstAt, secondAt time.Time
		fullScans := 0
		s.MaintainIssueWorkspaces = func(context.Context) { fullScans++ }
		checkRunner := firstRunner
		const slowPoll = 40 * time.Second
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			args := strings.Join(cmd.Args, " ")
			if strings.HasPrefix(args, "issue view 18 ") {
				fresh := f.issue
				fresh.Number = 18
				body, err := json.Marshal(fresh)
				return execx.Result{Stdout: string(body)}, err
			}
			if strings.HasPrefix(args, "pr view") {
				if cmd.Args[2] == "43" {
					if secondAt.IsZero() {
						secondAt = time.Now()
					}
					checkRunner = secondRunner
				} else {
					if firstAt.IsZero() {
						firstAt = time.Now()
					}
					checkRunner = firstRunner
				}
				time.Sleep(slowPoll / 2)
			}
			// Each observation has two slow reads within their own timeouts.
			if strings.Contains(args, "id=PR_id") {
				time.Sleep(slowPoll / 2)
			}
			return checkRunner.Run(ctx, cmd)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runIssueRecovery(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		wantSecond := first.NextAttemptAt.Add(slowPoll)
		time.Sleep(time.Until(wantSecond) + time.Nanosecond)
		synctest.Wait()
		if !firstAt.Equal(first.NextAttemptAt) || !secondAt.Equal(wantSecond) {
			t.Fatalf("observed at %v and %v, want %v and %v", firstAt, secondAt, first.NextAttemptAt, wantSecond)
		}
		// By the time the second observation finishes, both the ticker and
		// the first claim are due. The full scan must get a turn.
		time.Sleep(2 * slowPoll)
		synctest.Wait()
		if fullScans < 2 {
			t.Fatalf("overdue watches starved full recovery: %d full scans", fullScans)
		}
	})
}

func TestWatchedIssueRecoveryBlocksOnTerminalWorkflowRunQueryFailure(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	record.CheckAccessRetryUsed = true
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(record.Run)
	if err != nil {
		t.Fatal(err)
	}
	s.Broker.RecordTaskRunConfig(record.RequestID, body)
	s.Broker.IngestLog(fmt.Sprintf("task status=queued request_id=%s action=wait_for_github_checks", record.RequestID))
	policy := record.Run.Workflow
	item := workflow.Item{Kind: "issue", Repository: record.Run.GitHubIssue.Repository, Number: record.Run.GitHubIssue.Number}
	if err := s.Workflows.PrepareIssueRecovery(policy.ID, policy.PolicyHash, policy.EventID, "", item, nil); err != nil {
		t.Fatal(err)
	}
	s.Workflows.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) { return nil, nil }
	s.Workflows.Reconcile = s.ReconcileWorkflowIssue
	if err := s.Workflows.Complete(policy.EventID, workflow.Outcome{Status: workflow.OutcomeChecksPending, PRURL: record.PRURL}); err != nil {
		t.Fatal(err)
	}
	if err := s.Workflows.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	expireIssueRetry(t, s, record.ID)
	runner := watchedIssueRunner(f, record.Run.GitHubIssue.Claim.Branch,
		func() string { return record.WatchedChecks.Head }, func() string { return watchedIssueGreen },
		func() string { return `["Browser","CI"]` })
	denied := errors.New("HTTP 403: Resource not accessible by integration")
	accessRestored := false
	probes := 0
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.HasPrefix(strings.Join(cmd.Args, " "), "run list") {
			probes++
			if !accessRestored {
				return execx.Result{}, denied
			}
		}
		return runner.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, denied) {
		t.Fatalf("check query error = %v, want %v", err, denied)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	blocked := latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || !blocked.NextAttemptAt.IsZero() || !strings.Contains(blocked.Error, denied.Error()) ||
		blocked.Failures != record.Failures || blocked.AgentAttempts != record.AgentAttempts || blocked.PRURL != record.PRURL ||
		probes != 1 || len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("terminal query failure did not hold the retained claim: %+v, probes=%d submissions=%d deletes=%d", blocked, probes, len(f.submissions), f.deletes)
	}
	tasks := s.withIssueTasks(Snapshot{Tasks: s.Broker.TaskList()}).Tasks
	if len(tasks) != 1 || tasks[0].Status != "error" || tasks[0].Error != blocked.Error || tasks[0].RetryAt != "" {
		t.Fatalf("query failure not visible in task state: %+v", tasks)
	}
	if task, ok := s.Broker.Task(record.RequestID); !ok || task.Status != "error" {
		t.Fatalf("broker task still active: %+v", task)
	}
	if runs, err := s.Workflows.Runs(); err != nil || len(runs) != 1 || runs[0].Status != "failed" || runs[0].Reason != blocked.Error {
		t.Fatalf("workflow failure = %+v, %v", runs, err)
	}

	accessRestored = true
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusAccepted {
		t.Fatalf("recover blocked checks = %d %s", response.Code, response.Body.String())
	}
	if pending := latestRecoveryRecord(t, s); pending.State != localruntime.IssueChecksPending || pending.CheckAccessRetryUsed {
		t.Fatalf("operator retry did not rearm check access: %+v", pending)
	}
	if runs, err := s.Workflows.Runs(); err != nil || len(runs) != 1 || runs[0].Status != workflow.OutcomeChecksPending ||
		runs[0].ID != policy.EventID || runs[0].RequestID != record.RequestID {
		t.Fatalf("workflow check recovery = %+v, %v", runs, err)
	}
	if len(f.submissions) != 1 {
		t.Fatalf("operator retry dispatched a worker before observing checks: %d submissions", len(f.submissions))
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if len(f.submissions) != 2 || probes != 2 || f.deletes != 0 || len(f.refs) != 1 ||
		got.ID != record.ID || got.RequestID != record.RequestID || got.PRURL != record.PRURL ||
		got.AgentAttempts != record.AgentAttempts || got.Failures != record.Failures ||
		!reflect.DeepEqual(f.submissions[1].Workflow, policy) {
		t.Fatalf("recovery lost retained check state: %+v, probes=%d submissions=%d deletes=%d", got, probes, len(f.submissions), f.deletes)
	}
}

func TestWatchedIssueRecoveryHonorsGitHubRetryDeadline(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		record := savedWatchedIssue(t, s, f)
		reset := record.NextAttemptAt.Add(37 * time.Second)
		probes := make(chan time.Time, 2)
		probeCount := 0
		runner := watchedIssueRunner(f, record.Run.GitHubIssue.Claim.Branch, func() string {
			return record.WatchedChecks.Head
		}, func() string { return watchedIssueGreen }, func() string { return `["Browser","CI"]` })
		var continued localruntime.IssueClaimRecord
		s.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
			var run config.Config
			if err := json.Unmarshal(body, &run); err != nil {
				return "", err
			}
			if !reflect.DeepEqual(run, record.Run) {
				t.Error("quota recovery changed the claim or captured run")
			}
			var err error
			continued, err = s.IssueClaims.Load(run.GitHubIssue.Claim.ID)
			return continued.RequestID, err
		}
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			if len(cmd.Args) > 1 && cmd.Args[0] == "pr" && cmd.Args[1] == "view" {
				probeCount++
				probes <- time.Now()
				if probeCount == 1 {
					return execx.Result{}, s.GitHubCooldown.ClassifyFailure(http.StatusTooManyRequests,
						http.Header{"Retry-After": {"37"}}, "", errors.New("rate limited"))
				}
			}
			return runner.Run(ctx, cmd)
		})
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.runIssueRecovery(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		time.Sleep(time.Until(record.NextAttemptAt) + time.Nanosecond)
		synctest.Wait()
		waiting := latestRecoveryRecord(t, s)
		if len(probes) != 1 || !waiting.NextAttemptAt.Equal(reset) || waiting.Failures != record.Failures {
			t.Fatalf("GitHub retry deadline = %v, want %v. Probes: %d, failures: %d", waiting.NextAttemptAt, reset, len(probes), waiting.Failures)
		}
		if failure := waiting.LastRecoveryFailure; failure == nil || failure.Disposition != "waiting_for_quota" ||
			!failure.At.Equal(record.NextAttemptAt) || !failure.RetryAt.Equal(reset) || !strings.Contains(failure.Error, "GitHub API rate limited") {
			t.Fatalf("quota recovery evidence = %+v", failure)
		}
		s.WakeIssueRecovery()
		time.Sleep(time.Until(reset) - time.Second)
		synctest.Wait()
		if len(probes) != 1 {
			t.Fatalf("probed before GitHub retry deadline: %d probes", len(probes))
		}
		time.Sleep(time.Until(reset) + time.Nanosecond)
		synctest.Wait()
		cancel()
		<-done
		if len(probes) != 2 || continued.ID != record.ID || continued.RequestID != record.RequestID ||
			continued.PRURL != record.PRURL || continued.PRVerification != record.PRVerification ||
			continued.AgentAttempts != record.AgentAttempts || !reflect.DeepEqual(continued.WatchedChecks, record.WatchedChecks) {
			t.Fatalf("post-reset observation did not continue the same task: probes=%d, claim=%+v", len(probes), continued)
		}
		<-probes
		if got := <-probes; !got.Equal(reset) {
			t.Fatalf("second probe at %v, want %v", got, reset)
		}
	})
}

func TestIssueCheckRecoveryFailureSurvivesOperatorStop(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	s.GitHubIssueRunner = watchedIssueRunner(f, record.Run.GitHubIssue.Claim.Branch, func() string {
		return record.WatchedChecks.Head
	}, func() string { return watchedIssueGreen }, func() string { return `["Browser","CI"]` })
	submitErr := errors.New("could not queue check continuation")
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) { return "", submitErr }
	expireIssueRetry(t, s, record.ID)
	before := time.Now()
	if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, submitErr) {
		t.Fatalf("reconcile error = %v, want %v", err, submitErr)
	}
	waiting := latestRecoveryRecord(t, s)
	failure := waiting.LastRecoveryFailure
	if waiting.Failures != record.Failures+1 || failure == nil || failure.Error != submitErr.Error() ||
		failure.At.Before(before) || failure.At.After(time.Now()) || failure.Disposition != "retry_scheduled" ||
		!failure.RetryAt.Equal(waiting.NextAttemptAt) || !failure.RetryAt.After(failure.At) {
		t.Fatalf("missing check recovery failure or retry: %+v, failure=%+v", waiting, failure)
	}
	if err := s.persistRetainedIssueStop(waiting); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.IssueClaims.Root, "instance"), []byte(`"`+strings.Repeat("f", 32)+`"`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.handleIssueAutomationStatus(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
	var body struct {
		Claims []struct {
			Error               string
			NextAttemptAt       time.Time
			LastRecoveryFailure *localruntime.IssueRecoveryFailure
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || len(body.Claims) != 1 || body.Claims[0].Error != "task was stopped by operator" ||
		!body.Claims[0].NextAttemptAt.IsZero() || !reflect.DeepEqual(body.Claims[0].LastRecoveryFailure, failure) ||
		len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("stop changed recovery evidence: %s", response.Body.String())
	}
}

func TestWatchedIssueRecoveryBlocksOnRepeatedCheckAuthenticationFailure(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		record := savedWatchedIssue(t, s, f)
		probes := 0
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			args := strings.Join(cmd.Args, " ")
			switch {
			case strings.HasPrefix(args, "pr view"):
				probes++
				if probes%2 == 1 {
					return execx.Result{Stderr: "HTTP 503"}, errors.New("exit status 1")
				}
				return execx.Result{Stderr: "HTTP 401"}, errors.New("exit status 1")
			case strings.Contains(args, "user --jq"):
				return execx.Result{Stdout: "operator"}, nil
			default:
				return f.Run(ctx, cmd)
			}
		})
		expireIssueRetry(t, s, record.ID)
		if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, app.ErrCheckAccessRetry) {
			t.Fatalf("first outage with valid login = %v", err)
		}
		waiting := latestRecoveryRecord(t, s)
		if !waiting.CheckAccessRetryUsed || waiting.State != localruntime.IssueChecksPending || !waiting.NextAttemptAt.After(time.Now()) {
			t.Fatalf("first outage did not get its deferred retry: %+v", waiting)
		}
		expireIssueRetry(t, s, record.ID)
		if err := s.ReconcileIssueWork(t.Context()); !app.IsTerminalCheckAuthError(err) {
			t.Fatalf("repeated authentication failure = %v", err)
		}
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
		blocked := latestRecoveryRecord(t, s)
		failure := blocked.LastRecoveryFailure
		if blocked.State != "blocked" || !blocked.NextAttemptAt.IsZero() || !strings.Contains(blocked.Error, "Verify GitHub credentials and use Recover / retry") ||
			failure == nil || failure.Disposition != "blocked" || !failure.RetryAt.IsZero() || !strings.Contains(failure.Error, "HTTP 401") ||
			blocked.Failures != waiting.Failures || blocked.AgentAttempts != record.AgentAttempts || blocked.RequestID != record.RequestID ||
			probes != 4 || len(f.submissions) != 1 || f.deletes != 0 {
			t.Fatalf("auth failure did not hold the retained claim: %+v, probes=%d submissions=%d deletes=%d", blocked, probes, len(f.submissions), f.deletes)
		}
		tasks := s.withIssueTasks(Snapshot{Tasks: s.Broker.TaskList()}).Tasks
		if len(tasks) != 1 || tasks[0].Status != "error" || tasks[0].Error != blocked.Error || tasks[0].RetryAt != "" {
			t.Fatalf("auth failure not actionable in task state: %+v", tasks)
		}
	})
}

func TestWatchedIssueRecoveryDetectsMergeDuringCheckBackoff(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	record.NextAttemptAt = time.Now().Add(30 * time.Minute)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if len(cmd.Args) > 0 && cmd.Args[0] == "pr" {
			t.Errorf("observed checks before the retry deadline: %v", cmd.Args)
		}
		return f.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	mergedAt := time.Now().UTC().Truncate(time.Second)
	f.prs = recoveryPR("closed", fmt.Sprintf("%q", mergedAt.Format(time.RFC3339)), record.Run.GitHubIssue.Claim.Branch, "main")
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	merged := latestRecoveryRecord(t, s)
	if !merged.PRMerged() || !merged.PRMergedAt.Equal(mergedAt) || merged.PRMergedByApp || !merged.NextAttemptAt.IsZero() ||
		merged.RequestID != record.RequestID || merged.LabelAdded || merged.UnlockPending || len(f.submissions) != 1 || f.deletes != 1 {
		t.Fatalf("merge during check backoff left recovery work: %+v, submissions=%d deletes=%d", merged, len(f.submissions), f.deletes)
	}
}

func TestWatchedIssueRecoveryFencesChangedOwnership(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	expireIssueRetry(t, s, record.ID)
	clear(f.refs)
	err := s.ReconcileIssueWork(t.Context())
	got := latestRecoveryRecord(t, s)
	if !errors.Is(err, localruntime.ErrIssueOwnershipChanged) || got.State != "blocked" || len(f.submissions) != 1 {
		t.Fatalf("changed ownership: state=%s submissions=%d err=%v", got.State, len(f.submissions), err)
	}
	for _, call := range f.trace {
		if strings.HasPrefix(call, "pr view") {
			t.Fatal("observed checks despite changed ownership")
		}
	}
}

func TestWatchedIssueRecoveryRecordsLocalOwnershipBlockAfterQuotaWait(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	quota := &githubutil.RateLimitError{RetryAt: record.NextAttemptAt}
	record.RecordRecoveryFailure(quota, quota.RetryAt.Add(-time.Minute), quota.RetryAt)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	owner := strings.Repeat("f", 32)
	if err := os.WriteFile(filepath.Join(s.IssueClaims.Root, "instance"), []byte(`"`+owner+`"`), 0600); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
	var body struct {
		Claims []struct {
			Phase               string
			NextAttemptAt       time.Time
			LastRecoveryFailure *localruntime.IssueRecoveryFailure
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Claims) != 1 {
		t.Fatalf("automation response = %d %s (%v)", response.Code, response.Body.String(), err)
	}
	claim := body.Claims[0]
	failure := claim.LastRecoveryFailure
	if claim.Phase != "blocked" || !claim.NextAttemptAt.IsZero() || len(f.submissions) != 1 ||
		failure == nil || failure.Error != localruntime.ErrIssueOwnershipChanged.Error() ||
		failure.Disposition != "blocked" || !failure.RetryAt.IsZero() || failure.At.Before(before) || failure.At.After(time.Now()) {
		t.Fatalf("automation status lost the ownership block: %s", response.Body.String())
	}
}

func TestIssueRecoveryRecordsOwnerFileFailureAfterQuotaWait(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, outcome, phase, detail string
		unreadable                   bool
	}{
		{name: "checks pending with malformed owner", outcome: localruntime.IssueChecksPending, phase: localruntime.IssueChecksPending, detail: "invalid persistent instance identity"},
		{name: "checks pending with unreadable owner", outcome: localruntime.IssueChecksPending, phase: localruntime.IssueChecksPending, detail: "read ", unreadable: true},
		{name: "review pending with malformed owner", outcome: workflow.OutcomeReviewPending, phase: "retry_wait", detail: "invalid persistent instance identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			record := savedWatchedIssue(t, s, f)
			if tc.outcome == workflow.OutcomeReviewPending {
				record.State, record.Outcome = "retry_wait", tc.outcome
				record.WatchedChecks = nil
			}
			record.NextAttemptAt = time.Now().Add(2 * time.Hour)
			quota := &githubutil.RateLimitError{RetryAt: record.NextAttemptAt}
			record.RecordRecoveryFailure(quota, quota.RetryAt.Add(-time.Minute), quota.RetryAt)
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.IssueClaims.Root, "instance")
			if tc.unreadable {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0700); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}

			before := time.Now()
			if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), tc.detail) {
				t.Fatalf("reconcile owner file error = %v", err)
			}
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatalf("reconcile during owner file backoff = %v", err)
			}
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
			var body struct {
				Claims []struct {
					Phase               string
					NextAttemptAt       time.Time
					LastRecoveryFailure *localruntime.IssueRecoveryFailure
				}
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Claims) != 1 {
				t.Fatalf("automation response = %d %s (%v)", response.Code, response.Body.String(), err)
			}
			claim := body.Claims[0]
			failure := claim.LastRecoveryFailure
			got := latestRecoveryRecord(t, s)
			if claim.Phase != tc.phase || failure == nil ||
				!strings.HasPrefix(failure.Error, "load issue owner: ") || !strings.Contains(failure.Error, tc.detail) ||
				failure.Disposition != "retry_scheduled" || failure.At.Before(before) || failure.At.After(time.Now()) ||
				!failure.RetryAt.Equal(claim.NextAttemptAt) || !claim.NextAttemptAt.Equal(quota.RetryAt) ||
				got.Outcome != tc.outcome || got.Failures != record.Failures+1 || got.AgentAttempts != record.AgentAttempts ||
				got.RequestID != record.RequestID || len(f.submissions) != 1 || f.deletes != 0 {
				t.Fatalf("automation status lost the owner file failure: %s", response.Body.String())
			}
		})
	}
}

func TestIssueRecoveryPreservesWorkerLivenessFailureAfterStop(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	record.ProcessUncertain = true
	quota := &githubutil.RateLimitError{RetryAt: record.NextAttemptAt}
	record.RecordRecoveryFailure(quota, quota.RetryAt.Add(-time.Minute), quota.RetryAt)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	waiting := latestRecoveryRecord(t, s)
	_, livenessErr := localruntime.IssueProcessesStopped(record)
	failure := waiting.LastRecoveryFailure
	if waiting.State != "waiting_for_worker" || !waiting.NextAttemptAt.Equal(record.NextAttemptAt) ||
		failure == nil || failure.Error != livenessErr.Error() || failure.Disposition != "blocked" ||
		!failure.RetryAt.IsZero() || failure.At.Before(before) || failure.At.After(time.Now()) {
		t.Fatalf("worker liveness failure was not recorded: %+v", waiting)
	}
	handler := s.Handler()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/tasks/"+record.RequestID+"/stop", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", response.Code, response.Body.String())
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
	var body struct {
		Claims []struct {
			Error               string
			LastRecoveryFailure *localruntime.IssueRecoveryFailure
		}
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Claims) != 1 {
		t.Fatalf("automation response = %d %s (%v)", response.Code, response.Body.String(), err)
	}
	claim := body.Claims[0]
	if claim.Error != "task was stopped by operator" || !reflect.DeepEqual(claim.LastRecoveryFailure, failure) ||
		len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("stop lost worker liveness evidence: %s", response.Body.String())
	}
}

func TestIssueRecoveryPreservesBranchHoldWhenOwnerFileIsUnreadable(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	blockIssueBranchRecovery(&record, "Repair the reserved branch, then use Recover / retry")
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.IssueClaims.Root, "instance")
	if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), "load issue owner: ") {
		t.Fatalf("reconcile owner file error = %v", err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatalf("reconcile during cleanup backoff = %v", err)
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.Incident != record.Incident || got.Error != record.Error || !got.NextAttemptAt.IsZero() ||
		!got.UnlockPending || !strings.Contains(got.UnlockError, "load issue owner: ") || !got.NextUnlockAt.After(time.Now()) ||
		got.UnlockFailures != record.UnlockFailures+1 || len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("owner file failure changed the branch hold or lost cleanup evidence: %+v", got)
	}
}

func TestIssueRecoveryPreservesLegacyErrorAcrossOwnerFileFailure(t *testing.T) {
	t.Parallel()
	const prefix = "codex: codex reported failure: Failure: "
	for _, tc := range []struct {
		name, report, incident, action string
	}{
		{
			name:     "branch rename",
			report:   "workflow: " + legacyIssueBranchRenameFailure,
			incident: localruntime.IssueIncidentBranchRecovery,
			action:   "Recover / retry",
		},
		{
			name:     "open dependency",
			report:   prefix + "Export blocked by open issue #72. Error details: Upstream changes are pending.",
			incident: localruntime.IssueIncidentOpenDependency,
			action:   "explicit retry required after resolution",
		},
		{
			name:     "unmerged dependency",
			report:   prefix + "Delivery blocked by unmerged #12. Error details: Required changes are pending review.",
			incident: localruntime.IssueIncidentUnmergedDependency,
			action:   "explicit retry required after merge",
		},
		{
			name:     "human action",
			report:   prefix + "Human action remains pending. Error details: An operator must confirm the shipment.",
			incident: localruntime.IssueIncidentHumanAction,
			action:   "explicit retry required after the handoff",
		},
		{
			name:     "external rollout",
			report:   prefix + "Production rollout remains pending. Error details: Secrets Manager provisioning and production IAM approval are outstanding.",
			incident: localruntime.IssueIncidentExternalRollout,
			action:   "explicit retry required after provisioning",
		},
		{
			name:     "external evidence",
			report:   prefix + "Equipment audit remains blocked. Error details: This runtime had no approved inspection record or authorized access to matching equipment logs.",
			incident: localruntime.IssueIncidentExternalEvidence,
			action:   "explicit retry required after evidence and access are available",
		},
		{
			name:     "truncated external rollout",
			report:   prefix + "Production rollout remains pending. Error details: Scoped IAM approval is outstanding." + failurefollowup.TruncatedErrorDetails,
			incident: localruntime.IssueIncidentExternalRollout,
			action:   "explicit retry required after provisioning",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.Error = tc.report
			if failurefollowup.HasTruncatedErrorDetails(tc.report) {
				s.IssueExternalPrerequisiteFromLogs = func(requestID, failure string) (string, bool) {
					if requestID != record.RequestID || failure != tc.report {
						t.Fatalf("log lookup used request %q and failure %q", requestID, failure)
					}
					return failurefollowup.ExternalRolloutPrerequisitesReason, true
				}
			}
			if tc.incident == localruntime.IssueIncidentBranchRecovery {
				f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(s.IssueClaims.Root, "instance")
			if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), "load issue owner: ") {
				t.Fatalf("reconcile owner file error = %v", err)
			}
			waiting := latestRecoveryRecord(t, s)
			if waiting.RunError != record.Error || waiting.LastRecoveryFailure == nil ||
				!strings.Contains(waiting.LastRecoveryFailure.Error, "load issue owner: ") {
				t.Fatalf("owner file failure lost run or recovery evidence: run error=%q, recovery=%+v", waiting.RunError, waiting.LastRecoveryFailure)
			}
			if err := os.WriteFile(path, fmt.Appendf(nil, "%q", record.InstanceID), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if got.ID != record.ID || got.State != "blocked" || got.Incident != tc.incident ||
				got.RunError != record.Error || !got.NextAttemptAt.IsZero() || !strings.Contains(got.Error, tc.action) ||
				got.UnlockPending || len(f.submissions) != 1 || f.deletes != 1 {
				t.Fatalf("legacy failure did not require explicit recovery: claim=%s state=%q incident=%q error=%q run error=%q retry=%v unlock pending=%t submissions=%d deletes=%d",
					got.ID, got.State, got.Incident, got.Error, got.RunError, got.NextAttemptAt, got.UnlockPending, len(f.submissions), f.deletes)
			}
		})
	}
}

func TestWatchedIssueRecoveryRecordsSettingsLoadFailureAfterQuotaWait(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	record.NextAttemptAt = time.Now().Add(-time.Second)
	quota := &githubutil.RateLimitError{RetryAt: record.NextAttemptAt}
	record.RecordRecoveryFailure(quota, quota.RetryAt.Add(-time.Minute), quota.RetryAt)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	settingsErr := errors.New("could not load repository settings")
	s.ReviewSettingsStatus = func(context.Context) (ReviewSettingsState, error) {
		return ReviewSettingsState{}, settingsErr
	}
	before := time.Now()
	for range 2 {
		if err := s.ReconcileIssueWork(t.Context()); !errors.Is(err, settingsErr) {
			t.Fatalf("reconcile settings error = %v", err)
		}
	}
	got := latestRecoveryRecord(t, s)
	failure := got.LastRecoveryFailure
	if got.State != localruntime.IssueChecksPending || failure == nil || failure.Error != settingsErr.Error() ||
		failure.Disposition != "retry_scheduled" || failure.At.Before(before) || failure.At.After(time.Now()) ||
		!failure.RetryAt.Equal(got.NextAttemptAt) || !failure.RetryAt.After(failure.At) || got.Failures != record.Failures+1 ||
		got.RequestID != record.RequestID || got.PRURL != record.PRURL || got.AgentAttempts != record.AgentAttempts ||
		!reflect.DeepEqual(got.WatchedChecks, record.WatchedChecks) || len(f.submissions) != 1 || f.deletes != 0 {
		t.Fatalf("settings load failure did not defer the retained check claim: %+v, failure=%+v", got, failure)
	}
}

func TestIssueRecoveryOnlyUnlocksClaimAfterConfirmedMerge(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "completed", 1)
	record.State = "fulfilled"
	record.PRAlreadyMerged = true
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.PRVerification = "Verify CI on the draft."
	record.VerifiedAt = time.Now()
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), "pull request is already merged") {
		t.Fatalf("retry after confirmed merge: status=%d body=%s", response.Code, response.Body.String())
	}
	got := latestRecoveryRecord(t, s)
	if !got.PRMerged() || got.Outcome != "completed" || got.UnlockPending || got.LabelAdded ||
		got.PRVerification != record.PRVerification || len(f.submissions) != 1 || f.deletes != 1 {
		t.Fatalf("confirmed merge reconciliation = %+v, submissions=%d deletes=%d", got, len(f.submissions), f.deletes)
	}
}

func TestIssueRecoveryRecordsExternalMergeAsTerminalSuccess(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"restart", "explicit retry", "legacy fulfilled record", "legacy merged-unverified record"} {
		t.Run(mode, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			const failure = "pr_verification: reviewed patch evidence is truncated"
			const prURL = "https://github.com/acme/repo/pull/42"
			engine := s.Workflows
			startedAt := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Second)
			engine.Now = func() time.Time { return startedAt }
			policy := record.Run.Workflow
			item := workflow.Item{Kind: "issue", Repository: record.Run.GitHubIssue.Repository, Number: record.Run.GitHubIssue.Number}
			if err := engine.PrepareIssueRecovery(policy.ID, policy.PolicyHash, policy.EventID, "", item, nil); err != nil {
				t.Fatal(err)
			}
			engine.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) { return nil, nil }
			engine.Reconcile = func(string) (string, error) { return record.RequestID, nil }
			if err := engine.Complete(policy.EventID, workflow.Outcome{Status: workflow.OutcomeChecksPending, PRURL: prURL}); err != nil {
				t.Fatal(err)
			}
			if err := engine.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if runs, err := engine.Runs(); err != nil || len(runs) != 1 || runs[0].Status != workflow.OutcomeChecksPending {
				t.Fatalf("expected retained checks-pending activation, got %+v, %v", runs, err)
			}
			record.PRVerification = "Verify CI and submitted review on the published head."
			record.RunError, record.Error = failure, failure
			record.PriorRunFailures = 1
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			if pending := latestRecoveryRecord(t, s); pending.State != "retry_wait" || pending.RequestID != record.RequestID {
				t.Fatalf("open draft lost its retry state: %+v", pending)
			}
			expireIssueRetry(t, s, record.ID)
			mergedAt := startedAt.Add(2 * time.Minute)
			wantCompletedAt := mergedAt
			if mode == "legacy fulfilled record" || mode == "legacy merged-unverified record" {
				if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
					r.PRURL = prURL
					if mode == "legacy fulfilled record" {
						r.State, r.VerifiedAt = "fulfilled", time.Now()
					} else {
						r.State = localruntime.IssueStateMergedUnverified
						r.Error = "pull request merged before draft verification passed"
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if mode == "legacy merged-unverified record" {
				// The legacy receipt was already terminal before backfill.
				wantCompletedAt = latestRecoveryRecord(t, s).UpdatedAt
			}
			f.prs = recoveryPR("closed", fmt.Sprintf("%q", formatTimeOrEmpty(mergedAt)), record.Run.GitHubIssue.Claim.Branch, "main")
			restarted := automationServer(t, f.automationGitHub)
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
			restarted.GitHubIssueRunner, restarted.IssueRecovery, restarted.Workflows = f, s.IssueRecovery, s.Workflows
			if mode == "live failed task" {
				restarted.Broker.IngestLog("task status=start request_id=" + record.RequestID)
				restarted.Broker.IngestLog("task status=error request_id=" + record.RequestID + " pr_url=" + prURL)
			}
			if mode == "explicit retry" {
				if err := restarted.IssueClaims.BeginExecution(latestRecoveryRecord(t, restarted)); err != nil {
					t.Fatal(err)
				}
				if response := retryIssue(t, restarted, record.ID, true); response.Code != http.StatusConflict ||
					!strings.Contains(response.Body.String(), "pull request is already merged") {
					t.Fatalf("retry after merge: status=%d body=%s", response.Code, response.Body.String())
				}
				if _, err := os.Stat(filepath.Join(restarted.IssueClaims.Root, ".storage-reserve-"+record.ID)); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("execution reserve after merge: %v", err)
				}
			}
			for range 2 {
				if err := restarted.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			if runs, err := engine.Runs(); err != nil || len(runs) != 0 {
				t.Fatalf("external merge left a workflow activation: %+v, %v", runs, err)
			}
			got := latestRecoveryRecord(t, restarted)
			if !got.PRMerged() || !got.PRAlreadyMerged || got.State != localruntime.IssueStateMergedUnverified ||
				got.Error != mergedUnverifiedIssueError || got.Incident != "" ||
				got.ID != record.ID || got.RequestID != record.RequestID || got.Outcome != "completed" || got.FailureDetail() != failure ||
				got.PRVerification != record.PRVerification || got.PRURL != prURL || !got.VerifiedAt.IsZero() || !got.NextAttemptAt.IsZero() ||
				got.UnlockPending || got.LabelAdded || got.ExecutionAgentAttempts != nil || issueRunFailures(got) != 0 ||
				!got.MergeCompletedAt.Equal(wantCompletedAt) || !got.PRMergedAt.Equal(mergedAt) ||
				len(f.submissions) != 1 {
				t.Fatalf("external merge outcome or verification history: %+v, submissions=%d", got, len(f.submissions))
			}
			response := httptest.NewRecorder()
			restarted.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/state", nil))
			var snapshot Snapshot
			if err := json.Unmarshal(response.Body.Bytes(), &snapshot); response.Code != http.StatusOK || err != nil {
				t.Fatalf("task state API: status=%d, decode error=%v", response.Code, err)
			}
			if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Status != "merged" || snapshot.Tasks[0].StageStatus != "merged" || snapshot.Tasks[0].Error != "" ||
				len(snapshot.Tasks[0].IssueAttempts) != 1 || snapshot.Tasks[0].IssueAttempts[0].Error != failure {
				t.Fatalf("merged task projection = %+v", snapshot.Tasks)
			}
			response = httptest.NewRecorder()
			restarted.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			var dashboard Snapshot
			if err := json.Unmarshal(response.Body.Bytes(), &dashboard); err != nil {
				t.Fatal(err)
			}
			if response.Code != http.StatusOK || dashboard.Stats.TotalSavedSeconds != wantCompletedAt.Sub(startedAt).Seconds() ||
				len(dashboard.Tasks) != 1 || dashboard.Tasks[0].Status != "merged" || dashboard.Tasks[0].RetryAt != "" {
				t.Fatalf("dashboard did not count the recovered workflow once: %s", response.Body.String())
			}
		})
	}
}

func TestMergedIssueStopsCodexWaitAndReleasesReservation(t *testing.T) {
	t.Parallel()
	testMergedIssueStopsWorkerWithoutWorkspace(t, "waiting_for_codex_session")
}

func TestMergedIssueStopsGitHubPollingAndReleasesReservation(t *testing.T) {
	t.Parallel()
	testMergedIssueStopsWorkerWithoutWorkspace(t, "polling_github")
}

func testMergedIssueStopsWorkerWithoutWorkspace(t *testing.T, state string) {
	t.Helper()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := latestRecoveryRecord(t, s)
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.PRVerification = "Verify draft on the current head."
	record.State, record.Outcome = state, localruntime.IssueChecksPending
	record.NextAttemptAt = time.Now().Add(time.Hour)
	if err := s.IssueClaims.BeginExecution(record); err != nil {
		t.Fatal(err)
	}
	reserve := filepath.Join(s.IssueClaims.Root, ".storage-reserve-"+record.ID)
	if _, err := os.Stat(reserve); err != nil {
		t.Fatal(err)
	}
	s.Broker.IngestLog("task request_id=" + record.RequestID + " task_state=" + state)
	s.StopTask = func(context.Context, string) error {
		t.Fatal("merge cleanup used operator stop")
		return nil
	}
	s.CancelMergedTask = func(requestID string) {
		s.Broker.IngestLog("task status=stopped request_id=" + requestID)
	}
	// The exact linked PR still identifies the task after a branch rename.
	f.prs = recoveryPR("closed", `"2026-01-01T00:00:00Z"`, "renamed-branch", "main")
	lock, err := s.IssueClaims.TryLock(localruntime.IssueExecutionKey(record.Run.GitHubIssue))
	if err != nil || lock == nil {
		t.Fatalf("acquire waiting worker lock: %v", err)
	}
	defer lock.Close()
	corrupt := filepath.Join(s.IssueClaims.Root, strings.Repeat("c", 32)+".json")
	if err := os.WriteFile(corrupt, []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), filepath.Base(corrupt)) {
		t.Fatalf("reconcile did not report corrupt claim: %v", err)
	}
	waiting, err := s.IssueClaims.Load(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, _ := s.Broker.Task(record.RequestID)
	if !waiting.PRMerged() || task.Status != "stopped" || f.deletes != 0 {
		t.Fatalf("locked continuation did not stop before cleanup: state=%s task=%s deletes=%d", waiting.State, task.Status, f.deletes)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), filepath.Base(corrupt)) {
		t.Fatalf("reconcile did not report corrupt claim: %v", err)
	}
	got, err := s.IssueClaims.Load(record.ID)
	if err != nil {
		t.Fatal(err)
	}
	task, ok := s.Broker.Task(record.RequestID)
	if !got.PRMerged() || got.PRVerification != record.PRVerification || !got.NextAttemptAt.IsZero() ||
		got.LabelAdded || got.UnlockPending || f.deletes != 1 || len(f.submissions) != 1 || !ok || task.Status != "merged" {
		t.Fatalf("merge left queued checks or lost history: record=%+v task=%+v", got, task)
	}
	if _, err := os.Stat(reserve); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("execution reserve still exists: %v", err)
	}
}

func TestLabeledIssueImplementationRetryResumesMerge(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"failure recorded", "activation retired", "no workflow outcome", "at workflow cap"} {
		t.Run(phase, func(t *testing.T) {
			ctx := t.Context()
			s, f := recoveryServer(t)
			engine := s.Workflows
			doc, err := engine.Store.Load()
			if err != nil {
				t.Fatal(err)
			}
			w := &doc.Workflows[0]
			w.Trigger = workflow.Trigger{Event: "issue.labeled", Value: "ready"}
			w.Merge.Enabled = true
			if phase == "at workflow cap" {
				w.TaskCap = new(1)
			}
			doc.DefaultExecution.ReviewCycles = 1
			doc.DefaultExecution.ReviewAgent.Complexity = "easy"
			doc, err = engine.Store.Save(doc)
			if err != nil {
				t.Fatal(err)
			}
			started := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
			now := started
			engine.Now = func() time.Time { return now }
			// Use the same clock to record the merge and age it in task history.
			s.Broker.now = engine.Now
			engine.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) {
				return []workflow.Item{{Kind: "issue", Repository: w.Repository, Number: f.issue.Number, URL: f.issue.URL, Open: true, Labels: []string{"ready"}}}, nil
			}
			engine.Status = func(string) workflow.Outcome { return workflow.Outcome{Status: "running"} }
			engine.Submit = func(ctx context.Context, r workflow.Run) (string, error) {
				run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, r.Workflow.Task.IssueLinkMode)
				p := r.ReviewPolicy()
				run.Workflow = &config.WorkflowRunConfig{ID: r.Workflow.ID, EventID: r.ID, PolicyHash: r.Workflow.ExecutionPolicyHash(),
					DefaultApplied: true, ReviewCycles: p.ReviewCycles, ReviewAgent: p.ReviewAgent}
				return s.SubmitWorkflowRun(ctx, run, s.SubmitLocalPrompt)
			}
			if err := engine.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			previous := completeRecoveryRecord(t, s, "error", 1)
			previous.CheckoutComplete, previous.WorkspaceDir = true, t.TempDir()
			previous.Failures = 1
			if err := s.IssueClaims.Save(previous); err != nil {
				t.Fatal(err)
			}
			prior := previous.Run.Workflow
			if phase != "no workflow outcome" {
				if err := engine.Complete(prior.EventID, workflow.Outcome{Status: "failed"}); err != nil {
					t.Fatal(err)
				}
			}
			if phase == "activation retired" || phase == "at workflow cap" {
				if err := engine.Tick(ctx); err != nil {
					t.Fatal(err)
				}
				if runs, err := engine.Runs(); err != nil || len(runs) != 0 {
					t.Fatalf("expected retired activation, got %+v, %v", runs, err)
				}
			}
			before := s.withIssueTasks(Snapshot{})
			if len(before.Tasks) != 1 || before.Tasks[0].TaskID == "" {
				t.Fatalf("expected one visible issue task: %+v", before.Tasks)
			}
			doc.DefaultExecution.ReviewCycles = 4
			doc.DefaultExecution.ReviewAgent.Complexity = "advanced"
			if _, err := engine.Store.Save(doc); err != nil {
				t.Fatal(err)
			}
			restart := func() *workflow.Engine {
				s.Broker = NewBroker()
				s.Broker.now = engine.Now
				s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
				s.Workflows = &workflow.Engine{Store: engine.Store, StatePath: engine.StatePath, Enabled: engine.Enabled, Allowed: engine.Allowed,
					Now: engine.Now, Fetch: engine.Fetch, Submit: engine.Submit, Status: engine.Status, Reconcile: s.ReconcileWorkflowIssue}
				return s.Workflows
			}
			now = now.Add(time.Minute)
			engine = restart()
			if err := s.ReconcileIssueWork(ctx); err != nil {
				t.Fatal(err)
			}
			if waiting := latestRecoveryRecord(t, s); waiting.ID != previous.ID || waiting.State != "retry_wait" || waiting.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
				t.Fatalf("failed attempt did not back off: %+v, submissions=%d", waiting, len(f.submissions))
			}
			expireIssueRetry(t, s, previous.ID)
			if phase == "at workflow cap" {
				other := workflow.Item{Kind: "issue", Repository: w.Repository, Number: f.issue.Number + 1}
				if err := engine.PrepareIssueRecovery(w.ID, w.ExecutionPolicyHash(), "other-issue", "", other, nil); err != nil {
					t.Fatal(err)
				}
				due := latestRecoveryRecord(t, s)
				if err := s.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
				waiting := latestRecoveryRecord(t, s)
				if waiting.ID != due.ID || waiting.Failures != due.Failures ||
					!waiting.NextAttemptAt.Equal(due.NextAttemptAt) || len(f.submissions) != 1 {
					t.Fatalf("capacity wait changed retry budget or deadline: %+v, submissions=%d", waiting, len(f.submissions))
				}
				if err := engine.Complete("other-issue", workflow.Outcome{Status: "succeeded"}); err != nil {
					t.Fatal(err)
				}
				if err := engine.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.ReconcileIssueWork(ctx); err != nil {
				t.Fatal(err)
			}
			current := latestRecoveryRecord(t, s)
			want := *prior
			want.EventID = current.Run.Workflow.EventID
			if current.ID == previous.ID || want.EventID == prior.EventID || !reflect.DeepEqual(current.Run.Workflow, &want) ||
				current.Run.GitHubIssue.Claim.Branch != previous.Run.GitHubIssue.Claim.Branch || current.WorkspaceDir != previous.WorkspaceDir ||
				!current.CheckoutComplete || current.AgentAttempts != 1 || current.PriorRunFailures != 1 || current.Failures != 1 || len(f.submissions) != 2 {
				t.Fatalf("automatic retry lost its captured work: %+v, submissions=%d", current, len(f.submissions))
			}
			got := s.withIssueTasks(Snapshot{})
			if len(got.Tasks) != 1 || got.Tasks[0].TaskID != before.Tasks[0].TaskID || len(got.Tasks[0].IssueAttempts) != 2 {
				t.Fatalf("retry changed visible task identity: %+v", got.Tasks)
			}

			// Worker admitted, coordinator has yet to observe its request ID.
			engine = restart()
			if phase == "activation retired" {
				corrupt := filepath.Join(s.IssueClaims.Root, strings.Repeat("c", 32)+".json")
				if err := os.WriteFile(corrupt, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				var syntaxErr *json.SyntaxError
				if err := engine.Tick(ctx); !errors.As(err, &syntaxErr) || !strings.Contains(err.Error(), filepath.Base(corrupt)) {
					t.Fatalf("workflow tick did not report unreadable claim: %v", err)
				}
				if runs, err := engine.Runs(); err != nil || len(runs) != 1 || runs[0].ID != want.EventID ||
					runs[0].Status != "pending_issue" || runs[0].RequestID != "" {
					t.Fatalf("claim read failure changed the pending activation: %+v, %v", runs, err)
				}
				if err := os.Remove(corrupt); err != nil {
					t.Fatal(err)
				}
			}
			if err := engine.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			runs, err := engine.Runs()
			if err != nil || len(runs) != 1 || runs[0].ID != want.EventID || runs[0].RetryOf != prior.EventID ||
				runs[0].RequestID != current.RequestID || runs[0].StartedAt == nil || !runs[0].StartedAt.Equal(started) ||
				!runs[0].Workflow.Merge.Enabled || runs[0].ReviewPolicy().ReviewCycles != 1 || len(f.submissions) != 2 {
				t.Fatalf("restart lost the recovered activation: %+v, submissions=%d, err=%v", runs, len(f.submissions), err)
			}
			const prURL = "https://github.com/acme/repo/pull/42"
			receipt := recoveredWorkflowReview(runs[0].Workflow, prURL)
			receipt.Base, receipt.BaseBranch = "base", "main"
			receipt.Policy.FixPasses, receipt.Policy.Complexity = 1, "easy"
			current.Phase, current.State, current.Outcome = "submitted", "fulfilled", "completed"
			current.PRURL, current.ReviewHead, current.VerifiedAt = prURL, receipt.Head, now
			if err := s.IssueClaims.Save(current); err != nil {
				t.Fatal(err)
			}
			engine.RecordIssueMerge = s.RecordIssueMerge
			merges := 0
			engine.InspectPR = func(context.Context, string, string) (workflow.Item, error) {
				return workflow.Item{Open: merges == 0, Merged: merges > 0, MergedAt: now, ChecksPassed: true, HeadSHA: receipt.Head}, nil
			}
			engine.Merge = func(context.Context, workflow.Run) error { merges++; return nil }
			if err := engine.Complete(want.EventID, workflow.Outcome{Status: "succeeded", PRURL: prURL, ReviewRequired: true, ReviewReceipt: receipt}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := engine.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			}
			merged := latestRecoveryRecord(t, s)
			final := s.withIssueTasks(Snapshot{})
			if merges != 1 || len(f.submissions) != 2 || !merged.PRMergedByApp || !merged.PRMergedAt.Equal(now) {
				t.Fatalf("retry must merge once and persist the receipt: merges=%d, submissions=%d, byApp=%t, mergedAt=%v", merges, len(f.submissions), merged.PRMergedByApp, merged.PRMergedAt)
			}
			if len(final.Tasks) != 1 || final.Tasks[0].TaskID != before.Tasks[0].TaskID ||
				final.Tasks[0].Status != "merged" || final.Tasks[0].PRURL != prURL ||
				final.Tasks[0].HistoryCompletedAt != formatTimeOrEmpty(now) || len(final.Tasks[0].IssueAttempts) != 2 {
				t.Fatalf("merge must complete the original task and retain both attempts: %+v", final.Tasks)
			}
		})
	}
}

func testLabeledIssueDraftVerificationRetry(t *testing.T, outcome string) {
	t.Helper()
	s, f := recoveryServer(t)
	engine := s.Workflows
	doc, err := engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	w := &doc.Workflows[0]
	w.Trigger = workflow.Trigger{Event: "issue.labeled", Value: "ready"}
	w.Merge.Enabled = true
	w.Task.IssueLinkMode = "close"
	if _, err := engine.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	engine.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) {
		return []workflow.Item{{Kind: "issue", Repository: w.Repository, Number: f.issue.Number, URL: f.issue.URL, Open: true, Labels: []string{"ready"}}}, nil
	}
	// Mirror daemon submission: use the request ID persisted in the claim intent.
	submit := func(ctx context.Context, body []byte) (string, error) {
		if _, err := f.submit(ctx, body); err != nil {
			return "", err
		}
		record, err := s.IssueClaims.Load(f.submissions[len(f.submissions)-1].GitHubIssue.Claim.ID)
		if err != nil {
			return "", err
		}
		if record.Run.GitHubIssue.Claim.Attempt > 1 {
			s.Broker.BeginTaskRetry(fmt.Sprintf("task status=queued request_id=%s action=resume_draft_verification", record.RequestID))
		}
		s.Broker.RecordTaskRunConfig(record.RequestID, body)
		return record.RequestID, nil
	}
	s.SubmitLocalPrompt = submit
	engine.Submit = func(ctx context.Context, r workflow.Run) (string, error) {
		run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, r.Workflow.Task.IssueLinkMode)
		run.Workflow = &config.WorkflowRunConfig{ID: r.Workflow.ID, EventID: r.ID, PolicyHash: r.Workflow.ExecutionPolicyHash()}
		return s.SubmitWorkflowRun(ctx, run, submit)
	}
	engine.Status = func(string) workflow.Outcome { return workflow.Outcome{Status: "running"} }
	if err := engine.Tick(t.Context()); err != nil {
		t.Fatal(err)
	}
	missingPrompt := outcome == "stale base without saved prompt"
	refresh := outcome == "stale base" || outcome == "stale head" || outcome == "legacy receipt" || missingPrompt
	workerRefresh := outcome == "worker stale base" || outcome == "worker stale PR metadata" || outcome == "worker ambiguous conflict" || outcome == "worker stale head"
	workerOutcome := outcome
	if refresh {
		workerOutcome = "completed"
	} else if workerRefresh {
		workerOutcome = workflow.OutcomeReviewPending
	}
	previous := completeRecoveryRecord(t, s, workerOutcome, 1)
	if missingPrompt {
		previous.Run.Prompt = " \t"
	}
	previous.PublicationReady, previous.CheckoutComplete = true, true
	previous.PRVerification = "Verify CI and the submitted review on the published head."
	const prURL = "https://github.com/acme/repo/pull/42"
	// Successful routing previously saved a resume URL before verification.
	previous.Run.Workflow.ResumePRURL = prURL
	const verificationFailure = "pr_verification: draft verification did not pass"
	status := "failed"
	if workerOutcome == workflow.OutcomeReviewPending {
		status = workflow.OutcomeReviewPending
		previous.PRURL = prURL
	}
	if outcome == "error" || outcome == workflow.OutcomeReviewPending {
		previous.RunError = verificationFailure
	}
	if workerRefresh {
		previous.Run.Workflow.ResumePRURL = ""
		previous.PriorRunFailures = 1
		failure := app.ErrDraftBaseChanged
		switch outcome {
		case "worker stale PR metadata":
			failure = app.ErrDraftBaseMetadataPending
		case "worker ambiguous conflict":
			failure = app.ErrDraftConflictPending
		case "worker stale head":
			failure = fmt.Errorf("draft head changed after review: %w", app.ErrReviewHeadChanged)
			previous.DraftReviewRefresh = true
		}
		previous.RunError = "pr_verification: " + failure.Error()
	}
	taskOutcome := workflow.Outcome{Status: status, PRURL: prURL, Reason: previous.FailureDetail(), ReviewRequired: true}
	wantVerification := previous.PRVerification
	if refresh {
		previous.PRURL = prURL
		if outcome != "legacy receipt" {
			previous.CompletedPRVerification = previous.PRVerification
		} else {
			wantVerification = "Re-evaluate the issue's acceptance criteria"
		}
		previous.PRVerification = ""
		previous.State = "fulfilled"
		previous.VerifiedAt = time.Now().Add(-time.Hour)
		previous.NextAttemptAt = time.Now().Add(time.Hour)
		s.deferLinkedIssuePRPoll(previous.ID, prURL)
		s.Broker.IngestLog(fmt.Sprintf("task status=completed request_id=%s pr_url=%s", previous.RequestID, prURL))
		taskOutcome.Status = "succeeded"
		taskOutcome.ReviewReceipt = recoveredWorkflowReview(*w, prURL)
		runs, err := engine.Runs()
		if err != nil || len(runs) != 1 {
			t.Fatalf("expected one dispatched workflow: runs=%+v, %v", runs, err)
		}
		execution := runs[0].ReviewPolicy()
		taskOutcome.ReviewReceipt.Policy.FixPasses = execution.ReviewCycles
		taskOutcome.ReviewReceipt.Policy.Complexity = execution.ReviewAgent.Complexity
		if outcome != "legacy receipt" {
			taskOutcome.ReviewReceipt.Base, taskOutcome.ReviewReceipt.BaseBranch = "old-base", "main"
		}
		if outcome == "stale base" || missingPrompt {
			engine.CheckReviewBase = func(context.Context, githubutil.ReviewReceipt) error {
				return githubutil.ErrReviewBaseChanged
			}
		}
	} else {
		s.Broker.IngestLog(fmt.Sprintf("task status=error request_id=%s exit_code=1 err=verification-failed", previous.RequestID))
	}
	if err := s.IssueClaims.Save(previous); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", previous.Run.GitHubIssue.Claim.Branch, "main")
	f.closingPRURL = prURL
	if err := engine.Complete(previous.Run.Workflow.EventID, taskOutcome); err != nil {
		t.Fatal(err)
	}
	merges := 0
	head := "reviewed-head"
	if outcome == "stale head" {
		head = "new-head"
	}
	engine.InspectPR = func(context.Context, string, string) (workflow.Item, error) {
		return workflow.Item{Open: true, ChecksPassed: true, HeadSHA: head}, nil
	}
	engine.Merge = func(context.Context, workflow.Run) error { merges++; return nil }
	if err := engine.Tick(t.Context()); err != nil || merges != 0 {
		t.Fatalf("workflow advanced after failed verification: merges=%d, %v", merges, err)
	}
	if refresh {
		runs, err := engine.Runs()
		if err != nil || len(runs) != 1 || runs[0].Outcome == nil || !runs[0].Outcome.DraftReviewRefresh {
			t.Fatalf("coordinator did not request a refresh: runs=%+v, %v", runs, err)
		}
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if missingPrompt {
		if err := engine.Tick(t.Context()); err != nil {
			t.Fatal(err)
		}
		current := latestRecoveryRecord(t, s)
		if current.ID != previous.ID || current.RequestID != previous.RequestID || current.PRURL != prURL ||
			current.State != "blocked" || current.Error != errIssueRetryMissingPrompt.Error() ||
			!current.NextAttemptAt.IsZero() || len(f.submissions) != 1 || merges != 0 {
			t.Fatalf("invalid draft refresh resumed: state=%q error=%q submissions=%d merges=%d", current.State, current.Error, len(f.submissions), merges)
		}
		runs, err := engine.Runs()
		if err != nil || len(runs) != 1 || runs[0].Status != "failed" || runs[0].Reason != current.Error ||
			runs[0].LinkedPRURL() != prURL || runs[0].Outcome == nil || runs[0].Outcome.Status == workflow.OutcomeReviewPending {
			t.Fatalf("invalid draft refresh remains active in the journal: %+v, %v", runs, err)
		}
		f.prs = recoveryPR("closed", `"2026-06-01T15:00:00Z"`, previous.Run.GitHubIssue.Claim.Branch, "main")
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
		runs, err = engine.Runs()
		if err != nil || len(runs) != 0 || !latestRecoveryRecord(t, s).PRMerged() {
			t.Fatalf("observed merge did not supersede failed review retry: %+v, %v", runs, err)
		}
		return
	}
	if !refresh {
		if current := latestRecoveryRecord(t, s); current.State != "retry_wait" {
			t.Fatalf("draft alone fulfilled the issue: %s", current.State)
		}
		expireIssueRetry(t, s, previous.ID)
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	current := latestRecoveryRecord(t, s)
	prior, retry := previous.Run.Workflow, current.Run.Workflow
	if len(f.submissions) != 2 || current.RequestID != previous.RequestID || !strings.Contains(current.PRVerification, wantVerification) || !current.PublicationReady ||
		current.Run.GitHubIssue.Claim.Branch != previous.Run.GitHubIssue.Claim.Branch || current.AgentAttempts != 1 ||
		retry.ID != prior.ID || retry.PolicyHash != prior.PolicyHash || retry.EventID == prior.EventID || current.PRURL != prURL {
		t.Fatalf("verification retry lost its accepted work or workflow policy: %+v", current)
	}
	retained, err := s.IssueClaims.Load(previous.ID)
	if refresh {
		if err != nil || !isDraftReviewRefresh(retained) || retry.ResumePRURL != prURL ||
			current.PriorRunFailures != previous.PriorRunFailures || !retained.VerifiedAt.IsZero() {
			t.Fatalf("review refresh did not invalidate the prior attempt and retry immediately: %+v, %v", retained, err)
		}
	} else if err != nil || retained.Outcome != previous.Outcome || retained.RunError != previous.RunError || current.PriorRunFailures != issueRunFailures(retained) {
		t.Fatalf("verification retry lost the prior attempt outcome: %+v, %v", retained, err)
	}
	if workerRefresh && (retry.ResumePRURL != prURL || current.PriorRunFailures != previous.PriorRunFailures) {
		t.Fatalf("draft evidence retry lost the published PR or charged a new run failure: %+v", current)
	}
	if tasks := s.Broker.TaskList(); len(tasks) != 1 || tasks[0].RequestID != previous.RequestID ||
		tasks[0].Status != "pending" || tasks[0].Error != "" || tasks[0].ExitCode != 0 {
		t.Fatalf("retry should queue the original task without its previous error: %+v", tasks)
	}
	runs, err := engine.Runs()
	if err != nil || len(runs) != 1 || runs[0].ID != retry.EventID || runs[0].RetryOf != prior.EventID {
		t.Fatalf("retry workflow journal = %+v, %v", runs, err)
	}
	engine.Reconcile = func(id string) (string, error) {
		if id == retry.EventID {
			return current.RequestID, nil
		}
		return "", nil
	}
	engine.CheckReviewBase = nil
	receipt := recoveredWorkflowReview(*w, prURL)
	receipt.Head = head
	receipt.Base, receipt.BaseBranch = "current-base", "main"
	if err := engine.Complete(retry.EventID, workflow.Outcome{Status: "succeeded", PRURL: prURL, ReviewRequired: true, ReviewReceipt: receipt}); err != nil {
		t.Fatal(err)
	}
	if err := engine.Tick(t.Context()); err != nil || merges != 1 {
		t.Fatalf("verified retry did not reach the original merge policy: merges=%d, %v", merges, err)
	}
}

func expireIssueRetry(t *testing.T, s Server, id string) {
	t.Helper()
	if err := s.IssueClaims.Update(id, func(record *localruntime.IssueClaimRecord) error {
		record.NextAttemptAt = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestManualIssueReviewRecoveryRetainsDefaultExecution(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	s.Workflows.Enabled = func() bool { return false }
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.Workflows = nil
	doc.DefaultExecution.ReviewCycles = 10
	doc.DefaultExecution.ReviewAgent.Complexity = "easy"
	doc, err = s.Workflows.Store.Save(doc)
	if err != nil {
		t.Fatal(err)
	}
	s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
		if _, err := f.submit(ctx, body); err != nil {
			return "", err
		}
		run := f.submissions[len(f.submissions)-1]
		record, err := s.IssueClaims.Load(run.GitHubIssue.Claim.ID)
		if err != nil {
			return "", err
		}
		if run.GitHubIssue.Claim.Attempt > 1 {
			s.Broker.BeginTaskRetry(fmt.Sprintf("task status=queued request_id=%s action=resume_draft_verification", record.RequestID))
		}
		s.Broker.RecordTaskRunConfig(record.RequestID, body)
		return record.RequestID, nil
	}
	run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, "reference")
	raw, err := json.Marshal(run)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.submitInputWorkflow(t.Context(), raw, "prompt", s.SubmitLocalPrompt)
	if err != nil {
		t.Fatal(err)
	}
	before := completeRecoveryRecord(t, s, workflow.OutcomeReviewPending, 1)
	task, ok := s.Broker.Task(id)
	want := TaskReviewPolicy{Name: "Default execution", FixPasses: 10, Complexity: "easy"}
	if !before.Run.Workflow.IsDefaultExecution() || !ok || task.WorkflowTriggered || task.ReviewPolicy != want {
		t.Fatalf("manual claim = %+v, task = %+v", before.Run.Workflow, task)
	}
	legacyID := issueTaskID(before.Run.GitHubIssue, nil)
	const prURL = "https://github.com/acme/repo/pull/42"
	before.PRURL = prURL
	before.NextAttemptAt = time.Now().Add(-time.Minute)
	if err := s.IssueClaims.Save(before); err != nil {
		t.Fatal(err)
	}
	s.Broker.IngestLog(fmt.Sprintf("task status=error request_id=%s pr_url=%s err=%q", id, prURL, "review pending"))
	doc.DefaultExecution.ReviewCycles = 2
	doc.DefaultExecution.ReviewAgent.Complexity = "advanced"
	if _, err := s.Workflows.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", before.Run.GitHubIssue.Claim.Branch, "main")
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	after := latestRecoveryRecord(t, s)
	expected := *before.Run.Workflow
	expected.ResumePRURL = prURL
	if len(f.submissions) != 2 || after.RequestID != id || !reflect.DeepEqual(after.Run.Workflow, &expected) ||
		after.Run.GitHubIssue.Claim.Branch != before.Run.GitHubIssue.Claim.Branch {
		t.Fatalf("retry did not retain task, policy, branch, and PR: %+v", after)
	}
	tasks := s.Broker.TaskList()
	if len(tasks) != 1 || tasks[0].RequestID != id || tasks[0].Status != "pending" || tasks[0].ReviewPolicy != want {
		t.Fatalf("retry did not reuse the visible task: %+v", tasks)
	}
	tasks = s.snapshot().Tasks
	if len(tasks) != 1 || tasks[0].TaskID != legacyID || tasks[0].WorkflowTriggered || tasks[0].WorkflowID != "" ||
		tasks[0].ReviewPolicy != want || len(tasks[0].IssueAttempts) != 2 {
		t.Fatalf("issue snapshot did not retain manual task identity, policy, and attempts: %+v", tasks)
	}
	s.Broker = NewBroker()
	tasks = s.snapshot().Tasks
	if len(tasks) != 1 || tasks[0].TaskID != legacyID || !tasks[0].HistoryOnly || tasks[0].ReviewPolicy != want {
		t.Fatalf("restored issue snapshot did not retain manual task identity and policy: %+v", tasks)
	}
}

func TestIssueRecoveryDefersCleanupAfterLabelAdmissionRateLimit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	retryAt := time.Now().UTC().Truncate(time.Second).Add(2 * time.Hour)
	requests := 0
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		requests++
		if strings.Contains(strings.Join(cmd.Args, " "), "--method POST repos/acme/repo/issues/17/labels") {
			return execx.Result{Stdout: "HTTP/2.0 429 Too Many Requests\r\nRetry-After: " + retryAt.Format(http.TimeFormat) + "\r\n\r\n"}, errors.New("rate limited")
		}
		return f.Run(ctx, cmd)
	})
	reconcileOrAdmitTestIssue(ctx, s)
	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	waiting := latestRecoveryRecord(t, s)
	before := requests
	if err := s.ReconcileIssueWork(ctx); err != nil || requests != before {
		t.Fatalf("reconciliation called GitHub before Retry-After: requests=%d, error=%v", requests-before, err)
	}
	if !waiting.UnlockPending || !waiting.NextAttemptAt.Equal(retryAt) || !waiting.NextUnlockAt.Equal(retryAt) ||
		waiting.UnlockFailures != 0 || len(f.submissions) != 0 {
		t.Fatalf("label admission did not persist both deadlines: %+v", waiting)
	}
}

func TestIssueRecoveryHonorsLabelCleanupRetryAfter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	dispatches := 0
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
		dispatches++
		return "", errors.New("temporary dispatch failure")
	}
	reconcileOrAdmitTestIssue(ctx, s)
	waiting := latestRecoveryRecord(t, s)
	if !waiting.UnlockPending || !waiting.NextAttemptAt.After(time.Now()) {
		t.Fatalf("failed admission did not leave a label and dispatch cooldown: %+v", waiting)
	}
	requests := 0
	rateLimited := errors.New("rate limited")
	retryAt := time.Now().UTC().Truncate(time.Second).Add(2 * time.Hour)
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		requests++
		if strings.Contains(strings.Join(cmd.Args, " "), "--method DELETE") {
			return execx.Result{Stdout: "HTTP/2.0 429 Too Many Requests\r\nRetry-After: " + retryAt.Format(http.TimeFormat) + "\r\n\r\n"}, rateLimited
		}
		return f.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(ctx); !errors.Is(err, rateLimited) {
		t.Fatalf("label cleanup should run during dispatch cooldown, got %v", err)
	}
	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	got := latestRecoveryRecord(t, s)
	if !got.UnlockPending || !got.NextUnlockAt.Equal(retryAt) || got.UnlockFailures != waiting.UnlockFailures ||
		!got.NextAttemptAt.Equal(waiting.NextAttemptAt) || got.Failures != waiting.Failures || got.UnlockError == "" || got.Error != waiting.Error {
		t.Fatalf("cleanup failure changed dispatch backoff or lost Retry-After: %+v", got)
	}
	if err := s.IssueClaims.Update(waiting.ID, func(r *localruntime.IssueClaimRecord) error {
		r.NextAttemptAt = time.Time{}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
	var status struct {
		Claims []struct {
			ID            string
			NextAttemptAt time.Time
			NextUnlockAt  time.Time
			UnlockPending bool
			UnlockError   string
		}
	}
	if response.Code != http.StatusOK {
		t.Fatalf("automation status = %d: %s", response.Code, response.Body.String())
	}
	if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if len(status.Claims) != 1 || status.Claims[0].ID != waiting.ID || !status.Claims[0].NextAttemptAt.IsZero() ||
		!status.Claims[0].UnlockPending || status.Claims[0].UnlockError != got.UnlockError || !status.Claims[0].NextUnlockAt.Equal(retryAt) {
		t.Fatalf("automation status omitted independent cleanup deadline: %s", response.Body.String())
	}
	before := requests
	if err := s.ReconcileIssueWork(ctx); err != nil || requests != before {
		t.Fatalf("reconciliation called GitHub during cleanup cooldown: requests=%d, error=%v", requests-before, err)
	}
	if err := s.IssueClaims.Update(waiting.ID, func(r *localruntime.IssueClaimRecord) error {
		r.NextUnlockAt = time.Now().Add(-time.Second)
		r.NextAttemptAt = waiting.NextAttemptAt
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.GitHubCooldown.Now = func() time.Time { return retryAt }
	s.GitHubIssueRunner = f
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	got = latestRecoveryRecord(t, s)
	if got.UnlockPending || got.LabelAdded || !got.NextUnlockAt.IsZero() || got.UnlockFailures != 0 || got.UnlockError != "" || f.deletes != 1 || dispatches != 1 {
		t.Fatalf("due cleanup did not clear label and backoff: %+v deletes=%d dispatches=%d", got, f.deletes, dispatches)
	}
}

func TestIssueRecoveryBacksOffRepeatedFailuresWithoutAgentAttempts(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	s.IssueRecovery.MaxAttempts = 6 // Exercise the full backoff curve within an explicit budget.
	reconcileOrAdmitTestIssue(ctx, s)
	for i, seconds := range []int{60, 300, 1500, 3600, 3600} {
		// Preflight or publication can fail without starting another agent.
		record := completeRecoveryRecord(t, s, "error", 0)
		before := time.Now()
		if err := s.ReconcileIssueWork(ctx); err != nil {
			t.Fatal(err)
		}
		after := time.Now()
		waiting := latestRecoveryRecord(t, s)
		delay := time.Duration(seconds) * time.Second
		maxDelay := min(delay+delay/5, time.Hour)
		if waiting.State != "retry_wait" || waiting.ID != record.ID || issueRunFailures(waiting) != i+1 ||
			waiting.NextAttemptAt.Before(before.Add(delay)) || waiting.NextAttemptAt.After(after.Add(maxDelay)) {
			t.Fatalf("failure %d: state=%s count=%d retry=%v, want delay %v", i+1, waiting.State, issueRunFailures(waiting), waiting.NextAttemptAt, delay)
		}
		s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
		if err := s.ReconcileIssueWork(ctx); err != nil || len(f.submissions) != i+1 {
			t.Fatalf("retried before deadline: submissions=%d, error=%v", len(f.submissions), err)
		}
		if got := latestRecoveryRecord(t, s); !got.NextAttemptAt.Equal(waiting.NextAttemptAt) || issueRunFailures(got) != i+1 {
			t.Fatalf("waiting changed deadline or counted the same run twice: %+v", got)
		}
		expireIssueRetry(t, s, record.ID)
		if err := s.ReconcileIssueWork(ctx); err != nil || len(f.submissions) != i+2 {
			t.Fatalf("due retry: submissions=%d, error=%v", len(f.submissions), err)
		}
	}

	completeRecoveryRecord(t, s, "error", 0)
	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "fulfilled" || issueRunFailures(got) != 0 || !got.NextAttemptAt.IsZero() || len(f.submissions) != 6 {
		t.Fatalf("verified PR did not end retries: state=%s failures=%d deadline=%v submissions=%d", got.State, issueRunFailures(got), got.NextAttemptAt, len(f.submissions))
	}
}

func TestIssueRecoveryBacksOffFailedSuccessorAdmission(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	previous := completeRecoveryRecord(t, s, "error", 0)
	expireIssueRetry(t, s, previous.ID)
	dispatchErr := errors.New("temporary dispatch failure")
	calls := 0
	s.SubmitLocalPrompt = func(context.Context, []byte) (string, error) {
		calls++
		return "", dispatchErr
	}
	for failures := 1; failures <= 2; failures++ {
		before := time.Now()
		if err := s.ReconcileIssueWork(ctx); !errors.Is(err, dispatchErr) {
			t.Fatalf("expected dispatch failure, got %v", err)
		}
		got := latestRecoveryRecord(t, s)
		if got.ID == previous.ID || got.State != "retry_wait" || got.Failures != failures || issueRunFailures(got) != 1 {
			t.Fatalf("cooldown missing on successor: %+v", got)
		}
		wantDelay := s.IssueRecovery.Defaults().RetryDelay(got.ID, 1+failures)
		if got.NextAttemptAt.Before(before.Add(wantDelay)) || got.NextAttemptAt.After(time.Now().Add(wantDelay)) {
			t.Fatalf("mixed run/admission failures did not increase delay: %+v", got)
		}
		response := httptest.NewRecorder()
		s.handleIssueAutomationStatus(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
		var status struct {
			Claims []struct {
				ID               string
				RunFailures      int
				RecoveryFailures int
				NextAttemptAt    time.Time
			}
		}
		if err := json.Unmarshal(response.Body.Bytes(), &status); err != nil {
			t.Fatal(err)
		}
		matched := false
		for _, claim := range status.Claims {
			if claim.ID == got.ID {
				matched = claim.RunFailures == 1 && claim.RecoveryFailures == failures && claim.NextAttemptAt.Equal(got.NextAttemptAt)
			}
		}
		if !matched {
			t.Fatal("automation status omitted the successor's counts or deadline")
		}
		if err := s.ReconcileIssueWork(ctx); err != nil || calls != failures || len(f.submissions) != 1 {
			t.Fatalf("cooling claim dispatched: calls=%d, submissions=%d, error=%v", calls, len(f.submissions), err)
		}
		unlocked := latestRecoveryRecord(t, s)
		if unlocked.LabelAdded || unlocked.UnlockPending || githubIssueHasAnyLabel(f.issue, []string{got.Run.GitHubIssue.Claim.ExclusionLabel}) {
			t.Fatal("failed dispatch kept its exclusion label during backoff")
		}
		if !unlocked.NextAttemptAt.Equal(got.NextAttemptAt) || !unlocked.NextAttemptAt.After(time.Now()) || unlocked.Failures != failures {
			t.Fatalf("unlock changed the dispatch cooldown: deadline=%v failures=%d", unlocked.NextAttemptAt, unlocked.Failures)
		}
		expireIssueRetry(t, s, got.ID)
	}
	s.SubmitLocalPrompt = f.submit
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	record := completeRecoveryRecord(t, s, "error", 0)
	expireIssueRetry(t, s, record.ID)
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	successor := latestRecoveryRecord(t, s)
	if successor.Failures != 2 || issueRunFailures(successor) != 2 || issueRetryFailures(successor) != 4 {
		t.Fatalf("successor lost mixed failure streak: %+v", successor)
	}
}

func TestLegacyIssueClaimRequiresExplicitRetry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	engine := s.Workflows
	s.Workflows = nil
	reconcileOrAdmitTestIssue(ctx, s)
	s.Workflows = engine
	record := completeRecoveryRecord(t, s, "error", 1)
	settings, _ := s.ReviewSettingsStatus(ctx)
	settings.GitHubIssueRepositories = localruntime.GitHubIssueRepositories{
		"acme/repo": {AutoStart: true, ExclusionLabel: "agent_00-in-progress"},
	}
	s.ReviewSettingsStatus = func(context.Context) (ReviewSettingsState, error) { return settings, nil }
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	blocked := latestRecoveryRecord(t, s)
	if blocked.State != "blocked" || blocked.Error != "automatic issue retry requires an enabled workflow" || blocked.UnlockPending || len(f.submissions) != 1 {
		t.Fatalf("legacy claim did not finish cleanup and block retry: %+v", blocked)
	}
	response := retryIssue(t, s, record.ID, true)
	if response.Code != 202 || len(f.submissions) != 2 {
		t.Fatalf("explicit retry = %d %s", response.Code, response.Body.String())
	}
}

func TestIssueRecoveryUsesWorkflowExclusionLabel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "error", 1)
	const exclusion = localruntime.DefaultGitHubIssueExclusionLabel
	// Retrying a workflow continues to work when the Issues view is disabled.
	s.ReviewSettingsStatus = func(context.Context) (ReviewSettingsState, error) {
		return ReviewSettingsState{}, nil
	}
	record.LabelAdded = false
	record.UnlockPending = false
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.issue.Labels = []GitHubIssueLabel{{Name: exclusion}}
	makeRetryDue := func() {
		t.Helper()
		if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
			r.NextAttemptAt = time.Now().Add(-time.Second)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	makeRetryDue()
	if err := s.ReconcileIssueWork(ctx); err == nil || !strings.Contains(err.Error(), "issue was excluded after its worker stopped") {
		t.Fatalf("reconcile with current exclusion label = %v", err)
	}
	if len(f.submissions) != 1 || f.deletes != 0 || !githubIssueHasAnyLabel(f.issue, []string{exclusion}) {
		t.Fatalf("expected workflow exclusion label to be preserved: submissions=%d deletes=%d labels=%v", len(f.submissions), f.deletes, f.issue.Labels)
	}
	for i, label := range f.issue.Labels {
		if label.Name == exclusion {
			f.issue.Labels = append(f.issue.Labels[:i], f.issue.Labels[i+1:]...)
			break
		}
	}
	makeRetryDue()
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if len(f.submissions) != 2 || f.submissions[1].GitHubIssue.Claim.ExclusionLabel != exclusion {
		t.Fatalf("retry did not claim with current exclusion label: submissions=%d", len(f.submissions))
	}
}

func TestIssueRecoveryBudgetStopAndNoChangeDoNotRerun(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"error", "stopped", "no_changes"} {
		t.Run(outcome, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(context.Background(), s)
			completeRecoveryRecord(t, s, outcome, 3)
			for range 2 {
				if err := s.ReconcileIssueWork(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if len(f.submissions) != 1 || latestRecoveryRecord(t, s).State != "blocked" {
				t.Fatal("blocked issue reran")
			}
		})
	}
}

func TestIssueRecoveryRetainsExhaustedDraftReviewAcrossRestart(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"review hold", "legacy retry_wait", "legacy blocked", "legacy worker wait"} {
		t.Run(state, func(t *testing.T) {
			ctx := t.Context()
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(ctx, s)
			record := completeRecoveryRecord(t, s, "error", 1)
			const prURL = "https://github.com/acme/repo/pull/42"
			const detail = `review: post-task review findings remain after exhausting 1 fix pass(es); see submitted review 2 on head repaired-head for 1 finding(s). First finding: "Incorrect output". Pull request remains in draft for human review`
			record.PRURL, record.RunError, record.Error = prURL, detail, detail
			record.PRVerification = "Verify the reviewed head"
			record.State, record.Outcome = "blocked", workflow.OutcomeReviewPending
			record.Incident = localruntime.IssueIncidentReviewFixBudget
			switch state {
			case "review hold":
				record.ProcessUncertain = true
			case "legacy worker wait":
				record.State = "waiting_for_worker"
				record.Error = "worker descendants may still be running; issue remains locked"
				record.FirstFailureAt = time.Now().Add(-2 * localruntime.TaskExecutionLimit)
			default:
				record.Incident = "missing_pr"
				record.NextAttemptAt = time.Now().Add(-time.Hour)
				record.FirstFailureAt = time.Now().Add(-2 * localruntime.TaskExecutionLimit)
				if state == "legacy retry_wait" {
					record.State = "retry_wait"
					record.Outcome = "error"
				} else {
					record.Error = "workflow retry budget exhausted; explicit retry or deployed fix required"
					record.PriorRunFailures = 2
				}
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			branch := record.Run.GitHubIssue.Claim.Branch
			f.prs = strings.Replace(recoveryPR("open", "null", branch, "main"), `"state":"open"`, `"state":"open","draft":true`, 1)
			f.closingPRURL = prURL
			assertHeld := func(s Server, cleanupPending bool) {
				t.Helper()
				if err := s.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
				got := latestRecoveryRecord(t, s)
				if got.ID != record.ID || got.RequestID != record.RequestID || got.PRURL != prURL ||
					got.State != "blocked" || got.Outcome != workflow.OutcomeReviewPending || got.Error != detail || got.RunError != detail ||
					got.Incident != localruntime.IssueIncidentReviewFixBudget || got.AgentAttempts != 1 ||
					issueRunFailures(got) != record.PriorRunFailures || got.Failures != record.Failures ||
					!got.NextAttemptAt.IsZero() || got.UnlockPending != cleanupPending || got.LabelAdded != cleanupPending || got.PRVerification != record.PRVerification ||
					len(f.submissions) != 1 {
					t.Fatalf("scheduler changed the review hold: %+v, submissions=%d", got, len(f.submissions))
				}
				response := httptest.NewRecorder()
				s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
				encodedDetail, err := json.Marshal(detail)
				if err != nil {
					t.Fatal(err)
				}
				workerAlive := `"workerAlive":false`
				if cleanupPending {
					workerAlive = `"workerAlive":"unknown"`
				}
				for _, field := range []string{`"phase":"blocked"`, `"incident":"review_fix_budget_exhausted"`,
					`"prUrl":"` + prURL + `"`, `"error":` + string(encodedDetail), `"agentAttempts":1`, workerAlive} {
					if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), field) {
						t.Fatalf("automation status missing %s: %d %s", field, response.Code, response.Body.String())
					}
				}
			}
			assertHeld(s, record.ProcessUncertain)
			restarted := NewServer("", NewBroker())
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
			restarted.IssueRecovery = s.IssueRecovery
			restarted.Workflows = s.Workflows
			restarted.GitHubIssueRunner = s.GitHubIssueRunner
			// The daemon uses the request ID already persisted with the retry intent.
			restarted.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
				if _, err := f.submit(ctx, body); err != nil {
					return "", err
				}
				id := f.submissions[len(f.submissions)-1].GitHubIssue.Claim.ID
				next, err := restarted.IssueClaims.Load(id)
				return next.RequestID, err
			}
			restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
			assertHeld(restarted, record.ProcessUncertain)
			if record.ProcessUncertain {
				if f.deletes != 0 {
					t.Fatal("label cleanup ran before worker termination was confirmed")
				}
				if err := restarted.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
					r.ProcessUncertain = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			assertHeld(restarted, false)
			if state == "review hold" {
				if f.deletes != 1 {
					t.Fatalf("label removals after worker termination = %d, want 1", f.deletes)
				}
				if response := retryIssue(t, restarted, record.ID, true); response.Code != http.StatusAccepted {
					t.Fatalf("explicit recovery rejected: %d %s", response.Code, response.Body.String())
				}
				next := latestRecoveryRecord(t, restarted)
				if next.RequestID != record.RequestID || next.PRURL != prURL || next.PRVerification != record.PRVerification ||
					next.Run.GitHubIssue.Claim.Branch != branch || len(f.submissions) != 2 {
					t.Fatalf("explicit recovery lost the retained draft or task: %+v", next)
				}
			}
		})
	}
}

func TestIssueRecoveryBoundsFailuresBeforeAgentStarts(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	record := completeRecoveryRecord(t, s, "error", 0)
	record.PriorRunFailures = 2
	record.RunError = "workflow: write access check failed"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.ReconcileIssueWork(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if len(f.submissions) != 1 || got.State != "blocked" || !strings.Contains(got.Error, "workflow retry budget exhausted") {
		t.Fatalf("pre-agent failures escaped budget: submissions=%d state=%s error=%s", len(f.submissions), got.State, got.Error)
	}
	// Explicit recovery starts a fresh budget after the operator fixes the cause.
	if response := retryIssue(t, s, got.ID, true); response.Code != http.StatusAccepted {
		t.Fatalf("explicit recovery rejected: %d %s", response.Code, response.Body.String())
	}
	if next := latestRecoveryRecord(t, s); next.PriorRunFailures != 0 || len(f.submissions) != 2 {
		t.Fatal("explicit recovery did not reset the workflow budget")
	}
}

func TestIssueRecoveryBlocksReservedBranchConflictsAcrossRestart(t *testing.T) {
	// Run real Git subprocesses before parallel lock tests. Forked children
	// can briefly inherit worker-lock descriptors before exec.
	for _, name := range []string{"legacy rename rejection", "checkout conflict", "missing remote ref"} {
		t.Run(name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(context.Background(), s)
			record := completeRecoveryRecord(t, s, "error", 0)
			record.State = "retry_wait"
			record.NextAttemptAt = time.Now().Add(-time.Minute)
			switch name {
			case "legacy rename rejection":
				record.RunError = "workflow: reserved issue branch cannot be renamed; explicit recovery is required"
				record.NextAttemptAt = time.Now().Add(time.Hour)
				// Legacy conflicts must stop even if a matching PR is open.
				f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
				record.WorkspaceDir = t.TempDir()
			case "checkout conflict":
				record.Incident = localruntime.IssueIncidentBranchRecovery
				record.RunError = "git: reserved issue branch recovery required: preserve work at the current HEAD, then use Recover / retry"
			case "missing remote ref":
				// Development links can still report the old reserved branch.
				s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if strings.Contains(strings.Join(cmd.Args, " "), "/git/matching-refs/heads/") {
						return execx.Result{Stdout: `[{"ref":"refs/heads/agent00-issue-170"}]`}, nil
					}
					return f.Run(ctx, cmd)
				})
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			err := s.ReconcileIssueWork(context.Background())
			if err != nil && !errors.Is(err, app.ErrIssueBranchRecovery) {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if got.ID != record.ID || got.State != "blocked" || got.Incident != localruntime.IssueIncidentBranchRecovery ||
				got.UnlockPending || !got.NextAttemptAt.IsZero() || got.RunError != record.RunError ||
				!strings.Contains(got.Error, "Recover / retry") || len(f.submissions) != 1 {
				t.Fatalf("branch conflict was not blocked on the same attempt: %+v, submissions=%d", got, len(f.submissions))
			}
			restarted := NewServer("", NewBroker())
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
			restarted.IssueRecovery = s.IssueRecovery
			restarted.Workflows = s.Workflows
			restarted.GitHubIssueRunner = s.GitHubIssueRunner
			restarted.SubmitLocalPrompt = s.SubmitLocalPrompt
			restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
			s = restarted
			calls := f.calls
			for range 3 {
				if err := s.ReconcileIssueWork(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			if f.calls != calls || len(f.submissions) != 1 {
				t.Fatalf("blocked attempt polled or dispatched after restart: calls=%d, submissions=%d", f.calls-calls, len(f.submissions))
			}
			if name == "legacy rename rejection" {
				branch := got.Run.GitHubIssue.Claim.Branch
				git, head := initRecoveryCheckout(t, got.WorkspaceDir, branch)
				dir := filepath.Join(got.WorkspaceDir, "repo")
				assertBlocked := func(want string) {
					t.Helper()
					response := retryIssue(t, s, got.ID, true)
					current := latestRecoveryRecord(t, s)
					if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), want) ||
						current.ID != got.ID || current.State != "blocked" || current.PRURL != "" || len(f.submissions) != 1 {
						t.Fatalf("retry status=%d body=%s state=%s PR=%q submissions=%d", response.Code, response.Body.String(), current.State, current.PRURL, len(f.submissions))
					}
				}
				f.prs = `[]`
				git("branch", "-m", "renamed")
				git("branch", branch)
				assertBlocked("in the saved workspace")
				if got := git("branch", "--show-current"); got != "renamed" {
					t.Fatalf("recovery changed the checked-out branch to %q", got)
				}
				git("switch", branch)
				f.prs = recoveryPR("closed", "null", branch, "main")
				assertBlocked("reopen the existing pull request")
				f.prs = recoveryPR("open", "null", branch, "main")
				assertBlocked("publish them on")
				f.prs = strings.Replace(f.prs, `"sha":"existing-commits"`, `"sha":"`+head+`"`, 1)
				assertBlocked("publish them on") // The remote reserved ref still points elsewhere.
				s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "/git/ref/heads/"+branch) {
						return execx.Result{Stdout: `{"object":{"sha":"` + head + `"}}`}, nil
					}
					return f.Run(ctx, cmd)
				})
				pending := filepath.Join(dir, "pending.txt")
				if err := os.WriteFile(pending, []byte("unpublished work"), 0600); err != nil {
					t.Fatal(err)
				}
				assertBlocked("publish them on")
				if err := os.Remove(pending); err != nil {
					t.Fatal(err)
				}
				if response := retryIssue(t, s, got.ID, true); response.Code != http.StatusOK ||
					!strings.Contains(response.Body.String(), `"prUrl":"https://github.com/acme/repo/pull/42"`) ||
					strings.Contains(response.Body.String(), "request_id") {
					t.Fatalf("retry after reopening PR: status=%d, body=%s", response.Code, response.Body.String())
				}
				if verified := latestRecoveryRecord(t, s); verified.ID != got.ID || verified.State != "fulfilled" ||
					verified.PRURL == "" || len(f.submissions) != 1 {
					t.Fatalf("reopened PR did not fulfill the same attempt: %+v, submissions=%d", verified, len(f.submissions))
				}
				return
			}
			if name == "missing remote ref" {
				if response := retryIssue(t, s, got.ID, true); response.Code != http.StatusConflict {
					t.Fatalf("retry while ref is missing: status=%d, body=%s", response.Code, response.Body.String())
				}
				s.GitHubIssueRunner = f
			}
			if response := retryIssue(t, s, got.ID, true); response.Code != http.StatusAccepted || len(f.submissions) != 2 {
				t.Fatalf("explicit retry: status=%d, body=%s, submissions=%d", response.Code, response.Body.String(), len(f.submissions))
			}
		})
	}
}

func TestIssueRecoveryVerifiesReopenedPRBeforeCheckout(t *testing.T) {
	t.Parallel()
	t.Run("no pending verification", func(t *testing.T) {
		testIssueRecoveryCorrectedPR(t, "", "closed", "main", "reopen")
	})
	t.Run("pending verification", func(t *testing.T) {
		testIssueRecoveryCorrectedPR(t, "Verify CI on the published head.", "closed", "main", "reopen")
	})
	t.Run("retargeted PR", func(t *testing.T) {
		testIssueRecoveryCorrectedPR(t, "", "open", "other", "retarget")
	})
}

func testIssueRecoveryCorrectedPR(t *testing.T, verification, blockedState, blockedBase, action string) {
	t.Helper()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 0)
	record.Incident = localruntime.IssueIncidentBranchRecovery
	record.ExitCode = app.ExitClone
	record.PRVerification = verification
	record.WorkspaceDir = t.TempDir()
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.PRRecoveryBlocker = action + " the existing pull request before using Recover / retry"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	branch := record.Run.GitHubIssue.Claim.Branch
	f.prs = recoveryPR(blockedState, "null", branch, blockedBase)
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), action+" the existing pull request") {
		t.Fatalf("blocked PR: status=%d body=%s", response.Code, response.Body.String())
	}
	f.prs = recoveryPR("open", "null", branch, "main")
	openPR := f.prs
	f.prs = strings.Replace(openPR, "existing-commits", "different-commits", 1)
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusConflict ||
		!strings.Contains(response.Body.String(), "reconcile the remote ref") {
		t.Fatalf("PR head mismatch: status=%d body=%s", response.Code, response.Body.String())
	}
	f.prs = openPR
	response := retryIssue(t, s, record.ID, true)
	previous, err := s.IssueClaims.Load(record.ID)
	if err != nil || previous.PRRecoveryBlocker != "" {
		t.Fatalf("explicit recovery retained obsolete PR blocker: blocker=%q err=%v", previous.PRRecoveryBlocker, err)
	}
	if tasks := s.snapshot().Tasks; len(tasks) != 1 || tasks[0].IssuePRRecoveryBlocker != "" {
		t.Fatalf("task card still exposes an obsolete PR blocker: %+v", tasks)
	}
	if verification != "" {
		got := latestRecoveryRecord(t, s)
		if response.Code != http.StatusAccepted || len(f.submissions) != 2 || got.ID == record.ID ||
			got.PRVerification != verification || got.State == "fulfilled" {
			t.Fatalf("reopened PR needs verification: status=%d body=%s record=%+v", response.Code, response.Body.String(), got)
		}
		return
	}
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"prUrl":"https://github.com/acme/repo/pull/42"`) {
		t.Fatalf("reopened PR: status=%d body=%s", response.Code, response.Body.String())
	}
	if got := latestRecoveryRecord(t, s); got.ID != record.ID || got.State != "fulfilled" || len(f.submissions) != 1 {
		t.Fatalf("expected original attempt fulfilled: claim=%s state=%s submissions=%d", got.ID, got.State, len(f.submissions))
	}
}

func TestIssueRecoveryCleansUpLabelWhenAdmissionIsBlocked(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"missing ref during admission", "missing ref after restart", "closed PR after restart"} {
		restart := strings.HasSuffix(name, "after restart")
		t.Run(name, func(t *testing.T) {
			s, f := recoveryServer(t)
			ctx := t.Context()
			var interrupted localruntime.IssueClaimRecord
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				res, err := f.Run(ctx, cmd)
				if err == nil && strings.Contains(strings.Join(cmd.Args, " "), "--method POST repos/acme/repo/issues/17/labels") {
					if name == "closed PR after restart" {
						f.prs = recoveryPR("closed", "null", "agent00-issue-17", "other")
					} else {
						f.branch = false
					}
					if restart {
						interrupted = latestRecoveryRecord(t, s)
						return execx.Result{}, context.Canceled
					}
				}
				return res, err
			})
			reconcileOrAdmitTestIssue(ctx, s)
			record := latestRecoveryRecord(t, s)
			if restart {
				// Restore the receipt an abrupt restart would find on disk.
				if err := s.IssueClaims.Save(interrupted); err != nil {
					t.Fatal(err)
				}
				s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
				if err := s.ReconcileIssueWork(ctx); !errors.Is(err, app.ErrIssueBranchRecovery) {
					t.Fatalf("reconcile missing ref: %v", err)
				}
			}
			blocked := latestRecoveryRecord(t, s)
			if blocked.State != "blocked" || !blocked.UnlockPending || !blocked.LabelAdded || len(f.submissions) != 0 {
				t.Fatalf("missing ref did not block dispatch and schedule cleanup: state=%s unlock=%t label=%t submissions=%d",
					blocked.State, blocked.UnlockPending, blocked.LabelAdded, len(f.submissions))
			}
			for range 2 {
				if err := s.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
			}
			cleaned := latestRecoveryRecord(t, s)
			if cleaned.ID != record.ID || cleaned.State != "blocked" || cleaned.UnlockPending || cleaned.LabelAdded ||
				!cleaned.NextAttemptAt.IsZero() || f.deletes != 1 || len(f.submissions) != 0 ||
				githubIssueHasAnyLabel(f.issue, []string{record.Run.GitHubIssue.Claim.ExclusionLabel}) {
				t.Fatalf("blocked claim did not clean up its label: state=%s unlock=%t label=%t deletes=%d submissions=%d",
					cleaned.State, cleaned.UnlockPending, cleaned.LabelAdded, f.deletes, len(f.submissions))
			}
		})
	}
}

func TestIssueRecoveryCleansUpLabelWithUnreadableWorkflowJournal(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"pending cleanup", "stopped worker", "worker exited before recording outcome"} {
		t.Run(name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.PRURL, record.UnlockPending = "", name == "pending cleanup"
			if name == "worker exited before recording outcome" {
				record.StoppedAt, record.Outcome = time.Time{}, ""
			}
			record.NextAttemptAt = time.Now().Add(time.Hour)
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(s.Workflows.StatePath, []byte("{"), 0600); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), "read workflow journal") {
				t.Fatalf("journal failure was lost: %v", err)
			}
			got := latestRecoveryRecord(t, s)
			if got.UnlockPending || got.LabelAdded || f.deletes != 1 || len(f.submissions) != 1 ||
				!got.NextAttemptAt.Equal(record.NextAttemptAt) {
				t.Fatalf("journal failure blocked cleanup or changed retry state: %+v", got)
			}
		})
	}
}

func TestIssueRecoveryBoundsRetainedLinkedPRPolling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ claimState, prState string }{
		{"fulfilled", "open"},
		{"blocked", "open"},
		{"verifying", "closed"},
	} {
		t.Run(tc.claimState+"/"+tc.prState, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "completed", 1)
			record.State, record.PRURL = tc.claimState, "https://github.com/acme/repo/pull/42"
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			f.prs = recoveryPR(tc.prState, "null", record.Run.GitHubIssue.Claim.Branch, "main")
			now := time.Now()
			s.Broker = NewBroker()
			s.Broker.now = func() time.Time { return now }
			polls := 0
			s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
				if strings.Contains(strings.Join(cmd.Args, " "), "/pulls/42") {
					polls++
				}
				return f.Run(ctx, cmd)
			})
			for range 3 {
				if err := s.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute)
			}
			if polls != 1 || f.deletes != 1 {
				t.Fatalf("retained pull request polled %d times, label removed %d times", polls, f.deletes)
			}
			if tc.claimState == "fulfilled" {
				now = now.Add(defaultClosedTaskRetention)
				if len(s.snapshot().Tasks) != 0 {
					t.Fatal("fulfilled task card did not expire")
				}
				if err := s.ReconcileIssueWork(t.Context()); err != nil || polls != 1 {
					t.Fatalf("expired task still polled: polls=%d err=%v", polls, err)
				}
				return
			}
			now = now.Add(retainedIssuePRPollInterval)
			f.prs = recoveryPR("closed", `"2026-01-01T00:00:00Z"`, record.Run.GitHubIssue.Claim.Branch, "main")
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			if polls != 2 || !latestRecoveryRecord(t, s).PRMerged() {
				t.Fatalf("deferred poll missed a later merge: polls=%d", polls)
			}
		})
	}
}

func TestIssueRecoveryBlocksPrerequisiteWithoutRepair(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		report   string
		incident string
		want     string
	}{
		{
			name:     "human action",
			report:   "Human action remains pending. Error details: An operator must confirm the shipment.",
			incident: localruntime.IssueIncidentHumanAction,
			want:     "required human action is pending; explicit retry required after the handoff",
		},
		{
			name:     "unmerged pull request",
			report:   "Delivery blocked by unmerged #12. Error details: Required changes are pending review.",
			incident: localruntime.IssueIncidentUnmergedDependency,
			want:     "required pull request is unmerged; explicit retry required after merge",
		},
		{
			name:     "open dependency",
			report:   "Export remains blocked. Error details: [#72](https://github.com/example/project/issues/72) is still open and blocks the export.",
			incident: localruntime.IssueIncidentOpenDependency,
			want:     "required dependency is still open; explicit retry required after resolution",
		},
		{
			name:     "open dependency with multiline details",
			report:   "Export remains blocked. Error details: #72 is still open and blocks the export | Verification is pending.",
			incident: localruntime.IssueIncidentOpenDependency,
			want:     "required dependency is still open; explicit retry required after resolution",
		},
		{
			name:     "open dependency missing rollout evidence",
			report:   "Production rollout for `#81` remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata required for evidence reads. Those evidence reads are required for the rollout.",
			incident: localruntime.IssueIncidentOpenDependency,
			want:     "required dependency is still open; explicit retry required after resolution",
		},
		{
			name:     "open dependency with log sync failure",
			report:   "Production rollout for #81 remains blocked. Error details: #72 is still open. Its proposed configuration lacks account metadata required for evidence reads. Credential setup and verification remain pending. API and MCP evidence stay disabled by default.\npersist task logs: sync terminal.log: invalid argument",
			incident: localruntime.IssueIncidentOpenDependency,
			want:     "required dependency is still open; explicit retry required after resolution",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testIssueRecoveryBlocksPrerequisite(t, tc.report, tc.incident, tc.want)
		})
	}
}

func testIssueRecoveryBlocksPrerequisite(t *testing.T, report, incident, want string) {
	t.Helper()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.Incident = "missing_pr"
	record.Error = "codex: codex reported failure: Failure: " + report
	record.NextAttemptAt = time.Now().Add(time.Hour)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.deleteError = true
	if err := s.ReconcileIssueWork(context.Background()); err == nil {
		t.Fatal("expected temporary unlock failure")
	}
	if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
		if !r.NextAttemptAt.IsZero() || r.NextUnlockAt.IsZero() {
			t.Fatalf("dependency failure scheduled dispatch or lost cleanup deadline: dispatch=%v cleanup=%v", r.NextAttemptAt, r.NextUnlockAt)
		}
		r.NextUnlockAt = time.Now().Add(-time.Second)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	f.deleteError = false
	for range 2 {
		if err := s.ReconcileIssueWork(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.UnlockPending || got.LabelAdded ||
		got.RepairRequestID != "" || got.AgentAttempts != 1 || !got.NextAttemptAt.IsZero() ||
		got.Incident != incident || got.Error != want || len(f.submissions) != 1 {
		t.Fatalf("unexpected dependency recovery state: state=%q error=%q attempts=%d submissions=%d", got.State, got.Error, got.AgentAttempts, len(f.submissions))
	}
	response := retryIssue(t, s, record.ID, true)
	if response.Code != http.StatusAccepted || len(f.submissions) != 2 {
		t.Fatalf("explicit retry: status=%d submissions=%d response=%s", response.Code, len(f.submissions), response.Body.String())
	}
}

func TestIssueRecoveryBlocksExternalRolloutWithoutRepair(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.Incident = "missing_pr"
	const detail = "codex: codex reported failure: Failure: #42 production deployment is still incomplete. " +
		"Error details: Secrets Manager provisioning, live verification, and production IAM approval are outstanding. " +
		"CLI evidence switches default to disabled."
	// Older records may carry the terminal error only in Error.
	record.Error = detail
	record.NextAttemptAt = time.Now().Add(time.Hour)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReconcileIssueWork(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.FailureDetail() != detail || got.UnlockPending || got.LabelAdded ||
		got.RepairRequestID != "" || got.AgentAttempts != 1 || !got.NextAttemptAt.IsZero() ||
		!strings.Contains(got.Error, "explicit retry required after provisioning") || len(f.submissions) != 1 {
		t.Fatalf("unexpected rollout recovery state: state=%q error=%q attempts=%d submissions=%d", got.State, got.Error, got.AgentAttempts, len(f.submissions))
	}
	response := retryIssue(t, s, record.ID, true)
	if response.Code != http.StatusAccepted || len(f.submissions) != 2 {
		t.Fatalf("explicit retry: status=%d submissions=%d response=%s", response.Code, len(f.submissions), response.Body.String())
	}
}

func TestIssueRecoveryExternalDeploymentPrerequisitesAcrossRestart(t *testing.T) {
	t.Parallel()
	const liveSummary = "Live query verification remains pending."
	const liveDetails = "The runtime has no authorized development bucket or query workgroup."
	const handoffSummary = "Human action remains pending."
	const devSummary = "Dev rollout and image verification remain pending."
	const devBlocker = "The assigned runtime lacks registry credentials and container tooling. All repository checks passed."
	const prodSummary = "Production rollout remains pending."
	for _, tc := range []struct {
		name, summary, details string
		blocked                bool
	}{
		{"live query environment", liveSummary, liveDetails + " All repository checks passed.", true},
		{"explicit verification handoff", handoffSummary, liveDetails, true},
		{"failed repository test", liveSummary, liveDetails + " Repository tests failed.", false},
		{"incomplete implementation", liveSummary, liveDetails + " The query adapter still needs implementation.", false},
		{"no confirmed prerequisite", liveSummary, "All repository checks passed.", false},
		{"dev runtime", devSummary, devBlocker, true},
		{"dev runtime with separate tooling clause", devSummary, "The assigned runtime lacks registry credentials, and container tooling is unavailable. All repository checks passed.", true},
		{"dev runtime missing authorization", devSummary, "Registry authorization is missing in the assigned runtime. Container tooling is unavailable. All repository checks passed.", true},
		{"dev runtime missing authorization and separate tooling clause", devSummary, "Registry authorization is missing in the assigned runtime, and container tooling is unavailable. All repository checks passed.", true},
		{"dev runtime authorization and tooling unavailable", devSummary, "Registry authorization and container tooling are unavailable in the assigned runtime. All repository checks passed.", true},
		{"bulleted dev runtime", devSummary, "- The assigned runtime lacks registry authorization. | - Container tooling is unavailable. | - All repository checks passed.", true},
		{"production onboarding", prodSummary, "Local checks passed. External provider onboarding and deployment permissions are outstanding.", true},
		{"production onboarding after validation label", prodSummary, "Validation: Local checks passed. | External provider onboarding is pending.", true},
		{"production onboarding on validation line", prodSummary, "Validation: Local checks passed. External provider onboarding is pending.", true},
		{"production onboarding after labeled validation failure", prodSummary, "Validation: Local checks failed. | External provider onboarding is pending.", false},
		{"production onboarding with mixed validation results", prodSummary, "External provider onboarding is pending. | Validation: Deployment integration tests need fixes, unit tests passed.", false},
		{"deployment permissions alone", prodSummary, "Deployment permissions are pending. All repository checks passed.", false},
		{"registry access alone", devSummary, "Registry access is pending. All repository checks passed.", false},
		{"repository failure", devSummary, devBlocker + " | Deployment integration tests failed.", false},
		{"transient registry failure", devSummary, "All repository checks passed. Registry push returned HTTP 503.", false},
		{"transient registry failure with tooling unavailable", devSummary, "Container tooling is unavailable. All repository checks passed. Registry push returned HTTP 503.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.State = "retry_wait"
			record.Incident = "missing_pr"
			record.RunError = "codex: codex reported failure: Failure: " + tc.summary + " Error details: " + tc.details
			if tc.summary == liveSummary && tc.blocked {
				record.AgentAttempts = s.IssueRecovery.Defaults().MaxAttempts
			}
			if tc.blocked {
				// Clear an existing deadline whether it is still cooling or due.
				record.NextAttemptAt = time.Now().Add(time.Hour)
				if tc.summary == devSummary {
					record.NextAttemptAt = time.Now().Add(-time.Minute)
				}
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			incident := localruntime.IssueIncidentExternalRollout
			switch tc.summary {
			case liveSummary:
				incident = localruntime.IssueIncidentLiveVerification
			case handoffSummary:
				incident = localruntime.IssueIncidentHumanAction
			}
			assertHeld := func(server Server) {
				t.Helper()
				got := latestRecoveryRecord(t, server)
				if got.ID != record.ID || got.RequestID != record.RequestID || got.AgentAttempts != record.AgentAttempts ||
					got.State != "blocked" || got.Incident != incident ||
					got.RunError != record.RunError || got.RepairRequestID != "" || !got.NextAttemptAt.IsZero() ||
					got.Error != issueExplicitRetryError(incident) || len(f.submissions) != 1 {
					t.Fatalf("rollout hold lost: state=%q incident=%q error=%q deadline=%v attempts=%d submissions=%d",
						got.State, got.Incident, got.Error, got.NextAttemptAt, got.AgentAttempts, len(f.submissions))
				}
			}
			if !tc.blocked {
				got := latestRecoveryRecord(t, s)
				if got.State != "retry_wait" || got.Incident != "missing_pr" || got.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
					t.Fatalf("ordinary retry not scheduled: state=%q incident=%q deadline=%v submissions=%d",
						got.State, got.Incident, got.NextAttemptAt, len(f.submissions))
				}
				got.NextAttemptAt = time.Now().Add(-time.Minute)
				if err := s.IssueClaims.Save(got); err != nil {
					t.Fatal(err)
				}
				if err := s.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := latestRecoveryRecord(t, s); len(f.submissions) != 2 || got.Run.GitHubIssue.Claim.Attempt != 2 {
					t.Fatalf("ordinary retry did not dispatch: attempt=%d submissions=%d", got.Run.GitHubIssue.Claim.Attempt, len(f.submissions))
				}
				return
			}
			assertHeld(s)

			restarted := NewServer("", NewBroker())
			restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
			restarted.IssueRecovery = s.IssueRecovery
			restarted.Workflows = s.Workflows
			restarted.GitHubIssueRunner = f
			restarted.SubmitLocalPrompt = f.submit
			restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
			if err := restarted.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			assertHeld(restarted)

			response := httptest.NewRecorder()
			restarted.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/state", nil))
			var snapshot Snapshot
			if err := json.Unmarshal(response.Body.Bytes(), &snapshot); response.Code != http.StatusOK || err != nil {
				t.Fatalf("task state API: status=%d, decode error=%v", response.Code, err)
			}
			if len(snapshot.Tasks) != 1 || snapshot.Tasks[0].RequestID != record.RequestID ||
				snapshot.Tasks[0].IssueState != "blocked" || snapshot.Tasks[0].RetryAt != "" ||
				!strings.Contains(snapshot.Tasks[0].Error, issueExplicitRetryError(incident)) {
				t.Fatalf("unexpected task state: %+v", snapshot.Tasks)
			}
			if response := retryIssue(t, restarted, record.ID, true); response.Code != http.StatusAccepted || len(f.submissions) != 2 {
				t.Fatalf("explicit retry after restart: status=%d submissions=%d response=%s",
					response.Code, len(f.submissions), response.Body.String())
			}
		})
	}
}

func TestIssueRecoveryBlocksMissingExternalEvidenceWithoutRepair(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.Incident = "missing_pr"
	record.RunError = "claude: claude reported failure: Failure: Equipment audit remains blocked. " +
		"Error details: This runtime had no approved inspection record or authorized access to matching equipment logs."
	record.NextAttemptAt = time.Now().Add(-time.Minute)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.Incident != localruntime.IssueIncidentExternalEvidence ||
		got.RunError != record.RunError || !got.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
		t.Fatalf("unexpected recovery state: state=%q incident=%q submissions=%d", got.State, got.Incident, len(f.submissions))
	}
	if response := retryIssue(t, s, record.ID, true); response.Code != http.StatusAccepted || len(f.submissions) != 2 {
		t.Fatalf("explicit retry: status=%d submissions=%d response=%s", response.Code, len(f.submissions), response.Body.String())
	}
}

func TestIssueRecoveryChecksPreservedRolloutBeforeOverdueRetry(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.Incident = "missing_pr"
	record.RunError = "codex: codex reported failure: Failure: Production rollout remains pending. " +
		"Error details: Scoped IAM and shared reference key still require external provisioning. | [error details truncated]"
	record.NextAttemptAt = time.Now().Add(-time.Minute)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	reads := 0
	s.IssueExternalPrerequisiteFromLogs = func(requestID, failure string) (string, bool) {
		reads++
		if requestID != record.RequestID || failure != record.RunError {
			t.Fatalf("stdout lookup used request %q and failure %q", requestID, failure)
		}
		return failurefollowup.ExternalRolloutPrerequisitesReason, true
	}
	for range 2 {
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if reads != 2 || len(f.submissions) != 1 || got.Incident != localruntime.IssueIncidentExternalRollout ||
		got.State != "blocked" || !got.NextAttemptAt.IsZero() || got.FailureDetail() != record.RunError {
		t.Fatalf("overdue claim was not durably blocked: state=%q incident=%q reads=%d submissions=%d",
			got.State, got.Incident, reads, len(f.submissions))
	}
}

func TestIssueRecoveryChecksPreservedHumanHandoffBeforeOverdueRetry(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.Incident = "missing_pr"
	const summary = "Failure: Human action remains pending."
	const fullReport = summary + "\nError details:\nAn operator must confirm the shipment.\n" +
		"The delivery needs a replacement date.\nSend confirmation to the requestor.\nRecord the agreed time."
	const displayed = "Error details: An operator must confirm the shipment. | The delivery needs a replacement date. | " +
		"Send confirmation to the requestor." + failurefollowup.TruncatedErrorDetails
	record.RunError = "codex: codex reported failure: " + summary + " " + displayed
	record.NextAttemptAt = time.Now().Add(-time.Minute)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	reads := 0
	s.IssueExternalPrerequisiteFromLogs = func(requestID, failure string) (string, bool) {
		reads++
		if requestID != record.RequestID || failure != record.RunError {
			t.Fatalf("stdout lookup used request %q and failure %q", requestID, failure)
		}
		return app.ExternalPrerequisiteFailureFromStdout(failure, func(stage string) string {
			if stage != "codex" {
				t.Fatalf("stdout lookup stage = %q, want codex", stage)
			}
			return fullReport
		})
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if reads != 1 || len(f.submissions) != 1 || got.Incident != localruntime.IssueIncidentHumanAction ||
		got.State != "blocked" || !got.NextAttemptAt.IsZero() || got.FailureDetail() != record.RunError {
		t.Fatalf("overdue claim was not durably blocked: state=%q incident=%q reads=%d submissions=%d",
			got.State, got.Incident, reads, len(f.submissions))
	}
}

func TestIssueRecoveryRechecksStoredRolloutIncident(t *testing.T) {
	t.Parallel()
	const prefix = "codex: codex reported failure: Failure: Production rollout remains pending. Error details: "
	const ambiguous = prefix + "IAM setup and Secrets Manager configuration are outstanding."
	const confirmed = prefix + "IAM setup and Secrets Manager configuration require external provisioning."
	const truncated = confirmed + " | Service readiness still needs confirmation. | CloudWatch access is pending." + failurefollowup.TruncatedErrorDetails
	for _, tc := range []struct {
		name, evidence       string
		matchedLogs, retry   bool
		legacyErrorFieldOnly bool
		logsRestored         bool
		recoveryStatusOnly   bool
	}{
		{name: "ambiguous preserved report", evidence: ambiguous, retry: true},
		{name: "permissions without external evidence", evidence: prefix + "Deployment permissions are pending. All repository checks passed.", retry: true},
		{name: "legacy error field", evidence: ambiguous, retry: true, legacyErrorFieldOnly: true},
		{name: "legacy recovery status", evidence: "temporary GitHub verification failure", legacyErrorFieldOnly: true, recoveryStatusOnly: true},
		{name: "confirmed preserved report", evidence: confirmed},
		{name: "confirmed legacy error field", evidence: confirmed, legacyErrorFieldOnly: true},
		{name: "confirmed secret only", evidence: prefix + "The shared Secrets Manager key requires external provisioning.", legacyErrorFieldOnly: true},
		{name: "matching stdout reports a failed check", evidence: truncated, matchedLogs: true, retry: true},
		{name: "no matching stdout for truncated report", evidence: truncated},
		{name: "stdout restored after legacy error is overwritten", evidence: truncated, retry: true, legacyErrorFieldOnly: true, logsRestored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.State = "blocked"
			record.Incident = localruntime.IssueIncidentExternalRollout
			record.Error = issueExplicitRetryError(record.Incident)
			if tc.legacyErrorFieldOnly {
				record.Error = tc.evidence
			} else {
				record.RunError = tc.evidence
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			matchedLogs := tc.matchedLogs
			s.IssueExternalPrerequisiteFromLogs = func(requestID, failure string) (string, bool) {
				if requestID != record.RequestID || failure != truncated {
					t.Fatalf("unexpected stdout lookup for %q and %q", requestID, failure)
				}
				return "", matchedLogs
			}
			for pass := range 2 {
				if err := s.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatal(err)
				}
				if pass == 0 && tc.logsRestored {
					got := latestRecoveryRecord(t, s)
					if got.State != "blocked" || got.Incident != record.Incident ||
						got.Error != issueExplicitRetryError(record.Incident) || got.RunError != tc.evidence {
						t.Fatalf("legacy failure not preserved while stdout is unavailable: state=%q incident=%q error=%q run error=%q",
							got.State, got.Incident, got.Error, got.RunError)
					}
					matchedLogs = true
				}
			}
			got := latestRecoveryRecord(t, s)
			wantRunError := tc.evidence
			if tc.recoveryStatusOnly {
				wantRunError = ""
			}
			if got.RunError != wantRunError || len(f.submissions) != 1 {
				t.Fatalf("lost evidence or submitted a replacement worker: detail=%q submissions=%d", got.RunError, len(f.submissions))
			}
			if tc.retry {
				if got.Incident != "missing_pr" || got.State != "retry_wait" || got.NextAttemptAt.IsZero() {
					t.Fatalf("stale rollout block remained: incident=%q state=%q", got.Incident, got.State)
				}
			} else if got.Incident != localruntime.IssueIncidentExternalRollout || got.State != "blocked" || !got.NextAttemptAt.IsZero() {
				t.Fatalf("rollout block was lost: incident=%q state=%q", got.Incident, got.State)
			}
		})
	}
}

func TestIssueRecoveryHandlesAmbiguousReservationAndFastCompletion(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	f.ambiguous = true
	f.loseTagResponse = true
	s.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
		id, err := f.submit(ctx, body)
		if err != nil {
			return "", err
		}
		record := latestRecoveryRecord(t, s)
		record.State = "verifying"
		record.Outcome = "no_changes"
		record.StoppedAt = time.Now()
		return id, s.IssueClaims.Save(record)
	}
	reconcileOrAdmitTestIssue(context.Background(), s)
	got := latestRecoveryRecord(t, s)
	if len(f.submissions) != 1 || got.Outcome != "no_changes" || got.Phase != "submitted" {
		t.Fatalf("ambiguous mutation or fast receipt failed: %+v", got)
	}
	if strings.Index(strings.Join(f.trace, "\n"), "/git/refs") > strings.Index(strings.Join(f.trace, "\n"), "createLinkedBranch") {
		t.Fatal("branch reserved before ownership metadata")
	}
}

func TestIssueRecoveryCapturesAdmissionBeforeGitHubFails(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	f.fail = "issue view"
	reconcileOrAdmitTestIssue(context.Background(), s)
	record := latestRecoveryRecord(t, s)
	if record.Version != 2 || record.Incident != "admission" || record.Failures != 1 ||
		!record.NextAttemptAt.After(time.Now()) || len(f.submissions) != 0 {
		t.Fatalf("admission failure lost: %+v", record)
	}
	f.fail = ""
	expireIssueRetry(t, s, record.ID)
	if err := s.ReconcileIssueWork(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.submissions) != 1 {
		t.Fatal("observed issue not recovered")
	}
}

func TestIssueRecoveryCorruptionAndStatusDoNotHideHealthyClaims(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	completeRecoveryRecord(t, s, "error", 1)
	if err := os.WriteFile(filepath.Join(s.IssueClaims.Root, strings.Repeat("f", 32)+".json"), []byte("broken"), 0600); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	if err := s.ReconcileIssueWork(context.Background()); err == nil {
		t.Fatal("corrupt record not reported")
	}
	response := httptest.NewRecorder()
	s.handleIssueAutomationStatus(response, httptest.NewRequest("GET", "/", nil))
	var body struct {
		Claims []struct {
			Phase string
			PRURL string `json:"prUrl"`
		}
		Status struct{ Error string }
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Claims) != 1 || body.Claims[0].Phase != "fulfilled" || body.Status.Error == "" {
		t.Fatalf("status=%s", response.Body.String())
	}
	if strings.Contains(response.Body.String(), "Customer task") {
		t.Fatal("status leaked prompt")
	}
}

func TestIssueRecoveryIndependentInstancesAndStaleOwnership(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	other := automationServer(t, f.automationGitHub)
	other.GitHubIssueRunner = f
	other.IssueRecovery = &localruntime.IssueRecoveryConfig{}
	results := make(chan error, 2)
	initialIssue := f.issue
	for _, server := range []Server{s, other} {
		go func(s Server) {
			settings, _ := s.ReviewSettingsStatus(context.Background())
			run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, initialIssue, "reference")
			_, err := s.claimAndSubmitIssue(context.Background(), run, settings, "octocat", f.submit)
			results <- err
		}(server)
	}
	successes := 0
	for range 2 {
		if <-results == nil {
			successes++
		}
	}
	if successes != 1 || len(f.submissions) != 1 {
		t.Fatalf("duplicate admission: successes=%d submissions=%d", successes, len(f.submissions))
	}
	for _, server := range []Server{s, other} {
		record := latestRecoveryRecord(t, server)
		err := server.ValidateIssueOwnership(context.Background(), record.Run)
		if record.ID == f.submissions[0].GitHubIssue.Claim.ID {
			if err != nil {
				t.Fatal(err)
			}
		} else if err == nil {
			t.Fatal("stale owner allowed publication")
		}
	}
}

func TestIssueRecoveryPaginationCheckpoint(t *testing.T) {
	t.Parallel()
	s, _ := recoveryServer(t)
	if _, err := s.IssueClaims.ScanPage("acme/repo", 12); err != nil {
		t.Fatal(err)
	}
	restarted := &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	if page, err := restarted.ScanPage("acme/repo", 0); err != nil || page != 12 {
		t.Fatalf("checkpoint=%d %v", page, err)
	}
}

func TestIssueRecoveryDeliveredIssueDoesNotBecomeScanError(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	completeRecoveryRecord(t, s, "completed", 1)
	f.prs = recoveryPR("open", "null", "agent00-issue-17", "main")
	reconcileOrAdmitTestIssue(context.Background(), s)
	reconcileOrAdmitTestIssue(context.Background(), s)
	if len(f.submissions) != 1 || s.issueAutomation.status.Error != "" || latestRecoveryRecord(t, s).State != "fulfilled" {
		t.Fatalf("delivered issue treated as failed admission: %+v", s.issueAutomation.status)
	}
}

func TestIssueRecoveryKeepsPausedAndUncertainWorkersBlocked(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"paused", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(context.Background(), s)
			record := latestRecoveryRecord(t, s)
			if scenario == "paused" {
				record.Control = "paused"
			} else {
				record.ProcessUncertain = true
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			if err := s.ReconcileIssueWork(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(f.submissions) != 1 {
				t.Fatal("paused or uncertain worker restarted")
			}
			if scenario == "uncertain" && f.deletes != 0 {
				t.Fatal("uncertain worker unlocked")
			}
		})
	}
}

func TestStopRetainedIssueTask(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state, outcome, control, status string
	}{
		{name: "queued", state: "queued", status: "queued"},
		{name: "paused after restart", state: "blocked", outcome: "interrupted", control: "paused", status: "paused"},
		{name: "checks pending", state: localruntime.IssueChecksPending, outcome: localruntime.IssueChecksPending, status: "queued"},
		{name: "waiting to retry", state: "retry_wait", outcome: "error", status: "queued"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, tc.outcome, 1)
			record.State, record.Control = tc.state, tc.control
			record.NextAttemptAt = time.Now().Add(time.Hour)
			if tc.outcome == localruntime.IssueChecksPending {
				record.PRURL = "https://github.com/acme/repo/pull/42"
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			if tc.outcome == localruntime.IssueChecksPending {
				s.Broker.IngestLog("task status=queued request_id=" + record.RequestID + " action=wait_for_github_checks")
				tc.status = "pending"
			}
			s.ResolveTaskControls = func(string) TaskControls { return TaskControls{} }
			s.StopTask = func(context.Context, string) error { return ErrTaskNotFound }
			handler := s.Handler()
			assertStatus := func(want string, canStop bool) {
				t.Helper()
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/status", nil))
				var snapshot Snapshot
				if err := json.Unmarshal(res.Body.Bytes(), &snapshot); err != nil {
					t.Fatal(err)
				}
				for _, task := range snapshot.Tasks {
					if task.RequestID == record.RequestID {
						if task.Status != want || task.Controls.Stop != canStop {
							t.Fatalf("task status = %q, stop = %t, want %q, %t", task.Status, task.Controls.Stop, want, canStop)
						}
						return
					}
				}
				t.Fatalf("task %q missing from status response", record.RequestID)
			}
			assertStatus(tc.status, true)
			stop := func(want int) {
				t.Helper()
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, httptest.NewRequest(http.MethodPost, "/api/tasks/"+record.RequestID+"/stop", nil))
				if res.Code != want {
					t.Fatalf("stop = %d %s, want %d", res.Code, res.Body, want)
				}
			}
			stop(http.StatusOK)
			assertStatus("stopped", false)
			stop(http.StatusConflict)
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			saved := latestRecoveryRecord(t, s)
			if saved.Control != "stopped" || saved.Outcome != "stopped" || !saved.NextAttemptAt.IsZero() ||
				len(f.submissions) != 1 || f.deletes != 1 {
				t.Fatalf("stop did not persist and release the label without resubmitting: %+v, submissions=%d deletes=%d", saved, len(f.submissions), f.deletes)
			}
			assertStatus("stopped", false)
			if record.PRURL != "" {
				if err := s.Broker.MarkTaskPRMerged(record.RequestID, ""); err != nil {
					t.Fatal(err)
				}
				assertStatus("merged", false)
			}
		})
	}
}

func TestIssueRecoveryBlocksLegacyDiskExhaustionUntilExplicitRetry(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(context.Background(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.RunError = "codex: workspace storage ran out of space while the agent was running"
	record.Error = "workflow retry budget exhausted; explicit retry required"
	record.NextAttemptAt = time.Now().Add(time.Hour)
	record.WorkspaceDir = filepath.Join(t.TempDir(), "retained")
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := s.ReconcileIssueWork(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "blocked" || got.Incident != localruntime.IssueIncidentWorkspaceStorage ||
		!strings.Contains(got.Error, "select Retry") || !got.NextAttemptAt.IsZero() || got.UnlockPending ||
		got.FailureDetail() != record.RunError || issueRunFailures(got) != 0 || len(f.submissions) != 1 {
		t.Fatalf("state=%s failure=%q submissions=%d", got.State, got.FailureDetail(), len(f.submissions))
	}
	status := httptest.NewRecorder()
	s.handleIssueAutomationStatus(status, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
	for _, field := range []string{`"phase":"blocked"`, `"incident":"workspace_storage"`, `"runFailures":0`} {
		if status.Code != http.StatusOK || !strings.Contains(status.Body.String(), field) {
			t.Fatalf("queue status missing %s: %d %s", field, status.Code, status.Body.String())
		}
	}
	if response := retryIssue(t, s, got.ID, true); response.Code != http.StatusAccepted {
		t.Fatalf("explicit retry = %d %s", response.Code, response.Body.String())
	}
	next := latestRecoveryRecord(t, s)
	if len(f.submissions) != 2 || next.WorkspaceDir != got.WorkspaceDir || next.AgentAttempts != 0 {
		t.Fatalf("retry did not retain the workspace and reset the cycle: %+v", next)
	}
}

func TestIssueRecoveryDoesNotBlockOnDiskErrorQuotedInAgentReport(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.RunError = "codex: codex reported failure: Failure: test assertions failed. Error details: Recovered from ENOSPC before running tests."
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	got := latestRecoveryRecord(t, s)
	if got.State != "retry_wait" || got.Incident == localruntime.IssueIncidentWorkspaceStorage || len(f.submissions) != 1 {
		t.Fatalf("recovery state=%q incident=%q submissions=%d", got.State, got.Incident, len(f.submissions))
	}
}

func TestPreparedIssueRecoveryRechecksEligibility(t *testing.T) {
	t.Parallel()
	for _, scenario := range []string{"new exclusion", "closed", "unknown state", "own label"} {
		t.Run(scenario, func(t *testing.T) {
			s, f := recoveryServer(t)
			ctx := context.Background()
			f.fail = "/labels?"
			reconcileOrAdmitTestIssue(ctx, s)
			record := latestRecoveryRecord(t, s)
			if record.IssueNodeID == "" || record.Outcome != "" || len(f.submissions) != 0 {
				t.Fatalf("expected prepared admission: %+v", record)
			}
			f.fail = ""
			switch scenario {
			case "new exclusion":
				record.LabelAdded = false
				record.UnlockPending = false
				f.issue.Labels = append(f.issue.Labels, GitHubIssueLabel{Name: localruntime.DefaultGitHubIssueExclusionLabel})
			case "closed":
				f.issue.State = "closed"
			case "unknown state":
				f.issue.State = ""
			case "own label":
				record.LabelAdded = true
				f.issue.Labels = append(f.issue.Labels, GitHubIssueLabel{Name: record.Run.GitHubIssue.Claim.ExclusionLabel})
			}
			record.NextAttemptAt = time.Time{}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			err := s.ReconcileIssueWork(ctx)
			switch scenario {
			case "own label":
				if err != nil || len(f.submissions) != 1 {
					t.Fatalf("owned label blocked recovery: %v submissions=%d", err, len(f.submissions))
				}
			case "closed":
				got := latestRecoveryRecord(t, s)
				if err != nil || got.State != "blocked" || got.Error != errIssueRetryClosed.Error() || !got.NextAttemptAt.IsZero() || len(f.submissions) != 0 {
					t.Fatalf("closed admission not blocked: err=%v state=%q detail=%q retry=%v submissions=%d",
						err, got.State, got.Error, got.NextAttemptAt, len(f.submissions))
				}
			case "unknown state":
				got := latestRecoveryRecord(t, s)
				if err == nil || got.State != "retry_wait" || got.NextAttemptAt.IsZero() || len(f.submissions) != 0 {
					t.Fatalf("unknown state should back off: err=%v state=%q retry=%v submissions=%d",
						err, got.State, got.NextAttemptAt, len(f.submissions))
				}
			default:
				if err == nil || !strings.Contains(err.Error(), "issue is ineligible") || len(f.submissions) != 0 {
					t.Fatalf("ineligible issue resumed: %v submissions=%d", err, len(f.submissions))
				}
			}
		})
	}
}

func TestRetainedIssueRetryRequiresPromptAndOpenIssue(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, state string
		blankPrompt bool
		checks      bool
		noPR        bool
		ordinaryPR  bool
		prTimeout   bool
		want        error
	}{
		{name: "missing saved prompt", state: "open", blankPrompt: true, want: errIssueRetryMissingPrompt},
		{name: "closed issue", state: "closed", want: errIssueRetryClosed},
		{name: "closed issue awaiting checks", state: "closed", checks: true, want: errIssueRetryClosed},
		{name: "closed issue awaiting checks before PR publication", state: "closed", checks: true, noPR: true, want: errIssueRetryClosed},
		{name: "missing prompt while awaiting checks", state: "open", blankPrompt: true, checks: true, want: errIssueRetryMissingPrompt},
		{name: "missing prompt while awaiting ordinary PR checks", state: "open", blankPrompt: true, checks: true, ordinaryPR: true, want: errIssueRetryMissingPrompt},
		{name: "missing prompt before PR publication", state: "open", blankPrompt: true, checks: true, noPR: true, want: errIssueRetryMissingPrompt},
		{name: "missing prompt when linked PR lookup times out", state: "open", blankPrompt: true, checks: true, prTimeout: true, want: errIssueRetryMissingPrompt},
		{name: "missing prompt when retry wait PR lookup times out", state: "open", blankPrompt: true, prTimeout: true, want: errIssueRetryMissingPrompt},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			ctx := t.Context()
			var record localruntime.IssueClaimRecord
			if tc.checks {
				record = savedWatchedIssue(t, s, f)
				if tc.noPR {
					record.PRURL, record.PRVerification, record.WatchedChecks = "", "", nil
					f.prs = "[]"
				}
				if tc.ordinaryPR {
					record.PRVerification, record.WatchedChecks = "", nil
				}
				policy := record.Run.Workflow
				if err := s.prepareWorkflowIssueRecovery(record.Run, ""); err != nil {
					t.Fatal(err)
				}
				if err := s.Workflows.Complete(policy.EventID, workflow.Outcome{Status: workflow.OutcomeChecksPending, PRURL: record.PRURL}); err != nil {
					t.Fatal(err)
				}
				s.Workflows.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) { return nil, nil }
				s.Workflows.Reconcile = s.ReconcileWorkflowIssue
				if err := s.Workflows.Tick(ctx); err != nil {
					t.Fatal(err)
				}
			} else {
				reconcileOrAdmitTestIssue(ctx, s)
				record = completeRecoveryRecord(t, s, "error", 1)
				if tc.prTimeout {
					if err := s.ReconcileIssueWork(ctx); err != nil {
						t.Fatal(err)
					}
					record = latestRecoveryRecord(t, s)
					if record.State != "retry_wait" || record.UnlockPending || record.LabelAdded {
						t.Fatal("expected retry wait after label cleanup")
					}
					record.PRURL = "https://github.com/acme/repo/pull/42"
				}
				record.State = "retry_wait"
			}
			f.issue.State = tc.state
			record.NextAttemptAt = time.Now().Add(-time.Second)
			if tc.blankPrompt {
				record.Run.Prompt = " \n\t "
				record.NextAttemptAt = time.Now().Add(time.Hour)
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			before := len(f.submissions)
			// Reconstruct the server with a fresh broker to exercise persisted state.
			restarted := NewServer("", NewBroker())
			restarted.IssueClaims, restarted.IssueRecovery, restarted.Workflows = s.IssueClaims, s.IssueRecovery, s.Workflows
			restarted.GitHubIssueRunner, restarted.SubmitLocalPrompt = f, f.submit
			restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
			if tc.prTimeout {
				restarted.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if slices.Contains(cmd.Args, "repos/acme/repo/pulls/42") {
						return execx.Result{}, context.DeadlineExceeded
					}
					return f.Run(ctx, cmd)
				})
				if err := restarted.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
				got := latestRecoveryRecord(t, restarted)
				if got.State != "blocked" || got.Error != tc.want.Error() || !got.NextAttemptAt.IsZero() {
					t.Fatalf("PR timeout left invalid retry active: state=%q detail=%q retry=%v", got.State, got.Error, got.NextAttemptAt)
				}
				restarted.GitHubIssueRunner = f
			}
			for range 3 {
				if err := restarted.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
			}
			got := latestRecoveryRecord(t, restarted)
			if got.ID != record.ID || got.State != "blocked" || got.Error != tc.want.Error() ||
				!got.NextAttemptAt.IsZero() || got.UnlockPending || got.LabelAdded || len(f.submissions) != before {
				t.Fatalf("retained retry not stopped: id=%q state=%q detail=%q retry=%v cleanup=%t label=%t submissions=%d",
					got.ID, got.State, got.Error, got.NextAttemptAt, got.UnlockPending, got.LabelAdded, len(f.submissions))
			}
			response := httptest.NewRecorder()
			restarted.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
			var snapshot Snapshot
			err := json.Unmarshal(response.Body.Bytes(), &snapshot)
			if response.Code != http.StatusOK || err != nil || len(snapshot.Tasks) != 1 {
				t.Fatalf("status API returned %d, tasks=%d, err=%v", response.Code, len(snapshot.Tasks), err)
			}
			task := snapshot.Tasks[0]
			if task.Status != "error" || task.Error != tc.want.Error() || task.RetryAt != "" ||
				strings.TrimSpace(task.Prompt) != strings.TrimSpace(record.Run.Prompt) {
				t.Fatalf("status API: status=%q detail=%q retry=%q prompt match=%t",
					task.Status, task.Error, task.RetryAt, strings.TrimSpace(task.Prompt) == strings.TrimSpace(record.Run.Prompt))
			}
			if tc.checks {
				runs, err := s.Workflows.Runs()
				if err != nil || len(runs) != 1 || runs[0].Status != "failed" || runs[0].Reason != tc.want.Error() {
					t.Fatalf("workflow check wait still active: runs=%+v err=%v", runs, err)
				}
				if !tc.blankPrompt {
					if tc.noPR {
						response := retryIssue(t, restarted, record.ID, true)
						if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), errIssueRetryClosed.Error()) {
							t.Fatalf("retry accepted a closed issue before PR publication: %d %s", response.Code, response.Body)
						}
					}
					f.issue.State = "open"
					response := retryIssue(t, restarted, record.ID, true)
					got := latestRecoveryRecord(t, restarted)
					if response.Code != http.StatusAccepted || got.ID != record.ID || got.RequestID != record.RequestID ||
						got.State != localruntime.IssueChecksPending || got.PRURL != record.PRURL ||
						len(f.submissions) != before {
						t.Fatalf("reopened issue did not rearm the original check wait: response=%d %s state=%q submissions=%d",
							response.Code, response.Body, got.State, len(f.submissions))
					}
					if tc.noPR {
						if err := restarted.ReconcileIssueWork(ctx); err != nil {
							t.Fatal(err)
						}
						if len(f.submissions) != before+1 {
							t.Fatalf("rearmed check wait did not submit a continuation: submissions=%d", len(f.submissions))
						}
						run := f.submissions[before]
						if *run.GitHubIssue.Claim != *record.Run.GitHubIssue.Claim || run.Workflow.EventID != record.Run.Workflow.EventID {
							t.Fatalf("continuation changed claim or activation: %+v", run)
						}
					}
				}
			}
			if tc.blankPrompt {
				f.comments = `[{"body":"Latest acceptance criteria"}]`
				if tc.checks {
					f.closingPRURL = record.PRURL
					f.issue.State = "closed"
					response := retryIssue(t, restarted, record.ID, true)
					if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), errIssueRetryClosed.Error()) || len(f.submissions) != before {
						t.Fatalf("explicit recovery accepted closed issue: status=%d submissions=%d response=%s",
							response.Code, len(f.submissions), response.Body)
					}
					f.issue.State = "open"
				}
				if tc.checks && !tc.ordinaryPR && !tc.noPR {
					restarted.SubmitLocalPrompt = func(ctx context.Context, body []byte) (string, error) {
						got := latestRecoveryRecord(t, restarted)
						if got.RequestID != record.RequestID || got.PRURL != record.PRURL || got.PRVerification != record.PRVerification {
							t.Fatalf("explicit recovery lost retained draft: request=%q PR=%q verification=%q",
								got.RequestID, got.PRURL, got.PRVerification)
						}
						_, err := f.submit(ctx, body)
						return got.RequestID, err
					}
				}
				if tc.noPR {
					// The initial REST read sees an open issue. The GraphQL lookup
					// after the comments read sees that it has closed.
					loadedComments := false
					restarted.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
						result, err := f.Run(ctx, cmd)
						args := strings.Join(cmd.Args, " ")
						loadedComments = loadedComments || strings.Contains(args, "/issues/17/comments")
						if loadedComments && strings.Contains(args, "defaultBranchRef") {
							result.Stdout = strings.Replace(result.Stdout, `"issue":{"id":"I17"`, `"issue":{"id":"I17","closed":true`, 1)
						}
						return result, err
					})
					response := retryIssue(t, restarted, record.ID, true)
					if response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), errIssueRetryClosed.Error()) ||
						!loadedComments || len(f.submissions) != before || latestRecoveryRecord(t, restarted).ID != record.ID {
						t.Fatalf("retry accepted issue closed during refresh: status=%d submissions=%d response=%s",
							response.Code, len(f.submissions), response.Body)
					}
					restarted.GitHubIssueRunner = f
				}
				response := retryIssue(t, restarted, record.ID, true)
				if tc.ordinaryPR {
					got := latestRecoveryRecord(t, restarted)
					runs, err := s.Workflows.Runs()
					if response.Code != http.StatusAccepted || got.ID != record.ID || got.RequestID != record.RequestID ||
						got.PRURL != record.PRURL || got.PRVerification != "" || got.State != localruntime.IssueChecksPending ||
						!strings.Contains(got.Run.Prompt, f.issue.Body) || len(f.submissions) != before ||
						err != nil || len(runs) != 1 || runs[0].ID != record.Run.Workflow.EventID || runs[0].Status != workflow.OutcomeChecksPending {
						t.Fatalf("ordinary check wait was not rearmed: response=%d %s state=%q runs=%+v err=%v",
							response.Code, response.Body, got.State, runs, err)
					}
					if err := restarted.ReconcileIssueWork(ctx); err != nil {
						t.Fatal(err)
					}
				}
				if response.Code != http.StatusAccepted || len(f.submissions) != before+1 ||
					!strings.Contains(f.submissions[before].Prompt, f.issue.Body) ||
					!strings.Contains(f.submissions[before].Prompt, "Latest acceptance criteria") {
					t.Fatalf("explicit recovery did not rebuild the prompt: status=%d submissions=%d response=%s",
						response.Code, len(f.submissions), response.Body)
				}
				if tc.ordinaryPR && (*f.submissions[before].GitHubIssue.Claim != *record.Run.GitHubIssue.Claim ||
					f.submissions[before].Workflow.EventID != record.Run.Workflow.EventID) {
					t.Fatal("ordinary check continuation changed claim or activation")
				}
				if tc.noPR {
					successor := latestRecoveryRecord(t, restarted)
					if successor.ID == record.ID || successor.RequestID == record.RequestID {
						t.Fatal("pre-PR retry did not create a successor")
					}
					eventID := successor.Run.Workflow.EventID
					if err := s.Workflows.ObserveIssueMerge(eventID, successor.RequestID, "https://github.com/acme/repo/pull/42", time.Now()); err != nil {
						t.Fatal(err)
					}
					if runs, err := s.Workflows.Runs(); err != nil || len(runs) != 0 {
						t.Fatalf("merge left workflow failures behind: runs=%+v err=%v", runs, err)
					}
				}
			}
		})
	}
}

func TestBlankPromptIssueRetryDiscoversMergeWithoutSavedPR(t *testing.T) {
	t.Parallel()
	for _, timing := range []string{"before block", "after block"} {
		t.Run(timing, func(t *testing.T) {
			s, f := recoveryServer(t)
			ctx := t.Context()
			reconcileOrAdmitTestIssue(ctx, s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.Run.Prompt = " \t"
			record.State = "retry_wait"
			record.NextAttemptAt = time.Now().Add(time.Hour)
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			s.Broker.now = func() time.Time { return now }
			if timing == "after block" {
				f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
				if err := s.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
				got := latestRecoveryRecord(t, s)
				if got.State != "blocked" || got.Error != errIssueRetryMissingPrompt.Error() || got.PRURL != "" {
					t.Fatalf("open branch PR changed invalid retry: state=%q error=%q PR=%q", got.State, got.Error, got.PRURL)
				}
				now = now.Add(retainedIssuePRPollInterval)
			}
			f.prs = recoveryPR("closed", `"2026-06-01T15:00:00Z"`, record.Run.GitHubIssue.Claim.Branch, "main")
			if err := s.ReconcileIssueWork(ctx); err != nil {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if got.ID != record.ID || !got.PRMerged() || got.PRMergedByApp ||
				got.PRURL != "https://github.com/acme/repo/pull/42" || !got.NextAttemptAt.IsZero() ||
				got.LabelAdded || got.UnlockPending || len(f.submissions) != 1 {
				t.Fatalf("unrecorded merge not recovered: state=%q PR=%q cleanup=%t submissions=%d",
					got.State, got.PRURL, got.UnlockPending, len(f.submissions))
			}
		})
	}
}

func TestInvalidIssueRetryStaysBlockedThroughCleanup(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		workerUncertain bool
		legacyWaiting   bool
		closedIssue     bool
		firstCleanup    bool
	}{
		{name: "overdue retry with label deletion failure"},
		{name: "closed issue with label deletion failure", closedIssue: true},
		{name: "first cleanup of failed worker", closedIssue: true, firstCleanup: true},
		{name: "blocked retry with uncertain worker", workerUncertain: true},
		{name: "persisted worker wait after invalid retry", legacyWaiting: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f := recoveryServer(t)
			ctx := t.Context()
			reconcileOrAdmitTestIssue(ctx, s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.Run.Prompt = " \t"
			record.State = "retry_wait"
			record.NextAttemptAt = time.Now().Add(-time.Second)
			want := errIssueRetryMissingPrompt
			if tc.closedIssue {
				record.Run.Prompt = "Saved task prompt"
				f.issue.State = "closed"
				want = errIssueRetryClosed
			}
			if tc.firstCleanup {
				record.State = "verifying"
				record.NextAttemptAt = time.Time{}
			}
			if tc.workerUncertain {
				record.State = "blocked"
				record.Incident = invalidIssueRetryIncident
				record.Error = want.Error()
				record.NextAttemptAt = time.Time{}
				record.ProcessUncertain = true
			}
			if tc.legacyWaiting {
				record.Run.Prompt = "Saved task prompt"
				record.State = "waiting_for_worker"
				record.Incident = invalidIssueRetryIncident
				record.Error = "worker descendants may still be running; issue remains locked"
				record.NextAttemptAt = time.Time{}
				want = errIssueRetryClosed
				f.issue.State = "closed"
			}
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			checkBlocked := func(pending bool) {
				t.Helper()
				got := latestRecoveryRecord(t, s)
				if got.ID != record.ID || got.State != "blocked" || got.Incident != invalidIssueRetryIncident ||
					got.Error != want.Error() || !got.NextAttemptAt.IsZero() ||
					got.LabelAdded != pending || got.UnlockPending != pending || len(f.submissions) != 1 {
					t.Fatalf("invalid retry state=%q incident=%q error=%q retry=%v label=%t cleanup=%t submissions=%d",
						got.State, got.Incident, got.Error, got.NextAttemptAt, got.LabelAdded, got.UnlockPending, len(f.submissions))
				}
			}

			f.deleteError = true
			if err := s.ReconcileIssueWork(ctx); err != nil && f.deletes == 0 {
				t.Fatal(err)
			}
			checkBlocked(true)
			if tc.workerUncertain {
				if f.deletes != 0 {
					t.Fatal("label cleanup ran while worker termination was uncertain")
				}
				if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
					r.ProcessUncertain = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			if f.deletes == 0 {
				if err := s.ReconcileIssueWork(ctx); err == nil {
					t.Fatal("label deletion failure was hidden")
				}
			}
			checkBlocked(true)
			got := latestRecoveryRecord(t, s)
			if f.deletes != 1 || got.NextUnlockAt.IsZero() || got.UnlockError == "" {
				t.Fatalf("label cleanup did not back off: deletes=%d deadline=%v error=%q", f.deletes, got.NextUnlockAt, got.UnlockError)
			}
			if tc.closedIssue {
				response := httptest.NewRecorder()
				s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
				var snapshot Snapshot
				if err := json.Unmarshal(response.Body.Bytes(), &snapshot); response.Code != http.StatusOK || err != nil ||
					len(snapshot.Tasks) != 1 || snapshot.Tasks[0].Status != "error" ||
					snapshot.Tasks[0].Error != want.Error() || snapshot.Tasks[0].RetryAt != "" {
					t.Fatalf("closed retry still appears active during cleanup: status=%d tasks=%+v err=%v", response.Code, snapshot.Tasks, err)
				}
			}

			f.deleteError = false
			if err := s.IssueClaims.Update(record.ID, func(r *localruntime.IssueClaimRecord) error {
				r.NextUnlockAt = time.Time{}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := s.ReconcileIssueWork(ctx); err != nil {
					t.Fatal(err)
				}
				checkBlocked(false)
			}
		})
	}
}

func TestIssuePRMetadataFailureBlocksFulfillmentAndRetriesOriginalPR(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	w := doc.Workflows[0]
	run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, "reference")
	run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: "original", PolicyHash: w.ExecutionPolicyHash(), PRAssignee: "maintainer"}
	if _, err := s.SubmitWorkflowRun(t.Context(), run, f.submit); err != nil {
		t.Fatal(err)
	}
	previous := completeRecoveryRecord(t, s, "error", 1)
	const prURL = "https://github.com/acme/repo/pull/42"
	f.prs = recoveryPR("open", "null", previous.Run.GitHubIssue.Claim.Branch, "main")
	f.closingPRURL = prURL
	previous.PRURL = prURL
	previous.RunError = "pr: workflow PR metadata update failed: GitHub did not apply assignee"
	if err := s.IssueClaims.Save(previous); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if current := latestRecoveryRecord(t, s); current.State != "blocked" || current.Error != previous.RunError {
		t.Fatalf("metadata failure must remain visible: state=%s error=%q", current.State, current.Error)
	}
	response := retryIssue(t, s, previous.ID, true)
	if response.Code != http.StatusAccepted || len(f.submissions) != 2 {
		t.Fatalf("retry = %d %s, submissions=%d", response.Code, response.Body.String(), len(f.submissions))
	}
	policy := f.submissions[1].Workflow
	if policy.ResumePRURL != previous.PRURL || policy.PRAssignee != run.Workflow.PRAssignee ||
		policy.PolicyHash != run.Workflow.PolicyHash || policy.EventID == run.Workflow.EventID {
		t.Fatalf("retry lost the original PR or workflow policy: %+v", policy)
	}
}

func TestIssuePRMetadataFailureSettlesOperatorMerge(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	const prURL = "https://github.com/acme/repo/pull/42"
	const failure = "pr: workflow PR metadata update failed: GitHub did not apply assignee"
	record.PRURL, record.RunError = prURL, failure
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	w := doc.Workflows[0]
	const eventID = "metadata-failure-activation"
	record.Run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: eventID, PolicyHash: w.ExecutionPolicyHash()}
	startedAt := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Second)
	s.Workflows.Now = func() time.Time { return startedAt }
	item := workflow.Item{Kind: "issue", Repository: w.Repository, Number: record.Run.GitHubIssue.Number}
	if err := s.Workflows.PrepareIssueRecovery(w.ID, w.ExecutionPolicyHash(), eventID, "", item, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	mergedAt := startedAt.Add(2 * time.Minute)
	f.pendingPR = strings.Replace(strings.TrimSuffix(strings.TrimPrefix(recoveryPR("closed", fmt.Sprintf("%q", formatTimeOrEmpty(mergedAt)), record.Run.GitHubIssue.Claim.Branch, "main"), "["), "]"), recoveryPRTitle, "Published PR", 1)
	for range 2 {
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if !got.Fulfilled() || got.Outcome != "completed" || got.Error != "" || got.FailureDetail() != failure ||
		got.UnlockPending || !got.NextAttemptAt.IsZero() || len(f.submissions) != 1 {
		t.Fatalf("merge did not settle metadata failure: %+v, submissions=%d", got, len(f.submissions))
	}
	response := httptest.NewRecorder()
	s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var dashboard Snapshot
	if err := json.Unmarshal(response.Body.Bytes(), &dashboard); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || dashboard.Stats.TotalSavedSeconds != 120 ||
		len(dashboard.Tasks) != 1 || dashboard.Tasks[0].Status != "merged" {
		t.Fatalf("dashboard missed recovered workflow time: %s", response.Body.String())
	}
}

func TestIssuePRMetadataTaskRerunWithRoutingCorrection(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.Workflows[0].Task.PRAssignee = "maintainer"
	if doc, err = s.Workflows.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	w := doc.Workflows[0]
	run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, "reference")
	run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: "original", PolicyHash: w.ExecutionPolicyHash(), PRAssignee: "maintainer"}
	if _, err := s.SubmitWorkflowRun(t.Context(), run, f.submit); err != nil {
		t.Fatal(err)
	}
	previous := completeRecoveryRecord(t, s, "error", 1)
	const prURL = "https://github.com/acme/repo/pull/42"
	f.prs = recoveryPR("open", "null", previous.Run.GitHubIssue.Claim.Branch, "main")
	f.closingPRURL = prURL
	previous.PRURL = prURL
	previous.RunError = "pr: workflow PR metadata update failed: GitHub did not apply assignee"
	if err := s.IssueClaims.Save(previous); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if current := latestRecoveryRecord(t, s); current.State != "blocked" || current.Error != previous.RunError {
		t.Fatalf("metadata failure must remain visible: state=%s error=%q", current.State, current.Error)
	}
	doc.Workflows[0].Task.PRAssignee = "replacement"
	doc.Workflows[0].Task.PRLabels = []string{"tracking"}
	if doc, err = s.Workflows.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	originalSettings := s.ReviewSettingsStatus
	s.ReviewSettingsStatus = func(ctx context.Context) (ReviewSettingsState, error) {
		settings, err := originalSettings(ctx)
		settings.GitHubIssuesEnabled = false
		return settings, err
	}
	id, err := s.submitParsedWithIssueClaim(t.Context(), nil, previous.Run, f.submit)
	if err != nil || id == "" || len(f.submissions) != 2 {
		t.Fatalf("task rerun failed: %q %v", id, err)
	}
	policy := f.submissions[1].Workflow
	if policy.ResumePRURL != previous.PRURL || policy.PRAssignee != "replacement" || len(policy.PRLabels) != 1 ||
		policy.PolicyHash != doc.Workflows[0].ExecutionPolicyHash() || policy.EventID == run.Workflow.EventID {
		t.Fatalf("retry lost the original PR or workflow policy: %+v", policy)
	}
}

func TestIssuePRMetadataStoppedTaskRerunWithRoutingCorrection(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.Workflows[0].Task.PRAssignee = "maintainer"
	if doc, err = s.Workflows.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	w := doc.Workflows[0]
	run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, "reference")
	run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: "original", PolicyHash: w.ExecutionPolicyHash(), PRAssignee: "maintainer"}
	if _, err := s.SubmitWorkflowRun(t.Context(), run, f.submit); err != nil {
		t.Fatal(err)
	}
	previous := completeRecoveryRecord(t, s, "error", 1)
	const prURL = "https://github.com/acme/repo/pull/42"
	f.prs = recoveryPR("open", "null", previous.Run.GitHubIssue.Claim.Branch, "main")
	f.closingPRURL = prURL
	previous.PRURL = prURL
	previous.Outcome = "stopped"
	previous.RunError = "operator stopped task"
	previous.Run.Workflow.ResumePRURL = prURL
	if err := s.IssueClaims.Save(previous); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(t.Context()); err != nil {
		t.Fatal(err)
	}
	if current := latestRecoveryRecord(t, s); current.State != "blocked" || current.Error != previous.RunError {
		t.Fatalf("metadata failure must remain visible: state=%s error=%q", current.State, current.Error)
	}
	doc.Workflows[0].Task.PRAssignee = "replacement"
	doc.Workflows[0].Task.PRLabels = []string{"tracking"}
	if doc, err = s.Workflows.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	originalSettings := s.ReviewSettingsStatus
	s.ReviewSettingsStatus = func(ctx context.Context) (ReviewSettingsState, error) {
		settings, err := originalSettings(ctx)
		settings.GitHubIssuesEnabled = false
		return settings, err
	}
	id, err := s.submitParsedWithIssueClaim(t.Context(), nil, previous.Run, f.submit)
	if err != nil || id == "" || len(f.submissions) != 2 {
		t.Fatalf("task rerun failed: %q %v", id, err)
	}
	policy := f.submissions[1].Workflow
	if policy.ResumePRURL != previous.PRURL || policy.PRAssignee != "replacement" || len(policy.PRLabels) != 1 ||
		policy.PolicyHash != doc.Workflows[0].ExecutionPolicyHash() || policy.EventID == run.Workflow.EventID {
		t.Fatalf("retry lost the original PR or workflow policy: %+v", policy)
	}
}

func TestDisabledRepositoryPausesMonitorAndRetainedClaimAcrossRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	record := completeRecoveryRecord(t, s, localruntime.IssueChecksPending, 1)
	record.State = localruntime.IssueChecksPending
	record.PRURL = "https://github.com/acme/repo/pull/42"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")

	settings, err := s.ReviewSettingsStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	settings.DisabledRepositories = []string{"https://github.com/ACME/Repo.git"}
	s.ReviewSettingsStatus = func(context.Context) (ReviewSettingsState, error) { return settings, nil }
	s.Broker.IngestLog("task status=completed request_id=monitored pr_url=https://github.com/acme/repo/pull/42")
	runner := &stubPRMonitorRunner{result: execx.Result{Stdout: `{"state":"OPEN","title":"Monitored PR"}`}}
	poll := func(server Server) {
		t.Helper()
		monitor := PRMergeMonitor{Broker: server.Broker, Runner: runner, Logf: t.Logf, RepositoryAllowed: server.RepositoryAllowed}
		for range 2 {
			monitor.pollOnce(ctx)
			waitForHubUITest(t, time.Second, func() bool {
				monitor.mu.Lock()
				defer monitor.mu.Unlock()
				return len(monitor.inFlight) == 0
			})
		}
	}
	var requests []string
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		requests = append(requests, strings.Join(cmd.Args, " "))
		return f.Run(ctx, cmd)
	})
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 4 || !strings.Contains(requests[0], "/git/matching-refs/tags/") ||
		!strings.Contains(requests[1], "/git/tags/") || !strings.HasPrefix(requests[2], "issue view") ||
		!strings.Contains(requests[3], "--method DELETE") || f.deletes != 1 {
		t.Fatalf("expected only owned label cleanup, got %v", requests)
	}

	restarted := NewServer("", s.Broker)
	restarted.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	restarted.IssueRecovery = s.IssueRecovery
	restarted.Workflows = s.Workflows
	restarted.GitHubIssueRunner = s.GitHubIssueRunner
	restarted.ReviewSettingsStatus = s.ReviewSettingsStatus
	restarted.SubmitLocalPrompt = f.submit
	before := len(requests)
	for _, server := range []Server{s, restarted} {
		poll(server)
		for range 2 {
			if err := server.ReconcileIssueWork(ctx); err != nil {
				t.Fatal(err)
			}
		}
		for _, path := range []string{"/api/github/issues?repo=acme/repo", "/api/github/issues/17?repo=acme/repo",
			"/api/workflows/pr-options?repo=acme/repo", "/api/github/automation/retry?repo=acme/repo&number=17"} {
			response := httptest.NewRecorder()
			server.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			if response.Code != http.StatusForbidden {
				t.Fatalf("%s returned %d, want 403", path, response.Code)
			}
		}
	}
	got := latestRecoveryRecord(t, restarted)
	if got.ID != record.ID || got.RequestID != record.RequestID || got.PRURL != record.PRURL ||
		got.State != record.State || got.LabelAdded || got.UnlockPending || len(runner.Commands()) != 0 || len(requests) != before || f.deletes != 1 {
		t.Fatalf("disabled repository changed retained work or polled GitHub, record=%+v monitor=%d issue=%d cleanup=%d",
			got, len(runner.Commands()), len(requests)-before, f.deletes)
	}

	settings.DisabledRepositories = nil
	submitted := 0
	restarted.SubmitLocalPrompt = func(_ context.Context, body []byte) (string, error) {
		submitted++
		var run config.Config
		if err := json.Unmarshal(body, &run); err != nil {
			return "", err
		}
		if run.GitHubIssue.Claim.ID != record.ID || run.Workflow.EventID != record.Run.Workflow.EventID {
			t.Fatal("reenabling changed the claim or activation")
		}
		return record.RequestID, nil
	}
	if err := restarted.ReconcileIssueWork(ctx); err != nil || submitted != 1 {
		t.Fatalf("reenabled claim resumed %d times, error=%v", submitted, err)
	}
	poll(restarted)
	if len(runner.Commands()) != 2 || len(restarted.Broker.TaskList()) != 1 {
		t.Fatalf("expected resumed polling of the same task, lookups=%d tasks=%d", len(runner.Commands()), len(restarted.Broker.TaskList()))
	}
	response := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/issues/17?repo=acme/repo", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("reenabled repository detail returned %d: %s", response.Code, response.Body)
	}
}

func TestIssueRecoveryRecordsReleaseWithoutMergeTimestamp(t *testing.T) {
	t.Parallel()
	for _, state := range []string{localruntime.IssueStateMerged, localruntime.IssueStateMergedUnverified} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			s, _ := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			record.PRURL = "https://github.com/acme/repo/pull/42"
			verified := state == localruntime.IssueStateMerged
			if !verified {
				record.PRVerification = "Draft verification incomplete"
			}
			record.State = state
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Truncate(time.Second)
			s.Broker.now = func() time.Time { return now }
			s.Broker.RecordTaskRunConfig(record.RequestID, []byte(`{}`))
			s.Broker.IngestLog("task status=error request_id=" + record.RequestID + " pr_url=" + record.PRURL)
			cleanups := 0
			s.CloseTask = func(context.Context, string) error {
				t.Fatal("merge invoked explicit close cleanup")
				return nil
			}
			s.CleanupMergedTask = func(_ context.Context, requestID string) error {
				if requestID != record.RequestID {
					t.Fatalf("cleanup targeted another task: %s", requestID)
				}
				cleanups++
				return nil
			}
			for range 2 {
				if err := s.ReconcileIssueWork(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			_, hasConfig := s.Broker.TaskRunConfig(record.RequestID)
			if (cleanups == 1) != verified || cleanups > 1 || hasConfig == verified {
				t.Fatalf("verified=%t cleanups=%d run config retained=%t", verified, cleanups, hasConfig)
			}
			task, _ := s.Broker.Task(record.RequestID)
			releases := s.Broker.Snapshot().Releases
			if task.Status != "merged" || len(releases) != 1 || releases[0].PRURL != record.PRURL ||
				releases[0].MergedAt != now.Format(time.RFC3339) {
				t.Fatalf("merge without timestamp lost its release: task=%+v releases=%+v", task, releases)
			}
		})
	}
}

func TestIssueRecoveryBoundsMergeTimestampBackfill(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.State = localruntime.IssueStateMerged
	record.PRURL = "https://github.com/acme/repo/pull/42"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.Broker.now = func() time.Time { return now }
	polls := 0
	s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
		if strings.Contains(strings.Join(cmd.Args, " "), "/pulls/42") {
			polls++
			return execx.Result{}, errors.New("merge timestamp unavailable")
		}
		return f.Run(ctx, cmd)
	})
	for _, step := range []struct {
		advance time.Duration
		polls   int
	}{
		{0, 1},
		{time.Minute, 1},
		{retainedIssuePRPollInterval, 2},
		{defaultClosedTaskRetention, 2},
	} {
		now = now.Add(step.advance)
		if err := s.ReconcileIssueWork(t.Context()); err != nil || polls != step.polls {
			t.Fatalf("backfill after %v: polls=%d want=%d err=%v", step.advance, polls, step.polls, err)
		}
	}
	if tasks := s.snapshot().Tasks; len(tasks) != 0 {
		t.Fatalf("terminal task card did not expire: %+v", tasks)
	}
}

func TestIssueRecoveryDisablesTaskRetryWhenLinkedPRBlocksRecovery(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 1)
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.State, record.Incident = "blocked", localruntime.IssueIncidentHumanAction
	record.RunError = "worker requires human action"
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(record.Run)
	if err != nil {
		t.Fatal(err)
	}
	s.Broker.RecordTaskRunConfig(record.RequestID, body)
	s.Broker.IngestLog("task status=error request_id=" + record.RequestID + " pr_url=" + record.PRURL)
	now := time.Now().Add(-time.Second)
	s.Broker.now = func() time.Time { return now }
	for i, tc := range []struct{ state, base, blocker string }{
		{"closed", "main", "reopen the existing pull request"},
		{"open", "other", "retarget the existing pull request"},
		{"open", "main", ""},
	} {
		t.Run(tc.state+"/"+tc.base, func(t *testing.T) {
			if i > 0 {
				now = now.Add(retainedIssuePRPollInterval)
			}
			f.prs = recoveryPR(tc.state, "null", record.Run.GitHubIssue.Claim.Branch, tc.base)
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			tasks := s.snapshot().Tasks
			if len(tasks) != 1 || tasks[0].CanRerun != (tc.blocker == "") || !strings.Contains(tasks[0].Error, tc.blocker) ||
				tasks[0].IssueAttempts[0].Error != record.RunError {
				t.Fatalf("wrong retry eligibility or missing attempt evidence: %+v", tasks)
			}
		})
	}
}

func TestIssueRecoveryResumesChecksOnlyAfterLinkedPRBlockerClears(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, localruntime.IssueChecksPending, 1)
	record.PRURL = "https://github.com/acme/repo/pull/42"
	record.State, record.UnlockPending = localruntime.IssueChecksPending, false
	quota := &githubutil.RateLimitError{RetryAt: time.Now().Add(-time.Second)}
	record.RecordRecoveryFailure(quota, quota.RetryAt.Add(-time.Minute), quota.RetryAt)
	// Older claims can have the blocker without its recovery disposition.
	record.PRRecoveryBlocker = (issuePullRequest{URL: record.PRURL, BaseBranch: "main", Closed: true}).recoveryBlocker(record.Run.GitHubIssue).Error()
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s.Broker.now = func() time.Time { return now }

	for _, tc := range []struct{ state, base, blocker string }{
		{"closed", "main", "reopen the existing pull request"},
		{"open", "other", "retarget the existing pull request"},
		{"open", "main", ""},
	} {
		t.Run(tc.state+"/"+tc.base, func(t *testing.T) {
			now = now.Add(retainedIssuePRPollInterval)
			f.prs = recoveryPR(tc.state, "null", record.Run.GitHubIssue.Claim.Branch, tc.base)
			before := len(f.submissions)
			observedAfter := time.Now()
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.state == "closed" {
				now = now.Add(retainedIssuePRPollInterval)
				path := filepath.Join(s.IssueClaims.Root, "instance")
				if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
					t.Fatal(err)
				}
				if err := s.ReconcileIssueWork(t.Context()); err == nil || !strings.Contains(err.Error(), "load issue owner: ") {
					t.Fatalf("reconcile owner file error = %v", err)
				}
				if err := os.WriteFile(path, fmt.Appendf(nil, "%q", record.InstanceID), 0600); err != nil {
					t.Fatal(err)
				}
			}
			claim := latestRecoveryRecord(t, s)
			delta := len(f.submissions) - before
			if tc.blocker == "" {
				if delta != 1 || claim.PRRecoveryBlocker != "" || claim.RequestID != record.RequestID {
					t.Fatalf("corrected PR did not resume the same task: claim=%+v, submissions=%d", claim, delta)
				}
				return
			}
			tasks := s.snapshot().Tasks
			if !claim.NextAttemptAt.Equal(record.NextAttemptAt) || claim.Failures != record.Failures {
				t.Fatalf("blocked PR scheduled a retry: retry at=%v failures=%d", claim.NextAttemptAt, claim.Failures)
			}
			if delta != 0 || !strings.Contains(claim.PRRecoveryBlocker, tc.blocker) || len(tasks) != 1 ||
				tasks[0].IssueState != "blocked" || tasks[0].CanRerun || !strings.Contains(tasks[0].Error, tc.blocker) {
				t.Fatalf("blocked PR resumed or rendered as active: blocker=%q, submissions=%d, tasks=%+v", claim.PRRecoveryBlocker, delta, tasks)
			}
			response := httptest.NewRecorder()
			s.Handler().ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/github/automation", nil))
			var body struct {
				Claims []struct {
					LastRecoveryFailure *localruntime.IssueRecoveryFailure
				}
			}
			if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK || len(body.Claims) != 1 {
				t.Fatalf("automation response = %d %s (%v)", response.Code, response.Body.String(), err)
			}
			failure := body.Claims[0].LastRecoveryFailure
			if failure == nil || failure.Disposition != "blocked" || !failure.RetryAt.IsZero() ||
				failure.At.Before(observedAfter) || failure.At.After(time.Now()) || !strings.Contains(failure.Error, tc.blocker) {
				t.Fatalf("automation status lost the latest PR blocker: %+v", failure)
			}
		})
	}
}

func TestIssueRecoveryPausesFailedAttemptWhileLinkedPRIsBlocked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		state, base, action string
		linked              bool
	}{
		{"closed", "main", "reopen the existing pull request", true},
		{"open", "other", "retarget the existing pull request", true},
		{"closed", "main", "reopen the existing pull request", false},
		{"open", "other", "retarget the existing pull request", false},
	} {
		t.Run(fmt.Sprintf("%s/%s/linked=%t", tc.state, tc.base, tc.linked), func(t *testing.T) {
			t.Parallel()
			s, f := recoveryServer(t)
			reconcileOrAdmitTestIssue(t.Context(), s)
			record := completeRecoveryRecord(t, s, "error", 1)
			const prURL = "https://github.com/acme/repo/pull/42"
			if tc.linked {
				record.PRURL = prURL
			}
			record.PRVerification = "Verify the draft checks."
			record.RunError = "previous verification attempt failed"
			record.NextAttemptAt = time.Now().Add(-time.Minute)
			if err := s.IssueClaims.Save(record); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			s.Broker.now = func() time.Time { return now }
			f.prs = recoveryPR(tc.state, "null", record.Run.GitHubIssue.Claim.Branch, tc.base)
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := latestRecoveryRecord(t, s)
			if len(f.submissions) != 1 || got.PRURL != prURL || got.Incident != record.Incident || got.RunError != record.RunError ||
				!strings.Contains(got.PRRecoveryBlocker, tc.action) {
				t.Fatalf("linked PR blocker changed the failed attempt or dispatched a retry: %+v", got)
			}
			tasks := s.snapshot().Tasks
			if len(tasks) != 1 || tasks[0].CanRerun || tasks[0].IssuePRRecoveryBlocker != got.PRRecoveryBlocker {
				t.Fatalf("blocked task is missing its recovery action: %+v", tasks)
			}
			f.prs = recoveryPR("open", "null", record.Run.GitHubIssue.Claim.Branch, "main")
			now = now.Add(retainedIssuePRPollInterval)
			if err := s.ReconcileIssueWork(t.Context()); err != nil {
				t.Fatal(err)
			}
			got = latestRecoveryRecord(t, s)
			if len(f.submissions) != 2 || got.PRRecoveryBlocker != "" || got.PRURL != prURL ||
				issueTaskID(got.Run.GitHubIssue, got.Run.Workflow) != issueTaskID(record.Run.GitHubIssue, record.Run.Workflow) {
				t.Fatalf("corrected PR did not resume the same issue task: %+v", got)
			}
		})
	}
}

func TestIssueRecoveryReleasesAbandonedAdmission(t *testing.T) {
	t.Parallel()
	t.Run("disabled workflow", func(t *testing.T) {
		testIssueRecoveryReleasesAbandonedAdmission(t, false)
	})
	t.Run("closed issue", func(t *testing.T) {
		testIssueRecoveryReleasesAbandonedAdmission(t, true)
	})
}

func testIssueRecoveryReleasesAbandonedAdmission(t *testing.T, closeIssue bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		doc, err := s.Workflows.Store.Load()
		if err != nil {
			t.Fatal(err)
		}
		w := doc.Workflows[0]
		run := issueRunConfig(GitHubRepo{FullName: w.Repository, DefaultBranch: "main"}, f.issue, "reference")
		run.Workflow = &config.WorkflowRunConfig{ID: w.ID, EventID: "issue-17", PolicyHash: w.ExecutionPolicyHash()}
		s.GitHubCooldown = &githubutil.Cooldown{Logf: t.Logf}
		seed := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/other/issues/18/comments"}}
		merge := execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", "repos/acme/other/pulls/42/merge"}}
		const trace = "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"
		admissions, merges := 0, 0
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			switch {
			case slices.Equal(cmd.Args, seed.Args):
				return execx.Result{Stderr: strings.Repeat(trace, 5)}, nil
			case slices.Equal(cmd.Args, merge.Args):
				merges++
				return execx.Result{Stderr: trace}, nil
			case slices.Contains(cmd.Args, "repos/acme/repo/issues/17/comments"):
				return execx.Result{Stdout: "[]", Stderr: trace}, nil
			case slices.Contains(cmd.Args, "repos/acme/repo/git/tags"):
				admissions++
			}
			return f.Run(ctx, cmd)
		})
		if _, err := s.runIssueGH(t.Context(), seed); err != nil {
			t.Fatal(err)
		}
		var pacing *githubutil.WritePacingError
		if _, err := s.admitDurableIssue(t.Context(), run, ReviewSettingsState{}, "octocat", s.SubmitLocalPrompt); !errors.As(err, &pacing) || admissions != 0 {
			t.Fatalf("admission did not park: writes=%d err=%v", admissions, err)
		}
		time.Sleep(time.Until(pacing.RetryAt))
		mergeCtx := githubutil.WithWriteReservation(t.Context(), "fixture-merge")
		attemptMerge := func() error {
			_, err := s.GitHubCooldown.RunOrDeferAfterWriteSlot(mergeCtx, s.GitHubIssueRunner, merge, false, nil, time.Minute)
			return err
		}
		if err := attemptMerge(); !errors.As(err, &pacing) || merges != 0 {
			t.Fatalf("merge bypassed the live admission: merges=%d err=%v", merges, err)
		}
		expectedError := "automatic issue retry requires an enabled workflow"
		if closeIssue {
			f.issue.State = "CLOSED"
			expectedError = errIssueRetryClosed.Error()
		} else {
			doc.Workflows[0].Enabled = false
			if _, err := s.Workflows.Store.Save(doc); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
		record := latestRecoveryRecord(t, s)
		if record.State != "blocked" || record.Error != expectedError ||
			!record.NextAttemptAt.IsZero() || admissions != 0 || len(f.submissions) != 0 {
			t.Fatalf("recovery did not stop admission: record=%+v writes=%d submissions=%d", record, admissions, len(f.submissions))
		}
		time.Sleep(time.Until(pacing.RetryAt))
		s.GitHubCooldown.HoldWriteReservation("fixture-merge")
		if err := attemptMerge(); err != nil || merges != 1 {
			t.Fatalf("skipped admission still blocked merge: merges=%d err=%v", merges, err)
		}
	})
}

func TestIssueRecoveryReleasesSkippedLabelRemoval(t *testing.T) {
	t.Parallel()
	t.Run("absent label", func(t *testing.T) {
		testIssueRecoveryReleasesSkippedLabelRemoval(t, false)
	})
	t.Run("changed owner", func(t *testing.T) {
		testIssueRecoveryReleasesSkippedLabelRemoval(t, true)
	})
}

func testIssueRecoveryReleasesSkippedLabelRemoval(t *testing.T, changeOwner bool) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		s, f := recoveryServer(t)
		reconcileOrAdmitTestIssue(t.Context(), s)
		record := completeRecoveryRecord(t, s, "no_changes", 1)
		s.GitHubCooldown = &githubutil.Cooldown{Logf: t.Logf}
		seed := execx.Command{Name: "gh", Args: []string{"api", "--method", "POST", "repos/acme/other/issues/18/comments"}}
		merge := execx.Command{Name: "gh", Args: []string{"api", "--method", "PUT", "repos/acme/other/pulls/42/merge"}}
		const trace = "* Request to https://api.github.com/fixture\n< HTTP/2.0 200 OK\n* Request took 1ms\n"
		merges := 0
		s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
			switch {
			case slices.Equal(cmd.Args, seed.Args):
				return execx.Result{Stderr: strings.Repeat(trace, 5)}, nil
			case slices.Equal(cmd.Args, merge.Args):
				merges++
				return execx.Result{Stderr: trace}, nil
			default:
				return f.Run(ctx, cmd)
			}
		})
		if _, err := s.runIssueGH(t.Context(), seed); err != nil {
			t.Fatal(err)
		}
		var pacing *githubutil.WritePacingError
		if err := s.unlockIssue(t.Context(), &record); !errors.As(err, &pacing) || f.deletes != 0 {
			t.Fatalf("label removal did not park: deletes=%d err=%v", f.deletes, err)
		}
		retryAt := pacing.RetryAt
		mergeCtx := githubutil.WithWriteReservation(t.Context(), "fixture-merge")
		attemptMerge := func() error {
			_, err := s.GitHubCooldown.RunOrDeferAfterWriteSlot(mergeCtx, s.GitHubIssueRunner, merge, false, nil, time.Minute)
			return err
		}
		time.Sleep(time.Until(retryAt))
		if err := attemptMerge(); !errors.As(err, &pacing) || merges != 0 {
			t.Fatalf("merge bypassed the live cleanup retry: merges=%d err=%v", merges, err)
		}
		if changeOwner {
			for sha, message := range f.tags {
				f.tags[sha] = strings.Replace(message, record.InstanceID, "other-instance", 1)
			}
			s.ReviewSettingsStatus = func(context.Context) (ReviewSettingsState, error) {
				return ReviewSettingsState{DisabledRepositories: []string{"acme/repo"}}, nil
			}
		} else {
			f.issue.Labels = nil
		}
		if err := s.ReconcileIssueWork(t.Context()); err != nil {
			t.Fatal(err)
		}
		record = latestRecoveryRecord(t, s)
		if record.UnlockPending || record.LabelAdded || f.deletes != 0 {
			t.Fatalf("recovery did not clear cleanup intent: pending=%t added=%t deletes=%d", record.UnlockPending, record.LabelAdded, f.deletes)
		}
		time.Sleep(time.Until(pacing.RetryAt))
		s.GitHubCooldown.HoldWriteReservation("fixture-merge")
		if err := attemptMerge(); err != nil || merges != 1 {
			t.Fatalf("skipped cleanup still blocked merge: merges=%d err=%v", merges, err)
		}
	})
}

func TestIssueRecoveryWakesForPacedWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		mutation string
		unlock   bool
	}{
		{name: "manual admission", mutation: "--method POST repos/acme/repo/git/tags"},
		{name: "label cleanup", mutation: "--method DELETE repos/acme/repo/issues/17/labels/", unlock: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				s, f := recoveryServer(t)
				start := func() (string, error) {
					settings, err := s.ReviewSettingsStatus(t.Context())
					if err != nil {
						t.Fatal(err)
					}
					run := issueRunConfig(GitHubRepo{FullName: "acme/repo", DefaultBranch: "main"}, f.issue, "reference")
					return s.claimAndSubmitIssueMode(t.Context(), run, settings, "octocat", s.SubmitLocalPrompt, true)
				}
				if tc.unlock {
					if _, err := start(); err != nil {
						t.Fatal(err)
					}
					record := completeRecoveryRecord(t, s, "no_changes", 1)
					record.NextAttemptAt = time.Now().Add(2 * time.Minute)
					if err := s.IssueClaims.Save(record); err != nil {
						t.Fatal(err)
					}
				}
				probes := make(chan time.Time, 16)
				permitReleased := make(chan struct{})
				cooldown := &githubutil.Cooldown{Logf: t.Logf}
				holding := make(chan struct{})
				go func() {
					holder := githubIssueRunnerFunc(func(context.Context, execx.Command) (execx.Result, error) {
						close(holding)
						<-permitReleased
						return execx.Result{}, nil
					})
					_, err := cooldown.Run(t.Context(), holder, execx.Command{Name: "gh", Args: []string{"api", "repos/acme/other"}}, false)
					if err != nil {
						t.Errorf("permit holder: %v", err)
					}
				}()
				<-holding
				release := sync.OnceFunc(func() { close(permitReleased) })
				defer release()
				const admissionWait = time.Millisecond
				writes := 0
				writeRunner := githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					writes++
					return f.Run(ctx, cmd)
				})
				s.GitHubIssueRunner = githubIssueRunnerFunc(func(ctx context.Context, cmd execx.Command) (execx.Result, error) {
					if strings.Contains(strings.Join(cmd.Args, " "), tc.mutation) {
						probes <- time.Now()
						return cooldown.RunWriteWithTimeout(ctx, writeRunner, cmd, false, admissionWait)
					}
					return f.Run(ctx, cmd)
				})
				maintenance := make(chan struct{}, 4)
				s.MaintainIssueWorkspaces = func(context.Context) { maintenance <- struct{}{} }
				ctx, cancel := context.WithCancel(t.Context())
				done := make(chan struct{})
				go func() {
					defer close(done)
					s.runIssueRecovery(ctx)
				}()
				defer func() {
					cancel()
					<-done
				}()
				synctest.Wait()
				if !tc.unlock {
					// Start while recovery is idle with no timer armed.
					var deferred *issueAdmissionDeferredError
					if _, err := start(); !errors.As(err, &deferred) {
						t.Fatalf("expected a retained manual admission: %v", err)
					}
				}
				time.Sleep(admissionWait)
				synctest.Wait()
				before := latestRecoveryRecord(t, s)
				deadline := before.NextAttemptAt
				if tc.unlock {
					deadline = before.NextUnlockAt
				}
				if len(probes) != 1 {
					t.Fatalf("initial pacing probes=%d, want 1", len(probes))
				}
				if first := <-probes; !deadline.Equal(first.Add(admissionWait + 150*time.Millisecond)) {
					t.Fatalf("initial pacing probe=%v, deadline=%v", first, deadline)
				}

				time.Sleep(time.Until(deadline) - time.Nanosecond)
				synctest.Wait()
				if len(probes) != 0 {
					t.Fatalf("write retried before deadline: %d probes", len(probes))
				}
				time.Sleep(2 * time.Nanosecond)
				synctest.Wait()
				if len(probes) != 1 {
					t.Fatalf("expected one probe at deadline %v, got %d", deadline, len(probes))
				}
				if retry := <-probes; !retry.Equal(deadline) {
					t.Fatalf("first retry at %v, want %v", retry, deadline)
				}
				time.Sleep(admissionWait)
				synctest.Wait()
				lock, err := s.IssueClaims.TryControlLock(localruntime.IssueExecutionKey(before.Run.GitHubIssue))
				if err != nil || lock == nil {
					t.Fatalf("acquire control lock: %v", err)
				}
				time.Sleep(2 * issueRecoveryRetryInterval)
				synctest.Wait()
				if err := lock.Close(); err != nil {
					t.Fatal(err)
				}
				if len(probes) != 0 {
					t.Fatalf("write retried with control lock held: %d probes", len(probes))
				}

				time.Sleep(700 * time.Millisecond)
				synctest.Wait()
				if len(probes) != 0 {
					t.Fatalf("busy permit caused rapid retries: %d probes", len(probes))
				}
				time.Sleep(400 * time.Millisecond)
				synctest.Wait()
				if len(probes) != 1 {
					t.Fatalf("expected another bounded retry while permit was busy: %d probes", len(probes))
				}

				if writes != 0 {
					t.Fatalf("busy permit admitted %d writes", writes)
				}
				release()
				time.Sleep(2 * time.Second)
				synctest.Wait()
				after := latestRecoveryRecord(t, s)
				if !tc.unlock {
					// The scripted submitter has no worker. Hold its lock to model
					// a live submission when the next periodic scan runs.
					lock, err := s.IssueClaims.TryLock(localruntime.IssueExecutionKey(after.Run.GitHubIssue))
					if err != nil || lock == nil {
						t.Fatalf("acquire worker lock: %v", err)
					}
					defer lock.Close()
				}
				if len(maintenance) != 1 {
					t.Fatalf("deadline scans ran workspace maintenance %d times, want startup only", len(maintenance))
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				cancel()
				<-done
				if len(maintenance) != 2 {
					t.Fatalf("expected startup and periodic maintenance scans, got %d", len(maintenance))
				}
				if writes != 1 || len(probes) != 2 || len(f.submissions) != 1 || len(f.refs) != 1 ||
					after.ID != before.ID || after.Run.GitHubIssue.Claim.Attempt != before.Run.GitHubIssue.Claim.Attempt {
					t.Fatalf("recovery duplicated or changed claim: probes=%d, submissions=%d, refs=%d, claim=%+v",
						len(probes), len(f.submissions), len(f.refs), after)
				}
				if tc.unlock && (f.deletes != 1 || after.UnlockPending || after.LabelAdded || !after.NextUnlockAt.IsZero()) {
					t.Fatalf("expected one completed label removal: deletes=%d, claim=%+v", f.deletes, after)
				}
			})
		})
	}
}

func TestIssueFailureDeadlineSurvivesRetryAndRestart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(ctx, s)
	first := completeRecoveryRecord(t, s, "error", 0)
	first.RecordTaskFailure(first.StoppedAt)
	if err := s.IssueClaims.Save(first); err != nil {
		t.Fatal(err)
	}
	expireIssueRetry(t, s, first.ID)
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	retry := completeRecoveryRecord(t, s, "error", 0)
	retry.RunError = "second failure"
	retry.State = "retry_wait"
	deadline := first.StoppedAt.Add(localruntime.TaskExecutionLimit)
	retry.NextAttemptAt = deadline.Add(time.Hour)
	if retry.ID == first.ID || retry.RequestID == first.RequestID ||
		retry.FailureChainID != first.ID || !retry.TaskFailureDeadline().Equal(deadline) {
		t.Fatalf("retry did not inherit failure window: %+v", retry)
	}
	if err := s.IssueClaims.Save(retry); err != nil {
		t.Fatal(err)
	}

	s.Broker = NewBroker()
	s.IssueClaims = &localruntime.IssueClaimStore{Root: s.IssueClaims.Root}
	now := deadline.Add(-time.Minute)
	s.Broker.now = func() time.Time { return now }
	diagnoses := make(map[string]bool)
	s.DiagnoseIssueTimeout = func(record localruntime.IssueClaimRecord) error {
		diagnoses[record.TimeoutDiagnosticID()] = true
		return nil
	}
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if got := latestRecoveryRecord(t, s); got.TimeoutReason != "" || len(f.submissions) != 2 {
		t.Fatalf("retry changed before deadline: %+v", got)
	}
	now = deadline
	for range 3 {
		if err := s.ReconcileIssueWork(ctx); err != nil {
			t.Fatal(err)
		}
	}
	got := latestRecoveryRecord(t, s)
	if got.Outcome != "stopped" || got.TimeoutReason != localruntime.TaskFailureTimeout || got.RunError != "second failure" ||
		!got.StoppedAt.Equal(deadline) || !got.NextAttemptAt.IsZero() || got.UnlockPending ||
		len(f.submissions) != 2 || len(diagnoses) != 1 || !diagnoses[first.TimeoutDiagnosticID()] {
		t.Fatalf("expired retry = %+v, submissions = %d, diagnoses = %v", got, len(f.submissions), diagnoses)
	}
}

func TestConfirmedIssueMergeWinsFailureDeadline(t *testing.T) {
	t.Parallel()
	s, f := recoveryServer(t)
	reconcileOrAdmitTestIssue(t.Context(), s)
	record := completeRecoveryRecord(t, s, "error", 0)
	record.RecordTaskFailure(record.StoppedAt)
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	deadline := record.TaskFailureDeadline()
	s.Broker.now = func() time.Time { return deadline }
	prURL := "https://github.com/acme/repo/pull/42"
	if err := s.saveObservedIssueMerge(record, issuePullRequest{URL: prURL, MergedAt: deadline}); err != nil {
		t.Fatal(err)
	}
	s.DiagnoseIssueTimeout = func(localruntime.IssueClaimRecord) error {
		t.Error("confirmed merge was sent to timeout diagnosis")
		return nil
	}
	// Replay recovery with its stale retry snapshot after the durable merge.
	if err := s.reconcileIssueRecord(t.Context(), record); err != nil {
		t.Fatal(err)
	}
	s.Broker.IngestLog("task status=start request_id=" + record.RequestID)
	got := latestRecoveryRecord(t, s)
	snapshot := s.snapshot()
	if !got.PRMerged() || got.TimeoutReason != "" || got.UnlockPending || len(f.submissions) != 1 ||
		snapshot.Stats.ActiveTasks != 0 || snapshot.Stats.CompletedTasks != 1 {
		t.Fatalf("merge did not settle expired retry: claim=%+v, stats=%+v", got, snapshot.Stats)
	}
}

func TestExpiredRetainedChecksReleaseWorkflowTaskCapacity(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, f := recoveryServer(t)
	record := savedWatchedIssue(t, s, f)
	engine := s.Workflows
	doc, err := engine.Store.Load()
	if err != nil {
		t.Fatal(err)
	}
	doc.Workflows[0].TaskCap = new(1)
	if _, err := engine.Store.Save(doc); err != nil {
		t.Fatal(err)
	}
	policy := record.Run.Workflow
	item := workflow.Item{Kind: "issue", Repository: record.Run.GitHubIssue.Repository, Number: record.Run.GitHubIssue.Number}
	if err := engine.PrepareIssueRecovery(policy.ID, policy.PolicyHash, policy.EventID, "", item, nil); err != nil {
		t.Fatal(err)
	}
	engine.Fetch = func(context.Context, string, workflow.ScanNeeds) ([]workflow.Item, error) { return nil, nil }
	engine.Reconcile = func(string) (string, error) { return record.RequestID, nil }
	if err := engine.Complete(policy.EventID, workflow.Outcome{Status: workflow.OutcomeChecksPending, PRURL: record.PRURL}); err != nil {
		t.Fatal(err)
	}
	if err := engine.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	item.Number++
	reserve := func() error {
		return engine.PrepareIssueRecovery(policy.ID, policy.PolicyHash, "next-issue", "", item, nil)
	}
	if err := reserve(); !errors.Is(err, workflow.ErrTaskCapReached) {
		t.Fatalf("expected parked issue to hold workflow capacity, got %v", err)
	}
	record.RecordTaskFailure(time.Now().UTC().Add(-localruntime.TaskExecutionLimit))
	if err := s.IssueClaims.Save(record); err != nil {
		t.Fatal(err)
	}
	if err := s.ReconcileIssueWork(ctx); err != nil {
		t.Fatal(err)
	}
	if stopped := latestRecoveryRecord(t, s); stopped.TimeoutReason != localruntime.TaskFailureTimeout || stopped.Outcome != "stopped" {
		t.Fatalf("expired checks claim = %+v", stopped)
	}
	if err := reserve(); err != nil {
		t.Fatalf("expired claim still held workflow capacity: %v", err)
	}
}
