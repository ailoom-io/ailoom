package hub

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/protocol"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestFindCandidatesIncludesMultipleInstancesOnSameNode(t *testing.T) {
	reg := NewRegistry()
	info := protocol.NodeInfo{
		NodeID:       "node-multi",
		Role:         "cloud",
		Capabilities: []string{"infer", "deploy"},
		Models: []protocol.ModelDescriptor{
			{ModelID: "qwen", InstanceID: "node-multi/deployed-qwen-0", Models: []string{"qwen"}, Status: "ready"},
			{ModelID: "qwen", InstanceID: "node-multi/deployed-qwen-1", Models: []string{"qwen"}, Status: "ready"},
		},
	}
	sess := reg.RegisterControl(info, nil)
	sess.SetInferenceStream(&fakeInferStream{})

	cands := reg.FindCandidates("qwen", RouteOptions{})
	if len(cands) != 2 {
		t.Fatalf("expected 2 candidates on same node, got %d: %+v", len(cands), cands)
	}
	if cands[0].InstanceID == cands[1].InstanceID {
		t.Fatalf("expected distinct instance IDs, got %+v", cands)
	}
}

func TestNodeSessionConcurrentDeliverAndCancelDoesNotPanic(t *testing.T) {
	sess := newNodeSession(protocol.NodeInfo{NodeID: "node-race"}, nil)
	sess.SetInferenceStream(&fakeInferStream{})

	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		reqID, _, err := sess.StartInference(&ailoomv1.InferenceStart{ModelId: "qwen"})
		if err != nil {
			t.Fatalf("StartInference: %v", err)
		}
		wg.Add(2)
		go func(id string) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				sess.DeliverInferenceFrame(&ailoomv1.InferenceAgentFrame{
					RequestId: id,
					Payload:   &ailoomv1.InferenceAgentFrame_OutputChunk{OutputChunk: []byte("tok")},
				})
			}
			sess.DeliverInferenceFrame(&ailoomv1.InferenceAgentFrame{
				RequestId: id,
				Payload:   &ailoomv1.InferenceAgentFrame_End{End: &ailoomv1.InferenceEnd{}},
			})
		}(reqID)
		go func(id string) {
			defer wg.Done()
			sess.CancelInference(id, "client disconnect")
		}(reqID)
	}
	wg.Wait()

	if got := sess.ActiveInferences(); got != 0 {
		t.Fatalf("expected activeInferences=0 after all finished, got %d", got)
	}
}

func TestEndpointsMaskAPIKeyAndPreserveOnUpdate(t *testing.T) {
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	ep := srv.store.SaveEndpoint(ExternalEndpoint{
		Name:     "lab-vllm",
		Protocol: "openai_http",
		BaseURL:  "http://127.0.0.1:9999",
		APIKey:   "sk-super-secret-123456",
		Status:   "online",
		Models:   []string{"qwen"},
	})

	rec := httptest.NewRecorder()
	srv.handleAdminEndpoints(rec, httptest.NewRequest(http.MethodGet, "/api/v1/endpoints", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/endpoints returned %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "sk-super-secret-123456") {
		t.Fatalf("GET /api/v1/endpoints leaked plaintext api_key: %s", rec.Body.String())
	}

	// Updating with masked key should preserve original secret in store.
	srv.store.SaveEndpoint(ExternalEndpoint{
		ID:       ep.ID,
		Name:     "lab-vllm",
		Protocol: "openai_http",
		BaseURL:  "http://127.0.0.1:9999",
		APIKey:   maskSecret("sk-super-secret-123456"),
		Status:   "online",
	})
	stored, ok := srv.store.GetEndpoint(ep.ID)
	if !ok || stored.APIKey != "sk-super-secret-123456" {
		t.Fatalf("expected original api_key preserved, got %q", stored.APIKey)
	}
}

func TestLoginRateLimitAndSessionPrune(t *testing.T) {
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
		Auth: config.AuthConfig{
			AdminUsername: "admin",
			AdminPassword: "correct-password",
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	// Exceed per-IP login burst (10 attempts).
	got429 := false
	for i := 0; i < 15; i++ {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
			bytes.NewBufferString(`{"username":"admin","password":"wrong"}`))
		req.RemoteAddr = "192.0.2.10:12345"
		rec := httptest.NewRecorder()
		srv.handleAuthLogin(rec, req)
		if rec.Code == http.StatusTooManyRequests {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("expected 429 Too Many Requests after repeated failed logins")
	}

	// Verify expired sessions are pruned.
	srv.sessMu.Lock()
	srv.adminSessions["sess-expired"] = time.Now().Add(-time.Minute)
	srv.adminSessions["sess-active"] = time.Now().Add(time.Hour)
	srv.sessMu.Unlock()

	srv.pruneExpiredSessions(time.Now())

	srv.sessMu.RLock()
	_, expiredStill := srv.adminSessions["sess-expired"]
	_, activeStill := srv.adminSessions["sess-active"]
	srv.sessMu.RUnlock()
	if expiredStill || !activeStill {
		t.Fatalf("unexpected session prune result: expiredStill=%v activeStill=%v", expiredStill, activeStill)
	}
}

func TestOpenAIModelsSkipsOfflineEndpoints(t *testing.T) {
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	srv.store.SaveEndpoint(ExternalEndpoint{
		Name: "ep-up", Protocol: "openai_http", BaseURL: "http://127.0.0.1:10001", Status: "online", Models: []string{"m-up"},
	})
	srv.store.SaveEndpoint(ExternalEndpoint{
		Name: "ep-down", Protocol: "openai_http", BaseURL: "http://127.0.0.1:10002", Status: "offline", Models: []string{"m-down"},
	})

	rec := httptest.NewRecorder()
	srv.handleOpenAIModels(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode /v1/models: %v", err)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "m-up") || strings.Contains(body, "m-down") {
		t.Fatalf("expected only online endpoint models, got: %s", body)
	}
}

type fakeInferStream struct {
	ailoomv1.TunnelService_InferenceStreamServer
}

func (f *fakeInferStream) Send(*ailoomv1.InferenceHubFrame) error { return nil }
