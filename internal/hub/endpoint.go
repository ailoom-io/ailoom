package hub

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	endpointProbeInterval = 30 * time.Second
	endpointProbeTimeout  = 5 * time.Second
)

type endpointProbeResult struct {
	OK         bool
	HTTPStatus int
	Models     []string
	LatencyMS  int64
	Err        string
}

func validateEndpointProtocol(protocol string) (string, error) {
	switch protocol {
	case "", "openai_http":
		return "openai_http", nil
	case "triton_v2":
		return "", fmt.Errorf("protocol triton_v2 is not implemented yet; use openai_http")
	default:
		return "", fmt.Errorf("unknown protocol %q (only openai_http is supported)", protocol)
	}
}

func validateEndpointBaseURL(raw string) error {
	return validateOutboundURL(raw)
}

// probeEndpoint 通过 GET {base_url}/v1/models 判断外部上游可用性并取回模型清单。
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
		return endpointProbeResult{
			HTTPStatus: resp.StatusCode,
			LatencyMS:  latency,
			Err:        fmt.Sprintf("HTTP %d", resp.StatusCode),
		}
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
	return endpointProbeResult{OK: true, HTTPStatus: resp.StatusCode, Models: models, LatencyMS: latency}
}

func probeMessage(res endpointProbeResult) string {
	if res.OK {
		code := res.HTTPStatus
		if code == 0 {
			code = http.StatusOK
		}
		return fmt.Sprintf("HTTP %d (%dms)", code, res.LatencyMS)
	}
	return fmt.Sprintf("unreachable: %s (%dms)", res.Err, res.LatencyMS)
}

// runEndpointHealthLoop 周期探测所有开启了 HealthCheck 的统一外部上游（默认含全部 self_hosted）。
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
	for _, ep := range s.store.ListAllUpstreams() {
		if ep.Disabled || !ep.HealthCheck {
			continue
		}
		res := probeEndpoint(ctx, ep)
		status := "offline"
		if res.OK {
			status = "online"
		}
		s.store.UpdateEndpointHealth(ep.ID, status, res.LatencyMS, res.Err, res.Models)
		switch {
		case res.OK && ep.Status == "offline":
			s.logger.Infof("external upstream recovered: name=%s kind=%s base_url=%s latency=%dms", ep.Name, ep.Kind, ep.BaseURL, res.LatencyMS)
		case !res.OK && ep.Status == "online":
			s.logger.Warnf("external upstream lost: name=%s kind=%s base_url=%s reason=%s", ep.Name, ep.Kind, ep.BaseURL, res.Err)
		}
	}
}

