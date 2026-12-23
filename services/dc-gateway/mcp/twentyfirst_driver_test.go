package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/config"
)

func TestToolContentPreservesMultimodalAndStructuredFields(t *testing.T) {
	raw := `{"content":[{"type":"text","text":"preview"},{"type":"image","data":"iVBORw0=","mimeType":"image/png"}],"structuredContent":{"count":1}}`
	var res ToolCallResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(res.Content) != 2 || res.Content[1].Type != "image" || res.Content[1].Data != "iVBORw0=" || res.Content[1].MimeType != "image/png" {
		t.Fatalf("multimodal content lost: %+v", res.Content)
	}
	if string(res.StructuredContent) != `{"count":1}` {
		t.Fatalf("structuredContent lost: %s", string(res.StructuredContent))
	}
	encoded, err := json.Marshal(TextResult("ok"))
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	if strings.Contains(string(encoded), "mimeType") || strings.Contains(string(encoded), "structuredContent") {
		t.Fatalf("unexpected empty fields in TextResult: %s", string(encoded))
	}
}

func TestAugmentedSafePATHIncludesUserBinDirs(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got := augmentedSafePATH("/custom/bin")
	parts := filepath.SplitList(got)
	if len(parts) < 3 || parts[0] != "/custom/bin" {
		t.Fatalf("expected /custom/bin first, got %v", parts)
	}
	wantBun := filepath.Join(home, ".bun", "bin")
	wantLocal := filepath.Join(home, ".local", "bin")
	if !strings.Contains(got, wantBun) || !strings.Contains(got, wantLocal) {
		t.Fatalf("expected bun and local bin dirs in %q", got)
	}
}

func TestDiscoverSkillsFindsGeminiConfigSkillsAndLinks21st(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("A2M_SKILL_ROOTS", "")
	// Unset A2M_SKILL_ROOTS so capabilitySkillRoots uses HOME defaults.
	if err := os.Unsetenv("A2M_SKILL_ROOTS"); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(home, ".gemini", "config", "skills", "21st-ui-build")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: 21st-ui-build\ndescription: Build UI with 21st\n---\n# 21st UI Build\n"), 0644); err != nil {
		t.Fatal(err)
	}

	r := &Registry{
		handlers:        make(map[string]ToolHandler),
		sessionHandlers: make(map[string]SessionToolHandler),
	}
	caps := r.featuredCapabilities()
	var found *featuredCapability
	for i := range caps {
		if caps[i].ID == "21st" {
			found = &caps[i]
			break
		}
	}
	if found == nil {
		t.Fatal("21st featured capability missing")
	}
	if found.SkillID == "" || !strings.HasSuffix(found.SkillID, ":21st-ui-build") {
		t.Fatalf("expected 21st SkillID to link to 21st-ui-build, got %q", found.SkillID)
	}
	if len(found.WorksWith) == 0 || len(found.Workflow) < 3 || found.SourceURL != "https://21st.dev" {
		t.Fatalf("expected enriched 21st workflow/links, got %+v", found)
	}
}

func TestTwentyFirstDriverRoutesMCPAndCLIFallbacks(t *testing.T) {
	workspace := t.TempDir()
	binDir := t.TempDir()
	fake21st := filepath.Join(binDir, "21st")
	script := "#!/bin/sh\nprintf 'CLI_ARGS:%s\\n' \"$*\"\n"
	if err := os.WriteFile(fake21st, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", binDir)
	t.Setenv("A2M_WORKSPACE_ROOT", workspace)

	cfgDir := t.TempDir()
	cfgPath := filepath.Join(cfgDir, "config.json")
	cfgMgr := config.NewConfigManager(cfgPath)

	r := &Registry{
		handlers:        make(map[string]ToolHandler),
		sessionHandlers: make(map[string]SessionToolHandler),
		configMgr:       cfgMgr,
	}
	r.registerTwentyFirstDriver()
	driver := r.handlers["ui_21st"]
	if driver == nil {
		t.Fatal("ui_21st driver not registered")
	}

	// 1. CLI fallback when ext_user_21st__search is not registered.
	res, err := driver(json.RawMessage(`{"action":"search","query":"pricing","limit":3}`))
	if err != nil || res.IsError {
		t.Fatalf("search CLI fallback failed: %+v %v", res, err)
	}
	if !strings.Contains(res.Content[0].Text, "CLI_ARGS:search pricing --json --limit 3") {
		t.Fatalf("unexpected search CLI args: %s", res.Content[0].Text)
	}

	// 2. CLI-native actions: generate, iterate, add, review, init_design_context.
	for _, tc := range []struct {
		payload string
		want    string
	}{
		{`{"action":"generate","prompt":"hero card","variants":2}`, "CLI_ARGS:generate hero card --json --variants 2"},
		{`{"action":"iterate","project_id":"proj_1","change":"dark mode","take":2}`, "CLI_ARGS:iterate proj_1 dark mode --take 2"},
		{`{"action":"add","target":"aceternity/bento-grid","print_only":true}`, "CLI_ARGS:add aceternity/bento-grid --print"},
		{`{"action":"review","paths":["src/App.tsx"],"strict":true}`, "CLI_ARGS:review src/App.tsx --json --strict"},
		{`{"action":"init_design_context","mode":"check"}`, "CLI_ARGS:init --design-context --check"},
	} {
		out, err := driver(json.RawMessage(tc.payload))
		if err != nil || out.IsError {
			t.Fatalf("%s failed: %+v %v", tc.payload, out, err)
		}
		if !strings.Contains(out.Content[0].Text, tc.want) {
			t.Fatalf("%s: got %q, want %q", tc.payload, out.Content[0].Text, tc.want)
		}
	}

	// 3. MCP preference when ext_user_21st__search is registered.
	r.handlers["ext_user_21st__search"] = func(raw json.RawMessage) (ToolCallResult, error) {
		return TextResult("MCP_SEARCH:" + string(raw)), nil
	}
	mcpRes, err := driver(json.RawMessage(`{"action":"search","query":"navbar","limit":2}`))
	if err != nil || mcpRes.IsError || !strings.Contains(mcpRes.Content[0].Text, "MCP_SEARCH:") {
		t.Fatalf("expected MCP search routing, got %+v %v", mcpRes, err)
	}

	// 4. mcp_call and validation errors.
	callRes, err := driver(json.RawMessage(`{"action":"mcp_call","tool":"search","arguments":{"query":"btn"}}`))
	if err != nil || callRes.IsError || !strings.Contains(callRes.Content[0].Text, `"query":"btn"`) {
		t.Fatalf("mcp_call failed: %+v %v", callRes, err)
	}
	missingRes, _ := driver(json.RawMessage(`{"action":"search"}`))
	if !missingRes.IsError {
		t.Fatal("expected error for missing query")
	}
	badMode, _ := driver(json.RawMessage(`{"action":"init_design_context","mode":"bogus"}`))
	if !badMode.IsError {
		t.Fatal("expected error for invalid mode")
	}
	statusRes, err := driver(json.RawMessage(`{"action":"status"}`))
	if err != nil || statusRes.IsError || !strings.Contains(statusRes.Content[0].Text, `"mcp_available": true`) {
		t.Fatalf("status failed: %+v %v", statusRes, err)
	}
}
