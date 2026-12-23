package session

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	return s
}

func TestSessionLifecycleTransitions(t *testing.T) {
	s := newTestStore(t)

	if _, err := s.Start("../bad", "title", "/ws", nil, false); err == nil {
		t.Fatal("expected invalid session_id to be rejected")
	}

	sess, err := s.Start("sess-life", "Lifecycle Test", "/ws/project", []string{"  req one  ", "", "req two"}, true)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if sess.Status != StatusRunning {
		t.Fatalf("expected status %s, got %s", StatusRunning, sess.Status)
	}
	if sess.OwnerPID != os.Getpid() {
		t.Fatalf("expected owner_pid %d, got %d", os.Getpid(), sess.OwnerPID)
	}
	if len(sess.Requirements) != 2 || sess.Requirements[0].ID != "req_1" || sess.Requirements[0].Description != "req one" || sess.Requirements[0].Status != "pending" {
		t.Fatalf("unexpected requirements: %+v", sess.Requirements)
	}

	if _, err := s.Start("sess-life", "Dup", "/ws/project", nil, false); err == nil {
		t.Fatal("expected duplicate session Start to fail")
	}

	// Valid transition chain.
	validSeq := []Status{
		StatusPlanning,
		StatusPausing,
		StatusPaused,
		StatusRunning,
		StatusAwaitingInput,
		StatusRunning,
		StatusInterrupted,
		StatusRunning,
		StatusRunning, // same-state no-op allowed on non-terminal
	}
	for _, target := range validSeq {
		updated, err := s.Transition(sess.ID, target, "test")
		if err != nil {
			t.Fatalf("expected valid transition to %s, got error: %v", target, err)
		}
		if updated.Status != target {
			t.Fatalf("expected status %s, got %s", target, updated.Status)
		}
	}

	// Illegal transitions from non-terminal states.
	if _, err := s.Transition(sess.ID, StatusPaused, "pause"); err != nil {
		t.Fatalf("running -> paused failed: %v", err)
	}
	if _, err := s.Transition(sess.ID, StatusSucceeded, "illegal"); err == nil {
		t.Fatal("expected illegal transition paused -> succeeded to fail")
	}
	if _, err := s.Transition(sess.ID, StatusPlanning, "illegal"); err == nil {
		t.Fatal("expected illegal transition paused -> planning to fail")
	}
	if _, err := s.Transition(sess.ID, StatusRunning, "resume"); err != nil {
		t.Fatalf("paused -> running failed: %v", err)
	}
	if _, err := s.Transition(sess.ID, StatusPausing, "pausing"); err != nil {
		t.Fatalf("running -> pausing failed: %v", err)
	}
	if _, err := s.Transition(sess.ID, StatusRunning, "illegal"); err == nil {
		t.Fatal("expected illegal transition pausing -> running to fail")
	}

	// Terminal state immutability for succeeded, failed, stopped.
	for _, term := range []Status{StatusSucceeded, StatusFailed, StatusStopped} {
		id := "term-" + string(term)
		if _, err := s.Start(id, "Term", "/ws", nil, false); err != nil {
			t.Fatalf("Start(%s): %v", id, err)
		}
		if _, err := s.Transition(id, term, "finish"); err != nil {
			t.Fatalf("Transition(%s -> %s): %v", id, term, err)
		}
		for _, target := range []Status{StatusRunning, StatusPaused, term, StatusStopped} {
			if _, err := s.Transition(id, target, "should fail"); err == nil {
				t.Fatalf("expected terminal session %s (%s) to reject transition to %s", id, term, target)
			}
		}
	}
}

