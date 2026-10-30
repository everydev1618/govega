// Package dsl provides the Vega DSL parser and interpreter.
package dsl

import (
	"strconv"
	"time"
)

// CompanySibling represents a sibling Vega instance for company switching.
type CompanySibling struct {
	Name string `yaml:"name" json:"name"`
	URL  string `yaml:"url" json:"url"`
	Icon string `yaml:"icon,omitempty" json:"icon,omitempty"`
}

// Company represents the company identity for a Vega instance.
type Company struct {
	ID          string           `yaml:"id" json:"id"`
	Name        string           `yaml:"name" json:"name"`
	Description string           `yaml:"description,omitempty" json:"description,omitempty"`
	Location    string           `yaml:"location,omitempty" json:"location,omitempty"`
	LogoURL     string           `yaml:"logo_url,omitempty" json:"logo_url,omitempty"`
	AccentColor string           `yaml:"accent_color,omitempty" json:"accent_color,omitempty"`
	Siblings    []CompanySibling `yaml:"siblings,omitempty" json:"siblings,omitempty"`
}

// AgentTemplate is a portable agent definition for export/import across instances.
type AgentTemplate struct {
	Version        string   `json:"version" yaml:"version"`
	Name           string   `json:"name" yaml:"name"`
	DisplayName    string   `json:"display_name,omitempty" yaml:"display_name,omitempty"`
	Title          string   `json:"title,omitempty" yaml:"title,omitempty"`
	Description    string   `json:"description,omitempty" yaml:"description,omitempty"`
	Avatar         string   `json:"avatar,omitempty" yaml:"avatar,omitempty"`
	Icon           string   `json:"icon,omitempty" yaml:"icon,omitempty"`
	AvatarGradient []string `json:"avatar_gradient,omitempty" yaml:"avatar_gradient,omitempty"`
	Model          string   `json:"model" yaml:"model"`
	System         string   `json:"system" yaml:"system"`
	Tools          []string `json:"tools,omitempty" yaml:"tools,omitempty"`
	Team           []string `json:"team,omitempty" yaml:"team,omitempty"`
	ExportedBy     string   `json:"exported_by,omitempty" yaml:"exported_by,omitempty"`
	ExportedAt     string   `json:"exported_at,omitempty" yaml:"exported_at,omitempty"`
}

// ChannelDef defines a channel in the DSL.
type ChannelDef struct {
	Description string   `yaml:"description"`
	Team        []string `yaml:"team"`
	Mode        string   `yaml:"mode"` // "" (default) or "social"
}

// Document represents a parsed .vega.yaml file.
type Document struct {
	Name        string                 `yaml:"name"`
	Description string                 `yaml:"description"`
	Agents      map[string]*Agent      `yaml:"agents"`
	Channels    map[string]*ChannelDef `yaml:"channels"`
	Workflows   map[string]*Workflow   `yaml:"workflows"`
	Tools       map[string]*ToolDef    `yaml:"tools"`
	// Norms are named guidance blocks that can be appended to an agent's
	// system prompt at runtime. Use the interpreter's Norm() accessor to
	// look one up by name; the host application decides which norm (if
	// any) applies to a given session via the ExtraSystemProvider hook.
	Norms    map[string]*Norm `yaml:"norms,omitempty"`
	Settings *Settings        `yaml:"settings"`
	Company  *Company         `yaml:"company,omitempty"`
}

// Norm is a named writing/style guidance block defined in YAML. The
// `system` field is the text appended to an agent's system prompt when
// the norm is active for a session. `description` is human-facing copy
// for selection UIs.
type Norm struct {
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	System      string `yaml:"system" json:"system"`
}

