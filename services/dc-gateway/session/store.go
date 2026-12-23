package session

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status represents the durable lifecycle state of an A2M coding session.
type Status string

const (
	StatusPlanning      Status = "planning"
	StatusRunning       Status = "running"
	StatusPausing       Status = "pausing"
	StatusPaused        Status = "paused"
	StatusAwaitingInput Status = "awaiting_input"
	StatusInterrupted   Status = "interrupted"
	StatusSucceeded     Status = "succeeded"
	StatusFailed        Status = "failed"
	StatusStopped       Status = "stopped"
)

func (s Status) IsTerminal() bool {
	return s == StatusSucceeded || s == StatusFailed || s == StatusStopped
}

// Step records one logical unit of work in a coding session.
type Step struct {
	ID              string   `json:"step_id"`
	Description     string   `json:"description"`
	Profile         string   `json:"profile,omitempty"`
	Dependencies    []string `json:"dependencies,omitempty"`
	SkillsAssigned  []string `json:"skills_assigned,omitempty"`
	Status          string   `json:"status"` // pending | running | completed | failed | interrupted
	StateLeft       string   `json:"state_left,omitempty"`
	VerifiedFacts   []string `json:"verified_facts,omitempty"`
	EvidenceIDs     []string `json:"evidence_ids,omitempty"`
	UncertainCallID string   `json:"uncertain_call_id,omitempty"`
	Error           string   `json:"error,omitempty"`
	UpdatedAt       string   `json:"updated_at"`
}

// Observation is a redacted, numbered record of a tool execution saved on disk.
type Observation struct {
	ID            string `json:"obs_id"`
	SessionID     string `json:"session_id"`
	StepID        string `json:"step_id,omitempty"`
	Seq           int64  `json:"seq"`
	ToolName      string `json:"tool_name"`
	ArgsRedacted  string `json:"args_redacted,omitempty"`
	ResultPreview string `json:"result_preview"`
	ArtifactFile  string `json:"artifact_file"`
	IsMutating    bool   `json:"is_mutating"`
	Success       bool   `json:"success"`
	CreatedAt     string `json:"created_at"`
}

// Event is an append-only monotonic audit record in events.jsonl.
type Event struct {
	Seq       int64                  `json:"seq"`
	SessionID string                 `json:"session_id"`
	Kind      string                 `json:"kind"`
	Payload   map[string]interface{} `json:"payload,omitempty"`
	Timestamp string                 `json:"timestamp"`
}

// Handoff captures NOCA's 5-section structured context-compaction snapshot.
type Handoff struct {
	ID                      string   `json:"handoff_id"`
	SeqEnd                  int64    `json:"seq_end"`
	ObjectiveAndConstraints string   `json:"objective_and_constraints"`
	VerifiedProgress        string   `json:"verified_progress"`
	WorkingState            string   `json:"working_state"`
	UnresolvedDetails       string   `json:"unresolved_details"`
	RemainingWork           string   `json:"remaining_work"`
	ArchiveRefs             []string `json:"archive_refs,omitempty"`
	CreatedAt               string   `json:"created_at"`
}

// Requirement is a declared acceptance criterion checked at session_complete.
type Requirement struct {
	ID          string   `json:"id"`
	Description string   `json:"description"`
	Status      string   `json:"status"` // pending | satisfied | unmet | unknown
	EvidenceIDs []string `json:"evidence_ids,omitempty"`
}

// Session is the durable root record for a long-running agentic coding session.
type Session struct {
	ID                string        `json:"session_id"`
	Title             string        `json:"title"`
	Workspace         string        `json:"workspace,omitempty"`
	Status            Status        `json:"status"`
	OwnerPID          int           `json:"owner_pid"`
	ConfigFingerprint string        `json:"config_fingerprint"`
	ApproveAll        bool          `json:"approve_all"`
	NextSeq           int64         `json:"next_seq"`
	NextObsNum        int64         `json:"next_obs_num"`
	Steps             []Step        `json:"steps,omitempty"`
	Observations      []Observation `json:"observations,omitempty"`
	Handoffs          []Handoff     `json:"handoffs,omitempty"`
	Requirements      []Requirement `json:"requirements,omitempty"`
	PendingMessages   []string      `json:"pending_messages,omitempty"`
	CreatedAt         string        `json:"created_at"`
	UpdatedAt         string        `json:"updated_at"`
}

