package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	vega "github.com/everydev1618/govega"
	"github.com/everydev1618/govega/dsl"
	"github.com/everydev1618/govega/llm"
	"github.com/everydev1618/govega/mcp"
	"github.com/google/uuid"
)

// carryRequestValues copies the request-scoped values that downstream
// long-running LLM calls need (claims, bearer token, BYOK API key) from
// the request context onto a detached background context. Detached
// contexts are used so the LLM stream survives client disconnect, but
// context.Background() naked would drop authentication and per-tenant
// credentials, leaving callers like the AnthropicLLM with a static
// (often empty) fallback key.
func carryRequestValues(reqCtx, detached context.Context) context.Context {
	if c, ok := ClaimsFrom(reqCtx); ok {
		detached = WithClaims(detached, c)
	}
	if tok := BearerTokenFrom(reqCtx); tok != "" {
		detached = WithBearerToken(detached, tok)
	}
	if k := llm.APIKeyFromContext(reqCtx); k != "" {
		detached = llm.WithAPIKeyContext(detached, k)
	}
	return detached
}

// --- Company Handler ---

func (s *Server) handleGetCompany(w http.ResponseWriter, r *http.Request) {
	if s.company != nil {
		resp := CompanyResponse{
			ID:          s.company.ID,
			Name:        s.company.Name,
			LogoURL:     s.company.LogoURL,
			AccentColor: s.company.AccentColor,
		}
		for _, sib := range s.company.Siblings {
			resp.Siblings = append(resp.Siblings, CompanySiblingResponse{
				Name: sib.Name,
				URL:  sib.URL,
				Icon: sib.Icon,
			})
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Fallback: use document name.
	doc := s.interp.Document()
	name := "Vega"
	if doc != nil && doc.Name != "" {
		name = doc.Name
	}
	writeJSON(w, http.StatusOK, CompanyResponse{Name: name})
}

// --- Process Handlers ---

func (s *Server) handleListProcesses(w http.ResponseWriter, r *http.Request) {
	procs := s.interp.Orchestrator().List()

	resp := make([]ProcessResponse, 0, len(procs))
	for _, p := range procs {
		resp = append(resp, processToResponse(p))
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetProcess(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p := s.interp.Orchestrator().Get(id)
	if p == nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "process not found"})
		return
	}

	msgs := p.Messages()
	msgResp := make([]MessageResponse, 0, len(msgs))
	for _, m := range msgs {
		msgResp = append(msgResp, MessageResponse{
			Role:    string(m.Role),
			Content: m.Content,
		})
	}

	detail := ProcessDetailResponse{
		ProcessResponse: processToResponse(p),
		Messages:        msgResp,
	}

	writeJSON(w, http.StatusOK, detail)
}

func (s *Server) handleKillProcess(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := s.interp.Orchestrator().Kill(id); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "killed"})
}

// --- Agent Handlers ---

// isHiddenAgent reports whether the named agent should be hidden from the
// public API. The builder meta-agent is internal-only (accessed via the
// orchestrator), and any "base:suffix" name is a per-user clone (e.g.
// "iris:Etienne") that the API surface treats as part of its base.
func (s *Server) isHiddenAgent(name string) bool {
	if name == s.cfg.Builder.Name {
		return true
	}
	if strings.Contains(name, ":") {
		return true
	}
	return false
}

// isHiddenFromList extends isHiddenAgent with a list-only filter for
// IsMeta agents (Mira and similar system meta-agents). They stay
// reachable by direct URL — users navigate to /agents/<name> to
// inspect their chat history — but don't pollute the public agents
// list that the UI uses to render the sidebar. The orchestrator
// stays visible: users expect to see and talk to it.
func (s *Server) isHiddenFromList(name string) bool {
	if s.isHiddenAgent(name) {
		return true
	}
	if def, ok := s.interp.Document().Agents[name]; ok && def.IsMeta && name != s.cfg.Orchestrator.Name {
		return true
	}
	return false
}

// isAgentStreaming returns true if the named agent (or any of its per-user
// clones) currently has an active chat stream. Takes the streams lock.
func (s *Server) isAgentStreaming(name string) bool {
	s.streamsMu.Lock()
	defer s.streamsMu.Unlock()
	for sname, as := range s.streams {
		if sname == name || strings.HasPrefix(sname, name+":") {
			select {
			case <-as.done:
			default:
				return true
			}
		}
	}
	return false
}

// agentLifecycle derives the high-level (status, health) for an agent
// from the underlying process state. Pure function so the mapping is
// trivially testable without constructing a real vega.Process.
//
// Mapping rules:
//   - no live process              → idle / unknown
//   - process pending              → idle / unknown
//   - process running, 0 errors    → running / healthy
//   - process running, errors > 0  → running / degraded
//   - process completed, 0 errors  → idle / healthy
//   - process completed, errors    → idle / degraded
//   - process failed or timeout    → error / unhealthy
func agentLifecycle(procStatus vega.Status, errorCount int, hasProcess bool) (AgentStatus, AgentHealth) {
	if !hasProcess {
		return AgentStatusIdle, AgentHealthUnknown
	}
	switch procStatus {
	case vega.StatusFailed, vega.StatusTimeout:
		return AgentStatusError, AgentHealthUnhealthy
	case vega.StatusRunning:
		if errorCount > 0 {
			return AgentStatusRunning, AgentHealthDegraded
		}
		return AgentStatusRunning, AgentHealthHealthy
	case vega.StatusCompleted:
		if errorCount > 0 {
			return AgentStatusIdle, AgentHealthDegraded
		}
		return AgentStatusIdle, AgentHealthHealthy
	default:
		// StatusPending and any future state we haven't taught the mapping
		// about: treat as idle/unknown so the response is always populated.
		return AgentStatusIdle, AgentHealthUnknown
	}
}

// buildReverseTeamMap walks every agent in the document and inverts the
// `team` arrays so we can answer "who reports to me?" in O(1) per lookup.
// agentName → list of supervisors. Hidden agents (builder, clones) are
// excluded as supervisors so they don't leak through reports_to.
func (s *Server) buildReverseTeamMap(doc *dsl.Document) map[string][]string {
	rev := make(map[string][]string)
	for supervisorName, def := range doc.Agents {
		if s.isHiddenAgent(supervisorName) {
			continue
		}
		for _, member := range def.Team {
			rev[member] = append(rev[member], supervisorName)
		}
	}
	return rev
}

// buildAgentResponse assembles the API representation for a single agent.
// Shared by the list and single-agent endpoints. Caller has already
// resolved the optional process, composed-agent metadata, task stats,
// and supervisor list.
func (s *Server) buildAgentResponse(name string, def *dsl.Agent, defaultModel string, proc *vega.Process, composed *ComposedAgent, stats AgentStatsResponse, reportsTo []string) AgentResponse {
	model := def.Model
	if model == "" {
		model = defaultModel
	}
	ar := AgentResponse{
		Name:           name,
		DisplayName:    def.DisplayName,
		Title:          def.Title,
		Description:    def.Description,
		Avatar:         def.Avatar,
		Icon:           def.Icon,
		AvatarGradient: def.AvatarGradient,
		IsOrchestrator: name == s.cfg.Orchestrator.Name,
		IsBuilder:      name == s.cfg.Builder.Name,
		Model:          model,
		System:         def.System,
		Tools:          def.Tools,
		Triggers:       def.Triggers,
	}
	hasProcess := proc != nil
	var procStatus vega.Status
	errors := 0
	if hasProcess {
		procStatus = proc.Status()
		errors = proc.Metrics().Errors
		ar.ProcessID = proc.ID
		if last := proc.Metrics().LastActiveAt; !last.IsZero() {
			la := last.UTC()
			ar.LastActivity = &la
		}
	}
	ar.Status, ar.Health = agentLifecycle(procStatus, errors, hasProcess)
	ar.Stats = stats
	ar.ReportsTo = reportsTo
	if s.isAgentStreaming(name) {
		ar.Streaming = true
	}
	if composed != nil {
		ar.Source = "composed"
		ar.Team = composed.Team
		// Composed agents may carry their own visual identity that wasn't
		// hydrated back into the in-memory dsl.Agent. Prefer composed values
		// when set so a runtime-edited icon survives a restart.
		if composed.Icon != "" {
			ar.Icon = composed.Icon
		}
		if len(composed.AvatarGradient) > 0 {
			ar.AvatarGradient = composed.AvatarGradient
		}
		if composed.Description != "" {
			ar.Description = composed.Description
		}
		if !composed.CreatedAt.IsZero() {
			ca := composed.CreatedAt.UTC()
			ar.CreatedAt = &ca
		}
		if !composed.UpdatedAt.IsZero() {
			ua := composed.UpdatedAt.UTC()
			ar.UpdatedAt = &ua
		}
	}
	return ar
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	doc := s.interp.Document()
	agents := s.interp.Agents()

	// Build maps of composed agent metadata for source tagging and team info.
	composedMap := make(map[string]ComposedAgent)
	if composed, err := s.store.ListComposedAgents(); err == nil {
		for _, a := range composed {
			composedMap[a.Name] = a
		}
	}

	// Resolve the effective default model for agents with no explicit model.
	defaultModel := ""
	if doc.Settings != nil {
		defaultModel = doc.Settings.DefaultModel
	}

	// Pre-compute aggregates that are otherwise N+1 per agent.
	statsMap, err := s.store.TaskStatsByAssignee()
	if err != nil {
		slog.Warn("task stats lookup failed; rendering with zero stats", "error", err)
		statsMap = map[string]AgentStatsResponse{}
	}
	reverseTeam := s.buildReverseTeamMap(doc)

	resp := make([]AgentResponse, 0, len(doc.Agents))
	for name, def := range doc.Agents {
		if s.isHiddenFromList(name) {
			continue
		}
		var composed *ComposedAgent
		if ca, ok := composedMap[name]; ok {
			composed = &ca
		}
		resp = append(resp, s.buildAgentResponse(name, def, defaultModel, agents[name], composed, statsMap[name], reverseTeam[name]))
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleGetAgent returns a single agent by name. Hidden agents (builder,
// per-user clones) and unknown names both return 404 — the response shape
// is identical so callers can't probe for the existence of internal agents.
func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	if s.isHiddenAgent(name) {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "agent not found"})
		return
	}

	doc := s.interp.Document()
	def, ok := doc.Agents[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "agent not found"})
		return
	}

	defaultModel := ""
	if doc.Settings != nil {
		defaultModel = doc.Settings.DefaultModel
	}

	var composed *ComposedAgent
	if list, err := s.store.ListComposedAgents(); err == nil {
		for i := range list {
			if list[i].Name == name {
				composed = &list[i]
				break
			}
		}
	}

	proc := s.interp.Agents()[name]

	// One aggregate query for stats; cheap because of the assignee index.
	stats := AgentStatsResponse{}
	if statsMap, err := s.store.TaskStatsByAssignee(); err == nil {
		stats = statsMap[name]
	}
	reportsTo := s.buildReverseTeamMap(doc)[name]

	writeJSON(w, http.StatusOK, s.buildAgentResponse(name, def, defaultModel, proc, composed, stats, reportsTo))
}

