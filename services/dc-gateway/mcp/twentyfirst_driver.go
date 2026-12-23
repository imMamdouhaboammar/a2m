package mcp

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

type twentyFirstRequest struct {
	Action    string                 `json:"action"`
	Query     string                 `json:"query"`
	ID        string                 `json:"id"`
	Type      string                 `json:"type"`
	Limit     int                    `json:"limit"`
	Tag       string                 `json:"tag"`
	Color     string                 `json:"color"`
	Sort      string                 `json:"sort"`
	Free      *bool                  `json:"free"`
	Runtime   string                 `json:"runtime"`
	Kind      string                 `json:"kind"`
	Aspect    string                 `json:"aspect"`
	Images    *bool                  `json:"images"`
	SimilarTo string                 `json:"similar_to"`
	Context   string                 `json:"context"`
	Prompt    string                 `json:"prompt"`
	Variants  int                    `json:"variants"`
	ProjectID string                 `json:"project_id"`
	Change    string                 `json:"change"`
	Take      int                    `json:"take"`
	Select    bool                   `json:"select"`
	Target    string                 `json:"target"`
	PrintOnly bool                   `json:"print_only"`
	Paths     []string               `json:"paths"`
	Fix       bool                   `json:"fix"`
	Strict    bool                   `json:"strict"`
	Mode      string                 `json:"mode"`
	Tool      string                 `json:"tool"`
	Arguments map[string]interface{} `json:"arguments"`
	Args      []string               `json:"args"`
	CWD       string                 `json:"cwd"`
	TimeoutMS int                    `json:"timeout_ms"`
}

// registerTwentyFirstDriver exposes a single ChatGPT-friendly driver tool (`ui_21st`)
// unifying approved 21st MCP tools, the local 21st CLI, and 21st-* Agent Skills.
func (r *Registry) registerTwentyFirstDriver() {
	if r.handlers == nil {
		return
	}
	r.register(ToolDefinition{
		Name: "ui_21st",
		Description: "Unified 21st.dev UI driver for ChatGPT and AI clients. Combines 21st MCP (ext_user_21st__*), 21st CLI (cli_21st_run), and 21st-* Agent Skills into one ergonomic tool. Use action='search' to find components/themes/templates, 'get_component' or 'get_theme' to fetch code/CSS, 'search_logo' for SVG logos, 'get_inspiration' for project-aware references, 'generate'/'generation'/'iterate'/'take' for 21st AI UI sketching, 'add' to install into a project, 'review' to lint UI, 'init_design_context' to manage .21st context, 'status' to inspect CLI auth/MCP/skills, 'mcp_call' for any ext_user_21st__* tool, or 'cli' for raw 21st CLI args.",
		InputSchema: map[string]interface{}{
			"type": "object",
			"properties": map[string]interface{}{
				"action": map[string]interface{}{
					"type": "string",
					"enum": []string{
						"status", "search", "get_component", "get_theme", "search_logo",
						"get_inspiration", "generate", "generation", "iterate", "take",
						"add", "review", "init_design_context", "mcp_call", "cli",
					},
					"description": "Operation to perform.",
				},
				"query":      map[string]interface{}{"type": "string", "description": "Search query for search, search_logo, or get_inspiration."},
				"id":         map[string]interface{}{"type": "string", "description": "Component or theme ID for get_component or get_theme."},
				"type":       map[string]interface{}{"type": "string", "description": "Search type filter (e.g. component, theme, template, c)."},
				"limit":      map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 50, "description": "Maximum results to return."},
				"tag":        map[string]interface{}{"type": "string", "description": "Optional tag slug filter."},
				"color":      map[string]interface{}{"type": "string", "description": "Optional color bucket filter."},
				"sort":       map[string]interface{}{"type": "string", "description": "Optional sort order (e.g. popular)."},
				"free":       map[string]interface{}{"type": "boolean", "description": "Filter free vs paid items."},
				"runtime":    map[string]interface{}{"type": "string", "description": "Runtime filter (ui or remotion)."},
				"kind":       map[string]interface{}{"type": "string", "description": "Optional kind filter."},
				"aspect":     map[string]interface{}{"type": "string", "description": "Aspect ratio filter (16:9, 9:16, 1:1)."},
				"images":     map[string]interface{}{"type": "boolean", "description": "Include inline preview images when supported."},
				"similar_to": map[string]interface{}{"type": "string", "description": "Result ID to find similar items."},
				"context":    map[string]interface{}{"type": "string", "description": "Project or design context for get_inspiration."},
				"prompt":     map[string]interface{}{"type": "string", "description": "UI generation prompt for action='generate'."},
				"variants":   map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 6, "description": "Number of variants for action='generate'."},
				"project_id": map[string]interface{}{"type": "string", "description": "21st AI generation projectId for generation, iterate, or take."},
				"change":     map[string]interface{}{"type": "string", "description": "Requested edit for action='iterate'."},
				"take":       map[string]interface{}{"type": "integer", "minimum": 1, "description": "Take number for iterate or take."},
				"select":     map[string]interface{}{"type": "boolean", "description": "Record project selection on action='take'."},
				"target":     map[string]interface{}{"type": "string", "description": "Component/registry target (<user>/<slug>, video/<user>/<slug>, or @<registry>) for action='add'."},
				"print_only": map[string]interface{}{"type": "boolean", "description": "Print instead of writing files for action='add'."},
				"paths":      map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "File or directory paths for action='review'."},
				"fix":        map[string]interface{}{"type": "boolean", "description": "Auto-fix issues on action='review'."},
				"strict":     map[string]interface{}{"type": "boolean", "description": "Strict mode on action='review'."},
				"mode":       map[string]interface{}{"type": "string", "enum": []string{"create", "check", "refresh"}, "description": "Mode for action='init_design_context'."},
				"tool":       map[string]interface{}{"type": "string", "description": "Upstream 21st MCP tool name (with or without ext_user_21st__ prefix) for action='mcp_call'."},
				"arguments":  map[string]interface{}{"type": "object", "description": "JSON arguments for action='mcp_call'."},
				"args":       map[string]interface{}{"type": "array", "items": map[string]string{"type": "string"}, "description": "Literal CLI arguments for action='cli'."},
				"cwd":        map[string]interface{}{"type": "string", "description": "Workspace directory for CLI actions."},
				"timeout_ms": map[string]interface{}{"type": "integer", "minimum": 1, "maximum": 300000, "description": "CLI timeout in milliseconds."},
			},
			"required":             []string{"action"},
			"additionalProperties": false,
		},
	}, func(raw json.RawMessage) (ToolCallResult, error) {
		return r.handleTwentyFirstDriver(raw), nil
	})
}

