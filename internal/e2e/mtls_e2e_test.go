package e2e

import (
	"context"
	"io"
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

func TestEndToEndMutualTLSAuthentication(t *testing.T) {
	tmpDir := t.TempDir()

	// 1. Generate trusted CA, Hub server cert, and legitimate Agent client cert.
	ca, err := security.GenerateSelfSignedCA("AILoom Test Root CA", time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCA: %v", err)
	}
	hubCert, err := security.IssueLeafCert(ca, "hub.ailoom.local", []string{"hub.ailoom.local", "localhost"}, []net.IP{net.ParseIP("127.0.0.1")}, true, time.Hour)
	if err != nil {
		t.Fatalf("IssueLeafCert(hub): %v", err)
	}
	agentCert, err := security.IssueLeafCert(ca, "edge-mtls-01", nil, nil, false, time.Hour)
	if err != nil {
		t.Fatalf("IssueLeafCert(agent): %v", err)
	}

	// Generate an untrusted CA + rogue client cert to verify Hub rejects unauthorized nodes.
	rogueCA, err := security.GenerateSelfSignedCA("Rogue CA", time.Hour)
	if err != nil {
		t.Fatalf("GenerateSelfSignedCA(rogue): %v", err)
	}
	rogueCert, err := security.IssueLeafCert(rogueCA, "edge-rogue-01", nil, nil, false, time.Hour)
	if err != nil {
		t.Fatalf("IssueLeafCert(rogue): %v", err)
	}

	writePEM := func(name string, data []byte) string {
		p := filepath.Join(tmpDir, name)
		if err := os.WriteFile(p, data, 0600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}

	caFile := writePEM("ca.crt", ca.CertPEM)
	hubCertFile := writePEM("hub.crt", hubCert.CertPEM)
	hubKeyFile := writePEM("hub.key", hubCert.KeyPEM)
	agentCertFile := writePEM("agent.crt", agentCert.CertPEM)
	agentKeyFile := writePEM("agent.key", agentCert.KeyPEM)
	rogueCertFile := writePEM("rogue.crt", rogueCert.CertPEM)
	rogueKeyFile := writePEM("rogue.key", rogueCert.KeyPEM)

	// 2. Start Hub with mandatory TLS 1.3 mTLS.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 5,
		TLS: security.Config{
			Mode:              security.ModeTLS,
			CACertFile:        caFile,
			CertFile:          hubCertFile,
			KeyFile:           hubKeyFile,
			RequireClientCert: true,
		},
	})
	if err != nil {
		t.Fatalf("hub.New(mTLS): %v", err)
	}
	go func() {
		_ = hubSrv.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for mTLS hub")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 3. Start rogue Agent (signed by untrusted CA) -> must NOT appear in /api/v1/nodes.
	rogueAg, err := agent.New(&config.AgentConfig{
		NodeID:  "edge-rogue-01",
		HubAddr: hubSrv.GRPCAddr(),
		TLS: security.Config{
			Mode:       security.ModeTLS,
			CACertFile: caFile,
			CertFile:   rogueCertFile,
			KeyFile:    rogueKeyFile,
			ServerName: "hub.ailoom.local",
		},
	})
	if err != nil {
		t.Fatalf("agent.New(rogue): %v", err)
	}
	go func() {
		_ = rogueAg.Run(ctx)
	}()

	// 4. Start legitimate Agent (signed by trusted CA) -> must register over mTLS.
	goodAg, err := agent.New(&config.AgentConfig{
		NodeID:  "edge-mtls-01",
		HubAddr: hubSrv.GRPCAddr(),
		TLS: security.Config{
			Mode:       security.ModeTLS,
			CACertFile: caFile,
			CertFile:   agentCertFile,
			KeyFile:    agentKeyFile,
			ServerName: "hub.ailoom.local",
		},
	})
	if err != nil {
		t.Fatalf("agent.New(good): %v", err)
	}
	go func() {
		_ = goodAg.Run(ctx)
	}()

	baseHTTP := "http://" + hubSrv.HTTPAddr()
	goodRegistered := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get(baseHTTP + "/api/v1/nodes")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body := string(b)
			if strings.Contains(body, "edge-rogue-01") {
				t.Fatalf("rogue agent with untrusted cert should never register, got: %s", body)
			}
			if strings.Contains(body, "edge-mtls-01") {
				goodRegistered = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !goodRegistered {
		t.Fatal("legitimate mTLS agent failed to register")
	}
}
