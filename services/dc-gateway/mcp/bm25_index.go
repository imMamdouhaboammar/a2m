package mcp

// Pure-Go BM25 lexical search index across skills, plugins, MCP tools, and curated CLIs.
// Indexing is strictly read-only metadata discovery; it never executes scripts, plugins,
// or external MCP servers. Remote clients can dynamically mark deferred tools activated
// without restarting A2M.
import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"unicode"
)

const (
	KindSkill   = "skill"
	KindPlugin  = "plugin"
	KindMCPTool = "mcp_tool"
	KindCLI     = "cli"

	MaxToolUsageChars = 600
	maxSkillReadBytes = 64 * 1024
	maxMetaReadBytes  = 128 * 1024
	bm25K1            = 1.2
	bm25B             = 0.75
)

// CapabilityDoc is a unified searchable record for skills, plugins, MCP tools, and CLIs.
type CapabilityDoc struct {
	ID           string   `json:"id"`
	Kind         string   `json:"kind"`
	Name         string   `json:"name"`
	Description  string   `json:"description"`
	ToolUsage    string   `json:"tool_usage,omitempty"`
	SkillKind    string   `json:"skill_kind,omitempty"`
	Profiles     []string `json:"profiles,omitempty"`
	Planning     string   `json:"planning,omitempty"`
	Verification string   `json:"verification,omitempty"`
	Tags         []string `json:"tags,omitempty"`
	Source       string   `json:"source,omitempty"`
	Path         string   `json:"path,omitempty"`
	Skills       []string `json:"skills,omitempty"`
	Hooks        []string `json:"hooks,omitempty"`
	MCPServers   []string `json:"mcp_servers,omitempty"`
	Version      string   `json:"version,omitempty"`
	Installed    bool     `json:"installed"`
	Executable   string   `json:"executable,omitempty"`
	Activated    bool     `json:"activated,omitempty"`
}

// CapabilityMatch is a ranked result returned by BM25Index.Search.
type CapabilityMatch struct {
	CapabilityDoc
	Score float64 `json:"score"`
}

// SkillMetadata captures extended SKILL.md frontmatter and extracted sections.
type SkillMetadata struct {
	Name         string
	Description  string
	Kind         string
	Profiles     []string
	Tags         []string
	Planning     string
	Verification string
}

// BM25Index is a concurrency-safe Okapi BM25 lexical index with dynamic activation state.
type BM25Index struct {
	mu        sync.RWMutex
	docs      []CapabilityDoc
	docByKey  map[string]int
	docTerms  []map[string]int
	docLen    []int
	df        map[string]int
	avgDL     float64
	activated map[string]bool
}

var bm25StopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true,
	"that": true, "this": true, "are": true, "was": true, "has": true,
	"have": true, "not": true, "but": true, "use": true, "using": true,
	"into": true, "your": true, "you": true, "can": true, "will": true,
	"when": true, "all": true, "any": true, "its": true, "our": true,
}

