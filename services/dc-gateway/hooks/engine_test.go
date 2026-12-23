package hooks

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewEngineLoadsA2MAndClaudeSettings(t *testing.T) {
	fakeHome := t.TempDir()
	ws := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// User ~/.a2m/hooks.json
	userDir := filepath.Join(fakeHome, ".a2m")
	if err := os.MkdirAll(userDir, 0755); err != nil {
		t.Fatal(err)
	}
	userHooks := `{"hooks":[{"name":"user-start","event":"SessionStart","command":"/bin/sh","args":["-c","true"],"timeout_ms":99999}]}`
	if err := os.WriteFile(filepath.Join(userDir, "hooks.json"), []byte(userHooks), 0644); err != nil {
		t.Fatal(err)
	}

	// Workspace .a2m/hooks.json (top-level array format)
	wsA2M := filepath.Join(ws, ".a2m")
	if err := os.MkdirAll(wsA2M, 0755); err != nil {
		t.Fatal(err)
	}
	wsHooks := `[{"name":"ws-pre","event":"PreToolUse","tool_pattern":"write_*","command":"/bin/sh","args":["-c","true"]}]`
	if err := os.WriteFile(filepath.Join(wsA2M, "hooks.json"), []byte(wsHooks), 0644); err != nil {
		t.Fatal(err)
	}

	// Workspace .claude/settings.json (read-only compatibility format)
	claudeDir := filepath.Join(ws, ".claude")
	if err := os.MkdirAll(claudeDir, 0755); err != nil {
		t.Fatal(err)
	}
	claudeSettings := `{
		"hooks": {
			"PostToolUse": [
				{
					"matcher": "edit_file|write_file",
					"hooks": [
						{"type": "command", "name": "claude-post", "command": "echo ok", "timeout": 3}
					]
				}
			]
		}
	}`
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(claudeSettings), 0644); err != nil {
		t.Fatal(err)
	}

	eng := NewEngine(ws)
	got := eng.Hooks()
	if len(got) != 3 {
		t.Fatalf("expected 3 hooks, got %d: %+v", len(got), got)
	}
	if len(eng.Sources()) != 3 {
		t.Fatalf("expected 3 sources, got %+v", eng.Sources())
	}

	byName := make(map[string]HookDef)
	for _, h := range got {
		byName[h.Name] = h
	}
	if byName["user-start"].TimeoutMS != MaxTimeoutMS {
		t.Fatalf("timeout should clamp to %d, got %d", MaxTimeoutMS, byName["user-start"].TimeoutMS)
	}
	if byName["ws-pre"].TimeoutMS != DefaultTimeoutMS {
		t.Fatalf("timeout should default to %d, got %d", DefaultTimeoutMS, byName["ws-pre"].TimeoutMS)
	}
	if byName["claude-post"].TimeoutMS != 3000 {
		t.Fatalf("claude timeout seconds should convert to 3000ms, got %d", byName["claude-post"].TimeoutMS)
	}

	// A2M_HOOKS_FILE override replaces default discovery.
	override := filepath.Join(t.TempDir(), "override.json")
	if err := os.WriteFile(override, []byte(`{"hooks":[{"name":"only-one","event":"OnError","command":"true"}]}`), 0644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("A2M_HOOKS_FILE", override)
	engOverride := NewEngine(ws)
	if len(engOverride.Hooks()) != 1 || engOverride.Hooks()[0].Name != "only-one" {
		t.Fatalf("expected A2M_HOOKS_FILE override, got %+v", engOverride.Hooks())
	}
}

