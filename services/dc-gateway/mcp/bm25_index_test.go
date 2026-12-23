package mcp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBM25ParseSkillSections(t *testing.T) {
	content := "# Title\n\nIntro paragraph.\n\n## Planning\n- Break work into steps\n- Check invariants\n\n```markdown\n## Verification\nNot a real heading\n```\n\n## Verification\nRun `go test ./...` and confirm exit code 0.\n\n## Notes\nIgnored section.\n"
	planning, verification := ParseSkillSections(strings.ReplaceAll(content, "\n", "\r\n"))

	if !strings.Contains(planning, "Break work into steps") || !strings.Contains(planning, "Check invariants") {
		t.Fatalf("unexpected planning section: %q", planning)
	}
	if !strings.Contains(planning, "Not a real heading") {
		t.Fatalf("planning should retain fenced code block content: %q", planning)
	}
	if strings.Contains(planning, "Run `go test") {
		t.Fatalf("planning bled into later section: %q", planning)
	}
	if !strings.Contains(verification, "Run `go test ./...`") {
		t.Fatalf("unexpected verification section: %q", verification)
	}
	if strings.Contains(verification, "Ignored section") || strings.Contains(verification, "Not a real heading") {
		t.Fatalf("verification included wrong text: %q", verification)
	}
}

