package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/approval"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/session"
)

func isSessionMetaReadTool(name string) bool {
	switch name {
	case "session_events", "session_ledger", "session_recall", "session_status", "session_list":
		return true
	default:
		return false
	}
}

func (r *Registry) recordToolObservation(sessionID, toolName string, args json.RawMessage, res ToolCallResult) {
	var stepID string
	var meta struct {
		StepID string `json:"step_id"`
	}
	if len(args) > 0 {
		_ = json.Unmarshal(args, &meta)
		stepID = meta.StepID
	}

	var parts []string
	for _, c := range res.Content {
		if c.Text != "" {
			parts = append(parts, c.Text)
		}
	}
	fullOutput := strings.Join(parts, "\n")

	var allowedDirs []string
	if r.configMgr != nil {
		allowedDirs = r.configMgr.GetConfig().AllowedDirectories
	}
	classTool := toolName
	if toolName == "shell_exec" {
		classTool = "execute_command"
	}
	isMutating := approval.ClassifyAction(classTool, args, allowedDirs) != approval.ClassReadOnly
	_, _ = r.sessionStore.RecordObservation(sessionID, stepID, toolName, string(args), fullOutput, isMutating, !res.IsError)
}

func (r *Registry) ensureBM25Index() *BM25Index {
	r.mu.Lock()
	idx := r.bm25Index
	if idx == nil {
		idx = NewBM25Index()
		r.bm25Index = idx
	}
	built := r.bm25Built
	r.bm25Built = true
	r.mu.Unlock()

	if !built {
		idx.BuildFromWorkspace(r.capabilityWorkspace())
	}
	return idx
}

func (r *Registry) getActiveSessionID(dispatchSessionID string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.activeSessions == nil {
		return ""
	}
	return r.activeSessions[dispatchSessionID]
}

func (r *Registry) setActiveSessionID(dispatchSessionID, id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.activeSessions == nil {
		r.activeSessions = make(map[string]string)
	}
	if id == "" {
		delete(r.activeSessions, dispatchSessionID)
		return
	}
	r.activeSessions[dispatchSessionID] = id
}

func (r *Registry) resolveSessionID(dispatchSessionID, requested string) string {
	if id := strings.TrimSpace(requested); id != "" {
		return id
	}
	return r.getActiveSessionID(dispatchSessionID)
}

func (r *Registry) requireSessionStore() (*session.Store, error) {
	if r.sessionStore == nil {
		return nil, fmt.Errorf("session store is unavailable")
	}
	return r.sessionStore, nil
}

func (r *Registry) requireApprovalBroker() (*approval.Broker, error) {
	if r.approvalBroker == nil {
		return nil, fmt.Errorf("approval broker is unavailable")
	}
	return r.approvalBroker, nil
}

func jsonToolResult(v interface{}) ToolCallResult {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return ErrorResult(err.Error())
	}
	return TextResult(string(b))
}

