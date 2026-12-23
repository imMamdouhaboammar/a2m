package hooks

// Declarative Hook Engine for coding sessions.
// Loads hooks from ~/.a2m/hooks.json, <workspace>/.a2m/hooks.json, and read-only
// compatibility entries from <workspace>/.claude/settings.json (or A2M_HOOKS_FILE
// override for tests). Executes commands with bounded timeouts, stripped secrets,
// JSON stdin payloads, and structured stdout decisions.
import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	EventPreToolUse        = "PreToolUse"
	EventPostToolUse       = "PostToolUse"
	EventSessionStart      = "SessionStart"
	EventSessionCheckpoint = "SessionCheckpoint"
	EventOnError           = "OnError"

	DecisionAllow    = "allow"
	DecisionDeny     = "deny"
	DecisionWarn     = "warn"
	DecisionAnnotate = "annotate"

	DefaultTimeoutMS = 5000
	MaxTimeoutMS     = 30000

	maxOutputBytes = 64 * 1024
)

var validEvents = map[string]bool{
	EventPreToolUse:        true,
	EventPostToolUse:       true,
	EventSessionStart:      true,
	EventSessionCheckpoint: true,
	EventOnError:           true,
}

var strippedEnvKeys = map[string]bool{
	"DC_AUTH_TOKEN":         true,
	"CONTROL_PLANE_API_KEY": true,
}

// HookDef defines a declarative lifecycle hook.
type HookDef struct {
	Name        string   `json:"name"`
	Event       string   `json:"event"`
	ToolPattern string   `json:"tool_pattern,omitempty"`
	Command     string   `json:"command"`
	Args        []string `json:"args,omitempty"`
	TimeoutMS   int      `json:"timeout_ms,omitempty"`
	FailClosed  bool     `json:"fail_closed,omitempty"`
	Source      string   `json:"source,omitempty"`
	useShell    bool
}

// HookInput is written as JSON to a hook command's stdin.
type HookInput struct {
	Event     string `json:"event"`
	ToolName  string `json:"tool_name,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Error     string `json:"error,omitempty"`
}

// HookOutput is the structured decision parsed from a hook's stdout JSON.
type HookOutput struct {
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
}

// HookResult records the outcome of running a single hook.
type HookResult struct {
	Hook     string `json:"hook"`
	Event    string `json:"event"`
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"`
	Stderr   string `json:"stderr,omitempty"`
	ExitCode int    `json:"exit_code"`
	TimedOut bool   `json:"timed_out,omitempty"`
	Blocked  bool   `json:"blocked,omitempty"`
	Source   string `json:"source,omitempty"`
}

// DispatchResult aggregates the outcome of dispatching an event across matching hooks.
type DispatchResult struct {
	Event       string       `json:"event"`
	ToolName    string       `json:"tool_name,omitempty"`
	Allowed     bool         `json:"allowed"`
	BlockedBy   string       `json:"blocked_by,omitempty"`
	BlockReason string       `json:"block_reason,omitempty"`
	Results     []HookResult `json:"results"`
}

// Engine loads and executes declarative lifecycle hooks for a workspace.
type Engine struct {
	mu        sync.RWMutex
	workspace string
	hooks     []HookDef
	sources   []string
}

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if l.buf.Len() < l.limit {
		remain := l.limit - l.buf.Len()
		if len(p) > remain {
			l.buf.Write(p[:remain])
		} else {
			l.buf.Write(p)
		}
	}
	// Report full write so child processes do not break with EPIPE on large logs.
	return len(p), nil
}

func (l *limitedBuffer) String() string {
	return l.buf.String()
}

// NewEngine creates a Hook Engine and loads hooks from configured files.
// When A2M_HOOKS_FILE is set, only that file is loaded (empty string disables loading).
// Otherwise loads ~/.a2m/hooks.json, <workspace>/.a2m/hooks.json, and read-only
// compatibility hooks from <workspace>/.claude/settings.json.
func NewEngine(workspace string) *Engine {
	e := &Engine{workspace: strings.TrimSpace(workspace)}
	e.Reload()
	return e
}