func TestEngineLifecycleEventsAndToolPattern(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	eng := NewEngine(t.TempDir())
	events := []string{EventPreToolUse, EventPostToolUse, EventSessionStart, EventSessionCheckpoint, EventOnError}
	for _, ev := range events {
		pattern := "*"
		if ev == EventPreToolUse {
			pattern = "write_*|edit_file"
		}
		if err := eng.AddHook(HookDef{
			Name:        "h-" + ev,
			Event:       ev,
			ToolPattern: pattern,
			Command:     "/bin/sh",
			Args:        []string{"-c", `printf '{"decision":"allow","message":"ok"}'`},
		}); err != nil {
			t.Fatal(err)
		}
	}

	ctx := context.Background()
	if res := eng.PreToolUse(ctx, "s1", "read_file"); len(res.Results) != 0 || !res.Allowed {
		t.Fatalf("read_file should not match write_*|edit_file: %+v", res)
	}
	if res := eng.PreToolUse(ctx, "s1", "write_file"); len(res.Results) != 1 || !res.Allowed {
		t.Fatalf("write_file should match: %+v", res)
	}
	if res := eng.PostToolUse(ctx, "s1", "any_tool"); len(res.Results) != 1 || !res.Allowed {
		t.Fatalf("PostToolUse failed: %+v", res)
	}
	if res := eng.SessionStart(ctx, "s1"); len(res.Results) != 1 || !res.Allowed {
		t.Fatalf("SessionStart failed: %+v", res)
	}
	if res := eng.SessionCheckpoint(ctx, "s1"); len(res.Results) != 1 || !res.Allowed {
		t.Fatalf("SessionCheckpoint failed: %+v", res)
	}
	if res := eng.OnError(ctx, "s1", "write_file", "disk full"); len(res.Results) != 1 || !res.Allowed {
		t.Fatalf("OnError failed: %+v", res)
	}
}

