package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	endpointProbeInterval = 30 * time.Second
	endpointProbeTimeout  = 5 * time.Second
)

type endpointProbeResult struct {
	OK        bool
	Models    []string
	LatencyMS int64
	Err       string
}

// validateEndpointProtocol 归一化外部端点协议。当前只支持 OpenAI 兼容 HTTP，
// Triton v2 适配留在 P1-7，遇到时明确拒绝而不是静默降级。
func validateEndpointProtocol(protocol string) (string, error) {
	switch protocol {
	case "", "openai_http":
		return "openai_http", nil
	case "triton_v2":
		return "", fmt.Errorf("protocol triton_v2 is not implemented yet (P1-7); use openai_http")
	default:
		return "", fmt.Errorf("unknown protocol %q (only openai_http is supported)", protocol)
	}
}

func validateEndpointBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid base_url %q", raw)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("base_url must start with http:// or https://")
	}
	return nil
}

// probeEndpoint 通过 GET {base_url}/v1/models 判断端点可用性，同时取回模型清单。
func probeEndpoint(ctx context.Context, ep ExternalEndpoint) endpointProbeResult {
	probeCtx, cancel := context.WithTimeout(ctx, endpointProbeTimeout)
	defer cancel()

	probeURL := strings.TrimRight(ep.BaseURL, "/") + "/v1/models"
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
	if err != nil {
		return endpointProbeResult{Err: err.Error()}
	}
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}

	start := time.Now()
	resp, err := (&http.Client{Timeout: endpointProbeTimeout}).Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		return endpointProbeResult{LatencyMS: latency, Err: err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return endpointProbeResult{LatencyMS: latency, Err: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}

	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	models := make([]string, 0)
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err == nil {
		for _, m := range payload.Data {
			if m.ID != "" {
				models = append(models, m.ID)
			}
		}
	}
	return endpointProbeResult{OK: true, Models: models, LatencyMS: latency}
}

func probeMessage(res endpointProbeResult) string {
	if res.OK {
		return fmt.Sprintf("HTTP 200 (%dms)", res.LatencyMS)
	}
	return fmt.Sprintf("unreachable: %s (%dms)", res.Err, res.LatencyMS)
}

// runEndpointHealthLoop 周期探测所有登记的外部端点，维护 online / offline 状态。
func (s *Server) runEndpointHealthLoop(ctx context.Context) {
	s.probeEndpoints(ctx)
	ticker := time.NewTicker(endpointProbeInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.probeEndpoints(ctx)
		}
	}
}

func (s *Server) probeEndpoints(ctx context.Context) {
	for _, ep := range s.store.ListEndpoints() {
		res := probeEndpoint(ctx, ep)
		status := "offline"
		if res.OK {
			status = "online"
		}
		s.store.UpdateEndpointHealth(ep.ID, status, res.LatencyMS, res.Err, res.Models)
		switch {
		case res.OK && ep.Status == "offline":
			s.logger.Infof("external endpoint recovered: name=%s base_url=%s latency=%dms", ep.Name, ep.BaseURL, res.LatencyMS)
		case !res.OK && ep.Status == "online":
			s.logger.Warnf("external endpoint lost: name=%s base_url=%s reason=%s", ep.Name, ep.BaseURL, res.Err)
		}
	}
}

// findEndpointCandidates 返回可承接该模型的外部端点：优先声明了该模型的，
// 其次是不限定模型（models 为空）的端点；离线端点不参与路由。
func (s *Server) findEndpointCandidates(modelID string) []ExternalEndpoint {
	var exact, anyModel []ExternalEndpoint
	for _, ep := range s.store.ListEndpoints() {
		if ep.Status != "online" || ep.Protocol != "openai_http" {
			continue
		}
		if len(ep.Models) == 0 {
			anyModel = append(anyModel, ep)
			continue
		}
		for _, m := range ep.Models {
			if m == modelID {
				exact = append(exact, ep)
				break
			}
		}
	}
	if len(exact) > 0 {
		return exact
	}
	return anyModel
}

