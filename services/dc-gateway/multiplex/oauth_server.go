package multiplex

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	oauthAuthCodeTTL     = 5 * time.Minute
	oauthAccessTokenTTL  = 24 * time.Hour
	oauthRefreshTokenTTL = 30 * 24 * time.Hour
	oauthDefaultScope    = "mcp:tools"
)

type oauthClient struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientSecretExpiresAt   *int64   `json:"client_secret_expires_at,omitempty"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types,omitempty"`
	ResponseTypes           []string `json:"response_types,omitempty"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method,omitempty"`
	CreatedAt               int64    `json:"client_id_issued_at"`
}

type oauthAuthCode struct {
	Code          string
	ClientID      string
	RedirectURI   string
	CodeChallenge string
	Scope         string
	ExpiresAt     time.Time
}

type oauthTokenRecord struct {
	AccessToken  string
	RefreshToken string
	ClientID     string
	Scope        string
	ExpiresAt    time.Time
	RefreshUntil time.Time
}

// OAuthServer provides a built-in OAuth 2.1 + PKCE + RFC 7591 DCR authorization
// server so standard remote MCP clients (Gemini Web, Gemini Enterprise, Claude,
// ChatGPT Connectors, etc.) can securely pair with A2M over public HTTPS.
type OAuthServer struct {
	mu            sync.RWMutex
	passcode      string
	clientsPath   string
	clients       map[string]*oauthClient
	codes         map[string]*oauthAuthCode
	accessTokens  map[string]*oauthTokenRecord
	refreshTokens map[string]*oauthTokenRecord
	extraHosts    []string
}

// NewOAuthServer creates an OAuthServer backed by a local pairing passcode and
// persistent DCR client registry under stateDir (defaults to ~/.a2m).
func NewOAuthServer(stateDir string, explicitPasscode string) *OAuthServer {
	if strings.TrimSpace(stateDir) == "" {
		if home, err := os.UserHomeDir(); err == nil {
			stateDir = filepath.Join(home, ".a2m")
		}
	}
	passcode := strings.TrimSpace(explicitPasscode)
	if passcode == "" {
		passcode = strings.TrimSpace(os.Getenv("A2M_OAUTH_PASSCODE"))
	}
	if passcode == "" {
		passcode = strings.TrimSpace(os.Getenv("DC_AUTH_TOKEN"))
	}
	if passcode == "" {
		passcode = loadOrCreateOAuthPasscode(stateDir)
	}

	var extraHosts []string
	for _, raw := range strings.Split(os.Getenv("A2M_OAUTH_ALLOWED_REDIRECT_HOSTS"), ",") {
		if h := strings.ToLower(strings.TrimSpace(raw)); h != "" {
			extraHosts = append(extraHosts, h)
		}
	}

	srv := &OAuthServer{
		passcode:      passcode,
		clients:       make(map[string]*oauthClient),
		codes:         make(map[string]*oauthAuthCode),
		accessTokens:  make(map[string]*oauthTokenRecord),
		refreshTokens: make(map[string]*oauthTokenRecord),
		extraHosts:    extraHosts,
	}
	if stateDir != "" {
		srv.clientsPath = filepath.Join(stateDir, "oauth-clients.json")
		srv.loadPersistedClients()
	}
	return srv
}

func loadOrCreateOAuthPasscode(stateDir string) string {
	if stateDir != "" {
		passPath := filepath.Join(stateDir, "oauth-passcode")
		if data, err := os.ReadFile(passPath); err == nil {
			if existing := strings.TrimSpace(string(data)); len(existing) >= 12 {
				return existing
			}
		}
		code := generatePairingCode()
		if err := os.MkdirAll(stateDir, 0o700); err == nil {
			_ = os.WriteFile(passPath, []byte(code+"\n"), 0o600)
		}
		return code
	}
	return generatePairingCode()
}

