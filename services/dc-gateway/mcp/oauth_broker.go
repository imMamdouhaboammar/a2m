package mcp

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// OAuth diagnostic codes returned by DiagnoseHTTPStatus.
const (
	DiagOK           = "ok"
	DiagAuthRequired = "mcp_auth_required"
	DiagAccessDenied = "mcp_access_denied"
	DiagNotFound     = "mcp_not_found"
	DiagTimeout      = "mcp_timeout"
	DiagUnreachable  = "mcp_unreachable"
)

var (
	ErrOAuthTokenNotFound = errors.New("oauth token not found")
	ErrOAuthTokenMismatch = errors.New("oauth token binding mismatch")
	ErrOAuthInsecurePerms = errors.New("oauth token file has insecure permissions")
)

var (
	validEnvVarName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validHeaderName = regexp.MustCompile("^[!#$%&'*+\\-.^_`|~0-9A-Za-z]+$")
)

// OAuthConfig defines the binding parameters for a remote MCP OAuth 2.0 + PKCE client.
type OAuthConfig struct {
	ServerName  string   `json:"server_name"`
	ServerURL   string   `json:"server_url"`
	AuthURL     string   `json:"auth_url"`
	TokenURL    string   `json:"token_url,omitempty"`
	ClientID    string   `json:"client_id"`
	RedirectURI string   `json:"redirect_uri"`
	Scopes      []string `json:"scopes,omitempty"`
}

// OAuthToken is the persisted, binding-verified token record saved with 0600 permissions.
type OAuthToken struct {
	BindingHash  string   `json:"binding_hash"`
	ServerName   string   `json:"server_name"`
	ServerURL    string   `json:"server_url"`
	ClientID     string   `json:"client_id"`
	Scopes       []string `json:"scopes,omitempty"`
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token,omitempty"`
	TokenType    string   `json:"token_type,omitempty"`
	ExpiresAt    string   `json:"expires_at,omitempty"`
	SavedAt      string   `json:"saved_at"`
}

// ServerDiagnostic classifies a remote MCP endpoint response without leaking bodies or credentials.
type ServerDiagnostic struct {
	ServerName string `json:"server_name"`
	Code       string `json:"code"`
	StatusCode int    `json:"status_code,omitempty"`
	Summary    string `json:"summary"`
	Action     string `json:"action,omitempty"`
}

// OAuthBroker stores OAuth tokens with 0700 directory and 0600 file permissions,
// keyed by a binding hash of (serverName, serverURL, clientID, scopes).
type OAuthBroker struct {
	baseDir string
}

// NewOAuthBroker initializes a token broker under baseDir (defaults to ~/.a2m/auth).
func NewOAuthBroker(baseDir string) (*OAuthBroker, error) {
	if strings.TrimSpace(baseDir) == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("resolve home directory: %w", err)
		}
		baseDir = filepath.Join(home, ".a2m", "auth")
	}
	if err := os.MkdirAll(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("create auth dir: %w", err)
	}
	if err := os.Chmod(baseDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod auth dir: %w", err)
	}
	return &OAuthBroker{baseDir: baseDir}, nil
}

// GeneratePKCE generates an RFC 7636 S256 verifier and challenge pair using crypto/rand.
func GeneratePKCE() (verifier, challenge string, err error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", fmt.Errorf("generate pkce verifier: %w", err)
	}
	verifier = base64.RawURLEncoding.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