// Agent represents an agent definition in the DSL.
type Agent struct {
	Name        string `yaml:"name"`
	DisplayName string `yaml:"display_name"`
	Title       string `yaml:"title"`
	// Description is a short paragraph of body text describing the agent's
	// purpose, surfaced on agent cards and detail pages. Distinct from
	// `system` (which is the LLM-facing prompt) — intended for users.
	Description string `yaml:"description,omitempty" json:"description,omitempty"`
	Avatar      string `yaml:"avatar"`
	// Icon is a Lucide icon name (frontend uses lucide-react). Lets each
	// agent render with a distinctive glyph instead of an identical robot.
	Icon string `yaml:"icon,omitempty" json:"icon,omitempty"`
	// AvatarGradient is a 2-stop CSS color array (e.g. ["#EF4444", "#DC2626"])
	// used as the background gradient behind the icon/avatar.
	AvatarGradient []string `yaml:"avatar_gradient,omitempty" json:"avatar_gradient,omitempty"`
	Extends        string   `yaml:"extends"`
	Model          string   `yaml:"model"`
	FallbackModel  string   `yaml:"fallback_model"`
	// Models maps step-type tags (e.g. "classify", "code", "summarize") to
	// model IDs. Lookups that miss this map fall back to Model. Unset keys
	// are filled at validate time from Settings.DefaultModels.
	Models         map[string]string  `yaml:"models,omitempty"`
	System         string             `yaml:"system"`
	Temperature    *float64           `yaml:"temperature"`
	MaxTokens      int                `yaml:"max_tokens"`
	Effort         string             `yaml:"effort"` // "low" | "medium" | "high" | "xhigh" | "max"
	Budget         string             `yaml:"budget"` // e.g., "$0.50"
	Tools          []string           `yaml:"tools"`
	Knowledge      []string           `yaml:"knowledge"`
	Team           []string           `yaml:"team"`
	Supervision    *SupervisionDef    `yaml:"supervision"`
	Retry          *RetryDef          `yaml:"retry"`
	RateLimit      *RateLimitDef      `yaml:"rate_limit"`
	CircuitBreaker *CircuitBreakerDef `yaml:"circuit_breaker"`
	Skills         *SkillsDef         `yaml:"skills"`
	Delegation     *DelegationDef     `yaml:"delegation"`
	Memory         *MemoryDef         `yaml:"memory"`
	// Triggers declare the events this agent reacts to (reactive cognition).
	// See docs/reactive-agents-design.md §4.2.
	Triggers []TriggerDef `yaml:"triggers,omitempty" json:"triggers,omitempty"`

	// Norm is the name of a top-level `norms:` entry whose guidance is
	// composed into this agent's system prompt at spawn time. Empty
	// means no norm is applied. The parser validates that the name
	// resolves to a defined norm.
	Norm string `yaml:"norm,omitempty" json:"norm,omitempty"`

	// IsMeta marks an agent as a built-in meta-agent (e.g. orchestrator,
	// builder). Meta-agents are filtered out of "team" / "channel member"
	// listings and protected from runtime mutation. Set by Inject*-style
	// constructors; not parsed from YAML.
	IsMeta bool `yaml:"-" json:"-"`
}

// TriggerDef declares one reactive subscription in the DSL: when an event of
// type `on` (a glob like "agent.*") arrives and its optional `where` predicate
// holds, the agent wakes with `prompt` rendered against the event. `gate`
// selects the salience tier ("" = rules only, "model" = cheap classifier).
type TriggerDef struct {
	On     string `yaml:"on" json:"on"`
	Where  string `yaml:"where,omitempty" json:"where,omitempty"`
	Gate   string `yaml:"gate,omitempty" json:"gate,omitempty"`
	Prompt string `yaml:"prompt" json:"prompt"`
}

// MemoryDef configures per-agent memory behavior.
type MemoryDef struct {
	// Reflect enables a small post-turn reflection inference that asks the
	// model what is worth remembering and writes typed memories on the
	// agent's behalf. Default false. The global VEGA_REFLECTION env var
	// can override (false=kill switch, true=on for every agent).
	Reflect bool `yaml:"reflect"`
}

// DelegationDef configures context-aware delegation for an agent.
type DelegationDef struct {
	ContextWindow int      `yaml:"context_window"` // number of recent messages to forward
	IncludeRoles  []string `yaml:"include_roles"`  // filter by role (user, assistant, system)
	Blackboard    bool     `yaml:"blackboard"`     // enable shared blackboard for team
}