// Reload reloads hook definitions from disk.
func (e *Engine) Reload() {
	var loaded []HookDef
	var sources []string

	if override, set := os.LookupEnv("A2M_HOOKS_FILE"); set {
		override = strings.TrimSpace(override)
		if override != "" {
			if hooks, ok := loadA2MHooksFile(override); ok {
				loaded = append(loaded, hooks...)
				sources = append(sources, override)
			}
		}
	} else {
		if home, err := os.UserHomeDir(); err == nil {
			userFile := filepath.Join(home, ".a2m", "hooks.json")
			if hooks, ok := loadA2MHooksFile(userFile); ok {
				loaded = append(loaded, hooks...)
				sources = append(sources, userFile)
			}
		}
		if e.workspace != "" {
			wsFile := filepath.Join(e.workspace, ".a2m", "hooks.json")
			if hooks, ok := loadA2MHooksFile(wsFile); ok {
				loaded = append(loaded, hooks...)
				sources = append(sources, wsFile)
			}
			claudeFile := filepath.Join(e.workspace, ".claude", "settings.json")
			if hooks, ok := loadClaudeSettingsHooks(claudeFile); ok {
				loaded = append(loaded, hooks...)
				sources = append(sources, claudeFile)
			}
		}
	}

	e.mu.Lock()
	defer e.mu.Unlock()
	e.hooks = loaded
	e.sources = sources
}

// AddHook registers a normalized hook definition programmatically.
func (e *Engine) AddHook(def HookDef) error {
	norm, err := normalizeHook(def)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.hooks = append(e.hooks, norm)
	return nil
}

// Hooks returns a copy of all loaded hook definitions.
func (e *Engine) Hooks() []HookDef {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]HookDef, len(e.hooks))
	copy(out, e.hooks)
	return out
}

// Sources returns a copy of the file paths from which hooks were loaded.
func (e *Engine) Sources() []string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]string, len(e.sources))
	copy(out, e.sources)
	return out
}

// Match returns all hooks applicable to the given lifecycle event and tool name.
func (e *Engine) Match(event, toolName string) []HookDef {
	e.mu.RLock()
	defer e.mu.RUnlock()
	var matched []HookDef
	for _, h := range e.hooks {
		if h.Event != event {
			continue
		}
		if matchToolPattern(h.ToolPattern, toolName) {
			matched = append(matched, h)
		}
	}
	return matched
}

// PreToolUse dispatches the PreToolUse lifecycle event.
func (e *Engine) PreToolUse(ctx context.Context, sessionID, toolName string) DispatchResult {
	return e.Dispatch(ctx, HookInput{
		Event:     EventPreToolUse,
		SessionID: sessionID,
		ToolName:  toolName,
		Workspace: e.workspace,
	})
}

// PostToolUse dispatches the PostToolUse lifecycle event.
func (e *Engine) PostToolUse(ctx context.Context, sessionID, toolName string) DispatchResult {
	return e.Dispatch(ctx, HookInput{
		Event:     EventPostToolUse,
		SessionID: sessionID,
		ToolName:  toolName,
		Workspace: e.workspace,
	})
}

// SessionStart dispatches the SessionStart lifecycle event.
func (e *Engine) SessionStart(ctx context.Context, sessionID string) DispatchResult {
	return e.Dispatch(ctx, HookInput{
		Event:     EventSessionStart,
		SessionID: sessionID,
		Workspace: e.workspace,
	})
}

// SessionCheckpoint dispatches the SessionCheckpoint lifecycle event.
func (e *Engine) SessionCheckpoint(ctx context.Context, sessionID string) DispatchResult {
	return e.Dispatch(ctx, HookInput{
		Event:     EventSessionCheckpoint,
		SessionID: sessionID,
		Workspace: e.workspace,
	})
}

// OnError dispatches the OnError lifecycle event.
func (e *Engine) OnError(ctx context.Context, sessionID, toolName, errMsg string) DispatchResult {
	return e.Dispatch(ctx, HookInput{
		Event:     EventOnError,
		SessionID: sessionID,
		ToolName:  toolName,
		Workspace: e.workspace,
		Error:     errMsg,
	})
}

