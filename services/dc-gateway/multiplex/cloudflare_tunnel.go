package multiplex

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	tryCloudflareURLPattern = regexp.MustCompile(`https://[a-zA-Z0-9-]+\.trycloudflare\.com`)
	validHostnamePattern    = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)+$`)
	tunnelUUIDPattern       = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
)

const defaultNamedTunnelName = "a2m-mcp"

// PublicTunnelConfig stores the persisted permanent custom domain configuration
// under ~/.a2m/public-tunnel.json so users never need to pass env vars manually.
type PublicTunnelConfig struct {
	Mode       string `json:"mode"`                 // "quick" | "named"
	TunnelName string `json:"tunnelName,omitempty"` // e.g. "a2m-mcp"
	TunnelID   string `json:"tunnelId,omitempty"`
	Hostname   string `json:"hostname,omitempty"` // e.g. "a2m.yourdomain.com"
	PublicURL  string `json:"publicUrl,omitempty"`
	ConfigPath string `json:"configPath,omitempty"`
}

func publicTunnelStateDir() string {
	if explicit := strings.TrimSpace(os.Getenv("A2M_STATE_DIR")); explicit != "" {
		return explicit
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".a2m")
}

func publicTunnelConfigPath() string {
	dir := publicTunnelStateDir()
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "public-tunnel.json")
}

func loadPublicTunnelConfig() *PublicTunnelConfig {
	p := publicTunnelConfigPath()
	if p == "" {
		return nil
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var cfg PublicTunnelConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil
	}
	if cfg.Hostname == "" && cfg.PublicURL == "" {
		return nil
	}
	return &cfg
}

func savePublicTunnelConfig(cfg *PublicTunnelConfig) error {
	dir := publicTunnelStateDir()
	if dir == "" {
		return errors.New("unable to resolve ~/.a2m state directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "public-tunnel.json"), data, 0o600)
}

func deletePublicTunnelConfig() error {
	p := publicTunnelConfigPath()
	if p == "" {
		return nil
	}
	if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func cloudflaredCertPath() string {
	if envCert := strings.TrimSpace(os.Getenv("TUNNEL_ORIGIN_CERT")); envCert != "" {
		return envCert
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cloudflared", "cert.pem")
}

func isCloudflaredLoggedIn() bool {
	p := cloudflaredCertPath()
	if p == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func normalizeHostname(raw string) (string, error) {
	h := strings.TrimSpace(raw)
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimPrefix(h, "http://")
	h = strings.TrimRight(h, "/")
	if idx := strings.Index(h, "/"); idx != -1 {
		h = h[:idx]
	}
	h = strings.ToLower(strings.TrimSpace(h))
	if !validHostnamePattern.MatchString(h) {
		return "", fmt.Errorf("invalid hostname %q (expected e.g. a2m.yourdomain.com)", raw)
	}
	return h, nil
}

func writeCloudflaredConfigFile(tunnelID, credFile, hostname, localOrigin string) (string, error) {
	dir := publicTunnelStateDir()
	if dir == "" {
		return "", errors.New("unable to resolve ~/.a2m directory")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	cfgPath := filepath.Join(dir, "cloudflared-config.yml")
	content := fmt.Sprintf("tunnel: %s\ncredentials-file: %s\ningress:\n  - hostname: %s\n    service: %s\n  - service: http_status:404\n",
		tunnelID, credFile, hostname, localOrigin)
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		return "", err
	}
	return cfgPath, nil
}

// SetupPermanentDomain automates the full Cloudflare Named Tunnel flow:
// 1. Triggers `cloudflared tunnel login` (browser one-click) if cert.pem is missing
// 2. Creates or reuses the `a2m-mcp` named tunnel
// 3. Routes DNS CNAME (`cloudflared tunnel route dns --overwrite-dns`)
// 4. Writes ~/.a2m/cloudflared-config.yml and ~/.a2m/public-tunnel.json
func SetupPermanentDomain(rawHostname string, localOrigin string) (*PublicTunnelConfig, error) {
	hostname, err := normalizeHostname(rawHostname)
	if err != nil {
		return nil, err
	}
	cfBin, err := FindCloudflaredBinary()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(localOrigin) == "" {
		localOrigin = "http://127.0.0.1:8765"
	}

	// Step 1: Ensure Cloudflare login (opens browser once if needed)
	if !isCloudflaredLoggedIn() {
		loginCmd := exec.Command(cfBin, "tunnel", "login")
		loginCmd.Stdout = os.Stdout
		loginCmd.Stderr = os.Stderr
		if err := loginCmd.Run(); err != nil {
			return nil, fmt.Errorf("cloudflared login failed: %w", err)
		}
		if !isCloudflaredLoggedIn() {
			return nil, errors.New("cloudflared login completed without creating cert.pem")
		}
	}

	// Step 2: Resolve existing tunnel ID or create a new `a2m-mcp` tunnel
	tunnelID, err := ensureNamedCloudflareTunnel(cfBin, defaultNamedTunnelName)
	if err != nil {
		return nil, err
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	credFile := filepath.Join(home, ".cloudflared", tunnelID+".json")
	if _, statErr := os.Stat(credFile); statErr != nil {
		return nil, fmt.Errorf("tunnel credentials file not found at %s", credFile)
	}

	// Step 3: Route DNS automatically
	dnsOut, dnsErr := exec.Command(cfBin, "tunnel", "route", "dns", "--overwrite-dns", defaultNamedTunnelName, hostname).CombinedOutput()
	if dnsErr != nil {
		return nil, fmt.Errorf("DNS route failed for %s: %s (%w)", hostname, strings.TrimSpace(string(dnsOut)), dnsErr)
	}

	// Step 4: Write config and persist metadata
	cfgPath, err := writeCloudflaredConfigFile(tunnelID, credFile, hostname, localOrigin)
	if err != nil {
		return nil, err
	}
	pubCfg := &PublicTunnelConfig{
		Mode:       "named",
		TunnelName: defaultNamedTunnelName,
		TunnelID:   tunnelID,
		Hostname:   hostname,
		PublicURL:  "https://" + hostname,
		ConfigPath: cfgPath,
	}
	if err := savePublicTunnelConfig(pubCfg); err != nil {
		return nil, err
	}
	return pubCfg, nil
}

func ensureNamedCloudflareTunnel(cfBin, tunnelName string) (string, error) {
	// Check existing tunnels first
	if out, err := exec.Command(cfBin, "tunnel", "list", "--output", "json").Output(); err == nil {
		var list []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}
		if json.Unmarshal(out, &list) == nil {
			for _, item := range list {
				if item.Name == tunnelName && item.ID != "" {
					return item.ID, nil
				}
			}
		}
	}

	createOut, err := exec.Command(cfBin, "tunnel", "create", tunnelName).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("create tunnel %q failed: %s (%w)", tunnelName, strings.TrimSpace(string(createOut)), err)
	}
	if id := tunnelUUIDPattern.FindString(string(createOut)); id != "" {
		return id, nil
	}
	return "", fmt.Errorf("created tunnel %q but could not parse tunnel UUID", tunnelName)
}

// FindCloudflaredBinary locates the cloudflared executable from env override, PATH, or Homebrew paths.
func FindCloudflaredBinary() (string, error) {
	if explicit := strings.TrimSpace(os.Getenv("A2M_CLOUDFLARED_BINARY")); explicit != "" {
		if info, err := os.Stat(explicit); err == nil && !info.IsDir() {
			return explicit, nil
		}
	}
	if p, err := exec.LookPath("cloudflared"); err == nil {
		return p, nil
	}
	for _, candidate := range []string{"/opt/homebrew/bin/cloudflared", "/usr/local/bin/cloudflared"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	return "", errors.New("cloudflared binary not found. Install via Homebrew: brew install cloudflared")
}

// PublicURL returns the active public HTTPS origin (from active Cloudflare Tunnel, saved config, or A2M_PUBLIC_URL).
func (s *Server) PublicURL() string {
	s.mu.RLock()
	active := s.publicTunnelURL
	s.mu.RUnlock()
	if active != "" {
		return active
	}
	if saved := loadPublicTunnelConfig(); saved != nil && saved.PublicURL != "" {
		return strings.TrimRight(saved.PublicURL, "/")
	}
	return strings.TrimRight(strings.TrimSpace(os.Getenv("A2M_PUBLIC_URL")), "/")
}

func (s *Server) publicTunnelSnapshot() map[string]interface{} {
	_, cfErr := FindCloudflaredBinary()
	saved := loadPublicTunnelConfig()

	s.mu.RLock()
	state := s.publicTunnelState
	if state == "" {
		state = "Disconnected"
	}
	mode := s.publicTunnelMode
	pubURL := s.publicTunnelURL
	lastErr := s.publicTunnelError
	var uptime int64
	if state == "Connected" && !s.publicTunnelAt.IsZero() {
		uptime = int64(time.Since(s.publicTunnelAt).Seconds())
	}
	s.mu.RUnlock()

	configuredHostname := ""
	if saved != nil {
		configuredHostname = saved.Hostname
		if pubURL == "" && saved.PublicURL != "" {
			pubURL = strings.TrimRight(saved.PublicURL, "/")
		}
		if mode == "" && saved.Mode != "" {
			mode = saved.Mode
		}
	}
	if pubURL == "" {
		pubURL = strings.TrimRight(strings.TrimSpace(os.Getenv("A2M_PUBLIC_URL")), "/")
	}

	mcpURL := ""
	if pubURL != "" {
		mcpURL = strings.TrimRight(pubURL, "/") + "/mcp"
	}
	pairingCode := ""
	oauthClients := 0
	if s.oauthServer != nil {
		pairingCode = s.oauthServer.PairingCode()
		oauthClients = s.oauthServer.ClientCount()
	}

	return map[string]interface{}{
		"provider":             "cloudflare",
		"state":                state,
		"mode":                 mode,
		"configuredHostname":   configuredHostname,
		"publicUrl":            pubURL,
		"mcpUrl":               mcpURL,
		"pairingCode":          pairingCode,
		"oauthClientsCount":    oauthClients,
		"uptimeSeconds":        uptime,
		"error":                lastErr,
		"cloudflaredInstalled": cfErr == nil,
		"cloudflaredLoggedIn":  isCloudflaredLoggedIn(),
	}
}

func (s *Server) localGatewayOrigin() string {
	s.mu.RLock()
	listenAddr := s.listenAddr
	s.mu.RUnlock()
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8765"
	}
	if strings.HasPrefix(listenAddr, ":") {
		return "http://127.0.0.1" + listenAddr
	}
	return "http://" + listenAddr
}

func (s *Server) handlePublicTunnelSetupDomain(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method == http.MethodDelete {
		_ = deletePublicTunnelConfig()
		s.stopPublicTunnelProcess()
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "cleared",
			"message": "Permanent domain removed. Next start will use zero-config Quick Tunnel.",
		})
		return
	}

	var reqBody struct {
		Hostname string `json:"hostname"`
	}
	if r.Body != nil {
		if data, err := io.ReadAll(io.LimitReader(r.Body, 8*1024)); err == nil {
			_ = json.Unmarshal(data, &reqBody)
		}
	}
	cfg, err := SetupPermanentDomain(reqBody.Hostname, s.localGatewayOrigin())
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ERROR",
			"message": err.Error(),
		})
		return
	}

	// Automatically start the newly configured named tunnel
	s.stopPublicTunnelProcess()
	if startErr := s.startNamedConfigTunnel(cfg); startErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ERROR",
			"message": fmt.Sprintf("Domain configured (%s) but failed to start tunnel: %v", cfg.PublicURL, startErr),
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "Connected",
		"mode":        "named",
		"hostname":    cfg.Hostname,
		"publicUrl":   cfg.PublicURL,
		"mcpUrl":      cfg.PublicURL + "/mcp",
		"pairingCode": s.oauthServer.PairingCode(),
	})
}

func (s *Server) startNamedConfigTunnel(cfg *PublicTunnelConfig) error {
	cfBin, err := FindCloudflaredBinary()
	if err != nil {
		return err
	}
	// Refresh config file in case local port changed
	home, _ := os.UserHomeDir()
	credFile := filepath.Join(home, ".cloudflared", cfg.TunnelID+".json")
	cfgPath := cfg.ConfigPath
	if cfg.TunnelID != "" && cfg.Hostname != "" {
		if updated, writeErr := writeCloudflaredConfigFile(cfg.TunnelID, credFile, cfg.Hostname, s.localGatewayOrigin()); writeErr == nil {
			cfgPath = updated
		}
	}

	cmd := exec.Command(cfBin, "tunnel", "--no-autoupdate", "--config", cfgPath, "run", cfg.TunnelName)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return err
	}

	s.mu.Lock()
	s.publicTunnelCmd = cmd
	s.publicTunnelState = "Connected"
	s.publicTunnelMode = "named"
	s.publicTunnelURL = strings.TrimRight(cfg.PublicURL, "/")
	s.publicTunnelError = ""
	s.publicTunnelAt = time.Now()
	s.mu.Unlock()

	go func() {
		waitErr := cmd.Wait()
		s.mu.Lock()
		if s.publicTunnelCmd == cmd {
			s.publicTunnelCmd = nil
			s.publicTunnelState = "Disconnected"
			s.publicTunnelAt = time.Time{}
			if waitErr != nil {
				s.publicTunnelError = waitErr.Error()
			}
		}
		s.mu.Unlock()
		log.Printf("[Cloudflare Named Tunnel] exited (err=%v)", waitErr)
	}()
	return nil
}

func (s *Server) handlePublicTunnelConnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	cfBin, err := FindCloudflaredBinary()
	if err != nil {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":  "ERROR",
			"message": err.Error(),
		})
		return
	}

	var reqBody struct {
		Token     string `json:"token"`
		PublicURL string `json:"publicUrl"`
	}
	if r.Body != nil {
		if data, readErr := io.ReadAll(io.LimitReader(r.Body, 16*1024)); readErr == nil && len(strings.TrimSpace(string(data))) > 0 {
			_ = json.Unmarshal(data, &reqBody)
		}
	}

	s.mu.RLock()
	if s.publicTunnelCmd != nil && s.publicTunnelState == "Connected" {
		snap := s.publicTunnelURL
		s.mu.RUnlock()
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status":    "already_connected",
			"publicUrl": snap,
			"mcpUrl":    snap + "/mcp",
		})
		return
	}
	s.mu.RUnlock()

	token := strings.TrimSpace(reqBody.Token)
	if token == "" {
		token = strings.TrimSpace(os.Getenv("A2M_CLOUDFLARE_TOKEN"))
	}

	// If a permanent named tunnel was previously set up via SetupPermanentDomain, use it automatically!
	if token == "" && strings.TrimSpace(reqBody.PublicURL) == "" {
		if saved := loadPublicTunnelConfig(); saved != nil && saved.Mode == "named" && saved.ConfigPath != "" {
			if startErr := s.startNamedConfigTunnel(saved); startErr != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]string{
					"status":  "ERROR",
					"message": fmt.Sprintf("failed to start saved permanent tunnel: %v", startErr),
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":      "Connected",
				"provider":    "cloudflare",
				"mode":        "named",
				"hostname":    saved.Hostname,
				"publicUrl":   saved.PublicURL,
				"mcpUrl":      strings.TrimRight(saved.PublicURL, "/") + "/mcp",
				"pairingCode": s.oauthServer.PairingCode(),
			})
			return
		}
	}

	customURL := strings.TrimRight(strings.TrimSpace(reqBody.PublicURL), "/")
	if customURL == "" {
		customURL = strings.TrimRight(strings.TrimSpace(os.Getenv("A2M_PUBLIC_URL")), "/")
	}
	if customURL != "" {
		parsed, parseErr := url.Parse(customURL)
		if parseErr != nil || parsed.Scheme != "https" || parsed.Host == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"status":  "ERROR",
				"message": "publicUrl must be a valid https:// URL",
			})
			return
		}
	}

	localOrigin := s.localGatewayOrigin()
	var cmd *exec.Cmd
	mode := "quick"
	if token != "" {
		mode = "named"
		cmd = exec.Command(cfBin, "tunnel", "--no-autoupdate", "run", "--token", token)
	} else {
		cmd = exec.Command(cfBin, "tunnel", "--no-autoupdate", "--url", localOrigin)
	}

	stderrPipe, pipeErr := cmd.StderrPipe()
	if pipeErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ERROR",
			"message": "failed to attach cloudflared output pipe",
		})
		return
	}
	cmd.Stdout = io.Discard

	if startErr := cmd.Start(); startErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"status":  "ERROR",
			"message": fmt.Sprintf("failed to start cloudflared: %v", startErr),
		})
		return
	}

	s.mu.Lock()
	s.publicTunnelCmd = cmd
	s.publicTunnelState = "Connecting"
	s.publicTunnelMode = mode
	s.publicTunnelError = ""
	if mode == "named" && customURL != "" {
		s.publicTunnelURL = customURL
		s.publicTunnelState = "Connected"
		s.publicTunnelAt = time.Now()
	}
	s.mu.Unlock()

	urlReady := make(chan string, 1)
	go func() {
		scanner := bufio.NewScanner(stderrPipe)
		scanner.Buffer(make([]byte, 4096), 64*1024)
		for scanner.Scan() {
			line := scanner.Text()
			if mode == "quick" {
				if match := tryCloudflareURLPattern.FindString(line); match != "" {
					s.mu.Lock()
					if s.publicTunnelCmd == cmd {
						s.publicTunnelURL = match
						s.publicTunnelState = "Connected"
						s.publicTunnelAt = time.Now()
					}
					s.mu.Unlock()
					select {
					case urlReady <- match:
					default:
					}
				}
			}
		}
	}()

	go func() {
		waitErr := cmd.Wait()
		s.mu.Lock()
		if s.publicTunnelCmd == cmd {
			s.publicTunnelCmd = nil
			s.publicTunnelState = "Disconnected"
			s.publicTunnelURL = ""
			s.publicTunnelAt = time.Time{}
			if waitErr != nil {
				s.publicTunnelError = waitErr.Error()
			}
		}
		s.mu.Unlock()
		log.Printf("[Cloudflare Tunnel] exited (err=%v)", waitErr)
	}()

	if mode == "quick" {
		select {
		case pubURL := <-urlReady:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":      "Connected",
				"provider":    "cloudflare",
				"mode":        "quick",
				"publicUrl":   pubURL,
				"mcpUrl":      pubURL + "/mcp",
				"pairingCode": s.oauthServer.PairingCode(),
			})
			return
		case <-time.After(15 * time.Second):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status":   "Connecting",
				"provider": "cloudflare",
				"mode":     "quick",
				"message":  "cloudflared is starting; check /api/status shortly for the public URL",
			})
			return
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      "Connected",
		"provider":    "cloudflare",
		"mode":        "named",
		"publicUrl":   customURL,
		"mcpUrl":      strings.TrimRight(customURL, "/") + "/mcp",
		"pairingCode": s.oauthServer.PairingCode(),
	})
}

func (s *Server) stopPublicTunnelProcess() {
	s.mu.Lock()
	cmd := s.publicTunnelCmd
	s.publicTunnelCmd = nil
	s.publicTunnelState = "Disconnected"
	s.publicTunnelURL = ""
	s.publicTunnelMode = ""
	s.publicTunnelAt = time.Time{}
	s.publicTunnelError = ""
	s.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (s *Server) handlePublicTunnelDisconnect(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	s.stopPublicTunnelProcess()
	_ = json.NewEncoder(w).Encode(map[string]string{
		"status":   "Disconnected",
		"provider": "cloudflare",
	})
}