// SkillsDef configures skills for an agent.
type SkillsDef struct {
	Directories []string `yaml:"directories"`
	Include     []string `yaml:"include"`
	Exclude     []string `yaml:"exclude"`
	MaxActive   int      `yaml:"max_active"`
}

// SupervisionDef is DSL supervision configuration.
type SupervisionDef struct {
	Strategy    string `yaml:"strategy"` // restart, stop, escalate
	MaxRestarts int    `yaml:"max_restarts"`
	Window      string `yaml:"window"` // e.g., "10m"
}

// RetryDef is DSL retry configuration.
type RetryDef struct {
	MaxAttempts int    `yaml:"max_attempts"`
	Backoff     string `yaml:"backoff"` // linear, exponential, constant
}

// CircuitBreakerDef is DSL circuit breaker configuration.
type CircuitBreakerDef struct {
	Threshold   int    `yaml:"threshold"`     // failures before opening
	ResetAfter  string `yaml:"reset_after"`   // e.g., "30s", "1m"
	HalfOpenMax int    `yaml:"half_open_max"` // probes allowed in half-open
}

// Workflow represents a workflow definition in the DSL.
type Workflow struct {
	Description string            `yaml:"description"`
	Inputs      map[string]*Input `yaml:"inputs"`
	Steps       []Step            `yaml:"steps"`
	Output      any               `yaml:"output"` // string or map
}

// Input defines a workflow input parameter.
type Input struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Enum        []string `yaml:"enum"`
	Min         *float64 `yaml:"min"`
	Max         *float64 `yaml:"max"`
}

// Step is a workflow step (can be various types).
// This uses a flexible structure to handle the natural language format.
type Step struct {
	// Agent step fields
	Agent           string `yaml:"-"` // Extracted from key
	Action          string `yaml:"-"` // Extracted from key
	Send            string `yaml:"send"`
	Save            string `yaml:"save"`
	Timeout         string `yaml:"timeout"`
	Budget          string `yaml:"budget"`
	Retry           int    `yaml:"retry"`
	If              string `yaml:"if"`
	ContinueOnError bool   `yaml:"continue_on_error"`
	Format          string `yaml:"format"` // json, yaml, etc.

	// Control flow fields
	Condition string `yaml:"-"` // For if steps
	Then      []Step `yaml:"then"`
	Else      []Step `yaml:"else"`

	// Loop fields
	ForEach string  `yaml:"for"`   // "item in items"
	Steps   []Step  `yaml:"steps"` // for-each body
	Repeat  *Repeat `yaml:"repeat"`

	// Parallel fields
	Parallel []Step `yaml:"parallel"`

	// Sub-workflow fields
	Workflow string         `yaml:"workflow"`
	With     map[string]any `yaml:"with"`

	// Human review gate
	Approval *ApprovalDef `yaml:"approval"`

	// Special fields
	Set    map[string]any `yaml:"set"`
	Return string         `yaml:"return"`
	Try    []Step         `yaml:"try"`
	Catch  []Step         `yaml:"catch"`

	// Raw for flexible parsing
	Raw map[string]any `yaml:"-"`
}

// ApprovalDef is a human review gate: the workflow pauses until the
// assignee approves. On rejection the Revise steps run with the decision
// in {{approval}} and the gate asks again, up to MaxRounds.
type ApprovalDef struct {
	Title     string `yaml:"title"`
	Assignee  string `yaml:"assignee"`
	Details   string `yaml:"details"`
	MaxRounds int    `yaml:"max_rounds"`
	Revise    []Step `yaml:"revise"`
}

// Repeat defines a repeat-until loop.
type Repeat struct {
	Steps []Step `yaml:"steps"`
	Until string `yaml:"until"`
	Max   int    `yaml:"max"`
}

// ToolDef is a DSL tool definition.
type ToolDef struct {
	Name           string      `yaml:"name"`
	Description    string      `yaml:"description"`
	Params         []ToolParam `yaml:"params"`
	Implementation *ToolImpl   `yaml:"implementation"`
	Include        []string    `yaml:"include"` // For loading from files
}

