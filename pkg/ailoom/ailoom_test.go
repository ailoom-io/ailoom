package ailoom_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/pkg/ailoom"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestPublicFacadeAndHTTPAPIKeyAuth(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h, err := ailoom.NewHub(&ailoom.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 10,
		TLS:                  security.Config{Mode: security.ModeInsecure},
		Auth: ailoom.AuthConfig{
			APIKeys: []string{"sk-test-secret-001"},
		},
	})
	if err != nil {
		t.Fatalf("ailoom.NewHub failed: %v", err)
	}
	go func() {
		_ = h.Run(ctx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for h.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub HTTP address")
		}
		time.Sleep(10 * time.Millisecond)
	}

	base := "http://" + h.HTTPAddr()

	// 1. /healthz and / (static UI shell) must remain accessible without token.
	for _, p := range []string{"/healthz", "/"} {
		resp, err := http.Get(base + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200 on %s, got %d", p, resp.StatusCode)
		}
	}

	// 2. Protected APIs must return 401 without or with wrong token.
	for _, p := range []string{"/api/v1/status", "/v1/models"} {
		resp, err := http.Get(base + p)
		if err != nil {
			t.Fatalf("GET %s: %v", p, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("expected 401 on unauthenticated %s, got %d", p, resp.StatusCode)
		}
	}

	// 3. Valid Bearer token and X-API-Key must succeed.
	req1, _ := http.NewRequest(http.MethodGet, base+"/api/v1/status", nil)
	req1.Header.Set("Authorization", "Bearer sk-test-secret-001")
	resp1, err := http.DefaultClient.Do(req1)
	if err != nil {
		t.Fatalf("GET /api/v1/status with Bearer: %v", err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d", resp1.StatusCode)
	}

	req2, _ := http.NewRequest(http.MethodGet, base+"/v1/models", nil)
	req2.Header.Set("X-API-Key", "sk-test-secret-001")
	resp2, err := http.DefaultClient.Do(req2)
	if err != nil {
		t.Fatalf("GET /v1/models with X-API-Key: %v", err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 with valid X-API-Key, got %d", resp2.StatusCode)
	}
}