func TestBM25ParseSkillFrontmatterFull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "SKILL.md")
	content := `---
name: arch-planner
kind: planning
description: >
  Produce architecture plans
  with risk gates.
profiles: [coding, terminal]
tags:
  - architecture
  - design
metadata:
  kind: execution
  description: should-be-ignored
---
# Arch Planner

## Planning
Map module boundaries before editing.

## Verification
Verify every dependency edge.
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	meta := ParseSkillFrontmatterFull(path)
	if meta.Name != "arch-planner" {
		t.Fatalf("name = %q, want arch-planner", meta.Name)
	}
	if meta.Kind != "planning" {
		t.Fatalf("kind = %q, want planning", meta.Kind)
	}
	if !strings.Contains(meta.Description, "architecture plans with risk gates") {
		t.Fatalf("description = %q", meta.Description)
	}
	if len(meta.Profiles) != 2 || meta.Profiles[0] != "coding" || meta.Profiles[1] != "terminal" {
		t.Fatalf("profiles = %v", meta.Profiles)
	}
	if len(meta.Tags) != 2 || meta.Tags[0] != "architecture" || meta.Tags[1] != "design" {
		t.Fatalf("tags = %v", meta.Tags)
	}
	if !strings.Contains(meta.Planning, "Map module boundaries") {
		t.Fatalf("planning = %q", meta.Planning)
	}
	if !strings.Contains(meta.Verification, "Verify every dependency edge") {
		t.Fatalf("verification = %q", meta.Verification)
	}

	// Omitted kind defaults to execution.
	defaultPath := filepath.Join(dir, "DEFAULT.md")
	if err := os.WriteFile(defaultPath, []byte("---\nname: runner\ndescription: Run tests\n---\n"), 0644); err != nil {
		t.Fatal(err)
	}
	defMeta := ParseSkillFrontmatterFull(defaultPath)
	if defMeta.Kind != "execution" {
		t.Fatalf("default kind = %q, want execution", defMeta.Kind)
	}
}

func TestBM25SearchRankingAndFilters(t *testing.T) {
	idx := NewBM25Index()
	idx.AddDocs([]CapabilityDoc{
		{ID: "s1", Kind: KindSkill, Name: "playwright-e2e", Description: "Automate browser journeys", SkillKind: "execution", Profiles: []string{"browser", "coding"}, Tags: []string{"e2e", "testing"}},
		{ID: "s2", Kind: KindSkill, Name: "db-planner", Description: "Plan schema migrations safely", SkillKind: "planning", Profiles: []string{"coding"}, Planning: "Audit migration locks"},
		{ID: "p1", Kind: KindPlugin, Name: "chrome-devtools", Description: "Browser debugging and performance traces", Profiles: []string{"browser"}},
		{ID: "m1", Kind: KindMCPTool, Name: "browser_snapshot", Description: "Capture accessibility tree in browser", ToolUsage: "Call after navigation to inspect DOM roles", Profiles: []string{"browser"}},
		{ID: "c1", Kind: KindCLI, Name: "go", Description: "Go compiler and test runner", Profiles: []string{"coding", "terminal"}},
		{ID: "s3", Kind: KindSkill, Name: "generic-helper", Description: "Helpful notes for browser workflows"}, // empty profiles matches any
	})

	matches := idx.Search("playwright browser", nil, "", 10)
	if len(matches) == 0 {
		t.Fatal("expected matches for playwright browser")
	}
	if matches[0].ID != "s1" || matches[0].Score <= 0 {
		t.Fatalf("expected s1 ranked first with positive score, got %+v", matches[0])
	}

	// Kind filter.
	mcpOnly := idx.Search("browser", []string{KindMCPTool}, "", 10)
	if len(mcpOnly) != 1 || mcpOnly[0].ID != "m1" {
		t.Fatalf("expected only m1 for mcp_tool filter, got %+v", mcpOnly)
	}

	// Profile filter includes matching profile and unrestricted (empty profiles) docs.
	codingOnly := idx.Search("browser", nil, "coding", 10)
	seen := make(map[string]bool)
	for _, m := range codingOnly {
		seen[m.ID] = true
		if m.ID == "p1" || m.ID == "m1" {
			t.Fatalf("browser-only doc %s leaked into coding profile", m.ID)
		}
	}
	if !seen["s1"] || !seen["s3"] {
		t.Fatalf("expected s1 and unrestricted s3 in coding profile, got %v", seen)
	}

	// Limit respected.
	limited := idx.Search("", nil, "", 2)
	if len(limited) != 2 {
		t.Fatalf("expected 2 results for limit=2, got %d", len(limited))
	}
}

func TestBM25DiscoverPlugins(t *testing.T) {
	root := t.TempDir()
	t.Setenv("A2M_PLUGIN_ROOTS", root)

	// Plugin with plugin.json, skills, hooks, and mcp_config.json (containing a secret we must NOT leak).
	p1 := filepath.Join(root, "alpha-plugin")
	mustMkdirAll(t, filepath.Join(p1, "skills", "review"))
	mustMkdirAll(t, filepath.Join(p1, "hooks"))
	mustWrite(t, filepath.Join(p1, "plugin.json"), `{"name":"alpha","version":"1.2.3","description":"Alpha code review plugin","keywords":["review","lint"]}`)
	mustWrite(t, filepath.Join(p1, "hooks", "pre_tool.sh"), "#!/bin/sh\n")
	mustWrite(t, filepath.Join(p1, "mcp_config.json"), `{"mcpServers":{"alpha-mcp":{"command":"npx","env":{"API_KEY":"SUPER_SECRET_TOKEN"}}}}`)

	// Plugin with .claude-plugin/plugin.json and README fallback.
	p2 := filepath.Join(root, "beta-plugin")
	mustMkdirAll(t, filepath.Join(p2, ".claude-plugin"))
	mustWrite(t, filepath.Join(p2, ".claude-plugin", "plugin.json"), `{"name":"beta","version":"0.4.0"}`)
	mustWrite(t, filepath.Join(p2, "README.md"), "# Beta Plugin\n\n![badge](x)\n\nFast telemetry inspection for distributed services.\n\n## Usage\nMore details.\n")

	// Ignored bookkeeping directories.
	mustMkdirAll(t, filepath.Join(root, "cache"))
	mustMkdirAll(t, filepath.Join(root, ".trash"))

	plugins := DiscoverPlugins()
	if len(plugins) != 2 {
		t.Fatalf("expected 2 plugins, got %d: %+v", len(plugins), plugins)
	}

	byName := make(map[string]CapabilityDoc)
	for _, p := range plugins {
		byName[p.Name] = p
	}
	alpha, ok := byName["alpha"]
	if !ok {
		t.Fatalf("alpha plugin missing: %+v", plugins)
	}
	if alpha.Version != "1.2.3" || len(alpha.Skills) != 1 || alpha.Skills[0] != "review" {
		t.Fatalf("unexpected alpha metadata: %+v", alpha)
	}
	if len(alpha.Hooks) != 1 || alpha.Hooks[0] != "pre_tool.sh" {
		t.Fatalf("unexpected alpha hooks: %+v", alpha.Hooks)
	}
	if len(alpha.MCPServers) != 1 || alpha.MCPServers[0] != "alpha-mcp" {
		t.Fatalf("unexpected alpha mcp servers: %+v", alpha.MCPServers)
	}
	if strings.Contains(alpha.Description+alpha.ToolUsage+strings.Join(alpha.MCPServers, ","), "SUPER_SECRET_TOKEN") {
		t.Fatal("secret leaked into plugin metadata")
	}

	beta, ok := byName["beta"]
	if !ok {
		t.Fatalf("beta plugin missing: %+v", plugins)
	}
	if !strings.Contains(beta.Description, "Fast telemetry inspection") {
		t.Fatalf("expected README fallback description, got %q", beta.Description)
	}
}

func TestBM25LoadMCPRegistryYAML(t *testing.T) {
	dir := t.TempDir()
	regPath := filepath.Join(dir, "mcp-registry.yaml")
	longUsage := strings.Repeat("x", 900)
	content := `# Registry comment
