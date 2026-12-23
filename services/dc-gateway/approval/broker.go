package approval

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// ActionClass classifies the risk level of a tool invocation for approval gating.
type ActionClass string

const (
	ClassReadOnly          ActionClass = "read_only"
	ClassMutatingWorkspace ActionClass = "mutating_workspace"
	ClassRequiresApproval  ActionClass = "requires_approval"
)

// ProposalStatus tracks the lifecycle of a bound approval proposal.
type ProposalStatus string

const (
	StatusPending  ProposalStatus = "pending"
	StatusApproved ProposalStatus = "approved"
	StatusDenied   ProposalStatus = "denied"
	StatusClaimed  ProposalStatus = "claimed"
	StatusExpired  ProposalStatus = "expired"
	StatusRevoked  ProposalStatus = "revoked"
)

// DefaultProposalTTL is the validity window for newly created approval proposals.
const DefaultProposalTTL = 4 * time.Hour

var (
	ErrInvalidProposal        = errors.New("invalid approval proposal")
	ErrInvalidDecision        = errors.New("decision must be approve or deny")
	ErrProposalNotFound       = errors.New("approval proposal not found")
	ErrProposalExpired        = errors.New("approval proposal expired")
	ErrProposalAlreadyDecided = errors.New("approval proposal already decided")
	ErrProposalAlreadyClaimed = errors.New("approval proposal already claimed")
	ErrProposalPending        = errors.New("approval proposal is still pending")
	ErrProposalDenied         = errors.New("approval proposal was denied")
	ErrProposalRevoked        = errors.New("approval proposal was revoked")
	ErrBindingMismatch        = errors.New("approval proposal binding mismatch")
)

var validRequestID = regexp.MustCompile(`^apr_[0-9a-f]{24}$`)

// Proposal is a durable, hash-bound approval request for a single tool invocation.
type Proposal struct {
	RequestID    string         `json:"request_id"`
	SessionID    string         `json:"session_id"`
	ToolName     string         `json:"tool_name"`
	ArgsSHA256   string         `json:"args_sha256"`
	SchemaSHA256 string         `json:"schema_sha256"`
	Reason       string         `json:"reason,omitempty"`
	Status       ProposalStatus `json:"status"`
	Decision     string         `json:"decision,omitempty"`
	Note         string         `json:"note,omitempty"`
	CreatedAt    string         `json:"created_at"`
	ExpiresAt    string         `json:"expires_at"`
	DecidedAt    string         `json:"decided_at,omitempty"`
	ClaimedAt    string         `json:"claimed_at,omitempty"`
}

var readOnlyTools = map[string]struct{}{
	"read_file":               {},
	"read_multiple_files":     {},
	"list_directory":          {},
	"get_file_info":           {},
	"start_search":            {},
	"get_more_search_results": {},
	"list_searches":           {},
	"stop_search":             {},
	"list_processes":          {},
	"read_process_output":     {},
	"list_sessions":           {},
	"get_config":              {},
	"get_usage_stats":         {},
	"get_recent_tool_calls":   {},
	"auth_status":             {},
	"docx_read":               {},
	"excel_read_sheet":        {},
	"excel_list_sheets":       {},
	"pdf_extract_text":        {},
	"query_symbols":           {},
	"trace_call_path":         {},
	"get_architecture":        {},
	"assess_impact":           {},
	"correlate_error":         {},
	"capabilities_list":       {},
	"capabilities_search":     {},
	"mcp_servers_list":        {},
	"skills_find":             {},
	"skills_read":             {},
	"xerj_def":                {},
	"xerj_search":             {},
	"xerj_code_search":        {},
	"xerj_semantic_search":    {},
	"xerj_vector_search":      {},
	"xerj_hybrid_search":      {},
	"xerj_memory_recall":      {},
	"xerj_map":                {},
	"session_status":          {},
	"session_ledger":          {},
	"session_recall":          {},
	"session_events":          {},
	"ledger":                  {},
	"recall":                  {},
	"status":                  {},
	"search":                  {},
	"list":                    {},
	"read":                    {},
	"approval_list":           {},
	"approval_status":         {},
}

var workspaceWriteTools = map[string]struct{}{
	"write_file":       {},
	"edit_block":       {},
	"create_directory": {},
	"move_file":        {},
	"copy_file":        {},
	"transfer_file":    {},
	"docx_edit":        {},
	"excel_edit_range": {},
	"manage_adr":       {},
	"delete_file":      {},
}

var workspaceIndexTools = map[string]struct{}{
	"index_codebase":     {},
	"code_graph_refresh": {},
	"xerj_autoindex":     {},
}