// BuildAuthURL constructs an OAuth 2.0 authorization URL with PKCE S256.
// It enforces loopback-only redirect URIs (127.0.0.1, localhost, [::1]) and
// HTTPS for non-loopback authorization endpoints.
func BuildAuthURL(cfg OAuthConfig, state, challenge string) (string, error) {
	authRaw := strings.TrimSpace(cfg.AuthURL)
	redirectRaw := strings.TrimSpace(cfg.RedirectURI)
	clientID := strings.TrimSpace(cfg.ClientID)
	state = strings.TrimSpace(state)
	challenge = strings.TrimSpace(challenge)

	if authRaw == "" || redirectRaw == "" || clientID == "" || state == "" || challenge == "" {
		return "", errors.New("auth_url, redirect_uri, client_id, state, and challenge are required")
	}

	authParsed, err := url.Parse(authRaw)
	if err != nil || authParsed.Host == "" || authParsed.User != nil || authParsed.Fragment != "" {
		return "", errors.New("invalid auth_url")
	}
	authHost := authParsed.Hostname()
	if authParsed.Scheme != "https" && !(authParsed.Scheme == "http" && isStrictLoopbackHost(authHost)) {
		return "", errors.New("auth_url must use https unless targeting a loopback host")
	}

	redirectParsed, err := url.Parse(redirectRaw)
	if err != nil || redirectParsed.Host == "" || redirectParsed.User != nil || redirectParsed.Fragment != "" {
		return "", errors.New("invalid redirect_uri")
	}
	if redirectParsed.Scheme != "http" && redirectParsed.Scheme != "https" {
		return "", errors.New("redirect_uri must use http or https")
	}
	if !isStrictLoopbackHost(redirectParsed.Hostname()) {
		return "", errors.New("redirect_uri must target a loopback host (127.0.0.1, localhost, or [::1])")
	}

	q := authParsed.Query()
	q.Set("response_type", "code")
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectRaw)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	scopes := normalizeScopes(cfg.Scopes)
	if len(scopes) > 0 {
		q.Set("scope", strings.Join(scopes, " "))
	}
	authParsed.RawQuery = q.Encode()
	return authParsed.String(), nil
}

// TokenBindingHash returns a deterministic SHA-256 hex digest binding a token
// to its exact (serverName, serverURL, clientID, normalized scopes) tuple.
func TokenBindingHash(serverName, serverURL, clientID string, scopes []string) string {
	normScopes := normalizeScopes(scopes)
	parts := []string{
		strings.TrimSpace(serverName),
		strings.TrimSpace(serverURL),
		strings.TrimSpace(clientID),
		strings.Join(normScopes, " "),
	}
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s\n", len(p), p)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// SaveToken writes an OAuth token atomically with 0600 permissions under the broker directory.
func (b *OAuthBroker) SaveToken(cfg OAuthConfig, tok OAuthToken) error {
	if strings.TrimSpace(tok.AccessToken) == "" {
		return errors.New("access_token is required")
	}
	serverName := strings.TrimSpace(cfg.ServerName)
	serverURL := strings.TrimSpace(cfg.ServerURL)
	clientID := strings.TrimSpace(cfg.ClientID)
	if serverName == "" || serverURL == "" || clientID == "" {
		return errors.New("server_name, server_url, and client_id are required")
	}

	scopes := normalizeScopes(cfg.Scopes)
	binding := TokenBindingHash(serverName, serverURL, clientID, scopes)
	tok.BindingHash = binding
	tok.ServerName = serverName
	tok.ServerURL = serverURL
	tok.ClientID = clientID
	tok.Scopes = scopes
	if tok.SavedAt == "" {
		tok.SavedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}

	if err := os.MkdirAll(b.baseDir, 0o700); err != nil {
		return fmt.Errorf("create auth dir: %w", err)
	}
	_ = os.Chmod(b.baseDir, 0o700)

	data, err := json.MarshalIndent(tok, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal oauth token: %w", err)
	}
	return writeOAuthFileAtomic(b.tokenPath(binding), data)
}

// LoadToken reads and binding-verifies the token matching cfg.
func (b *OAuthBroker) LoadToken(cfg OAuthConfig) (*OAuthToken, error) {
	serverName := strings.TrimSpace(cfg.ServerName)
	serverURL := strings.TrimSpace(cfg.ServerURL)
	clientID := strings.TrimSpace(cfg.ClientID)
	scopes := normalizeScopes(cfg.Scopes)
	binding := TokenBindingHash(serverName, serverURL, clientID, scopes)

	path := b.tokenPath(binding)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrOAuthTokenNotFound
		}
		return nil, fmt.Errorf("stat oauth token: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("oauth token path is not a regular file")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return nil, ErrOAuthInsecurePerms
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read oauth token: %w", err)
	}
	var tok OAuthToken
	if err := json.Unmarshal(data, &tok); err != nil {
		return nil, errors.New("invalid oauth token file")
	}
	if tok.BindingHash != binding ||
		tok.ServerName != serverName ||
		tok.ServerURL != serverURL ||
		tok.ClientID != clientID ||
		strings.Join(normalizeScopes(tok.Scopes), " ") != strings.Join(scopes, " ") {
		return nil, ErrOAuthTokenMismatch
	}
	return &tok, nil
}