// --- Chat Handlers ---

// chatUserID returns the identity that owns this chat request. It reads
// AuthClaims attached by the auth middleware (or by a product-owned
// trusted-proxy middleware via WithClaims) and falls back to "default"
// when no claims are present — preserving self-hosted single-user
// behavior. The returned id is used for per-user memory namespacing and
// memory extraction; chat history scoping happens via the agent name.
//
// See apexvega/docs/phase-2-auth-rfc.md Decision 9 for the migration
// from the legacy X-Auth-User header to claims-based identity.
func chatUserID(r *http.Request) string {
	return memoryUserID(r.Context())
}

// collapseLegacyCloneName trims any "base:suffix" form a chat URL may
// still carry from the retired per-user clone scheme. Vega is now
// single-user-per-bot: every channel speaks to the base agent.
func collapseLegacyCloneName(name string) string {
	if i := strings.Index(name, ":"); i >= 0 {
		return name[:i]
	}
	return name
}

// resolveSessionName maps a chat URL's {name} to the process/storage key and
// the base-agent identity. For an agent listed in `sessioned`, a non-empty
// "base:session" suffix is preserved (isSession=true) so each session is an
// isolated process + chat thread; the caller spawns the per-session instance
// via Interpreter.EnsureSessionAgent. For every other agent a ":suffix"
// collapses to the base (the legacy per-user-clone behavior), leaving
// non-sessioned traffic byte-for-byte unchanged.
func resolveSessionName(raw string, sessioned map[string]bool) (name, base string, isSession bool) {
	base = raw
	idx := strings.Index(raw, ":")
	if idx >= 0 {
		base = raw[:idx]
	}
	if idx >= 0 && idx+1 < len(raw) && sessioned[base] {
		return raw, base, true
	}
	return base, base, false
}

// hydrateAgent loads persisted chat history into a process that has no
// conversation history (e.g. freshly spawned after restart). This gives
// agents continuity across server restarts.
func (s *Server) hydrateAgent(proc *vega.Process, agentName string) {
	hydrateProcess(s.store, proc, agentName)
}

