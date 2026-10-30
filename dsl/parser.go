package dsl

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Parser parses .vega.yaml files.
type Parser struct {
	// BaseDir for resolving relative paths
	BaseDir string
}

// NewParser creates a new parser.
func NewParser() *Parser {
	return &Parser{}
}

// ParseFile parses a .vega.yaml file.
func (p *Parser) ParseFile(path string) (*Document, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read file: %w", err)
	}

	return p.Parse(data)
}

// Parse parses YAML content into a Document.
func (p *Parser) Parse(data []byte) (*Document, error) {
	// First pass: parse into raw structure
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}

	// Second pass: parse into typed structure
	doc := &Document{
		Agents:    make(map[string]*Agent),
		Workflows: make(map[string]*Workflow),
		Tools:     make(map[string]*ToolDef),
	}

	// Parse name and description
	if v, ok := raw["name"].(string); ok {
		doc.Name = v
	}
	if v, ok := raw["description"].(string); ok {
		doc.Description = v
	}

	// Parse agents
	if agents, ok := raw["agents"].(map[string]any); ok {
		for name, agentRaw := range agents {
			agent, err := p.parseAgent(name, agentRaw)
			if err != nil {
				return nil, fmt.Errorf("parse agent %s: %w", name, err)
			}
			doc.Agents[name] = agent
		}
	}

	// Parse channels
	if channels, ok := raw["channels"].(map[string]any); ok {
		doc.Channels = make(map[string]*ChannelDef)
		for name, chRaw := range channels {
			ch := &ChannelDef{}
			if m, ok := chRaw.(map[string]any); ok {
				if v, ok := m["description"].(string); ok {
					ch.Description = v
				}
				if v, ok := m["mode"].(string); ok {
					ch.Mode = v
				}
				if team, ok := m["team"].([]any); ok {
					for _, t := range team {
						if s, ok := t.(string); ok {
							ch.Team = append(ch.Team, s)
						}
					}
				}
			}
			doc.Channels[name] = ch
		}
	}

	// Parse top-level tools (custom tool definitions with implementations)
	if toolsRaw, ok := raw["tools"].(map[string]any); ok {
		for name, tRaw := range toolsRaw {
			td, err := p.parseToolDef(name, tRaw)
			if err != nil {
				return nil, fmt.Errorf("parse tool %s: %w", name, err)
			}
			doc.Tools[name] = td
		}
	}

	// Parse workflows
	if workflows, ok := raw["workflows"].(map[string]any); ok {
		for name, wfRaw := range workflows {
			wf, err := p.parseWorkflow(name, wfRaw)
			if err != nil {
				return nil, fmt.Errorf("parse workflow %s: %w", name, err)
			}
			doc.Workflows[name] = wf
		}
	}

	// Parse norms
	if normsRaw, ok := raw["norms"].(map[string]any); ok {
		doc.Norms = make(map[string]*Norm, len(normsRaw))
		for name, nRaw := range normsRaw {
			m, ok := nRaw.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("parse norm %s: expected map", name)
			}
			n := &Norm{}
			if v, ok := m["description"].(string); ok {
				n.Description = v
			}
			if v, ok := m["system"].(string); ok {
				n.System = v
			}
			doc.Norms[name] = n
		}
	}

	// Parse company
	if company, ok := raw["company"].(map[string]any); ok {
		doc.Company = p.parseCompany(company)
	}

	// Parse settings
	if settings, ok := raw["settings"].(map[string]any); ok {
		doc.Settings = p.parseSettings(settings)
	}

	// Validate
	if err := p.validate(doc); err != nil {
		return nil, err
	}

	return doc, nil
}

