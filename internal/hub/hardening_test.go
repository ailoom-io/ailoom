package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	srv.adminSessions["sess-expired"] = adminSession{Username: "admin", Role: "admin", ExpiresAt: time.Now().Add(-time.Minute)}
	srv.adminSessions["sess-active"] = adminSession{Username: "admin", Role: "admin", ExpiresAt: time.Now().Add(time.Hour)}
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

func TestDefaultAdminForcedPasswordChangeAndPersistence(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "hub-state.json")
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	handler := srv.authMiddleware(srv.mux)

	// 1. Default admin/admin123 logs in with must_change_password=true.
	loginReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		bytes.NewBufferString(`{"username":"admin","password":"admin123"}`))
	loginReq.RemoteAddr = "127.0.0.1:50000"
	loginRec := httptest.NewRecorder()
	handler.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("default admin login failed: %d %s", loginRec.Code, loginRec.Body.String())
	}
	var loginResp struct {
		Token              string `json:"token"`
		MustChangePassword bool   `json:"must_change_password"`
	}
	_ = json.Unmarshal(loginRec.Body.Bytes(), &loginResp)
	if loginResp.Token == "" || !loginResp.MustChangePassword {
		t.Fatalf("expected token and must_change_password=true, got %+v", loginResp)
	}

	// 2. Accessing normal management APIs before changing password must be blocked (403).
	statusReq := httptest.NewRequest(http.MethodGet, "/api/v1/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	statusRec := httptest.NewRecorder()
	handler.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 before password change, got %d: %s", statusRec.Code, statusRec.Body.String())
	}

	// 3. Change password via /api/v1/auth/password.
	pwReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/password",
		bytes.NewBufferString(`{"current_password":"admin123","new_password":"Str0ng!NewPass2026"}`))
	pwReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	pwRec := httptest.NewRecorder()
	handler.ServeHTTP(pwRec, pwReq)
	if pwRec.Code != http.StatusOK {
		t.Fatalf("password change failed: %d %s", pwRec.Code, pwRec.Body.String())
	}

	// 4. Normal API is now allowed (200) and state file never contains plaintext password.
	statusRec2 := httptest.NewRecorder()
	handler.ServeHTTP(statusRec2, statusReq)
	if statusRec2.Code != http.StatusOK {
		t.Fatalf("expected 200 after password change, got %d", statusRec2.Code)
	}
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state file: %v", err)
	}
	if strings.Contains(string(rawState), "Str0ng!NewPass2026") || strings.Contains(string(rawState), "admin123") {
		t.Fatalf("state file leaked plaintext password")
	}

	// 5. After Hub restart, new password works without forced change and old default is rejected.
	srv2, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New restart: %v", err)
	}
	if _, ok := srv2.store.VerifyUserPassword("admin", "admin123"); ok {
		t.Fatal("old default password should no longer work after change")
	}
	u, ok := srv2.store.VerifyUserPassword("admin", "Str0ng!NewPass2026")
	if !ok || u.MustChangePassword {
		t.Fatalf("expected persisted new password with must_change_password=false, got ok=%v user=%+v", ok, u)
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

func TestModelUploadDownloadAndFormatCompatibility(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "hub-state.json")
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	// 1. Upload a GGUF file -> computes SHA-256 and stores file.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "demo-q4.gguf")
	_, _ = fw.Write([]byte("gguf-binary-bytes"))
	_ = mw.WriteField("name", "demo-q4")
	_ = mw.WriteField("version", "v1.0")
	_ = mw.WriteField("format", "gguf")
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/models/upload", &body)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upRec := httptest.NewRecorder()
	srv.handleUploadModel(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var uploaded RegisteredModel
	_ = json.Unmarshal(upRec.Body.Bytes(), &uploaded)
	if uploaded.Format != "gguf" || uploaded.SourceType != "upload" || uploaded.SHA256 == "" || uploaded.SizeBytes != 17 {
		t.Fatalf("unexpected uploaded model: %+v", uploaded)
	}

	// 2. Download returns exact bytes.
	dlRec := httptest.NewRecorder()
	srv.handleDownloadModel(dlRec, httptest.NewRequest(http.MethodGet, "/api/v1/models/download?id="+uploaded.ID, nil))
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "gguf-binary-bytes" {
		t.Fatalf("download failed: %d %q", dlRec.Code, dlRec.Body.String())
	}

	// 3. Incompatible engine (gguf + vllm) must be rejected with 400.
	badDepRec := httptest.NewRecorder()
	srv.handleAdminDeployments(badDepRec, httptest.NewRequest(http.MethodPost, "/api/v1/deployments",
		bytes.NewBufferString(`{"name":"bad-svc","model_id":"demo-q4","engine":"vllm"}`)))
	if badDepRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for gguf+vllm, got %d: %s", badDepRec.Code, badDepRec.Body.String())
	}

	// 4. Source detection for HuggingFace / HF-Mirror / ModelScope.
	if detectSourceType("https://huggingface.co/Qwen/Qwen2.5") != "huggingface" ||
		detectSourceType("https://hf-mirror.com/Qwen/Qwen2.5") != "hf_mirror" ||
		detectSourceType("https://modelscope.cn/models/Qwen/Qwen2.5") != "modelscope" {
		t.Fatal("source type auto-detection failed")
	}
}

