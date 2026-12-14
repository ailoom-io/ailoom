package e2e

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/extension"
	"github.com/ailoom-io/ailoom/pkg/security"
	"github.com/ailoom-io/ailoom/pkg/telemetry"
)

type mockNPUCollector struct{}

func (m *mockNPUCollector) Collect(_ context.Context) ([]telemetry.Metrics, error) {
	return []telemetry.Metrics{
		{
			Index:              0,
			Name:               "Custom-NPU-910",
			VRAMUsedMB:         8192,
			VRAMTotalMB:        32768,
			UtilizationPercent: 42.5,
			TemperatureC:       51.0,
		},
	}, nil
}

type demoExtension struct{}

func (d *demoExtension) Name() string { return "demo-ext" }

func (d *demoExtension) Register(r extension.HubRegistrar) error {
	r.RegisterHTTPRoute("/api/v1/demo/ping", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ext":"pong"}`)
	}))
	return r.RegisterWebModule(extension.WebModule{
		ID:          "demo",
		Title:       "Demo Plugin",
		Description: "Custom third-party page",
		Assets: fstest.MapFS{
			"index.html": &fstest.MapFile{
				Data: []byte("<h1>Custom Third-Party Extension UI</h1>"),
			},
		},
	})
}

func TestPluggableTelemetryUpstreamAPIAndExtensions(t *testing.T) {
	// 1. Register a custom non-NVIDIA accelerator telemetry driver.
	telemetry.Register("mock_npu_test", func(_ telemetry.Config) (telemetry.Collector, error) {
		return &mockNPUCollector{}, nil
	})

	// 2. Start a mock third-party cloud API (e.g. DeepSeek/OpenAI).
	mockCloudAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer sk-test-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from-third-party-api\"}}]}\n\n")
	}))
	defer mockCloudAPI.Close()

	// 3. Start Hub with upstream API + third-party extension registered.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 5,
		TLS:                  security.Config{Mode: security.ModeInsecure},
		Upstreams: []config.UpstreamConfig{
			{
				Name:    "cloud-demo",
				BaseURL: mockCloudAPI.URL,
				APIKey:  "sk-test-key",
				Models:  []string{"deepseek-chat"},
			},
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	if err := hubSrv.UseExtension(&demoExtension{}); err != nil {
		t.Fatalf("UseExtension: %v", err)
	}

	go func() { _ = hubSrv.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 4. Start Agent using the custom non-NVIDIA telemetry driver.
	ag, err := agent.New(&config.AgentConfig{
		NodeID:    "edge-npu-01",
		HubAddr:   hubSrv.GRPCAddr(),
		TLS:       security.Config{Mode: security.ModeInsecure},
		Telemetry: telemetry.Config{Driver: "mock_npu_test"},
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	go func() { _ = ag.Run(ctx) }()

	baseHTTP := "http://" + hubSrv.HTTPAddr()

	// Verify custom NPU telemetry appears in /api/v1/nodes.
	foundNPU := false
	for i := 0; i < 50; i++ {
		resp, err := http.Get(baseHTTP + "/api/v1/nodes")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if strings.Contains(string(b), "Custom-NPU-910") {
				foundNPU = true
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !foundNPU {
		t.Fatal("expected Custom-NPU-910 telemetry to be reported to hub")
	}

	// Verify unified /v1/chat/completions routes deepseek-chat to third-party upstream API.
	upResp, err := http.Post(baseHTTP+"/v1/chat/completions", "application/json",
		bytes.NewBufferString(`{"model":"deepseek-chat","stream":true}`))
	if err != nil {
		t.Fatalf("POST upstream chat: %v", err)
	}
	upBody, _ := io.ReadAll(upResp.Body)
	upResp.Body.Close()
	if upResp.StatusCode != http.StatusOK || !strings.Contains(string(upBody), "from-third-party-api") {
		t.Fatalf("unexpected upstream response status=%d body=%s", upResp.StatusCode, string(upBody))
	}

	// Verify third-party backend route and Web UI extension mount.
	extAPI, err := http.Get(baseHTTP + "/api/v1/demo/ping")
	if err != nil {
		t.Fatalf("GET /api/v1/demo/ping: %v", err)
	}
	extAPIBody, _ := io.ReadAll(extAPI.Body)
	extAPI.Body.Close()
	if !strings.Contains(string(extAPIBody), `"ext":"pong"`) {
		t.Fatalf("unexpected extension API body: %s", string(extAPIBody))
	}

	extList, err := http.Get(baseHTTP + "/api/v1/extensions")
	if err != nil {
		t.Fatalf("GET /api/v1/extensions: %v", err)
	}
	extListBody, _ := io.ReadAll(extList.Body)
	extList.Body.Close()
	if !strings.Contains(string(extListBody), "Demo Plugin") {
		t.Fatalf("expected Demo Plugin in /api/v1/extensions, got: %s", string(extListBody))
	}

	extUI, err := http.Get(baseHTTP + "/ext/demo/")
	if err != nil {
		t.Fatalf("GET /ext/demo/: %v", err)
	}
	extUIBody, _ := io.ReadAll(extUI.Body)
	extUI.Body.Close()
	if !strings.Contains(string(extUIBody), "Custom Third-Party Extension UI") {
		t.Fatalf("unexpected extension UI body: %s", string(extUIBody))
	}
}