func (r *Registry) registerAgenticPlane() {
	shellExecSchema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"shell_id":    map[string]interface{}{"type": "string", "description": "Persistent shell ID (default: main)"},
			"command":     map[string]interface{}{"type": "string", "description": "Command to execute"},
			"cwd":         map[string]interface{}{"type": "string", "description": "Optional working directory override"},
			"timeout_ms":  map[string]interface{}{"type": "number", "description": "Execution timeout in milliseconds"},
			"async":       map[string]interface{}{"type": "boolean", "description": "Run asynchronously and return operation_id"},
			"approval_id": map[string]interface{}{"type": "string", "description": "Approved proposal request_id for gated commands"},
		},
		"required": []string{"command"},
	}
	shellExecSchemaBytes, _ := json.Marshal(shellExecSchema)

	// 1. shell_exec
	r.registerWithSession(
		ToolDefinition{
			Name:        "shell_exec",
			Description: "Execute a command in a persistent shell that preserves working directory and environment variables.",
			InputSchema: shellExecSchema,
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			if r.persistentShells == nil {
				return ErrorResult("persistent shell manager is unavailable"), nil
			}
			var params struct {
				ShellID    string `json:"shell_id"`
				Command    string `json:"command"`
				Cwd        string `json:"cwd"`
				TimeoutMs  int    `json:"timeout_ms"`
				Async      bool   `json:"async"`
				ApprovalID string `json:"approval_id"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			if strings.TrimSpace(params.Command) == "" {
				return ErrorResult("command is required"), nil
			}

			canonicalArgs := struct {
				ShellID   string `json:"shell_id,omitempty"`
				Command   string `json:"command"`
				Cwd       string `json:"cwd,omitempty"`
				TimeoutMs int    `json:"timeout_ms,omitempty"`
				Async     bool   `json:"async,omitempty"`
			}{
				ShellID:   params.ShellID,
				Command:   params.Command,
				Cwd:       params.Cwd,
				TimeoutMs: params.TimeoutMs,
				Async:     params.Async,
			}
			canonicalBytes, err := json.Marshal(canonicalArgs)
			if err != nil {
				return ErrorResult(fmt.Sprintf("failed to canonicalize arguments: %v", err)), nil
			}

			if r.approvalBroker != nil {
				var allowedDirs []string
				if r.configMgr != nil {
					allowedDirs = r.configMgr.GetConfig().AllowedDirectories
				}
				class := approval.ClassifyAction("execute_command", canonicalBytes, allowedDirs)
				if class == approval.ClassRequiresApproval {
					sessID := r.getActiveSessionID(dispatchSessionID)
					approveAll := false
					if sessID != "" && r.sessionStore != nil {
						if sess, getErr := r.sessionStore.Get(sessID); getErr == nil && sess != nil {
							approveAll = sess.ApproveAll
						}
					}
					if !approveAll {
						proposalSessID := sessID
						if proposalSessID == "" {
							proposalSessID = strings.TrimSpace(dispatchSessionID)
						}
						if proposalSessID == "" {
							proposalSessID = "default"
						}
						if strings.TrimSpace(params.ApprovalID) == "" {
							reason := "command requires explicit user approval"
							if strings.TrimSpace(params.Cwd) != "" {
								reason = "destructive shell command or cwd outside allowedDirectories requires explicit user approval"
							}
							prop, propErr := r.approvalBroker.Propose(proposalSessID, "shell_exec", canonicalBytes, shellExecSchemaBytes, reason)
							if propErr != nil {
								return ErrorResult(fmt.Sprintf("failed to create approval proposal: %v", propErr)), nil
							}
							return jsonToolResult(map[string]interface{}{
								"status":     "approval_required",
								"request_id": prop.RequestID,
								"session_id": prop.SessionID,
								"tool_name":  prop.ToolName,
								"reason":     prop.Reason,
								"expires_at": prop.ExpiresAt,
							}), nil
						}
						if claimErr := r.approvalBroker.ClaimApproved(params.ApprovalID, proposalSessID, "shell_exec", canonicalBytes, shellExecSchemaBytes); claimErr != nil {
							return ErrorResult(fmt.Sprintf("approval claim failed: %v", claimErr)), nil
						}
					}
				}
			}

			if params.Async {
				op, opErr := r.persistentShells.ExecAsync(params.ShellID, params.Command, params.Cwd, params.TimeoutMs)
				if opErr != nil {
					return ErrorResult(opErr.Error()), nil
				}
				return jsonToolResult(op), nil
			}

			res, execErr := r.persistentShells.Exec(params.ShellID, params.Command, params.Cwd, params.TimeoutMs)
			if execErr != nil {
				return ErrorResult(execErr.Error()), nil
			}
			out := jsonToolResult(res)
			out.IsError = !res.Success
			return out, nil
		},
	)

	// 2. shell_poll
	r.register(
		ToolDefinition{
			Name:        "shell_poll",
			Description: "Poll the status and output of an asynchronous persistent shell operation.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"operation_id": map[string]interface{}{"type": "string", "description": "Async operation ID"},
				},
				"required": []string{"operation_id"},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			if r.persistentShells == nil {
				return ErrorResult("persistent shell manager is unavailable"), nil
			}
			var params struct {
				OperationID string `json:"operation_id"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			op, ok := r.persistentShells.Poll(params.OperationID)
			if !ok {
				return ErrorResult(fmt.Sprintf("unknown operation_id: %s", params.OperationID)), nil
			}
			return jsonToolResult(op), nil
		},
	)

	// 3. shell_cancel
	r.register(
		ToolDefinition{
			Name:        "shell_cancel",
			Description: "Cancel a running asynchronous persistent shell operation.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"operation_id": map[string]interface{}{"type": "string", "description": "Async operation ID"},
				},
				"required": []string{"operation_id"},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			if r.persistentShells == nil {
				return ErrorResult("persistent shell manager is unavailable"), nil
			}
			var params struct {
				OperationID string `json:"operation_id"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			if err := r.persistentShells.Cancel(params.OperationID); err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(map[string]interface{}{
				"operation_id": params.OperationID,
				"status":       "cancelling",
			}), nil
		},
	)

	// 4. shell_list
	r.register(
		ToolDefinition{
			Name:        "shell_list",
			Description: "List active persistent shells and their tracked working directories.",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			if r.persistentShells == nil {
				return ErrorResult("persistent shell manager is unavailable"), nil
			}
			return jsonToolResult(map[string]interface{}{
				"shells": r.persistentShells.ListShells(),
			}), nil
		},
	)

	// 5. session_start
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_start",
			Description: "Start a durable coding session and bind it to the calling MCP client session. Agent-supplied approve_all is ignored; approvals must be granted by the human operator.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id":   map[string]interface{}{"type": "string"},
					"title":        map[string]interface{}{"type": "string"},
					"workspace":    map[string]interface{}{"type": "string"},
					"requirements": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID    string   `json:"session_id"`
				Title        string   `json:"title"`
				Workspace    string   `json:"workspace"`
				Requirements []string `json:"requirements"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &params); err != nil {
					return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
				}
			}
			// Never allow an agent to disable approval gating via approve_all=true.
			sess, err := store.Start(params.SessionID, params.Title, params.Workspace, params.Requirements, false)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			r.setActiveSessionID(dispatchSessionID, sess.ID)
			if r.hookEngine != nil {
				_ = r.hookEngine.SessionStart(context.Background(), sess.ID)
			}
			return jsonToolResult(sess), nil
		},
	)

	// 6. session_status
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_status",
			Description: "Get the current durable state of a coding session.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &params)
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			sess, err := store.Get(sessID)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(sess), nil
		},
	)

	// 7. session_list
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_list",
			Description: "List all durable coding sessions sorted by most recently updated.",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			sessions, err := store.List()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(map[string]interface{}{
				"active_session_id": r.getActiveSessionID(dispatchSessionID),
				"sessions":          sessions,
			}), nil
		},
	)

	// 8. session_pause
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_pause",
			Description: "Pause an active coding session.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"reason":     map[string]interface{}{"type": "string"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
				Reason    string `json:"reason"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &params)
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			sess, err := store.Transition(sessID, session.StatusPaused, params.Reason)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(sess), nil
		},
	)

	// 9. session_resume
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_resume",
			Description: "Resume a paused or interrupted coding session and bind it to the calling MCP client session.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &params)
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required"), nil
			}
			sess, err := store.Transition(sessID, session.StatusRunning, "resumed")
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			r.setActiveSessionID(dispatchSessionID, sess.ID)
			return jsonToolResult(sess), nil
		},
	)

	// 10. session_stop
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_stop",
			Description: "Stop a coding session and revoke any pending or unclaimed approvals.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"reason":     map[string]interface{}{"type": "string"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
				Reason    string `json:"reason"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &params)
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			sess, err := store.Transition(sessID, session.StatusStopped, params.Reason)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			if r.approvalBroker != nil {
				r.approvalBroker.RevokeSession(sessID)
			}
			if r.getActiveSessionID(dispatchSessionID) == sessID {
				r.setActiveSessionID(dispatchSessionID, "")
			}
			return jsonToolResult(sess), nil
		},
	)

	// 11. session_checkpoint
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_checkpoint",
			Description: "Record or update a step checkpoint with verified facts and observation evidence IDs.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id":        map[string]interface{}{"type": "string"},
					"step_id":           map[string]interface{}{"type": "string"},
					"description":       map[string]interface{}{"type": "string"},
					"profile":           map[string]interface{}{"type": "string"},
					"status":            map[string]interface{}{"type": "string"},
					"state_left":        map[string]interface{}{"type": "string"},
					"verified_facts":    map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"evidence_ids":      map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"uncertain_call_id": map[string]interface{}{"type": "string"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID       string   `json:"session_id"`
				StepID          string   `json:"step_id"`
				Description     string   `json:"description"`
				Profile         string   `json:"profile"`
				Status          string   `json:"status"`
				StateLeft       string   `json:"state_left"`
				VerifiedFacts   []string `json:"verified_facts"`
				EvidenceIDs     []string `json:"evidence_ids"`
				UncertainCallID string   `json:"uncertain_call_id"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			sess, err := store.UpsertStep(sessID, session.Step{
				ID:              params.StepID,
				Description:     params.Description,
				Profile:         params.Profile,
				Status:          params.Status,
				StateLeft:       params.StateLeft,
				VerifiedFacts:   params.VerifiedFacts,
				EvidenceIDs:     params.EvidenceIDs,
				UncertainCallID: params.UncertainCallID,
			})
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			if r.hookEngine != nil {
				_ = r.hookEngine.SessionCheckpoint(context.Background(), sessID)
			}
			return jsonToolResult(sess), nil
		},
	)

	// 12. session_ledger
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_ledger",
			Description: "Build a compact step ledger for long-horizon context efficiency.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id":          map[string]interface{}{"type": "string"},
					"dependency_step_ids": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID         string   `json:"session_id"`
				DependencyStepIDs []string `json:"dependency_step_ids"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &params); err != nil {
					return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
				}
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			ledger, err := store.BuildLedger(sessID, params.DependencyStepIDs)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(ledger), nil
		},
	)

	// 13. session_recall
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_recall",
			Description: "Recall a bounded 6,000-char page of a stored observation artifact.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"obs_id":     map[string]interface{}{"type": "string"},
					"offset":     map[string]interface{}{"type": "number"},
				},
				"required": []string{"obs_id"},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
				ObsID     string `json:"obs_id"`
				Offset    int    `json:"offset"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			page, err := store.RecallObservation(sessID, params.ObsID, params.Offset)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(page), nil
		},
	)

	// 14. session_handoff
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_handoff",
			Description: "Record a 5-section structured context-compaction handoff snapshot.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id":                map[string]interface{}{"type": "string"},
					"objective_and_constraints": map[string]interface{}{"type": "string"},
					"verified_progress":         map[string]interface{}{"type": "string"},
					"working_state":             map[string]interface{}{"type": "string"},
					"unresolved_details":        map[string]interface{}{"type": "string"},
					"remaining_work":            map[string]interface{}{"type": "string"},
				},
				"required": []string{"objective_and_constraints", "verified_progress"},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID               string `json:"session_id"`
				ObjectiveAndConstraints string `json:"objective_and_constraints"`
				VerifiedProgress        string `json:"verified_progress"`
				WorkingState            string `json:"working_state"`
				UnresolvedDetails       string `json:"unresolved_details"`
				RemainingWork           string `json:"remaining_work"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			handoff, err := store.RecordHandoff(sessID, session.Handoff{
				ObjectiveAndConstraints: params.ObjectiveAndConstraints,
				VerifiedProgress:        params.VerifiedProgress,
				WorkingState:            params.WorkingState,
				UnresolvedDetails:       params.UnresolvedDetails,
				RemainingWork:           params.RemainingWork,
			})
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(handoff), nil
		},
	)

	// 15. session_events
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_events",
			Description: "Read monotonic append-only audit events for a coding session.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"after_seq":  map[string]interface{}{"type": "number"},
					"limit":      map[string]interface{}{"type": "number"},
				},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
				AfterSeq  int64  `json:"after_seq"`
				Limit     int    `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &params); err != nil {
					return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
				}
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			events, err := store.Events(sessID, params.AfterSeq, params.Limit)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(map[string]interface{}{
				"session_id": sessID,
				"events":     events,
			}), nil
		},
	)

	// 16. session_inject
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_inject",
			Description: "Queue a human guidance message to be delivered on the next tool call in the session.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"message":    map[string]interface{}{"type": "string"},
				},
				"required": []string{"message"},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
				Message   string `json:"message"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			sess, err := store.InjectMessage(sessID, params.Message)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			return jsonToolResult(map[string]interface{}{
				"session_id":       sess.ID,
				"pending_messages": len(sess.PendingMessages),
				"status":           "queued",
			}), nil
		},
	)

	// 17. session_complete
	r.registerWithSession(
		ToolDefinition{
			Name:        "session_complete",
			Description: "Complete a coding session after verifying no pending approvals, all steps completed, and requirement evidence IDs.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
					"conclusion": map[string]interface{}{"type": "string"},
					"requirements": map[string]interface{}{
						"type": "array",
						"items": map[string]interface{}{
							"type": "object",
							"properties": map[string]interface{}{
								"id":           map[string]interface{}{"type": "string"},
								"description":  map[string]interface{}{"type": "string"},
								"status":       map[string]interface{}{"type": "string"},
								"evidence_ids": map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
							},
						},
					},
				},
				"required": []string{"conclusion"},
			},
		},
		func(dispatchSessionID string, args json.RawMessage) (ToolCallResult, error) {
			store, err := r.requireSessionStore()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID    string                `json:"session_id"`
				Conclusion   string                `json:"conclusion"`
				Requirements []session.Requirement `json:"requirements"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			sessID := r.resolveSessionID(dispatchSessionID, params.SessionID)
			if sessID == "" {
				return ErrorResult("session_id is required (no active session)"), nil
			}
			openApprovals := 0
			if r.approvalBroker != nil {
				openApprovals = r.approvalBroker.PendingCount(sessID)
			}
			sess, err := store.CompleteSession(sessID, session.CompletionAssessment{
				Conclusion:   params.Conclusion,
				Requirements: params.Requirements,
			}, openApprovals)
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			if r.getActiveSessionID(dispatchSessionID) == sessID {
				r.setActiveSessionID(dispatchSessionID, "")
			}
			return jsonToolResult(sess), nil
		},
	)

	// 18. capabilities_search
	r.register(
		ToolDefinition{
			Name:        "capabilities_search",
			Description: "Search indexed skills, plugins, MCP tools, and curated CLIs using BM25 ranking.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"query":   map[string]interface{}{"type": "string"},
					"kinds":   map[string]interface{}{"type": "array", "items": map[string]interface{}{"type": "string"}},
					"profile": map[string]interface{}{"type": "string"},
					"limit":   map[string]interface{}{"type": "number"},
				},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			var params struct {
				Query   string   `json:"query"`
				Kinds   []string `json:"kinds"`
				Profile string   `json:"profile"`
				Limit   int      `json:"limit"`
			}
			if len(args) > 0 {
				if err := json.Unmarshal(args, &params); err != nil {
					return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
				}
			}
			idx := r.ensureBM25Index()
			matches := idx.Search(params.Query, params.Kinds, params.Profile, params.Limit)
			return jsonToolResult(map[string]interface{}{
				"count":   len(matches),
				"matches": matches,
			}), nil
		},
	)

	// 19. capabilities_activate
	r.register(
		ToolDefinition{
			Name:        "capabilities_activate",
			Description: "Dynamically mark a deferred capability or tool name as active without restarting the gateway.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"tool_name": map[string]interface{}{"type": "string"},
				},
				"required": []string{"tool_name"},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			var params struct {
				ToolName string `json:"tool_name"`
			}
			if err := json.Unmarshal(args, &params); err != nil {
				return ErrorResult(fmt.Sprintf("invalid arguments: %v", err)), nil
			}
			name := strings.TrimSpace(params.ToolName)
			if name == "" {
				return ErrorResult("tool_name is required"), nil
			}
			idx := r.ensureBM25Index()
			idx.ActivateTool(name)
			return jsonToolResult(map[string]interface{}{
				"tool_name":    name,
				"activated":    idx.IsActivated(name),
				"total_active": len(idx.ActivatedTools()),
			}), nil
		},
	)

	// 20. plugins_list
	r.register(
		ToolDefinition{
			Name:        "plugins_list",
			Description: "List discovered read-only plugin metadata from configured plugin roots.",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			plugins := DiscoverPlugins()
			return jsonToolResult(map[string]interface{}{
				"count":   len(plugins),
				"plugins": plugins,
			}), nil
		},
	)

	// 21. hooks_list
	r.register(
		ToolDefinition{
			Name:        "hooks_list",
			Description: "List loaded declarative lifecycle hooks and their configuration sources.",
			InputSchema: map[string]interface{}{
				"type":       "object",
				"properties": map[string]interface{}{},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			if r.hookEngine == nil {
				return jsonToolResult(map[string]interface{}{
					"hooks":   []interface{}{},
					"sources": []string{},
				}), nil
			}
			return jsonToolResult(map[string]interface{}{
				"hooks":   r.hookEngine.Hooks(),
				"sources": r.hookEngine.Sources(),
			}), nil
		},
	)

	// 22. approval_list
	r.register(
		ToolDefinition{
			Name:        "approval_list",
			Description: "List pending approval proposals, optionally filtered by session_id.",
			InputSchema: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"session_id": map[string]interface{}{"type": "string"},
				},
			},
		},
		func(args json.RawMessage) (ToolCallResult, error) {
			broker, err := r.requireApprovalBroker()
			if err != nil {
				return ErrorResult(err.Error()), nil
			}
			var params struct {
				SessionID string `json:"session_id"`
			}
			if len(args) > 0 {
				_ = json.Unmarshal(args, &params)
			}
			pending := broker.ListPending(params.SessionID)
			return jsonToolResult(map[string]interface{}{
				"count":     len(pending),
				"proposals": pending,
			}), nil
		},
	)
}