func TestUnifiedServiceModelRewriteAndFallback(t *testing.T) {
	// Mock fallback upstream server verifying that model was rewritten from "chat-default" -> "deepseek-chat".
	var gotModel string
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body.Model
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"cmpl-1","choices":[{"message":{"content":"hello from fallback"}}]}`))
	}))
	defer upSrv.Close()

	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
		Upstreams: []config.UpstreamConfig{
			{Name: "deepseek-cloud", BaseURL: upSrv.URL, Models: []string{"deepseek-chat"}},
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	// Create unified service: Priority 1 = offline node, Priority 2 = deepseek-cloud (rewrite model).
	createRec := httptest.NewRecorder()
	srv.handleAdminServices(createRec, httptest.NewRequest(http.MethodPost, "/api/v1/services", bytes.NewBufferString(`{
		"name": "chat-default",
		"description": "local first, cloud fallback",
		"targets": [
			{"type":"node","target_id":"offline-node","target_model":"qwen-local","priority":1,"weight":100},
			{"type":"upstream","target_id":"deepseek-cloud","target_model":"deepseek-chat","priority":2,"weight":100}
		]
	}`)))
	if createRec.Code != http.StatusCreated {
		t.Fatalf("create service failed: %d %s", createRec.Code, createRec.Body.String())
	}

	// Exposed in /v1/models as service:svc-xxxx.
	modelsRec := httptest.NewRecorder()
	srv.handleOpenAIModels(modelsRec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	if !strings.Contains(modelsRec.Body.String(), `"id":"chat-default"`) {
		t.Fatalf("expected chat-default in /v1/models: %s", modelsRec.Body.String())
	}

	// Call /v1/chat/completions with unified name "chat-default" -> falls back to deepseek-cloud with rewritten model.
	chatRec := httptest.NewRecorder()
	srv.handleChatCompletions(chatRec, httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`)))
	if chatRec.Code != http.StatusOK {
		t.Fatalf("unified service chat failed: %d %s", chatRec.Code, chatRec.Body.String())
	}
	if gotModel != "deepseek-chat" {
		t.Fatalf("expected rewritten model deepseek-chat, got %q", gotModel)
	}
	if chatRec.Header().Get("X-AILoom-Service") != "chat-default" {
		t.Fatalf("expected X-AILoom-Service header, got %q", chatRec.Header().Get("X-AILoom-Service"))
	}

	// Verify aggregate health reports "degraded" (P1 offline, P2 fallback available).
	listRec := httptest.NewRecorder()
	srv.handleAdminServices(listRec, httptest.NewRequest(http.MethodGet, "/api/v1/services", nil))
	var listed struct {
		Services []serviceWithHealth `json:"services"`
	}
	_ = json.Unmarshal(listRec.Body.Bytes(), &listed)
	if len(listed.Services) != 1 || listed.Services[0].Health != "degraded" || listed.Services[0].AvailableTargets != 1 {
		t.Fatalf("expected degraded with 1/2 available targets, got %+v", listed.Services)
	}
}