func (r *Registry) handleTwentyFirstDriver(raw json.RawMessage) ToolCallResult {
	var req twentyFirstRequest
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &req); err != nil {
			return ErrorResult("invalid ui_21st arguments: " + err.Error())
		}
	}
	switch req.Action {
	case "status":
		return r.twentyFirstStatus(req)
	case "search":
		return r.twentyFirstSearch(req)
	case "get_component":
		return r.twentyFirstGetComponent(req)
	case "get_theme":
		return r.twentyFirstGetTheme(req)
	case "search_logo":
		return r.twentyFirstSearchLogo(req)
	case "get_inspiration":
		return r.twentyFirstGetInspiration(req)
	case "generate":
		return r.twentyFirstGenerate(req)
	case "generation":
		return r.twentyFirstGeneration(req)
	case "iterate":
		return r.twentyFirstIterate(req)
	case "take":
		return r.twentyFirstTake(req)
	case "add":
		return r.twentyFirstAdd(req)
	case "review":
		return r.twentyFirstReview(req)
	case "init_design_context":
		return r.twentyFirstInitDesignContext(req)
	case "mcp_call":
		return r.twentyFirstMCPCall(req)
	case "cli":
		return r.callTwentyFirstCLI(req.Args, req.CWD, req.TimeoutMS)
	default:
		return ErrorResult("unsupported ui_21st action: " + req.Action)
	}
}