func generatePairingCode() string {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("a2m-%d", time.Now().UnixNano())
	}
	encoded := strings.ToUpper(hex.EncodeToString(raw[:]))
	// Format as readable 4-char groups (96 bits of entropy)
	return fmt.Sprintf("%s-%s-%s-%s", encoded[0:6], encoded[6:12], encoded[12:18], encoded[18:24])
}

func randomOAuthToken(prefix string, byteLen int) string {
	buf := make([]byte, byteLen)
	_, _ = rand.Read(buf)
	return prefix + base64.RawURLEncoding.EncodeToString(buf)
}

func (o *OAuthServer) PairingCode() string {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.passcode
}

func (o *OAuthServer) ClientCount() int {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return len(o.clients)
}

func (o *OAuthServer) ValidateAccessToken(token string) bool {
	token = strings.TrimSpace(token)
	if token == "" {
		return false
	}
	o.mu.RLock()
	rec, ok := o.accessTokens[token]
	o.mu.RUnlock()
	if !ok || rec == nil {
		return false
	}
	if time.Now().After(rec.ExpiresAt) {
		o.mu.Lock()
		delete(o.accessTokens, token)
		o.mu.Unlock()
		return false
	}
	return true
}

func (o *OAuthServer) verifyPasscode(candidate string) bool {
	o.mu.RLock()
	expected := o.passcode
	o.mu.RUnlock()
	candidate = strings.TrimSpace(candidate)
	if expected == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(candidate)) == 1
}

func (o *OAuthServer) loadPersistedClients() {
	if o.clientsPath == "" {
		return
	}
	data, err := os.ReadFile(o.clientsPath)
	if err != nil {
		return
	}
	var list []*oauthClient
	if err := json.Unmarshal(data, &list); err != nil {
		return
	}
	for _, c := range list {
		if c != nil && c.ClientID != "" {
			o.clients[c.ClientID] = c
		}
	}
}

func (o *OAuthServer) persistClientsLocked() {
	if o.clientsPath == "" {
		return
	}
	list := make([]*oauthClient, 0, len(o.clients))
	for _, c := range o.clients {
		list = append(list, c)
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return
	}
	dir := filepath.Dir(o.clientsPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, ".oauth-clients-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	_ = tmp.Chmod(0o600)
	_ = tmp.Close()
	_ = os.Rename(tmpPath, o.clientsPath)
}

func (o *OAuthServer) isAllowedRedirectURI(raw string) error {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return errors.New("invalid redirect_uri")
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" || host == "127.0.0.1" || host == "::1" {
		if parsed.Scheme != "http" && parsed.Scheme != "https" {
			return errors.New("loopback redirect_uri must use http or https")
		}
		return nil
	}
	if parsed.Scheme != "https" {
		return errors.New("non-loopback redirect_uri must use https")
	}

	// Built-in allowlist for Gemini, Google OAuth relays, Claude, ChatGPT, and IDE clients.
	trustedSuffixes := []string{
		".google.com",
		".googleusercontent.com",
		".googleapis.com",
		".claude.ai",
		".anthropic.com",
		".chatgpt.com",
		".openai.com",
		".cursor.sh",
		".vscode.dev",
	}
	trustedExact := []string{
		"google.com",
		"googleusercontent.com",
		"claude.ai",
		"anthropic.com",
		"chatgpt.com",
		"openai.com",
		"cursor.sh",
		"vscode.dev",
	}
	for _, allowed := range trustedExact {
		if host == allowed {
			return nil
		}
	}
	for _, suffix := range trustedSuffixes {
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return nil
		}
	}
	for _, extra := range o.extraHosts {
		if strings.HasPrefix(extra, "*.") {
			suffix := extra[1:]
			if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
				return nil
			}
		} else if host == extra {
			return nil
		}
	}
	return fmt.Errorf("redirect_uri host %q is not in the allowed AI client redirect list", host)
}