var curatedCLISpecs = []struct {
	name        string
	description string
	toolUsage   string
	profiles    []string
	tags        []string
}{
	{
		name:        "gh",
		description: "GitHub CLI for pull requests, issues, workflows, releases, and repository operations.",
		toolUsage:   "gh pr view|create|checks; gh issue list|create; gh run list|view. Verify repository and branch before mutations.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"github", "pr", "ci", "git", "issues", "workflows"},
	},
	{
		name:        "bun",
		description: "Fast JavaScript and TypeScript runtime, package manager, bundler, and test runner.",
		toolUsage:   "bun install; bun test; bun run <script>. Prefer Bun for JS/TS execution and lockfile management.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"javascript", "typescript", "runtime", "package-manager", "test"},
	},
	{
		name:        "cargo",
		description: "Rust package manager, compiler frontend, and test runner.",
		toolUsage:   "cargo check; cargo test; cargo build --release; cargo clippy. Respect Cargo.lock.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"rust", "build", "crates", "test", "compiler"},
	},
	{
		name:        "go",
		description: "Go compiler, module manager, formatter, and test toolchain.",
		toolUsage:   "go test ./...; go build ./...; go vet ./.... Keep go.mod minimal and run scoped tests first.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"golang", "build", "test", "modules", "vet"},
	},
	{
		name:        "xerj",
		description: "Definition-first code search, symbol lookup, semantic retrieval, and workspace indexing.",
		toolUsage:   "xerj def <symbol>; xerj search <query>; xerj autoindex .. Check daemon health before querying.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"code-search", "definitions", "ast", "semantic", "index"},
	},
	{
		name:        "rea",
		description: "Evidence-first reverse engineering CLI for binary, API, and application analysis.",
		toolUsage:   "Read REA SKILL.md first; use target-specific REA inspection commands only on authorized targets.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"reverse-engineering", "binary", "analysis", "evidence"},
	},
	{
		name:        "replica-square",
		description: "Clean-room reconstruction, parity verification, WCAG token validation, and IP clearance CLI.",
		toolUsage:   "Run after a REA evidence ledger exists; use route/architect/design/diff/sweep within authorized scope.",
		profiles:    []string{"coding", "terminal", "browser"},
		tags:        []string{"clean-room", "replica", "parity", "wcag", "audit"},
	},
	{
		name:        "git",
		description: "Distributed version control system for history, diffs, branches, and commits.",
		toolUsage:   "git status; git diff; git log -n 10; git branch. Avoid force-push or destructive resets without approval.",
		profiles:    []string{"coding", "terminal"},
		tags:        []string{"vcs", "diff", "commit", "branch", "history"},
	},
	{
		name:        "playwright",
		description: "Headless and headed browser automation and end-to-end web testing framework.",
		toolUsage:   "playwright test; verify DOM flows, rendering, and regressions in authorized environments.",
		profiles:    []string{"coding", "browser", "computer"},
		tags:        []string{"browser", "e2e", "testing", "dom", "automation"},
	},
}

// NewBM25Index creates an empty BM25Index ready for AddDoc or BuildFromWorkspace.
func NewBM25Index() *BM25Index {
	return &BM25Index{
		docByKey:  make(map[string]int),
		df:        make(map[string]int),
		activated: make(map[string]bool),
	}
}

func docKey(doc CapabilityDoc) string {
	return doc.Kind + ":" + doc.ID
}

func normalizeDoc(doc CapabilityDoc) CapabilityDoc {
	doc.Kind = strings.ToLower(strings.TrimSpace(doc.Kind))
	doc.ToolUsage = truncateRunes(strings.TrimSpace(doc.ToolUsage), MaxToolUsageChars)
	if doc.Kind == KindSkill {
		sk := strings.ToLower(strings.TrimSpace(doc.SkillKind))
		if sk != "planning" && sk != "execution" {
			sk = "execution"
		}
		doc.SkillKind = sk
	}
	doc.Profiles = normalizeStringSlice(doc.Profiles)
	doc.Tags = normalizeStringSlice(doc.Tags)
	return doc
}

func normalizeStringSlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		v := strings.ToLower(strings.TrimSpace(item))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func truncateRunes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// AddDoc inserts or replaces a CapabilityDoc and updates index statistics.
func (idx *BM25Index) AddDoc(doc CapabilityDoc) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.addDocLocked(doc)
	idx.recomputeLocked()
}

// AddDocs inserts or replaces multiple CapabilityDocs in a single batch recomputation.
func (idx *BM25Index) AddDocs(docs []CapabilityDoc) {
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, doc := range docs {
		idx.addDocLocked(doc)
	}
	idx.recomputeLocked()
}