// ToolParam defines a tool parameter.
type ToolParam struct {
	Name        string   `yaml:"name"`
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Enum        []string `yaml:"enum"`
}

// ToolImpl defines tool implementation.
type ToolImpl struct {
	Type    string            `yaml:"type"` // http, exec, file_read, file_write, builtin
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Headers map[string]string `yaml:"headers"`
	Query   map[string]string `yaml:"query"`
	Body    any               `yaml:"body"`
	Command string            `yaml:"command"`
	Timeout string            `yaml:"timeout"`
}

// Settings are global configuration.
type Settings struct {
	DefaultModel string `yaml:"default_model"`
	// DefaultModels is a document-wide step-type → model fallback table.
	// Each agent inherits any keys it hasn't set in its own Models map.
	DefaultModels      map[string]string `yaml:"default_models,omitempty"`
	DefaultTemperature *float64          `yaml:"default_temperature"`
	Sandbox            string            `yaml:"sandbox"`
	Budget             string            `yaml:"budget"`
	Supervision        *SupervisionDef   `yaml:"supervision"`
	RateLimit          *RateLimitDef     `yaml:"rate_limit"`
	Logging            *LoggingDef       `yaml:"logging"`
	Tracing            *TracingDef       `yaml:"tracing"`
	MCP                *MCPDef           `yaml:"mcp"`
	Skills             *GlobalSkillsDef  `yaml:"skills"`
}

// MCPDef configures MCP servers.
type MCPDef struct {
	Servers []MCPServerDef `yaml:"servers"`
}

// MCPServerDef configures an individual MCP server.
type MCPServerDef struct {
	Name         string            `yaml:"name"`
	Transport    string            `yaml:"transport"`
	Command      string            `yaml:"command"`
	Args         []string          `yaml:"args"`
	Env          map[string]string `yaml:"env"`
	URL          string            `yaml:"url"`
	Headers      map[string]string `yaml:"headers"`
	Timeout      string            `yaml:"timeout"`
	FromRegistry bool              `yaml:"-"` // resolved from registry, not serialized
}

// GlobalSkillsDef configures global skill settings.
type GlobalSkillsDef struct {
	Directories []string `yaml:"directories"`
}

// RateLimitDef is DSL rate limit configuration.
type RateLimitDef struct {
	RequestsPerMinute int `yaml:"requests_per_minute"`
	TokensPerMinute   int `yaml:"tokens_per_minute"`
}

// LoggingDef is DSL logging configuration.
type LoggingDef struct {
	Level string `yaml:"level"` // debug, info, warn, error
	File  string `yaml:"file"`
}

// TracingDef is DSL tracing configuration.
type TracingDef struct {
	Enabled  bool   `yaml:"enabled"`
	Exporter string `yaml:"exporter"` // otlp, jaeger, json
	Endpoint string `yaml:"endpoint"`
}

// ExecutionContext holds state during workflow execution.
type ExecutionContext struct {
	// Inputs are the workflow input values
	Inputs map[string]any

	// Variables holds step outputs and set values
	Variables map[string]any

	// CurrentStep is the index of the executing step
	CurrentStep int

	// LoopState for loop iterations
	LoopState *LoopState

	// StartTime is when execution began
	StartTime time.Time

	// Timeout for the entire workflow
	Timeout time.Duration
}

// LoopState tracks loop iteration state.
type LoopState struct {
	Index int
	Count int
	Item  any
	First bool
	Last  bool
}

// ValidationError provides detailed DSL validation errors.
type ValidationError struct {
	File    string
	Line    int
	Column  int
	Field   string
	Message string
	Hint    string
}

func (e *ValidationError) Error() string {
	msg := e.Message
	if e.Field != "" {
		msg = e.Field + ": " + msg
	}
	if e.Line > 0 {
		msg = msg + " (line " + strconv.Itoa(e.Line) + ")"
	}
	if e.Hint != "" {
		msg = msg + "\n  → " + e.Hint
	}
	return msg
}