func TestReconcileOrphans(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	deadPID := 999999
	if deadPID == os.Getpid() {
		deadPID = 888888
	}

	makeDead := func(id string, status Status, approveAll bool) {
		t.Helper()
		sess, err := s.Start(id, id, "/ws", nil, approveAll)
		if err != nil {
			t.Fatalf("Start(%s): %v", id, err)
		}
		sess.Status = status
		sess.OwnerPID = deadPID
		if err := atomicWriteJSON(s.sessionFile(id), sess); err != nil {
			t.Fatalf("write(%s): %v", id, err)
		}
	}

	makeDead("orphan-run", StatusRunning, true)
	makeDead("orphan-plan", StatusPlanning, true)
	makeDead("dead-paused", StatusPaused, true)
	makeDead("dead-done", StatusSucceeded, true)

	// Constructing a fresh store on the same dir must reconcile orphans automatically.
	s2, err := NewStore(dir)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}

	for _, id := range []string{"orphan-run", "orphan-plan"} {
		got, err := s2.Get(id)
		if err != nil {
			t.Fatalf("Get(%s): %v", id, err)
		}
		if got.Status != StatusInterrupted {
			t.Fatalf("%s: expected status %s, got %s", id, StatusInterrupted, got.Status)
		}
		if got.ApproveAll {
			t.Fatalf("%s: expected ApproveAll revoked (false), got true", id)
		}
		evs, err := s2.Events(id, 0, 50)
		if err != nil {
			t.Fatalf("Events(%s): %v", id, err)
		}
		found := false
		for _, ev := range evs {
			if ev.Kind == "session_interrupted" {
				found = true
				if prev, ok := ev.Payload["previous_pid"].(float64); !ok || int(prev) != deadPID {
					t.Fatalf("%s: expected previous_pid=%d in event payload, got %#v", id, deadPID, ev.Payload)
				}
			}
		}
		if !found {
			t.Fatalf("%s: missing session_interrupted event", id)
		}
	}

	paused, err := s2.Get("dead-paused")
	if err != nil {
		t.Fatalf("Get(dead-paused): %v", err)
	}
	if paused.Status != StatusPaused || !paused.ApproveAll {
		t.Fatalf("paused session should not be reconciled: %+v", paused)
	}

	done, err := s2.Get("dead-done")
	if err != nil {
		t.Fatalf("Get(dead-done): %v", err)
	}
	if done.Status != StatusSucceeded || !done.ApproveAll {
		t.Fatalf("succeeded session should not be reconciled: %+v", done)
	}
}

func TestInjectAndDrainMessages(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-msg", "Msg", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if _, err := s.InjectMessage(sess.ID, "   "); err == nil {
		t.Fatal("expected blank message to be rejected")
	}

	if _, err := s.InjectMessage(sess.ID, "  first hint  "); err != nil {
		t.Fatalf("InjectMessage 1: %v", err)
	}
	if _, err := s.InjectMessage(sess.ID, "second hint"); err != nil {
		t.Fatalf("InjectMessage 2: %v", err)
	}

	msgs, err := s.DrainInjectedMessages(sess.ID)
	if err != nil {
		t.Fatalf("DrainInjectedMessages: %v", err)
	}
	if len(msgs) != 2 || msgs[0] != "first hint" || msgs[1] != "second hint" {
		t.Fatalf("unexpected drained messages: %#v", msgs)
	}

	empty, err := s.DrainInjectedMessages(sess.ID)
	if err != nil {
		t.Fatalf("DrainInjectedMessages second call: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("expected empty drain, got %#v", empty)
	}

	if _, err := s.Transition(sess.ID, StatusStopped, "done"); err != nil {
		t.Fatalf("Transition stopped: %v", err)
	}
	if _, err := s.InjectMessage(sess.ID, "late"); err == nil {
		t.Fatal("expected InjectMessage into terminal session to fail")
	}
}