func (idx *BM25Index) addDocLocked(doc CapabilityDoc) {
	doc = normalizeDoc(doc)
	if doc.ID == "" {
		doc.ID = doc.Name
	}
	key := docKey(doc)
	terms := buildDocTermFreqs(doc)
	totalLen := 0
	for _, c := range terms {
		totalLen += c
	}
	if pos, exists := idx.docByKey[key]; exists {
		idx.docs[pos] = doc
		idx.docTerms[pos] = terms
		idx.docLen[pos] = totalLen
		return
	}
	idx.docByKey[key] = len(idx.docs)
	idx.docs = append(idx.docs, doc)
	idx.docTerms = append(idx.docTerms, terms)
	idx.docLen = append(idx.docLen, totalLen)
}

func (idx *BM25Index) recomputeLocked() {
	df := make(map[string]int)
	totalLen := 0
	for i, terms := range idx.docTerms {
		totalLen += idx.docLen[i]
		for tok := range terms {
			df[tok]++
		}
	}
	idx.df = df
	if len(idx.docs) > 0 {
		idx.avgDL = float64(totalLen) / float64(len(idx.docs))
	} else {
		idx.avgDL = 0
	}
}

// ActivateTool marks a deferred capability or tool name as active without restart.
func (idx *BM25Index) ActivateTool(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.activated[name] = true
}

// IsActivated reports whether a deferred capability or tool name has been activated.
func (idx *BM25Index) IsActivated(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return idx.activated[name]
}

// ActivatedTools returns a sorted slice of dynamically activated tool names.
func (idx *BM25Index) ActivatedTools() []string {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	out := make([]string, 0, len(idx.activated))
	for name, active := range idx.activated {
		if active {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Count returns the total number of indexed capability documents.
func (idx *BM25Index) Count() int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	return len(idx.docs)
}

// CountByKind returns indexed document counts grouped by capability kind.
func (idx *BM25Index) CountByKind() map[string]int {
	idx.mu.RLock()
	defer idx.mu.RUnlock()
	counts := make(map[string]int)
	for _, doc := range idx.docs {
		counts[doc.Kind]++
	}
	return counts
}

// BuildFromWorkspace rebuilds all 4 capability kinds while preserving activated tool state.
func (idx *BM25Index) BuildFromWorkspace(workspace string) {
	var docs []CapabilityDoc
	docs = append(docs, discoverSkillDocs(workspace)...)
	docs = append(docs, DiscoverPlugins()...)
	docs = append(docs, loadDefaultMCPRegistryDocs()...)
	docs = append(docs, CuratedCLIDocs()...)

	idx.mu.Lock()
	defer idx.mu.Unlock()
	idx.docs = nil
	idx.docByKey = make(map[string]int, len(docs))
	idx.docTerms = nil
	idx.docLen = nil
	for _, doc := range docs {
		idx.addDocLocked(doc)
	}
	idx.recomputeLocked()
}

// Search ranks indexed capabilities using Okapi BM25, filtered by optional kinds and profile.
func (idx *BM25Index) Search(query string, kinds []string, profile string, limit int) []CapabilityMatch {
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}

	kindFilter := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		norm := strings.ToLower(strings.TrimSpace(k))
		if norm != "" {
			kindFilter[norm] = true
		}
	}
	prof := strings.ToLower(strings.TrimSpace(profile))
	queryTokens := uniqueTokens(tokenizeBM25(query))

	idx.mu.RLock()
	defer idx.mu.RUnlock()

	n := len(idx.docs)
	if n == 0 {
		return []CapabilityMatch{}
	}

	matches := make([]CapabilityMatch, 0, min(limit, n))
	for i, doc := range idx.docs {
		if len(kindFilter) > 0 && !kindFilter[doc.Kind] {
			continue
		}
		if !matchesProfile(doc.Profiles, prof) {
			continue
		}

		score := 0.0
		if len(queryTokens) > 0 {
			terms := idx.docTerms[i]
			dl := float64(idx.docLen[i])
			avgDL := idx.avgDL
			if avgDL == 0 {
				avgDL = 1
			}
			for _, tok := range queryTokens {
				tf := float64(terms[tok])
				if tf == 0 {
					continue
				}
				df := float64(idx.df[tok])
				idf := math.Log((float64(n)-df+0.5)/(df+0.5) + 1.0)
				denom := tf + bm25K1*(1.0-bm25B+bm25B*(dl/avgDL))
				score += idf * (tf * (bm25K1 + 1.0)) / denom
			}
			if score <= 0 {
				continue
			}
		}

		docCopy := doc
		docCopy.Activated = idx.activated[doc.Name] || idx.activated[doc.ID]
		matches = append(matches, CapabilityMatch{CapabilityDoc: docCopy, Score: score})
	}

	sort.Slice(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if matches[i].Kind != matches[j].Kind {
			return matches[i].Kind < matches[j].Kind
		}
		if matches[i].Name != matches[j].Name {
			return matches[i].Name < matches[j].Name
		}
		return matches[i].ID < matches[j].ID
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}
	return matches
}

