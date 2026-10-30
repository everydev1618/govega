package dsl

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/everydev1618/govega/llm"
)

// countingLLM answers every Generate call with "draft N" and records the
// last user message it saw, so tests can check what a revise step was told.
type countingLLM struct {
	calls atomic.Int32
	mu    sync.Mutex
	last  string
}

func (c *countingLLM) Generate(ctx context.Context, msgs []llm.Message, _ []llm.ToolSchema) (*llm.LLMResponse, error) {
	n := c.calls.Add(1)
	c.mu.Lock()
	if len(msgs) > 0 {
		c.last = msgs[len(msgs)-1].Content
	}
	c.mu.Unlock()
	return &llm.LLMResponse{Content: "draft " + string(rune('0'+n))}, nil
}

func (c *countingLLM) GenerateStream(ctx context.Context, _ []llm.Message, _ []llm.ToolSchema) (<-chan llm.StreamEvent, error) {
	ch := make(chan llm.StreamEvent)
	close(ch)
	return ch, nil
}

func (c *countingLLM) lastPrompt() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.last
}

// scriptedApprovals answers approval requests from a fixed list of
// decisions, recording each request it was given.
type scriptedApprovals struct {
	mu        sync.Mutex
	decisions []ApprovalDecision
	requests  []ApprovalRequest
}

func (s *scriptedApprovals) RequestApproval(ctx context.Context, req ApprovalRequest) (ApprovalDecision, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, req)
	if len(s.decisions) == 0 {
		return ApprovalDecision{}, context.Canceled
	}
	d := s.decisions[0]
	s.decisions = s.decisions[1:]
	return d, nil
}

const approvalYAML = `
name: approvals
agents:
  writer:
    model: claude-sonnet-4-6
    system: writes
workflows:
  gated:
    inputs:
      idea:
        type: string
    steps:
      - writer:
          send: "Write a PRD for {{idea}}"
          save: prd
      - approval:
          title: "Review PRD for {{idea}}"
          assignee: product-lead
          details: "{{prd}}"
          max_rounds: 3
          revise:
            - writer:
                send: "Revise per feedback: {{approval.comment}}"
                save: prd
        save: review
    output: "{{prd}}"
  hard_gate:
    steps:
      - approval:
          title: "Go / no-go"
          assignee: release-manager
`