func TestRecordObservationAndRedaction(t *testing.T) {
	bearerSecret := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.supersecret"
	skSecret := "sk-1234567890abcdefghijklmnop"
	ghpSecret := "ghp_1234567890abcdefghijklmnopqrstuv"
	ghPatSecret := "github_pat_1234567890abcdefghijklmnopqrstuv"
	nvSecret := "nvapi-1234567890abcdefghijklmnop"
	urlPass := "s3cr3tpassw0rd"

	raw := strings.Join([]string{
		"Authorization: Bearer " + bearerSecret,
		"openai=" + skSecret,
		"gh=" + ghpSecret,
		"ghpat=" + ghPatSecret,
		"nv=" + nvSecret,
		"repo=https://alice:" + urlPass + "@example.com/org/repo.git",
	}, "\n")

	scrubbed := RedactString(raw)
	for _, secret := range []string{bearerSecret, skSecret, ghpSecret, ghPatSecret, nvSecret, urlPass} {
		if strings.Contains(scrubbed, secret) {
			t.Fatalf("RedactString leaked secret %q in:\n%s", secret, scrubbed)
		}
	}
	if !strings.Contains(scrubbed, "https://alice:[REDACTED]@example.com/org/repo.git") {
		t.Fatalf("expected URL creds redacted preserving user/host, got:\n%s", scrubbed)
	}

	redMap := RedactMap(map[string]interface{}{
		"access_token": "tok-value",
		"clientSecret": "sec-value",
		"password":     "pw-value",
		"api_key":      "ak-value",
		"safe":         "ok",
		"embedded":     "key=" + skSecret,
		"nested": map[string]interface{}{
			"token": "nested-tok",
			"note":  "Bearer " + bearerSecret,
		},
		"count": 42,
	})
	for _, k := range []string{"access_token", "clientSecret", "password", "api_key"} {
		if redMap[k] != "[REDACTED]" {
			t.Fatalf("expected map key %q to be [REDACTED], got %#v", k, redMap[k])
		}
	}
	if redMap["safe"] != "ok" || redMap["count"] != 42 {
		t.Fatalf("non-sensitive fields altered: %#v", redMap)
	}
	if strings.Contains(redMap["embedded"].(string), skSecret) {
		t.Fatalf("embedded secret leaked in map: %#v", redMap["embedded"])
	}
	nested := redMap["nested"].(map[string]interface{})
	if nested["token"] != "[REDACTED]" || strings.Contains(nested["note"].(string), bearerSecret) {
		t.Fatalf("nested map not properly redacted: %#v", nested)
	}

	s := newTestStore(t)
	sess, err := s.Start("sess-obs", "Obs", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	longOutput := "prefix " + raw + " " + strings.Repeat("X", 400)
	obs, err := s.RecordObservation(sess.ID, "step_1", "run_cmd", `{"header":"Bearer `+bearerSecret+`"}`, longOutput, true, true)
	if err != nil {
		t.Fatalf("RecordObservation: %v", err)
	}
	if obs.ID != "obs_0001" {
		t.Fatalf("expected obs_0001, got %s", obs.ID)
	}
	if strings.Contains(obs.ArgsRedacted, bearerSecret) || strings.Contains(obs.ResultPreview, skSecret) {
		t.Fatalf("observation metadata leaked secret: %+v", obs)
	}
	if !strings.Contains(obs.ResultPreview, "more chars]") || !strings.HasPrefix(obs.ResultPreview, "prefix ") {
		t.Fatalf("expected truncated preview with marker, got %q", obs.ResultPreview)
	}

	diskBytes, err := os.ReadFile(filepath.Join(s.artifactsDir(sess.ID), obs.ArtifactFile))
	if err != nil {
		t.Fatalf("ReadFile artifact: %v", err)
	}
	diskStr := string(diskBytes)
	for _, secret := range []string{bearerSecret, skSecret, ghpSecret, urlPass} {
		if strings.Contains(diskStr, secret) {
			t.Fatalf("artifact on disk leaked secret %q", secret)
		}
	}
}

func TestBuildLedger(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-ledger", "Ledger", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	makePayload := func(tag string, n int) string {
		return tag + ":" + strings.Repeat("a", n)
	}

	// Dependency step: 5 observations; obs_0001 is cited evidence outside tail of 3.
	var depObs []string
	for i := 1; i <= 5; i++ {
		obs, err := s.RecordObservation(sess.ID, "step_dep", "tool", "{}", makePayload(fmt.Sprintf("dep%d", i), 2600), false, true)
		if err != nil {
			t.Fatalf("RecordObservation dep %d: %v", i, err)
		}
		depObs = append(depObs, obs.ID)
	}
	if _, err := s.UpsertStep(sess.ID, Step{
		ID:          "step_dep",
		Description: "Dependency step",
		Status:      "completed",
		EvidenceIDs: []string{depObs[0]},
	}); err != nil {
		t.Fatalf("UpsertStep dep: %v", err)
	}

	// Non-dependency completed step: 4 observations; first is cited evidence.
	var doneObs []string
	for i := 1; i <= 4; i++ {
		obs, err := s.RecordObservation(sess.ID, "step_done", "tool", "{}", makePayload(fmt.Sprintf("done%d", i), 2600), false, true)
		if err != nil {
			t.Fatalf("RecordObservation done %d: %v", i, err)
		}
		doneObs = append(doneObs, obs.ID)
	}
	if _, err := s.UpsertStep(sess.ID, Step{
		ID:          "step_done",
		Description: "Completed non-dep step",
		Status:      "completed",
		EvidenceIDs: []string{doneObs[0]},
	}); err != nil {
		t.Fatalf("UpsertStep done: %v", err)
	}

	// Unfinished step: 5 observations, no evidence -> TAIL=3 shown at BRIEF=240.
	for i := 1; i <= 5; i++ {
		if _, err := s.RecordObservation(sess.ID, "step_wip", "tool", "{}", makePayload(fmt.Sprintf("wip%d", i), 2600), false, true); err != nil {
			t.Fatalf("RecordObservation wip %d: %v", i, err)
		}
	}
	if _, err := s.UpsertStep(sess.ID, Step{
		ID:          "step_wip",
		Description: "Unfinished step",
		Status:      "running",
	}); err != nil {
		t.Fatalf("UpsertStep wip: %v", err)
	}

	ledger, err := s.BuildLedger(sess.ID, []string{"step_dep"})
	if err != nil {
		t.Fatalf("BuildLedger: %v", err)
	}
	if ledger.TotalObs != 14 {
		t.Fatalf("expected TotalObs=14, got %d", ledger.TotalObs)
	}
	byID := make(map[string]LedgerEntry, len(ledger.Steps))
	for _, e := range ledger.Steps {
		byID[e.StepID] = e
	}

	// Dependency step checks: obs_0001 (EVIDENCE=2000) + tail 3 (obs_0003..0005 at BRIEF=240); obs_0002 omitted.
	depEntry := byID["step_dep"]
	if len(depEntry.Observations) != 4 || depEntry.OmittedObservations != 1 {
		t.Fatalf("step_dep: expected 4 shown & 1 omitted, got %d shown & %d omitted", len(depEntry.Observations), depEntry.OmittedObservations)
	}
	evBody := depEntry.Observations[0]["result"].(string)
	if !strings.HasPrefix(evBody, "dep1:") || !strings.Contains(evBody, fmt.Sprintf("... [%d more chars]", 2605-EvidenceChars)) {
		t.Fatalf("step_dep evidence not truncated at EVIDENCE=%d: len=%d suffix=%q", EvidenceChars, len(evBody), evBody[len(evBody)-30:])
	}
	tailBody := depEntry.Observations[1]["result"].(string)
	if !strings.HasPrefix(tailBody, "dep3:") || !strings.Contains(tailBody, fmt.Sprintf("... [%d more chars]", 2605-BriefChars)) {
		t.Fatalf("step_dep tail not truncated at BRIEF=%d: len=%d", BriefChars, len(tailBody))
	}

	// Non-dependency completed step checks: only cited evidence shown at BRIEF=240; 3 omitted.
	doneEntry := byID["step_done"]
	if len(doneEntry.Observations) != 1 || doneEntry.OmittedObservations != 3 {
		t.Fatalf("step_done: expected 1 shown & 3 omitted, got %d shown & %d omitted", len(doneEntry.Observations), doneEntry.OmittedObservations)
	}
	doneBody := doneEntry.Observations[0]["result"].(string)
	if !strings.HasPrefix(doneBody, "done1:") || !strings.Contains(doneBody, fmt.Sprintf("... [%d more chars]", 2606-BriefChars)) {
		t.Fatalf("step_done evidence should be BRIEF=%d, got len=%d", BriefChars, len(doneBody))
	}

	// Unfinished step checks: TAIL=3 shown at BRIEF=240; 2 omitted.
	wipEntry := byID["step_wip"]
	if len(wipEntry.Observations) != TailObsCount || wipEntry.OmittedObservations != 2 {
		t.Fatalf("step_wip: expected %d shown & 2 omitted, got %d shown & %d omitted", TailObsCount, len(wipEntry.Observations), wipEntry.OmittedObservations)
	}
	if !strings.HasPrefix(wipEntry.Observations[0]["result"].(string), "wip3:") {
		t.Fatalf("step_wip first shown should be wip3, got %q", wipEntry.Observations[0]["result"].(string)[:20])
	}
}