func matchesProfile(docProfiles []string, target string) bool {
	if target == "" || target == "all" {
		return true
	}
	if len(docProfiles) == 0 {
		return true
	}
	for _, p := range docProfiles {
		if p == "all" || p == target {
			return true
		}
	}
	return false
}

func buildDocTermFreqs(doc CapabilityDoc) map[string]int {
	tf := make(map[string]int)
	addWeighted := func(text string, weight int) {
		if text == "" {
			return
		}
		for _, tok := range tokenizeBM25(text) {
			tf[tok] += weight
		}
	}
	addWeighted(doc.Name, 3)
	for _, t := range doc.Tags {
		addWeighted(t, 2)
	}
	for _, s := range doc.Skills {
		addWeighted(s, 2)
	}
	for _, m := range doc.MCPServers {
		addWeighted(m, 2)
	}
	for _, h := range doc.Hooks {
		addWeighted(h, 2)
	}
	addWeighted(doc.Description, 1)
	addWeighted(doc.ToolUsage, 1)
	addWeighted(doc.SkillKind, 1)
	addWeighted(strings.Join(doc.Profiles, " "), 1)
	addWeighted(doc.Planning, 1)
	addWeighted(doc.Verification, 1)
	return tf
}

func tokenizeBM25(text string) []string {
	text = strings.ToLower(text)
	var out []string
	var buf strings.Builder
	flush := func() {
		if buf.Len() == 0 {
			return
		}
		tok := buf.String()
		buf.Reset()
		if len(tok) < 2 || bm25StopWords[tok] {
			return
		}
		out = append(out, tok)
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			buf.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return out
}

func uniqueTokens(tokens []string) []string {
	if len(tokens) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(tokens))
	out := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		if seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

// ParseSkillSections extracts the ## Planning and ## Verification markdown sections.
// Headings inside fenced code blocks are ignored.
func ParseSkillSections(content string) (planning, verification string) {
	lines := strings.Split(strings.ReplaceAll(content, "\r\n", "\n"), "\n")
	var current string
	var planLines, verifyLines []string
	inFence := false
	fenceChar := byte(0)

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			ch := trimmed[0]
			if !inFence {
				inFence = true
				fenceChar = ch
			} else if ch == fenceChar {
				inFence = false
				fenceChar = 0
			}
			if current == "planning" {
				planLines = append(planLines, line)
			} else if current == "verification" {
				verifyLines = append(verifyLines, line)
			}
			continue
		}

		if !inFence && strings.HasPrefix(trimmed, "#") {
			level := 0
			for level < len(trimmed) && trimmed[level] == '#' {
				level++
			}
			if level <= 2 && level < len(trimmed) && trimmed[level] == ' ' {
				heading := strings.ToLower(strings.TrimSpace(strings.TrimRight(trimmed[level+1:], "#")))
				if level == 2 && heading == "planning" {
					current = "planning"
					continue
				}
				if level == 2 && heading == "verification" {
					current = "verification"
					continue
				}
				current = ""
				continue
			}
		}

		switch current {
		case "planning":
			planLines = append(planLines, line)
		case "verification":
			verifyLines = append(verifyLines, line)
		}
	}

	return strings.TrimSpace(strings.Join(planLines, "\n")), strings.TrimSpace(strings.Join(verifyLines, "\n"))
}

