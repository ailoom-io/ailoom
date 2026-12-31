package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/pkg/security"
)

func TestUpstreamDisableStopsProbingAndKeepsServiceDecoupled(t *testing.T) {
	if Version != "0.2.8" {
		t.Fatalf("expected Version 0.2.8, got %s", Version)
	}

	var probeHits atomic.Int32
	fakeUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			probeHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"Qwen38-27B"}]}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fakeUpstream.Close()

	srv, err := New(&config.HubConfig{
		GRPCListenAddr: "127.0.0.1:0",
		HTTPListenAddr: "127.0.0.1:0",
		TLS:            security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New: %v", err)
	}
	defer srv.store.Close()

	ep := srv.store.SaveEndpoint(ExternalEndpoint{
		Name:        "local-qwen",
		Kind:        UpstreamKindSelfHosted,
		Protocol:    "openai_http",
		BaseURL:     fakeUpstream.URL,
		Models:      []string{"Qwen38-27B"},
		HealthCheck: true,
		Status:      "online",
	})
	svc := srv.store.SaveService(UnifiedService{
		Name:    "Qwen3.8-27B",
		Enabled: true,
		Targets: []ServiceTarget{
			{Type: "upstream", TargetID: ep.ID, TargetModel: "Qwen38-27B", Priority: 1, Weight: 100},
		},
	})

	// 1. Enabled upstream is probed and service is healthy.
	srv.probeEndpoints(context.Background())
	if probeHits.Load() != 1 {
		t.Fatalf("expected 1 probe hit while enabled, got %d", probeHits.Load())
	}
	if h := srv.evaluateServiceHealth(svc); h.Health != "healthy" || h.AvailableTargets != 1 || h.DisabledTargets != 0 {
		t.Fatalf("expected healthy 1/1, got %+v", h)
	}

	// 2. Disable upstream via PATCH /api/v1/upstreams.
	patchBody, _ := json.Marshal(map[string]any{"id": ep.ID, "enabled": false})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPatch, "/api/v1/upstreams", bytes.NewReader(patchBody))
	srv.handleAdminUpstreams(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH disable upstream failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	var patchResp struct {
		Item             ExternalEndpoint `json:"item"`
		AffectedServices []string         `json:"affected_services"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &patchResp); err != nil {
		t.Fatalf("decode patch response: %v", err)
	}
	if !patchResp.Item.Disabled || patchResp.Item.Status != "disabled" {
		t.Fatalf("expected disabled upstream, got %+v", patchResp.Item)
	}
	if len(patchResp.AffectedServices) != 1 || patchResp.AffectedServices[0] != "Qwen3.8-27B" {
		t.Fatalf("expected affected_services=[Qwen3.8-27B], got %v", patchResp.AffectedServices)
	}

	// 3. Disabled upstream is NOT probed, NOT routed, and service stays enabled but reports unavailable + disabled_targets=1.
	beforeHits := probeHits.Load()
	srv.probeEndpoints(context.Background())
	if probeHits.Load() != beforeHits {
		t.Fatalf("disabled upstream should not be probed: hits %d -> %d", beforeHits, probeHits.Load())
	}
	if cands := srv.findSelfHostedCandidates("Qwen38-27B"); len(cands) != 0 {
		t.Fatalf("disabled upstream should be excluded from candidates, got %d", len(cands))
	}
	svcStored, ok := srv.store.FindServiceByName("Qwen3.8-27B")
	if !ok || !svcStored.Enabled {
		t.Fatalf("service Enabled flag should remain true when upstream is disabled, got %+v", svcStored)
	}
	if h := srv.evaluateServiceHealth(svcStored); h.Health != "unavailable" || h.AvailableTargets != 0 || h.DisabledTargets != 1 {
		t.Fatalf("expected unavailable 0/1 with disabled_targets=1, got %+v", h)
	}

	// 4. Re-enable upstream -> immediately probed and service automatically recovers to healthy.
	enableBody, _ := json.Marshal(map[string]any{"id": ep.ID, "enabled": true})
	rec2 := httptest.NewRecorder()
	req2 := httptest.NewRequest(http.MethodPatch, "/api/v1/upstreams", bytes.NewReader(enableBody))
	srv.handleAdminUpstreams(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("PATCH enable upstream failed: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if probeHits.Load() != beforeHits+1 {
		t.Fatalf("expected immediate probe on re-enable, hits=%d", probeHits.Load())
	}
	if h := srv.evaluateServiceHealth(svcStored); h.Health != "healthy" || h.AvailableTargets != 1 || h.DisabledTargets != 0 {
		t.Fatalf("expected service auto-recovered to healthy 1/1, got %+v", h)
	}

	// 5. Service can be independently disabled via PATCH /api/v1/services.
	svcPatchBody, _ := json.Marshal(map[string]any{"id": svc.ID, "enabled": false})
	rec3 := httptest.NewRecorder()
	req3 := httptest.NewRequest(http.MethodPatch, "/api/v1/services", bytes.NewReader(svcPatchBody))
	srv.handleAdminServices(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("PATCH disable service failed: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	svcAfter, _ := srv.store.FindServiceByName("Qwen3.8-27B")
	if svcAfter.Enabled {
		t.Fatalf("expected service to be disabled")
	}
	if h := srv.evaluateServiceHealth(svcAfter); h.Health != "disabled" {
		t.Fatalf("expected service health=disabled, got %+v", h)
	}
}