func TestSplitAdminAndInferencePorts(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv, err := New(&config.HubConfig{
		GRPCListenAddr:  "127.0.0.1:0",
		HTTPListenAddr:  "127.0.0.1:0",
		AdminListenAddr: "127.0.0.1:0",
		TLS:             security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(5 * time.Second)
	for srv.HTTPAddr() == "" || srv.AdminAddr() == "" || srv.AdminAddr() == srv.HTTPAddr() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for split ports")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Inference port exposes /v1/models and /healthz, but NOT /api/v1/status.
	if resp, err := http.Get("http://" + srv.HTTPAddr() + "/v1/models"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("inference port /v1/models failed: err=%v resp=%v", err, resp)
	} else {
		resp.Body.Close()
	}
	if resp, err := http.Get("http://" + srv.HTTPAddr() + "/api/v1/status"); err != nil || resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for /api/v1/status on inference-only port, got err=%v code=%v", err, resp.StatusCode)
	} else {
		resp.Body.Close()
	}

	// Admin port exposes /api/v1/status and Web Dashboard.
	if resp, err := http.Get("http://" + srv.AdminAddr() + "/api/v1/status"); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("admin port /api/v1/status failed: err=%v resp=%v", err, resp)
	} else {
		resp.Body.Close()
	}
}