// baseURLForRequest resolves the external HTTPS origin advertised in OAuth metadata.
func (s *Server) baseURLForRequest(r *http.Request) string {
	if pub := s.PublicURL(); pub != "" {
		if reqHost := stripHostPort(r.Host); !isLoopbackHost(reqHost) {
			return strings.TrimRight(pub, "/")
		}
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if xfh := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); xfh != "" {
		host = xfh
	}
	return fmt.Sprintf("%s://%s", scheme, host)
}

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" || h == "127.0.0.1" || h == "::1" || h == "[::1]" {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

func stripHostPort(host string) string {
	h := strings.TrimSpace(host)
	if strings.HasPrefix(h, "[") {
		if idx := strings.Index(h, "]"); idx != -1 {
			return h[1:idx]
		}
		return h
	}
	if idx := strings.Index(h, ":"); idx != -1 {
		return h[:idx]
	}
	return h
}

func (s *Server) handleOAuthProtectedResource(w http.ResponseWriter, r *http.Request) {
	base := s.baseURLForRequest(r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"resource":                 base + "/mcp",
		"authorization_servers":    []string{base},
		"bearer_methods_supported": []string{"header"},
		"scopes_supported":         []string{oauthDefaultScope},
	})
}

func (s *Server) handleOAuthAuthorizationServer(w http.ResponseWriter, r *http.Request) {
	base := s.baseURLForRequest(r)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"issuer":                                base,
		"authorization_endpoint":                base + "/oauth/authorize",
		"token_endpoint":                        base + "/oauth/token",
		"registration_endpoint":                 base + "/oauth/register",
		"response_types_supported":              []string{"code"},
		"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported":      []string{"S256"},
		"token_endpoint_auth_methods_supported": []string{"none", "client_secret_post", "client_secret_basic"},
		"scopes_supported":                      []string{oauthDefaultScope},
	})
}

