package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/pkg/security"
)

// EnrollOptions configures one-command node enrollment (`ailoom-agent join`).
type EnrollOptions struct {
	HubURL       string
	Token        string
	NodeID       string
	GRPCAddr     string
	ServerName   string
	ConfigPath   string
	CertDir      string
	Role         string
	DetectLocal  bool
	Force        bool
	InsecureHTTP bool
}

// EnrollResult summarizes the generated config and certificates.
type EnrollResult struct {
	NodeID     string
	HubAddr    string
	TLSMode    string
	ConfigPath string
	CertDir    string
	Config     *config.AgentConfig
}

var sanitizeNodeIDRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

// DefaultEnrollNodeID returns a sanitized hostname suitable for node_id.
func DefaultEnrollNodeID() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "ailoom-node"
	}
	clean := sanitizeNodeIDRe.ReplaceAllString(strings.TrimSpace(host), "-")
	clean = strings.Trim(clean, ".-_")
	if clean == "" {
		return "ailoom-node"
	}
	if len(clean) > 64 {
		clean = clean[:64]
	}
	return clean
}

// Enroll contacts Hub's /api/v1/nodes/enroll with a locally generated ECDSA key & CSR,
// writes the CA + signed client certificate to CertDir, and generates ConfigPath.
func Enroll(ctx context.Context, opts EnrollOptions) (*EnrollResult, error) {
	hubURL := strings.TrimRight(strings.TrimSpace(opts.HubURL), "/")
	if hubURL == "" {
		return nil, fmt.Errorf("--hub is required (e.g. http://192.168.1.10:9800)")
	}
	if !strings.HasPrefix(hubURL, "http://") && !strings.HasPrefix(hubURL, "https://") {
		hubURL = "http://" + hubURL
	}
	parsedHub, err := url.Parse(hubURL)
	if err != nil || parsedHub.Hostname() == "" {
		return nil, fmt.Errorf("invalid --hub URL %q", opts.HubURL)
	}
	token := strings.TrimSpace(opts.Token)
	if token == "" {
		return nil, fmt.Errorf("--token is required")
	}
	nodeID := strings.TrimSpace(opts.NodeID)
	if nodeID == "" {
		nodeID = DefaultEnrollNodeID()
	}
	configPath := strings.TrimSpace(opts.ConfigPath)
	if configPath == "" {
		configPath = filepath.Join("configs", "agent.json")
	}
	certDir := strings.TrimSpace(opts.CertDir)
	if certDir == "" {
		certDir = "certs"
	}
	if !opts.Force {
		if _, statErr := os.Stat(configPath); statErr == nil {
			return nil, fmt.Errorf("config file %q already exists (pass --force to overwrite)", configPath)
		}
	}

	keyPEM, csrPEM, err := security.GenerateClientKeyAndCSR(nodeID)
	if err != nil {
		return nil, err
	}

	reqBody, _ := json.Marshal(map[string]string{
		"token":   token,
		"node_id": nodeID,
		"csr_pem": string(csrPEM),
	})
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, hubURL+"/api/v1/nodes/enroll", bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	if opts.InsecureHTTP {
		client.Transport = &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		}
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("request Hub enroll endpoint: %w", err)
	}
	defer resp.Body.Close()

	rawResp, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rawResp, &errObj) == nil && errObj.Error != "" {
			return nil, fmt.Errorf("enrollment failed (%d): %s", resp.StatusCode, errObj.Error)
		}
		return nil, fmt.Errorf("enrollment failed (%d): %s", resp.StatusCode, strings.TrimSpace(string(rawResp)))
	}

	var enrollResp struct {
		NodeID        string `json:"node_id"`
		Role          string `json:"role"`
		GRPCPort      int    `json:"grpc_port"`
		GRPCAddr      string `json:"grpc_addr"`
		TLSMode       string `json:"tls_mode"`
		ServerName    string `json:"server_name"`
		CACertPEM     string `json:"ca_cert_pem"`
		ClientCertPEM string `json:"client_cert_pem"`
	}
	if err := json.Unmarshal(rawResp, &enrollResp); err != nil {
		return nil, fmt.Errorf("parse enrollment response: %w", err)
	}
	if enrollResp.GRPCPort <= 0 {
		enrollResp.GRPCPort = 9443
	}

	grpcAddr := strings.TrimSpace(opts.GRPCAddr)
	if grpcAddr == "" {
		grpcAddr = strings.TrimSpace(enrollResp.GRPCAddr)
	}
	if grpcAddr == "" {
		grpcAddr = net.JoinHostPort(parsedHub.Hostname(), fmt.Sprintf("%d", enrollResp.GRPCPort))
	}
	role := strings.TrimSpace(opts.Role)
	if role == "" {
		role = enrollResp.Role
	}
	if role == "" {
		role = "edge"
	}

	tlsCfg := security.Config{Mode: enrollResp.TLSMode}
	if tlsCfg.Mode == "" {
		tlsCfg.Mode = security.ModeTLS
	}
	if tlsCfg.Mode != security.ModeInsecure {
		if enrollResp.CACertPEM == "" || enrollResp.ClientCertPEM == "" {
			return nil, fmt.Errorf("hub returned empty certificates in TLS mode")
		}
		if err := os.MkdirAll(certDir, 0700); err != nil {
			return nil, fmt.Errorf("create cert dir %q: %w", certDir, err)
		}
		caPath := filepath.Join(certDir, "ca.crt")
		certPath := filepath.Join(certDir, "agent.crt")
		keyPath := filepath.Join(certDir, "agent.key")
		if err := os.WriteFile(caPath, []byte(enrollResp.CACertPEM), 0644); err != nil {
			return nil, fmt.Errorf("write CA cert: %w", err)
		}
		if err := os.WriteFile(certPath, []byte(enrollResp.ClientCertPEM), 0644); err != nil {
			return nil, fmt.Errorf("write client cert: %w", err)
		}
		if err := os.WriteFile(keyPath, keyPEM, 0600); err != nil {
			return nil, fmt.Errorf("write client key: %w", err)
		}
		serverName := strings.TrimSpace(opts.ServerName)
		if serverName == "" {
			serverName = enrollResp.ServerName
		}
		if serverName == "" {
			serverName = "localhost"
		}
		tlsCfg.CACertFile = filepath.ToSlash(caPath)
		tlsCfg.CertFile = filepath.ToSlash(certPath)
		tlsCfg.KeyFile = filepath.ToSlash(keyPath)
		tlsCfg.ServerName = serverName
	}

	var backends []config.AIBackendConfig
	var presets []string
	if opts.DetectLocal {
		backends, presets = detectLocalBackendsAndPresets()
	}

	agentCfg := &config.AgentConfig{
		NodeID:        nodeID,
		HubAddr:       grpcAddr,
		LogFile:       "logs/agent.log",
		Role:          role,
		Capabilities:  []string{"infer", "actions"},
		TLS:           tlsCfg,
		AIBackends:    backends,
		ActionPresets: presets,
	}
	if err := agentCfg.Validate(); err != nil {
		return nil, err
	}

	if err := os.MkdirAll(filepath.Dir(configPath), 0755); err != nil {
		return nil, fmt.Errorf("create config dir: %w", err)
	}
	pretty, err := json.MarshalIndent(agentCfg, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(configPath, append(pretty, '\n'), 0600); err != nil {
		return nil, fmt.Errorf("write agent config %q: %w", configPath, err)
	}

	return &EnrollResult{
		NodeID:     nodeID,
		HubAddr:    grpcAddr,
		TLSMode:    tlsCfg.Mode,
		ConfigPath: configPath,
		CertDir:    certDir,
		Config:     agentCfg,
	}, nil
}

func detectLocalBackendsAndPresets() ([]config.AIBackendConfig, []string) {
	var backends []config.AIBackendConfig
	var presets []string

	if tcpListening("127.0.0.1:1234") {
		backends = append(backends, config.AIBackendConfig{
			Name:           "lmstudio-local",
			Engine:         "lmstudio",
			Protocol:       "openai_http",
			Endpoint:       "http://127.0.0.1:1234",
			MaxConcurrency: 4,
		})
		presets = append(presets, "lmstudio")
	}
	if tcpListening("127.0.0.1:11434") {
		backends = append(backends, config.AIBackendConfig{
			Name:           "ollama-local",
			Engine:         "ollama",
			Protocol:       "openai_http",
			Endpoint:       "http://127.0.0.1:11434",
			MaxConcurrency: 4,
		})
		presets = append(presets, "ollama")
	}
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		presets = append(presets, "nvidia")
	}
	return backends, presets
}

func tcpListening(addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, 400*time.Millisecond)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}
