package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestEndToEndReverseTunnelActionAndStreamingInference(t *testing.T) {
	// 1. Start a mock loopback-only local AI server (simulating Ollama/vLLM SSE streaming).
	mockAI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		chunks := []string{
			"data: {\"choices\":[{\"delta\":{\"content\":\"Hello\"}}]}\n\n",
			"data: {\"choices\":[{\"delta\":{\"content\":\" AILoom!\"}}]}\n\n",
			"data: [DONE]\n\n",
		}
		for _, c := range chunks {
			_, _ = io.WriteString(w, c)
			if flusher != nil {
				flusher.Flush()
			}
			time.Sleep(15 * time.Millisecond)
		}
	}))
	defer mockAI.Close()

	// 2. Start real ailoom-hub on ephemeral ports.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 5,
		TLS:                  security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}
	go func() {
		_ = hubSrv.Run(ctx)
	}()

	// Wait until Hub has bound both ports.
	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub to bind addresses")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 3. Start real ailoom-agent connecting outbound to Hub.
	agCfg := &config.AgentConfig{
		NodeID:  "edge-test-01",
		HubAddr: hubSrv.GRPCAddr(),
		Labels:  map[string]string{"gpu": "mock-4090"},
		TLS:     security.Config{Mode: security.ModeInsecure},
		AIBackends: []config.AIBackendConfig{
			{
				Name:           "mock-qwen",
				Protocol:       "openai_http",
				Endpoint:       mockAI.URL,
				MaxConcurrency: 2,
			},
		},
		Actions: []config.ActionConfig{
			{
				Name:       "go_version",
				Command:    []string{"go", "version"},
				TimeoutSec: 5,
			},
		},
	}
	if err := agCfg.Validate(); err != nil {
		t.Fatalf("agent config validate failed: %v", err)
	}
	ag, err := agent.New(agCfg)
	if err != nil {
		t.Fatalf("agent.New failed: %v", err)
	}
	go func() {
		_ = ag.Run(ctx)
	}()

	baseHTTP := "http://" + hubSrv.HTTPAddr()

	// 4. Wait for node registration to appear in /api/v1/nodes.
	registered := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get(baseHTTP + "/api/v1/nodes")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), "edge-test-01") {
				registered = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !registered {
		t.Fatal("agent did not register with hub in time")
	}

	// 5. Invoke whitelisted action over reverse ControlStream.
	actReq := bytes.NewBufferString(`{"action":"go_version"}`)
	resp, err := http.Post(baseHTTP+"/api/v1/nodes/edge-test-01/actions", "application/json", actReq)
	if err != nil {
		t.Fatalf("invoke action request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("expected 200 for whitelisted action, got %d: %s", resp.StatusCode, string(b))
	}
	var actRes struct {
		ExitCode int    `json:"exit_code"`
		Stdout   string `json:"stdout"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&actRes); err != nil {
		t.Fatalf("decode action result: %v", err)
	}
	if actRes.ExitCode != 0 || !strings.Contains(actRes.Stdout, "go version") {
		t.Fatalf("unexpected whitelisted action result: %+v", actRes)
	}

	// 6. Verify non-whitelisted action is blocked on edge node.
	badReq := bytes.NewBufferString(`{"action":"unauthorized_shell"}`)
	badResp, err := http.Post(baseHTTP+"/api/v1/nodes/edge-test-01/actions", "application/json", badReq)
	if err != nil {
		t.Fatalf("invoke bad action request failed: %v", err)
	}
	defer badResp.Body.Close()
	badBody, _ := io.ReadAll(badResp.Body)
	if !strings.Contains(string(badBody), "not whitelisted") {
		t.Fatalf("expected whitelist rejection, got: %s", string(badBody))
	}

	// 7. Invoke OpenAI-compatible streaming chat completion over reverse InferenceStream.
	// Retry briefly in case InferenceStream attaches a few milliseconds after ControlStream.
	var inferBody string
	var lastErr error
	for i := 0; i < 20; i++ {
		reqBody := bytes.NewBufferString(`{"model":"mock-qwen","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		infResp, err := http.Post(baseHTTP+"/v1/chat/completions", "application/json", reqBody)
		if err != nil {
			lastErr = err
			time.Sleep(50 * time.Millisecond)
			continue
		}
		b, _ := io.ReadAll(infResp.Body)
		infResp.Body.Close()
		if infResp.StatusCode == http.StatusServiceUnavailable {
			lastErr = fmt.Errorf("503: %s", string(b))
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if infResp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 from /v1/chat/completions, got %d: %s", infResp.StatusCode, string(b))
		}
		inferBody = string(b)
		lastErr = nil
		break
	}
	if lastErr != nil {
		t.Fatalf("inference stream failed: %v", lastErr)
	}
	if !strings.Contains(inferBody, "Hello") || !strings.Contains(inferBody, "AILoom!") || !strings.Contains(inferBody, "[DONE]") {
		t.Fatalf("unexpected streamed inference response: %s", inferBody)
	}

	// 8. Verify embedded Web Dashboard and status API.
	uiResp, err := http.Get(baseHTTP + "/")
	if err != nil {
		t.Fatalf("GET / failed: %v", err)
	}
	uiBody, _ := io.ReadAll(uiResp.Body)
	uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK || !strings.Contains(string(uiBody), "AILoom Hub") {
		t.Fatalf("expected embedded Web UI HTML, got status=%d", uiResp.StatusCode)
	}

	statusResp, err := http.Get(baseHTTP + "/api/v1/status")
	if err != nil {
		t.Fatalf("GET /api/v1/status failed: %v", err)
	}
	statusBody, _ := io.ReadAll(statusResp.Body)
	statusResp.Body.Close()
	if statusResp.StatusCode != http.StatusOK || !strings.Contains(string(statusBody), `"online_nodes":1`) {
		t.Fatalf("unexpected /api/v1/status response: %s", string(statusBody))
	}
}