// ParseSkillFrontmatterFull reads a SKILL.md file and parses frontmatter metadata
// (including optional kind and profiles) along with ## Planning and ## Verification sections.
func ParseSkillFrontmatterFull(file string) SkillMetadata {
	meta := SkillMetadata{Kind: "execution"}
	f, err := os.Open(file)
	if err != nil {
		return meta
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSkillReadBytes))
	if err != nil {
		return meta
	}
	text := strings.ReplaceAll(string(raw), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	bodyStart := 0

	if len(lines) > 0 && strings.TrimSpace(lines[0]) == "---" {
		endIdx := -1
		for i := 1; i < len(lines); i++ {
			if strings.TrimSpace(lines[i]) == "---" {
				endIdx = i
				break
			}
		}
		if endIdx > 0 {
			parseSkillFrontmatterLines(lines[1:endIdx], &meta)
			bodyStart = endIdx + 1
		}
	}

	if meta.Kind != "planning" && meta.Kind != "execution" {
		meta.Kind = "execution"
	}
	if len(meta.Description) > 240 {
		meta.Description = truncateRunes(meta.Description, 240)
	}
	meta.Profiles = normalizeStringSlice(meta.Profiles)
	meta.Tags = normalizeStringSlice(meta.Tags)

	if bodyStart < len(lines) {
		body := strings.Join(lines[bodyStart:], "\n")
		meta.Planning, meta.Verification = ParseSkillSections(body)
	}
	return meta
}

func parseSkillFrontmatterLines(lines []string, meta *SkillMetadata) {
	activeBlock := "" // "description", "profiles", "tags"
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t") {
			switch activeBlock {
			case "description":
				if meta.Description != "" {
					meta.Description += " "
				}
				meta.Description += trimmed
			case "profiles":
				if strings.HasPrefix(trimmed, "- ") {
					meta.Profiles = append(meta.Profiles, unquoteYAML(strings.TrimPrefix(trimmed, "- ")))
				}
			case "tags":
				if strings.HasPrefix(trimmed, "- ") {
					meta.Tags = append(meta.Tags, unquoteYAML(strings.TrimPrefix(trimmed, "- ")))
				}
			}
			continue
		}

		activeBlock = ""
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(parts[0]))
		rawVal := strings.TrimSpace(parts[1])
		val := unquoteYAML(rawVal)

		switch key {
		case "name":
			meta.Name = val
		case "description":
			if isBlockScalar(rawVal) {
				meta.Description = ""
				activeBlock = "description"
			} else {
				meta.Description = val
			}
		case "kind":
			meta.Kind = strings.ToLower(val)
		case "profiles":
			if rawVal == "" {
				activeBlock = "profiles"
			} else {
				meta.Profiles = append(meta.Profiles, parseYAMLListValue(rawVal)...)
			}
		case "tags", "keywords":
			if rawVal == "" {
				activeBlock = "tags"
			} else {
				meta.Tags = append(meta.Tags, parseYAMLListValue(rawVal)...)
			}
		}
	}
}

func discoverSkillDocs(workspace string) []CapabilityDoc {
	var result []CapabilityDoc
	const maxFiles = 10000
	for rootIndex, root := range capabilitySkillRoots(workspace) {
		root, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if _, err := os.Stat(root); err != nil {
			continue
		}
		_ = filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if len(result) >= maxFiles {
				return filepath.SkipAll
			}
			if entry.IsDir() {
				if entry.Name() == ".git" || entry.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.Type().IsRegular() || entry.Name() != "SKILL.md" {
				return nil
			}
			relative, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				return nil
			}
			meta := ParseSkillFrontmatterFull(path)
			name := meta.Name
			if name == "" {
				name = filepath.Base(relative)
			}
			id := fmt.Sprintf("%d:%s", rootIndex, filepath.ToSlash(relative))
			result = append(result, CapabilityDoc{
				ID:           id,
				Kind:         KindSkill,
				Name:         name,
				Description:  meta.Description,
				SkillKind:    meta.Kind,
				Profiles:     meta.Profiles,
				Planning:     meta.Planning,
				Verification: meta.Verification,
				Tags:         meta.Tags,
				Source:       "local",
				Path:         path,
				Installed:    true,
			})
			return nil
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].ID < result[j].ID })
	return result
}

