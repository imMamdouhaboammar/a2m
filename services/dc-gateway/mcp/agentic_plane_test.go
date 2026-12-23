package mcp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/auth"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/config"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/ipc"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/process"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/session"
)

func newAgenticTestRegistry(t *testing.T) (*Registry, string) {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("A2M_SESSIONS_DIR", filepath.Join(tmp, "sessions"))
	t.Setenv("A2M_APPROVALS_DIR", filepath.Join(tmp, "approvals"))
	t.Setenv("A2M_AUTH_DIR", filepath.Join(tmp, "auth"))
	t.Setenv("A2M_HOOKS_FILE", "")
	t.Setenv("A2M_PLUGIN_ROOTS", filepath.Join(tmp, "plugins"))

	cfgMgr := config.NewConfigManager(filepath.Join(tmp, "config.json"))
	sup := process.NewSupervisor()
	fsClient := ipc.NewFsEngineClient(filepath.Join(tmp, "nonexistent.sock"))
	t.Cleanup(func() {
		fsClient.Close()
	})
	r := NewRegistry(sup, fsClient, cfgMgr, auth.NewAuthenticator("", auth.RoleAdmin, false))
	t.Cleanup(func() {
		if r.PersistentShells() != nil {
			r.PersistentShells().CloseAll()
		}
		r.Close()
	})
	return r, tmp
}

func mustMarshal(t *testing.T, v interface{}) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return b
}

func TestAgenticPlaneFullCodingSessionLifecycle(t *testing.T) {
	r, tmp := newAgenticTestRegistry(t)
	subdir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		t.Fatalf("mkdir subdir: %v", err)
	}

	// 1. session_start
	startRes := r.Dispatch("session_start", mustMarshal(t, map[string]interface{}{
		"session_id":   "sess-lifecycle",
		"title":        "Lifecycle E2E",
		"workspace":    tmp,
		"requirements": []string{"Verify persistent shell and evidence-gated completion"},
	}))
	if startRes.IsError {
		t.Fatalf("session_start failed: %v", startRes.Content)
	}

	// 2. shell_exec preserves cd and export across calls (and records obs_0001)
	exec1 := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "dev",
		"command":  "cd '" + subdir + "' && export A2M_AGENTIC_VAR=persisted_ok && printf 'READY'",
	}))
	if exec1.IsError {
		t.Fatalf("first shell_exec failed: %v", exec1.Content)
	}

	exec2 := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "dev",
		"command":  "printf '%s|%s' \"$PWD\" \"$A2M_AGENTIC_VAR\"",
	}))
	if exec2.IsError {
		t.Fatalf("second shell_exec failed: %v", exec2.Content)
	}
	if !strings.Contains(exec2.Content[0].Text, "persisted_ok") {
		t.Fatalf("expected exported env var to persist, got: %s", exec2.Content[0].Text)
	}
	if !strings.Contains(exec2.Content[0].Text, filepath.Base(subdir)) {
		t.Fatalf("expected working directory to persist, got: %s", exec2.Content[0].Text)
	}

	// Verify obs_0001 was auto-recorded.
	evRes := r.Dispatch("session_events", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-lifecycle",
		"after_seq":  0,
	}))
	if evRes.IsError || !strings.Contains(evRes.Content[0].Text, "obs_0001") {
		t.Fatalf("expected obs_0001 in session_events, got: %+v", evRes)
	}

	// 3. session_checkpoint
	cpRes := r.Dispatch("session_checkpoint", mustMarshal(t, map[string]interface{}{
		"session_id":     "sess-lifecycle",
		"step_id":        "step_1",
		"description":    "Verify persistent shell state",
		"profile":        "coding",
		"status":         "completed",
		"state_left":     "dev shell inside work dir",
		"verified_facts": []string{"cd and export persisted"},
		"evidence_ids":   []string{"obs_0001", "obs_0002"},
	}))
	if cpRes.IsError {
		t.Fatalf("session_checkpoint failed: %v", cpRes.Content)
	}

	// 4. session_ledger
	ledgerRes := r.Dispatch("session_ledger", mustMarshal(t, map[string]interface{}{
		"session_id":          "sess-lifecycle",
		"dependency_step_ids": []string{"step_1"},
	}))
	if ledgerRes.IsError {
		t.Fatalf("session_ledger failed: %v", ledgerRes.Content)
	}
	if !strings.Contains(ledgerRes.Content[0].Text, "step_1") || !strings.Contains(ledgerRes.Content[0].Text, "obs_0001") {
		t.Fatalf("ledger missing step_1 or obs_0001: %s", ledgerRes.Content[0].Text)
	}

	// 5. session_recall
	recallRes := r.Dispatch("session_recall", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-lifecycle",
		"obs_id":     "obs_0001",
		"offset":     0,
	}))
	if recallRes.IsError || !strings.Contains(recallRes.Content[0].Text, "READY") {
		t.Fatalf("session_recall failed or missing output: %+v", recallRes)
	}

	// 6. session_handoff
	handoffRes := r.Dispatch("session_handoff", mustMarshal(t, map[string]interface{}{
		"session_id":                "sess-lifecycle",
		"objective_and_constraints": "Verify end-to-end session lifecycle",
		"verified_progress":         "obs_0001 and obs_0002 confirmed persistent shell",
		"working_state":             "clean temp workspace",
		"unresolved_details":        "none",
		"remaining_work":            "complete session",
	}))
	if handoffRes.IsError || !strings.Contains(handoffRes.Content[0].Text, "handoff_001") {
		t.Fatalf("session_handoff failed: %+v", handoffRes)
	}

	// 7. session_complete evidence gate rejects missing evidence
	badComplete := r.Dispatch("session_complete", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-lifecycle",
		"conclusion": "Premature finish",
	}))
	if !badComplete.IsError {
		t.Fatalf("expected session_complete without requirement evidence to fail")
	}

	// Rejects unknown obs_id
	unknownObsComplete := r.Dispatch("session_complete", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-lifecycle",
		"conclusion": "Bad evidence",
		"requirements": []session.Requirement{
			{ID: "req_1", Description: "Verify persistent shell", Status: "satisfied", EvidenceIDs: []string{"obs_9999"}},
		},
	}))
	if !unknownObsComplete.IsError {
		t.Fatalf("expected session_complete with unknown obs_id to fail")
	}

	// Succeeds with valid evidence
	okComplete := r.Dispatch("session_complete", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-lifecycle",
		"conclusion": "All checks passed with evidence",
		"requirements": []session.Requirement{
			{ID: "req_1", Description: "Verify persistent shell and evidence-gated completion", Status: "satisfied", EvidenceIDs: []string{"obs_0001", "obs_0002"}},
		},
	}))
	if okComplete.IsError {
		t.Fatalf("session_complete with valid evidence failed: %v", okComplete.Content)
	}
	if !strings.Contains(okComplete.Content[0].Text, `"status": "succeeded"`) {
		t.Fatalf("expected status succeeded, got: %s", okComplete.Content[0].Text)
	}
}

