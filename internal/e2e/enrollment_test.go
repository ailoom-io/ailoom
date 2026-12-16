package e2e

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestNodeEnrollmentTokenAndMTLSJoin(t *testing.T) {
	tmpDir := t.TempDir()
	hubCertDir := filepath.Join(tmpDir, "hub-certs")
	if err := os.MkdirAll(hubCertDir, 0700); err != nil {
		t.Fatal(err)
	}

	ca, err := security.GenerateSelfSignedCA("AILoom Test Root CA", 24*time.Hour)
	if err != nil {
		t.Fatalf("generate CA: %v", err)
	}
	hubCert, err := security.IssueLeafCert(ca, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")}, true, 24*time.Hour)
	if err != nil {
		t.Fatalf("issue hub cert: %v", err)
	}
	caCertPath := filepath.Join(hubCertDir, "ca.crt")
	caKeyPath := filepath.Join(hubCertDir, "ca.key")
	hubCertPath := filepath.Join(hubCertDir, "hub.crt")
	hubKeyPath := filepath.Join(hubCertDir, "hub.key")
	_ = os.WriteFile(caCertPath, ca.CertPEM, 0644)
	_ = os.WriteFile(caKeyPath, ca.KeyPEM, 0600)
	_ = os.WriteFile(hubCertPath, hubCert.CertPEM, 0644)
	_ = os.WriteFile(hubKeyPath, hubCert.KeyPEM, 0600)

	rootKey := "sk-root-enroll-e2e"
	srv, err := hub.New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         filepath.Join(tmpDir, "ailoom.db"),
		TLS: security.Config{
			Mode:              security.ModeTLS,
			CACertFile:        caCertPath,
			CAKeyFile:         caKeyPath,
			CertFile:          hubCertPath,
			KeyFile:           hubKeyPath,
			RequireClientCert: true,
		},
		Auth: config.AuthConfig{APIKeys: []string{rootKey}},
	})
	if err != nil {
		t.Fatalf("init hub: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()

	var httpAddr string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if httpAddr = srv.HTTPAddr(); httpAddr != "" && srv.GRPCAddr() != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if httpAddr == "" {
		t.Fatalf("hub failed to bind")
	}
	hubURL := "http://" + httpAddr

	// 1. Create a single-use enrollment token via admin API
	req, _ := http.NewRequest(http.MethodPost, hubURL+"/api/v1/enrollment-tokens", strings.NewReader(`{"name":"gpu-lab","role":"edge","max_uses":1,"ttl_minutes":10}`))
	req.Header.Set("Authorization", "Bearer "+rootKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("create enrollment token failed: err=%v status=%v", err, resp)
	}
	var created struct {
		Token       string `json:"token"`
		JoinCommand string `json:"join_command"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&created)
	_ = resp.Body.Close()
	if !strings.HasPrefix(created.Token, "enr-") || !strings.Contains(created.JoinCommand, "ailoom-agent join") {
		t.Fatalf("unexpected enrollment response: %+v", created)
	}

	// 2. Run agent.Enroll to generate local key + CSR, get Hub-CA-signed cert, and write agent.json
	agentDir := filepath.Join(tmpDir, "enrolled-agent")
	res, err := agent.Enroll(ctx, agent.EnrollOptions{
		HubURL:      hubURL,
		Token:       created.Token,
		NodeID:      "enrolled-gpu-01",
		ConfigPath:  filepath.Join(agentDir, "agent.json"),
		CertDir:     filepath.Join(agentDir, "certs"),
		DetectLocal: false,
	})
	if err != nil {
		t.Fatalf("agent enroll failed: %v", err)
	}
	if res.TLSMode != security.ModeTLS {
		t.Fatalf("expected tls mode, got %q", res.TLSMode)
	}

	// 3. Reusing the single-use token must fail
	if _, err := agent.Enroll(ctx, agent.EnrollOptions{
		HubURL:     hubURL,
		Token:      created.Token,
		NodeID:     "enrolled-gpu-02",
		ConfigPath: filepath.Join(agentDir, "agent2.json"),
		CertDir:    filepath.Join(agentDir, "certs2"),
	}); err == nil {
		t.Fatalf("expected second use of single-use enrollment token to fail")
	}

	// 4. Boot the enrolled Agent and verify mTLS gRPC connection to Hub
	ag, err := agent.New(res.Config)
	if err != nil {
		t.Fatalf("init enrolled agent: %v", err)
	}
	go func() { _ = ag.Run(ctx) }()

	connected := false
	nodeDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(nodeDeadline) {
		nreq, _ := http.NewRequest(http.MethodGet, hubURL+"/api/v1/nodes", nil)
		nreq.Header.Set("Authorization", "Bearer "+rootKey)
		nresp, err := http.DefaultClient.Do(nreq)
		if err == nil && nresp.StatusCode == http.StatusOK {
			var payload struct {
				Nodes []struct {
					NodeID string `json:"node_id"`
				} `json:"nodes"`
			}
			_ = json.NewDecoder(nresp.Body).Decode(&payload)
			_ = nresp.Body.Close()
			for _, n := range payload.Nodes {
				if n.NodeID == "enrolled-gpu-01" {
					connected = true
					break
				}
			}
		}
		if connected {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !connected {
		t.Fatalf("enrolled agent did not connect to mTLS Hub within timeout")
	}
}
