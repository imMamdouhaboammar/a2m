package session

import (
	"fmt"
	"regexp"
	"strings"
)

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer\s+)[a-zA-Z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)(authorization["']?\s*[:=]\s*["']?)[a-zA-Z0-9._~+/= -]{8,}`),
	regexp.MustCompile(`\b(sk-[a-zA-Z0-9_-]{16,})\b`),
	regexp.MustCompile(`\b(ghp_[a-zA-Z0-9]{20,}|github_pat_[a-zA-Z0-9_]{20,})\b`),
	regexp.MustCompile(`\b(nvapi-[a-zA-Z0-9_-]{16,})\b`),
	regexp.MustCompile(`\b(dc_sec_[a-zA-Z0-9_-]{8,})\b`),
	regexp.MustCompile(`(https?://[^/\s:@]+:)([^/\s@]+)(@)`),
}

// RedactString scrubs bearer tokens, API keys, and URL credentials from audit payloads.
func RedactString(in string) string {
	out := in
	for _, re := range secretPatterns {
		switch re.NumSubexp() {
		case 3:
			out = re.ReplaceAllString(out, "${1}[REDACTED]${3}")
		case 2:
			out = re.ReplaceAllString(out, "${1}[REDACTED]")
		default:
			out = re.ReplaceAllString(out, "[REDACTED]")
		}
	}
	return out
}

// RedactMap recursively redacts sensitive keys and values inside event payloads.
func RedactMap(in map[string]interface{}) map[string]interface{} {
	if in == nil {
		return nil
	}
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "password") || strings.Contains(lk, "api_key") || strings.Contains(lk, "authorization") {
			out[k] = "[REDACTED]"
			continue
		}
		switch val := v.(type) {
		case string:
			out[k] = RedactString(val)
		case map[string]interface{}:
			out[k] = RedactMap(val)
		default:
			out[k] = v
		}
	}
	return out
}

// CompletionAssessment is submitted to session_complete to prove all requirements are verified.
type CompletionAssessment struct {
	Conclusion   string        `json:"conclusion"`
	Requirements []Requirement `json:"requirements"`
}

// CompleteSession enforces NOCA's Evidence-Gated Completion Invariant:
// A session transitions to succeeded ONLY if all steps completed, no uncertain_call_id
// remains open, and every requirement cites existing, eligible observation IDs.
func (s *Store) CompleteSession(id string, assessment CompletionAssessment, openApprovals int) (*Session, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sess, err := s.loadLocked(id)
	if err != nil {
		return nil, err
	}
	if sess.Status.IsTerminal() {
		return nil, fmt.Errorf("session %q is already terminal (%s)", id, sess.Status)
	}
	if openApprovals > 0 {
		return nil, fmt.Errorf("cannot complete session %q: %d pending approval request(s) remain open", id, openApprovals)
	}
	if strings.TrimSpace(assessment.Conclusion) == "" {
		return nil, fmt.Errorf("cannot complete session %q: conclusion is required", id)
	}

	// 1. Verify no unfinished steps or unresolved uncertain_call_id.
	for _, st := range sess.Steps {
		if st.UncertainCallID != "" {
			return nil, fmt.Errorf("cannot complete session %q: step %q has unresolved uncertain_call_id %q", id, st.ID, st.UncertainCallID)
		}
		if st.Status != "completed" {
			return nil, fmt.Errorf("cannot complete session %q: step %q is %q (must be completed)", id, st.ID, st.Status)
		}
	}

	// 2. Build set of valid observation IDs recorded in this session.
	validObs := make(map[string]Observation, len(sess.Observations))
	for _, obs := range sess.Observations {
		validObs[obs.ID] = obs
	}

	// 3. Verify every requirement in the assessment is satisfied and cites valid, successful observations,
	//    and that every declared session requirement is covered (cannot omit unmet requirements).
	if len(sess.Requirements) > 0 && len(assessment.Requirements) == 0 {
		return nil, fmt.Errorf("cannot complete session %q: must evaluate all %d session requirements with evidence", id, len(sess.Requirements))
	}
	assessedByID := make(map[string]Requirement, len(assessment.Requirements))
	for _, req := range assessment.Requirements {
		if req.Status != "satisfied" {
			return nil, fmt.Errorf("cannot complete session %q: requirement %q is %q (not satisfied)", id, req.ID, req.Status)
		}
		if len(req.EvidenceIDs) == 0 {
			return nil, fmt.Errorf("cannot complete session %q: requirement %q has no cited obs_id evidence", id, req.ID)
		}
		for _, obsID := range req.EvidenceIDs {
			obs, ok := validObs[obsID]
			if !ok {
				return nil, fmt.Errorf("cannot complete session %q: requirement %q cites unknown obs_id %q", id, req.ID, obsID)
			}
			if !obs.Success {
				return nil, fmt.Errorf("cannot complete session %q: requirement %q cites failed obs_id %q", id, req.ID, obsID)
			}
		}
		assessedByID[req.ID] = req
	}
	for _, declared := range sess.Requirements {
		if _, covered := assessedByID[declared.ID]; !covered {
			return nil, fmt.Errorf("cannot complete session %q: declared requirement %q was omitted from completion assessment", id, declared.ID)
		}
	}

	if len(assessment.Requirements) > 0 {
		sess.Requirements = assessment.Requirements
	}
	sess.Status = StatusSucceeded
	_, _ = s.appendEventLocked(sess, "session_completed", map[string]interface{}{
		"conclusion":   assessment.Conclusion,
		"requirements": len(sess.Requirements),
	})
	if err := s.saveLocked(sess); err != nil {
		return nil, err
	}
	return sess, nil
}