// parseAgent parses an agent definition.
func (p *Parser) parseAgent(name string, raw any) (*Agent, error) {
	agent := &Agent{}

	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map")
	}

	// Parse fields
	if v, ok := m["name"].(string); ok {
		agent.Name = v
	} else {
		agent.Name = name
	}

	if v, ok := m["display_name"].(string); ok {
		agent.DisplayName = v
	}
	if v, ok := m["title"].(string); ok {
		agent.Title = v
	}
	if v, ok := m["avatar"].(string); ok {
		agent.Avatar = v
	}

	if v, ok := m["extends"].(string); ok {
		agent.Extends = v
	}
	if v, ok := m["norm"].(string); ok {
		agent.Norm = v
	}
	if v, ok := m["model"].(string); ok {
		agent.Model = v
	}
	if v, ok := m["fallback_model"].(string); ok {
		agent.FallbackModel = v
	}
	if v, ok := m["models"].(map[string]any); ok {
		agent.Models = make(map[string]string, len(v))
		for role, raw := range v {
			if s, ok := raw.(string); ok && s != "" {
				agent.Models[role] = s
			}
		}
	}
	if v, ok := m["system"].(string); ok {
		agent.System = v
	}
	if v, ok := m["temperature"].(float64); ok {
		agent.Temperature = &v
	}
	if v, ok := m["max_tokens"].(int); ok {
		agent.MaxTokens = v
	}
	if v, ok := m["effort"].(string); ok {
		agent.Effort = v
	}
	if v, ok := m["budget"].(string); ok {
		agent.Budget = v
	}

	// Parse tools list
	if tools, ok := m["tools"].([]any); ok {
		for _, t := range tools {
			if s, ok := t.(string); ok {
				agent.Tools = append(agent.Tools, s)
			}
		}
	}

	// Parse knowledge list
	if knowledge, ok := m["knowledge"].([]any); ok {
		for _, k := range knowledge {
			if s, ok := k.(string); ok {
				agent.Knowledge = append(agent.Knowledge, s)
			}
		}
	}

	// Parse team list
	if team, ok := m["team"].([]any); ok {
		for _, t := range team {
			if s, ok := t.(string); ok {
				agent.Team = append(agent.Team, s)
			}
		}
	}

	// Parse supervision
	if sup, ok := m["supervision"].(map[string]any); ok {
		agent.Supervision = &SupervisionDef{}
		if v, ok := sup["strategy"].(string); ok {
			agent.Supervision.Strategy = v
		}
		if v, ok := sup["max_restarts"].(int); ok {
			agent.Supervision.MaxRestarts = v
		}
		if v, ok := sup["window"].(string); ok {
			agent.Supervision.Window = v
		}
	}

	// Parse retry
	if retry, ok := m["retry"].(map[string]any); ok {
		agent.Retry = &RetryDef{}
		if v, ok := retry["max_attempts"].(int); ok {
			agent.Retry.MaxAttempts = v
		}
		if v, ok := retry["backoff"].(string); ok {
			agent.Retry.Backoff = v
		}
	}

	// Parse rate_limit
	if rl, ok := m["rate_limit"].(map[string]any); ok {
		agent.RateLimit = &RateLimitDef{}
		if v, ok := rl["requests_per_minute"].(int); ok {
			agent.RateLimit.RequestsPerMinute = v
		}
		if v, ok := rl["tokens_per_minute"].(int); ok {
			agent.RateLimit.TokensPerMinute = v
		}
	}

	// Parse circuit_breaker
	if cb, ok := m["circuit_breaker"].(map[string]any); ok {
		agent.CircuitBreaker = &CircuitBreakerDef{}
		if v, ok := cb["threshold"].(int); ok {
			agent.CircuitBreaker.Threshold = v
		}
		if v, ok := cb["reset_after"].(string); ok {
			agent.CircuitBreaker.ResetAfter = v
		}
		if v, ok := cb["half_open_max"].(int); ok {
			agent.CircuitBreaker.HalfOpenMax = v
		}
	}

	// Parse skills
	if skills, ok := m["skills"].(map[string]any); ok {
		agent.Skills = &SkillsDef{}
		if dirs, ok := skills["directories"].([]any); ok {
			for _, d := range dirs {
				if s, ok := d.(string); ok {
					agent.Skills.Directories = append(agent.Skills.Directories, s)
				}
			}
		}
		if inc, ok := skills["include"].([]any); ok {
			for _, i := range inc {
				if s, ok := i.(string); ok {
					agent.Skills.Include = append(agent.Skills.Include, s)
				}
			}
		}
		if exc, ok := skills["exclude"].([]any); ok {
			for _, e := range exc {
				if s, ok := e.(string); ok {
					agent.Skills.Exclude = append(agent.Skills.Exclude, s)
				}
			}
		}
		if v, ok := skills["max_active"].(int); ok {
			agent.Skills.MaxActive = v
		}
	}

	// Parse delegation
	if del, ok := m["delegation"].(map[string]any); ok {
		agent.Delegation = &DelegationDef{}
		if v, ok := del["context_window"].(int); ok {
			agent.Delegation.ContextWindow = v
		}
		if v, ok := del["blackboard"].(bool); ok {
			agent.Delegation.Blackboard = v
		}
		if roles, ok := del["include_roles"].([]any); ok {
			for _, r := range roles {
				if s, ok := r.(string); ok {
					agent.Delegation.IncludeRoles = append(agent.Delegation.IncludeRoles, s)
				}
			}
		}
	}

	// Parse reactive triggers (§4.2)
	if trigs, ok := m["triggers"].([]any); ok {
		for _, tr := range trigs {
			tm, ok := tr.(map[string]any)
			if !ok {
				continue
			}
			td := TriggerDef{}
			if v, ok := tm["on"].(string); ok {
				td.On = v
			}
			if v, ok := tm["where"].(string); ok {
				td.Where = v
			}
			if v, ok := tm["gate"].(string); ok {
				td.Gate = v
			}
			if v, ok := tm["prompt"].(string); ok {
				td.Prompt = v
			}
			agent.Triggers = append(agent.Triggers, td)
		}
	}

	return agent, nil
}

