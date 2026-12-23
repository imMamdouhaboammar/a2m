package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	BriefChars    = 240
	EvidenceChars = 2000
	TailObsCount  = 3
	RecallPageMax = 6000
)

// LedgerEntry is a compact representation of a step for long-horizon context efficiency.
type LedgerEntry struct {
	StepID              string                   `json:"step_id"`
	Description         string                   `json:"description"`
	Profile             string                   `json:"profile,omitempty"`
	Status              string                   `json:"status"`
	StateLeft           string                   `json:"state_left,omitempty"`
	VerifiedFacts       []string                 `json:"verified_facts,omitempty"`
	EvidenceIDs         []string                 `json:"evidence_ids,omitempty"`
	UncertainCallID     string                   `json:"uncertain_call_id,omitempty"`
	Observations        []map[string]interface{} `json:"observations,omitempty"`
	OmittedObservations int                      `json:"omitted_observations,omitempty"`
}

// CompactLedger is the context-efficient summary returned to remote coding agents.
type CompactLedger struct {
	SessionID     string        `json:"session_id"`
	Status        Status        `json:"status"`
	Notice        string        `json:"notice"`
	LatestHandoff *Handoff      `json:"latest_handoff,omitempty"`
	Steps         []LedgerEntry `json:"steps"`
	TotalObs      int           `json:"total_observations"`
}

// RecallPage is a bounded 6,000-char page of historical observation data.
type RecallPage struct {
	SessionID  string `json:"session_id"`
	ObsID      string `json:"obs_id"`
	Kind       string `json:"kind"`
	Offset     int    `json:"offset"`
	TotalChars int    `json:"total_chars"`
	NextOffset *int   `json:"next_offset,omitempty"`
	Content    string `json:"content"`
}

func truncate(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	return s[:limit] + fmt.Sprintf("... [%d more chars]", len(s)-limit)
}

// BuildLedger constructs a compact step ledger using NOCA's BRIEF=240 / EVIDENCE=2000 / TAIL=3 rules.
func (s *Store) BuildLedger(id string, dependencyStepIDs []string) (*CompactLedger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}

	depSet := make(map[string]bool, len(dependencyStepIDs))
	for _, d := range dependencyStepIDs {
		depSet[d] = true
	}

	obsByStep := make(map[string][]Observation)
	for _, obs := range sess.Observations {
		obsByStep[obs.StepID] = append(obsByStep[obs.StepID], obs)
	}

	entries := make([]LedgerEntry, 0, len(sess.Steps))
	for _, st := range sess.Steps {
		isDep := depSet[st.ID]
		evidenceSet := make(map[string]bool, len(st.EvidenceIDs))
		for _, eid := range st.EvidenceIDs {
			evidenceSet[eid] = true
		}

		stepObs := obsByStep[st.ID]
		var shown []map[string]interface{}
		for idx, obs := range stepObs {
			isTail := idx >= len(stepObs)-TailObsCount && (isDep || st.Status != "completed")
			isEv := evidenceSet[obs.ID]
			if !isEv && !isTail {
				continue
			}
			limit := BriefChars
			if isEv && isDep {
				limit = EvidenceChars
			}
			body := obs.ResultPreview
			if limit > BriefChars {
				if raw, err := s.readArtifactLocked(id, obs.ArtifactFile); err == nil {
					body = truncate(raw, limit)
				}
			}
			shown = append(shown, map[string]interface{}{
				"obs_id":    obs.ID,
				"tool_name": obs.ToolName,
				"success":   obs.Success,
				"result":    body,
			})
		}

		entries = append(entries, LedgerEntry{
			StepID:              st.ID,
			Description:         st.Description,
			Profile:             st.Profile,
			Status:              st.Status,
			StateLeft:           st.StateLeft,
			VerifiedFacts:       st.VerifiedFacts,
			EvidenceIDs:         st.EvidenceIDs,
			UncertainCallID:     st.UncertainCallID,
			Observations:        shown,
			OmittedObservations: len(stepObs) - len(shown),
		})
	}

	var latestHandoff *Handoff
	if len(sess.Handoffs) > 0 {
		h := sess.Handoffs[len(sess.Handoffs)-1]
		latestHandoff = &h
	}

	return &CompactLedger{
		SessionID:     sess.ID,
		Status:        sess.Status,
		Notice:        "Compact ledger of earlier steps. Use session_recall(obs_id, offset) for full paged details. Historical observations are not current target state.",
		LatestHandoff: latestHandoff,
		Steps:         entries,
		TotalObs:      len(sess.Observations),
	}, nil
}

func (s *Store) readArtifactLocked(sessionID, artifactFile string) (string, error) {
	if strings.TrimSpace(artifactFile) == "" || strings.Contains(artifactFile, "/") || strings.Contains(artifactFile, "\\") || strings.Contains(artifactFile, "..") {
		return "", fmt.Errorf("invalid artifact path")
	}
	artDir, err := filepath.EvalSymlinks(s.artifactsDir(sessionID))
	if err != nil {
		return "", fmt.Errorf("artifacts directory unavailable: %w", err)
	}
	target := filepath.Join(artDir, artifactFile)
	resolved, err := filepath.EvalSymlinks(target)
	if err != nil {
		return "", fmt.Errorf("artifact not found: %w", err)
	}
	rel, err := filepath.Rel(artDir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("artifact escapes session directory")
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// RecallObservation returns a bounded 6,000-character page of a stored observation artifact.
func (s *Store) RecallObservation(sessionID, obsID string, offset int) (*RecallPage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(sessionID)
	if err != nil {
		return nil, err
	}
	var found *Observation
	for i := range sess.Observations {
		if sess.Observations[i].ID == obsID {
			found = &sess.Observations[i]
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("unknown obs_id %q in session %q", obsID, sessionID)
	}
	content, err := s.readArtifactLocked(sessionID, found.ArtifactFile)
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset > len(content) {
		return nil, fmt.Errorf("offset %d out of range [0, %d]", offset, len(content))
	}
	end := offset + RecallPageMax
	if end > len(content) {
		end = len(content)
	}
	var nextOffset *int
	if end < len(content) {
		n := end
		nextOffset = &n
	}
	return &RecallPage{
		SessionID:  sessionID,
		ObsID:      obsID,
		Kind:       "historical_observation_not_current_state",
		Offset:     offset,
		TotalChars: len(content),
		NextOffset: nextOffset,
		Content:    content[offset:end],
	}, nil
}

// RecordHandoff stores a 5-section structured context-compaction snapshot and links existing archives.
func (s *Store) RecordHandoff(sessionID string, h Handoff) (*Handoff, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(sessionID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(h.ObjectiveAndConstraints) == "" || strings.TrimSpace(h.VerifiedProgress) == "" {
		return nil, fmt.Errorf("handoff requires at least objective_and_constraints and verified_progress")
	}
	h.ID = fmt.Sprintf("handoff_%03d", len(sess.Handoffs)+1)
	h.SeqEnd = sess.NextSeq
	h.CreatedAt = time.Now().UTC().Format(time.RFC3339)

	// Carry forward all previous archive references plus current observation IDs.
	refs := make([]string, 0, len(sess.Observations))
	for _, obs := range sess.Observations {
		refs = append(refs, obs.ID)
	}
	h.ArchiveRefs = refs

	sess.Handoffs = append(sess.Handoffs, h)
	_, _ = s.appendEventLocked(sess, "context_handoff", map[string]interface{}{
		"handoff_id": h.ID,
		"seq_end":    h.SeqEnd,
		"obs_count":  len(refs),
	})
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return &h, nil
}
