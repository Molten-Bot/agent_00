package workflow

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
)

func IsInputEvent(event string) bool {
	return event == "app.prompt" || event == "app.json" || event == "app.chat" || event == "app.library"
}

// InputWorkflow selects repository constraints for an app submission.
// Ambiguous overrides are rejected rather than dispatching duplicate tasks.
func (e *Engine) InputWorkflow(repository, source string) (*Definition, error) {
	if !IsInputEvent("app."+source) || !e.Enabled() {
		return nil, nil
	}
	doc, err := e.Store.Load()
	if err != nil {
		return nil, err
	}
	var selected *Definition
	for _, w := range doc.Workflows {
		if w.Enabled && w.Trigger.Event == "app."+source && CanonicalRepository(w.Repository) == CanonicalRepository(repository) {
			if selected != nil {
				return nil, fmt.Errorf("multiple enabled %s workflows match this repository; pause all but one", source)
			}
			copy := w
			selected = &copy
		}
	}
	return selected, nil
}

// DispatchInput journals submission before enqueueing, using the same completion
// and merge gates as scheduled and GitHub-triggered work.
func (e *Engine) DispatchInput(ctx context.Context, w Definition, input config.Config, submit func(Run) (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !IsInputEvent(w.Trigger.Event) || !e.StillEnabled(w) {
		return "", fmt.Errorf("input workflow changed or is disabled")
	}
	doc, err := e.Store.Load()
	if err != nil {
		return "", err
	}
	return e.dispatch(w, doc.DefaultExecution.compose(w), Item{Repository: w.Repository, Kind: "app", Title: "In-app submission"}, "In-app submission", "", &input, submit)
}

func (r Run) InputConfig(input config.Config) config.Config {
	w, policy := r.Workflow, r.ReviewPolicy()
	original := input.Prompt
	if instructions := strings.TrimSpace(w.Task.Instructions); instructions != "" {
		original, _ = strings.CutSuffix(original, config.InputWorkflowInstructionsSeparator+instructions)
	}
	input.Workflow = &config.WorkflowRunConfig{
		ID: w.ID, Name: w.Name, EventID: r.ID, Instructions: input.Prompt, OriginalInputPrompt: original,
		DefaultApplied: true, ReviewCycles: policy.ReviewCycles, ReviewAgent: policy.ReviewAgent,
		PRAssignee: w.Task.PRAssignee, PRLabels: w.Task.PRLabels, PolicyHash: w.ExecutionPolicyHash(),
	}
	return input
}

// FailedNoOp reports a worker failure that left no changes or pull request.
func (o Outcome) FailedNoOp() bool {
	return o.Status == "failed" && o.NoChanges && o.PRURL == ""
}

// FailedInputNoOp identifies a retained app submission that needs repository changes.
func (r Run) FailedInputNoOp() bool {
	return r.Item.Kind == "app" && r.RequestID != "" && r.Input != nil && !r.InputForgotten &&
		r.Status != "completed" && r.LinkedPRURL() == "" &&
		r.Outcome != nil && r.Outcome.FailedNoOp()
}

// DraftInputConfig restores only the published PR when the original input
// predates input retention. The worker resumes checks and review on that PR.
func (r Run) DraftInputConfig() (config.Config, bool) {
	target := r.LinkedPRURL()
	if r.Item.Kind != "app" || !IsInputEvent(r.Workflow.Trigger.Event) || r.InputForgotten ||
		r.RequestID == "" || r.Item.Repository == "" || r.PRMergeConfirmed() ||
		!strings.EqualFold(githubutil.PullRequestRepository(target), r.Item.Repository) {
		return config.Config{}, false
	}
	input := config.Config{
		RepoURL:      "https://github.com/" + r.Item.Repository,
		Prompt:       "Review the changes already published on this pull request.",
		TargetSubdir: r.Workflow.Task.TargetSubdir,
		Complexity:   r.Workflow.Task.Complexity,
		Draft:        r.Workflow.Task.Draft,
	}
	if instructions := strings.TrimSpace(r.Workflow.Task.Instructions); instructions != "" {
		input.Prompt += config.InputWorkflowInstructionsSeparator + instructions
	}
	if r.Input != nil {
		input = *r.Input
	}
	c := r.InputConfig(input)
	c.Workflow.ResumePRURL = target
	c.ApplyDefaults()
	return c, true
}

const inputRequestPrefix = "local-workflow-"

func (r Run) InputRequestID() string { return inputRequestPrefix + r.ID }

func IsQueuedInputRequest(id string) bool { return strings.HasPrefix(id, inputRequestPrefix) }

// BindInput reserves the request identity before scheduler admission.
func (e *Engine) BindInput(eventID, requestID, attempt string) error {
	_, err := e.BindInputForAdmission(eventID, requestID, attempt, false)
	return err
}

// ResumeInputWorkspace attaches a replacement worker to the same activation
// after an interrupted workspace retry. Publication and terminal outcomes
// already recorded in the workflow journal take precedence over the retry.
func (e *Engine) ResumeInputWorkspace(eventID, requestID, attempt string) error {
	_, err := e.BindInputForAdmission(eventID, requestID, attempt, true)
	return err
}

// BindInputForAdmission reports whether this attempt has a replayable queue entry.
func (e *Engine) BindInputForAdmission(eventID, requestID, attempt string, resumeWorkspace bool) (bool, error) {
	waiting := false
	err := e.transaction(func(s *State) error {
		r := s.run(eventID)
		if r == nil {
			if resumeWorkspace || IsQueuedInputRequest(requestID) {
				return ErrActivationNotFound
			}
			return errJournalUnchanged
		}
		if r.Item.Kind != "app" || r.Input == nil {
			return errJournalUnchanged
		}
		if resumeWorkspace {
			if r.RequestID != requestID || r.InputForgotten || r.Outcome != nil || r.LinkedPRURL() != "" ||
				(r.Status != "dispatching" && r.Status != "running") {
				return ErrActivationNotFound
			}
			r.InputAttempt, r.InputWaiting = attempt, false
			return nil
		}
		recovering := r.InputWaiting && r.InputAttempt == "" && r.RequestID == requestID && r.Outcome == nil && r.LinkedPRURL() == ""
		if r.Status != "dispatching" || (r.RequestID != "" && !recovering) {
			return ErrActivationNotFound
		}
		if prior := s.run(r.RetryOf); prior != nil && prior.RequestID == requestID {
			r.TimingWait = prior.TimingWait
			prior.Status, prior.Reason = "completed", "Superseded by same-task retry"
		}
		r.RequestID, r.InputAttempt = requestID, attempt
		r.InputWaiting = r.RetryOf == "" && r.LinkedPRURL() == ""
		waiting = r.InputWaiting
		return nil
	})
	return waiting && err == nil, err
}

// StartInput durably closes the replay window before the first worker runs.
func (e *Engine) StartInput(eventID, requestID, attempt string) error {
	return e.transaction(func(s *State) error {
		r := s.run(eventID)
		if r == nil || r.RequestID != requestID || r.InputAttempt != attempt || r.Outcome != nil ||
			(r.Status != "running" && r.Status != "dispatching") {
			return ErrActivationNotFound
		}
		if !r.InputWaiting {
			return errJournalUnchanged
		}
		r.InputWaiting = false
		return nil
	})
}

// StopWaitingInput persists an operator stop before the scheduler wait is canceled.
func (e *Engine) StopWaitingInput(requestID string) error {
	return e.transaction(func(s *State) error {
		for i := range s.Runs {
			r := &s.Runs[i]
			if r.RequestID == requestID && r.InputWaiting && r.Outcome == nil {
				r.InputWaiting = false
				r.Outcome = &Outcome{Status: "failed", Reason: "Task was stopped by operator", CompletedAt: e.now()}
				return nil
			}
		}
		return errJournalUnchanged
	})
}

// RecordInputPR checkpoints publication before checks or review can fail.
func (e *Engine) RecordInputPR(eventID, requestID, prURL string) error {
	return e.transaction(func(s *State) error {
		r := s.run(eventID)
		if r == nil || r.Item.Kind != "app" || r.Input == nil {
			return errJournalUnchanged
		}
		if r.RequestID != requestID || !strings.EqualFold(githubutil.PullRequestRepository(prURL), r.Item.Repository) {
			return fmt.Errorf("pull request does not match the app workflow activation")
		}
		if r.PRURL == prURL {
			return errJournalUnchanged
		}
		r.PRURL = prURL
		return nil
	})
}

// ForgetInput removes the retry input for a task explicitly removed by the operator.
func (e *Engine) ForgetInput(requestID string) error {
	return e.transaction(func(s *State) error {
		changed := false
		for i := range s.Runs {
			r := &s.Runs[i]
			if r.Item.Kind == "app" && r.RequestID == requestID && !r.InputForgotten {
				r.Input = nil
				r.InputForgotten = true
				changed = true
			}
		}
		if !changed {
			return errJournalUnchanged
		}
		return nil
	})
}

func (e *Engine) logInputFailure(r Run, reason string) {
	if e.Logf != nil {
		e.Logf("task status=error request_id=%s err=%q", r.InputRequestID(), reason)
	}
}

// DispatchRetry gives an eligible retry its own operational receipt without
// reading a completed activation. The saved fingerprint binds the retry to the
// original workflow policy, and Tick still enforces current merge gates.
func (e *Engine) DispatchRetry(ctx context.Context, id, policy, priorEvent string, item Item, execution *ExecutionPolicy, submit func(Run) (string, error)) (string, error) {
	return e.dispatchRetry(ctx, id, policy, priorEvent, item, execution, nil, submit)
}

func (e *Engine) DispatchInputRetry(ctx context.Context, input config.Config, item Item, submit func(Run) (string, error)) (string, error) {
	policy := input.Workflow
	input.Workflow = nil
	return e.dispatchRetry(ctx, policy.ID, policy.PolicyHash, policy.EventID, item, CapturedExecution(policy), &input, submit)
}

func (e *Engine) dispatchRetry(ctx context.Context, id, policy, priorEvent string, item Item, execution *ExecutionPolicy, input *config.Config, submit func(Run) (string, error)) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	doc, err := e.Store.Load()
	if err != nil {
		return "", err
	}
	for _, w := range doc.Workflows {
		if w.ID == id && (w.Merge.Enabled || execution != nil) && w.ExecutionPolicyHash() == policy && CanonicalRepository(w.Repository) == CanonicalRepository(item.Repository) {
			if execution != nil && e.Enabled != nil && e.Allowed != nil && !e.StillEnabled(w) {
				break
			}
			w.Enabled = true
			if input != nil && IsInputEvent(w.Trigger.Event) {
				item.Kind = "app"
				return e.dispatch(w, execution, item, "Workflow retry", priorEvent, input, submit)
			}
			return e.dispatch(w, execution, item, "Workflow retry", priorEvent, nil, submit)
		}
	}
	// A retained draft needs its journal binding for restart recovery and merge.
	runs, err := e.Runs()
	if err != nil {
		return "", err
	}
	for _, r := range runs {
		if r.ID == priorEvent && r.Item.Kind == "app" && r.LinkedPRURL() != "" {
			return "", fmt.Errorf("draft retry requires the originating workflow to be enabled with its original policy")
		}
	}
	return submit(Run{})
}