func TestAgenticPlaneDestructiveShellApprovalGate(t *testing.T) {
	r, tmp := newAgenticTestRegistry(t)
	// 0. Ensure approval_respond is NOT exposed as an agent-callable MCP tool (C2).
	for _, tool := range r.ListTools() {
		if tool.Name == "approval_respond" {
			t.Fatalf("approval_respond must not be exposed as an MCP tool")
		}
	}
	if selfApprove := r.Dispatch("approval_respond", json.RawMessage(`{"request_id":"x","decision":"approve"}`)); !selfApprove.IsError {
		t.Fatalf("expected direct MCP call to approval_respond to fail")
	}

	// Ensure agent-supplied approve_all: true is ignored on session_start (C2).
	startRes := r.Dispatch("session_start", mustMarshal(t, map[string]interface{}{
		"session_id":  "sess-approval",
		"title":       "Approval Gate",
		"workspace":   tmp,
		"approve_all": true,
	}))
	if startRes.IsError {
		t.Fatalf("session_start failed: %v", startRes.Content)
	}
	if sess, err := r.SessionStore().Get("sess-approval"); err != nil || sess.ApproveAll {
		t.Fatalf("expected ApproveAll to remain false regardless of agent input, err=%v sess=%+v", err, sess)
	}

	target := filepath.Join(tmp, "to-remove")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	destructiveCmd := "rm -rf '" + target + "'"

	// 1. Destructive command triggers approval_required
	gateRes := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "main",
		"command":  destructiveCmd,
	}))
	if gateRes.IsError {
		t.Fatalf("expected structured approval_required response, got error: %v", gateRes.Content)
	}
	var gatePayload map[string]interface{}
	if err := json.Unmarshal([]byte(gateRes.Content[0].Text), &gatePayload); err != nil {
		t.Fatalf("parse approval_required payload: %v (%s)", err, gateRes.Content[0].Text)
	}
	if gatePayload["status"] != "approval_required" {
		t.Fatalf("expected approval_required, got: %v", gatePayload)
	}
	reqID, _ := gatePayload["request_id"].(string)
	if reqID == "" {
		t.Fatalf("expected non-empty request_id, got: %v", gatePayload)
	}

	// Verify target was NOT removed yet.
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("expected target to still exist before approval: %v", err)
	}

	// 2. Pending approval appears in approval_list
	listRes := r.Dispatch("approval_list", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-approval",
	}))
	if listRes.IsError || !strings.Contains(listRes.Content[0].Text, reqID) {
		t.Fatalf("approval_list missing %s: %+v", reqID, listRes)
	}

	// 3. Operator approves proposal out-of-band via ApprovalBroker.Respond (never agent MCP tool).
	if _, err := r.ApprovalBroker().Respond(reqID, "approve", "safe temp directory"); err != nil {
		t.Fatalf("operator ApprovalBroker.Respond failed: %v", err)
	}

	// 4. Retry with approval_id succeeds
	retryRes := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id":    "main",
		"command":     destructiveCmd,
		"approval_id": reqID,
	}))
	if retryRes.IsError {
		t.Fatalf("approved shell_exec retry failed: %v", retryRes.Content)
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("expected target to be removed after approved execution, stat err: %v", err)
	}

	// 5. Replaying same approval_id is rejected
	replayRes := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id":    "main",
		"command":     destructiveCmd,
		"approval_id": reqID,
	}))
	if !replayRes.IsError {
		t.Fatalf("expected replay of claimed approval_id to fail")
	}

	// 6. Denial flow
	denyGate := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "main",
		"command":  "rm -rf '" + filepath.Join(tmp, "keep-me") + "'",
	}))
	var denyPayload map[string]interface{}
	if err := json.Unmarshal([]byte(denyGate.Content[0].Text), &denyPayload); err != nil {
		t.Fatalf("parse deny gate payload: %v", err)
	}
	denyReqID, _ := denyPayload["request_id"].(string)
	if _, err := r.ApprovalBroker().Respond(denyReqID, "deny", "denied by operator"); err != nil {
		t.Fatalf("operator ApprovalBroker.Respond deny failed: %v", err)
	}
	deniedRetry := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id":    "main",
		"command":     "rm -rf '" + filepath.Join(tmp, "keep-me") + "'",
		"approval_id": denyReqID,
	}))
	if !deniedRetry.IsError {
		t.Fatalf("expected denied approval_id retry to fail")
	}

	// 7. session_stop revokes remaining pending approvals
	pendingGate := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "main",
		"command":  "rm -rf '" + filepath.Join(tmp, "revoked") + "'",
	}))
	var pendingPayload map[string]interface{}
	_ = json.Unmarshal([]byte(pendingGate.Content[0].Text), &pendingPayload)
	pendingID, _ := pendingPayload["request_id"].(string)
	if stopRes := r.Dispatch("session_stop", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-approval",
		"reason":     "done testing",
	})); stopRes.IsError {
		t.Fatalf("session_stop failed: %v", stopRes.Content)
	}
	if r.ApprovalBroker().PendingCount("sess-approval") != 0 {
		t.Fatalf("expected session_stop to revoke pending approval %s", pendingID)
	}
}