// Dispatch executes all matching hooks sequentially and stops early if PreToolUse returns deny.
func (e *Engine) Dispatch(ctx context.Context, input HookInput) DispatchResult {
	if ctx == nil {
		ctx = context.Background()
	}
	if input.Workspace == "" {
		input.Workspace = e.workspace
	}
	out := DispatchResult{
		Event:    input.Event,
		ToolName: input.ToolName,
		Allowed:  true,
		Results:  []HookResult{},
	}
	matched := e.Match(input.Event, input.ToolName)
	if len(matched) == 0 {
		return out
	}

	payload, err := json.Marshal(input)
	if err != nil {
		payload = []byte("{}")
	}

	for _, h := range matched {
		res := e.executeHook(ctx, h, payload)
		out.Results = append(out.Results, res)
		if input.Event == EventPreToolUse && res.Decision == DecisionDeny {
			out.Allowed = false
			out.BlockedBy = h.Name
			if res.Reason != "" {
				out.BlockReason = res.Reason
			} else if res.Message != "" {
				out.BlockReason = res.Message
			} else {
				out.BlockReason = fmt.Sprintf("blocked by hook %q", h.Name)
			}
			return out
		}
	}
	return out
}

func (e *Engine) executeHook(parentCtx context.Context, h HookDef, payload []byte) HookResult {
	res := HookResult{
		Hook:     h.Name,
		Event:    h.Event,
		Decision: DecisionAllow,
		Source:   h.Source,
	}

	timeout := time.Duration(clampTimeoutMS(h.TimeoutMS)) * time.Millisecond
	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	var cmd *exec.Cmd
	if h.useShell {
		cmd = exec.CommandContext(ctx, "sh", "-c", h.Command)
	} else {
		cmd = exec.CommandContext(ctx, h.Command, h.Args...)
	}
	cmd.Env = SanitizedEnv(os.Environ())
	cmd.Stdin = bytes.NewReader(payload)
	if e.workspace != "" {
		if info, err := os.Stat(e.workspace); err == nil && info.IsDir() {
			cmd.Dir = e.workspace
		}
	}

	stdout := &limitedBuffer{limit: maxOutputBytes}
	stderr := &limitedBuffer{limit: maxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	err := cmd.Run()
	res.Stderr = strings.TrimSpace(stderr.String())
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		res.TimedOut = true
		res.ExitCode = -1
		res.Reason = fmt.Sprintf("hook timed out after %dms", clampTimeoutMS(h.TimeoutMS))
		if h.FailClosed {
			res.Decision = DecisionDeny
			res.Blocked = h.Event == EventPreToolUse
		} else {
			res.Decision = DecisionWarn
		}
		return res
	}

	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
	}

	trimmedOut := strings.TrimSpace(stdout.String())
	if parsed, ok := parseHookOutput(trimmedOut); ok {
		res.Decision = parsed.Decision
		res.Reason = parsed.Reason
		res.Message = parsed.Message
		if h.Event == EventPreToolUse && res.Decision == DecisionDeny {
			res.Blocked = true
		}
		return res
	}

	if err != nil {
		if h.FailClosed {
			res.Decision = DecisionDeny
			res.Reason = fmt.Sprintf("hook failed closed: %v", err)
			res.Blocked = h.Event == EventPreToolUse
		} else {
			res.Decision = DecisionWarn
			res.Reason = fmt.Sprintf("hook exited with error: %v", err)
		}
		return res
	}

	res.Decision = DecisionAllow
	if trimmedOut != "" {
		res.Message = trimmedOut
	}
	return res
}

// SanitizedEnv returns a copy of environ with sensitive gateway tokens removed.
func SanitizedEnv(environ []string) []string {
	out := make([]string, 0, len(environ))
	for _, kv := range environ {
		key := kv
		if idx := strings.IndexByte(kv, '='); idx >= 0 {
			key = kv[:idx]
		}
		if strippedEnvKeys[key] {
			continue
		}
		out = append(out, kv)
	}
	return out
}

func parseHookOutput(raw string) (HookOutput, bool) {
	if raw == "" || !strings.HasPrefix(raw, "{") {
		return HookOutput{}, false
	}
	var out HookOutput
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return HookOutput{}, false
	}
	dec := strings.ToLower(strings.TrimSpace(out.Decision))
	switch dec {
	case DecisionAllow, DecisionDeny, DecisionWarn, DecisionAnnotate:
		out.Decision = dec
		return out, true
	default:
		return HookOutput{}, false
	}
}