// hydrateProcess is the store-agnostic core of hydrateAgent, shared with
// the bot surfaces (Discord, Telegram) which hold a Store but no *Server.
func hydrateProcess(store Store, proc *vega.Process, agentName string) {
	if len(proc.Messages()) > 0 {
		return // already has history
	}

	history, err := store.ListChatMessages(agentName)
	if err != nil || len(history) == 0 {
		return
	}

	msgs := buildHydrationMessages(history)
	proc.HydrateMessages(msgs)
	slog.Debug("hydrated agent from chat history", "agent", agentName, "messages", len(msgs))
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	name, baseAgent, isSession := resolveSessionName(r.PathValue("name"), s.cfg.SessionedAgents)
	userID := chatUserID(r)

	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Message == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "message is required"})
		return
	}

	// A sessioned agent ("<base>:<session>") gets its own spawned clone of the
	// base def, so its process + chat thread are isolated per session. name is
	// the full session key (used for process/history/persistence); baseAgent is
	// the base identity (used for memory namespace, budget, extra-system, and
	// the response reviewer).
	if isSession {
		if err := s.interp.EnsureSessionAgent(name, baseAgent); err != nil {
			slog.Error("failed to ensure session agent", "name", name, "base", baseAgent, "error", err)
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "could not start session"})
			return
		}
	}

	// Budget enforcement — refuse subsequent turns with a canned
	// message when the agent has tripped the hard cutoff (refs
	// govega#47). Persist the user/assistant pair so the FE still
	// renders the conversation, and skip the LLM call entirely.
	// In-flight turns aren't interrupted; the check fires before
	// the next dispatch.
	if s.agentOverBudget(baseAgent) {
		_ = s.store.InsertChatMessage(name, "user", req.Message, nil)
		_ = s.store.InsertChatMessage(name, "assistant", budgetCapMessage, nil)
		writeJSON(w, http.StatusOK, map[string]string{"response": budgetCapMessage})
		return
	}

	// Ensure the agent process is spawned so we can inject memory.
	proc, err := s.interp.EnsureAgent(name)
	if err != nil {
		status, msg := classifyHTTPError(err)
		writeJSON(w, status, ErrorResponse{Error: msg})
		return
	}

	// Hydrate conversation history from SQLite if this is a fresh process.
	s.hydrateAgent(proc, name)

	// Distill old turns into a wiki session note before they bloat the
	// prompt (refs govega#100). No-op below the threshold.
	s.maybeCompactToWiki(r.Context(), proc, userID, baseAgent)

	// Per-turn recall ledger: records which wiki pages backed this
	// reply (active injection + explicit memory_read), surfaced as
	// `recalled` in the JSON response so the FE can render
	// "remembered from X" pills (refs govega#100).
	ledger := NewRecallLedger()
	recallCtx := ContextWithRecall(r.Context(), ledger)

	// Load and inject memory + project context into the process before sending.
	// Wiki memory (govega#71) replaces the typed user_memory injection. Legacy
	// extraction still writes to user_memory in the background until step-2
	// migration; that data becomes visible again once migrated into the wiki.
	memText := formatWikiMemoryForInjectionWithCtx(recallCtx, s.store, userID, baseAgent)
	projectCtx := buildProjectContext(s.interp.Tools().ActiveProject())
	companyCtx := buildCompanyContext(s.company)
	if extra := s.composeExtraSystem(r.Context(), name, baseAgent, userID, surfaceContext(surfaceWeb), memText, projectCtx, companyCtx); extra != "" {
		proc.SetExtraSystem(extra)
	}

	// Persist user message.
	if err := s.store.InsertChatMessage(name, "user", req.Message, nil); err != nil {
		slog.Error("failed to persist user chat message", "agent", name, "error", err)
	}

	// Record original prompt to iris in prompt history (survives reset).
	if baseAgent == s.cfg.Orchestrator.Name {
		if _, err := s.store.InsertPromptHistory(req.Message); err != nil {
			slog.Error("failed to persist prompt history", "error", err)
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()
	ctx = ContextWithMemory(ctx, s.store, userID, baseAgent)
	ctx = ContextWithRecall(ctx, ledger)

	response, err := s.interp.SendToAgent(ctx, name, req.Message)
	if err != nil {
		status, msg := classifyHTTPError(err)
		writeJSON(w, status, ErrorResponse{Error: msg})
		return
	}

	// Second-pass disclosure screen (no-op unless a reviewer is configured).
	// We persist and return the reviewed text, so history reflects exactly
	// what the user saw.
	response = s.reviewChatResponse(ctx, name, baseAgent, userID, response)

	// Scrub any link to our own loopback address the model typed from
	// memory. Tool-minted links are already correct; this covers the rest.
	response = s.sanitizeOutbound(ctx, response)

	// Persist assistant response.
	if err := s.store.InsertChatMessage(name, "assistant", response, nil); err != nil {
		slog.Error("failed to persist assistant chat message", "agent", name, "error", err)
	}

	// Wiki memory curator (govega#71). Fires Mira at the exchange in
	// the background so the user gets their response without waiting on
	// curation. Detached context inherits the per-tenant BYOK key etc.
	go s.curateMemory(carryRequestValues(r.Context(), context.Background()), userID, baseAgent, req.Message, response)

	writeJSON(w, http.StatusOK, chatResponseWithRecall(response, ledger))
}

// chatResponseWithRecall returns the JSON-shaped payload for a chat
// turn: always carries `response`; carries `recalled` only when the
// ledger collected entries so existing FE clients that don't know
// about recall keep working. The shape mirrors the streaming
// `recalled` event so FE rendering code can use one type either
// way. Refs govega#100.
func chatResponseWithRecall(response string, ledger *RecallLedger) map[string]any {
	out := map[string]any{"response": response}
	if entries := ledger.Entries(); len(entries) > 0 {
		out["recalled"] = toWireRecall(entries)
	}
	return out
}

// reviewChatResponse applies the configured ChatResponseReviewer to a
// generated reply, returning the text to deliver. No-op when no reviewer is
// set, on an empty response, or when the reviewer returns "" (keep original).
func (s *Server) reviewChatResponse(ctx context.Context, agentName, baseAgent, userID, response string) string {
	if s == nil || s.cfg.ChatResponseReviewer == nil || response == "" {
		return response
	}
	if reviewed := s.cfg.ChatResponseReviewer(ctx, agentName, baseAgent, userID, response); reviewed != "" {
		return reviewed
	}
	return response
}

func (s *Server) handleChatStream(w http.ResponseWriter, r *http.Request) {
	name := collapseLegacyCloneName(r.PathValue("name"))
	baseAgent := name
	userID := chatUserID(r)

	var req struct {
		Message string             `json:"message"`
		Context string             `json:"context,omitempty"`
		Images  []chatImagePayload `json:"images,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid request"})
		return
	}
	images := chatImagesToBlocks(req.Images)
	// A turn needs either text or at least one image.
	if req.Message == "" && len(images) == 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "message is required"})
		return
	}
	// What we persist/echo for an image turn: the text with a placeholder.
	persistedMsg := req.Message
	if len(images) > 0 {
		persistedMsg = imagePlaceholder(len(images)) + req.Message
	}

	// Budget enforcement — see handleChat. Streaming path takes the
	// same short-circuit: persist the canned response, write a
	// minimal SSE stream (one message_delta + done), skip the LLM.
	// In-flight turns aren't interrupted; this only blocks new turns
	// after a cap trip (refs govega#47).
	if s.agentOverBudget(baseAgent) {
		_ = s.store.InsertChatMessage(name, "user", persistedMsg, nil)
		_ = s.store.InsertChatMessage(name, "assistant", budgetCapMessage, nil)
		s.writeBudgetCapStream(w)
		return
	}

	proc, err := s.interp.EnsureAgent(name)
	if err != nil {
		status, msg := classifyHTTPError(err)
		writeJSON(w, status, ErrorResponse{Error: msg})
		return
	}

	s.hydrateAgent(proc, name)

	// Distill old turns into a wiki session note before the prompt
	// balloons (refs govega#100). No-op below the threshold.
	s.maybeCompactToWiki(r.Context(), proc, userID, baseAgent)

	// Per-turn recall ledger. Same role as in handleChat — emitted
	// to the client at the end of the SSE stream as a `recalled`
	// event so the FE can render "remembered from X" pills.
	ledger := NewRecallLedger()
	recallCtx := ContextWithRecall(r.Context(), ledger)

	// Load and inject memory + project context into the process before sending.
	// Wiki memory (govega#71) — see chat (non-stream) call site above.
	memTextStream := formatWikiMemoryForInjectionWithCtx(recallCtx, s.store, userID, baseAgent)
	projectCtxStream := buildProjectContext(s.interp.Tools().ActiveProject())
	companyCtxStream := buildCompanyContext(s.company)
	extra := s.composeExtraSystem(r.Context(), name, baseAgent, userID, surfaceContext(surfaceWeb), memTextStream, projectCtxStream, companyCtxStream)
	if req.Context != "" {
		if extra != "" {
			extra += "\n\n"
		}
		extra += req.Context
	}
	if extra != "" {
		proc.SetExtraSystem(extra)
	}

	if err := s.store.InsertChatMessage(name, "user", persistedMsg, nil); err != nil {
		slog.Error("failed to persist user chat message", "agent", name, "error", err)
	}

	// Record original prompt to iris in prompt history (survives reset).
	if baseAgent == s.cfg.Orchestrator.Name && req.Message != "" {
		if _, err := s.store.InsertPromptHistory(req.Message); err != nil {
			slog.Error("failed to persist prompt history", "error", err)
		}
	}

	// Use a detached context so the LLM stream survives client disconnect.
	// Bootstrap flows can run 30+ min (Hera builds team, Iris dispatches to each agent serially).
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Minute)
	// context.Background() drops the request context's values; carry the
	// auth-related ones forward so tool callbacks can authenticate as
	// the user even after the browser disconnects, and so the BYOK
	// per-request API key set by apexvega's chat gate middleware reaches
	// the LLM client instead of falling back to the (empty) static key.
	ctx = carryRequestValues(r.Context(), ctx)
	ctx = ContextWithMemory(ctx, s.store, userID, baseAgent)
	ctx = ContextWithRecall(ctx, ledger)

	// Snapshot baseline metrics before the stream so we can compute per-response delta.
	baseMetrics := proc.Metrics()
	streamStart := time.Now()

	stream, err := s.interp.StreamToAgentWithImages(ctx, name, req.Message, images)
	if err != nil {
		cancel()
		status, msg := classifyHTTPError(err)
		writeJSON(w, status, ErrorResponse{Error: msg})
		return
	}

	// Create a server-side active stream keyed by agent name.
	as := &activeStream{
		agentName: name,
		done:      make(chan struct{}),
		startedAt: time.Now(),
	}

	s.streamsMu.Lock()
	s.streams[name] = as
	s.streamsMu.Unlock()

	// Detached goroutine: relay events from the LLM ChatStream into the
	// activeStream via publish (which buffers and broadcasts to subscribers),
	// persist the result, then clean up.
	go func() {
		defer cancel()

		for event := range stream.Events() {
			as.publish(event)
		}

		response := stream.Response()
		streamErr := stream.Err()

		// Scrub our own loopback links from the finished text — the copy
		// that is persisted, and the one a reconnecting client fetches.
		// Live deltas are deliberately left alone: a URL arrives split
		// across chunks, so rewriting mid-stream would need a buffer that
		// stalls the first-token latency this path exists to protect. The
		// tool layer already mints correct links; this catches a URL the
		// model typed from memory, and a reload shows the fixed text.
		response = s.sanitizeOutbound(ctx, response)

		// Compute per-response metrics delta.
		finalMetrics := proc.Metrics()
		delta := &vega.ChatEventMetrics{
			InputTokens:  finalMetrics.InputTokens - baseMetrics.InputTokens,
			OutputTokens: finalMetrics.OutputTokens - baseMetrics.OutputTokens,
			CostUSD:      finalMetrics.CostUSD - baseMetrics.CostUSD,
			DurationMs:   time.Since(streamStart).Milliseconds(),
		}

		as.mu.Lock()
		as.response = response
		as.err = streamErr
		as.metrics = delta
		as.recalled = ledger.Entries()
		as.mu.Unlock()
		close(as.done)
		as.finish() // close all subscriber channels

		// Persist assistant response even if no client is listening.
		if streamErr != nil {
			slog.Error("stream completed with error, assistant response not saved",
				"agent", name, "error", streamErr, "response_len", len(response))
		} else if response == "" {
			slog.Warn("stream completed with empty response, nothing to save", "agent", name)
		} else {
			// Capture completed tool calls from the stream so reloaded
			// history reproduces the live timeline (refs #48).
			as.mu.Lock()
			history := append([]vega.ChatEvent(nil), as.history...)
			as.mu.Unlock()
			activities := vega.CollectToolActivities(history)
			if err := s.store.InsertChatMessage(name, "assistant", response, activities); err != nil {
				slog.Error("failed to persist assistant chat message", "agent", name, "error", err)
			}
			// Wiki memory curator (govega#71) — see chat (non-stream) above.
			// `ctx` already carries auth + BYOK via carryRequestValues; detach
			// from its cancellation so curation survives client disconnect.
			go s.curateMemory(context.WithoutCancel(ctx), userID, baseAgent, req.Message, response)
		}

		// Keep the stream in the map briefly so late reconnects can see
		// the final state, then remove it.
		time.Sleep(30 * time.Second)
		s.streamsMu.Lock()
		delete(s.streams, name)
		s.streamsMu.Unlock()
	}()

	// --- SSE relay: subscribe and forward events to the connected client ---
	s.relayStreamSSE(w, r, as)
}

// handleChatStatus returns whether an agent has an active (in-progress) stream.
//
// Stale-entry sweep: if an `as` exists with `done` still open BUT its
// age exceeds activeStreamMaxAge, the originating goroutine is dead
// (machine restart, OOM, panic — anything that prevented it from
// closing `done` and deleting itself from s.streams). Treat it as
// finished and drop the entry so the SPA's chat input doesn't stay
// disabled for the rest of the process's life.
func (s *Server) handleChatStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	s.streamsMu.Lock()
	as := s.streams[name]
	stale := false
	if as != nil {
		select {
		case <-as.done:
			// Stream already finished but hasn't been cleaned up yet.
		default:
			if !as.startedAt.IsZero() && time.Since(as.startedAt) > activeStreamMaxAge {
				stale = true
			}
		}
	}
	if stale {
		delete(s.streams, name)
	}
	s.streamsMu.Unlock()

	streaming := false
	if as != nil && !stale {
		select {
		case <-as.done:
			// Stream already finished but hasn't been cleaned up yet.
		default:
			streaming = true
		}
	}

	writeJSON(w, http.StatusOK, ChatStatusResponse{Streaming: streaming})
}

// handleChatStreamReconnect allows a client to reconnect to an in-progress
// chat stream. It replays all buffered events, then continues with live
// events via SSE. If the stream is already done, it replays everything and
// sends a done event.
//
// BREAKING in 0.2.0: always returns SSE, even when no active stream exists.
// When there's nothing to resume, emits a single `no_active_stream` event
// followed by `done` and closes. Replaces the previous JSON-or-SSE response
// shape so callers can use one code path. (closes part of #48)
func (s *Server) handleChatStreamReconnect(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	s.streamsMu.Lock()
	as := s.streams[name]
	s.streamsMu.Unlock()

	if as == nil {
		// Always-SSE: emit a synthetic no_active_stream + done and close.
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "streaming not supported"})
			return
		}
		noStreamData, _ := json.Marshal(vega.ChatEvent{Type: vega.ChatEventNoActiveStream})
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", vega.ChatEventNoActiveStream, noStreamData)
		doneData, _ := json.Marshal(vega.ChatEvent{Type: vega.ChatEventDone})
		fmt.Fprintf(w, "event: done\ndata: %s\n\n", doneData)
		flusher.Flush()
		return
	}

	s.relayStreamSSE(w, r, as)
}

// relayStreamSSE subscribes to an active stream and relays events as SSE.
// It replays buffered history first, then continues with live events.
func (s *Server) relayStreamSSE(w http.ResponseWriter, r *http.Request, as *activeStream) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "streaming not supported"})
		return
	}

	// Subscribe — get all past events plus a channel for future ones.
	history, ch := as.subscribe()
	defer as.unsubscribe(ch)

	// Replay buffered history.
	for _, event := range history {
		data, err := json.Marshal(event)
		if err != nil {
			continue
		}
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
	}
	flusher.Flush()

	// If stream already finished, send final events and return.
	select {
	case <-as.done:
		as.mu.Lock()
		streamErr := as.err
		doneMetrics := as.metrics
		as.mu.Unlock()

		if streamErr != nil {
			_, friendlyMsg := classifyHTTPError(streamErr)
			errData, _ := json.Marshal(vega.ChatEvent{
				Type:  vega.ChatEventError,
				Error: friendlyMsg,
				Code:  vega.ChatEventCodeFromError(streamErr),
			})
			fmt.Fprintf(w, "event: error\ndata: %s\n\n", errData)
		}
		writeRecalledSSE(w, as)
		doneData, _ := json.Marshal(vega.ChatEvent{Type: vega.ChatEventDone, Metrics: doneMetrics})
		fmt.Fprintf(w, "event: done\ndata: %s\n\n", doneData)
		flusher.Flush()
		return
	default:
	}

	// Stream live events.
	for {
		select {
		case event, ok := <-ch:
			if !ok {
				// Stream finished — send final events.
				as.mu.Lock()
				streamErr := as.err
				doneMetrics := as.metrics
				as.mu.Unlock()

				if streamErr != nil {
					_, friendlyMsg := classifyHTTPError(streamErr)
					errData, _ := json.Marshal(vega.ChatEvent{
						Type:  vega.ChatEventError,
						Error: friendlyMsg,
						Code:  vega.ChatEventCodeFromError(streamErr),
					})
					fmt.Fprintf(w, "event: error\ndata: %s\n\n", errData)
					flusher.Flush()
				}

				writeRecalledSSE(w, as)
				doneData, _ := json.Marshal(vega.ChatEvent{Type: vega.ChatEventDone, Metrics: doneMetrics})
				fmt.Fprintf(w, "event: done\ndata: %s\n\n", doneData)
				flusher.Flush()
				return
			}
			data, err := json.Marshal(event)
			if err != nil {
				continue
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
			flusher.Flush()

		case <-r.Context().Done():
			// Client disconnected — stream keeps running.
			return
		}
	}
}

func (s *Server) handleGetMemory(w http.ResponseWriter, r *http.Request) {
	baseAgent := r.PathValue("name")
	userID := r.URL.Query().Get("user")
	if userID == "" {
		userID = r.Header.Get("X-Auth-User")
	}
	if userID == "" {
		userID = "default"
	}

	memories, err := s.store.GetUserMemory(userID, baseAgent)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if memories == nil {
		memories = []UserMemory{}
	}

	writeJSON(w, http.StatusOK, MemoryResponse{
		UserID: userID,
		Agent:  baseAgent,
		Layers: memories,
	})
}

func (s *Server) handleDeleteMemory(w http.ResponseWriter, r *http.Request) {
	baseAgent := r.PathValue("name")
	userID := r.URL.Query().Get("user")
	if userID == "" {
		userID = r.Header.Get("X-Auth-User")
	}
	if userID == "" {
		userID = "default"
	}

	if err := s.store.DeleteUserMemory(userID, baseAgent); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleChatHistory(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	msgs, err := s.store.ListChatMessages(name)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if msgs == nil {
		msgs = []ChatMessage{}
	}
	writeJSON(w, http.StatusOK, msgs)
}

func (s *Server) handleClearChat(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	// Clear DB messages.
	if err := s.store.DeleteChatMessages(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}

	// Reset in-memory agent process so it starts fresh.
	if err := s.interp.ResetAgent(name); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// --- Workflow Handlers ---

func (s *Server) handleListWorkflows(w http.ResponseWriter, r *http.Request) {
	doc := s.interp.Document()

	resp := make([]WorkflowResponse, 0, len(doc.Workflows))
	for name, wf := range doc.Workflows {
		wr := WorkflowResponse{
			Name:        name,
			Description: wf.Description,
			Steps:       len(wf.Steps),
		}
		if len(wf.Inputs) > 0 {
			wr.Inputs = make(map[string]InputResponse, len(wf.Inputs))
			for iname, input := range wf.Inputs {
				wr.Inputs[iname] = InputResponse{
					Type:        input.Type,
					Description: input.Description,
					Required:    input.Required,
					Default:     input.Default,
					Enum:        input.Enum,
				}
			}
		}
		resp = append(resp, wr)
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRunWorkflow(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")

	doc := s.interp.Document()
	if _, ok := doc.Workflows[name]; !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("workflow '%s' not found", name)})
		return
	}

	var req WorkflowRunRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}

	runID := uuid.New().String()[:8]

	// Persist the run.
	inputsJSON, _ := json.Marshal(req.Inputs)
	s.store.InsertWorkflowRun(WorkflowRun{
		RunID:     runID,
		Workflow:  name,
		Inputs:    string(inputsJSON),
		Status:    "running",
		StartedAt: time.Now(),
	})

	// Execute async. Detached context so the workflow survives client
	// disconnect; carry forward auth + BYOK so LLM calls inside the
	// workflow run as the requesting user.
	reqCtx := r.Context()
	go func() {
		var ctx context.Context
		var cancel context.CancelFunc
		if d := workflowRunTimeout(doc, name); d > 0 {
			ctx, cancel = context.WithTimeout(context.Background(), d)
		} else {
			ctx, cancel = context.WithCancel(context.Background())
		}
		defer cancel()
		ctx = carryRequestValues(reqCtx, ctx)
		// Correlate step lifecycle events with the persisted run so per-
		// step checkpoints land on this run's row.
		ctx = dsl.ContextWithWorkflowRunID(ctx, runID)

		result, err := s.interp.Execute(ctx, name, req.Inputs)

		status := "completed"
		resultStr := fmt.Sprintf("%v", result)
		if err != nil {
			status = "failed"
			resultStr = err.Error()
		}

		s.store.UpdateWorkflowRun(runID, status, resultStr)
		s.stepCheckpoints.forget(runID)

		s.broker.Publish(BrokerEvent{
			Type:      "workflow." + status,
			Timestamp: time.Now(),
			Data: map[string]string{
				"run_id":   runID,
				"workflow": name,
				"status":   status,
			},
		})
	}()

	writeJSON(w, http.StatusAccepted, WorkflowRunResponse{
		RunID:  runID,
		Status: "running",
	})
}

// --- MCP Handlers ---

func (s *Server) handleMCPServers(w http.ResponseWriter, r *http.Request) {
	t := s.interp.Tools()
	statuses := t.MCPServerStatuses()

	// A server is editable only if it has a stored config row. Env/registry
	// auto-connected servers (e.g. composio via COMPOSIO_API_KEY) have none, so
	// the FE hides Edit for them rather than 404ing on getMCPServerConfig.
	editable := make(map[string]bool)
	if servers, err := s.store.ListMCPServers(); err == nil {
		for _, sc := range servers {
			editable[sc.Name] = true
		}
	}

	resp := make([]MCPServerResponse, 0, len(statuses))
	for _, st := range statuses {
		resp = append(resp, MCPServerResponse{
			Name:      st.Name,
			Connected: st.Connected,
			Transport: st.Transport,
			URL:       st.URL,
			Command:   st.Command,
			Tools:     st.Tools,
			Editable:  editable[st.Name],
		})
	}

	// Include connected built-in Go servers that aren't already listed.
	listed := make(map[string]bool, len(resp))
	for _, r := range resp {
		listed[r.Name] = true
	}
	for _, entry := range mcp.DefaultRegistry {
		if entry.BuiltinGo && !listed[entry.Name] && t.BuiltinServerConnected(entry.Name) {
			var toolNames []string
			for _, schema := range t.Schema() {
				if strings.HasPrefix(schema.Name, entry.Name+"__") {
					toolNames = append(toolNames, schema.Name)
				}
			}
			resp = append(resp, MCPServerResponse{
				Name:      entry.Name,
				Connected: true,
				Transport: "builtin",
				Tools:     toolNames,
			})
			listed[entry.Name] = true
		}
	}

	// Include disabled servers from persistence (not connected, but should be visible).
	if servers, err := s.store.ListMCPServers(); err == nil {
		for _, sc := range servers {
			if sc.Disabled && !listed[sc.Name] {
				resp = append(resp, MCPServerResponse{
					Name:     sc.Name,
					Disabled: true,
					Editable: true,
				})
			}
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

// --- MCP Connection Handlers ---

func (s *Server) handleMCPRegistry(w http.ResponseWriter, r *http.Request) {
	tools := s.interp.Tools()

	// Load existing settings for pre-filling env fields.
	settingsMap := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		for _, st := range settings {
			settingsMap[st.Key] = st.Key // just indicate existence, don't leak values
		}
	}

	resp := make([]MCPRegistryEntryResponse, 0)
	for _, entry := range mcp.DefaultRegistry {
		existing := make(map[string]string)
		allEnv := append(entry.RequiredEnv, entry.OptionalEnv...)
		for _, key := range allEnv {
			if _, ok := settingsMap[key]; ok {
				existing[key] = "configured"
			} else if os.Getenv(key) != "" {
				existing[key] = "configured"
			}
		}

		resp = append(resp, MCPRegistryEntryResponse{
			Name:             entry.Name,
			Description:      entry.Description,
			RequiredEnv:      entry.RequiredEnv,
			OptionalEnv:      entry.OptionalEnv,
			BuiltinGo:        entry.BuiltinGo,
			Connected:        tools.MCPServerConnected(entry.Name) || tools.BuiltinServerConnected(entry.Name),
			ExistingSettings: existing,
			Icon:             entry.Icon,
			Category:         entry.Category,
		})
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleConnectMCPServer(w http.ResponseWriter, r *http.Request) {
	var req ConnectMCPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "name is required"})
		return
	}

	tools := s.interp.Tools()

	// Check if already connected (MCP subprocess or built-in Go server).
	if tools.MCPServerConnected(req.Name) || tools.BuiltinServerConnected(req.Name) {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("server %q is already connected", req.Name)})
		return
	}

	var cfg mcp.ServerConfig

	// Check registry first.
	if entry, ok := mcp.Lookup(req.Name); ok {
		// Save env values as sensitive settings (namespaced per server).
		for key, val := range req.Env {
			if val != "" {
				if err := s.store.UpsertSetting(Setting{Key: mcpSettingKey(req.Name, key), Value: val, Sensitive: true}); err != nil {
					slog.Error("failed to save MCP env setting", "key", key, "error", err)
				}
			}
		}
		s.refreshToolSettings()

		// Build env map from per-server settings + request env.
		envMap := s.buildMCPEnvMap(req.Name, req.Env)

		// If this registry entry has a native Go implementation, use it
		// instead of spawning an external process.
		if entry.BuiltinGo && tools.HasBuiltinServer(req.Name) {
			for k, v := range envMap {
				os.Setenv(k, v)
			}
			numTools, err := tools.ConnectBuiltinServer(r.Context(), req.Name)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
					Name:      req.Name,
					Connected: false,
					Error:     err.Error(),
				})
				return
			}

			// Collect tool names from the builtin server schema.
			var toolNames []string
			for _, schema := range tools.Schema() {
				if strings.HasPrefix(schema.Name, req.Name+"__") {
					toolNames = append(toolNames, schema.Name)
				}
			}

			_ = numTools
			s.persistMCPServer(req)
			writeJSON(w, http.StatusOK, ConnectMCPResponse{
				Name:      req.Name,
				Connected: true,
				Tools:     toolNames,
			})
			return
		}

		cfg = entry.ToServerConfig(envMap)
	} else {
		// Custom server.
		cfg = mcp.ServerConfig{
			Name:    req.Name,
			Command: req.Command,
			Args:    req.Args,
			URL:     req.URL,
			Headers: req.Headers,
			Env:     req.Env,
		}
		switch req.Transport {
		case "http":
			cfg.Transport = mcp.TransportHTTP
		case "sse":
			cfg.Transport = mcp.TransportSSE
		default:
			cfg.Transport = mcp.TransportStdio
		}
		if req.Timeout > 0 {
			cfg.Timeout = time.Duration(req.Timeout) * time.Second
		}

		// Save any env values as sensitive settings (namespaced per server).
		for key, val := range req.Env {
			if val != "" {
				if err := s.store.UpsertSetting(Setting{Key: mcpSettingKey(req.Name, key), Value: val, Sensitive: true}); err != nil {
					slog.Error("failed to save MCP env setting", "key", key, "error", err)
				}
			}
		}
		s.refreshToolSettings()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	numTools, err := tools.ConnectMCPServer(ctx, cfg)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
			Name:      req.Name,
			Connected: false,
			Error:     err.Error(),
		})
		return
	}

	// Get tool names for response.
	statuses := tools.MCPServerStatuses()
	var toolNames []string
	for _, st := range statuses {
		if st.Name == req.Name {
			toolNames = st.Tools
			break
		}
	}

	_ = numTools
	s.persistMCPServer(req)
	writeJSON(w, http.StatusOK, ConnectMCPResponse{
		Name:      req.Name,
		Connected: true,
		Tools:     toolNames,
	})
}

func (s *Server) handleDisconnectMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	t := s.interp.Tools()

	// Try builtin server first, then MCP subprocess.
	if t.BuiltinServerConnected(name) {
		if err := t.DisconnectBuiltinServer(name); err != nil {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
			return
		}
	} else if err := t.DisconnectMCPServer(name); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
		return
	}

	// Remove from persistence so it won't auto-reconnect on restart.
	s.store.DeleteMCPServer(name)

	writeJSON(w, http.StatusOK, map[string]string{"status": "disconnected"})
}

func (s *Server) handleRefreshMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	t := s.interp.Tools()

	// Load persisted config so we can reconnect after disconnect.
	servers, err := s.store.ListMCPServers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to load server configs"})
		return
	}

	var req ConnectMCPRequest
	var found bool
	for _, sc := range servers {
		if sc.Name == name {
			if err := json.Unmarshal([]byte(sc.ConfigJSON), &req); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to parse server config"})
				return
			}
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("server %q not found in persisted configs", name)})
		return
	}

	// Load settings for env resolution.
	envMap := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		for _, st := range settings {
			envMap[st.Key] = st.Value
		}
	}
	for k := range req.Env {
		if val, ok := envMap[k]; ok {
			req.Env[k] = val
		}
	}

	// Disconnect the existing server.
	if t.BuiltinServerConnected(name) {
		if err := t.DisconnectBuiltinServer(name); err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: fmt.Sprintf("disconnect failed: %s", err)})
			return
		}
	} else if t.MCPServerConnected(name) {
		if err := t.DisconnectMCPServer(name); err != nil {
			writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: fmt.Sprintf("disconnect failed: %s", err)})
			return
		}
	}

	// Reconnect.
	var toolNames []string
	if entry, ok := mcp.Lookup(req.Name); ok {
		if entry.BuiltinGo && t.HasBuiltinServer(req.Name) {
			for k, v := range envMap {
				os.Setenv(k, v)
			}
			if _, err := t.ConnectBuiltinServer(r.Context(), req.Name); err != nil {
				writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
					Name: req.Name, Connected: false, Error: err.Error(),
				})
				return
			}
			for _, schema := range t.Schema() {
				if strings.HasPrefix(schema.Name, req.Name+"__") {
					toolNames = append(toolNames, schema.Name)
				}
			}
		} else {
			cfg := entry.ToServerConfig(envMap)
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			if _, err := t.ConnectMCPServer(ctx, cfg); err != nil {
				writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
					Name: req.Name, Connected: false, Error: err.Error(),
				})
				return
			}
			statuses := t.MCPServerStatuses()
			for _, st := range statuses {
				if st.Name == req.Name {
					toolNames = st.Tools
					break
				}
			}
		}
	} else {
		// Custom server.
		cfg := mcp.ServerConfig{
			Name:    req.Name,
			Command: req.Command,
			Args:    req.Args,
			URL:     req.URL,
			Headers: req.Headers,
			Env:     req.Env,
		}
		switch req.Transport {
		case "http":
			cfg.Transport = mcp.TransportHTTP
		case "sse":
			cfg.Transport = mcp.TransportSSE
		default:
			cfg.Transport = mcp.TransportStdio
		}
		if req.Timeout > 0 {
			cfg.Timeout = time.Duration(req.Timeout) * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if _, err := t.ConnectMCPServer(ctx, cfg); err != nil {
			writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
				Name: req.Name, Connected: false, Error: err.Error(),
			})
			return
		}
		statuses := t.MCPServerStatuses()
		for _, st := range statuses {
			if st.Name == req.Name {
				toolNames = st.Tools
				break
			}
		}
	}

	slog.Info("refreshed MCP server", "server", name, "tools", len(toolNames))
	writeJSON(w, http.StatusOK, ConnectMCPResponse{
		Name:      name,
		Connected: true,
		Tools:     toolNames,
	})
}

func (s *Server) handleGetMCPServerConfig(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	servers, err := s.store.ListMCPServers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to load server configs"})
		return
	}

	var req ConnectMCPRequest
	var found bool
	for _, sc := range servers {
		if sc.Name == name {
			if err := json.Unmarshal([]byte(sc.ConfigJSON), &req); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to parse server config"})
				return
			}
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("server %q not found", name)})
		return
	}

	// Collect env keys.
	var envKeys []string
	for k := range req.Env {
		envKeys = append(envKeys, k)
	}

	// Also include registry env keys if this is a registry server.
	_, isRegistry := mcp.Lookup(name)
	if isRegistry {
		if entry, ok := mcp.Lookup(name); ok {
			seen := make(map[string]bool)
			for _, k := range envKeys {
				seen[k] = true
			}
			for _, k := range entry.RequiredEnv {
				if !seen[k] {
					envKeys = append(envKeys, k)
					seen[k] = true
				}
			}
			for _, k := range entry.OptionalEnv {
				if !seen[k] {
					envKeys = append(envKeys, k)
				}
			}
		}
	}

	// Check which env keys have saved settings and return values.
	// Look up per-server namespaced keys first, fall back to bare keys for backward compat.
	existing := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		settingsMap := make(map[string]Setting)
		for _, st := range settings {
			settingsMap[st.Key] = st
		}
		for _, key := range envKeys {
			nsKey := mcpSettingKey(name, key)
			if st, ok := settingsMap[nsKey]; ok {
				existing[key] = st.Value
			} else if st, ok := settingsMap[key]; ok {
				existing[key] = st.Value
			} else if val := os.Getenv(key); val != "" {
				existing[key] = val
			}
		}
	}

	writeJSON(w, http.StatusOK, MCPServerConfigResponse{
		Name:             name,
		Transport:        req.Transport,
		Command:          req.Command,
		Args:             req.Args,
		URL:              req.URL,
		Headers:          req.Headers,
		Timeout:          req.Timeout,
		EnvKeys:          envKeys,
		ExistingSettings: existing,
		IsRegistry:       isRegistry,
	})
}

func (s *Server) handleUpdateMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	var req ConnectMCPRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}

	// Detect rename: the body name may differ from the URL path name.
	newName := req.Name
	if newName == "" {
		newName = name
	}
	req.Name = newName
	renamed := newName != name

	tools := s.interp.Tools()

	// If renaming, check the new name isn't already in use.
	if renamed {
		if tools.MCPServerConnected(newName) || tools.BuiltinServerConnected(newName) {
			writeJSON(w, http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("server %q already exists", newName)})
			return
		}
	}

	// Disconnect existing server.
	if tools.BuiltinServerConnected(name) {
		if err := tools.DisconnectBuiltinServer(name); err != nil {
			slog.Error("update: disconnect builtin failed", "server", name, "error", err)
		}
	} else if tools.MCPServerConnected(name) {
		if err := tools.DisconnectMCPServer(name); err != nil {
			slog.Error("update: disconnect mcp failed", "server", name, "error", err)
		}
	}

	// If renaming, migrate settings to new namespace and delete old persisted config.
	if renamed {
		if settings, err := s.store.ListSettings(); err == nil {
			for _, st := range settings {
				for k := range req.Env {
					oldKey := mcpSettingKey(name, k)
					if st.Key == oldKey {
						if err := s.store.UpsertSetting(Setting{Key: mcpSettingKey(newName, k), Value: st.Value, Sensitive: st.Sensitive}); err != nil {
							slog.Error("failed to migrate MCP env setting", "key", k, "error", err)
						}
					}
				}
			}
		}
		if err := s.store.DeleteMCPServer(name); err != nil {
			slog.Error("update: delete old server config failed", "server", name, "error", err)
		}
	}

	// Load persisted config to get all known env keys (the request only has changed values).
	envKeySet := make(map[string]bool)
	if servers, err := s.store.ListMCPServers(); err == nil {
		for _, sc := range servers {
			if sc.Name == name {
				var persisted ConnectMCPRequest
				if err := json.Unmarshal([]byte(sc.ConfigJSON), &persisted); err == nil {
					for k := range persisted.Env {
						envKeySet[k] = true
					}
				}
				break
			}
		}
	}
	// Also include registry env keys if applicable.
	if entry, ok := mcp.Lookup(name); ok {
		for _, k := range entry.RequiredEnv {
			envKeySet[k] = true
		}
		for _, k := range entry.OptionalEnv {
			envKeySet[k] = true
		}
	}

	// Save env values as sensitive settings (namespaced per new server name).
	for key, val := range req.Env {
		if val != "" {
			if err := s.store.UpsertSetting(Setting{Key: mcpSettingKey(newName, key), Value: val, Sensitive: true}); err != nil {
				slog.Error("failed to save MCP env setting", "key", key, "error", err)
			}
		}
	}
	s.refreshToolSettings()

	// Build env map: start with all known env keys from persisted config + registry, then overlay request values.
	allEnvKeys := make(map[string]string)
	for k := range envKeySet {
		allEnvKeys[k] = ""
	}
	for k, v := range req.Env {
		allEnvKeys[k] = v
	}
	envMap := s.buildMCPEnvMap(newName, allEnvKeys)

	// Reconnect.
	// For registry servers that were renamed, look up the original name.
	registryLookupName := newName
	if renamed {
		if _, ok := mcp.Lookup(name); ok {
			registryLookupName = name
		}
	}

	var toolNames []string
	if entry, ok := mcp.Lookup(registryLookupName); ok {
		if !renamed && entry.BuiltinGo && tools.HasBuiltinServer(newName) {
			for k, v := range envMap {
				os.Setenv(k, v)
			}
			if _, err := tools.ConnectBuiltinServer(r.Context(), newName); err != nil {
				writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
					Name: newName, Connected: false, Error: err.Error(),
				})
				return
			}
			for _, schema := range tools.Schema() {
				if strings.HasPrefix(schema.Name, newName+"__") {
					toolNames = append(toolNames, schema.Name)
				}
			}
		} else {
			cfg := entry.ToServerConfig(envMap)
			cfg.Name = newName // use the (possibly renamed) name
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			if _, err := tools.ConnectMCPServer(ctx, cfg); err != nil {
				writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
					Name: newName, Connected: false, Error: err.Error(),
				})
				return
			}
			for _, st := range tools.MCPServerStatuses() {
				if st.Name == newName {
					toolNames = st.Tools
					break
				}
			}
		}
	} else {
		// Custom server.
		cfg := mcp.ServerConfig{
			Name:    req.Name,
			Command: req.Command,
			Args:    req.Args,
			URL:     req.URL,
			Headers: req.Headers,
			Env:     req.Env,
		}
		switch req.Transport {
		case "http":
			cfg.Transport = mcp.TransportHTTP
		case "sse":
			cfg.Transport = mcp.TransportSSE
		default:
			cfg.Transport = mcp.TransportStdio
		}
		if req.Timeout > 0 {
			cfg.Timeout = time.Duration(req.Timeout) * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if _, err := tools.ConnectMCPServer(ctx, cfg); err != nil {
			writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
				Name: req.Name, Connected: false, Error: err.Error(),
			})
			return
		}
		for _, st := range tools.MCPServerStatuses() {
			if st.Name == req.Name {
				toolNames = st.Tools
				break
			}
		}
	}

	// For renamed registry servers, resolve command/args so the persisted config
	// is self-contained (registry lookup uses the original name which won't match).
	if renamed {
		if entry, ok := mcp.Lookup(name); ok {
			req.Transport = "stdio"
			req.Command = entry.Command
			req.Args = append([]string{}, entry.Args...)
		}
	}

	// Ensure all known env keys are in req.Env before persisting (persistMCPServer strips values but keeps keys).
	if req.Env == nil {
		req.Env = make(map[string]string)
	}
	for k := range envKeySet {
		if _, ok := req.Env[k]; !ok {
			req.Env[k] = ""
		}
	}

	// Persist updated config.
	s.persistMCPServer(req)

	slog.Info("updated MCP server", "server", newName, "tools", len(toolNames))
	writeJSON(w, http.StatusOK, ConnectMCPResponse{
		Name:      newName,
		Connected: true,
		Tools:     toolNames,
	})
}

func (s *Server) handleDuplicateMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	var body struct {
		NewName string `json:"new_name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.NewName == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "new_name is required"})
		return
	}

	tools := s.interp.Tools()

	// Check the new name isn't already in use.
	if tools.MCPServerConnected(body.NewName) || tools.BuiltinServerConnected(body.NewName) {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("server %q already exists", body.NewName)})
		return
	}

	// Load persisted config of the source server.
	servers, err := s.store.ListMCPServers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to load server configs"})
		return
	}

	var srcReq ConnectMCPRequest
	var found bool
	for _, sc := range servers {
		if sc.Name == name {
			if err := json.Unmarshal([]byte(sc.ConfigJSON), &srcReq); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to parse source config"})
				return
			}
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("server %q not found", name)})
		return
	}

	// For registry servers, resolve the actual command/args so the duplicate
	// works as a standalone custom server (registry lookup uses the name).
	if entry, ok := mcp.Lookup(name); ok {
		srcReq.Transport = "stdio"
		srcReq.Command = entry.Command
		srcReq.Args = append([]string{}, entry.Args...)
	}

	// Create the duplicate with the new name.
	dupReq := srcReq
	dupReq.Name = body.NewName

	// Copy env settings from source server to duplicate (with new namespace).
	envMap := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		settingsMap := make(map[string]Setting)
		for _, st := range settings {
			settingsMap[st.Key] = st
		}
		for k := range dupReq.Env {
			nsKey := mcpSettingKey(name, k)
			var val string
			if st, ok := settingsMap[nsKey]; ok {
				val = st.Value
			} else if st, ok := settingsMap[k]; ok {
				val = st.Value
			}
			if val != "" {
				envMap[k] = val
				// Save under the new server's namespace.
				if err := s.store.UpsertSetting(Setting{Key: mcpSettingKey(body.NewName, k), Value: val, Sensitive: true}); err != nil {
					slog.Error("failed to copy MCP env setting for duplicate", "key", k, "error", err)
				}
			}
		}
	}

	cfg := mcp.ServerConfig{
		Name:    dupReq.Name,
		Command: dupReq.Command,
		Args:    dupReq.Args,
		URL:     dupReq.URL,
		Headers: dupReq.Headers,
		Env:     envMap,
	}
	switch dupReq.Transport {
	case "http":
		cfg.Transport = mcp.TransportHTTP
	case "sse":
		cfg.Transport = mcp.TransportSSE
	default:
		cfg.Transport = mcp.TransportStdio
	}
	if dupReq.Timeout > 0 {
		cfg.Timeout = time.Duration(dupReq.Timeout) * time.Second
	}

	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()

	if _, err := tools.ConnectMCPServer(ctx, cfg); err != nil {
		writeJSON(w, http.StatusBadGateway, ConnectMCPResponse{
			Name: dupReq.Name, Connected: false, Error: err.Error(),
		})
		return
	}

	var toolNames []string
	for _, st := range tools.MCPServerStatuses() {
		if st.Name == dupReq.Name {
			toolNames = st.Tools
			break
		}
	}

	s.persistMCPServer(dupReq)

	slog.Info("duplicated MCP server", "source", name, "new", dupReq.Name, "tools", len(toolNames))
	writeJSON(w, http.StatusOK, ConnectMCPResponse{
		Name:      dupReq.Name,
		Connected: true,
		Tools:     toolNames,
	})
}