func TestEnginePreToolUseDenyBlocksExecution(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	eng := NewEngine(t.TempDir())
	marker := filepath.Join(t.TempDir(), "should-not-exist")

	if err := eng.AddHook(HookDef{
		Name:        "policy-guard",
		Event:       EventPreToolUse,
		ToolPattern: "shell_exec",
		Command:     "/bin/sh",
		Args:        []string{"-c", `printf '{"decision":"deny","reason":"destructive command blocked"}'`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.AddHook(HookDef{
		Name:        "after-guard",
		Event:       EventPreToolUse,
		ToolPattern: "*",
		Command:     "/bin/sh",
		Args:        []string{"-c", "touch " + marker},
	}); err != nil {
		t.Fatal(err)
	}

	res := eng.PreToolUse(context.Background(), "sess-1", "shell_exec")
	if res.Allowed {
		t.Fatalf("expected PreToolUse deny to block, got %+v", res)
	}
	if res.BlockedBy != "policy-guard" || res.BlockReason != "destructive command blocked" {
		t.Fatalf("unexpected block metadata: %+v", res)
	}
	if len(res.Results) != 1 || !res.Results[0].Blocked {
		t.Fatalf("expected early stop after deny, got %+v", res.Results)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("subsequent hook ran after deny")
	}
}

func TestEngineDecisionsAndStderrSeparation(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	eng := NewEngine(t.TempDir())

	if err := eng.AddHook(HookDef{
		Name:    "warn-hook",
		Event:   EventPostToolUse,
		Command: "/bin/sh",
		Args:    []string{"-c", `echo "diagnostic log" >&2; printf '{"decision":"warn","reason":"lint warning","message":"check formatting"}'`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := eng.AddHook(HookDef{
		Name:    "annotate-hook",
		Event:   EventPostToolUse,
		Command: "/bin/sh",
		Args:    []string{"-c", `printf '{"decision":"annotate","message":"note added"}'`},
	}); err != nil {
		t.Fatal(err)
	}

	res := eng.PostToolUse(context.Background(), "sess-2", "write_file")
	if !res.Allowed || len(res.Results) != 2 {
		t.Fatalf("unexpected dispatch result: %+v", res)
	}
	r0 := res.Results[0]
	if r0.Decision != DecisionWarn || r0.Reason != "lint warning" || r0.Message != "check formatting" {
		t.Fatalf("unexpected warn result: %+v", r0)
	}
	if r0.Stderr != "diagnostic log" {
		t.Fatalf("expected separated stderr, got %q", r0.Stderr)
	}
	r1 := res.Results[1]
	if r1.Decision != DecisionAnnotate || r1.Message != "note added" {
		t.Fatalf("unexpected annotate result: %+v", r1)
	}
}

func TestEngineNonZeroExitFailOpenAndFailClosed(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	eng := NewEngine(t.TempDir())

	if err := eng.AddHook(HookDef{
		Name:       "open-fail",
		Event:      EventPreToolUse,
		Command:    "/bin/sh",
		Args:       []string{"-c", "echo boom >&2; exit 2"},
		FailClosed: false,
	}); err != nil {
		t.Fatal(err)
	}

	res := eng.PreToolUse(context.Background(), "sess-3", "read_file")
	if !res.Allowed || len(res.Results) != 1 {
		t.Fatalf("fail-open hook should allow execution, got %+v", res)
	}
	if res.Results[0].Decision != DecisionWarn || res.Results[0].ExitCode != 2 || res.Results[0].Stderr != "boom" {
		t.Fatalf("unexpected fail-open result: %+v", res.Results[0])
	}

	// Now fail_closed: true must deny.
	if err := eng.AddHook(HookDef{
		Name:       "closed-fail",
		Event:      EventPreToolUse,
		Command:    "/bin/sh",
		Args:       []string{"-c", "exit 3"},
		FailClosed: true,
	}); err != nil {
		t.Fatal(err)
	}
	resClosed := eng.PreToolUse(context.Background(), "sess-3", "read_file")
	if resClosed.Allowed || resClosed.BlockedBy != "closed-fail" {
		t.Fatalf("fail-closed hook should block execution, got %+v", resClosed)
	}
}

func TestEngineTimeoutEnforcement(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	eng := NewEngine(t.TempDir())

	if err := eng.AddHook(HookDef{
		Name:       "slow-open",
		Event:      EventPreToolUse,
		Command:    "/bin/sh",
		Args:       []string{"-c", "sleep 2"},
		TimeoutMS:  120,
		FailClosed: false,
	}); err != nil {
		t.Fatal(err)
	}
	res := eng.PreToolUse(context.Background(), "sess-4", "read_file")
	if !res.Allowed || !res.Results[0].TimedOut || res.Results[0].Decision != DecisionWarn {
		t.Fatalf("expected fail-open timeout warn, got %+v", res)
	}

	engClosed := NewEngine(t.TempDir())
	if err := engClosed.AddHook(HookDef{
		Name:       "slow-closed",
		Event:      EventPreToolUse,
		Command:    "/bin/sh",
		Args:       []string{"-c", "sleep 2"},
		TimeoutMS:  120,
		FailClosed: true,
	}); err != nil {
		t.Fatal(err)
	}
	resClosed := engClosed.PreToolUse(context.Background(), "sess-4", "read_file")
	if resClosed.Allowed || !resClosed.Results[0].TimedOut || resClosed.Results[0].Decision != DecisionDeny {
		t.Fatalf("expected fail-closed timeout deny, got %+v", resClosed)
	}
}

func TestEngineSanitizedEnvAndStdinPayload(t *testing.T) {
	t.Setenv("A2M_HOOKS_FILE", "")
	t.Setenv("DC_AUTH_TOKEN", "secret-dc-token")
	t.Setenv("CONTROL_PLANE_API_KEY", "secret-cp-key")
	t.Setenv("A2M_TEST_VISIBLE", "visible-value")

	ws := t.TempDir()
	captureFile := filepath.Join(ws, "captured.json")
	eng := NewEngine(ws)

	script := `printf '{"stdin":%s,"dc_token":"%s","cp_key":"%s","visible":"%s"}' "$(cat)" "$DC_AUTH_TOKEN" "$CONTROL_PLANE_API_KEY" "$A2M_TEST_VISIBLE" > "$1"`
	if err := eng.AddHook(HookDef{
		Name:    "env-check",
		Event:   EventPreToolUse,
		Command: "/bin/sh",
		Args:    []string{"-c", script, "_", captureFile},
	}); err != nil {
		t.Fatal(err)
	}

	res := eng.PreToolUse(context.Background(), "sess-env", "write_file")
	if !res.Allowed {
		t.Fatalf("unexpected block: %+v", res)
	}
	raw, err := os.ReadFile(captureFile)
	if err != nil {
		t.Fatal(err)
	}
	var captured struct {
		Stdin   HookInput `json:"stdin"`
		DCToken string    `json:"dc_token"`
		CPKey   string    `json:"cp_key"`
		Visible string    `json:"visible"`
	}
	if err := json.Unmarshal(raw, &captured); err != nil {
		t.Fatalf("invalid captured json %q: %v", string(raw), err)
	}
	if captured.DCToken != "" || captured.CPKey != "" {
		t.Fatalf("sensitive env vars leaked: %+v", captured)
	}
	if captured.Visible != "visible-value" {
		t.Fatalf("expected non-secret env preserved, got %q", captured.Visible)
	}
	if captured.Stdin.Event != EventPreToolUse || captured.Stdin.ToolName != "write_file" || captured.Stdin.SessionID != "sess-env" || captured.Stdin.Workspace != ws {
		t.Fatalf("unexpected stdin payload: %+v", captured.Stdin)
	}
	if strings.Contains(string(raw), "secret-dc-token") || strings.Contains(string(raw), "secret-cp-key") {
		t.Fatal("secret value appeared in captured output")
	}
}
