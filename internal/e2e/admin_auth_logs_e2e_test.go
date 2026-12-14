package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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

func TestAdminLoginDeploymentsDynamicKeysAndHubAgentLogs(t *testing.T) {
	tmpDir := t.TempDir()
	hubLog := filepath.Join(tmpDir, "hub.log")
	agentLog := filepath.Join(tmpDir, "agent.log")
	stateFile := filepath.Join(tmpDir, "state.json")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 5,
		LogFile:              hubLog,
		StateFile:            stateFile,
		TLS:                  security.Config{Mode: security.ModeInsecure},
		Auth: config.AuthConfig{
			AdminUsername: "admin",
			AdminPassword: "secret-password",
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		_ = hubSrv.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub")
		}
		time.Sleep(10 * time.Millisecond)
	}

	ag, err := agent.New(&config.AgentConfig{
		NodeID:       "edge-log-01",
		HubAddr:      hubSrv.GRPCAddr(),
		LogFile:      agentLog,
		Role:         "cloud",
		Capabilities: []string{"infer", "deploy"},
		TLS:          security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		_ = ag.Run(ctx)
	}()
	defer func() {
		cancel()
		<-agentDone
		<-hubDone
	}()

	base := "http://" + hubSrv.HTTPAddr()

	// 1. Unauthenticated /api/v1/logs must be rejected (401).
	unauth, err := http.Get(base + "/api/v1/logs")
	if err != nil {
		t.Fatalf("GET unauth logs: %v", err)
	}
	unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unauthenticated /api/v1/logs, got %d", unauth.StatusCode)
	}

	// 2. Admin login -> get session token.
	loginResp, err := http.Post(base+"/api/v1/auth/login", "application/json",
		bytes.NewBufferString(`{"username":"admin","password":"secret-password"}`))
	if err != nil {
		t.Fatalf("POST login: %v", err)
	}
	defer loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on admin login, got %d", loginResp.StatusCode)
	}
	var loginData struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(loginResp.Body).Decode(&loginData)
	if loginData.Token == "" {
		t.Fatal("expected non-empty session token")
	}

	authReq := func(method, path, body string) *http.Response {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req, _ := http.NewRequest(method, base+path, rdr)
		req.Header.Set("Authorization", "Bearer "+loginData.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		return resp
	}

	// Wait for edge-log-01 to register.
	registered := false
	for i := 0; i < 50; i++ {
		r := authReq(http.MethodGet, "/api/v1/nodes", "")
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if strings.Contains(string(b), "edge-log-01") {
			registered = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !registered {
		t.Fatal("edge-log-01 did not register in time")
	}

	// 3. Register model, create deployment, and issue dynamic API key.
	rMdl := authReq(http.MethodPost, "/api/v1/models", `{"name":"qwen2.5:7b","version":"v1.0","framework":"ollama"}`)
	rMdl.Body.Close()
	if rMdl.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 for model register, got %d", rMdl.StatusCode)
	}

	rDep := authReq(http.MethodPost, "/api/v1/deployments", `{"name":"prod-qwen","model_id":"qwen2.5:7b","target_node":"edge-log-01"}`)
	rDep.Body.Close()
	if rDep.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 for async deployment create, got %d", rDep.StatusCode)
	}
	// Poll until async deployment finishes running.
	depRunning := false
	for i := 0; i < 60; i++ {
		r := authReq(http.MethodGet, "/api/v1/deployments", "")
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if strings.Contains(string(b), `"status":"running"`) {
			depRunning = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !depRunning {
		t.Fatal("async deployment did not reach running state in time")
	}

	rKey := authReq(http.MethodPost, "/api/v1/keys", `{"name":"external-app","qps_limit":100}`)
	var issuedKey struct {
		Secret string `json:"secret"`
	}
	_ = json.NewDecoder(rKey.Body).Decode(&issuedKey)
	rKey.Body.Close()
	if !strings.HasPrefix(issuedKey.Secret, "sk-ailoom-") {
		t.Fatalf("expected sk-ailoom- prefix, got %q", issuedKey.Secret)
	}

	// Plaintext must never come back from the listing endpoint.
	listResp := authReq(http.MethodGet, "/api/v1/keys", "")
	listBody, _ := io.ReadAll(listResp.Body)
	listResp.Body.Close()
	if strings.Contains(string(listBody), issuedKey.Secret) || strings.Contains(string(listBody), "key_hash") {
		t.Fatalf("listing leaked key material: %s", string(listBody))
	}

	// Verify newly issued dynamic API key can authenticate /v1/models.
	keyReq, _ := http.NewRequest(http.MethodGet, base+"/v1/models", nil)
	keyReq.Header.Set("Authorization", "Bearer "+issuedKey.Secret)
	keyResp, err := http.DefaultClient.Do(keyReq)
	if err != nil {
		t.Fatalf("GET /v1/models with dynamic key: %v", err)
	}
	keyResp.Body.Close()
	if keyResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with dynamic API key, got %d", keyResp.StatusCode)
	}

	// 4. Fetch Hub logs and remote Agent logs over reverse gRPC ControlStream.
	hubLogsResp := authReq(http.MethodGet, "/api/v1/logs?limit=50", "")
	hubLogsBody, _ := io.ReadAll(hubLogsResp.Body)
	hubLogsResp.Body.Close()
	if hubLogsResp.StatusCode != http.StatusOK || !strings.Contains(string(hubLogsBody), "node registered: id=edge-log-01") {
		t.Fatalf("unexpected hub logs response: %s", string(hubLogsBody))
	}

	agentLogsResp := authReq(http.MethodGet, "/api/v1/nodes/edge-log-01/logs?limit=50", "")
	agentLogsBody, _ := io.ReadAll(agentLogsResp.Body)
	agentLogsResp.Body.Close()
	if agentLogsResp.StatusCode != http.StatusOK || !strings.Contains(string(agentLogsBody), "registered with hub=") {
		t.Fatalf("unexpected agent logs response: %s", string(agentLogsBody))
	}

	// 5. Verify log files and state file were persisted to disk.
	for _, f := range []string{hubLog, agentLog, stateFile} {
		if info, err := os.Stat(f); err != nil || info.Size() == 0 {
			t.Fatalf("expected persisted non-empty file %s, err=%v", f, err)
		}
	}

	// 6. Logout revokes the admin session token immediately.
	logoutResp := authReq(http.MethodPost, "/api/v1/auth/logout", "")
	logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on logout, got %d", logoutResp.StatusCode)
	}
	afterLogout := authReq(http.MethodGet, "/api/v1/logs?limit=10", "")
	afterLogout.Body.Close()
	if afterLogout.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", afterLogout.StatusCode)
	}
}