func approvalInterp(t *testing.T, backend llm.LLM, approvals ApprovalBackend) *Interpreter {
	t.Helper()
	doc, err := NewParser().Parse([]byte(approvalYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	interp, err := NewInterpreter(doc, WithLLM(backend))
	if err != nil {
		t.Fatalf("NewInterpreter: %v", err)
	}
	if approvals != nil {
		interp.SetApprovalBackend(approvals)
	}
	return interp
}

func TestParseApprovalStep(t *testing.T) {
	doc, err := NewParser().Parse([]byte(approvalYAML))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	step := doc.Workflows["gated"].Steps[1]
	if step.Approval == nil {
		t.Fatal("approval step not parsed")
	}
	a := step.Approval
	if a.Title != "Review PRD for {{idea}}" || a.Assignee != "product-lead" || a.Details != "{{prd}}" {
		t.Errorf("approval = %+v", a)
	}
	if a.MaxRounds != 3 {
		t.Errorf("max_rounds = %d, want 3", a.MaxRounds)
	}
	if len(a.Revise) != 1 || a.Revise[0].Agent != "writer" {
		t.Errorf("revise = %+v", a.Revise)
	}
	if step.Save != "review" {
		t.Errorf("save = %q, want review", step.Save)
	}
}

func TestApprovalValidation(t *testing.T) {
	cases := map[string]struct{ src, want string }{
		"missing assignee": {want: "assignee is required", src: `
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  w:
    steps:
      - approval: {title: t}
`},
		"missing title": {want: "title is required", src: `
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  w:
    steps:
      - approval: {assignee: someone}
`},
		// An agent assignee would let the kanban router hand the review to
		// an agent, which could then approve its own team's work.
		"agent assignee": {want: "is an agent", src: `
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  w:
    steps:
      - approval: {title: t, assignee: writer}
`},
		"unknown revise agent": {want: "unknown agent 'ghost'", src: `
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  w:
    steps:
      - approval:
          title: t
          assignee: someone
          revise:
            - ghost: "hi"
`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewParser().Parse([]byte(tc.src))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestApprovalApprovedFirstTime(t *testing.T) {
	llmb := &countingLLM{}
	approvals := &scriptedApprovals{decisions: []ApprovalDecision{{Approved: true, Comment: "ship it", By: "et"}}}
	interp := approvalInterp(t, llmb, approvals)

	result, err := interp.RunWorkflow(context.Background(), "gated", map[string]any{"idea": "crew scheduling"})
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	if result != "draft 1" {
		t.Errorf("result = %v, want draft 1", result)
	}
	if len(approvals.requests) != 1 {
		t.Fatalf("requests = %d, want 1", len(approvals.requests))
	}
	req := approvals.requests[0]
	if req.Title != "Review PRD for crew scheduling" || req.Assignee != "product-lead" || req.Details != "draft 1" {
		t.Errorf("request = %+v", req)
	}
	if req.Workflow != "gated" || req.Round != 1 {
		t.Errorf("request workflow/round = %q/%d", req.Workflow, req.Round)
	}
	if llmb.calls.Load() != 1 {
		t.Errorf("LLM calls = %d, want 1 (no revision)", llmb.calls.Load())
	}
}

func TestApprovalRejectionRunsReviseWithFeedback(t *testing.T) {
	llmb := &countingLLM{}
	approvals := &scriptedApprovals{decisions: []ApprovalDecision{
		{Approved: false, Comment: "add pricing tiers"},
		{Approved: true},
	}}
	interp := approvalInterp(t, llmb, approvals)

	result, err := interp.RunWorkflow(context.Background(), "gated", map[string]any{"idea": "x"})
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	if result != "draft 2" {
		t.Errorf("result = %v, want the revised draft 2", result)
	}
	if !strings.Contains(llmb.lastPrompt(), "add pricing tiers") {
		t.Errorf("revise prompt %q should carry the reviewer's comment", llmb.lastPrompt())
	}
	if len(approvals.requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(approvals.requests))
	}
	second := approvals.requests[1]
	if second.Details != "draft 2" {
		t.Errorf("round 2 details = %q, want the revised draft", second.Details)
	}
	if second.Round != 2 {
		t.Errorf("round = %d, want 2", second.Round)
	}
}

func TestApprovalSavesDecision(t *testing.T) {
	approvals := &scriptedApprovals{decisions: []ApprovalDecision{{Approved: true, Comment: "ok", By: "et"}}}
	doc, err := NewParser().Parse([]byte(`
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  w:
    steps:
      - approval: {title: t, assignee: someone}
        save: review
    output: "{{review.approved}} by {{review.by}}: {{review.comment}}"
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	interp, err := NewInterpreter(doc, WithLLM(&countingLLM{}))
	if err != nil {
		t.Fatalf("NewInterpreter: %v", err)
	}
	interp.SetApprovalBackend(approvals)
	result, err := interp.RunWorkflow(context.Background(), "w", map[string]any{})
	if err != nil {
		t.Fatalf("RunWorkflow: %v", err)
	}
	if result != "true by et: ok" {
		t.Errorf("result = %v", result)
	}
}

func TestApprovalExhaustedRoundsFails(t *testing.T) {
	approvals := &scriptedApprovals{decisions: []ApprovalDecision{
		{Approved: false, Comment: "no"},
		{Approved: false, Comment: "still no"},
		{Approved: false, Comment: "never"},
	}}
	interp := approvalInterp(t, &countingLLM{}, approvals)

	_, err := interp.RunWorkflow(context.Background(), "gated", map[string]any{"idea": "x"})
	if err == nil {
		t.Fatal("workflow should fail when every round is rejected")
	}
	if !strings.Contains(err.Error(), "never") {
		t.Errorf("error %q should carry the final rejection comment", err)
	}
	if len(approvals.requests) != 3 {
		t.Errorf("requests = %d, want max_rounds = 3", len(approvals.requests))
	}
}

func TestApprovalRejectionWithoutReviseFails(t *testing.T) {
	approvals := &scriptedApprovals{decisions: []ApprovalDecision{{Approved: false, Comment: "no-go: CAB not signed"}}}
	interp := approvalInterp(t, &countingLLM{}, approvals)

	_, err := interp.RunWorkflow(context.Background(), "hard_gate", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "CAB not signed") {
		t.Fatalf("err = %v, want rejection carrying the comment", err)
	}
	if len(approvals.requests) != 1 {
		t.Errorf("requests = %d, want 1 (no revise means no second round)", len(approvals.requests))
	}
}

func TestApprovalWithoutBackendFails(t *testing.T) {
	interp := approvalInterp(t, &countingLLM{}, nil)
	_, err := interp.RunWorkflow(context.Background(), "hard_gate", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "approval backend") {
		t.Fatalf("err = %v, want a clear no-backend error", err)
	}
}

func TestWorkflowHasApproval(t *testing.T) {
	doc, err := NewParser().Parse([]byte(`
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  plain:
    steps:
      - writer: "hi"
  outer:
    steps:
      - parallel:
          - workflow: inner
  inner:
    steps:
      - if: "x"
        then:
          - approval: {title: t, assignee: someone}
`))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if doc.WorkflowHasApproval("plain") {
		t.Error("plain has no approval")
	}
	if !doc.WorkflowHasApproval("inner") {
		t.Error("inner has a nested approval")
	}
	if !doc.WorkflowHasApproval("outer") {
		t.Error("outer reaches an approval through a sub-workflow")
	}
}