func (s *Server) handleOAuthRegister(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024))
	if err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unable to read registration payload")
		return
	}
	var req struct {
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		GrantTypes              []string `json:"grant_types"`
		ResponseTypes           []string `json:"response_types"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON payload")
		return
	}
	if len(req.RedirectURIs) == 0 {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "at least one redirect_uri is required")
		return
	}
	for _, uri := range req.RedirectURIs {
		if err := s.oauthServer.isAllowedRedirectURI(uri); err != nil {
			log.Printf("[OAuth DCR] rejected client=%q redirect_uri=%q: %v", req.ClientName, uri, err)
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", err.Error())
			return
		}
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "client_secret_basic"
	}
	grantTypes := req.GrantTypes
	if len(grantTypes) == 0 {
		grantTypes = []string{"authorization_code", "refresh_token"}
	}
	responseTypes := req.ResponseTypes
	if len(responseTypes) == 0 {
		responseTypes = []string{"code"}
	}
	client := &oauthClient{
		ClientID:                randomOAuthToken("a2m_cli_", 18),
		ClientName:              strings.TrimSpace(req.ClientName),
		RedirectURIs:            req.RedirectURIs,
		GrantTypes:              grantTypes,
		ResponseTypes:           responseTypes,
		TokenEndpointAuthMethod: authMethod,
		CreatedAt:               time.Now().Unix(),
	}
	if authMethod != "none" {
		zero := int64(0)
		client.ClientSecret = randomOAuthToken("a2m_sec_", 24)
		client.ClientSecretExpiresAt = &zero
	}
	log.Printf("[OAuth DCR] registered client_id=%s name=%q uris=%d auth=%s", client.ClientID, client.ClientName, len(client.RedirectURIs), client.TokenEndpointAuthMethod)

	s.oauthServer.mu.Lock()
	s.oauthServer.clients[client.ClientID] = client
	s.oauthServer.persistClientsLocked()
	s.oauthServer.mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(client)
}

var oauthApproveTmpl = template.Must(template.New("authorize").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorize A2M Access</title>
<style>
  body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; background: #f5f5f3; color: #18181b; margin: 0; padding: 24px; display: flex; align-items: center; justify-content: center; min-height: 100vh; box-sizing: border-box; }
  .card { background: #fff; border: 1px solid #e4e4e7; border-radius: 14px; max-width: 440px; width: 100%; padding: 28px; box-shadow: 0 8px 24px rgba(0,0,0,0.06); }
  h1 { font-size: 20px; margin: 0 0 8px; }
  p { color: #52525b; font-size: 14px; line-height: 1.5; margin: 0 0 16px; }
  .meta { background: #fafafa; border: 1px solid #e4e4e7; border-radius: 10px; padding: 12px 14px; margin-bottom: 18px; font-size: 13px; }
  .meta div { margin: 4px 0; word-break: break-all; }
  .meta strong { color: #18181b; }
  label { display: block; font-size: 13px; font-weight: 600; margin-bottom: 6px; }
  input[type=password] { width: 100%; box-sizing: border-box; padding: 10px 12px; border: 1px solid #d4d4d8; border-radius: 8px; font-family: ui-monospace, SFMono-Regular, Menlo, monospace; font-size: 14px; margin-bottom: 14px; }
  .err { background: #fef2f2; color: #b91c1c; border: 1px solid #fecaca; border-radius: 8px; padding: 10px 12px; font-size: 13px; margin-bottom: 14px; }
  .actions { display: flex; gap: 10px; }
  button { flex: 1; padding: 10px 14px; border-radius: 8px; font-size: 14px; font-weight: 600; cursor: pointer; border: 1px solid transparent; }
  .primary { background: #18181b; color: #fff; }
  .secondary { background: #fff; color: #18181b; border-color: #d4d4d8; }
</style>
</head>
<body>
<div class="card">
  <h1>Connect AI Client to A2M</h1>
  <p>Enter your A2M Pairing Code from the local A2M Dashboard to grant this AI client access to your machine tools.</p>
  <div class="meta">
    <div><strong>Client:</strong> {{.ClientName}}</div>
    <div><strong>Redirect Host:</strong> {{.RedirectHost}}</div>
    <div><strong>Scope:</strong> {{.Scope}}</div>
  </div>
  {{if .Error}}<div class="err">{{.Error}}</div>{{end}}
  <form method="POST" action="/oauth/authorize">
    <input type="hidden" name="client_id" value="{{.ClientID}}">
    <input type="hidden" name="redirect_uri" value="{{.RedirectURI}}">
    <input type="hidden" name="state" value="{{.State}}">
    <input type="hidden" name="code_challenge" value="{{.CodeChallenge}}">
    <input type="hidden" name="code_challenge_method" value="{{.CodeChallengeMethod}}">
    <input type="hidden" name="scope" value="{{.Scope}}">
    <label for="passcode">A2M Pairing Code</label>
    <input id="passcode" name="passcode" type="password" autocomplete="off" required autofocus placeholder="Paste pairing code from A2M Desktop">
    <div class="actions">
      <button class="secondary" type="submit" name="decision" value="deny" formnovalidate>Deny</button>
      <button class="primary" type="submit" name="decision" value="approve">Approve</button>
    </div>
  </form>
</div>
</body>
</html>`))