// Store manages durable, atomic file-backed coding sessions under baseDir.
type Store struct {
	baseDir string
	ownerID int
	mu      sync.Mutex
}

func DefaultBaseDir() string {
	if custom := strings.TrimSpace(os.Getenv("A2M_SESSIONS_DIR")); custom != "" {
		return custom
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(os.TempDir(), "a2m-sessions")
	}
	return filepath.Join(home, ".a2m", "sessions")
}

func NewStore(baseDir string) (*Store, error) {
	if baseDir == "" {
		baseDir = DefaultBaseDir()
	}
	if err := os.MkdirAll(baseDir, 0700); err != nil {
		return nil, fmt.Errorf("create session store dir: %w", err)
	}
	s := &Store{
		baseDir: baseDir,
		ownerID: os.Getpid(),
	}
	_ = s.ReconcileOrphans()
	return s, nil
}

var validSessionID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

func sanitizeID(id string) error {
	if !validSessionID.MatchString(id) {
		return fmt.Errorf("invalid session_id %q (must match ^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$)", id)
	}
	return nil
}

func randomID(prefix string) string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return prefix + "_" + hex.EncodeToString(b)
}

func computeFingerprint(workspace string) string {
	h := sha256.New()
	_, _ = h.Write([]byte("a2m-v2|"))
	_, _ = h.Write([]byte(workspace))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func (s *Store) sessionDir(id string) string {
	return filepath.Join(s.baseDir, id)
}

func (s *Store) sessionFile(id string) string {
	return filepath.Join(s.sessionDir(id), "session.json")
}

func (s *Store) eventsFile(id string) string {
	return filepath.Join(s.sessionDir(id), "events.jsonl")
}

func (s *Store) artifactsDir(id string) string {
	return filepath.Join(s.sessionDir(id), "artifacts")
}

func atomicWriteJSON(path string, v interface{}) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp." + randomID("w")
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Store) loadLocked(id string) (*Session, error) {
	if err := sanitizeID(id); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(s.sessionFile(id))
	if err != nil {
		return nil, fmt.Errorf("session %q not found: %w", id, err)
	}
	var sess Session
	if err := json.Unmarshal(data, &sess); err != nil {
		return nil, fmt.Errorf("corrupt session %q: %w", id, err)
	}
	return &sess, nil
}

func (s *Store) saveLocked(sess *Session) error {
	sess.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	return atomicWriteJSON(s.sessionFile(sess.ID), sess)
}

func (s *Store) appendEventLocked(sess *Session, kind string, payload map[string]interface{}) (Event, error) {
	sess.NextSeq++
	ev := Event{
		Seq:       sess.NextSeq,
		SessionID: sess.ID,
		Kind:      kind,
		Payload:   RedactMap(payload),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return ev, err
	}
	f, err := os.OpenFile(s.eventsFile(sess.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return ev, err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return ev, err
	}
	_ = f.Sync()
	return ev, nil
}

// ReconcileOrphans marks any sessions left running by a dead gateway process as interrupted
// and revokes session-level pre-approvals (matching NOCA crash recovery semantics).
func (s *Store) ReconcileOrphans() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		sess, err := s.loadLocked(entry.Name())
		if err != nil {
			continue
		}
		if (sess.Status == StatusRunning || sess.Status == StatusPlanning) && sess.OwnerPID != s.ownerID {
			sess.Status = StatusInterrupted
			sess.ApproveAll = false
			_, _ = s.appendEventLocked(sess, "session_interrupted", map[string]interface{}{
				"reason":        "gateway_restart_reconciliation",
				"previous_pid":  sess.OwnerPID,
				"reconciled_by": s.ownerID,
			})
			_ = s.saveLocked(sess)
		}
	}
	return nil
}