// PluginRoots returns directories scanned for installed plugins.
// A2M_PLUGIN_ROOTS overrides the default Gemini/Claude plugin directories for testing.
func PluginRoots() []string {
	if value, set := os.LookupEnv("A2M_PLUGIN_ROOTS"); set {
		if value == "" {
			return nil
		}
		return filepath.SplitList(value)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	return []string{
		filepath.Join(home, ".gemini", "config", "plugins"),
		filepath.Join(home, ".claude", "plugins"),
	}
}

// DiscoverPlugins inspects installed plugins under PluginRoots and returns read-only metadata docs.
func DiscoverPlugins() []CapabilityDoc {
	skipNames := map[string]bool{
		"cache":        true,
		"data":         true,
		"store":        true,
		"synced":       true,
		"marketplaces": true,
	}
	var docs []CapabilityDoc
	for rootIdx, root := range PluginRoots() {
		root, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || skipNames[name] {
				continue
			}
			fullPath := filepath.Join(root, name)
			info, err := os.Stat(fullPath) // follows symlinks
			if err != nil || !info.IsDir() {
				continue
			}
			doc := inspectPluginDir(fmt.Sprintf("%d:%s", rootIdx, name), name, fullPath)
			docs = append(docs, doc)
		}
	}
	sort.Slice(docs, func(i, j int) bool { return docs[i].ID < docs[j].ID })
	return docs
}

func inspectPluginDir(id, fallbackName, dir string) CapabilityDoc {
	doc := CapabilityDoc{
		ID:        id,
		Kind:      KindPlugin,
		Name:      fallbackName,
		Source:    "local",
		Path:      dir,
		Installed: true,
	}

	manifestCandidates := []string{
		filepath.Join(dir, "plugin.json"),
		filepath.Join(dir, ".claude-plugin", "plugin.json"),
		filepath.Join(dir, ".gemini-plugin", "plugin.json"),
		filepath.Join(dir, "gemini-extension.json"),
	}
	for _, candidate := range manifestCandidates {
		if raw, err := readLimitedFile(candidate, maxMetaReadBytes); err == nil {
			var manifest struct {
				Name        string   `json:"name"`
				DisplayName string   `json:"displayName"`
				Version     string   `json:"version"`
				Description string   `json:"description"`
				Keywords    []string `json:"keywords"`
			}
			if json.Unmarshal(raw, &manifest) == nil {
				if manifest.Name != "" {
					doc.Name = manifest.Name
				} else if manifest.DisplayName != "" {
					doc.Name = manifest.DisplayName
				}
				if doc.Version == "" {
					doc.Version = manifest.Version
				}
				if doc.Description == "" {
					doc.Description = truncateRunes(strings.TrimSpace(manifest.Description), 240)
				}
				doc.Tags = append(doc.Tags, manifest.Keywords...)
				break
			}
		}
	}

	if doc.Description == "" {
		if raw, err := readLimitedFile(filepath.Join(dir, "README.md"), maxMetaReadBytes); err == nil {
			doc.Description = extractReadmeSummary(string(raw), 240)
		}
	}

	if skillEntries, err := os.ReadDir(filepath.Join(dir, "skills")); err == nil {
		for _, se := range skillEntries {
			if strings.HasPrefix(se.Name(), ".") {
				continue
			}
			if se.IsDir() {
				doc.Skills = append(doc.Skills, se.Name())
			}
		}
		sort.Strings(doc.Skills)
	}

	if hookEntries, err := os.ReadDir(filepath.Join(dir, "hooks")); err == nil {
		for _, he := range hookEntries {
			if strings.HasPrefix(he.Name(), ".") {
				continue
			}
			if !he.IsDir() {
				doc.Hooks = append(doc.Hooks, he.Name())
			}
		}
		sort.Strings(doc.Hooks)
	} else if _, err := os.Stat(filepath.Join(dir, "hooks.json")); err == nil {
		doc.Hooks = append(doc.Hooks, "hooks.json")
	}

	// Only inventory server names; never copy command/env/header credentials.
	for _, mcpFile := range []string{filepath.Join(dir, "mcp_config.json"), filepath.Join(dir, ".mcp.json")} {
		raw, err := readLimitedFile(mcpFile, maxMetaReadBytes)
		if err != nil {
			continue
		}
		var root map[string]json.RawMessage
		if json.Unmarshal(raw, &root) != nil {
			continue
		}
		for _, field := range []string{"mcpServers", "servers"} {
			var servers map[string]json.RawMessage
			if json.Unmarshal(root[field], &servers) == nil {
				for serverName := range servers {
					doc.MCPServers = append(doc.MCPServers, serverName)
				}
			}
		}
	}
	doc.MCPServers = normalizeStringSlice(doc.MCPServers)
	sort.Strings(doc.MCPServers)
	doc.Tags = normalizeStringSlice(doc.Tags)
	return doc
}

