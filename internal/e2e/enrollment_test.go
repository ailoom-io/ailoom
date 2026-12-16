package e2e

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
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
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.Run(ctx)
	}()
	defer func() {
		cancel()
		<-srvDone
	}()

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

	// 1b. Sending a bad CSR must NOT consume the single-use token
	badReq, _ := http.NewRequest(http.MethodPost, hubURL+"/api/v1/nodes/enroll",
		strings.NewReader(`{"token":"`+created.Token+`","node_id":"enrolled-gpu-01","csr_pem":"not-a-valid-csr"}`))
	badReq.Header.Set("Content-Type", "application/json")
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil || badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 on bad CSR, got err=%v status=%v", err, badResp)
	}
	_ = badResp.Body.Close()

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

	// 5. CN spoofing check: same valid cert (CN=enrolled-gpu-01) claiming node_id=spoofed-node must be rejected
	spoofCfg := *res.Config
	spoofCfg.NodeID = "spoofed-node"
	spoofAg, err := agent.New(&spoofCfg)
	if err != nil {
		t.Fatalf("init spoof agent: %v", err)
	}
	spoofCtx, spoofCancel := context.WithTimeout(ctx, 600*time.Millisecond)
	go func() { _ = spoofAg.Run(spoofCtx) }()
	<-spoofCtx.Done()
	spoofCancel()

	// Verify spoofed-node never registered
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
			if n.NodeID == "spoofed-node" {
				t.Fatalf("spoofed-node was allowed to register despite cert CN mismatch")
			}
		}
	}

	// 6. Revoke node via POST /api/v1/nodes/enrolled-gpu-01/revoke -> immediately kicked & cannot reconnect
	revReq, _ := http.NewRequest(http.MethodPost, hubURL+"/api/v1/nodes/enrolled-gpu-01/revoke", nil)
	revReq.Header.Set("Authorization", "Bearer "+rootKey)
	revResp, err := http.DefaultClient.Do(revReq)
	if err != nil || revResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke node failed: err=%v status=%v", err, revResp)
	}
	_ = revResp.Body.Close()

	kicked := false
	kickDeadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(kickDeadline) {
		creq, _ := http.NewRequest(http.MethodGet, hubURL+"/api/v1/nodes", nil)
		creq.Header.Set("Authorization", "Bearer "+rootKey)
		cresp, err := http.DefaultClient.Do(creq)
		if err == nil && cresp.StatusCode == http.StatusOK {
			var payload struct {
				Nodes []struct {
					NodeID string `json:"node_id"`
				} `json:"nodes"`
			}
			_ = json.NewDecoder(cresp.Body).Decode(&payload)
			_ = cresp.Body.Close()
			stillOnline := false
			for _, n := range payload.Nodes {
				if n.NodeID == "enrolled-gpu-01" {
					stillOnline = true
					break
				}
			}
			if !stillOnline {
				kicked = true
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !kicked {
		t.Fatalf("revoked node was not disconnected from Hub within timeout")
	}
}

func TestAgentAutoRenewShortLivedCert(t *testing.T) {
	tmpDir := t.TempDir()
	ca, err := security.GenerateSelfSignedCA("AILoom Renew Test CA", 400*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hubCert, err := security.IssueLeafCert(ca, "localhost", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")}, true, 365*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	// Issue a short-lived agent cert (2h remaining < 30d lead time) to trigger immediate auto-renewal
	agentCert, err := security.IssueLeafCert(ca, "renew-gpu-01", nil, nil, false, 2*time.Hour)
	if err != nil {
		t.Fatal(err)
	}

	write := func(name string, data []byte) string {
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	caCertPath := write("ca.crt", ca.CertPEM)
	caKeyPath := write("ca.key", ca.KeyPEM)
	hubCertPath := write("hub.crt", hubCert.CertPEM)
	hubKeyPath := write("hub.key", hubCert.KeyPEM)
	agentCertPath := write("agent.crt", agentCert.CertPEM)
	agentKeyPath := write("agent.key", agentCert.KeyPEM)

	srv, err := hub.New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         filepath.Join(tmpDir, "renew.db"),
		TLS: security.Config{
			Mode:              security.ModeTLS,
			CACertFile:        caCertPath,
			CAKeyFile:         caKeyPath,
			CertFile:          hubCertPath,
			KeyFile:           hubKeyPath,
			RequireClientCert: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = srv.Run(ctx)
	}()
	defer func() {
		cancel()
		<-srvDone
	}()

	deadline := time.Now().Add(5 * time.Second)
	for srv.GRPCAddr() == "" && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	ag, err := agent.New(&config.AgentConfig{
		NodeID:  "renew-gpu-01",
		HubAddr: srv.GRPCAddr(),
		TLS: security.Config{
			Mode:       security.ModeTLS,
			CACertFile: caCertPath,
			CertFile:   agentCertPath,
			KeyFile:    agentKeyPath,
			ServerName: "localhost",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = ag.Run(ctx) }()

	// Poll on-disk agent.crt until its NotAfter jumps beyond 300 days
	renewed := false
	renewDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(renewDeadline) {
		if raw, err := os.ReadFile(agentCertPath); err == nil {
			if blk, _ := pem.Decode(raw); blk != nil {
				if parsed, err := x509.ParseCertificate(blk.Bytes); err == nil {
					if time.Until(parsed.NotAfter) > 300*24*time.Hour {
						renewed = true
						break
					}
				}
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !renewed {
		t.Fatalf("expected agent.crt to be auto-renewed to ~365d validity within timeout")
	}
}