// parseWorkflow parses a workflow definition.
func (p *Parser) parseWorkflow(name string, raw any) (*Workflow, error) {
	wf := &Workflow{
		Inputs: make(map[string]*Input),
	}

	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map")
	}

	// Parse description
	if v, ok := m["description"].(string); ok {
		wf.Description = v
	}

	// Parse inputs
	if inputs, ok := m["inputs"].(map[string]any); ok {
		for inputName, inputRaw := range inputs {
			input, err := p.parseInput(inputName, inputRaw)
			if err != nil {
				return nil, fmt.Errorf("parse input %s: %w", inputName, err)
			}
			wf.Inputs[inputName] = input
		}
	}

	// Parse steps
	if steps, ok := m["steps"].([]any); ok {
		for i, stepRaw := range steps {
			step, err := p.parseStep(stepRaw)
			if err != nil {
				return nil, fmt.Errorf("parse step %d: %w", i, err)
			}
			wf.Steps = append(wf.Steps, *step)
		}
	}

	// Parse output
	wf.Output = m["output"]

	return wf, nil
}

// parseInput parses a workflow input definition.
func (p *Parser) parseInput(name string, raw any) (*Input, error) {
	input := &Input{
		Required: true, // Default to required
	}

	switch v := raw.(type) {
	case string:
		// Short form: just the type
		input.Type = v
	case map[string]any:
		if t, ok := v["type"].(string); ok {
			input.Type = t
		} else {
			input.Type = "string"
		}
		if d, ok := v["description"].(string); ok {
			input.Description = d
		}
		if r, ok := v["required"].(bool); ok {
			input.Required = r
		}
		if def := v["default"]; def != nil {
			input.Default = def
			input.Required = false
		}
		if enum, ok := v["enum"].([]any); ok {
			for _, e := range enum {
				if s, ok := e.(string); ok {
					input.Enum = append(input.Enum, s)
				}
			}
		}
	default:
		input.Type = "string"
	}

	return input, nil
}

