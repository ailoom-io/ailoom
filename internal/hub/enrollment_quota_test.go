package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestAPIKeyTokenQuotaAndUsageAnalytics(t *testing.T) {
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/chat/completions" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"chatcmpl-quota",
				"object":"chat.completion",
				"model":"quota-model",
				"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":40,"completion_tokens":60,"total_tokens":100}
			}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockUpstream.Close()

	dbPath := filepath.Join(t.TempDir(), "ailoom.db")
	rootKey := "sk-root-quota-test"
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         dbPath,
		TLS:            security.Config{Mode: security.ModeInsecure},
		Auth:           config.AuthConfig{APIKeys: []string{rootKey}},
		Upstreams: []config.UpstreamConfig{
			{Name: "mock-up", BaseURL: mockUpstream.URL, Models: []string{"quota-model"}},
		},
	})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()
	defer func() {
		cancel()
		_ = srv.store.Close()
		_ = srv.logger.Close()
	}()

	var httpAddr string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if httpAddr = srv.HTTPAddr(); httpAddr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if httpAddr == "" {
		t.Fatalf("hub http failed to bind")
	}
	baseURL := "http://" + httpAddr

	// 1. Issue API key with daily_token_limit = 150
	issueBody := `{"name":"quota-app","qps_limit":60,"daily_token_limit":150,"monthly_token_limit":1000}`
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/api/v1/keys", strings.NewReader(issueBody))
	req.Header.Set("Authorization", "Bearer "+rootKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("issue key failed: err=%v status=%v", err, resp)
	}
	var issued struct {
		ID              string `json:"id"`
		Secret          string `json:"secret"`
		DailyTokenLimit int64  `json:"daily_token_limit"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&issued)
	_ = resp.Body.Close()
	if issued.Secret == "" || issued.DailyTokenLimit != 150 {
		t.Fatalf("unexpected issued key: %+v", issued)
	}

	callInfer := func() int {
		body := bytes.NewBufferString(`{"model":"quota-model","messages":[{"role":"user","content":"hi"}]}`)
		r, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions", body)
		r.Header.Set("Authorization", "Bearer "+issued.Secret)
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("infer failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}

	// 1st call -> 100 tokens used (< 150)
	if code := callInfer(); code != http.StatusOK {
		t.Fatalf("expected 200 on 1st call, got %d", code)
	}
	// 2nd call -> 200 tokens used (>= 150)
	if code := callInfer(); code != http.StatusOK {
		t.Fatalf("expected 200 on 2nd call, got %d", code)
	}
	// 3rd call -> blocked by daily token quota (429)
	if code := callInfer(); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 3rd call after exceeding daily quota, got %d", code)
	}

	// 2. Raise daily quota via PATCH /api/v1/keys -> 4th call succeeds
	patchBody := `{"id":"` + issued.ID + `","daily_token_limit":500,"monthly_token_limit":1000}`
	preq, _ := http.NewRequest(http.MethodPatch, baseURL+"/api/v1/keys", strings.NewReader(patchBody))
	preq.Header.Set("Authorization", "Bearer "+rootKey)
	preq.Header.Set("Content-Type", "application/json")
	presp, err := http.DefaultClient.Do(preq)
	if err != nil || presp.StatusCode != http.StatusOK {
		t.Fatalf("patch quota failed: err=%v status=%v", err, presp)
	}
	_ = presp.Body.Close()

	if code := callInfer(); code != http.StatusOK {
		t.Fatalf("expected 200 after raising daily quota, got %d", code)
	}
	time.Sleep(30 * time.Millisecond)

	// 3. Verify GET /api/v1/usage?days=7
	ureq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/usage?days=7", nil)
	ureq.Header.Set("Authorization", "Bearer "+rootKey)
	uresp, err := http.DefaultClient.Do(ureq)
	if err != nil || uresp.StatusCode != http.StatusOK {
		t.Fatalf("usage analytics failed: err=%v status=%v", err, uresp)
	}
	var report UsageReport
	_ = json.NewDecoder(uresp.Body).Decode(&report)
	_ = uresp.Body.Close()

	if report.Days != 7 || report.TotalTokens != 300 || len(report.Daily) != 7 {
		t.Fatalf("unexpected usage report: days=%d total_tokens=%d daily=%d", report.Days, report.TotalTokens, len(report.Daily))
	}
	if len(report.ByKey) != 1 || report.ByKey[0].DailyTokens != 300 {
		t.Fatalf("unexpected by_key stats: %+v", report.ByKey)
	}
	if len(report.ByService) < 1 || report.ByService[0].Service != "quota-model" || report.ByService[0].TotalTokens != 300 {
		t.Fatalf("unexpected by_service stats: %+v", report.ByService)
	}
	if report.TotalErrors != 1 {
		t.Fatalf("expected 1 quota-rejected error in report, got %d", report.TotalErrors)
	}

	// 4. Verify per-key filtered usage endpoint GET /api/v1/usage?days=7&key_id=...
	kreq, _ := http.NewRequest(http.MethodGet, baseURL+"/api/v1/usage?days=7&key_id="+issued.ID, nil)
	kreq.Header.Set("Authorization", "Bearer "+rootKey)
	kresp, err := http.DefaultClient.Do(kreq)
	if err != nil || kresp.StatusCode != http.StatusOK {
		t.Fatalf("per-key usage failed: err=%v status=%v", err, kresp)
	}
	var keyReport UsageReport
	_ = json.NewDecoder(kresp.Body).Decode(&keyReport)
	_ = kresp.Body.Close()
	if keyReport.TotalTokens != 300 || len(keyReport.ByKey) != 1 || keyReport.ByKey[0].KeyID != issued.ID {
		t.Fatalf("unexpected per-key usage report: %+v", keyReport)
	}

	// 5. Verify usage_daily survives request_logs pruning (immune to 100k cap)
	if sq, ok := srv.store.(*SQLiteStore); ok {
		if _, err := sq.db.Exec(`DELETE FROM request_logs`); err != nil {
			t.Fatalf("delete request_logs: %v", err)
		}
		afterPrune := sq.UsageSummary(7, issued.ID)
		if afterPrune.TotalTokens != 300 {
			t.Fatalf("expected usage_daily to retain 300 tokens after request_logs prune, got %d", afterPrune.TotalTokens)
		}
	}
}

func TestStreamIncludeUsageAutoInjectedAndAccounted(t *testing.T) {
	var sawIncludeUsage bool
	mockUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var reqObj map[string]any
		_ = json.NewDecoder(r.Body).Decode(&reqObj)
		if opts, ok := reqObj["stream_options"].(map[string]any); ok {
			if inc, ok := opts["include_usage"].(bool); ok && inc {
				sawIncludeUsage = true
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"1\",\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8,\"total_tokens\":20}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer mockUpstream.Close()

	dbPath := filepath.Join(t.TempDir(), "stream.db")
	rootKey := "sk-root-stream-test"
	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		DBFile:         dbPath,
		TLS:            security.Config{Mode: security.ModeInsecure},
		Auth:           config.AuthConfig{APIKeys: []string{rootKey}},
		Upstreams: []config.UpstreamConfig{
			{Name: "stream-up", BaseURL: mockUpstream.URL, Models: []string{"stream-model"}},
		},
	})
	if err != nil {
		t.Fatalf("new hub: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = srv.Run(ctx) }()
	defer func() {
		cancel()
		_ = srv.store.Close()
		_ = srv.logger.Close()
	}()

	var httpAddr string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if httpAddr = srv.HTTPAddr(); httpAddr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	baseURL := "http://" + httpAddr

	rec, secret := srv.store.CreateAPIKey("stream-app", 60, nil)
	srv.store.UpdateAPIKeyLimits(rec.ID, 15, 0)

	// Send streaming request WITHOUT stream_options -> Hub must inject include_usage=true
	callStream := func() int {
		r, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/chat/completions",
			strings.NewReader(`{"model":"stream-model","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		r.Header.Set("Authorization", "Bearer "+secret)
		r.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("stream infer failed: %v", err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}

	if code := callStream(); code != http.StatusOK {
		t.Fatalf("expected 200 on 1st stream call, got %d", code)
	}
	if !sawIncludeUsage {
		t.Fatalf("expected Hub to auto-inject stream_options.include_usage=true")
	}
	time.Sleep(30 * time.Millisecond)
	// 20 tokens consumed >= 15 daily limit -> 2nd stream call must be rejected with 429
	if code := callStream(); code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 2nd stream call after SSE token quota exceeded, got %d", code)
	}
}