func TestAPIKeyServiceScopeAndUsageStats(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"content":"hi"}}]}`))
	}))
	defer upSrv.Close()

	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
		Upstreams: []config.UpstreamConfig{
			{Name: "up-a", BaseURL: upSrv.URL, Models: []string{"m-a"}},
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	srv.store.SaveService(UnifiedService{
		Name: "svc-allowed", Enabled: true,
		Targets: []ServiceTarget{{Type: "upstream", TargetID: "up-a", TargetModel: "m-a", Priority: 1, Weight: 100}},
	})
	srv.store.SaveService(UnifiedService{
		Name: "svc-forbidden", Enabled: true,
		Targets: []ServiceTarget{{Type: "upstream", TargetID: "up-a", TargetModel: "m-a", Priority: 1, Weight: 100}},
	})

	rec, secret := srv.store.CreateAPIKey("scoped-app", 60, []string{"svc-allowed"})
	handler := srv.authMiddleware(srv.mux)

	// 1. /v1/models only lists svc-allowed for this scoped key.
	mReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+secret)
	mRec := httptest.NewRecorder()
	handler.ServeHTTP(mRec, mReq)
	if !strings.Contains(mRec.Body.String(), "svc-allowed") || strings.Contains(mRec.Body.String(), "svc-forbidden") {
		t.Fatalf("scoped /v1/models mismatch: %s", mRec.Body.String())
	}

	// 2. Allowed service succeeds (200) and increments request_count.
	okReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"svc-allowed","messages":[{"role":"user","content":"hi"}]}`))
	okReq.Header.Set("Authorization", "Bearer "+secret)
	okRec := httptest.NewRecorder()
	handler.ServeHTTP(okRec, okReq)
	if okRec.Code != http.StatusOK {
		t.Fatalf("expected 200 for allowed service, got %d: %s", okRec.Code, okRec.Body.String())
	}

	// 3. Forbidden service returns 403 and increments error_count.
	badReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"svc-forbidden","messages":[{"role":"user","content":"hi"}]}`))
	badReq.Header.Set("Authorization", "Bearer "+secret)
	badRec := httptest.NewRecorder()
	handler.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for forbidden service, got %d: %s", badRec.Code, badRec.Body.String())
	}

	// 4. Usage stats recorded accurately.
	keys := srv.store.ListAPIKeys()
	if len(keys) != 1 || keys[0].ID != rec.ID || keys[0].RequestCount != 2 || keys[0].ErrorCount != 1 || keys[0].LastUsedAt == "" {
		t.Fatalf("unexpected key usage stats: %+v", keys)
	}
}

func TestEmbeddingsTokenStatsPrometheusAndAlertWebhook(t *testing.T) {
	// 1. Mock OpenAI embeddings upstream returning usage tokens.
	var gotPath string
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[{"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":12,"completion_tokens":0,"total_tokens":12}}`))
	}))
	defer upSrv.Close()

	// 2. Mock webhook receiver.
	webhookReceived := make(chan string, 2)
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if txt, ok := body["text"].(string); ok {
			webhookReceived <- txt
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer whSrv.Close()

	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
		Upstreams: []config.UpstreamConfig{
			{Name: "embed-up", BaseURL: upSrv.URL, Models: []string{"bge-m3"}},
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	rec, secret := srv.store.CreateAPIKey("rag-app", 60, nil)
	handler := srv.authMiddleware(srv.mux)

	// Call /v1/embeddings -> routes to upstream and captures 12 tokens.
	embReq := httptest.NewRequest(http.MethodPost, "/v1/embeddings",
		bytes.NewBufferString(`{"model":"bge-m3","input":"hello world"}`))
	embReq.Header.Set("Authorization", "Bearer "+secret)
	embRec := httptest.NewRecorder()
	handler.ServeHTTP(embRec, embReq)
	if embRec.Code != http.StatusOK || gotPath != "/v1/embeddings" {
		t.Fatalf("embeddings failed: code=%d path=%q body=%s", embRec.Code, gotPath, embRec.Body.String())
	}
	keys := srv.store.ListAPIKeys()
	if len(keys) != 1 || keys[0].ID != rec.ID || keys[0].TotalTokens != 12 || keys[0].PromptTokens != 12 {
		t.Fatalf("expected 12 prompt/total tokens recorded, got %+v", keys)
	}

	// Prometheus /metrics exposes standard counters & gauges.
	promRec := httptest.NewRecorder()
	srv.handlePrometheusMetrics(promRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	promBody := promRec.Body.String()
	if promRec.Code != http.StatusOK ||
		!strings.Contains(promBody, "ailoom_nodes_online") ||
		!strings.Contains(promBody, `ailoom_apikey_tokens_total{key_id="`+rec.ID+`",name="rag-app"} 12`) {
		t.Fatalf("unexpected /metrics output:\n%s", promBody)
	}

	// Configure Alert Webhook and test firing delivery.
	whSave := httptest.NewRecorder()
	srv.handleAlertWebhook(whSave, httptest.NewRequest(http.MethodPost, "/api/v1/alerts/webhook",
		bytes.NewBufferString(`{"url":"`+whSrv.URL+`","test":false}`)))
	if whSave.Code != http.StatusOK {
		t.Fatalf("save webhook failed: %d %s", whSave.Code, whSave.Body.String())
	}
	srv.alerts.Raise(AlertNodeOffline, "node-wh-01", "critical", "node disconnected")
	select {
	case msg := <-webhookReceived:
		if !strings.Contains(msg, "node-wh-01") {
			t.Fatalf("unexpected webhook payload: %q", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for alert webhook delivery")
	}
}

type fakeInferStream struct {
	ailoomv1.TunnelService_InferenceStreamServer
}

func (f *fakeInferStream) Send(*ailoomv1.InferenceHubFrame) error { return nil }

func TestDynamicAPIKeyBlockedFromAdminAndMetricsAndSignedDownloadWorks(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "hub-state.json")
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
		Auth: config.AuthConfig{
			APIKeys:       []string{"root-admin-key"},
			AdminUsername: "admin",
			AdminPassword: "StrongPassword!2026",
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	_, bizSecret := srv.store.CreateAPIKey("biz-caller", 60, nil)
	handler := srv.authMiddleware(srv.adminMux)

	// 1. Dynamic sk-ailoom-* key is allowed on /v1/models (200), but FORBIDDEN (403) on /api/v1/*, /metrics, and admin login.
	v1Req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	v1Req.Header.Set("Authorization", "Bearer "+bizSecret)
	v1Rec := httptest.NewRecorder()
	handler.ServeHTTP(v1Rec, v1Req)
	if v1Rec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /v1/models for dynamic API key, got %d", v1Rec.Code)
	}

	for _, adminPath := range []string{"/api/v1/keys", "/api/v1/deployments", "/metrics"} {
		req := httptest.NewRequest(http.MethodGet, adminPath, nil)
		req.Header.Set("Authorization", "Bearer "+bizSecret)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("expected 403 Forbidden for dynamic API key on %s, got %d: %s", adminPath, rec.Code, rec.Body.String())
		}
	}

	loginBizReq := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login",
		bytes.NewBufferString(`{"api_key":"`+bizSecret+`"}`))
	loginBizRec := httptest.NewRecorder()
	handler.ServeHTTP(loginBizRec, loginBizReq)
	if loginBizRec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when trying to login to admin console with dynamic inference key, got %d", loginBizRec.Code)
	}

	// 2. Unauthenticated /metrics is rejected with 401, while static root API key is allowed (200).
	unauthMetrics := httptest.NewRecorder()
	handler.ServeHTTP(unauthMetrics, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if unauthMetrics.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unauthenticated /metrics, got %d", unauthMetrics.Code)
	}

	rootMetricsReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rootMetricsReq.Header.Set("Authorization", "Bearer root-admin-key")
	rootMetricsRec := httptest.NewRecorder()
	handler.ServeHTTP(rootMetricsRec, rootMetricsReq)
	if rootMetricsRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /metrics with static root key, got %d", rootMetricsRec.Code)
	}

	// 3. Upload a model and verify HMAC-signed temporary URL allows unauthenticated Agent download while unsigned/expired fail.
	var upBuf bytes.Buffer
	mw := multipart.NewWriter(&upBuf)
	fw, _ := mw.CreateFormFile("file", "signed.gguf")
	_, _ = fw.Write([]byte("signed-model-weights"))
	_ = mw.Close()

	upReq := httptest.NewRequest(http.MethodPost, "/api/v1/models/upload", &upBuf)
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.Header.Set("Authorization", "Bearer root-admin-key")
	upRec := httptest.NewRecorder()
	handler.ServeHTTP(upRec, upReq)
	if upRec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", upRec.Code, upRec.Body.String())
	}
	var uploaded RegisteredModel
	_ = json.Unmarshal(upRec.Body.Bytes(), &uploaded)

	// Unsigned GET without Authorization must return 401.
	unsignedRec := httptest.NewRecorder()
	handler.ServeHTTP(unsignedRec, httptest.NewRequest(http.MethodGet, uploaded.SourceURL, nil))
	if unsignedRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for unsigned model download without token, got %d", unsignedRec.Code)
	}

	// Valid HMAC signed URL succeeds with 200 and exact payload.
	signedURL := srv.signModelDownloadURL("http://127.0.0.1:9800"+uploaded.SourceURL, time.Hour)
	signedRec := httptest.NewRecorder()
	handler.ServeHTTP(signedRec, httptest.NewRequest(http.MethodGet, signedURL, nil))
	if signedRec.Code != http.StatusOK || signedRec.Body.String() != "signed-model-weights" {
		t.Fatalf("expected 200 for HMAC-signed model download, got %d %q", signedRec.Code, signedRec.Body.String())
	}

	// Tampered signature must return 401.
	tamperedRec := httptest.NewRecorder()
	handler.ServeHTTP(tamperedRec, httptest.NewRequest(http.MethodGet, signedURL+"00", nil))
	if tamperedRec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for tampered signature, got %d", tamperedRec.Code)
	}

	// 4. SSRF cloud metadata guard blocks 169.254.169.254 and 100.100.100.200 while allowing local self-hosted endpoints.
	for _, blocked := range []string{"http://169.254.169.254/latest/meta-data", "http://100.100.100.200/latest/meta-data", "http://metadata.google.internal/computeMetadata/v1/"} {
		if err := validateOutboundURL(blocked); err == nil {
			t.Fatalf("expected SSRF metadata guard to block %s", blocked)
		}
	}
	if err := validateOutboundURL("http://127.0.0.1:8000"); err != nil {
		t.Fatalf("expected local loopback to remain allowed for self-hosted inference, got %v", err)
	}
}