// parseStep parses a workflow step.
func (p *Parser) parseStep(raw any) (*Step, error) {
	step := &Step{
		Raw: make(map[string]any),
	}

	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map")
	}

	// Store raw for reference
	step.Raw = m

	// Check for control flow first
	if cond, ok := m["if"].(string); ok {
		step.Condition = cond
		if then, ok := m["then"].([]any); ok {
			for _, s := range then {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Then = append(step.Then, *parsed)
			}
		}
		if els, ok := m["else"].([]any); ok {
			for _, s := range els {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Else = append(step.Else, *parsed)
			}
		}
		return step, nil
	}

	// Check for parallel
	if parallel, ok := m["parallel"].([]any); ok {
		for _, s := range parallel {
			parsed, err := p.parseStep(s)
			if err != nil {
				return nil, err
			}
			step.Parallel = append(step.Parallel, *parsed)
		}
		return step, nil
	}

	// Check for repeat
	if rep, ok := m["repeat"].(map[string]any); ok {
		step.Repeat = &Repeat{}
		if steps, ok := rep["steps"].([]any); ok {
			for _, s := range steps {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Repeat.Steps = append(step.Repeat.Steps, *parsed)
			}
		}
		if until, ok := rep["until"].(string); ok {
			step.Repeat.Until = until
		}
		if max, ok := rep["max"].(int); ok {
			step.Repeat.Max = max
		}
		return step, nil
	}

	// Check for for-each loop
	if forExpr, ok := m["for"].(string); ok {
		step.ForEach = forExpr
		if steps, ok := m["steps"].([]any); ok {
			for _, s := range steps {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Steps = append(step.Steps, *parsed)
			}
		}
		if save, ok := m["save"].(string); ok {
			step.Save = save
		}
		return step, nil
	}

	// Check for workflow call
	if wf, ok := m["workflow"].(string); ok {
		step.Workflow = wf
		if with, ok := m["with"].(map[string]any); ok {
			step.With = with
		}
		if save, ok := m["save"].(string); ok {
			step.Save = save
		}
		return step, nil
	}

	// Check for approval gate
	if a, ok := m["approval"].(map[string]any); ok {
		step.Approval = &ApprovalDef{}
		step.Approval.Title, _ = a["title"].(string)
		step.Approval.Assignee, _ = a["assignee"].(string)
		step.Approval.Details, _ = a["details"].(string)
		step.Approval.MaxRounds, _ = a["max_rounds"].(int)
		if revise, ok := a["revise"].([]any); ok {
			for _, s := range revise {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Approval.Revise = append(step.Approval.Revise, *parsed)
			}
		}
		if save, ok := m["save"].(string); ok {
			step.Save = save
		}
		if timeout, ok := m["timeout"].(string); ok {
			step.Timeout = timeout
		}
		return step, nil
	}

	// Check for set
	if set, ok := m["set"].(map[string]any); ok {
		step.Set = set
		return step, nil
	}

	// Check for return
	if ret, ok := m["return"].(string); ok {
		step.Return = ret
		return step, nil
	}

	// Check for try/catch
	if trySteps, ok := m["try"].([]any); ok {
		for _, s := range trySteps {
			parsed, err := p.parseStep(s)
			if err != nil {
				return nil, err
			}
			step.Try = append(step.Try, *parsed)
		}
		if catchSteps, ok := m["catch"].([]any); ok {
			for _, s := range catchSteps {
				parsed, err := p.parseStep(s)
				if err != nil {
					return nil, err
				}
				step.Catch = append(step.Catch, *parsed)
			}
		}
		return step, nil
	}

	// Parse as agent step - find the agent key
	for key, val := range m {
		// Skip known keys
		if isKnownKey(key) {
			continue
		}

		// This key is the agent step definition
		// Format: "Agent action:" or just "Agent:"
		agent, action := parseAgentKey(key)
		step.Agent = agent
		step.Action = action

		// Value can be string (send message) or map (step config)
		switch v := val.(type) {
		case string:
			step.Send = v
		case map[string]any:
			if send, ok := v["send"].(string); ok {
				step.Send = send
			}
			if save, ok := v["save"].(string); ok {
				step.Save = save
			}
			if timeout, ok := v["timeout"].(string); ok {
				step.Timeout = timeout
			}
			if budget, ok := v["budget"].(string); ok {
				step.Budget = budget
			}
			if retry, ok := v["retry"].(int); ok {
				step.Retry = retry
			}
			if cond, ok := v["if"].(string); ok {
				step.If = cond
			}
			if cont, ok := v["continue_on_error"].(bool); ok {
				step.ContinueOnError = cont
			}
			if format, ok := v["format"].(string); ok {
				step.Format = format
			}
		}
		break
	}

	return step, nil
}