func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid form submission", http.StatusBadRequest)
			return
		}
	}
	getParam := func(key string) string {
		if r.Method == http.MethodPost {
			return strings.TrimSpace(r.FormValue(key))
		}
		return strings.TrimSpace(r.URL.Query().Get(key))
	}

	clientID := getParam("client_id")
	redirectURI := getParam("redirect_uri")
	state := getParam("state")
	codeChallenge := getParam("code_challenge")
	challengeMethod := getParam("code_challenge_method")
	scope := getParam("scope")
	if scope == "" {
		scope = oauthDefaultScope
	}

	if r.Method == http.MethodGet {
		if respType := getParam("response_type"); respType != "code" {
			http.Error(w, "Unsupported response_type; expected 'code'", http.StatusBadRequest)
			return
		}
	}
	if clientID == "" || redirectURI == "" {
		http.Error(w, "client_id and redirect_uri are required", http.StatusBadRequest)
		return
	}
	if err := s.oauthServer.isAllowedRedirectURI(redirectURI); err != nil {
		http.Error(w, "Forbidden redirect_uri: "+err.Error(), http.StatusBadRequest)
		return
	}
	if codeChallenge != "" && !strings.EqualFold(challengeMethod, "S256") {
		http.Error(w, "Unsupported code_challenge_method; expected S256", http.StatusBadRequest)
		return
	}

	clientName := clientID
	isConfidential := false
	s.oauthServer.mu.RLock()
	if registered, ok := s.oauthServer.clients[clientID]; ok && registered != nil {
		if registered.ClientName != "" {
			clientName = registered.ClientName
		}
		isConfidential = registered.ClientSecret != ""
		matched := false
		for _, allowed := range registered.RedirectURIs {
			if allowed == redirectURI {
				matched = true
				break
			}
		}
		if !matched {
			s.oauthServer.mu.RUnlock()
			http.Error(w, "redirect_uri does not match registered client", http.StatusBadRequest)
			return
		}
	}
	s.oauthServer.mu.RUnlock()

	if codeChallenge == "" && !isConfidential {
		http.Error(w, "PKCE S256 code_challenge is required for public clients", http.StatusBadRequest)
		return
	}

	parsedRedirect, _ := url.Parse(redirectURI)
	renderForm := func(errMsg string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https: http://localhost:* http://127.0.0.1:*; frame-ancestors 'none'")
		_ = oauthApproveTmpl.Execute(w, map[string]string{
			"ClientID":            clientID,
			"ClientName":          clientName,
			"RedirectURI":         redirectURI,
			"RedirectHost":        parsedRedirect.Host,
			"State":               state,
			"CodeChallenge":       codeChallenge,
			"CodeChallengeMethod": "S256",
			"Scope":               scope,
			"Error":               errMsg,
		})
	}

	if r.Method == http.MethodGet {
		renderForm("")
		return
	}

	decision := getParam("decision")
	if decision != "approve" {
		q := parsedRedirect.Query()
		q.Set("error", "access_denied")
		if state != "" {
			q.Set("state", state)
		}
		parsedRedirect.RawQuery = q.Encode()
		http.Redirect(w, r, parsedRedirect.String(), http.StatusFound)
		return
	}

	passcode := getParam("passcode")
	if !s.oauthServer.verifyPasscode(passcode) {
		renderForm("Invalid pairing code. Copy the current code from A2M Desktop.")
		return
	}

	code := randomOAuthToken("a2m_code_", 24)
	s.oauthServer.mu.Lock()
	s.oauthServer.codes[code] = &oauthAuthCode{
		Code:          code,
		ClientID:      clientID,
		RedirectURI:   redirectURI,
		CodeChallenge: codeChallenge,
		Scope:         scope,
		ExpiresAt:     time.Now().Add(oauthAuthCodeTTL),
	}
	s.oauthServer.mu.Unlock()

	q := parsedRedirect.Query()
	q.Set("code", code)
	if state != "" {
		q.Set("state", state)
	}
	parsedRedirect.RawQuery = q.Encode()
	http.Redirect(w, r, parsedRedirect.String(), http.StatusFound)
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	params := parseOAuthTokenParams(r)
	grantType := params["grant_type"]
	clientID := params["client_id"]
	clientSecret := params["client_secret"]
	if basicID, basicSecret, ok := r.BasicAuth(); ok {
		if clientID == "" {
			clientID = basicID
		}
		if clientSecret == "" {
			clientSecret = basicSecret
		}
	}

	switch grantType {
	case "authorization_code":
		code := params["code"]
		redirectURI := params["redirect_uri"]
		codeVerifier := params["code_verifier"]
		if code == "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "code is required")
			return
		}

		s.oauthServer.mu.Lock()
		record, exists := s.oauthServer.codes[code]
		if exists {
			delete(s.oauthServer.codes, code) // Single-use authorization code
		}
		registeredClient := s.oauthServer.clients[clientID]
		s.oauthServer.mu.Unlock()

		if !exists || record == nil || time.Now().After(record.ExpiresAt) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "authorization code is invalid or expired")
			return
		}
		if clientID != "" && clientID != record.ClientID {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
			return
		}
		if redirectURI != "" && redirectURI != record.RedirectURI {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "redirect_uri mismatch")
			return
		}
		if registeredClient != nil && registeredClient.ClientSecret != "" {
			if subtle.ConstantTimeCompare([]byte(registeredClient.ClientSecret), []byte(clientSecret)) != 1 {
				writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "invalid client_secret")
				return
			}
		}
		if record.CodeChallenge != "" {
			if codeVerifier == "" || !verifyPKCES256(codeVerifier, record.CodeChallenge) {
				writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
				return
			}
		}

		tok := s.oauthServer.issueTokenPair(record.ClientID, record.Scope)
		writeOAuthTokenResponse(w, tok)

	case "refresh_token":
		refreshToken := params["refresh_token"]
		if refreshToken == "" {
			writeOAuthError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
			return
		}
		s.oauthServer.mu.Lock()
		existing, ok := s.oauthServer.refreshTokens[refreshToken]
		if ok && existing != nil {
			delete(s.oauthServer.refreshTokens, refreshToken)
			delete(s.oauthServer.accessTokens, existing.AccessToken)
		}
		s.oauthServer.mu.Unlock()

		if !ok || existing == nil || time.Now().After(existing.RefreshUntil) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "refresh_token is invalid or expired")
			return
		}
		if clientID != "" && clientID != existing.ClientID {
			writeOAuthError(w, http.StatusBadRequest, "invalid_grant", "client_id mismatch")
			return
		}
		tok := s.oauthServer.issueTokenPair(existing.ClientID, existing.Scope)
		writeOAuthTokenResponse(w, tok)

	default:
		writeOAuthError(w, http.StatusBadRequest, "unsupported_grant_type", "supported grant types: authorization_code, refresh_token")
	}
}