func extractReadmeSummary(readme string, max int) string {
	lines := strings.Split(strings.ReplaceAll(readme, "\r\n", "\n"), "\n")
	var summary []string
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" {
			if len(summary) > 0 {
				break
			}
			continue
		}
		if strings.HasPrefix(t, "#") || strings.HasPrefix(t, "![") || strings.HasPrefix(t, "[![") || strings.HasPrefix(t, "<") {
			continue
		}
		summary = append(summary, t)
	}
	return truncateRunes(strings.Join(summary, " "), max)
}

func readLimitedFile(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, limit))
}

func loadDefaultMCPRegistryDocs() []CapabilityDoc {
	var path string
	if override, set := os.LookupEnv("A2M_MCP_REGISTRY_FILE"); set {
		if override == "" {
			return nil
		}
		path = override
	} else {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil
		}
		path = filepath.Join(home, ".a2m", "mcp-registry.yaml")
	}
	docs, err := LoadMCPRegistryFile(path)
	if err != nil {
		return nil
	}
	return docs
}

// LoadMCPRegistryFile parses a lightweight YAML MCP tool registry file (pure Go stdlib).
// Each tool entry supports name, server, description, tool_usage (capped at 600 chars),
// profiles, and tags.
func LoadMCPRegistryFile(path string) ([]CapabilityDoc, error) {
	raw, err := readLimitedFile(path, 2*1024*1024)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n")
	var docs []CapabilityDoc
	var current *CapabilityDoc
	var serverName string
	blockKey := ""
	blockIndent := 0
	itemIndent := -1

	flush := func() {
		if current == nil || strings.TrimSpace(current.Name) == "" {
			current = nil
			return
		}
		if current.ID == "" {
			if serverName != "" {
				current.ID = serverName + ":" + current.Name
			} else {
				current.ID = current.Name
			}
		}
		if serverName != "" {
			current.MCPServers = normalizeStringSlice(append(current.MCPServers, serverName))
		}
		current.Kind = KindMCPTool
		current.Source = "mcp_registry"
		current.Path = path
		current.ToolUsage = truncateRunes(strings.TrimSpace(current.ToolUsage), MaxToolUsageChars)
		current.Description = strings.TrimSpace(current.Description)
		current.Profiles = normalizeStringSlice(current.Profiles)
		current.Tags = normalizeStringSlice(current.Tags)
		docs = append(docs, *current)
		current = nil
		serverName = ""
		blockKey = ""
	}

	applyKV := func(key, rawVal string, indent int) {
		if current == nil {
			return
		}
		val := unquoteYAML(rawVal)
		switch key {
		case "name":
			current.Name = val
		case "id":
			current.ID = val
		case "server":
			serverName = val
		case "description":
			if isBlockScalar(rawVal) {
				current.Description = ""
				blockKey = "description"
				blockIndent = indent
			} else {
				current.Description = val
			}
		case "tool_usage":
			if isBlockScalar(rawVal) {
				current.ToolUsage = ""
				blockKey = "tool_usage"
				blockIndent = indent
			} else {
				current.ToolUsage = val
			}
		case "profiles":
			if rawVal == "" {
				blockKey = "profiles"
				blockIndent = indent
			} else {
				current.Profiles = append(current.Profiles, parseYAMLListValue(rawVal)...)
			}
		case "tags":
			if rawVal == "" {
				blockKey = "tags"
				blockIndent = indent
			} else {
				current.Tags = append(current.Tags, parseYAMLListValue(rawVal)...)
			}
		}
	}

	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		indent := countLeadingSpaces(line)

		if blockKey != "" && indent > blockIndent {
			if current != nil {
				switch blockKey {
				case "description":
					if current.Description != "" {
						current.Description += " "
					}
					current.Description += trimmed
				case "tool_usage":
					if current.ToolUsage != "" {
						current.ToolUsage += " "
					}
					current.ToolUsage += trimmed
				case "profiles":
					if strings.HasPrefix(trimmed, "- ") {
						current.Profiles = append(current.Profiles, unquoteYAML(strings.TrimPrefix(trimmed, "- ")))
					}
				case "tags":
					if strings.HasPrefix(trimmed, "- ") {
						current.Tags = append(current.Tags, unquoteYAML(strings.TrimPrefix(trimmed, "- ")))
					}
				}
			}
			continue
		}
		blockKey = ""

		if strings.HasPrefix(trimmed, "- ") {
			if itemIndent == -1 || indent <= itemIndent {
				flush()
				itemIndent = indent
				current = &CapabilityDoc{}
				rest := strings.TrimSpace(strings.TrimPrefix(trimmed, "- "))
				if parts := strings.SplitN(rest, ":", 2); len(parts) == 2 {
					applyKV(strings.ToLower(strings.TrimSpace(parts[0])), strings.TrimSpace(parts[1]), indent+2)
				}
				continue
			}
		}

		if current == nil {
			// Skip top-level section headers like "tools:"
			continue
		}
		parts := strings.SplitN(trimmed, ":", 2)
		if len(parts) != 2 {
			continue
		}
		applyKV(strings.ToLower(strings.TrimSpace(parts[0])), strings.TrimSpace(parts[1]), indent)
	}
	flush()
	return docs, nil
}