// parseCompany parses the company identity block.
func (p *Parser) parseCompany(m map[string]any) *Company {
	c := &Company{}

	if v, ok := m["id"].(string); ok {
		c.ID = v
	}
	if v, ok := m["name"].(string); ok {
		c.Name = v
	}
	if v, ok := m["description"].(string); ok {
		c.Description = v
	}
	if v, ok := m["location"].(string); ok {
		c.Location = v
	}
	if v, ok := m["logo_url"].(string); ok {
		c.LogoURL = v
	}
	if v, ok := m["accent_color"].(string); ok {
		c.AccentColor = v
	}

	if siblings, ok := m["siblings"].([]any); ok {
		for _, sibRaw := range siblings {
			if sib, ok := sibRaw.(map[string]any); ok {
				s := CompanySibling{}
				if v, ok := sib["name"].(string); ok {
					s.Name = v
				}
				if v, ok := sib["url"].(string); ok {
					s.URL = v
				}
				if v, ok := sib["icon"].(string); ok {
					s.Icon = v
				}
				c.Siblings = append(c.Siblings, s)
			}
		}
	}

	return c
}

// parseSettings parses global settings.
func (p *Parser) parseSettings(m map[string]any) *Settings {
	s := &Settings{}

	if v, ok := m["default_model"].(string); ok {
		s.DefaultModel = v
	}
	if v, ok := m["default_models"].(map[string]any); ok {
		s.DefaultModels = make(map[string]string, len(v))
		for role, raw := range v {
			if str, ok := raw.(string); ok && str != "" {
				s.DefaultModels[role] = str
			}
		}
	}
	if v, ok := m["default_temperature"].(float64); ok {
		s.DefaultTemperature = &v
	}
	if v, ok := m["sandbox"].(string); ok {
		s.Sandbox = v
	}
	if v, ok := m["budget"].(string); ok {
		s.Budget = v
	}

	// Parse supervision
	if sup, ok := m["supervision"].(map[string]any); ok {
		s.Supervision = &SupervisionDef{}
		if v, ok := sup["strategy"].(string); ok {
			s.Supervision.Strategy = v
		}
		if v, ok := sup["max_restarts"].(int); ok {
			s.Supervision.MaxRestarts = v
		}
		if v, ok := sup["window"].(string); ok {
			s.Supervision.Window = v
		}
	}

	// Parse rate limit
	if rl, ok := m["rate_limit"].(map[string]any); ok {
		s.RateLimit = &RateLimitDef{}
		if v, ok := rl["requests_per_minute"].(int); ok {
			s.RateLimit.RequestsPerMinute = v
		}
		if v, ok := rl["tokens_per_minute"].(int); ok {
			s.RateLimit.TokensPerMinute = v
		}
	}

	// Parse logging
	if log, ok := m["logging"].(map[string]any); ok {
		s.Logging = &LoggingDef{}
		if v, ok := log["level"].(string); ok {
			s.Logging.Level = v
		}
		if v, ok := log["file"].(string); ok {
			s.Logging.File = v
		}
	}

	// Parse tracing
	if trace, ok := m["tracing"].(map[string]any); ok {
		s.Tracing = &TracingDef{}
		if v, ok := trace["enabled"].(bool); ok {
			s.Tracing.Enabled = v
		}
		if v, ok := trace["exporter"].(string); ok {
			s.Tracing.Exporter = v
		}
		if v, ok := trace["endpoint"].(string); ok {
			s.Tracing.Endpoint = v
		}
	}

	// Parse MCP
	if mcpRaw, ok := m["mcp"].(map[string]any); ok {
		s.MCP = &MCPDef{}
		if servers, ok := mcpRaw["servers"].([]any); ok {
			for _, serverRaw := range servers {
				switch v := serverRaw.(type) {
				case string:
					// Shorthand: just the server name (resolve from registry)
					s.MCP.Servers = append(s.MCP.Servers, MCPServerDef{
						Name:         v,
						FromRegistry: true,
					})
				case map[string]any:
					server := MCPServerDef{}
					if name, ok := v["name"].(string); ok {
						server.Name = name
					}
					if transport, ok := v["transport"].(string); ok {
						server.Transport = transport
					}
					if cmd, ok := v["command"].(string); ok {
						server.Command = cmd
					}
					if args, ok := v["args"].([]any); ok {
						for _, a := range args {
							if str, ok := a.(string); ok {
								server.Args = append(server.Args, str)
							}
						}
					}
					if env, ok := v["env"].(map[string]any); ok {
						server.Env = make(map[string]string)
						for k, val := range env {
							if str, ok := val.(string); ok {
								server.Env[k] = str
							}
						}
					}
					if url, ok := v["url"].(string); ok {
						server.URL = url
					}
					if headers, ok := v["headers"].(map[string]any); ok {
						server.Headers = make(map[string]string)
						for k, val := range headers {
							if str, ok := val.(string); ok {
								server.Headers[k] = str
							}
						}
					}
					if timeout, ok := v["timeout"].(string); ok {
						server.Timeout = timeout
					}
					// If has name but no command/url, it's a registry reference with overrides
					if server.Name != "" && server.Command == "" && server.URL == "" {
						server.FromRegistry = true
					}
					s.MCP.Servers = append(s.MCP.Servers, server)
				}
			}
		}
	}

	// Parse global skills
	if skillsRaw, ok := m["skills"].(map[string]any); ok {
		s.Skills = &GlobalSkillsDef{}
		if dirs, ok := skillsRaw["directories"].([]any); ok {
			for _, d := range dirs {
				if str, ok := d.(string); ok {
					s.Skills.Directories = append(s.Skills.Directories, str)
				}
			}
		}
	}

	return s
}