var shellTools = map[string]struct{}{
	"start_process":         {},
	"interact_with_process": {},
	"execute_command":       {},
	"run_command":           {},
	"shell":                 {},
	"bash":                  {},
}

var extReadOnlyVerbs = map[string]struct{}{
	"get": {}, "list": {}, "read": {}, "search": {}, "find": {},
	"fetch": {}, "describe": {}, "inspect": {}, "status": {}, "info": {},
	"query": {}, "lookup": {}, "view": {}, "show": {}, "count": {},
	"check": {}, "verify": {}, "exists": {}, "ping": {}, "health": {},
}

var extMutatingVerbs = map[string]struct{}{
	"create": {}, "update": {}, "delete": {}, "remove": {}, "write": {},
	"edit": {}, "put": {}, "post": {}, "patch": {}, "send": {},
	"execute": {}, "exec": {}, "run": {}, "drop": {}, "truncate": {},
	"destroy": {}, "push": {}, "deploy": {}, "publish": {}, "merge": {},
	"transfer": {}, "overwrite": {}, "set": {}, "add": {}, "insert": {},
	"modify": {}, "revoke": {}, "grant": {}, "approve": {}, "kill": {},
	"terminate": {}, "reset": {}, "chmod": {}, "chown": {},
}

var destructiveShellPatterns = []*regexp.Regexp{
	// rm with recursive + force flag combinations
	regexp.MustCompile(`(?i)\brm\b[^;&|\n]*(-[a-z]*r[a-z]*f|-[a-z]*f[a-z]*r|(-[a-z]*r\b|--recursive)\s+.*(-[a-z]*f\b|--force)|(-[a-z]*f\b|--force)\s+.*(-[a-z]*r\b|--recursive))`),
	// git push --force / --force-with-lease / -f / +ref
	regexp.MustCompile(`(?i)\bgit\s+push\b[^;&|\n]*(\s--force(-with-lease)?\b|\s-f\b|\s\+[a-z0-9_./-]+)`),
	// sudo invocation
	regexp.MustCompile(`(?i)(^|[;&|\s(])sudo\b`),
	// mkfs / filesystem formatting
	regexp.MustCompile(`(?i)(^|[;&|\s(])mkfs(\.[a-z0-9]+)?\b`),
	// dd low-level disk write/read
	regexp.MustCompile(`(?i)(^|[;&|\s(])dd\b[^;&|\n]*\b(if|of|bs|count)=`),
	// system power commands
	regexp.MustCompile(`(?i)(^|[;&|\n(]|\|\||&&)\s*(shutdown|reboot|poweroff|halt)\b`),
	// recursive world-writable chmod
	regexp.MustCompile(`(?i)\bchmod\b[^;&|\n]*(-[a-z]*r\b|--recursive)[^;&|\n]*\b0?777\b`),
	// fork bomb
	regexp.MustCompile(`:\(\)\s*\{`),
}

var pathArgKeys = []string{
	"path", "file_path", "filepath", "source", "destination",
	"dest", "target", "src", "dst", "directory", "dir",
}

// ClassifyAction determines whether a tool call is read-only, a workspace-scoped
// mutation (auto-approved by default), or requires explicit user approval.
func ClassifyAction(toolName string, argsJSON []byte, allowedDirs []string) ActionClass {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if name == "" {
		return ClassRequiresApproval
	}

	// External MCP tools are fail-closed: mutating or ambiguous names require approval.
	if strings.HasPrefix(name, "ext_") {
		return classifyExternalTool(name)
	}

	if _, ok := readOnlyTools[name]; ok {
		return ClassReadOnly
	}

	var args map[string]interface{}
	if len(argsJSON) > 0 {
		_ = json.Unmarshal(argsJSON, &args)
	}

	// Explicit overwrite transfers always require approval.
	if isOverwriteTransfer(name, args) {
		return ClassRequiresApproval
	}

	if _, ok := shellTools[name]; ok {
		return classifyShellTool(args, argsJSON, allowedDirs)
	}

	if _, ok := workspaceWriteTools[name]; ok {
		return classifyWorkspacePaths(args, allowedDirs)
	}

	if _, ok := workspaceIndexTools[name]; ok {
		paths := extractPaths(args)
		if len(paths) == 0 {
			return ClassMutatingWorkspace
		}
		if allPathsWithinAllowed(paths, allowedDirs) {
			return ClassMutatingWorkspace
		}
		return ClassRequiresApproval
	}

	if name == "kill_process" || name == "force_terminate" {
		return ClassMutatingWorkspace
	}

	// Fail closed for config changes, auth_login, and unrecognized tools.
	return ClassRequiresApproval
}