func TestAgenticPlanePreToolUseHookDeny(t *testing.T) {
	tmp := t.TempDir()
	hookScript := filepath.Join(tmp, "deny.sh")
	scriptBody := "#!/bin/sh\necho '{\"decision\":\"deny\",\"reason\":\"policy blocked tool\"}'\n"
	if err := os.WriteFile(hookScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatalf("write hook script: %v", err)
	}
	hooksFile := filepath.Join(tmp, "hooks.json")
	hooksJSON := mustMarshal(t, []map[string]interface{}{
		{
			"name":         "deny-shell-exec",
			"event":        "PreToolUse",
			"tool_pattern": "shell_exec",
			"command":      hookScript,
			"timeout_ms":   5000,
		},
	})
	if err := os.WriteFile(hooksFile, hooksJSON, 0o600); err != nil {
		t.Fatalf("write hooks.json: %v", err)
	}

	t.Setenv("A2M_SESSIONS_DIR", filepath.Join(tmp, "sessions"))
	t.Setenv("A2M_APPROVALS_DIR", filepath.Join(tmp, "approvals"))
	t.Setenv("A2M_AUTH_DIR", filepath.Join(tmp, "auth"))
	t.Setenv("A2M_HOOKS_FILE", hooksFile)

	cfgMgr := config.NewConfigManager(filepath.Join(tmp, "config.json"))
	sup := process.NewSupervisor()
	fsClient := ipc.NewFsEngineClient(filepath.Join(tmp, "nonexistent.sock"))
	defer fsClient.Close()
	r := NewRegistry(sup, fsClient, cfgMgr, auth.NewAuthenticator("", auth.RoleAdmin, false))
	defer func() {
		r.PersistentShells().CloseAll()
		r.Close()
	}()

	// hooks_list must not be blocked and should expose our loaded hook.
	listRes := r.Dispatch("hooks_list", json.RawMessage(`{}`))
	if listRes.IsError || !strings.Contains(listRes.Content[0].Text, "deny-shell-exec") {
		t.Fatalf("hooks_list failed or missing hook: %+v", listRes)
	}

	blocked := r.Dispatch("shell_exec", mustMarshal(t, map[string]interface{}{
		"command": "echo should_not_run",
	}))
	if !blocked.IsError {
		t.Fatalf("expected PreToolUse deny hook to block shell_exec")
	}
	if !strings.Contains(blocked.Content[0].Text, "blocked by PreToolUse hook") || !strings.Contains(blocked.Content[0].Text, "policy blocked tool") {
		t.Fatalf("unexpected hook block message: %s", blocked.Content[0].Text)
	}
}