// validate validates the parsed document.
func (p *Parser) validate(doc *Document) error {
	// Check for at least one agent
	if len(doc.Agents) == 0 {
		return &ValidationError{
			Field:   "agents",
			Message: "at least one agent must be defined",
		}
	}

	// Validate agents
	for name, agent := range doc.Agents {
		if agent.Model == "" && doc.Settings != nil && doc.Settings.DefaultModel != "" {
			agent.Model = doc.Settings.DefaultModel
		}
		// Fill any per-step models the agent didn't set from document-wide
		// defaults. Agent-level keys always win.
		if doc.Settings != nil && len(doc.Settings.DefaultModels) > 0 {
			if agent.Models == nil {
				agent.Models = make(map[string]string, len(doc.Settings.DefaultModels))
			}
			for role, model := range doc.Settings.DefaultModels {
				if _, set := agent.Models[role]; !set {
					agent.Models[role] = model
				}
			}
		}
		if agent.Model == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("agents.%s.model", name),
				Message: "model is required",
				Hint:    "Add 'model: claude-sonnet-4-6' or set default_model in settings",
			}
		}
		if agent.System == "" {
			return &ValidationError{
				Field:   fmt.Sprintf("agents.%s.system", name),
				Message: "system prompt is required",
			}
		}

		// Check extends reference
		if agent.Extends != "" {
			if _, ok := doc.Agents[agent.Extends]; !ok {
				return &ValidationError{
					Field:   fmt.Sprintf("agents.%s.extends", name),
					Message: fmt.Sprintf("agent '%s' not found", agent.Extends),
					Hint:    fmt.Sprintf("Did you mean one of: %s?", strings.Join(agentNames(doc), ", ")),
				}
			}
		}

		// Check norm reference
		if agent.Norm != "" {
			if _, ok := doc.Norms[agent.Norm]; !ok {
				return &ValidationError{
					Field:   fmt.Sprintf("agents.%s.norm", name),
					Message: fmt.Sprintf("norm '%s' not found", agent.Norm),
					Hint:    "Define it under a top-level `norms:` block",
				}
			}
		}

		// Check team references
		for _, member := range agent.Team {
			if member == name {
				return &ValidationError{
					Field:   fmt.Sprintf("agents.%s.team", name),
					Message: "agent cannot be on its own team",
				}
			}
			if _, ok := doc.Agents[member]; !ok {
				return &ValidationError{
					Field:   fmt.Sprintf("agents.%s.team", name),
					Message: fmt.Sprintf("team member '%s' not found", member),
					Hint:    fmt.Sprintf("Did you mean one of: %s?", strings.Join(agentNames(doc), ", ")),
				}
			}
		}
	}

	// Validate workflows
	for name, wf := range doc.Workflows {
		for i, step := range wf.Steps {
			if err := p.validateStep(doc, name, i, &step); err != nil {
				return err
			}
		}
	}

	return nil
}