func classifyExternalTool(name string) ActionClass {
	trimmed := strings.TrimPrefix(name, "ext_")
	tokens := strings.FieldsFunc(trimmed, func(r rune) bool {
		return r == '_' || r == '-' || r == '.' || r == ':'
	})
	if len(tokens) == 0 {
		return ClassRequiresApproval
	}
	hasRead := false
	for _, tok := range tokens {
		if _, mut := extMutatingVerbs[tok]; mut {
			return ClassRequiresApproval
		}
		if _, rd := extReadOnlyVerbs[tok]; rd {
			hasRead = true
		}
	}
	if hasRead {
		return ClassReadOnly
	}
	return ClassRequiresApproval
}

func isOverwriteTransfer(name string, args map[string]interface{}) bool {
	if args == nil {
		return false
	}
	if ov, ok := args["overwrite"].(bool); ok && ov {
		return true
	}
	if strings.Contains(name, "transfer") || strings.Contains(name, "move") ||
		strings.Contains(name, "copy") || strings.Contains(name, "upload") ||
		strings.Contains(name, "download") {
		if mode, ok := args["mode"].(string); ok && strings.EqualFold(strings.TrimSpace(mode), "overwrite") {
			return true
		}
	}
	return false
}

func classifyShellTool(args map[string]interface{}, rawArgs []byte, allowedDirs []string) ActionClass {
	cmdText := extractCommandText(args, rawArgs)
	for _, pat := range destructiveShellPatterns {
		if pat.MatchString(cmdText) {
			return ClassRequiresApproval
		}
	}
	if args != nil {
		for _, key := range []string{"cwd", "working_dir", "working_directory", "dir"} {
			if raw, ok := args[key].(string); ok && strings.TrimSpace(raw) != "" {
				if len(allowedDirs) == 0 || !isPathWithinAllowed(raw, allowedDirs) {
					return ClassRequiresApproval
				}
			}
		}
	}
	return ClassMutatingWorkspace
}

func extractCommandText(args map[string]interface{}, rawArgs []byte) string {
	if args == nil {
		return string(rawArgs)
	}
	var parts []string
	for _, key := range []string{"command", "cmd", "input", "script"} {
		if s, ok := args[key].(string); ok && s != "" {
			parts = append(parts, s)
		}
	}
	if arr, ok := args["args"].([]interface{}); ok {
		for _, item := range arr {
			if s, ok := item.(string); ok && s != "" {
				parts = append(parts, s)
			}
		}
	}
	if len(parts) == 0 {
		return string(rawArgs)
	}
	return strings.Join(parts, " ")
}

func classifyWorkspacePaths(args map[string]interface{}, allowedDirs []string) ActionClass {
	paths := extractPaths(args)
	if len(paths) == 0 || len(allowedDirs) == 0 {
		return ClassRequiresApproval
	}
	if !allPathsWithinAllowed(paths, allowedDirs) {
		return ClassRequiresApproval
	}
	return ClassMutatingWorkspace
}

func extractPaths(args map[string]interface{}) []string {
	if args == nil {
		return nil
	}
	var paths []string
	for _, key := range pathArgKeys {
		if raw, ok := args[key].(string); ok && strings.TrimSpace(raw) != "" {
			paths = append(paths, strings.TrimSpace(raw))
		}
	}
	return paths
}

func allPathsWithinAllowed(paths, allowedDirs []string) bool {
	if len(allowedDirs) == 0 || len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		if !isPathWithinAllowed(p, allowedDirs) {
			return false
		}
	}
	return true
}

func isPathWithinAllowed(target string, allowedDirs []string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, dir := range allowedDirs {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		absDir, err := filepath.Abs(dir)
		if err != nil {
			continue
		}
		resolvedDir := resolveWithNearestAncestor(absDir)

		var candidate string
		if filepath.IsAbs(target) {
			candidate = filepath.Clean(target)
		} else {
			candidate = filepath.Join(absDir, target)
		}
		resolvedTarget := resolveWithNearestAncestor(candidate)

		rel, err := filepath.Rel(resolvedDir, resolvedTarget)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))) {
			return true
		}
	}
	return false
}