// handleAdminUpstreams 统一管理所有外部上游（cloud_api + self_hosted）：
//   - GET    返回统一列表 items（含两种 kind，已脱敏 api_key）及旧字段 upstreams 兼容投影；
//   - POST   新增/编辑或 test=true 探测连通性；
//   - DELETE 按 ?id= 或 ?name= 删除。
func (s *Server) handleAdminUpstreams(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		items := s.store.ListAllUpstreams()
		for i := range items {
			items[i].APIKey = maskSecret(items[i].APIKey)
		}
		legacy := s.store.ListUpstreams()
		for i := range legacy {
			legacy[i].APIKey = maskSecret(legacy[i].APIKey)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"items":     items,
			"upstreams": legacy,
		})

	case http.MethodPost:
		var req struct {
			ID          string            `json:"id"`
			Name        string            `json:"name"`
			Kind        string            `json:"kind"` // cloud_api (default on /upstreams) | self_hosted
			Protocol    string            `json:"protocol"`
			BaseURL     string            `json:"base_url"`
			APIKey      string            `json:"api_key"`
			Models      []string          `json:"models"`
			HealthCheck *bool             `json:"health_check"`
			Enabled     *bool             `json:"enabled"`
			Disabled    *bool             `json:"disabled"`
			Labels      map[string]string `json:"labels"`
			Test        bool              `json:"test"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		kind := strings.ToLower(strings.TrimSpace(req.Kind))
		if kind == "" {
			kind = UpstreamKindCloudAPI
		}
		if kind != UpstreamKindCloudAPI && kind != UpstreamKindSelfHosted {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "kind must be cloud_api or self_hosted"})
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

		var (
			existingEp ExternalEndpoint
			hasExist   bool
		)
		if req.ID != "" || req.Name != "" {
			lookupKey := req.ID
			if lookupKey == "" {
				lookupKey = req.Name
			}
			existingEp, hasExist = s.store.GetEndpoint(lookupKey)
		}

		apiKey := strings.TrimSpace(req.APIKey)
		// 编辑模式下若前端未重填密钥，探测时自动复用已保存的密钥
		if (apiKey == "" || strings.Contains(apiKey, "****")) && hasExist {
			apiKey = existingEp.APIKey
		}

		healthCheck := kind == UpstreamKindSelfHosted
		if req.HealthCheck != nil {
			healthCheck = *req.HealthCheck
		}
		disabled := false
		if hasExist {
			disabled = existingEp.Disabled
		}
		if req.Disabled != nil {
			disabled = *req.Disabled
		} else if req.Enabled != nil {
			disabled = !*req.Enabled
		}

		ep := ExternalEndpoint{
			ID:          strings.TrimSpace(req.ID),
			Name:        strings.TrimSpace(req.Name),
			Kind:        kind,
			Protocol:    protocol,
			BaseURL:     strings.TrimRight(strings.TrimSpace(req.BaseURL), "/"),
			APIKey:      apiKey,
			Models:      req.Models,
			HealthCheck: healthCheck,
			Disabled:    disabled,
			Labels:      req.Labels,
		}

		if req.Test {
			res := probeEndpoint(r.Context(), ep)
			reachable := res.OK
			if kind == UpstreamKindCloudAPI && res.HTTPStatus > 0 && res.HTTPStatus < 500 {
				reachable = true
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"reachable":   reachable,
				"http_status": res.HTTPStatus,
				"latency_ms":  res.LatencyMS,
				"models":      res.Models,
				"message":     probeMessage(res),
			})
			return
		}

		if ep.Disabled {
			ep.Status = "disabled"
			ep.LastLatencyMS = 0
			ep.LastError = ""
		} else if healthCheck {
			res := probeEndpoint(r.Context(), ep)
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
		} else {
			ep.Status = "online"
		}

		saved := s.store.SaveEndpoint(ep)
		s.logger.Infof("saved external upstream: id=%s name=%s kind=%s base_url=%s status=%s disabled=%v models=%d",
			saved.ID, saved.Name, saved.Kind, saved.BaseURL, saved.Status, saved.Disabled, len(saved.Models))
		saved.APIKey = maskSecret(saved.APIKey)
		writeJSON(w, http.StatusCreated, saved)

	case http.MethodPatch:
		var req struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Enabled  *bool  `json:"enabled"`
			Disabled *bool  `json:"disabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		lookupKey := strings.TrimSpace(req.ID)
		if lookupKey == "" {
			lookupKey = strings.TrimSpace(req.Name)
		}
		ep, ok := s.store.GetEndpoint(lookupKey)
		if !ok {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "upstream not found"})
			return
		}
		if req.Disabled != nil {
			ep.Disabled = *req.Disabled
		} else if req.Enabled != nil {
			ep.Disabled = !*req.Enabled
		} else {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enabled or disabled field is required"})
			return
		}
		if ep.Disabled {
			ep.Status = "disabled"
			ep.LastLatencyMS = 0
			ep.LastError = ""
		} else if ep.HealthCheck {
			res := probeEndpoint(r.Context(), ep)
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
		} else {
			ep.Status = "online"
		}
		saved := s.store.SaveEndpoint(ep)
		affected := s.servicesReferencingUpstream(saved)
		s.logger.Infof("toggled external upstream: id=%s name=%s disabled=%v status=%s affected_services=%v",
			saved.ID, saved.Name, saved.Disabled, saved.Status, affected)
		saved.APIKey = maskSecret(saved.APIKey)
		writeJSON(w, http.StatusOK, map[string]any{
			"item":              saved,
			"affected_services": affected,
		})

	case http.MethodDelete:
		target := strings.TrimSpace(r.URL.Query().Get("id"))
		if target == "" {
			target = strings.TrimSpace(r.URL.Query().Get("name"))
		}
		if target == "" || !s.store.DeleteUpstream(target) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "upstream not found"})
			return
		}
		s.logger.Infof("deleted external upstream: %s", target)
		writeJSON(w, http.StatusOK, map[string]string{"deleted": target})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleTestUpstream 兼容旧接口 POST /api/v1/upstreams/test。
func (s *Server) handleTestUpstream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "POST only"})
		return
	}
	var req struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		APIKey  string `json:"api_key"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil || strings.TrimSpace(req.BaseURL) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "base_url is required"})
		return
	}
	if err := validateEndpointBaseURL(req.BaseURL); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if (apiKey == "" || strings.Contains(apiKey, "****")) && (req.ID != "" || req.Name != "") {
		key := req.ID
		if key == "" {
			key = req.Name
		}
		if existing, ok := s.store.GetEndpoint(key); ok {
			apiKey = existing.APIKey
		}
	}
	res := probeEndpoint(r.Context(), ExternalEndpoint{BaseURL: req.BaseURL, APIKey: apiKey})
	reachable := res.OK || (res.HTTPStatus > 0 && res.HTTPStatus < 500)
	writeJSON(w, http.StatusOK, map[string]any{
		"reachable":   reachable,
		"http_status": res.HTTPStatus,
		"latency_ms":  res.LatencyMS,
		"models":      res.Models,
		"message":     probeMessage(res),
	})
}

// handleAdminEndpoints 保持旧接口 /api/v1/endpoints 兼容（默认操作 kind=self_hosted 记录）。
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
		ep.Kind = UpstreamKindSelfHosted
		ep.HealthCheck = true
		ep.Protocol = protocol
		ep.Name = strings.TrimSpace(ep.Name)
		ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
		if (ep.APIKey == "" || strings.Contains(ep.APIKey, "****")) && (ep.ID != "" || ep.Name != "") {
			key := ep.ID
			if key == "" {
				key = ep.Name
			}
			if existing, ok := s.store.GetEndpoint(key); ok {
				ep.APIKey = existing.APIKey
			}
		}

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