// validateStep validates a workflow step.
func (p *Parser) validateStep(doc *Document, wfName string, stepIndex int, step *Step) error {
	// Validate agent reference
	if step.Agent != "" {
		if _, ok := doc.Agents[step.Agent]; !ok {
			return &ValidationError{
				Field:   fmt.Sprintf("workflows.%s.steps[%d]", wfName, stepIndex),
				Message: fmt.Sprintf("unknown agent '%s'", step.Agent),
				Hint:    fmt.Sprintf("Did you mean '%s'?", findSimilar(step.Agent, agentNames(doc))),
			}
		}
	}

	// Validate sub-workflow reference
	if step.Workflow != "" {
		if _, ok := doc.Workflows[step.Workflow]; !ok {
			return &ValidationError{
				Field:   fmt.Sprintf("workflows.%s.steps[%d].workflow", wfName, stepIndex),
				Message: fmt.Sprintf("unknown workflow '%s'", step.Workflow),
			}
		}
	}

	if a := step.Approval; a != nil {
		field := fmt.Sprintf("workflows.%s.steps[%d].approval", wfName, stepIndex)
		if a.Title == "" {
			return &ValidationError{Field: field, Message: "title is required"}
		}
		if a.Assignee == "" {
			return &ValidationError{Field: field, Message: "assignee is required", Hint: "Name the person who reviews this gate"}
		}
		if _, ok := doc.Agents[a.Assignee]; ok {
			return &ValidationError{
				Field:   field,
				Message: fmt.Sprintf("assignee '%s' is an agent", a.Assignee),
				Hint:    "Approval gates are for humans; an agent could approve its own team's work",
			}
		}
		for i, s := range a.Revise {
			if err := p.validateStep(doc, wfName, i, &s); err != nil {
				return err
			}
		}
	}

	// Recursively validate nested steps
	for i, s := range step.Then {
		if err := p.validateStep(doc, wfName, i, &s); err != nil {
			return err
		}
	}
	for i, s := range step.Else {
		if err := p.validateStep(doc, wfName, i, &s); err != nil {
			return err
		}
	}
	for i, s := range step.Parallel {
		if err := p.validateStep(doc, wfName, i, &s); err != nil {
			return err
		}
	}
	if step.Repeat != nil {
		for i, s := range step.Repeat.Steps {
			if err := p.validateStep(doc, wfName, i, &s); err != nil {
				return err
			}
		}
	}

	return nil
}

// Helper functions

func isKnownKey(key string) bool {
	known := map[string]bool{
		"if": true, "then": true, "else": true,
		"parallel": true, "repeat": true, "for": true, "steps": true,
		"workflow": true, "with": true,
		"set": true, "return": true, "approval": true,
		"try": true, "catch": true,
		"save": true, "timeout": true, "budget": true,
		"retry": true, "continue_on_error": true, "format": true,
	}
	return known[key]
}

// parseAgentKey extracts agent name and optional action from step key.
// Examples: "Coder writes code:" -> ("Coder", "writes code")
//
//	"Coder:" -> ("Coder", "")
//	"Coder" -> ("Coder", "")
func parseAgentKey(key string) (agent, action string) {
	key = strings.TrimSuffix(key, ":")

	// Try to split on first space
	parts := strings.SplitN(key, " ", 2)
	agent = parts[0]
	if len(parts) > 1 {
		action = parts[1]
	}

	return agent, action
}