func (s *Server) handleToggleMCPServer(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "server name is required"})
		return
	}

	var body struct {
		Disabled bool `json:"disabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}

	if err := s.store.SetMCPServerDisabled(name, body.Disabled); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
		return
	}

	t := s.interp.Tools()

	if body.Disabled {
		// Disconnect the running server but keep it in persistence.
		if t.BuiltinServerConnected(name) {
			t.DisconnectBuiltinServer(name)
		} else if t.MCPServerConnected(name) {
			t.DisconnectMCPServer(name)
		}
		slog.Info("disabled MCP server", "server", name)
		writeJSON(w, http.StatusOK, map[string]string{"status": "disabled"})
		return
	}

	// Re-enable: reconnect the server.
	servers, err := s.store.ListMCPServers()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to load server configs"})
		return
	}

	var req ConnectMCPRequest
	for _, sc := range servers {
		if sc.Name == name {
			if err := json.Unmarshal([]byte(sc.ConfigJSON), &req); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "failed to parse server config"})
				return
			}
			break
		}
	}

	// Build env map from stored settings.
	envMap := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		for _, st := range settings {
			envMap[st.Key] = st.Value
		}
	}
	for k := range req.Env {
		if val, ok := envMap[k]; ok {
			req.Env[k] = val
		}
	}

	// Reconnect.
	var toolNames []string
	if entry, ok := mcp.Lookup(req.Name); ok {
		if entry.BuiltinGo && t.HasBuiltinServer(req.Name) {
			for k, v := range envMap {
				os.Setenv(k, v)
			}
			if _, err := t.ConnectBuiltinServer(r.Context(), req.Name); err != nil {
				writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
				return
			}
			for _, schema := range t.Schema() {
				if strings.HasPrefix(schema.Name, req.Name+"__") {
					toolNames = append(toolNames, schema.Name)
				}
			}
		} else {
			cfg := entry.ToServerConfig(envMap)
			ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
			defer cancel()
			if _, err := t.ConnectMCPServer(ctx, cfg); err != nil {
				writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
				return
			}
			for _, st := range t.MCPServerStatuses() {
				if st.Name == req.Name {
					toolNames = st.Tools
					break
				}
			}
		}
	} else {
		// Custom server.
		cfg := mcp.ServerConfig{
			Name:    req.Name,
			Command: req.Command,
			Args:    req.Args,
			URL:     req.URL,
			Headers: req.Headers,
			Env:     req.Env,
		}
		switch req.Transport {
		case "http":
			cfg.Transport = mcp.TransportHTTP
		case "sse":
			cfg.Transport = mcp.TransportSSE
		default:
			cfg.Transport = mcp.TransportStdio
		}
		if req.Timeout > 0 {
			cfg.Timeout = time.Duration(req.Timeout) * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
		defer cancel()
		if _, err := t.ConnectMCPServer(ctx, cfg); err != nil {
			writeJSON(w, http.StatusBadGateway, ErrorResponse{Error: err.Error()})
			return
		}
		for _, st := range t.MCPServerStatuses() {
			if st.Name == req.Name {
				toolNames = st.Tools
				break
			}
		}
	}

	slog.Info("enabled MCP server", "server", name, "tools", len(toolNames))
	writeJSON(w, http.StatusOK, ConnectMCPResponse{
		Name:      name,
		Connected: true,
		Tools:     toolNames,
	})
}

// mcpSettingKey returns a per-server namespaced key for storing MCP env settings.
// This prevents duplicate servers (which share the same env key names) from clobbering each other.
func mcpSettingKey(serverName, envKey string) string {
	return "mcp:" + serverName + ":" + envKey
}

// MCPSettingKey is the public form of mcpSettingKey, for product
// integrations that persist their own per-server settings (Vapi etc.).
func MCPSettingKey(serverName, envKey string) string {
	return mcpSettingKey(serverName, envKey)
}

// BuildMCPEnvMap is the public wrapper for buildMCPEnvMap so product
// integrations can hydrate the env map their builtin server reads.
func (s *Server) BuildMCPEnvMap(serverName string, reqEnv map[string]string) map[string]string {
	return s.buildMCPEnvMap(serverName, reqEnv)
}

// PersistMCPServer is the public wrapper for persistMCPServer so product
// integrations register their server-config so autoConnectPersistedServers
// reconnects after a restart.
func (s *Server) PersistMCPServer(req ConnectMCPRequest) {
	s.persistMCPServer(req)
}

// RefreshToolSettings is the public wrapper for refreshToolSettings.
func (s *Server) RefreshToolSettings() {
	s.refreshToolSettings()
}

// buildMCPEnvMap builds an env map for an MCP server by looking up per-server
// namespaced settings, falling back to bare keys, and merging request overrides.
func (s *Server) buildMCPEnvMap(serverName string, reqEnv map[string]string) map[string]string {
	envMap := make(map[string]string)
	if settings, err := s.store.ListSettings(); err == nil {
		settingsMap := make(map[string]string)
		for _, st := range settings {
			settingsMap[st.Key] = st.Value
		}

		// First, pick up any namespaced settings for this server (mcp:<name>:<key>).
		// This handles cases where reqEnv is empty but settings exist.
		nsPrefix := "mcp:" + serverName + ":"
		for fullKey, val := range settingsMap {
			if strings.HasPrefix(fullKey, nsPrefix) {
				bareKey := fullKey[len(nsPrefix):]
				envMap[bareKey] = val
			}
		}

		// Then look up explicitly requested keys (from persisted config / registry / request).
		for k := range reqEnv {
			if _, already := envMap[k]; already {
				continue
			}
			nsKey := mcpSettingKey(serverName, k)
			if val, ok := settingsMap[nsKey]; ok {
				envMap[k] = val
			} else if val, ok := settingsMap[k]; ok {
				envMap[k] = val
			}
		}
	}
	// Request values override stored settings.
	for k, v := range reqEnv {
		if v != "" {
			envMap[k] = v
		}
	}
	return envMap
}

// persistMCPServer saves the MCP server connect request so it auto-reconnects on restart.
func (s *Server) persistMCPServer(req ConnectMCPRequest) {
	// Strip env values — they're already saved as sensitive settings.
	// We keep the keys so we know which settings to load on reconnect.
	stripped := req
	stripped.Env = make(map[string]string, len(req.Env))
	for k := range req.Env {
		stripped.Env[k] = ""
	}
	configJSON, err := json.Marshal(stripped)
	if err != nil {
		slog.Error("failed to marshal MCP server config", "name", req.Name, "error", err)
		return
	}
	if err := s.store.UpsertMCPServer(req.Name, string(configJSON)); err != nil {
		slog.Error("failed to persist MCP server", "name", req.Name, "error", err)
	}
}

// --- Stats Handler ---

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	procs := s.interp.Orchestrator().List()

	stats := StatsResponse{
		TotalProcesses: len(procs),
		Uptime:         time.Since(s.startedAt).Truncate(time.Second).String(),
	}

	for _, p := range procs {
		switch p.Status() {
		case vega.StatusRunning, vega.StatusPending:
			stats.RunningProcesses++
		case vega.StatusCompleted:
			stats.CompletedProcesses++
		case vega.StatusFailed, vega.StatusTimeout:
			stats.FailedProcesses++
		}

		m := p.Metrics()
		stats.TotalInputTokens += m.InputTokens
		stats.TotalOutputTokens += m.OutputTokens
		stats.TotalCacheCreationTokens += m.CacheCreationInputTokens
		stats.TotalCacheReadTokens += m.CacheReadInputTokens
		stats.TotalCostUSD += m.CostUSD
		stats.TotalToolCalls += m.ToolCalls
		stats.TotalErrors += m.Errors
	}

	writeJSON(w, http.StatusOK, stats)
}

// --- Spawn Tree Handler ---

func (s *Server) handleSpawnTree(w http.ResponseWriter, r *http.Request) {
	tree := s.interp.Orchestrator().GetSpawnTree()

	resp := make([]SpawnTreeNodeResponse, 0, len(tree))
	for _, node := range tree {
		resp = append(resp, treeNodeToResponse(node))
	}

	writeJSON(w, http.StatusOK, resp)
}

// --- Settings Handlers ---

func (s *Server) handleListSettings(w http.ResponseWriter, r *http.Request) {
	settings, err := s.store.ListSettings()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if settings == nil {
		settings = []Setting{}
	}

	// Mask sensitive values in response.
	for i := range settings {
		if settings[i].Sensitive {
			settings[i].Value = "********"
		}
	}

	writeJSON(w, http.StatusOK, settings)
}

func (s *Server) handleUpsertSetting(w http.ResponseWriter, r *http.Request) {
	var req Setting
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Key == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "key is required"})
		return
	}

	if err := s.store.UpsertSetting(req); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}

	// Refresh settings on the tools collection.
	s.refreshToolSettings()

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleDeleteSetting(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	if key == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "key is required"})
		return
	}

	if err := s.store.DeleteSetting(key); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "setting not found"})
		return
	}

	// Refresh settings on the tools collection.
	s.refreshToolSettings()

	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// --- Schedule Handlers ---

func (s *Server) handleListSchedules(w http.ResponseWriter, r *http.Request) {
	jobs := s.scheduler.ListJobs()
	writeJSON(w, http.StatusOK, jobs)
}

func (s *Server) handleDeleteSchedule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "schedule name is required"})
		return
	}
	if err := s.scheduler.RemoveJob(name); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

func (s *Server) handleToggleSchedule(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if name == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "schedule name is required"})
		return
	}

	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}

	// Find the existing job, update enabled state, and re-add it.
	jobs := s.scheduler.ListJobs()
	var found bool
	for _, job := range jobs {
		if job.Name == name {
			found = true
			job.Enabled = req.Enabled
			if err := s.scheduler.RemoveJob(name); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
				return
			}
			if err := s.scheduler.AddJob(job); err != nil {
				writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
				return
			}
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("schedule %q not found", name)})
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// --- Agent Template Handlers ---

func (s *Server) handleExportTemplate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	doc := s.interp.Document()

	agentDef, ok := doc.Agents[name]
	if !ok {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: fmt.Sprintf("agent %q not found", name)})
		return
	}

	// Filter out MCP-specific tools (contain "__" separator).
	var portableTools []string
	for _, t := range agentDef.Tools {
		if !strings.Contains(t, "__") {
			portableTools = append(portableTools, t)
		}
	}

	companyName := ""
	if s.company != nil {
		companyName = s.company.Name
	}

	tmpl := AgentTemplateResponse{
		Version:        "1",
		Name:           name,
		DisplayName:    agentDef.DisplayName,
		Title:          agentDef.Title,
		Description:    agentDef.Description,
		Avatar:         agentDef.Avatar,
		Icon:           agentDef.Icon,
		AvatarGradient: agentDef.AvatarGradient,
		Model:          agentDef.Model,
		System:         agentDef.System,
		Tools:          portableTools,
		Team:           agentDef.Team,
		ExportedBy:     companyName,
		ExportedAt:     time.Now().UTC().Format(time.RFC3339),
	}

	writeJSON(w, http.StatusOK, tmpl)
}

func (s *Server) handleImportTemplate(w http.ResponseWriter, r *http.Request) {
	var tmpl AgentTemplateResponse
	if err := json.NewDecoder(r.Body).Decode(&tmpl); err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid JSON body"})
		return
	}

	if tmpl.Name == "" || tmpl.Model == "" || tmpl.System == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "name, model, and system are required"})
		return
	}

	// Check if agent already exists.
	doc := s.interp.Document()
	if _, exists := doc.Agents[tmpl.Name]; exists {
		writeJSON(w, http.StatusConflict, ErrorResponse{Error: fmt.Sprintf("agent %q already exists", tmpl.Name)})
		return
	}

	// Create the agent definition.
	agentDef := &dsl.Agent{
		Name:           tmpl.Name,
		DisplayName:    tmpl.DisplayName,
		Title:          tmpl.Title,
		Description:    tmpl.Description,
		Avatar:         tmpl.Avatar,
		Icon:           tmpl.Icon,
		AvatarGradient: tmpl.AvatarGradient,
		Model:          tmpl.Model,
		System:         tmpl.System,
		Tools:          tmpl.Tools,
		Team:           tmpl.Team,
	}

	s.interp.AddAgent(tmpl.Name, agentDef)

	// Persist as composed agent.
	now := time.Now().UTC()
	if err := s.store.InsertComposedAgent(ComposedAgent{
		Name:           agentDef.Name,
		DisplayName:    agentDef.DisplayName,
		Title:          agentDef.Title,
		Description:    agentDef.Description,
		Avatar:         agentDef.Avatar,
		Icon:           agentDef.Icon,
		AvatarGradient: agentDef.AvatarGradient,
		Model:          agentDef.Model,
		System:         agentDef.System,
		Tools:          agentDef.Tools,
		Team:           agentDef.Team,
		CreatedAt:      now,
		UpdatedAt:      now,
	}); err != nil {
		slog.Error("failed to persist imported agent", "agent", agentDef.Name, "error", err)
	}

	s.broker.Publish(BrokerEvent{
		Type:      "agent.created",
		Agent:     agentDef.Name,
		Timestamp: time.Now(),
	})

	writeJSON(w, http.StatusCreated, CreateAgentResponse{
		Name:  tmpl.Name,
		Model: tmpl.Model,
		Tools: tmpl.Tools,
	})
}

// --- Inbox Handler ---

func (s *Server) handleListInbox(w http.ResponseWriter, r *http.Request) {
	status := r.URL.Query().Get("status")
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if n, err := fmt.Sscanf(l, "%d", &limit); n != 1 || err != nil {
			limit = 50
		}
	}

	items, err := s.store.ListInboxItems(status, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if items == nil {
		items = []InboxItem{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleClearResolvedInbox(w http.ResponseWriter, r *http.Request) {
	count, err := s.store.DeleteResolvedInboxItems()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": count})
}

// handleResolveInboxItem flips a single inbox item to status=resolved.
// Body is optional — an empty/missing resolution string is allowed
// because the UI's "Resolve" button is a single click and the user has
// no obvious thing to type. Returns 404 when the id doesn't exist.
func (s *Server) handleResolveInboxItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid id"})
		return
	}
	var body struct {
		Resolution string `json:"resolution"`
	}
	// Empty bodies are fine — ignore decode errors and proceed with
	// resolution="". Reject only on a real bad-JSON payload.
	if r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && err != io.EOF {
			writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid json body"})
			return
		}
	}
	if err := s.store.ResolveInboxItem(id, body.Resolution); err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "inbox item not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "resolved"})
}

// handleDeleteInboxItem hard-deletes a single inbox item. Returns 204
// on success, 404 when the id doesn't exist. By design there is no
// confirm step or undo — the UI surfaces a destructive button and the
// user can re-trigger work by talking to the orchestrator.
func (s *Server) handleDeleteInboxItem(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid id"})
		return
	}
	if err := s.store.DeleteInboxItem(id); err != nil {
		if err == sql.ErrNoRows {
			writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "inbox item not found"})
			return
		}
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// --- Helpers ---

func processToResponse(p *vega.Process) ProcessResponse {
	agentName := ""
	if p.Agent != nil {
		agentName = p.Agent.Name
	}
	m := p.Metrics()

	resp := ProcessResponse{
		ID:          p.ID,
		Agent:       agentName,
		Task:        p.Task,
		Status:      string(p.Status()),
		StartedAt:   p.StartedAt,
		ParentID:    p.ParentID,
		SpawnDepth:  p.SpawnDepth,
		SpawnReason: p.SpawnReason,
		Metrics: MetricsResponse{
			Iterations:   m.Iterations,
			InputTokens:  m.InputTokens,
			OutputTokens: m.OutputTokens,
			CostUSD:      m.CostUSD,
			ToolCalls:    m.ToolCalls,
			Errors:       m.Errors,
			LastActiveAt: m.LastActiveAt,
		},
	}
	if !m.CompletedAt.IsZero() {
		resp.CompletedAt = &m.CompletedAt
	}
	return resp
}

func treeNodeToResponse(node *vega.SpawnTreeNode) SpawnTreeNodeResponse {
	children := make([]SpawnTreeNodeResponse, 0, len(node.Children))
	for _, child := range node.Children {
		children = append(children, treeNodeToResponse(child))
	}
	return SpawnTreeNodeResponse{
		ProcessID:   node.ProcessID,
		AgentName:   node.AgentName,
		Task:        node.Task,
		Status:      string(node.Status),
		SpawnDepth:  node.SpawnDepth,
		SpawnReason: node.SpawnReason,
		StartedAt:   node.StartedAt,
		Children:    children,
	}
}

// classifyHTTPError maps an error to an HTTP status code and user-friendly message
// using vega.ClassifyError.
func classifyHTTPError(err error) (int, string) {
	class := vega.ClassifyError(err)
	switch class {
	case vega.ErrClassAuthentication:
		return http.StatusUnauthorized,
			"API key is missing or invalid. Check your ~/.vega/env file or run 'vega init'."
	case vega.ErrClassRateLimit:
		return http.StatusTooManyRequests,
			"Rate limited by the AI provider. Please wait a moment and try again."
	case vega.ErrClassOverloaded:
		return http.StatusServiceUnavailable,
			"The AI provider is currently overloaded. Please try again shortly."
	case vega.ErrClassBudgetExceeded:
		return http.StatusPaymentRequired,
			"Budget exceeded for this agent."
	default:
		return http.StatusInternalServerError, err.Error()
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// --- Reset Handler ---

func (s *Server) handleReset(w http.ResponseWriter, r *http.Request) {
	slog.Info("reset: stopping all agent processes")

	// 1. Kill all agent processes and remove composed (non-YAML) agents.
	s.interp.RemoveComposedAgents()
	for name := range s.interp.Agents() {
		if err := s.interp.ResetAgent(name); err != nil {
			slog.Warn("reset: failed to reset agent", "agent", name, "error", err)
		}
	}

	// 2. Disconnect MCP servers.
	s.interp.Tools().DisconnectMCP()

	// 3. Clear database tables.
	if err := s.store.ResetData(); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: "clear database: " + err.Error()})
		return
	}

	// 4. Clear workspace files on disk.
	workspace := vega.WorkspacePath()

	// Make all directories writable first (Go module caches etc. mark dirs read-only).
	filepath.Walk(workspace, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() && info.Mode()&0200 == 0 {
			os.Chmod(path, info.Mode()|0200)
		}
		return nil
	})

	entries, err := os.ReadDir(workspace)
	if err == nil {
		for _, e := range entries {
			p := filepath.Join(workspace, e.Name())
			if err := os.RemoveAll(p); err != nil {
				slog.Warn("reset: failed to remove workspace entry", "path", p, "error", err)
			}
		}
	}

	// 5. Clear active project.
	s.interp.Tools().SetActiveProject("")

	// 6. Re-initialize from YAML config — reconnect MCP servers and recreate
	// YAML-defined channels so the project returns to its factory state.
	ctx := r.Context()
	s.autoConnectBuiltinServers(ctx)
	s.autoConnectPersistedServers(ctx)

	if doc := s.interp.Document(); doc != nil && doc.Channels != nil {
		for name, chDef := range doc.Channels {
			id := "ch_" + name
			mode := chDef.Mode
			if err := s.store.CreateChannel(id, name, chDef.Description, "yaml", chDef.Team, mode); err != nil {
				slog.Warn("reset: failed to recreate YAML channel", "name", name, "error", err)
			}
		}
	}

	slog.Info("reset: complete — project restored to YAML-defined state")
	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

// --- Prompt History Handlers ---

func (s *Server) handleListPromptHistory(w http.ResponseWriter, r *http.Request) {
	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}

	items, err := s.store.ListPromptHistory(limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if items == nil {
		items = []PromptHistoryItem{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleSearchPromptHistory(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if q == "" {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "q parameter is required"})
		return
	}

	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}

	items, err := s.store.SearchPromptHistory(q, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	if items == nil {
		items = []PromptHistoryItem{}
	}
	writeJSON(w, http.StatusOK, items)
}

func (s *Server) handleDeletePromptHistory(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, ErrorResponse{Error: "invalid id"})
		return
	}

	if err := s.store.DeletePromptHistory(id); err != nil {
		writeJSON(w, http.StatusNotFound, ErrorResponse{Error: "prompt not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// handleMarkChatRead marks all messages in a DM conversation as read.
func (s *Server) handleMarkChatRead(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("name")
	userID := r.Header.Get("X-Auth-User")
	if userID == "" {
		userID = "default"
	}
	if err := s.store.MarkChatRead(agent, userID); err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleChatUnreadCounts returns unread counts for all DM conversations.
func (s *Server) handleChatUnreadCounts(w http.ResponseWriter, r *http.Request) {
	userID := r.Header.Get("X-Auth-User")
	if userID == "" {
		userID = "default"
	}
	counts, err := s.store.ChatUnreadCounts(userID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, ErrorResponse{Error: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, counts)
}