func (r *Registry) twentyFirstMCPTools() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var names []string
	for name := range r.handlers {
		if strings.HasPrefix(name, "ext_user_21st__") {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

func (r *Registry) callTwentyFirstMCP(suffix string, payload map[string]interface{}) (ToolCallResult, bool) {
	name := suffix
	if !strings.HasPrefix(name, "ext_user_21st__") {
		name = "ext_user_21st__" + suffix
	}
	r.mu.RLock()
	handler := r.handlers[name]
	r.mu.RUnlock()
	if handler == nil {
		return ToolCallResult{}, false
	}
	if payload == nil {
		payload = map[string]interface{}{}
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return ErrorResult("failed to encode 21st MCP arguments"), true
	}
	res, err := handler(encoded)
	if err != nil {
		return ErrorResult(err.Error()), true
	}
	return res, true
}

func (r *Registry) callTwentyFirstCLI(args []string, cwd string, timeoutMS int) ToolCallResult {
	executable := resolveActiveCLI("21st")
	if executable == "" {
		return ErrorResult("21st CLI is not installed on this machine")
	}
	payload, err := json.Marshal(map[string]interface{}{
		"args":       args,
		"cwd":        cwd,
		"timeout_ms": timeoutMS,
	})
	if err != nil {
		return ErrorResult("failed to encode 21st CLI request")
	}
	return r.runCuratedCLI(executable, payload)
}

func (r *Registry) twentyFirstStatus(req twentyFirstRequest) ToolCallResult {
	executable := resolveActiveCLI("21st")
	mcpTools := r.twentyFirstMCPTools()
	var skills []discoveredSkill
	for _, s := range discoverSkills(r.capabilityWorkspace()) {
		if strings.Contains(strings.ToLower(s.Name), "21st") || strings.Contains(strings.ToLower(s.ID), "21st") {
			skills = append(skills, s)
		}
	}
	status := map[string]interface{}{
		"cli_installed":  executable != "",
		"cli_executable": executable,
		"mcp_available":  len(mcpTools) > 0,
		"mcp_tool_count": len(mcpTools),
		"mcp_tools":      mcpTools,
		"skills":         skills,
	}
	if executable != "" {
		whoami := r.callTwentyFirstCLI([]string{"whoami"}, req.CWD, 10000)
		if len(whoami.Content) > 0 {
			status["cli_whoami"] = strings.TrimSpace(whoami.Content[0].Text)
		}
		usage := r.callTwentyFirstCLI([]string{"usage", "--json"}, req.CWD, 10000)
		if !usage.IsError && len(usage.Content) > 0 {
			var decoded interface{}
			if json.Unmarshal([]byte(usage.Content[0].Text), &decoded) == nil {
				status["cli_usage"] = decoded
			} else {
				status["cli_usage"] = strings.TrimSpace(usage.Content[0].Text)
			}
		}
	}
	encoded, _ := json.MarshalIndent(status, "", "  ")
	return TextResult(string(encoded))
}

func (r *Registry) twentyFirstSearch(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Query) == "" {
		return ErrorResult("query is required for action='search'")
	}
	payload := map[string]interface{}{"query": req.Query}
	if req.Type != "" {
		payload["type"] = req.Type
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if req.Tag != "" {
		payload["tag"] = req.Tag
	}
	if req.Color != "" {
		payload["color"] = req.Color
	}
	if req.Sort != "" {
		payload["sort"] = req.Sort
	}
	if req.Free != nil {
		payload["free"] = *req.Free
	}
	if req.Runtime != "" {
		payload["runtime"] = req.Runtime
	}
	if req.Kind != "" {
		payload["kind"] = req.Kind
	}
	if req.Aspect != "" {
		payload["aspect"] = req.Aspect
	}
	if req.Images != nil {
		payload["images"] = *req.Images
	}
	if req.SimilarTo != "" {
		payload["similar_to"] = req.SimilarTo
	}
	if res, ok := r.callTwentyFirstMCP("search", payload); ok {
		return res
	}
	args := []string{"search", req.Query, "--json"}
	if req.Type != "" {
		args = append(args, "--type", req.Type)
	}
	if req.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(req.Limit))
	}
	if req.Tag != "" {
		args = append(args, "--tag", req.Tag)
	}
	if req.Color != "" {
		args = append(args, "--color", req.Color)
	}
	if req.Sort != "" {
		args = append(args, "--sort", req.Sort)
	}
	if req.Runtime != "" {
		args = append(args, "--runtime", req.Runtime)
	}
	if req.Kind != "" {
		args = append(args, "--kind", req.Kind)
	}
	if req.Aspect != "" {
		args = append(args, "--aspect", req.Aspect)
	}
	if req.Free != nil {
		if *req.Free {
			args = append(args, "--free")
		} else {
			args = append(args, "--paid")
		}
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstGetComponent(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.ID) == "" {
		return ErrorResult("id is required for action='get_component'")
	}
	if res, ok := r.callTwentyFirstMCP("get_component", map[string]interface{}{"id": req.ID}); ok {
		return res
	}
	return r.callTwentyFirstCLI([]string{"get", req.ID, "--json"}, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstGetTheme(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.ID) == "" {
		return ErrorResult("id is required for action='get_theme'")
	}
	if res, ok := r.callTwentyFirstMCP("get_theme", map[string]interface{}{"id": req.ID}); ok {
		return res
	}
	return r.callTwentyFirstCLI([]string{"theme", req.ID, "--json"}, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstSearchLogo(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Query) == "" {
		return ErrorResult("query is required for action='search_logo'")
	}
	payload := map[string]interface{}{"query": req.Query}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if res, ok := r.callTwentyFirstMCP("search_logo", payload); ok {
		return res
	}
	args := []string{"logo", req.Query, "--json"}
	if req.Limit > 0 {
		args = append(args, "--limit", strconv.Itoa(req.Limit))
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstGetInspiration(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Query) == "" {
		return ErrorResult("query is required for action='get_inspiration'")
	}
	payload := map[string]interface{}{"query": req.Query}
	if req.Context != "" {
		payload["context"] = req.Context
	}
	if req.Limit > 0 {
		payload["limit"] = req.Limit
	}
	if res, ok := r.callTwentyFirstMCP("get_inspiration", payload); ok {
		return res
	}
	return ErrorResult("ext_user_21st__get_inspiration is not active; approve 21st MCP in ~/.a2m/mcp-approvals.json")
}

func (r *Registry) twentyFirstGenerate(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Prompt) == "" {
		return ErrorResult("prompt is required for action='generate'")
	}
	args := []string{"generate", req.Prompt, "--json"}
	if req.Variants > 0 {
		args = append(args, "--variants", strconv.Itoa(req.Variants))
	}
	if req.Context != "" {
		args = append(args, "--context", req.Context)
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstGeneration(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.ProjectID) == "" {
		return ErrorResult("project_id is required for action='generation'")
	}
	if res, ok := r.callTwentyFirstMCP("get_generation", map[string]interface{}{"projectId": req.ProjectID}); ok {
		return res
	}
	return r.callTwentyFirstCLI([]string{"generation", req.ProjectID, "--json"}, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstIterate(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.ProjectID) == "" || strings.TrimSpace(req.Change) == "" {
		return ErrorResult("project_id and change are required for action='iterate'")
	}
	args := []string{"iterate", req.ProjectID, req.Change}
	if req.Take > 0 {
		args = append(args, "--take", strconv.Itoa(req.Take))
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstTake(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.ProjectID) == "" {
		return ErrorResult("project_id is required for action='take'")
	}
	payload := map[string]interface{}{"projectId": req.ProjectID}
	if req.Take > 0 {
		payload["take"] = req.Take
	}
	if req.Select {
		payload["select"] = true
	}
	if res, ok := r.callTwentyFirstMCP("get_take", payload); ok {
		return res
	}
	args := []string{"take", req.ProjectID, "--code"}
	if req.Take > 0 {
		args = append(args, "--take", strconv.Itoa(req.Take))
	}
	if req.Select {
		args = append(args, "--select")
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstAdd(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Target) == "" {
		return ErrorResult("target is required for action='add'")
	}
	args := []string{"add", req.Target}
	if req.PrintOnly {
		args = append(args, "--print")
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstReview(req twentyFirstRequest) ToolCallResult {
	if len(req.Paths) == 0 {
		return ErrorResult("paths is required for action='review'")
	}
	args := append([]string{"review"}, req.Paths...)
	args = append(args, "--json")
	if req.Fix {
		args = append(args, "--fix")
	}
	if req.Strict {
		args = append(args, "--strict")
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstInitDesignContext(req twentyFirstRequest) ToolCallResult {
	args := []string{"init", "--design-context"}
	switch req.Mode {
	case "", "create":
	case "check":
		args = append(args, "--check")
	case "refresh":
		args = append(args, "--refresh")
	default:
		return ErrorResult(fmt.Sprintf("invalid mode %q for init_design_context (expected create, check, or refresh)", req.Mode))
	}
	return r.callTwentyFirstCLI(args, req.CWD, req.TimeoutMS)
}

func (r *Registry) twentyFirstMCPCall(req twentyFirstRequest) ToolCallResult {
	if strings.TrimSpace(req.Tool) == "" {
		return ErrorResult("tool is required for action='mcp_call'")
	}
	if res, ok := r.callTwentyFirstMCP(req.Tool, req.Arguments); ok {
		return res
	}
	return ErrorResult(fmt.Sprintf("21st MCP tool %q is not active", req.Tool))
}