func agentNames(doc *Document) []string {
	names := make([]string, 0, len(doc.Agents))
	for name := range doc.Agents {
		names = append(names, name)
	}
	return names
}

// findSimilar finds the most similar string using simple edit distance.
func findSimilar(target string, candidates []string) string {
	target = strings.ToLower(target)
	best := ""
	bestScore := -1

	for _, c := range candidates {
		score := similarity(target, strings.ToLower(c))
		if score > bestScore {
			bestScore = score
			best = c
		}
	}

	return best
}

// similarity returns a simple similarity score.
func similarity(a, b string) int {
	if a == b {
		return 100
	}

	// Check prefix
	score := 0
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] == b[i] {
			score += 2
		} else {
			break
		}
	}

	// Check contains
	if strings.Contains(b, a) || strings.Contains(a, b) {
		score += 10
	}

	return score
}

// parseToolDef parses a top-level tool definition with implementation.
func (p *Parser) parseToolDef(name string, raw any) (*ToolDef, error) {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected map")
	}

	td := &ToolDef{Name: name}

	if v, ok := m["name"].(string); ok {
		td.Name = v
	}
	if v, ok := m["description"].(string); ok {
		td.Description = v
	}

	// Parse params
	if params, ok := m["params"].([]any); ok {
		for _, pRaw := range params {
			pm, ok := pRaw.(map[string]any)
			if !ok {
				continue
			}
			param := ToolParam{}
			if v, ok := pm["name"].(string); ok {
				param.Name = v
			}
			if v, ok := pm["type"].(string); ok {
				param.Type = v
			}
			if v, ok := pm["description"].(string); ok {
				param.Description = v
			}
			if v, ok := pm["required"].(bool); ok {
				param.Required = v
			}
			if v, ok := pm["default"]; ok {
				param.Default = v
			}
			if enums, ok := pm["enum"].([]any); ok {
				for _, e := range enums {
					if s, ok := e.(string); ok {
						param.Enum = append(param.Enum, s)
					}
				}
			}
			td.Params = append(td.Params, param)
		}
	}

	// Parse implementation
	if implRaw, ok := m["implementation"].(map[string]any); ok {
		impl := &ToolImpl{}
		if v, ok := implRaw["type"].(string); ok {
			impl.Type = v
		}
		if v, ok := implRaw["method"].(string); ok {
			impl.Method = v
		}
		if v, ok := implRaw["url"].(string); ok {
			impl.URL = v
		}
		if v, ok := implRaw["command"].(string); ok {
			impl.Command = v
		}
		if v, ok := implRaw["timeout"].(string); ok {
			impl.Timeout = v
		}
		if headers, ok := implRaw["headers"].(map[string]any); ok {
			impl.Headers = make(map[string]string)
			for k, v := range headers {
				if s, ok := v.(string); ok {
					impl.Headers[k] = s
				}
			}
		}
		if query, ok := implRaw["query"].(map[string]any); ok {
			impl.Query = make(map[string]string)
			for k, v := range query {
				if s, ok := v.(string); ok {
					impl.Query[k] = s
				}
			}
		}
		if body, ok := implRaw["body"]; ok {
			impl.Body = body
		}
		td.Implementation = impl
	}

	return td, nil
}

// Expression parsing

var exprPattern = regexp.MustCompile(`\{\{([^}]+)\}\}`)

// ExtractExpressions finds all {{...}} expressions in a string.
func ExtractExpressions(s string) []string {
	matches := exprPattern.FindAllStringSubmatch(s, -1)
	exprs := make([]string, 0, len(matches))
	for _, m := range matches {
		if len(m) > 1 {
			exprs = append(exprs, strings.TrimSpace(m[1]))
		}
	}
	return exprs
}

// ContainsExpression checks if a string contains expressions.
func ContainsExpression(s string) bool {
	return exprPattern.MatchString(s)
}
