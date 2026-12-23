package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOAuthGeneratePKCE(t *testing.T) {
	verifier, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}
	if len(verifier) < 43 || len(verifier) > 128 {
		t.Fatalf("verifier length = %d, want [43, 128]", len(verifier))
	}
	if strings.ContainsAny(verifier, "+/=") || strings.ContainsAny(challenge, "+/=") {
		t.Fatalf("PKCE values must be unpadded base64url: verifier=%q challenge=%q", verifier, challenge)
	}
	sum := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != wantChallenge {
		t.Fatalf("challenge = %q, want %q", challenge, wantChallenge)
	}
	v2, _, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("second GeneratePKCE failed: %v", err)
	}
	if v2 == verifier {
		t.Fatalf("GeneratePKCE produced duplicate verifier")
	}
}

func TestOAuthBuildAuthURL(t *testing.T) {
	_, challenge, err := GeneratePKCE()
	if err != nil {
		t.Fatalf("GeneratePKCE failed: %v", err)
	}

	validRedirects := []string{
		"http://127.0.0.1:43210/callback",
		"http://localhost:43210/callback",
		"http://[::1]:43210/callback",
	}
	for _, redirect := range validRedirects {
		cfg := OAuthConfig{
			ServerName:  "github",
			ServerURL:   "https://mcp.example.com/v1",
			AuthURL:     "https://auth.example.com/oauth/authorize",
			ClientID:    "client-123",
			RedirectURI: redirect,
			Scopes:      []string{"write", "read", "read"},
		}
		raw, err := BuildAuthURL(cfg, "state-xyz", challenge)
		if err != nil {
			t.Fatalf("BuildAuthURL(%q) unexpected error: %v", redirect, err)
		}
		parsed, err := url.Parse(raw)
		if err != nil {
			t.Fatalf("parse URL: %v", err)
		}
		q := parsed.Query()
		if q.Get("response_type") != "code" ||
			q.Get("client_id") != "client-123" ||
			q.Get("redirect_uri") != redirect ||
			q.Get("state") != "state-xyz" ||
			q.Get("code_challenge") != challenge ||
			q.Get("code_challenge_method") != "S256" ||
			q.Get("scope") != "read write" {
			t.Fatalf("unexpected query params: %v", q)
		}
	}

	// Loopback HTTP auth endpoint is allowed for local testing/providers.
	localAuth, err := BuildAuthURL(OAuthConfig{
		AuthURL:     "http://127.0.0.1:9000/authorize",
		ClientID:    "local",
		RedirectURI: "http://127.0.0.1:9001/cb",
	}, "s", challenge)
	if err != nil || !strings.HasPrefix(localAuth, "http://127.0.0.1:9000/authorize?") {
		t.Fatalf("loopback auth URL rejected: url=%q err=%v", localAuth, err)
	}

	invalidCases := []struct {
		name string
		cfg  OAuthConfig
	}{
		{
			name: "non_loopback_redirect",
			cfg: OAuthConfig{
				AuthURL:     "https://auth.example.com/authorize",
				ClientID:    "c",
				RedirectURI: "https://evil.example.com/cb",
			},
		},
		{
			name: "spoofed_localhost_subdomain",
			cfg: OAuthConfig{
				AuthURL:     "https://auth.example.com/authorize",
				ClientID:    "c",
				RedirectURI: "http://localhost.evil.com/cb",
			},
		},
		{
			name: "wildcard_0_0_0_0_redirect",
			cfg: OAuthConfig{
				AuthURL:     "https://auth.example.com/authorize",
				ClientID:    "c",
				RedirectURI: "http://0.0.0.0:8080/cb",
			},
		},
		{
			name: "insecure_http_remote_auth_url",
			cfg: OAuthConfig{
				AuthURL:     "http://auth.example.com/authorize",
				ClientID:    "c",
				RedirectURI: "http://127.0.0.1:8080/cb",
			},
		},
		{
			name: "auth_url_with_userinfo",
			cfg: OAuthConfig{
				AuthURL:     "https://user:pass@auth.example.com/authorize",
				ClientID:    "c",
				RedirectURI: "http://127.0.0.1:8080/cb",
			},
		},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BuildAuthURL(tc.cfg, "state", challenge); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestOAuthTokenPersistenceAndBinding(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "auth")
	broker, err := NewOAuthBroker(dir)
	if err != nil {
		t.Fatalf("NewOAuthBroker failed: %v", err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("auth dir perm = %o, want 0700", perm)
	}

	cfg := OAuthConfig{
		ServerName:  "linear",
		ServerURL:   "https://mcp.linear.app/sse",
		AuthURL:     "https://linear.app/oauth/authorize",
		ClientID:    "client-a",
		RedirectURI: "http://127.0.0.1:4100/cb",
		Scopes:      []string{"issues:read", "comments:write"},
	}
	if err := broker.SaveToken(cfg, OAuthToken{
		AccessToken:  "tok_super_secret",
		RefreshToken: "ref_super_secret",
		TokenType:    "Bearer",
	}); err != nil {
		t.Fatalf("SaveToken failed: %v", err)
	}

	binding := TokenBindingHash(cfg.ServerName, cfg.ServerURL, cfg.ClientID, cfg.Scopes)
	fileInfo, err := os.Stat(filepath.Join(dir, binding+".json"))
	if err != nil {
		t.Fatalf("stat token file: %v", err)
	}
	if perm := fileInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file perm = %o, want 0600", perm)
	}

	// Same logical scopes in different order must resolve the same bound token.
	reordered := cfg
	reordered.Scopes = []string{"comments:write", "issues:read"}
	tok, err := broker.LoadToken(reordered)
	if err != nil {
		t.Fatalf("LoadToken reordered scopes failed: %v", err)
	}
	if tok.AccessToken != "tok_super_secret" || tok.BindingHash != binding {
		t.Fatalf("unexpected loaded token: %+v", tok)
	}

	// Changing URL, client ID, server name, or scopes must NEVER reuse old token.
	changedURL := cfg
	changedURL.ServerURL = "https://evil.example.com/sse"
	if _, err := broker.LoadToken(changedURL); !errors.Is(err, ErrOAuthTokenNotFound) {
		t.Fatalf("changed URL LoadToken = %v, want ErrOAuthTokenNotFound", err)
	}
	changedScopes := cfg
	changedScopes.Scopes = []string{"issues:read", "admin"}
	if _, err := broker.LoadToken(changedScopes); !errors.Is(err, ErrOAuthTokenNotFound) {
		t.Fatalf("changed scopes LoadToken = %v, want ErrOAuthTokenNotFound", err)
	}
	changedClient := cfg
	changedClient.ClientID = "client-b"
	if _, err := broker.LoadToken(changedClient); !errors.Is(err, ErrOAuthTokenNotFound) {
		t.Fatalf("changed client LoadToken = %v, want ErrOAuthTokenNotFound", err)
	}

	// Insecure file permissions must fail closed.
	tokPath := filepath.Join(dir, binding+".json")
	if err := os.Chmod(tokPath, 0o644); err != nil {
		t.Fatalf("chmod 0644: %v", err)
	}
	if _, err := broker.LoadToken(cfg); !errors.Is(err, ErrOAuthInsecurePerms) {
		t.Fatalf("insecure perms LoadToken = %v, want ErrOAuthInsecurePerms", err)
	}
	if err := os.Chmod(tokPath, 0o600); err != nil {
		t.Fatalf("restore chmod 0600: %v", err)
	}

	// DeleteToken removes the file cleanly and is idempotent.
	if err := broker.DeleteToken(cfg); err != nil {
		t.Fatalf("DeleteToken failed: %v", err)
	}
	if err := broker.DeleteToken(cfg); err != nil {
		t.Fatalf("second DeleteToken failed: %v", err)
	}
	if _, err := broker.LoadToken(cfg); !errors.Is(err, ErrOAuthTokenNotFound) {
		t.Fatalf("LoadToken after delete = %v, want ErrOAuthTokenNotFound", err)
	}
}

func TestOAuthResolveHeaderEnv(t *testing.T) {
	t.Setenv("A2M_TEST_API_TOKEN", "secret-token-value")
	resolved, err := ResolveHeaderEnv(map[string]string{
		"Authorization": "A2M_TEST_API_TOKEN",
	})
	if err != nil {
		t.Fatalf("ResolveHeaderEnv failed: %v", err)
	}
	if resolved["Authorization"] != "secret-token-value" {
		t.Fatalf("unexpected resolved header value")
	}

	// Passing a raw secret instead of an env var name must be rejected.
	if _, err := ResolveHeaderEnv(map[string]string{
		"Authorization": "Bearer sk-live-secret",
	}); err == nil {
		t.Fatalf("expected raw secret value to be rejected")
	}

	// Missing env var fails closed without leaking secrets.
	if _, err := ResolveHeaderEnv(map[string]string{
		"X-API-Key": "A2M_TEST_DEFINITELY_UNSET_VAR",
	}); err == nil {
		t.Fatalf("expected missing env var to fail")
	}

	// Invalid header name with CRLF rejected.
	if _, err := ResolveHeaderEnv(map[string]string{
		"X-Bad\r\nHeader": "A2M_TEST_API_TOKEN",
	}); err == nil {
		t.Fatalf("expected CRLF header name to be rejected")
	}
}

type fakeTimeoutErr struct{}

func (fakeTimeoutErr) Error() string   { return "Bearer secret-should-never-leak i/o timeout" }
func (fakeTimeoutErr) Timeout() bool   { return true }
func (fakeTimeoutErr) Temporary() bool { return true }

func TestOAuthDiagnoseHTTPStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		err    error
		want   string
	}{
		{"ok_200", 200, nil, DiagOK},
		{"auth_401", 401, nil, DiagAuthRequired},
		{"denied_403", 403, nil, DiagAccessDenied},
		{"not_found_404", 404, nil, DiagNotFound},
		{"timeout_504", 504, nil, DiagTimeout},
		{"unreachable_500", 500, nil, DiagUnreachable},
		{"ctx_deadline", 0, context.DeadlineExceeded, DiagTimeout},
		{"net_timeout_sanitized", 0, fakeTimeoutErr{}, DiagTimeout},
		{"generic_err_sanitized", 0, errors.New("dial https://user:pw@secret.host/body=leak"), DiagUnreachable},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := DiagnoseHTTPStatus("srv", tc.status, tc.err)
			if d.Code != tc.want {
				t.Fatalf("Code = %q, want %q", d.Code, tc.want)
			}
			if d.ServerName != "srv" {
				t.Fatalf("ServerName = %q, want srv", d.ServerName)
			}
			combined := d.Summary + " " + d.Action
			for _, forbidden := range []string{"secret-should-never-leak", "user:pw", "body=leak", "Bearer"} {
				if strings.Contains(combined, forbidden) {
					t.Fatalf("diagnostic leaked sensitive text %q: %+v", forbidden, d)
				}
			}
		})
	}
}