tools:
  - name: query_metrics
    server: observability
    description: Fetch latency and error rate metrics
    tool_usage: ` + longUsage + `
    profiles: [coding, terminal]
    tags:
      - metrics
      - latency
  - name: open_ticket
    server: tracker
    description: >
      Create or update an engineering
      tracking ticket.
    tool_usage: |
      Provide title and summary.
      Confirm project key before writing.
    profiles:
      - coding
`
	mustWrite(t, regPath, content)

	docs, err := LoadMCPRegistryFile(regPath)
	if err != nil {
		t.Fatalf("LoadMCPRegistryFile error: %v", err)
	}
	if len(docs) != 2 {
		t.Fatalf("expected 2 tools, got %d: %+v", len(docs), docs)
	}
	if docs[0].Name != "query_metrics" || docs[0].Kind != KindMCPTool {
		t.Fatalf("unexpected first doc: %+v", docs[0])
	}
	if len([]rune(docs[0].ToolUsage)) != MaxToolUsageChars {
		t.Fatalf("expected tool_usage capped at %d, got %d", MaxToolUsageChars, len([]rune(docs[0].ToolUsage)))
	}
	if len(docs[0].MCPServers) != 1 || docs[0].MCPServers[0] != "observability" {
		t.Fatalf("unexpected server binding: %+v", docs[0].MCPServers)
	}
	if len(docs[0].Tags) != 2 || docs[0].Tags[0] != "metrics" {
		t.Fatalf("unexpected tags: %+v", docs[0].Tags)
	}
	if !strings.Contains(docs[1].Description, "engineering tracking ticket") {
		t.Fatalf("unexpected folded description: %q", docs[1].Description)
	}
	if !strings.Contains(docs[1].ToolUsage, "Confirm project key") {
		t.Fatalf("unexpected block tool_usage: %q", docs[1].ToolUsage)
	}
}

func TestBM25CuratedCLIs(t *testing.T) {
	docs := CuratedCLIDocs()
	want := []string{"gh", "bun", "cargo", "go", "xerj", "rea", "replica-square", "git", "playwright"}
	got := make(map[string]bool, len(docs))
	for _, d := range docs {
		if d.Kind != KindCLI {
			t.Fatalf("expected kind cli, got %q for %q", d.Kind, d.Name)
		}
		got[d.Name] = true
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("missing curated CLI %q", name)
		}
	}
}

func TestBM25DynamicActivationPersistsAcrossRebuild(t *testing.T) {
	skillRoot := t.TempDir()
	pluginRoot := t.TempDir()
	regFile := filepath.Join(t.TempDir(), "mcp-registry.yaml")

	mustMkdirAll(t, filepath.Join(skillRoot, "demo-skill"))
	mustWrite(t, filepath.Join(skillRoot, "demo-skill", "SKILL.md"), "---\nname: demo-skill\nkind: execution\ndescription: Demo search skill\n---\n")
	mustMkdirAll(t, filepath.Join(pluginRoot, "demo-plugin"))
	mustWrite(t, filepath.Join(pluginRoot, "demo-plugin", "plugin.json"), `{"name":"demo-plugin","description":"Demo plugin"}`)
	mustWrite(t, regFile, "tools:\n  - name: demo_tool\n    server: demo\n    description: Demo MCP tool\n")

	t.Setenv("A2M_SKILL_ROOTS", skillRoot)
	t.Setenv("A2M_PLUGIN_ROOTS", pluginRoot)
	t.Setenv("A2M_MCP_REGISTRY_FILE", regFile)

	idx := NewBM25Index()
	if idx.IsActivated("demo_tool") {
		t.Fatal("demo_tool should start inactive")
	}
	idx.ActivateTool("demo_tool")
	if !idx.IsActivated("demo_tool") {
		t.Fatal("demo_tool should be active after ActivateTool")
	}

	idx.BuildFromWorkspace("")
	counts := idx.CountByKind()
	if counts[KindSkill] != 1 || counts[KindPlugin] != 1 || counts[KindMCPTool] != 1 || counts[KindCLI] != 9 {
		t.Fatalf("unexpected counts by kind: %+v", counts)
	}
	if !idx.IsActivated("demo_tool") {
		t.Fatal("activation state lost after BuildFromWorkspace")
	}
	matches := idx.Search("demo_tool", []string{KindMCPTool}, "", 5)
	if len(matches) != 1 || !matches[0].Activated {
		t.Fatalf("expected Activated=true on search match, got %+v", matches)
	}
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
}