func TestAdminSessionPersistsAcrossHubRestart(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "session-persist.db")

	startHub := func() (*Server, context.CancelFunc, string) {
		srv, err := New(&config.HubConfig{
			GRPCListenAddr: "127.0.0.1:0",
			HTTPListenAddr: "127.0.0.1:0",
			DBFile:         dbPath,
			TLS:            security.Config{Mode: security.ModeInsecure},
			Auth:           config.AuthConfig{AdminUsername: "admin", AdminPassword: "StrongPassword!123"},
		})
		if err != nil {
			t.Fatalf("new hub: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		go func() { _ = srv.Run(ctx) }()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if addr := srv.HTTPAddr(); addr != "" {
				return srv, cancel, "http://" + addr
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("hub failed to bind")
		return nil, nil, ""
	}

	// 1. Login on Hub #1
	srv1, cancel1, url1 := startHub()
	resp, err := http.Post(url1+"/api/v1/auth/login", "application/json",
		strings.NewReader(`{"username":"admin","password":"StrongPassword!123"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed: err=%v status=%v", err, resp)
	}
	var loginRes struct {
		Token string `json:"token"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&loginRes)
	_ = resp.Body.Close()
	if !strings.HasPrefix(loginRes.Token, "sess-") {
		t.Fatalf("expected sess- token, got %q", loginRes.Token)
	}
	cancel1()
	_ = srv1.store.Close()
	_ = srv1.logger.Close()
	time.Sleep(50 * time.Millisecond)

	// 2. Restart Hub #2 on same SQLite DB -> same session token must still authenticate!
	srv2, cancel2, url2 := startHub()
	defer func() {
		cancel2()
		_ = srv2.store.Close()
		_ = srv2.logger.Close()
	}()
	req, _ := http.NewRequest(http.MethodGet, url2+"/api/v1/status", nil)
	req.Header.Set("Authorization", "Bearer "+loginRes.Token)
	sresp, err := http.DefaultClient.Do(req)
	if err != nil || sresp.StatusCode != http.StatusOK {
		t.Fatalf("expected persisted session to survive Hub restart (200), got err=%v status=%v", err, sresp)
	}
	_ = sresp.Body.Close()
}