// forwardToEndpointCandidates 依次尝试外部端点，返回 true 表示已经写过响应。
func (s *Server) forwardToEndpointCandidates(w http.ResponseWriter, r *http.Request, model string, body []byte) bool {
	candidates := s.findEndpointCandidates(model)
	var lastErr error
	for _, ep := range candidates {
		if err := s.forwardEndpoint(w, r, ep, model, body); err != nil {
			lastErr = err
			s.logger.Warnf("external endpoint failed: name=%s model=%s error=%v", ep.Name, model, err)
			continue
		}
		return true
	}
	if lastErr != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "all external endpoints failed: " + lastErr.Error()})
		return true
	}
	return false
}

// forwardEndpoint 透传 OpenAI 兼容请求。返回 error 表示尚未写出任何响应字节，
// 调用方可以安全地尝试下一个端点。
func (s *Server) forwardEndpoint(w http.ResponseWriter, r *http.Request, ep ExternalEndpoint, model string, body []byte) error {
	targetURL := strings.TrimRight(ep.BaseURL, "/") + r.URL.Path
	if r.URL.RawQuery != "" {
		targetURL += "?" + r.URL.RawQuery
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, targetURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if accept := r.Header.Get("Accept"); accept != "" {
		req.Header.Set("Accept", accept)
	}
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}

	start := time.Now()
	resp, err := s.endpointClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-AILoom-Endpoint-ID", ep.ID)
	w.WriteHeader(resp.StatusCode)

	flusher, _ := w.(http.Flusher)
	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			if _, writeErr := w.Write(buf[:n]); writeErr != nil {
				break
			}
			if flusher != nil {
				flusher.Flush()
			}
		}
		if readErr != nil {
			break
		}
	}
	s.metrics.RecordLatency(model, "endpoint:"+ep.Name, time.Since(start).Milliseconds(), resp.StatusCode < 500)
	s.logger.Infof("routing model=%s → endpoint=%s status=%d", model, ep.Name, resp.StatusCode)
	return nil
}

// handleAdminEndpoints 管理外部端点：GET 列表 / POST 登记（test=true 仅探测）/ DELETE 删除。
func (s *Server) handleAdminEndpoints(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list := s.store.ListEndpoints()
		for i := range list {
			list[i].APIKey = maskSecret(list[i].APIKey)
		}
		writeJSON(w, http.StatusOK, map[string]any{"endpoints": list})
	case http.MethodPost:
		var req struct {
			ExternalEndpoint
			Test bool `json:"test"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		protocol, err := validateEndpointProtocol(req.Protocol)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if strings.TrimSpace(req.BaseURL) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url is required"})
			return
		}
		if err := validateEndpointBaseURL(req.BaseURL); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		if !req.Test && strings.TrimSpace(req.Name) == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "name is required"})
			return
		}

		ep := req.ExternalEndpoint
		ep.Protocol = protocol
		ep.Name = strings.TrimSpace(ep.Name)
		ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")

		res := probeEndpoint(r.Context(), ep)
		if req.Test {
			writeJSON(w, http.StatusOK, map[string]any{
				"reachable":  res.OK,
				"latency_ms": res.LatencyMS,
				"models":     res.Models,
				"message":    probeMessage(res),
			})
			return
		}

		if res.OK {
			ep.Status = "online"
		} else {
			ep.Status = "offline"
		}
		ep.LastLatencyMS = res.LatencyMS
		ep.LastCheckAt = time.Now().UTC().Format(time.RFC3339)
		ep.LastError = res.Err
		if len(ep.Models) == 0 {
			ep.Models = res.Models
		}
		saved := s.store.SaveEndpoint(ep)
		s.logger.Infof("external endpoint registered: id=%s name=%s base_url=%s status=%s models=%d",
			saved.ID, saved.Name, saved.BaseURL, saved.Status, len(saved.Models))
		saved.APIKey = maskSecret(saved.APIKey)
		writeJSON(w, http.StatusCreated, saved)
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" || !s.store.DeleteEndpoint(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "endpoint not found"})
			return
		}
		s.logger.Infof("external endpoint deleted: id=%s", id)
		writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}
