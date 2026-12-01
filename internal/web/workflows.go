package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Molten-Bot/agent_00/internal/config"
	"github.com/Molten-Bot/agent_00/internal/githubutil"
	"github.com/Molten-Bot/agent_00/internal/localruntime"
	"github.com/Molten-Bot/agent_00/internal/workflow"
)

func (s Server) applyDefaultExecution(run *config.Config) error {
	if run.Workflow != nil || s.Workflows == nil {
		return nil
	}
	policy, err := s.Workflows.Store.DefaultExecution()
	if err != nil {
		return err
	}
	run.Workflow = policy.Snapshot()
	return nil
}

func workflowError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, githubErrorStatus(w, status, err), map[string]any{"error": err.Error()})
}
func (s Server) handleWorkflows(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet, http.MethodPut) {
		return
	}
	if s.Workflows == nil {
		workflowError(w, 503, errors.New("workflow store unavailable"))
		return
	}
	if r.Method == http.MethodGet {
		d, err := s.Workflows.Store.Load()
		if err != nil {
			workflowError(w, 500, err)
			return
		}
		writeJSON(w, 200, d)
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		workflowError(w, 400, err)
		return
	}
	d, err := workflow.DecodeUpdate(data)
	if err != nil {
		workflowError(w, 400, err)
		return
	}
	if err = s.validateWorkflowLibrary(d); err != nil {
		workflowError(w, 400, err)
		return
	}
	d, err = s.Workflows.Store.Save(d)
	if err != nil {
		status := 400
		if errors.Is(err, workflow.ErrConflict) {
			status = 409
		}
		workflowError(w, status, err)
		return
	}
	writeJSON(w, 200, d)
}
func (s Server) handleWorkflowPreview(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.Workflows == nil {
		workflowError(w, 503, errors.New("workflow store unavailable"))
		return
	}
	var def workflow.Definition
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&def); err != nil {
		workflowError(w, 400, err)
		return
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		workflowError(w, 400, errors.New("expected one JSON document"))
		return
	}
	results, err := s.Workflows.Preview(r.Context(), def)
	if err != nil {
		workflowError(w, 400, err)
		return
	}
	writeJSON(w, 200, results)
}

// SubmitWorkflowRun retains durable issue ownership, fresh comments, dependencies,
// and recovery used by manual issue tasks. PR workflows use the normal task queue.
func (s Server) SubmitWorkflowRun(ctx context.Context, run config.Config, submit func(context.Context, []byte) (string, error)) (string, error) {
	if run.GitHubIssue == nil {
		data, err := json.Marshal(run)
		if err != nil {
			return "", err
		}
		return submit(ctx, data)
	}
	settings, enabled, err := s.workflowIssueSettings(run)
	if err != nil {
		return "", err
	}
	if !enabled {
		return "", fmt.Errorf("workflow is disabled")
	}
	id, err := s.claimAndSubmitIssue(ctx, run, settings, "", submit)
	if errors.Is(err, errWorkflowIssueRecovery) {
		return "", fmt.Errorf("%w: %w", workflow.ErrIssueAdmissionPending, err)
	}
	var deferred *issueAdmissionDeferredError
	var rate *githubutil.RateLimitError
	if errors.As(err, &deferred) && errors.As(deferred, &rate) {
		// The durable claim owns the retry. The workflow must only reconcile
		// the original event ID with the worker that claim eventually starts.
		return "", fmt.Errorf("%w: %w", workflow.ErrIssueAdmissionPending, rate)
	}
	return id, err
}

func (s Server) prepareWorkflowIssueRecovery(run config.Config, retryOf string) error {
	issue := run.GitHubIssue
	policyHash := run.Workflow.PolicyHash
	if policyHash == "" && retryOf == "" {
		// Older initial claims predate the saved policy hash.
		doc, err := s.Workflows.Store.Load()
		if err != nil {
			return err
		}
		for _, w := range doc.Workflows {
			if w.ID == run.Workflow.ID {
				policyHash = w.ExecutionPolicyHash()
				break
			}
		}
	}
	return s.Workflows.PrepareIssueRecovery(run.Workflow.ID, policyHash, run.Workflow.EventID, retryOf,
		workflow.Item{Kind: "issue", Repository: issue.Repository, Number: issue.Number, Title: issue.Title, URL: issue.URL, Open: true},
		workflow.CapturedExecution(run.Workflow))
}

// ReconcileWorkflowIssue restores a worker binding if the daemon stopped
// before the coordinator observed it in the in-memory broker.
func (s Server) ReconcileWorkflowIssue(eventID string) (string, error) {
	if s.IssueClaims == nil || eventID == "" {
		return "", nil
	}
	records, err := s.IssueClaims.List()
	if err != nil {
		return "", fmt.Errorf("list issue claims: %w", err)
	}
	var latest localruntime.IssueClaimRecord
	pending := false
	for _, record := range records {
		if record.Run.Workflow == nil || record.Run.Workflow.EventID != eventID {
			continue
		}
		if record.Outcome == "" && record.State != "blocked" && record.Control == "" {
			pending = true
		}
		if record.RequestID != "" &&
			(record.Phase == "submitted" || !record.StartedAt.IsZero() || !record.StoppedAt.IsZero()) &&
			(latest.ID == "" || compareIssueTaskAttempts(record, latest) > 0) {
			latest = record
		}
	}
	if latest.RequestID == "" && pending {
		return "", workflow.ErrIssueAdmissionPending
	}
	return latest.RequestID, nil
}