func normalizeHook(def HookDef) (HookDef, error) {
	def.Event = strings.TrimSpace(def.Event)
	if !validEvents[def.Event] {
		return def, fmt.Errorf("invalid hook event %q", def.Event)
	}
	def.Command = strings.TrimSpace(def.Command)
	if def.Command == "" {
		return def, fmt.Errorf("hook command required")
	}
	def.ToolPattern = strings.TrimSpace(def.ToolPattern)
	if def.ToolPattern == "" {
		def.ToolPattern = "*"
	}
	if def.Name == "" {
		def.Name = filepath.Base(def.Command)
	}
	def.TimeoutMS = clampTimeoutMS(def.TimeoutMS)
	return def, nil
}

func clampTimeoutMS(ms int) int {
	if ms <= 0 {
		return DefaultTimeoutMS
	}
	if ms > MaxTimeoutMS {
		return MaxTimeoutMS
	}
	return ms
}

func matchToolPattern(pattern, toolName string) bool {
	pattern = strings.TrimSpace(pattern)
	if pattern == "" || pattern == "*" {
		return true
	}
	for _, alt := range strings.Split(pattern, "|") {
		alt = strings.TrimSpace(alt)
		if alt == "" || alt == "*" {
			return true
		}
		if matched, err := path.Match(alt, toolName); err == nil && matched {
			return true
		}
		if alt == toolName {
			return true
		}
	}
	return false
}

func loadA2MHooksFile(filePath string) ([]HookDef, bool) {
	raw, err := readHookFile(filePath)
	if err != nil {
		return nil, false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, true
	}
	var defs []HookDef
	if trimmed[0] == '[' {
		if json.Unmarshal(trimmed, &defs) != nil {
			return nil, false
		}
	} else {
		var wrapper struct {
			Hooks []HookDef `json:"hooks"`
		}
		if json.Unmarshal(trimmed, &wrapper) != nil {
			return nil, false
		}
		defs = wrapper.Hooks
	}
	out := make([]HookDef, 0, len(defs))
	for _, def := range defs {
		def.Source = filePath
		norm, err := normalizeHook(def)
		if err != nil {
			continue
		}
		out = append(out, norm)
	}
	return out, true
}

func loadClaudeSettingsHooks(filePath string) ([]HookDef, bool) {
	raw, err := readHookFile(filePath)
	if err != nil {
		return nil, false
	}
	var settings struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type       string   `json:"type"`
				Name       string   `json:"name"`
				Command    string   `json:"command"`
				Args       []string `json:"args"`
				Timeout    int      `json:"timeout"`
				TimeoutMS  int      `json:"timeout_ms"`
				FailClosed bool     `json:"fail_closed"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(raw, &settings) != nil || len(settings.Hooks) == 0 {
		return nil, false
	}

	var out []HookDef
	for event, groups := range settings.Hooks {
		if !validEvents[event] {
			continue
		}
		for gi, group := range groups {
			pattern := strings.TrimSpace(group.Matcher)
			if pattern == "" {
				pattern = "*"
			}
			for hi, h := range group.Hooks {
				if h.Type != "" && h.Type != "command" {
					continue
				}
				cmdStr := strings.TrimSpace(h.Command)
				if cmdStr == "" {
					continue
				}
				timeoutMS := h.TimeoutMS
				if timeoutMS <= 0 && h.Timeout > 0 {
					timeoutMS = h.Timeout * 1000
				}
				name := strings.TrimSpace(h.Name)
				if name == "" {
					name = fmt.Sprintf("claude:%s:%d:%d", event, gi, hi)
				}
				def := HookDef{
					Name:        name,
					Event:       event,
					ToolPattern: pattern,
					Command:     cmdStr,
					Args:        h.Args,
					TimeoutMS:   timeoutMS,
					FailClosed:  h.FailClosed,
					Source:      filePath,
					useShell:    len(h.Args) == 0 && strings.ContainsAny(cmdStr, " \t|&;<>()"),
				}
				norm, err := normalizeHook(def)
				if err != nil {
					continue
				}
				out = append(out, norm)
			}
		}
	}
	return out, len(out) > 0
}

func readHookFile(filePath string) ([]byte, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 1*1024*1024))
}