func TestRecallObservation(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-recall", "Recall", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	var b strings.Builder
	for i := 0; b.Len() < 13500; i++ {
		fmt.Fprintf(&b, "line-%05d ", i)
	}
	full := b.String()[:13500]

	obs, err := s.RecordObservation(sess.ID, "step_1", "read_file", "{}", full, false, true)
	if err != nil {
		t.Fatalf("RecordObservation: %v", err)
	}

	var collected strings.Builder
	offset := 0
	pages := 0
	for {
		page, err := s.RecallObservation(sess.ID, obs.ID, offset)
		if err != nil {
			t.Fatalf("RecallObservation(offset=%d): %v", offset, err)
		}
		pages++
		if page.TotalChars != len(full) {
			t.Fatalf("expected TotalChars=%d, got %d", len(full), page.TotalChars)
		}
		if page.Kind != "historical_observation_not_current_state" {
			t.Fatalf("unexpected Kind: %q", page.Kind)
		}
		if len(page.Content) > RecallPageMax {
			t.Fatalf("page exceeded RecallPageMax: %d", len(page.Content))
		}
		collected.WriteString(page.Content)
		if page.NextOffset == nil {
			break
		}
		if *page.NextOffset != offset+RecallPageMax {
			t.Fatalf("expected NextOffset=%d, got %d", offset+RecallPageMax, *page.NextOffset)
		}
		offset = *page.NextOffset
	}
	if pages != 3 {
		t.Fatalf("expected 3 pages for %d chars, got %d", len(full), pages)
	}
	if collected.String() != full {
		t.Fatal("reconstructed content does not match original observation")
	}

	// Out-of-range offsets.
	if _, err := s.RecallObservation(sess.ID, obs.ID, -1); err == nil {
		t.Fatal("expected negative offset error")
	}
	if _, err := s.RecallObservation(sess.ID, obs.ID, len(full)+1); err == nil {
		t.Fatal("expected offset > len error")
	}
	// Unknown obs_id.
	if _, err := s.RecallObservation(sess.ID, "obs_9999", 0); err == nil {
		t.Fatal("expected unknown obs_id error")
	}

	// Path traversal rejection.
	sessData, err := s.Get(sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	sessData.Observations[0].ArtifactFile = "../session.json"
	if err := atomicWriteJSON(s.sessionFile(sess.ID), sessData); err != nil {
		t.Fatalf("atomicWriteJSON: %v", err)
	}
	if _, err := s.RecallObservation(sess.ID, obs.ID, 0); err == nil {
		t.Fatal("expected path traversal artifact to be rejected")
	}

	// Symlink escape rejection.
	secretFile := filepath.Join(t.TempDir(), "outside.txt")
	if err := os.WriteFile(secretFile, []byte("top-secret"), 0600); err != nil {
		t.Fatalf("WriteFile outside: %v", err)
	}
	symlinkName := "escape.txt"
	symlinkPath := filepath.Join(s.artifactsDir(sess.ID), symlinkName)
	if err := os.Symlink(secretFile, symlinkPath); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	sessData.Observations[0].ArtifactFile = symlinkName
	if err := atomicWriteJSON(s.sessionFile(sess.ID), sessData); err != nil {
		t.Fatalf("atomicWriteJSON symlink: %v", err)
	}
	if _, err := s.RecallObservation(sess.ID, obs.ID, 0); err == nil {
		t.Fatal("expected symlink escape artifact to be rejected")
	}
}

func TestRecordHandoff(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-handoff", "Handoff", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if _, err := s.RecordHandoff(sess.ID, Handoff{ObjectiveAndConstraints: "only objective"}); err == nil {
		t.Fatal("expected handoff missing verified_progress to fail")
	}
	if _, err := s.RecordHandoff(sess.ID, Handoff{VerifiedProgress: "only progress"}); err == nil {
		t.Fatal("expected handoff missing objective_and_constraints to fail")
	}

	obs1, err := s.RecordObservation(sess.ID, "step_1", "cmd", "{}", "ok1", false, true)
	if err != nil {
		t.Fatalf("RecordObservation 1: %v", err)
	}

	h1, err := s.RecordHandoff(sess.ID, Handoff{
		ObjectiveAndConstraints: "Ship feature without modifying go.mod",
		VerifiedProgress:        "Added core parser",
		WorkingState:            "Branch clean, tests green",
		UnresolvedDetails:       "Edge case for empty input",
		RemainingWork:           "Write integration test",
	})
	if err != nil {
		t.Fatalf("RecordHandoff 1: %v", err)
	}
	if h1.ID != "handoff_001" {
		t.Fatalf("expected handoff_001, got %s", h1.ID)
	}
	if len(h1.ArchiveRefs) != 1 || h1.ArchiveRefs[0] != obs1.ID {
		t.Fatalf("unexpected ArchiveRefs for h1: %#v", h1.ArchiveRefs)
	}
	if h1.SeqEnd == 0 {
		t.Fatal("expected positive SeqEnd")
	}

	obs2, err := s.RecordObservation(sess.ID, "step_2", "cmd", "{}", "ok2", false, true)
	if err != nil {
		t.Fatalf("RecordObservation 2: %v", err)
	}
	h2, err := s.RecordHandoff(sess.ID, Handoff{
		ObjectiveAndConstraints: "Ship feature without modifying go.mod",
		VerifiedProgress:        "Added parser and tests",
		WorkingState:            "Ready to verify",
		UnresolvedDetails:       "None",
		RemainingWork:           "Complete session",
	})
	if err != nil {
		t.Fatalf("RecordHandoff 2: %v", err)
	}
	if h2.ID != "handoff_002" {
		t.Fatalf("expected handoff_002, got %s", h2.ID)
	}
	if len(h2.ArchiveRefs) != 2 || h2.ArchiveRefs[0] != obs1.ID || h2.ArchiveRefs[1] != obs2.ID {
		t.Fatalf("expected carried-forward ArchiveRefs, got %#v", h2.ArchiveRefs)
	}

	reloaded, err := s.Get(sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(reloaded.Handoffs) != 2 {
		t.Fatalf("expected 2 persisted handoffs, got %d", len(reloaded.Handoffs))
	}
	if reloaded.Handoffs[0].WorkingState != "Branch clean, tests green" ||
		reloaded.Handoffs[0].UnresolvedDetails != "Edge case for empty input" ||
		reloaded.Handoffs[0].RemainingWork != "Write integration test" {
		t.Fatalf("handoff sections not preserved: %+v", reloaded.Handoffs[0])
	}
}

func TestCompleteSessionEvidenceGate(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-gate", "Gate", "/ws", []string{"All tests pass"}, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	obs, err := s.RecordObservation(sess.ID, "step_1", "go_test", "{}", "PASS", false, true)
	if err != nil {
		t.Fatalf("RecordObservation: %v", err)
	}

	validAssessment := CompletionAssessment{
		Conclusion: "All checks green",
		Requirements: []Requirement{
			{ID: "req_1", Description: "All tests pass", Status: "satisfied", EvidenceIDs: []string{obs.ID}},
		},
	}

	// Open approvals gate.
	if _, err := s.CompleteSession(sess.ID, validAssessment, 1); err == nil {
		t.Fatal("expected failure when openApprovals > 0")
	}

	// Missing conclusion.
	if _, err := s.CompleteSession(sess.ID, CompletionAssessment{Requirements: validAssessment.Requirements}, 0); err == nil {
		t.Fatal("expected failure when conclusion is empty")
	}

	// Empty requirements assessment when session declared requirements.
	if _, err := s.CompleteSession(sess.ID, CompletionAssessment{Conclusion: "done"}, 0); err == nil {
		t.Fatal("expected failure when assessment omits session requirements")
	}

	// Requirement not satisfied.
	if _, err := s.CompleteSession(sess.ID, CompletionAssessment{
		Conclusion:   "done",
		Requirements: []Requirement{{ID: "req_1", Status: "unmet", EvidenceIDs: []string{obs.ID}}},
	}, 0); err == nil {
		t.Fatal("expected failure when requirement is not satisfied")
	}

	// Requirement lacks obs_id.
	if _, err := s.CompleteSession(sess.ID, CompletionAssessment{
		Conclusion:   "done",
		Requirements: []Requirement{{ID: "req_1", Status: "satisfied"}},
	}, 0); err == nil {
		t.Fatal("expected failure when requirement has no evidence obs_id")
	}

	// Requirement cites unknown obs_id.
	if _, err := s.CompleteSession(sess.ID, CompletionAssessment{
		Conclusion:   "done",
		Requirements: []Requirement{{ID: "req_1", Status: "satisfied", EvidenceIDs: []string{"obs_9999"}}},
	}, 0); err == nil {
		t.Fatal("expected failure when requirement cites unknown obs_id")
	}

	// Unfinished step.
	if _, err := s.UpsertStep(sess.ID, Step{ID: "step_1", Description: "run tests", Status: "running"}); err != nil {
		t.Fatalf("UpsertStep running: %v", err)
	}
	if _, err := s.CompleteSession(sess.ID, validAssessment, 0); err == nil {
		t.Fatal("expected failure when step is unfinished")
	}

	// Unresolved uncertain_call_id.
	if _, err := s.UpsertStep(sess.ID, Step{ID: "step_1", Description: "run tests", Status: "completed", UncertainCallID: "call_abc"}); err != nil {
		t.Fatalf("UpsertStep uncertain: %v", err)
	}
	if _, err := s.CompleteSession(sess.ID, validAssessment, 0); err == nil {
		t.Fatal("expected failure when uncertain_call_id is set")
	}

	// Fix step and succeed.
	if _, err := s.UpsertStep(sess.ID, Step{ID: "step_1", Description: "run tests", Status: "completed", EvidenceIDs: []string{obs.ID}}); err != nil {
		t.Fatalf("UpsertStep completed: %v", err)
	}
	completed, err := s.CompleteSession(sess.ID, validAssessment, 0)
	if err != nil {
		t.Fatalf("expected CompleteSession to succeed, got: %v", err)
	}
	if completed.Status != StatusSucceeded {
		t.Fatalf("expected status %s, got %s", StatusSucceeded, completed.Status)
	}

	// Terminal session cannot be completed again.
	if _, err := s.CompleteSession(sess.ID, validAssessment, 0); err == nil {
		t.Fatal("expected failure when completing already-terminal session")
	}
}

func TestEventsCursorPagination(t *testing.T) {
	s := newTestStore(t)
	sess, err := s.Start("sess-ev", "Events", "/ws", nil, false)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	for i := 1; i <= 5; i++ {
		if _, err := s.RecordObservation(sess.ID, "step_1", "tool", "{}", fmt.Sprintf("out-%d", i), false, true); err != nil {
			t.Fatalf("RecordObservation %d: %v", i, err)
		}
	}

	var all []Event
	var cursor int64
	for {
		page, err := s.Events(sess.ID, cursor, 2)
		if err != nil {
			t.Fatalf("Events(afterSeq=%d): %v", cursor, err)
		}
		if len(page) == 0 {
			break
		}
		if len(page) > 2 {
			t.Fatalf("expected at most 2 events per page, got %d", len(page))
		}
		for _, ev := range page {
			if ev.Seq <= cursor {
				t.Fatalf("non-monotonic event seq: got %d after cursor %d", ev.Seq, cursor)
			}
			cursor = ev.Seq
			all = append(all, ev)
		}
	}

	// 1 session_started + 5 tool_observation = 6 events.
	if len(all) != 6 {
		t.Fatalf("expected 6 total events, got %d", len(all))
	}
	for i, ev := range all {
		wantSeq := int64(i + 1)
		if ev.Seq != wantSeq {
			t.Fatalf("event %d: expected seq %d, got %d", i, wantSeq, ev.Seq)
		}
	}
	if all[0].Kind != "session_started" {
		t.Fatalf("expected first event session_started, got %s", all[0].Kind)
	}
}