func TestUnifiedUpstreamsMigrationAndEmbeddedESModules(t *testing.T) {
	// 1. Write a legacy hub-state.json containing separate "upstreams" and "endpoints" arrays.
	statePath := filepath.Join(t.TempDir(), "hub-state.json")
	legacyJSON := `{
		"upstreams": [{"name":"deepseek","base_url":"https://api.deepseek.com","api_key":"sk-legacy-123456","models":["deepseek-chat"]}],
		"endpoints": [{"id":"ep-1","name":"local-vllm","protocol":"openai_http","base_url":"http://127.0.0.1:8000","models":["qwen"],"status":"online"}]
	}`
	if err := os.WriteFile(statePath, []byte(legacyJSON), 0600); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}

	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	all := srv.store.ListAllUpstreams()
	if len(all) != 2 {
		t.Fatalf("expected 2 unified upstreams after migration, got %d: %+v", len(all), all)
	}

	// GET /api/v1/upstreams returns unified items with masked API keys.
	getRec := httptest.NewRecorder()
	srv.handleAdminUpstreams(getRec, httptest.NewRequest(http.MethodGet, "/api/v1/upstreams", nil))
	if getRec.Code != http.StatusOK || strings.Contains(getRec.Body.String(), "sk-legacy-123456") {
		t.Fatalf("unexpected GET /api/v1/upstreams: %d %s", getRec.Code, getRec.Body.String())
	}
	if !strings.Contains(getRec.Body.String(), `"kind":"cloud_api"`) || !strings.Contains(getRec.Body.String(), `"kind":"self_hosted"`) {
		t.Fatalf("expected both cloud_api and self_hosted in unified items: %s", getRec.Body.String())
	}

	// 2. Embedded Web UI serves /app.js and native ES submodules under /js/*.js.
	for _, assetPath := range []string{"/", "/app.js", "/js/dom.js", "/js/services_upstreams_keys.js"} {
		rec := httptest.NewRecorder()
		srv.adminMux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, assetPath, nil))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("expected 200 non-empty embedded asset %s, got %d", assetPath, rec.Code)
		}
	}
}

