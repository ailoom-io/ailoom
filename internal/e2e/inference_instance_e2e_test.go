package e2e

import (
	"bytes"
	"context"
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

// TestInferenceInstanceRouting 验证一个 Agent 挂两个推理实例时：
// 1) 两个模型分别命中各自实例（响应标记可区分）；
// 2) /v1/models 的 owned_by 指向实例；
// 3) 停掉一个实例只影响它承载的模型。
func TestInferenceInstanceRouting(t *testing.T) {
	newMockBackend := func(marker string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/chat/completions" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+marker+"\"}}]}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
	}
	mockA := newMockBackend("A-LOOM")
	defer mockA.Close()
	mockB := newMockBackend("B-LOOM")
	defer mockB.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 1,
		TLS:                  security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}
	go func() { _ = hubSrv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub to bind addresses")
		}
		time.Sleep(10 * time.Millisecond)
	}

	agCfg := &config.AgentConfig{
		NodeID:  "edge-test-02",
		HubAddr: hubSrv.GRPCAddr(),
		TLS:     security.Config{Mode: security.ModeInsecure},
		AIBackends: []config.AIBackendConfig{
			{Name: "inst-a", Engine: "ollama", Protocol: "openai_http", Endpoint: mockA.URL, Models: []string{"mock-a"}, MaxConcurrency: 2},
			{Name: "inst-b", Engine: "vllm", Protocol: "openai_http", Endpoint: mockB.URL, Models: []string{"mock-b"}, MaxConcurrency: 1},
		},
	}
	if err := agCfg.Validate(); err != nil {
		t.Fatalf("agent config validate failed: %v", err)
	}
	ag, err := agent.New(agCfg)
	if err != nil {
		t.Fatalf("agent.New failed: %v", err)
	}
	go func() { _ = ag.Run(ctx) }()

	baseHTTP := "http://" + hubSrv.HTTPAddr()

	// 等待 InferenceStream 挂载：/v1/models 出现全部实例即视为就绪。
	modelsReady := false
	for i := 0; i < 100; i++ {
		resp, err := http.Get(baseHTTP + "/v1/models")
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(body), "instance:edge-test-02/inst-a") &&
				strings.Contains(string(body), "instance:edge-test-02/inst-b") {
				modelsReady = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !modelsReady {
		t.Fatal("/v1/models did not expose both inference instances in time")
	}

	chat := func(model string) (int, string, http.Header) {
		reqBody := bytes.NewBufferString(`{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
		resp, err := http.Post(baseHTTP+"/v1/chat/completions", "application/json", reqBody)
		if err != nil {
			t.Fatalf("chat request for %s failed: %v", model, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return resp.StatusCode, string(body), resp.Header
	}

	// 1) 两个模型分别命中各自实例。
	codeA, bodyA, headerA := chat("mock-a")
	if codeA != http.StatusOK || !strings.Contains(bodyA, "A-LOOM") || strings.Contains(bodyA, "B-LOOM") {
		t.Fatalf("expected mock-a to hit instance inst-a, got %d: %s", codeA, bodyA)
	}
	if got := headerA.Get("X-AILoom-Instance-ID"); !strings.Contains(got, "inst-a") {
		t.Fatalf("expected X-AILoom-Instance-ID to contain inst-a, got %q", got)
	}

	codeB, bodyB, headerB := chat("mock-b")
	if codeB != http.StatusOK || !strings.Contains(bodyB, "B-LOOM") || strings.Contains(bodyB, "A-LOOM") {
		t.Fatalf("expected mock-b to hit instance inst-b, got %d: %s", codeB, bodyB)
	}
	if got := headerB.Get("X-AILoom-Instance-ID"); !strings.Contains(got, "inst-b") {
		t.Fatalf("expected X-AILoom-Instance-ID to contain inst-b, got %q", got)
	}

	// 2) 停掉 inst-a 对应后端，只影响 mock-a，mock-b 依然可用。
	mockA.Close()
	failCode, failBody, _ := chat("mock-a")
	if failCode == http.StatusOK && strings.Contains(failBody, "A-LOOM") {
		t.Fatalf("expected mock-a to fail after its instance stopped, got %d: %s", failCode, failBody)
	}
	codeB2, bodyB2, _ := chat("mock-b")
	if codeB2 != http.StatusOK || !strings.Contains(bodyB2, "B-LOOM") {
		t.Fatalf("expected mock-b to keep working after inst-a stopped, got %d: %s", codeB2, bodyB2)
	}
}
