package serve

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/everydev1618/govega/dsl"
)

func approvalTestServer(t *testing.T) *Server {
	t.Helper()
	store := newTestStore(t)
	return &Server{store: store, approvals: newTaskApprovals(store)}
}

// waitForApprovalTask polls until RequestApproval has created its task.
func waitForApprovalTask(t *testing.T, s *Server) Task {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tasks, _ := s.store.ListTasks(TaskFilter{Tag: []string{"approval"}})
		if len(tasks) > 0 {
			return tasks[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("approval task was never created")
	return Task{}
}

type approvalOutcome struct {
	d   dsl.ApprovalDecision
	err error
}

func requestAsync(s *Server, ctx context.Context, req dsl.ApprovalRequest) <-chan approvalOutcome {
	out := make(chan approvalOutcome, 1)
	go func() {
		d, err := s.approvals.RequestApproval(ctx, req)
		out <- approvalOutcome{d, err}
	}()
	return out
}

func TestApprovalCreatesTaskForAssignee(t *testing.T) {
	s := approvalTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	requestAsync(s, ctx, dsl.ApprovalRequest{
		Workflow: "discovery", Title: "Review PRD", Details: "the prd", Assignee: "et", Round: 2,
	})

	task := waitForApprovalTask(t, s)
	if task.Assignee != "et" {
		t.Errorf("assignee = %q, want et (a human, so the kanban router leaves it alone)", task.Assignee)
	}
	if !strings.Contains(task.Title, "Review PRD") || !strings.Contains(task.Title, "round 2") {
		t.Errorf("title = %q", task.Title)
	}
	if task.Description != "the prd" || task.Status != TaskStatusTodo {
		t.Errorf("task = %+v", task)
	}
	if !strings.Contains(task.Tags, "workflow:discovery") {
		t.Errorf("tags = %q, want workflow tag", task.Tags)
	}
}

func TestApprovalDecisionEndpointResumesWorkflow(t *testing.T) {
	s := approvalTestServer(t)
	out := requestAsync(s, context.Background(), dsl.ApprovalRequest{Title: "Review PRD", Assignee: "et", Round: 1})
	task := waitForApprovalTask(t, s)

	body := `{"approved": false, "comment": "add pricing tiers", "by": "et"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+task.ID+"/decision", strings.NewReader(body))
	req.SetPathValue("id", task.ID)
	w := httptest.NewRecorder()
	s.handleTaskDecision(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}

	select {
	case o := <-out:
		if o.err != nil {
			t.Fatalf("RequestApproval: %v", o.err)
		}
		if o.d.Approved || o.d.Comment != "add pricing tiers" || o.d.By != "et" {
			t.Errorf("decision = %+v", o.d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("workflow was not resumed by the decision")
	}

	saved, _ := s.store.GetTask(task.ID)
	if saved.Status != TaskStatusDone {
		t.Errorf("status = %q, want done once reviewed", saved.Status)
	}
	comments, _ := s.store.ListTaskComments(task.ID)
	if len(comments) != 1 || !strings.Contains(comments[0].Content, "add pricing tiers") {
		t.Errorf("comments = %+v, want the decision recorded on the task", comments)
	}
}

func TestApprovalDecisionOnTaskNobodyWaitsFor(t *testing.T) {
	s := approvalTestServer(t)
	_ = s.store.InsertTask(Task{ID: "plain", Title: "Not a gate", Status: TaskStatusTodo})

	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/plain/decision", bytes.NewReader([]byte(`{"approved": true}`)))
	req.SetPathValue("id", "plain")
	w := httptest.NewRecorder()
	s.handleTaskDecision(w, req)
	if w.Code != http.StatusConflict {
		t.Errorf("status = %d, want 409; body = %s", w.Code, w.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/api/v1/tasks/ghost/decision", bytes.NewReader([]byte(`{"approved": true}`)))
	req.SetPathValue("id", "ghost")
	w = httptest.NewRecorder()
	s.handleTaskDecision(w, req)
	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", w.Code)
	}
}

// Marking the task done through the ordinary PATCH (which agents' task tools
// also reach) must not count as an approval.
func TestApprovalIgnoresPlainStatusUpdate(t *testing.T) {
	s := approvalTestServer(t)
	out := requestAsync(s, context.Background(), dsl.ApprovalRequest{Title: "Gate", Assignee: "et"})
	task := waitForApprovalTask(t, s)

	done := TaskStatusDone
	if err := s.store.UpdateTask(task.ID, TaskUpdate{Status: &done}); err != nil {
		t.Fatal(err)
	}
	select {
	case o := <-out:
		t.Fatalf("workflow resumed without a decision: %+v", o)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestApprovalCancelledRunCancelsTask(t *testing.T) {
	s := approvalTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	out := requestAsync(s, ctx, dsl.ApprovalRequest{Title: "Gate", Assignee: "et"})
	task := waitForApprovalTask(t, s)

	cancel()
	o := <-out
	if !errors.Is(o.err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", o.err)
	}
	saved, _ := s.store.GetTask(task.ID)
	if saved.Status != TaskStatusCanceled {
		t.Errorf("status = %q, want canceled", saved.Status)
	}
}

func TestWorkflowRunTimeout(t *testing.T) {
	doc, err := dsl.NewParser().Parse([]byte(`
agents:
  writer: {system: x, model: claude-sonnet-4-6}
workflows:
  quick:
    steps:
      - writer: "hi"
  gated:
    steps:
      - approval: {title: t, assignee: et}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := workflowRunTimeout(doc, "quick"); got != 30*time.Minute {
		t.Errorf("quick timeout = %v, want 30m", got)
	}
	if got := workflowRunTimeout(doc, "gated"); got != 0 {
		t.Errorf("gated timeout = %v, want none: it waits on people", got)
	}
}