func TestUnifiedServiceHealthRequiresReadyModelInstanceOnNode(t *testing.T) {
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}

	// Register online node whose lmstudio-local instance is unhealthy (LM Studio not started).
	sess := srv.registry.RegisterControl(protocol.NodeInfo{
		NodeID:       "edge-gpu-01",
		Role:         "cloud",
		Capabilities: []string{"infer", "deploy"},
		Models: []protocol.ModelDescriptor{
			{InstanceID: "edge-gpu-01/lmstudio-local", Engine: "lmstudio", Status: "unhealthy"},
		},
	}, nil)
	sess.SetInferenceStream(&fakeInferStream{})

	svc := srv.store.SaveService(UnifiedService{
		Name:    "gemma4",
		Enabled: true,
		Targets: []ServiceTarget{
			{Type: "node", TargetID: "edge-gpu-01", TargetModel: "google/gemma-4-12b", Priority: 1, Weight: 100},
		},
	})

	// 1. Node online but LM Studio down -> service must be unavailable (0/1).
	h1 := srv.evaluateServiceHealth(svc)
	if h1.Health != "unavailable" || h1.AvailableTargets != 0 {
		t.Fatalf("expected unavailable (0/1) when LM Studio is down, got %+v", h1)
	}

	// 2. LM Studio starts and loads google/gemma-4-12b -> service becomes healthy (1/1).
	sess.UpdateHeartbeat(nil, []protocol.ModelDescriptor{
		{
			InstanceID: "edge-gpu-01/lmstudio-local",
			Engine:     "lmstudio",
			ModelID:    "google/gemma-4-12b",
			Models:     []string{"google/gemma-4-12b"},
			Status:     "ready",
		},
	})
	h2 := srv.evaluateServiceHealth(svc)
	if h2.Health != "healthy" || h2.AvailableTargets != 1 {
		t.Fatalf("expected healthy (1/1) once LM Studio loads model, got %+v", h2)
	}
}

func TestHubNodeActionValidationRejectsBadParamsAndTimeout(t *testing.T) {
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	srv.registry.RegisterControl(protocol.NodeInfo{
		NodeID:       "edge-act-01",
		Capabilities: []string{"actions"},
		Actions: []protocol.ActionDescriptor{
			{Name: "lms_load", Description: "Load model", ParamNames: []string{"model"}},
		},
	}, nil)

	cases := []struct {
		name string
		body string
		want string
	}{
		{"internal logs spoof", `{"action":"__ailoom_logs"}`, "internal log action"},
		{"unlisted action", `{"action":"rm_rf"}`, "not whitelisted"},
		{"negative timeout", `{"action":"lms_load","timeout_ms":-1}`, "timeout_ms"},
		{"excessive timeout", `{"action":"lms_load","timeout_ms":9999999}`, "timeout_ms"},
		{"unknown param", `{"action":"lms_load","params":{"model":"gemma","extra":"bad"}}`, "unknown parameter"},
		{"control char param", `{"action":"lms_load","params":{"model":"gemma\nwhoami"}}`, "invalid characters"},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/v1/nodes/edge-act-01/actions", bytes.NewBufferString(tc.body))
		srv.handleNodeSubroutes(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("%s: expected 400 containing %q, got %d %s", tc.name, tc.want, rec.Code, rec.Body.String())
		}
	}
}