// DeleteToken removes the token bound to cfg. Missing tokens are ignored.
func (b *OAuthBroker) DeleteToken(cfg OAuthConfig) error {
	binding := TokenBindingHash(cfg.ServerName, cfg.ServerURL, cfg.ClientID, cfg.Scopes)
	err := os.Remove(b.tokenPath(binding))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete oauth token: %w", err)
	}
	return nil
}

func (b *OAuthBroker) tokenPath(bindingHash string) string {
	return filepath.Join(b.baseDir, bindingHash+".json")
}

// ResolveHeaderEnv resolves HEADER -> ENV_VAR references from the current process
// environment without persisting or echoing secret values.
func ResolveHeaderEnv(headersEnv map[string]string) (map[string]string, error) {
	resolved := make(map[string]string, len(headersEnv))
	for rawHeader, rawEnvVar := range headersEnv {
		header := strings.TrimSpace(rawHeader)
		envVar := strings.TrimSpace(rawEnvVar)
		if !validHeaderName.MatchString(header) {
			return nil, fmt.Errorf("invalid header name %q", header)
		}
		if !validEnvVarName.MatchString(envVar) {
			return nil, fmt.Errorf("header %q must reference a valid environment variable name", header)
		}
		val, ok := os.LookupEnv(envVar)
		if !ok || strings.TrimSpace(val) == "" {
			return nil, fmt.Errorf("environment variable %s for header %s is not set", envVar, header)
		}
		if strings.ContainsAny(val, "\r\n") {
			return nil, fmt.Errorf("environment variable %s for header %s contains invalid newline", envVar, header)
		}
		resolved[header] = val
	}
	return resolved, nil
}

// DiagnoseHTTPStatus classifies HTTP status codes and transport errors into stable
// diagnostic codes without exposing response bodies, URLs, or credentials.
func DiagnoseHTTPStatus(serverName string, statusCode int, err error) ServerDiagnostic {
	name := strings.TrimSpace(serverName)
	if err != nil {
		var netErr net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
			return ServerDiagnostic{
				ServerName: name,
				Code:       DiagTimeout,
				StatusCode: statusCode,
				Summary:    "MCP server request timed out",
				Action:     "Check server latency or network connectivity and retry.",
			}
		}
		lower := strings.ToLower(err.Error())
		if strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded") {
			return ServerDiagnostic{
				ServerName: name,
				Code:       DiagTimeout,
				StatusCode: statusCode,
				Summary:    "MCP server request timed out",
				Action:     "Check server latency or network connectivity and retry.",
			}
		}
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagUnreachable,
			StatusCode: statusCode,
			Summary:    "MCP server is unreachable",
			Action:     "Verify the server URL and local network connectivity.",
		}
	}

	switch {
	case statusCode >= 200 && statusCode < 300:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagOK,
			StatusCode: statusCode,
			Summary:    "MCP server reachable",
		}
	case statusCode == 401:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagAuthRequired,
			StatusCode: statusCode,
			Summary:    "MCP server requires authentication",
			Action:     "Re-authenticate via OAuth PKCE or verify the configured header env var.",
		}
	case statusCode == 403:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagAccessDenied,
			StatusCode: statusCode,
			Summary:    "MCP server denied access",
			Action:     "Verify token scopes and account permissions for this server.",
		}
	case statusCode == 404:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagNotFound,
			StatusCode: statusCode,
			Summary:    "MCP endpoint not found",
			Action:     "Verify the configured server URL path.",
		}
	case statusCode == 408 || statusCode == 504:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagTimeout,
			StatusCode: statusCode,
			Summary:    "MCP server request timed out",
			Action:     "Check server availability and retry.",
		}
	default:
		return ServerDiagnostic{
			ServerName: name,
			Code:       DiagUnreachable,
			StatusCode: statusCode,
			Summary:    "MCP server returned an unexpected error status",
			Action:     "Check server health and retry.",
		}
	}
}

func isStrictLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func normalizeScopes(scopes []string) []string {
	if len(scopes) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(scopes))
	out := make([]string, 0, len(scopes))
	for _, s := range scopes {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if _, exists := seen[s]; exists {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func writeOAuthFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-oauth-*")
	if err != nil {
		return fmt.Errorf("create temp token file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp token file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp token file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp token file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp token file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp token file: %w", err)
	}
	cleanup = false
	return nil
}