func (s Server) workflowIssueSettings(run config.Config) (ReviewSettingsState, bool, error) {
	if run.Workflow.IsDefaultExecution() && s.ReviewSettingsStatus != nil {
		// Manual issue claims keep their saved policy and follow the GitHub
		// Issues gate. Event trigger filters do not apply to an explicit start.
		settings, err := s.ReviewSettingsStatus(context.Background())
		settings.GitHubIssueAutoStartOnlyAssigned = false
		settings.GitHubIssueAutoStartLabels = nil
		return settings, settings.GitHubIssuesEnabled && err == nil, err
	}
	if s.Workflows == nil || s.Workflows.Store == nil || run.Workflow == nil || run.GitHubIssue == nil || !s.Workflows.Enabled() {
		return ReviewSettingsState{}, false, nil
	}
	doc, err := s.Workflows.Store.Load()
	if err != nil {
		return ReviewSettingsState{}, false, err
	}
	for _, w := range doc.Workflows {
		if w.ID != run.Workflow.ID || !w.Enabled || !strings.HasPrefix(w.Trigger.Event, "issue.") {
			continue
		}
		if run.Workflow.PolicyHash != "" && run.Workflow.PolicyHash != w.ExecutionPolicyHash() {
			return ReviewSettingsState{}, false, nil
		}
		if s.Workflows.Allowed(w.Repository) && workflow.CanonicalRepository(w.Repository) == workflow.CanonicalRepository(run.GitHubIssue.Repository) {
			return ReviewSettingsState{GitHubIssueAutoStartExclusionLabel: "agent_00-in-progress"}, true, nil
		}
	}
	return ReviewSettingsState{}, false, nil
}

func (s Server) handleWorkflowSchedules(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodGet) {
		return
	}
	if s.Workflows == nil {
		workflowError(w, 503, errors.New("workflow store unavailable"))
		return
	}
	status, err := s.Workflows.ScheduleStatus()
	if err != nil {
		workflowError(w, 500, err)
		return
	}
	writeJSON(w, 200, status)
}

func (s Server) handleWorkflowScan(w http.ResponseWriter, r *http.Request) {
	if !requireMethod(w, r, http.MethodPost) {
		return
	}
	if s.Workflows == nil || s.Workflows.Store == nil {
		workflowError(w, http.StatusServiceUnavailable, errors.New("workflow engine unavailable"))
		return
	}
	s.Workflows.RequestScan()
	writeJSON(w, http.StatusAccepted, map[string]bool{"ok": true})
}

func (s Server) validateWorkflowLibrary(doc workflow.Document) error {
	needed := false
	for _, w := range doc.Workflows {
		if w.Enabled && w.Task.LibraryTaskName != "" {
			needed = true
		}
	}
	if !needed {
		return nil
	}
	if s.LoadLibraryTasks == nil {
		return fmt.Errorf("library catalog unavailable")
	}
	tasks, err := s.LoadLibraryTasks()
	if err != nil {
		return err
	}
	for _, w := range doc.Workflows {
		if !w.Enabled || w.Task.LibraryTaskName == "" {
			continue
		}
		found := false
		for _, task := range tasks {
			if task.Name != w.Task.LibraryTaskName {
				continue
			}
			found = true
			if task.PromptContextRequired && strings.TrimSpace(w.Task.Instructions) == "" {
				return fmt.Errorf("workflow %q: library prompt requires additional context", w.Name)
			}
			if task.RequiresNonDefaultBranch && !strings.HasPrefix(w.Trigger.Event, "pr.") && strings.TrimSpace(w.Task.BaseBranch) != "" {
				guard := config.Config{RepoURL: "https://github.com/" + w.Repository + ".git", Prompt: "Validate library branch", LibraryTaskName: task.Name, RequiresNonDefaultBranch: true, BaseBranch: w.Task.BaseBranch}
				guard.ApplyDefaults()
				if err := guard.Validate(); err != nil {
					return fmt.Errorf("workflow %q: %w", w.Name, err)
				}
			}
			if task.RequiresNonDefaultBranch && !strings.HasPrefix(w.Trigger.Event, "pr.") && strings.TrimSpace(w.Task.BaseBranch) == "" {
				return fmt.Errorf("workflow %q: library task requires a non-default base branch", w.Name)
			}
		}
		if !found {
			return fmt.Errorf("workflow %q: library task %q is unavailable", w.Name, w.Task.LibraryTaskName)
		}
	}
	return nil
}
