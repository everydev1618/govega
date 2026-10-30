package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/everydev1618/govega/dsl"
	"github.com/google/uuid"
)

// errNotAwaitingDecision means no running workflow is blocked on the task —
// it isn't an approval gate, was already decided, or its run ended (an
// in-flight run does not survive a server restart).
var errNotAwaitingDecision = errors.New("no workflow is waiting on this task")

// taskApprovals is the dsl.ApprovalBackend for `vega serve`: each approval
// step becomes a task on the board assigned to its reviewer, and the run
// blocks until someone posts a decision for that task.
type taskApprovals struct {
	store   Store
	mu      sync.Mutex
	waiting map[string]chan dsl.ApprovalDecision // task id → blocked run
}

func newTaskApprovals(store Store) *taskApprovals {
	return &taskApprovals{store: store, waiting: make(map[string]chan dsl.ApprovalDecision)}
}

// RequestApproval implements dsl.ApprovalBackend.
func (a *taskApprovals) RequestApproval(ctx context.Context, req dsl.ApprovalRequest) (dsl.ApprovalDecision, error) {
	title := "Approve: " + req.Title
	if req.Round > 1 {
		title = fmt.Sprintf("%s (round %d)", title, req.Round)
	}
	tags := "approval"
	createdBy := "workflow"
	if req.Workflow != "" {
		tags += ",workflow:" + req.Workflow
		createdBy = "workflow:" + req.Workflow
	}
	id := uuid.New().String()[:8]

	ch := make(chan dsl.ApprovalDecision, 1)
	a.mu.Lock()
	a.waiting[id] = ch
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.waiting, id)
		a.mu.Unlock()
	}()

	if err := a.store.InsertTask(Task{
		ID:          id,
		Title:       title,
		Description: req.Details,
		Status:      TaskStatusTodo,
		Priority:    TaskPriorityHigh,
		Assignee:    req.Assignee,
		Tags:        tags,
		CreatedBy:   createdBy,
	}); err != nil {
		return dsl.ApprovalDecision{}, fmt.Errorf("create approval task: %w", err)
	}

	select {
	case d := <-ch:
		return d, nil
	case <-ctx.Done():
		canceled := TaskStatusCanceled
		_ = a.store.UpdateTask(id, TaskUpdate{Status: &canceled})
		return dsl.ApprovalDecision{}, ctx.Err()
	}
}

// Decide records a reviewer's decision on the task and resumes the run
// waiting on it.
func (a *taskApprovals) Decide(taskID string, d dsl.ApprovalDecision) error {
	a.mu.Lock()
	ch, ok := a.waiting[taskID]
	if ok {
		delete(a.waiting, taskID) // one decision per gate
	}
	a.mu.Unlock()
	if !ok {
		return errNotAwaitingDecision
	}

	note := "Approved"
	if !d.Approved {
		note = "Changes requested"
	}
	if d.Comment != "" {
		note += ": " + d.Comment
	}
	author := d.By
	if author == "" {
		author = "user"
	}
	_, _ = a.store.AddTaskComment(taskID, author, note)
	done := TaskStatusDone
	_ = a.store.UpdateTask(taskID, TaskUpdate{Status: &done})

	ch <- d
	return nil
}

// TaskDecisionRequest is the body of POST /api/v1/tasks/{id}/decision.
type TaskDecisionRequest struct {
	Approved bool   `json:"approved"`
	Comment  string `json:"comment"`
	By       string `json:"by"`
}

func (s *Server) handleTaskDecision(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req TaskDecisionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON: " + err.Error()})
		return
	}
	t, err := s.store.GetTask(id)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if t == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "task not found"})
		return
	}
	if err := s.approvals.Decide(id, dsl.ApprovalDecision{Approved: req.Approved, Comment: req.Comment, By: req.By}); err != nil {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: err.Error()})
		return
	}
	saved, _ := s.store.GetTask(id)
	writeJSON(w, http.StatusOK, saved)
}

// workflowRunTimeout is the deadline for an API-started run. Runs that can
// reach an approval gate get none: they wait on people, not on models.
func workflowRunTimeout(doc *dsl.Document, name string) time.Duration {
	if doc.WorkflowHasApproval(name) {
		return 0
	}
	return 30 * time.Minute
}