// CuratedCLIDocs returns metadata docs for the curated local developer CLIs.
func CuratedCLIDocs() []CapabilityDoc {
	docs := make([]CapabilityDoc, 0, len(curatedCLISpecs))
	for _, spec := range curatedCLISpecs {
		exe := resolveActiveCLI(spec.name)
		docs = append(docs, CapabilityDoc{
			ID:          spec.name,
			Kind:        KindCLI,
			Name:        spec.name,
			Description: spec.description,
			ToolUsage:   truncateRunes(spec.toolUsage, MaxToolUsageChars),
			Profiles:    append([]string(nil), spec.profiles...),
			Tags:        append([]string(nil), spec.tags...),
			Source:      "curated",
			Installed:   exe != "",
			Executable:  exe,
		})
	}
	return docs
}

func isBlockScalar(raw string) bool {
	return raw == ">" || raw == "|" || raw == ">-" || raw == "|-"
}

func unquoteYAML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 2 {
		if (s[0] == '"' && s[len(s)-1] == '"') || (s[0] == '\'' && s[len(s)-1] == '\'') {
			return s[1 : len(s)-1]
		}
	}
	return s
}

func parseYAMLListValue(raw string) []string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		raw = raw[1 : len(raw)-1]
	}
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if v := unquoteYAML(p); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func countLeadingSpaces(s string) int {
	n := 0
	for _, r := range s {
		if r == ' ' {
			n++
		} else if r == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}
