package dsl

import (
	"context"
	"fmt"
)

// DefaultApprovalMaxRounds bounds the review/revise loop when an approval
// step has revise steps but no explicit max_rounds.
const DefaultApprovalMaxRounds = 3

// ApprovalRequest is what a workflow asks a human to review.
type ApprovalRequest struct {
	Workflow string
	Title    string
	Details  string
	Assignee string
	Round    int // 1 on the first ask, +1 after each rejection
}

// ApprovalDecision is the human's answer to an ApprovalRequest.
type ApprovalDecision struct {
	Approved bool
	Comment  string
	By       string
}

// ApprovalBackend resolves approval steps. RequestApproval blocks until a
// decision is made or ctx ends. Defined here so dsl/ does not import serve/.
type ApprovalBackend interface {
	RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error)
}

// SetApprovalBackend installs the backend that approval steps wait on.
func (i *Interpreter) SetApprovalBackend(b ApprovalBackend) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.approvalBackend = b
}

func (i *Interpreter) approvalBackendFn() ApprovalBackend {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.approvalBackend
}

func (d ApprovalDecision) asMap() map[string]any {
	decision := "rejected"
	if d.Approved {
		decision = "approved"
	}
	return map[string]any{
		"approved": d.Approved,
		"decision": decision,
		"comment":  d.Comment,
		"by":       d.By,
	}
}

// executeApproval pauses the workflow on a human decision. A rejection runs
// the revise steps (with the decision in {{approval}}) and asks again; with
// no revise steps, or once max_rounds is spent, a rejection fails the run.
func (i *Interpreter) executeApproval(ctx context.Context, step *Step, execCtx *ExecutionContext) (any, error) {
	backend := i.approvalBackendFn()
	if backend == nil {
		return nil, fmt.Errorf("approval step %q needs an approval backend (run it under `vega serve`)", step.Approval.Title)
	}
	a := step.Approval

	maxRounds := 1
	if len(a.Revise) > 0 {
		maxRounds = a.MaxRounds
		if maxRounds <= 0 {
			maxRounds = DefaultApprovalMaxRounds
		}
	}

	for round := 1; ; round++ {
		title, _ := i.interpolate(a.Title, execCtx)
		details, _ := i.interpolate(a.Details, execCtx)
		assignee, _ := i.interpolate(a.Assignee, execCtx)

		d, err := backend.RequestApproval(ctx, ApprovalRequest{
			Workflow: workflowNameFromContext(ctx),
			Title:    title,
			Details:  details,
			Assignee: assignee,
			Round:    round,
		})
		if err != nil {
			return nil, fmt.Errorf("approval %q: %w", title, err)
		}
		result := d.asMap()
		execCtx.Variables["approval"] = result
		if d.Approved {
			return result, nil
		}
		if round >= maxRounds {
			return nil, fmt.Errorf("approval %q rejected after %d round(s): %s", title, round, d.Comment)
		}

		for _, s := range a.Revise {
			out, err := i.executeStep(ctx, &s, execCtx)
			if err != nil {
				return nil, fmt.Errorf("approval %q revise: %w", title, err)
			}
			if s.Save != "" && out != nil {
				execCtx.Variables[s.Save] = out
			}
		}
	}
}

// WorkflowHasApproval reports whether the workflow can reach an approval
// step, directly or through nested and sub-workflow steps. Hosts use it to
// avoid putting a short deadline on runs that wait on people.
func (d *Document) WorkflowHasApproval(name string) bool {
	return d.workflowHasApproval(name, map[string]bool{})
}

func (d *Document) workflowHasApproval(name string, seen map[string]bool) bool {
	if seen[name] {
		return false
	}
	seen[name] = true
	wf, ok := d.Workflows[name]
	if !ok {
		return false
	}
	return d.stepsHaveApproval(wf.Steps, seen)
}

func (d *Document) stepsHaveApproval(steps []Step, seen map[string]bool) bool {
	for _, s := range steps {
		if s.Approval != nil {
			return true
		}
		if s.Workflow != "" && d.workflowHasApproval(s.Workflow, seen) {
			return true
		}
		nested := [][]Step{s.Then, s.Else, s.Steps, s.Parallel, s.Try, s.Catch}
		if s.Repeat != nil {
			nested = append(nested, s.Repeat.Steps)
		}
		for _, n := range nested {
			if d.stepsHaveApproval(n, seen) {
				return true
			}
		}
	}
	return false
}

type workflowNameKey struct{}

func contextWithWorkflowName(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, workflowNameKey{}, name)
}

func workflowNameFromContext(ctx context.Context) string {
	name, _ := ctx.Value(workflowNameKey{}).(string)
	return name
}