func TestAgenticPlaneSessionInjectDelivery(t *testing.T) {
	r, tmp := newAgenticTestRegistry(t)
	startRes := r.Dispatch("session_start", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-inject",
		"title":      "Inject Test",
		"workspace":  tmp,
	}))
	if startRes.IsError {
		t.Fatalf("session_start failed: %v", startRes.Content)
	}

	injRes := r.Dispatch("session_inject", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-inject",
		"message":    "Prioritize fixing the auth test first",
	}))
	if injRes.IsError {
		t.Fatalf("session_inject failed: %v", injRes.Content)
	}
	if strings.Contains(injRes.Content[0].Text, "[A2M Human Injection]") {
		t.Fatalf("session_inject must not drain its own message")
	}

	// Next tool call receives the injected human guidance.
	nextRes := r.Dispatch("get_config", json.RawMessage(`{}`))
	if nextRes.IsError {
		t.Fatalf("get_config failed: %v", nextRes.Content)
	}
	if !strings.Contains(nextRes.Content[0].Text, "[A2M Human Injection]") || !strings.Contains(nextRes.Content[0].Text, "Prioritize fixing the auth test first") {
		t.Fatalf("expected human injection appended to next tool result, got: %s", nextRes.Content[0].Text)
	}

	// Subsequent tool call must not receive the already-drained message.
	afterRes := r.Dispatch("get_config", json.RawMessage(`{}`))
	if strings.Contains(afterRes.Content[0].Text, "[A2M Human Injection]") {
		t.Fatalf("expected drained message not to repeat, got: %s", afterRes.Content[0].Text)
	}
}

func TestAgenticPlaneCapabilitiesSearchAndActivate(t *testing.T) {
	r, tmp := newAgenticTestRegistry(t)

	// Add a plugin fixture under the isolated A2M_PLUGIN_ROOTS dir.
	plugDir := filepath.Join(tmp, "plugins", "demo-plugin")
	if err := os.MkdirAll(plugDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plugDir, "README.md"), []byte("# demo-plugin\nDemo plugin metadata"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}

	plugRes := r.Dispatch("plugins_list", json.RawMessage(`{}`))
	if plugRes.IsError || !strings.Contains(plugRes.Content[0].Text, "demo-plugin") {
		t.Fatalf("plugins_list missing demo-plugin: %+v", plugRes)
	}

	searchRes := r.Dispatch("capabilities_search", mustMarshal(t, map[string]interface{}{
		"query":   "golang",
		"kinds":   []string{KindCLI},
		"profile": "coding",
		"limit":   5,
	}))
	if searchRes.IsError || !strings.Contains(searchRes.Content[0].Text, `"name": "go"`) {
		t.Fatalf("capabilities_search failed to find go CLI: %+v", searchRes)
	}

	actRes := r.Dispatch("capabilities_activate", mustMarshal(t, map[string]interface{}{
		"tool_name": "go",
	}))
	if actRes.IsError || !strings.Contains(actRes.Content[0].Text, `"activated": true`) {
		t.Fatalf("capabilities_activate failed: %+v", actRes)
	}
	if !r.BM25Index().IsActivated("go") {
		t.Fatalf("expected BM25Index().IsActivated(\"go\") to be true")
	}

	searchAfter := r.Dispatch("capabilities_search", mustMarshal(t, map[string]interface{}{
		"query": "golang",
		"kinds": []string{KindCLI},
		"limit": 5,
	}))
	if searchAfter.IsError || !strings.Contains(searchAfter.Content[0].Text, `"activated": true`) {
		t.Fatalf("expected activated flag in search result after activation, got: %+v", searchAfter)
	}
}

