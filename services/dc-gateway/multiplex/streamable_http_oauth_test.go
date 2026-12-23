package multiplex

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/auth"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/config"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/mcp"
	"github.com/imMamdouhaboammar/a2m/services/dc-gateway/process"
)

func newTestPublicMCPServer(t *testing.T, publicURL string, requireLocalAuth bool) (*Server, *http.ServeMux) {
	t.Helper()
	tmpDir := t.TempDir()
	cfgMgr := config.NewConfigManager(tmpDir + "/config.json")
	sup := process.NewSupervisor()
	authMgr := auth.NewAuthenticator("local-static-token", auth.RoleAdmin, requireLocalAuth)
	reg := mcp.NewRegistry(sup, nil, cfgMgr, authMgr)
	t.Cleanup(func() { reg.Close() })

	srv := &Server{
		registry:          reg,
		supervisor:        sup,
		authMgr:           authMgr,
		oauthServer:       NewOAuthServer(tmpDir, "TEST-PAIR-CODE-9999"),
		sessions:          make(map[string]*sseSession),
		mcpSessions:       make(map[string]*streamableSession),
		publicTunnelURL:   publicURL,
		publicTunnelState: "Connected",
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/mcp", srv.publicSecurityMiddleware(srv.handleMCP, http.MethodPost, http.MethodGet, http.MethodDelete))
	mux.HandleFunc("/.well-known/oauth-protected-resource", srv.publicSecurityMiddleware(srv.handleOAuthProtectedResource, http.MethodGet))
	mux.HandleFunc("/.well-known/oauth-authorization-server", srv.publicSecurityMiddleware(srv.handleOAuthAuthorizationServer, http.MethodGet))
	mux.HandleFunc("/oauth/register", srv.publicSecurityMiddleware(srv.handleOAuthRegister, http.MethodPost))
	mux.HandleFunc("/oauth/authorize", srv.publicSecurityMiddleware(srv.handleOAuthAuthorize, http.MethodGet, http.MethodPost))
	mux.HandleFunc("/oauth/token", srv.publicSecurityMiddleware(srv.handleOAuthToken, http.MethodPost))
	mux.HandleFunc("/api/status", srv.securityMiddleware(srv.handleStatus, http.MethodGet))
	mux.HandleFunc("/", srv.securityMiddleware(srv.handleDashboard, http.MethodGet))
	return srv, mux
}

func pkcePair(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func TestGeminiOAuthAndStreamableMCPFlow(t *testing.T) {
	const publicOrigin = "https://gemini-bridge.trycloudflare.com"
	const publicHost = "gemini-bridge.trycloudflare.com"
	const geminiRedirect = "https://vertexaisearch.cloud.google.com/oauth-redirect"

	_, mux := newTestPublicMCPServer(t, publicOrigin, false)

	// 1. Unauthenticated remote POST /mcp returns 401 + RFC 9728 WWW-Authenticate header
	unauthReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	unauthReq.Host = publicHost
	unauthReq.Header.Set("X-Forwarded-Proto", "https")
	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated remote /mcp, got %d: %s", unauthRec.Code, unauthRec.Body.String())
	}
	wwwAuth := unauthRec.Header().Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, publicOrigin+"/.well-known/oauth-protected-resource") {
		t.Fatalf("expected RFC 9728 WWW-Authenticate header, got %q", wwwAuth)
	}

	// 2. Protected resource & authorization server discovery
	prReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-protected-resource", nil)
	prReq.Host = publicHost
	prRec := httptest.NewRecorder()
	mux.ServeHTTP(prRec, prReq)
	if prRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for protected-resource metadata, got %d", prRec.Code)
	}
	var prMeta map[string]interface{}
	if err := json.Unmarshal(prRec.Body.Bytes(), &prMeta); err != nil {
		t.Fatalf("unmarshal protected-resource: %v", err)
	}
	if prMeta["resource"] != publicOrigin+"/mcp" {
		t.Fatalf("unexpected resource metadata: %v", prMeta["resource"])
	}

	asReq := httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil)
	asReq.Host = publicHost
	asRec := httptest.NewRecorder()
	mux.ServeHTTP(asRec, asReq)
	if asRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for authorization-server metadata, got %d", asRec.Code)
	}

	// 3. DCR rejects untrusted redirect_uri and accepts Gemini redirect_uri
	badDCR := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"client_name":"Evil","redirect_uris":["https://evil.example/cb"]}`))
	badDCR.Host = publicHost
	badDCRRec := httptest.NewRecorder()
	mux.ServeHTTP(badDCRRec, badDCR)
	if badDCRRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for untrusted redirect_uri, got %d", badDCRRec.Code)
	}

	dcrBody := `{"client_name":"Google Gemini","redirect_uris":["` + geminiRedirect + `","https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-0f2d7ccaeef45ef7c367ec42","https://oauth-redirect-sandbox.googleusercontent.com/r/test","https://assistant.google.com/oauth/callback"],"token_endpoint_auth_method":"none"}`
	dcrReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(dcrBody))
	dcrReq.Host = publicHost
	dcrRec := httptest.NewRecorder()
	mux.ServeHTTP(dcrRec, dcrReq)
	if dcrRec.Code != http.StatusCreated {
		t.Fatalf("expected 201 for Gemini DCR, got %d: %s", dcrRec.Code, dcrRec.Body.String())
	}
	var clientResp struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(dcrRec.Body.Bytes(), &clientResp); err != nil || clientResp.ClientID == "" {
		t.Fatalf("invalid DCR response: %s", dcrRec.Body.String())
	}

	// 4. Authorize POST with wrong passcode fails, valid passcode issues code
	verifier := "gemini-pkce-verifier-0123456789abcdef0123456789abcdef"
	challenge := pkcePair(verifier)

	form := url.Values{
		"client_id":             {clientResp.ClientID},
		"redirect_uri":          {geminiRedirect},
		"state":                 {"state-abc"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"scope":                 {"mcp:tools"},
		"decision":              {"approve"},
		"passcode":              {"WRONG-CODE"},
	}
	badAuthReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	badAuthReq.Host = publicHost
	badAuthReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	badAuthRec := httptest.NewRecorder()
	mux.ServeHTTP(badAuthRec, badAuthReq)
	if badAuthRec.Code != http.StatusOK || !strings.Contains(badAuthRec.Body.String(), "Invalid pairing code") {
		t.Fatalf("expected invalid pairing code page, got status %d", badAuthRec.Code)
	}
	if csp := badAuthRec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' https:") {
		t.Fatalf("expected CSP form-action to allow https redirects for Chromium, got %q", csp)
	}

	form.Set("passcode", "TEST-PAIR-CODE-9999")
	goodAuthReq := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader(form.Encode()))
	goodAuthReq.Host = publicHost
	goodAuthReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	goodAuthRec := httptest.NewRecorder()
	mux.ServeHTTP(goodAuthRec, goodAuthReq)
	if goodAuthRec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect on approval, got %d", goodAuthRec.Code)
	}
	loc, err := url.Parse(goodAuthRec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("invalid redirect location: %v", err)
	}
	authCode := loc.Query().Get("code")
	if authCode == "" || loc.Query().Get("state") != "state-abc" {
		t.Fatalf("missing code or state in redirect: %s", loc.String())
	}

	// 5. Token exchange with valid PKCE verifier succeeds; replay fails
	tokForm := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {authCode},
		"redirect_uri":  {geminiRedirect},
		"client_id":     {clientResp.ClientID},
		"code_verifier": {verifier},
	}
	tokReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	tokReq.Host = publicHost
	tokReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tokRec := httptest.NewRecorder()
	mux.ServeHTTP(tokRec, tokReq)
	if tokRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on token exchange, got %d: %s", tokRec.Code, tokRec.Body.String())
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
	}
	if err := json.Unmarshal(tokRec.Body.Bytes(), &tokResp); err != nil || tokResp.AccessToken == "" || tokResp.RefreshToken == "" {
		t.Fatalf("invalid token response: %s", tokRec.Body.String())
	}

	// Replay same code must fail
	replayReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(tokForm.Encode()))
	replayReq.Host = publicHost
	replayReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	replayRec := httptest.NewRecorder()
	mux.ServeHTTP(replayRec, replayReq)
	if replayRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on replayed auth code, got %d", replayRec.Code)
	}

	// 6. Authenticated Streamable HTTP initialize + notifications/initialized + tools/list + DELETE
	initPayload := `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"gemini","version":"1.0"}}}`
	initReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(initPayload))
	initReq.Host = publicHost
	initReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	initReq.Header.Set("Content-Type", "application/json")
	initReq.Header.Set("Origin", "https://gemini.google.com")
	initRec := httptest.NewRecorder()
	mux.ServeHTTP(initRec, initReq)
	if initRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /mcp initialize, got %d: %s", initRec.Code, initRec.Body.String())
	}
	sessionID := initRec.Header().Get("Mcp-Session-Id")
	if sessionID == "" {
		t.Fatalf("expected Mcp-Session-Id response header")
	}
	if initRec.Header().Get("MCP-Protocol-Version") != "2025-06-18" {
		t.Fatalf("expected protocol version 2025-06-18, got %q", initRec.Header().Get("MCP-Protocol-Version"))
	}

	notifReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	notifReq.Host = publicHost
	notifReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	notifReq.Header.Set("Mcp-Session-Id", sessionID)
	notifRec := httptest.NewRecorder()
	mux.ServeHTTP(notifRec, notifReq)
	if notifRec.Code != http.StatusAccepted {
		t.Fatalf("expected 202 for notifications/initialized, got %d", notifRec.Code)
	}

	listReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	listReq.Host = publicHost
	listReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	listReq.Header.Set("Mcp-Session-Id", sessionID)
	listRec := httptest.NewRecorder()
	mux.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for tools/list, got %d: %s", listRec.Code, listRec.Body.String())
	}
	if !bytes.Contains(listRec.Body.Bytes(), []byte(`"tools"`)) {
		t.Fatalf("expected tools array in response: %s", listRec.Body.String())
	}

	delReq := httptest.NewRequest(http.MethodDelete, "/mcp", nil)
	delReq.Host = publicHost
	delReq.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
	delReq.Header.Set("Mcp-Session-Id", sessionID)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("expected 204 on DELETE /mcp, got %d", delRec.Code)
	}

	// 7. Refresh token rotates access token
	refForm := url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {tokResp.RefreshToken},
		"client_id":     {clientResp.ClientID},
	}
	refReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(refForm.Encode()))
	refReq.Host = publicHost
	refReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	refRec := httptest.NewRecorder()
	mux.ServeHTTP(refRec, refReq)
	if refRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on refresh_token, got %d: %s", refRec.Code, refRec.Body.String())
	}
}

func TestPublicSurfaceIsolationBlocksDashboardOverTunnel(t *testing.T) {
	const publicOrigin = "https://isolated.trycloudflare.com"
	const publicHost = "isolated.trycloudflare.com"

	_, mux := newTestPublicMCPServer(t, publicOrigin, false)

	// Dashboard & /api/status must be 403 Forbidden over the public Cloudflare Tunnel host
	for _, path := range []string{"/", "/api/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Host = publicHost
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 for public host accessing %s, got %d", path, rec.Code)
		}
	}

	// Loopback /api/status still succeeds and exposes publicTunnel status
	localReq := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	localReq.Host = "127.0.0.1:8765"
	localRec := httptest.NewRecorder()
	mux.ServeHTTP(localRec, localReq)
	if localRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback /api/status, got %d", localRec.Code)
	}
	if !strings.Contains(localRec.Body.String(), `"publicTunnel"`) {
		t.Fatalf("expected publicTunnel in /api/status payload: %s", localRec.Body.String())
	}
}

func TestPermanentDomainConfigHelpers(t *testing.T) {
	t.Setenv("A2M_STATE_DIR", t.TempDir())

	got, err := normalizeHostname("https://A2M.Example.com/mcp")
	if err != nil || got != "a2m.example.com" {
		t.Fatalf("normalizeHostname failed: got=%q err=%v", got, err)
	}
	if _, err := normalizeHostname("not a host!!"); err == nil {
		t.Fatalf("expected invalid hostname to fail")
	}

	cfgPath, err := writeCloudflaredConfigFile("11111111-2222-3333-4444-555555555555", "/tmp/cred.json", "a2m.example.com", "http://127.0.0.1:8765")
	if err != nil || cfgPath == "" {
		t.Fatalf("writeCloudflaredConfigFile failed: %v", err)
	}

	want := &PublicTunnelConfig{
		Mode:       "named",
		TunnelName: defaultNamedTunnelName,
		TunnelID:   "11111111-2222-3333-4444-555555555555",
		Hostname:   "a2m.example.com",
		PublicURL:  "https://a2m.example.com",
		ConfigPath: cfgPath,
	}
	if err := savePublicTunnelConfig(want); err != nil {
		t.Fatalf("savePublicTunnelConfig failed: %v", err)
	}
	loaded := loadPublicTunnelConfig()
	if loaded == nil || loaded.Hostname != "a2m.example.com" || loaded.PublicURL != "https://a2m.example.com" {
		t.Fatalf("unexpected loaded config: %+v", loaded)
	}
	if err := deletePublicTunnelConfig(); err != nil {
		t.Fatalf("deletePublicTunnelConfig failed: %v", err)
	}
	if loadPublicTunnelConfig() != nil {
		t.Fatalf("expected nil config after delete")
	}
}