// resolveWithNearestAncestor follows symlinks on the longest existing path
// prefix so symlink escapes cannot bypass allowedDirs checks.
func resolveWithNearestAncestor(p string) string {
	cleaned := filepath.Clean(p)
	var tail []string
	cur := cleaned
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// Broker manages durable, hash-bound approval proposals under baseDir.
type Broker struct {
	baseDir    string
	ttl        time.Duration
	now        func() time.Time
	mu         sync.Mutex
	proposals  map[string]*Proposal
	OnProposal func(p *Proposal)
}

// NewBroker initializes a file-backed approval broker under baseDir (defaults to ~/.a2m/approvals).
func NewBroker(baseDir string) (*Broker, error) {
	if strings.TrimSpace(baseDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory: %w", err)
		}
		baseDir = filepath.Join(home, ".a2m", "approvals")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create approvals dir: %w", err)
	}
	_ = os.Chmod(baseDir, 0o700)

	b := &Broker{
		baseDir:   baseDir,
		ttl:       DefaultProposalTTL,
		now:       time.Now,
		proposals: make(map[string]*Proposal),
	}
	if err := b.loadExisting(); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Broker) loadExisting() error {
	entries, err := os.ReadDir(b.baseDir)
	if err != nil {
		return fmt.Errorf("read approvals dir: %w", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".json")
		if !validRequestID.MatchString(id) {
			continue
		}
		path := filepath.Join(b.baseDir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var p Proposal
		if json.Unmarshal(data, &p) != nil || p.RequestID != id {
			continue
		}
		b.proposals[p.RequestID] = &p
	}
	return nil
}

// Propose creates and atomically persists a new hash-bound approval proposal.
func (b *Broker) Propose(sessionID, toolName string, argsJSON, schemaJSON []byte, reason string) (*Proposal, error) {
	sessionID = strings.TrimSpace(sessionID)
	toolName = strings.TrimSpace(toolName)
	if sessionID == "" || toolName == "" {
		return nil, fmt.Errorf("%w: session_id and tool_name are required", ErrInvalidProposal)
	}
	id, err := newRequestID()
	if err != nil {
		return nil, err
	}

	now := b.now().UTC()
	p := &Proposal{
		RequestID:    id,
		SessionID:    sessionID,
		ToolName:     toolName,
		ArgsSHA256:   sha256Hex(argsJSON),
		SchemaSHA256: sha256Hex(schemaJSON),
		Reason:       strings.TrimSpace(reason),
		Status:       StatusPending,
		CreatedAt:    now.Format(time.RFC3339Nano),
		ExpiresAt:    now.Add(b.ttl).Format(time.RFC3339Nano),
	}

	b.mu.Lock()
	if err := b.saveLocked(p); err != nil {
		b.mu.Unlock()
		return nil, err
	}
	b.proposals[p.RequestID] = p
	cb := b.OnProposal
	snapshot := cloneProposal(p)
	b.mu.Unlock()

	if cb != nil {
		cb(snapshot)
	}
	return cloneProposal(p), nil
}

// Respond records an approve or deny decision for a pending, unexpired proposal.
func (b *Broker) Respond(requestID, decision, note string) (*Proposal, error) {
	requestID = strings.TrimSpace(requestID)
	decision = strings.ToLower(strings.TrimSpace(decision))
	if decision != "approve" && decision != "deny" {
		return nil, ErrInvalidDecision
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	p, ok := b.proposals[requestID]
	if !ok {
		return nil, ErrProposalNotFound
	}
	if p.Status != StatusPending {
		return nil, fmt.Errorf("%w: status is %s", ErrProposalAlreadyDecided, p.Status)
	}

	now := b.now().UTC()
	if isExpired(p, now) {
		prev := *p
		p.Status = StatusExpired
		p.DecidedAt = now.Format(time.RFC3339Nano)
		if err := b.saveLocked(p); err != nil {
			*p = prev
			return nil, err
		}
		return nil, ErrProposalExpired
	}

	prev := *p
	if decision == "approve" {
		p.Status = StatusApproved
	} else {
		p.Status = StatusDenied
	}
	p.Decision = decision
	p.Note = strings.TrimSpace(note)
	p.DecidedAt = now.Format(time.RFC3339Nano)
	if err := b.saveLocked(p); err != nil {
		*p = prev
		return nil, err
	}
	return cloneProposal(p), nil
}

// ClaimApproved atomically consumes an approved proposal at most once after
// verifying exact session, tool, args hash, schema hash, and non-expiry.
func (b *Broker) ClaimApproved(requestID, sessionID, toolName string, argsJSON, schemaJSON []byte) error {
	requestID = strings.TrimSpace(requestID)

	b.mu.Lock()
	defer b.mu.Unlock()

	p, ok := b.proposals[requestID]
	if !ok {
		return ErrProposalNotFound
	}
	switch p.Status {
	case StatusApproved:
	case StatusClaimed:
		return ErrProposalAlreadyClaimed
	case StatusPending:
		return ErrProposalPending
	case StatusDenied:
		return ErrProposalDenied
	case StatusRevoked:
		return ErrProposalRevoked
	case StatusExpired:
		return ErrProposalExpired
	default:
		return fmt.Errorf("%w: unexpected status %s", ErrInvalidProposal, p.Status)
	}

	now := b.now().UTC()
	if isExpired(p, now) {
		prev := *p
		p.Status = StatusExpired
		if err := b.saveLocked(p); err != nil {
			*p = prev
			return err
		}
		return ErrProposalExpired
	}

	if p.SessionID != strings.TrimSpace(sessionID) {
		return fmt.Errorf("%w: session_id mismatch", ErrBindingMismatch)
	}
	if p.ToolName != strings.TrimSpace(toolName) {
		return fmt.Errorf("%w: tool_name mismatch", ErrBindingMismatch)
	}
	if !digestEqual(p.ArgsSHA256, sha256Hex(argsJSON)) {
		return fmt.Errorf("%w: args_sha256 mismatch", ErrBindingMismatch)
	}
	if !digestEqual(p.SchemaSHA256, sha256Hex(schemaJSON)) {
		return fmt.Errorf("%w: schema_sha256 mismatch", ErrBindingMismatch)
	}

	prev := *p
	p.Status = StatusClaimed
	p.ClaimedAt = now.Format(time.RFC3339Nano)
	if err := b.saveLocked(p); err != nil {
		*p = prev
		return err
	}
	return nil
}

// Get returns a snapshot of a single proposal by request ID.
func (b *Broker) Get(requestID string) (*Proposal, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	p, ok := b.proposals[strings.TrimSpace(requestID)]
	if !ok {
		return nil, ErrProposalNotFound
	}
	if p.Status == StatusPending || p.Status == StatusApproved {
		if isExpired(p, b.now().UTC()) {
			p.Status = StatusExpired
			_ = b.saveLocked(p)
		}
	}
	return cloneProposal(p), nil
}

// ListPending returns unexpired pending proposals, filtered by sessionID if non-empty.
func (b *Broker) ListPending(sessionID string) []*Proposal {
	sessionID = strings.TrimSpace(sessionID)

	b.mu.Lock()
	defer b.mu.Unlock()

	now := b.now().UTC()
	var out []*Proposal
	for _, p := range b.proposals {
		if p.Status != StatusPending {
			continue
		}
		if isExpired(p, now) {
			p.Status = StatusExpired
			_ = b.saveLocked(p)
			continue
		}
		if sessionID != "" && p.SessionID != sessionID {
			continue
		}
		out = append(out, cloneProposal(p))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].RequestID < out[j].RequestID
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	return out
}

// PendingCount returns the count of unexpired pending proposals, filtered by sessionID if non-empty.
func (b *Broker) PendingCount(sessionID string) int {
	return len(b.ListPending(sessionID))
}

// RevokeSession revokes all pending and unclaimed approved proposals for sessionID.
func (b *Broker) RevokeSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	nowStr := b.now().UTC().Format(time.RFC3339Nano)
	for _, p := range b.proposals {
		if p.SessionID != sessionID {
			continue
		}
		if p.Status != StatusPending && p.Status != StatusApproved {
			continue
		}
		p.Status = StatusRevoked
		if p.DecidedAt == "" {
			p.DecidedAt = nowStr
		}
		if p.Note == "" {
			p.Note = "session revoked"
		}
		_ = b.saveLocked(p)
	}
}

func (b *Broker) saveLocked(p *Proposal) error {
	if !validRequestID.MatchString(p.RequestID) {
		return fmt.Errorf("%w: invalid request id", ErrInvalidProposal)
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal proposal: %w", err)
	}
	target := filepath.Join(b.baseDir, p.RequestID+".json")
	return atomicWriteFile(target, data, 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}

func newRequestID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate request id: %w", err)
	}
	return "apr_" + hex.EncodeToString(raw[:]), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func digestEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func isExpired(p *Proposal, now time.Time) bool {
	exp, err := time.Parse(time.RFC3339Nano, p.ExpiresAt)
	if err != nil {
		exp, err = time.Parse(time.RFC3339, p.ExpiresAt)
		if err != nil {
			return true
		}
	}
	return !now.Before(exp)
}

func cloneProposal(p *Proposal) *Proposal {
	cp := *p
	return &cp
}
