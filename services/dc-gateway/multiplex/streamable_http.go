package multiplex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/mcp"
)

const (
	streamableMCPProtocolVersion = "2025-06-18"
	maxMCPRequestBodyBytes       = 8 * 1024 * 1024
)

type streamableSession struct {
	id              string
	protocolVersion string
	createdAt       time.Time
}

func negotiateProtocolVersion(rawParams json.RawMessage) string {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	if len(rawParams) > 0 && json.Unmarshal(rawParams, &params) == nil {
		switch strings.TrimSpace(params.ProtocolVersion) {
		case "2025-06-18", "2025-03-26", "2024-11-05":
			return strings.TrimSpace(params.ProtocolVersion)
		}
	}
	return streamableMCPProtocolVersion
}

func (s *Server) dispatchMCPRequest(sessionID string, req mcp.Request, defaultProto string) (mcp.Response, bool) {
	// JSON-RPC notifications (no id) do not expect a response payload.
	isNotification := req.ID == nil || strings.HasPrefix(req.Method, "notifications/")
	if isNotification {
		return mcp.Response{}, false
	}

	switch req.Method {
	case "initialize":
		proto := negotiateProtocolVersion(req.Params)
		if proto == "" {
			proto = defaultProto
		}
		return mcp.Response{
			JsonRpc: "2.0",
			ID:      req.ID,
			Result: mcp.InitializeResult{
				ProtocolVersion: proto,
				Capabilities: map[string]interface{}{
					"tools": map[string]interface{}{},
				},
				ServerInfo: mcp.ServerInfo{
					Name:    "io.github.a2m/a2m-mcp",
					Version: AppVersion,
				},
				Instructions: "A2M (Agent to Machine) Multi-Party Server provides terminal execution, fast search, surgical file editing, and curated capability drivers (including ui_21st for 21st.dev UI discovery/generation/CLI, capabilities_list, and skills_find) under user control.",
			},
		}, true

	case "ping":
		return mcp.Response{
			JsonRpc: "2.0",
			ID:      req.ID,
			Result:  map[string]interface{}{},
		}, true

	case "tools/list":
		return mcp.Response{
			JsonRpc: "2.0",
			ID:      req.ID,
			Result: map[string]interface{}{
				"tools": s.registry.ListTools(),
			},
		}, true

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return mcp.Response{
				JsonRpc: "2.0",
				ID:      req.ID,
				Error: &mcp.ErrorObject{
					Code:    -32602,
					Message: fmt.Sprintf("Invalid params: %v", err),
				},
			}, true
		}
		result := s.registry.DispatchWithSession(sessionID, params.Name, params.Arguments)
		return mcp.Response{
			JsonRpc: "2.0",
			ID:      req.ID,
			Result:  result,
		}, true

	default:
		return mcp.Response{
			JsonRpc: "2.0",
			ID:      req.ID,
			Error: &mcp.ErrorObject{
				Code:    -32601,
				Message: fmt.Sprintf("Method not found: %s", req.Method),
			},
		}, true
	}
}

func isRemoteHTTPRequest(r *http.Request) bool {
	if !isLoopbackHost(stripHostPort(r.Host)) {
		return true
	}
	if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" && !isLoopbackHost(stripHostPort(xfh)) {
		return true
	}
	if strings.TrimSpace(r.Header.Get("CF-Connecting-IP")) != "" {
		return true
	}
	return false
}

func extractBearerToken(r *http.Request) string {
	authHeader := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authHeader) > 7 && strings.EqualFold(authHeader[:7], "Bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	if tok := strings.TrimSpace(r.Header.Get("X-Auth-Token")); tok != "" {
		return tok
	}
	return ""
}

func (s *Server) authenticateMCPRequest(r *http.Request) (authenticated bool, viaOAuth bool) {
	token := extractBearerToken(r)
	if token != "" {
		if s.oauthServer != nil && s.oauthServer.ValidateAccessToken(token) {
			return true, true
		}
		if s.authMgr != nil && s.authMgr.IsEnabled() && s.authMgr.ValidateToken(token) {
			return true, false
		}
		// Reject invalid explicit bearer token even on loopback.
		return false, false
	}

	// Remote requests (e.g. via Cloudflare Tunnel) always require authentication.
	if isRemoteHTTPRequest(r) {
		return false, false
	}
	// Loopback requests honor the local authenticator setting.
	if s.authMgr != nil && s.authMgr.IsEnabled() {
		return false, false
	}
	return true, false
}