func TestAgenticPlaneConcurrentSessionIsolation(t *testing.T) {
	r, tmp := newAgenticTestRegistry(t)

	// Two distinct MCP client sessions start independent durable sessions.
	if res := r.DispatchWithSession("client-a", "session_start", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-a",
		"title":      "Client A",
		"workspace":  tmp,
	})); res.IsError {
		t.Fatalf("client-a session_start failed: %v", res.Content)
	}
	if res := r.DispatchWithSession("client-b", "session_start", mustMarshal(t, map[string]interface{}{
		"session_id": "sess-b",
		"title":      "Client B",
		"workspace":  tmp,
	})); res.IsError {
		t.Fatalf("client-b session_start failed: %v", res.Content)
	}

	// Inject guidance ONLY into sess-a.
	if res := r.DispatchWithSession("client-a", "session_inject", mustMarshal(t, map[string]interface{}{
		"message": "Guidance solely for Client A",
	})); res.IsError {
		t.Fatalf("client-a session_inject failed: %v", res.Content)
	}

	// Client B runs a tool and must NOT see Client A's injection or record into sess-a.
	resB := r.DispatchWithSession("client-b", "shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "b-shell",
		"command":  "printf 'HELLO_B'",
	}))
	if resB.IsError {
		t.Fatalf("client-b shell_exec failed: %v", resB.Content)
	}
	if strings.Contains(resB.Content[0].Text, "Guidance solely for Client A") {
		t.Fatalf("cross-session leak: client-b received client-a's human injection")
	}

	// Client A runs a tool and MUST receive its own injection.
	resA := r.DispatchWithSession("client-a", "shell_exec", mustMarshal(t, map[string]interface{}{
		"shell_id": "a-shell",
		"command":  "printf 'HELLO_A'",
	}))
	if resA.IsError {
		t.Fatalf("client-a shell_exec failed: %v", resA.Content)
	}
	if !strings.Contains(resA.Content[0].Text, "[A2M Human Injection]") || !strings.Contains(resA.Content[0].Text, "Guidance solely for Client A") {
		t.Fatalf("expected client-a to receive its own injection, got: %s", resA.Content[0].Text)
	}

	// Verify observations were routed to their respective sessions only.
	sessA, err := r.SessionStore().Get("sess-a")
	if err != nil {
		t.Fatalf("get sess-a: %v", err)
	}
	sessB, err := r.SessionStore().Get("sess-b")
	if err != nil {
		t.Fatalf("get sess-b: %v", err)
	}
	if len(sessB.Observations) != 1 || !strings.Contains(sessB.Observations[0].ResultPreview, "HELLO_B") {
		t.Fatalf("expected sess-b to contain only HELLO_B observation, got: %+v", sessB.Observations)
	}
	foundA := false
	for _, obs := range sessA.Observations {
		if strings.Contains(obs.ResultPreview, "HELLO_B") {
			t.Fatalf("cross-session leak: sess-a recorded client-b's observation")
		}
		if strings.Contains(obs.ResultPreview, "HELLO_A") {
			foundA = true
		}
	}
	if !foundA {
		t.Fatalf("expected sess-a to record HELLO_A observation, got: %+v", sessA.Observations)
	}

	// Stopping client-a's session leaves client-b's binding intact.
	if res := r.DispatchWithSession("client-a", "session_stop", json.RawMessage(`{}`)); res.IsError {
		t.Fatalf("client-a session_stop failed: %v", res.Content)
	}
	statusB := r.DispatchWithSession("client-b", "session_status", json.RawMessage(`{}`))
	if statusB.IsError || !strings.Contains(statusB.Content[0].Text, `"session_id": "sess-b"`) {
		t.Fatalf("expected client-b active session to remain sess-b, got: %+v", statusB)
	}
}