func (o *OAuthServer) issueTokenPair(clientID, scope string) *oauthTokenRecord {
	if scope == "" {
		scope = oauthDefaultScope
	}
	now := time.Now()
	rec := &oauthTokenRecord{
		AccessToken:  randomOAuthToken("a2m_at_", 32),
		RefreshToken: randomOAuthToken("a2m_rt_", 32),
		ClientID:     clientID,
		Scope:        scope,
		ExpiresAt:    now.Add(oauthAccessTokenTTL),
		RefreshUntil: now.Add(oauthRefreshTokenTTL),
	}
	o.mu.Lock()
	o.accessTokens[rec.AccessToken] = rec
	o.refreshTokens[rec.RefreshToken] = rec
	o.mu.Unlock()
	return rec
}

func verifyPKCES256(verifier, expectedChallenge string) bool {
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(expectedChallenge)) == 1
}

func parseOAuthTokenParams(r *http.Request) map[string]string {
	out := make(map[string]string)
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var payload map[string]interface{}
		if body, err := io.ReadAll(io.LimitReader(r.Body, 64*1024)); err == nil {
			if json.Unmarshal(body, &payload) == nil {
				for k, v := range payload {
					if s, ok := v.(string); ok {
						out[k] = strings.TrimSpace(s)
					}
				}
			}
		}
		return out
	}
	_ = r.ParseForm()
	for k, vals := range r.PostForm {
		if len(vals) > 0 {
			out[k] = strings.TrimSpace(vals[0])
		}
	}
	return out
}

func writeOAuthTokenResponse(w http.ResponseWriter, tok *oauthTokenRecord) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"access_token":  tok.AccessToken,
		"token_type":    "Bearer",
		"expires_in":    int(oauthAccessTokenTTL.Seconds()),
		"refresh_token": tok.RefreshToken,
		"scope":         tok.Scope,
	})
}

func writeOAuthError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{
		"error":             code,
		"error_description": description,
	})
}
