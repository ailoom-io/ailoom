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
}