func (e *Engine) dispatch(w Definition, execution *ExecutionPolicy, item Item, reason, retryOf string, input *config.Config, submit func(Run) (string, error)) (string, error) {
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", err
	}
	now := e.now()
	run := Run{ID: hex.EncodeToString(random[:]), Workflow: w, Execution: execution, Item: item, Status: "dispatching", Reason: reason, StartedAt: &now, UpdatedAt: now, RetryOf: retryOf}
	// Keep restart reconciliation away from this receipt until submit returns.
	defer func() {
		e.mu.Lock()
		delete(e.submitting, run.ID)
		e.mu.Unlock()
	}()
	err := e.transaction(func(state *State) error {
		capErr := e.checkTaskCap(state, w.ID)
		if capErr != nil && (retryOf != "" || input == nil || capErr != ErrTaskCapReached) {
			return capErr
		}
		run.Input = input
		if input != nil && retryOf == "" {
			wait := capErr == ErrTaskCapReached
			for _, existing := range state.Runs {
				if existing.Workflow.ID == w.ID && existing.Status == pendingInput {
					wait = true
					break
				}
			}
			if wait {
				run.Status, run.Reason = pendingInput, waitingForTaskCapacity
			}
		}
		if retryOf != "" {
			for _, existing := range state.Runs {
				if existing.RetryOf == retryOf && existing.Status != awaitingReview && !terminal(existing.Status) {
					return fmt.Errorf("workflow retry already active")
				}
			}
			if prior := state.run(retryOf); prior != nil && prior.Item.Kind == "app" {
				if prior.InputForgotten || prior.PRMergeConfirmed() || prior.LinkedPRURL() != item.URL {
					return fmt.Errorf("original app workflow task changed before retry")
				}
				if prior.Input != nil {
					run.Input = prior.Input
				}
				run.Item.Kind, run.PRURL = "app", item.URL
			} else if run.Item.Kind == "app" {
				run.PRURL = item.URL
			}
			startedAt := state.retryStart(retryOf, now)
			run.StartedAt = &startedAt
		}

		state.Runs = append(state.Runs, run)
		if e.submitting == nil {
			e.submitting = map[string]bool{}
		}
		e.submitting[run.ID] = true
		return nil
	})
	if err != nil {
		return "", err
	}
	if run.Status == pendingInput {
		if e.InputQueued != nil {
			e.InputQueued(run)
		}
		return run.InputRequestID(), nil
	}
	e.logRun(run, "dispatch", time.Time{}, time.Time{})
	var request string
	var submitErr error
	if IsInputEvent(w.Trigger.Event) && retryOf == "" && !e.StillEnabled(w) {
		submitErr = fmt.Errorf("input workflow changed or is disabled")
	} else {
		request, submitErr = submit(run)
	}
	if err := e.finishSubmission(run.ID, request, submitErr); err != nil {
		return request, err
	}
	return request, submitErr
}

// PRMetadataRetryPolicy permits routing corrections while retaining every other
// captured execution setting. A changed review, task, or merge policy is rejected.
func (e *Engine) PRMetadataRetryPolicy(saved config.WorkflowRunConfig) (config.WorkflowRunConfig, error) {
	doc, err := e.Store.Load()
	if err != nil {
		return saved, err
	}
	for _, w := range doc.Workflows {
		if w.ID != saved.ID {
			continue
		}
		if w.ExecutionPolicyHash() == saved.PolicyHash {
			return saved, nil
		}
		original := w
		original.Task.PRAssignee = saved.PRAssignee
		original.Task.PRLabels = saved.PRLabels
		if original.ExecutionPolicyHash() != saved.PolicyHash {
			return saved, fmt.Errorf("recovery requires the original workflow policy; only PR assignee and labels may change")
		}
		saved.PRAssignee = w.Task.PRAssignee
		saved.PRLabels = append([]string(nil), w.Task.PRLabels...)
		saved.PolicyHash = w.ExecutionPolicyHash()
		return saved, nil
	}
	return saved, fmt.Errorf("originating workflow is unavailable")
}