func (s *Server) writeMCPUnauthorized(w http.ResponseWriter, r *http.Request) {
	base := s.baseURLForRequest(r)
	w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata="%s/.well-known/oauth-protected-resource"`, base))
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             "unauthorized",
		"error_description": "valid OAuth 2.1 or bearer access token required",
	})
}

// handleMCP implements the MCP Streamable HTTP transport (2025-03-26 / 2025-06-18)
// compatible with Gemini Web, Gemini Enterprise, Claude, ChatGPT Connectors, and standard MCP clients.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	okAuth, viaOAuth := s.authenticateMCPRequest(r)
	if !okAuth {
		s.writeMCPUnauthorized(w, r)
		return
	}

	switch r.Method {
	case http.MethodDelete:
		sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
		if sessionID != "" {
			s.mu.Lock()
			delete(s.mcpSessions, sessionID)
			s.mu.Unlock()
			if s.authMgr != nil {
				s.authMgr.RemoveSession(sessionID)
			}
		}
		w.WriteHeader(http.StatusNoContent)
		return

	case http.MethodGet:
		if !strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/event-stream") {
			http.Error(w, "Method Not Allowed: Accept header must include text/event-stream", http.StatusMethodNotAllowed)
			return
		}
		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache, no-transform")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		if sid := strings.TrimSpace(r.Header.Get("Mcp-Session-Id")); sid != "" {
			w.Header().Set("Mcp-Session-Id", sid)
		}
		_, _ = fmt.Fprint(w, ": connected\n\n")
		flusher.Flush()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case <-ticker.C:
				_, _ = fmt.Fprint(w, ": keepalive\n\n")
				flusher.Flush()
			}
		}

	case http.MethodPost:
		s.handleMCPPost(w, r, viaOAuth)
		return

	default:
		http.Error(w, fmt.Sprintf("Method %s not allowed", r.Method), http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleMCPPost(w http.ResponseWriter, r *http.Request, viaOAuth bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxMCPRequestBodyBytes+1))
	if err != nil {
		http.Error(w, "Error reading request body", http.StatusBadRequest)
		return
	}
	if len(body) > maxMCPRequestBodyBytes {
		http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
		return
	}

	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		http.Error(w, "Empty JSON-RPC body", http.StatusBadRequest)
		return
	}

	var requests []mcp.Request
	isBatch := trimmed[0] == '['
	if isBatch {
		if err := json.Unmarshal(trimmed, &requests); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON-RPC batch: %v", err), http.StatusBadRequest)
			return
		}
	} else {
		var single mcp.Request
		if err := json.Unmarshal(trimmed, &single); err != nil {
			http.Error(w, fmt.Sprintf("Invalid JSON-RPC: %v", err), http.StatusBadRequest)
			return
		}
		requests = []mcp.Request{single}
	}

	sessionID := strings.TrimSpace(r.Header.Get("Mcp-Session-Id"))
	protoVersion := strings.TrimSpace(r.Header.Get("MCP-Protocol-Version"))
	if protoVersion == "" {
		protoVersion = streamableMCPProtocolVersion
	}

	if sessionID == "" {
		sessionID = generateID()
		s.mu.Lock()
		if s.mcpSessions == nil {
			s.mcpSessions = make(map[string]*streamableSession)
		}
		s.mcpSessions[sessionID] = &streamableSession{
			id:              sessionID,
			protocolVersion: protoVersion,
			createdAt:       time.Now(),
		}
		s.mu.Unlock()
	}

	// Ensure tool-level authorization recognizes valid HTTP Bearer / OAuth sessions.
	if s.authMgr != nil && s.authMgr.IsEnabled() {
		if viaOAuth {
			s.authMgr.GrantSession(sessionID)
		} else if tok := extractBearerToken(r); tok != "" {
			s.authMgr.AuthenticateSession(sessionID, tok)
		}
	}

	var responses []mcp.Response
	for _, req := range requests {
		if req.Method == "initialize" {
			protoVersion = negotiateProtocolVersion(req.Params)
			s.mu.Lock()
			if s.mcpSessions == nil {
				s.mcpSessions = make(map[string]*streamableSession)
			}
			s.mcpSessions[sessionID] = &streamableSession{
				id:              sessionID,
				protocolVersion: protoVersion,
				createdAt:       time.Now(),
			}
			s.mu.Unlock()
		}
		if resp, hasResp := s.dispatchMCPRequest(sessionID, req, protoVersion); hasResp {
			responses = append(responses, resp)
		}
	}

	w.Header().Set("Mcp-Session-Id", sessionID)
	w.Header().Set("MCP-Protocol-Version", protoVersion)

	if len(responses) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	if isBatch {
		_ = json.NewEncoder(w).Encode(responses)
		return
	}
	_ = json.NewEncoder(w).Encode(responses[0])
}