func TestRequestLogsCaptureFilterAndPersist(t *testing.T) {
	upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","choices":[{"message":{"content":"ok"}}],"usage":{"prompt_tokens":5,"completion_tokens":7,"total_tokens":12}}`))
	}))
	defer upSrv.Close()

	statePath := filepath.Join(t.TempDir(), "hub-state.json")
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
		Auth: config.AuthConfig{
			APIKeys: []string{"root-token"},
		},
		Upstreams: []config.UpstreamConfig{
			{Name: "up-log", BaseURL: upSrv.URL, Models: []string{"demo-model"}},
		},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	_, keySecret := srv.store.CreateAPIKey("portal-app", 60, []string{"demo-model"})
	handler := srv.authMiddleware(srv.adminMux)

	// 1. Successful inference request (200)
	okReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"demo-model","messages":[{"role":"user","content":"hi"}]}`))
	okReq.Header.Set("Authorization", "Bearer "+keySecret)
	handler.ServeHTTP(httptest.NewRecorder(), okReq)

	// 2. Forbidden model request (403)
	forbReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		bytes.NewBufferString(`{"model":"other-model","messages":[{"role":"user","content":"hi"}]}`))
	forbReq.Header.Set("Authorization", "Bearer "+keySecret)
	handler.ServeHTTP(httptest.NewRecorder(), forbReq)

	// 3. Query /api/v1/request-logs with filters (requires admin/root auth)
	qReq := httptest.NewRequest(http.MethodGet, "/api/v1/request-logs?caller=portal-app&status=ok", nil)
	qReq.Header.Set("Authorization", "Bearer root-token")
	qRec := httptest.NewRecorder()
	handler.ServeHTTP(qRec, qReq)
	if qRec.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/request-logs failed: %d %s", qRec.Code, qRec.Body.String())
	}
	var resp struct {
		Logs  []RequestLogEntry `json:"logs"`
		Total int               `json:"total"`
	}
	_ = json.Unmarshal(qRec.Body.Bytes(), &resp)
	if resp.Total != 1 || len(resp.Logs) != 1 || resp.Logs[0].Model != "demo-model" || resp.Logs[0].TotalTokens != 12 {
		t.Fatalf("unexpected filtered ok logs: %+v", resp)
	}

	// 4. Filter errors (>=400)
	errReq := httptest.NewRequest(http.MethodGet, "/api/v1/request-logs?status=error", nil)
	errReq.Header.Set("Authorization", "Bearer root-token")
	errRec := httptest.NewRecorder()
	handler.ServeHTTP(errRec, errReq)
	var errResp struct {
		Logs  []RequestLogEntry `json:"logs"`
		Total int               `json:"total"`
	}
	_ = json.Unmarshal(errRec.Body.Bytes(), &errResp)
	if errResp.Total != 1 || errResp.Logs[0].Status != http.StatusForbidden {
		t.Fatalf("expected 1 403 error log, got %+v", errResp)
	}

	// 5. Restart Hub and verify access.jsonl reloaded both entries.
	srv2, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		StateFile:      statePath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New restart: %v", err)
	}
	reloaded, total := srv2.reqLogs.Query(RequestLogFilter{Limit: 10})
	if total != 2 || len(reloaded) != 2 {
		t.Fatalf("expected 2 persisted request logs after restart, got total=%d len=%d", total, len(reloaded))
	}
}

func TestSQLiteStoreAutoMigrationAndPersistence(t *testing.T) {
	dir := t.TempDir()
	legacyStatePath := filepath.Join(dir, "hub-state.json")
	legacyAccessPath := filepath.Join(dir, "access.jsonl")
	dbPath := filepath.Join(dir, "ailoom.db")

	// 1. Seed legacy JSON state + JSONL access log.
	legacy, err := NewStateStore(legacyStatePath, []config.UpstreamConfig{
		{Name: "deepseek", BaseURL: "https://api.deepseek.com", APIKey: "sk-ds-123456", Models: []string{"deepseek-chat"}},
	})
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	_, _ = legacy.EnsureInitialAdmin("admin", "MigratedPass!2026", false)
	legacy.AddModel(RegisteredModel{Name: "gemma4", Version: "v1", Format: "gguf"})
	legacy.SaveService(UnifiedService{
		Name: "chat-default", Enabled: true,
		Targets: []ServiceTarget{{Type: "upstream", TargetID: "deepseek", TargetModel: "deepseek-chat", Priority: 1, Weight: 100}},
	})
	_, keySecret := legacy.CreateAPIKey("legacy-app", 60, []string{"chat-default"})

	legacyLog := NewRequestLogStore(legacyAccessPath, 100)
	legacyLog.Record(RequestLogEntry{
		Method: "POST", Path: "/v1/chat/completions", Status: 200, LatencyMS: 120,
		CallerType: "api_key", CallerName: "legacy-app", Model: "chat-default", TotalTokens: 42,
	})

	// 2. Boot Hub with DBFile + legacy StateFile -> auto-migrates everything into SQLite.
	srv1, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         dbPath,
		StateFile:      legacyStatePath,
		LogFile:        filepath.Join(dir, "hub.log"),
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New sqlite: %v", err)
	}
	if _, ok := srv1.store.VerifyUserPassword("admin", "MigratedPass!2026"); !ok {
		t.Fatal("expected migrated admin password hash to verify in SQLite")
	}
	if _, ok := srv1.store.FindAPIKeyByHash(HashAPIKey(keySecret)); !ok {
		t.Fatal("expected migrated API key to authenticate in SQLite")
	}
	if _, ok := srv1.store.FindServiceByName("chat-default"); !ok {
		t.Fatal("expected migrated unified service in SQLite")
	}
	if len(srv1.store.ListModels()) != 1 || len(srv1.store.ListAllUpstreams()) != 1 {
		t.Fatalf("expected migrated model and upstream, got models=%d upstreams=%d", len(srv1.store.ListModels()), len(srv1.store.ListAllUpstreams()))
	}
	logs, total := srv1.reqLogs.Query(RequestLogFilter{Model: "chat-default", Status: "ok"})
	if total != 1 || len(logs) != 1 || logs[0].TotalTokens != 42 {
		t.Fatalf("expected migrated request log in SQLite, got total=%d logs=%+v", total, logs)
	}
	// Record one more error log directly into SQLite and close.
	srv1.reqLogs.Record(RequestLogEntry{
		Method: "POST", Path: "/v1/chat/completions", Status: 403, LatencyMS: 3,
		CallerType: "api_key", CallerName: "legacy-app", Model: "forbidden-model", Error: "not authorized",
	})
	_ = srv1.store.Close()
	_ = srv1.logger.Close()

	// 3. Re-open SQLite DB without legacy files -> all data + SQL-filtered logs persist.
	srv2, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         dbPath,
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New sqlite reopen: %v", err)
	}
	defer srv2.store.Close()
	errLogs, errTotal := srv2.reqLogs.Query(RequestLogFilter{Status: "4xx", Caller: "legacy-app"})
	if errTotal != 1 || len(errLogs) != 1 || errLogs[0].Status != 403 {
		t.Fatalf("expected persisted 403 SQLite log, got total=%d logs=%+v", errTotal, errLogs)
	}
}

func TestTTFTLatencySLAAndAntiRefireSpam(t *testing.T) {
	// 1. Default SLA is 5000ms; 0 disables alerting.
	cfg := &config.HubConfig{}
	if got := cfg.EffectiveLatencySLAMs(); got != 5000 {
		t.Fatalf("expected default TTFT SLA 5000ms, got %d", got)
	}
	zero := 0
	cfg.LatencySLAMs = &zero
	if got := cfg.EffectiveLatencySLAMs(); got != 0 {
		t.Fatalf("expected disabled SLA 0, got %d", got)
	}

	// 2. Breaching SLA fires ONCE (no refire spam on repeated ticks) and resolves cleanly when latency recovers.
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer srv.store.Close()

	for i := 0; i < 25; i++ {
		srv.metrics.RecordLatency("gemma4", "node:edge-gpu-01", 6200, true)
	}
	srv.metrics.evaluateLatencySLA()
	srv.metrics.evaluateLatencySLA()
	srv.metrics.evaluateLatencySLA()

	alerts := srv.alerts.List()
	if len(alerts) != 1 || alerts[0].Category != AlertLatencySLA || alerts[0].Status != "firing" || alerts[0].Count != 1 {
		t.Fatalf("expected single firing TTFT alert with count=1 (no spam), got %+v", alerts)
	}

	// Push fast TTFT samples so P95 drops below 5000ms -> resolves alert.
	for i := 0; i < 500; i++ {
		srv.metrics.RecordLatency("gemma4", "node:edge-gpu-01", 400, true)
	}
	srv.metrics.evaluateLatencySLA()
	alerts = srv.alerts.List()
	if len(alerts) != 1 || alerts[0].Status != "resolved" {
		t.Fatalf("expected TTFT SLA alert resolved after recovery, got %+v", alerts)
	}
}