// Start creates and persists a new coding session.
func (s *Store) Start(id, title, workspace string, requirements []string, approveAll bool) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if strings.TrimSpace(id) == "" {
		id = randomID("sess")
	}
	if err := sanitizeID(id); err != nil {
		return nil, err
	}
	if _, err := os.Stat(s.sessionFile(id)); err == nil {
		return nil, fmt.Errorf("session %q already exists; use session_resume instead", id)
	}
	if err := os.MkdirAll(s.artifactsDir(id), 0700); err != nil {
		return nil, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	reqs := make([]Requirement, 0, len(requirements))
	for i, r := range requirements {
		r = strings.TrimSpace(r)
		if r == "" {
			continue
		}
		reqs = append(reqs, Requirement{
			ID:          fmt.Sprintf("req_%d", i+1),
			Description: r,
			Status:      "pending",
		})
	}

	sess := &Session{
		ID:                id,
		Title:             title,
		Workspace:         workspace,
		Status:            StatusRunning,
		OwnerPID:          s.ownerID,
		ConfigFingerprint: computeFingerprint(workspace),
		ApproveAll:        approveAll,
		Requirements:      reqs,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	if _, err := s.appendEventLocked(sess, "session_started", map[string]interface{}{
		"title":       title,
		"workspace":   workspace,
		"approve_all": approveAll,
	}); err != nil {
		return nil, err
	}
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// Get returns a copy of a persisted session.
func (s *Store) Get(id string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked(id)
}

// List returns summaries of all stored sessions sorted by most recently updated.
func (s *Store) List() ([]*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.baseDir)
	if err != nil {
		return nil, err
	}
	var out []*Session
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if sess, err := s.loadLocked(entry.Name()); err == nil {
			out = append(out, sess)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	return out, nil
}

var allowedTransitions = map[Status]map[Status]bool{
	StatusPlanning:      {StatusRunning: true, StatusPausing: true, StatusPaused: true, StatusAwaitingInput: true, StatusInterrupted: true, StatusFailed: true, StatusStopped: true},
	StatusRunning:       {StatusPlanning: true, StatusPausing: true, StatusPaused: true, StatusAwaitingInput: true, StatusInterrupted: true, StatusSucceeded: true, StatusFailed: true, StatusStopped: true},
	StatusPausing:       {StatusPaused: true, StatusAwaitingInput: true, StatusStopped: true},
	StatusPaused:        {StatusRunning: true, StatusStopped: true},
	StatusAwaitingInput: {StatusRunning: true, StatusStopped: true},
	StatusInterrupted:   {StatusRunning: true, StatusPlanning: true, StatusAwaitingInput: true, StatusStopped: true},
}

// Transition moves a session between validated lifecycle states.
func (s *Store) Transition(id string, target Status, reason string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if sess.Status.IsTerminal() {
		return nil, fmt.Errorf("cannot transition terminal session %q from %s to %s", id, sess.Status, target)
	}
	if sess.Status != target && !allowedTransitions[sess.Status][target] {
		return nil, fmt.Errorf("illegal session transition %s -> %s", sess.Status, target)
	}
	prev := sess.Status
	sess.Status = target
	if target == StatusRunning {
		sess.OwnerPID = s.ownerID
	}
	_, _ = s.appendEventLocked(sess, "state_transition", map[string]interface{}{
		"from":   prev,
		"to":     target,
		"reason": reason,
	})
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// InjectMessage queues a human instruction into a running/paused session.
func (s *Store) InjectMessage(id, message string) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if sess.Status.IsTerminal() {
		return nil, fmt.Errorf("cannot inject into terminal session %q (%s)", id, sess.Status)
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, fmt.Errorf("message must not be empty")
	}
	sess.PendingMessages = append(sess.PendingMessages, message)
	_, _ = s.appendEventLocked(sess, "human_injected", map[string]interface{}{
		"message": message,
	})
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// DrainInjectedMessages returns and clears any queued human messages for a session.
func (s *Store) DrainInjectedMessages(id string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if len(sess.PendingMessages) == 0 {
		return nil, nil
	}
	msgs := make([]string, len(sess.PendingMessages))
	copy(msgs, sess.PendingMessages)
	sess.PendingMessages = nil
	_ = s.saveLocked(sess)
	return msgs, nil
}

// RecordObservation persists a redacted tool execution output to disk and appends an audit event.
func (s *Store) RecordObservation(id, stepID, toolName, argsJSON, fullOutput string, isMutating, success bool) (*Observation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	sess.NextObsNum++
	obsID := fmt.Sprintf("obs_%04d", sess.NextObsNum)

	redactedArgs := RedactString(argsJSON)
	redactedOut := RedactString(fullOutput)

	artifactName := obsID + ".txt"
	artifactPath := filepath.Join(s.artifactsDir(id), artifactName)
	if err := os.WriteFile(artifactPath, []byte(redactedOut), 0600); err != nil {
		return nil, fmt.Errorf("write observation artifact: %w", err)
	}

	preview := redactedOut
	if len(preview) > BriefChars {
		preview = preview[:BriefChars] + fmt.Sprintf("... [%d more chars]", len(redactedOut)-BriefChars)
	}

	ev, err := s.appendEventLocked(sess, "tool_observation", map[string]interface{}{
		"obs_id":      obsID,
		"step_id":     stepID,
		"tool_name":   toolName,
		"is_mutating": isMutating,
		"success":     success,
	})
	if err != nil {
		return nil, err
	}

	obs := Observation{
		ID:            obsID,
		SessionID:     id,
		StepID:        stepID,
		Seq:           ev.Seq,
		ToolName:      toolName,
		ArgsRedacted:  truncate(redactedArgs, 200),
		ResultPreview: preview,
		ArtifactFile:  artifactName,
		IsMutating:    isMutating,
		Success:       success,
		CreatedAt:     ev.Timestamp,
	}
	sess.Observations = append(sess.Observations, obs)
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return &obs, nil
}

// UpsertStep records or updates a step checkpoint (state_left, verified_facts, evidence_ids).
func (s *Store) UpsertStep(id string, step Step) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(step.ID) == "" {
		step.ID = fmt.Sprintf("step_%d", len(sess.Steps)+1)
	}
	if step.Status == "" {
		step.Status = "completed"
	}
	step.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	replaced := false
	for i := range sess.Steps {
		if sess.Steps[i].ID == step.ID {
			sess.Steps[i] = step
			replaced = true
			break
		}
	}
	if !replaced {
		sess.Steps = append(sess.Steps, step)
	}

	_, _ = s.appendEventLocked(sess, "step_checkpoint", map[string]interface{}{
		"step_id":      step.ID,
		"status":       step.Status,
		"evidence_ids": step.EvidenceIDs,
	})
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}

// Events returns monotonic audit events with seq > afterSeq in ascending order.
func (s *Store) Events(id string, afterSeq int64, limit int) ([]Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := sanitizeID(id); err != nil {
		return nil, err
	}
	f, err := os.Open(s.eventsFile(id))
	if err != nil {
		if os.IsNotExist(err) {
			return []Event{}, nil
		}
		return nil, err
	}
	defer f.Close()

	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	var out []Event
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 2*1024*1024)
	for scanner.Scan() {
		var ev Event
		if json.Unmarshal(scanner.Bytes(), &ev) != nil {
			continue
		}
		if ev.Seq > afterSeq {
			out = append(out, ev)
			if len(out) >= limit {
				break
			}
		}
	}
	return out, nil
}
