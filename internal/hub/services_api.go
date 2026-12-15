package hub

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strings"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
)

// serviceWithHealth 在列表响应中附带由底层目标实时聚合的健康状态（零额外推理探针开销）。
type serviceWithHealth struct {
	UnifiedService
	Health           string `json:"health"` // healthy | degraded | unavailable | disabled
	AvailableTargets int    `json:"available_targets"`
	TotalTargets     int    `json:"total_targets"`
}

func (s *Server) isTargetAvailable(svcName string, t ServiceTarget) bool {
	targetModel := t.TargetModel
	if targetModel == "" {
		targetModel = svcName
	}
	switch t.Type {
	case "node":
		if t.TargetID != "" {
			sess, ok := s.registry.Get(t.TargetID)
			return ok && sess.HasInferenceStream()
		}
		return len(s.registry.FindCandidates(targetModel, s.routeOptions(targetModel))) > 0
	case "deployment":
		return len(s.deploymentCandidates(t.TargetID, targetModel)) > 0
	case "endpoint":
		ep, ok := s.findEndpointByIDOrName(t.TargetID)
		return ok && ep.Status == "online"
	case "upstream":
		if _, ok := s.findUpstreamByName(t.TargetID); ok {
			return true
		}
		ep, ok := s.findEndpointByIDOrName(t.TargetID)
		return ok && ep.Status == "online"
	default:
		return false
	}
}

func (s *Server) evaluateServiceHealth(svc UnifiedService) serviceWithHealth {
	out := serviceWithHealth{
		UnifiedService: svc,
		TotalTargets:   len(svc.Targets),
	}
	if !svc.Enabled {
		out.Health = "disabled"
		return out
	}
	if len(svc.Targets) == 0 {
		out.Health = "unavailable"
		return out
	}
	minPrio := svc.Targets[0].Priority
	if minPrio <= 0 {
		minPrio = 1
	}
	for _, t := range svc.Targets[1:] {
		p := t.Priority
		if p <= 0 {
			p = 1
		}
		if p < minPrio {
			minPrio = p
		}
	}
	primaryTotal, primaryAvail := 0, 0
	for _, t := range svc.Targets {
		p := t.Priority
		if p <= 0 {
			p = 1
		}
		avail := s.isTargetAvailable(svc.Name, t)
		if avail {
			out.AvailableTargets++
		}
		if p == minPrio {
			primaryTotal++
			if avail {
				primaryAvail++
			}
		}
	}
	switch {
	case out.AvailableTargets == 0:
		out.Health = "unavailable"
	case primaryAvail < primaryTotal:
		out.Health = "degraded"
	default:
		out.Health = "healthy"
	}
	return out
}

// handleAdminServices 管理统一对外服务（逻辑模型路由）：GET 列表 / POST 新增或更新 / DELETE 删除。
func (s *Server) handleAdminServices(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		raw := s.store.ListServices()
		list := make([]serviceWithHealth, 0, len(raw))
		for _, svc := range raw {
			list = append(list, s.evaluateServiceHealth(svc))
		}
		writeJSON(w, http.StatusOK, map[string]any{"services": list})
	case http.MethodPost:
		var req struct {
			ID          string          `json:"id"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Enabled     *bool           `json:"enabled"`
			Targets     []ServiceTarget `json:"targets"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if req.Name == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "service name is required"})
			return
		}
		if len(req.Targets) == 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "at least one routing target is required"})
			return
		}
		cleanTargets := make([]ServiceTarget, 0, len(req.Targets))
		for _, t := range req.Targets {
			t.Type = strings.ToLower(strings.TrimSpace(t.Type))
			t.TargetID = strings.TrimSpace(t.TargetID)
			t.TargetModel = strings.TrimSpace(t.TargetModel)
			switch t.Type {
			case "node", "deployment", "upstream", "endpoint":
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("unsupported target type %q (node|deployment|upstream|endpoint)", t.Type),
				})
				return
			}
			if t.Priority <= 0 {
				t.Priority = 1
			}
			if t.Weight <= 0 {
				t.Weight = 100
			}
			cleanTargets = append(cleanTargets, t)
		}
		enabled := true
		if req.Enabled != nil {
			enabled = *req.Enabled
		}
		saved := s.store.SaveService(UnifiedService{
			ID:          strings.TrimSpace(req.ID),
			Name:        req.Name,
			Description: strings.TrimSpace(req.Description),
			Enabled:     enabled,
			Targets:     cleanTargets,
		})
		s.logger.Infof("saved unified service id=%s name=%s targets=%d enabled=%v",
			saved.ID, saved.Name, len(saved.Targets), saved.Enabled)
		writeJSON(w, http.StatusCreated, saved)
	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		if id == "" || !s.store.DeleteService(id) {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "service not found"})
			return
		}
		s.logger.Infof("deleted unified service id=%s", id)
		writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// rewriteRequestModel 在转发前将 OpenAI 请求体中的 model 字段改写为目标后端的实际模型名。
func rewriteRequestModel(body []byte, targetModel string) []byte {
	targetModel = strings.TrimSpace(targetModel)
	if targetModel == "" {
		return body
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return body
	}
	encoded, err := json.Marshal(targetModel)
	if err != nil {
		return body
	}
	m["model"] = encoded
	out, err := json.Marshal(m)
	if err != nil {
		return body
	}
	return out
}

// orderedServiceTargets 按 Priority 升序分组，同优先级内按 Weight 加权随机排序。
func orderedServiceTargets(targets []ServiceTarget) []ServiceTarget {
	if len(targets) <= 1 {
		return append([]ServiceTarget(nil), targets...)
	}
	byPrio := make(map[int][]ServiceTarget)
	prios := make([]int, 0)
	for _, t := range targets {
		p := t.Priority
		if p <= 0 {
			p = 1
		}
		if _, ok := byPrio[p]; !ok {
			prios = append(prios, p)
		}
		byPrio[p] = append(byPrio[p], t)
	}
	sort.Ints(prios)
	out := make([]ServiceTarget, 0, len(targets))
	for _, p := range prios {
		group := byPrio[p]
		out = append(out, weightedTargetOrder(group)...)
	}
	return out
}

func weightedTargetOrder(group []ServiceTarget) []ServiceTarget {
	if len(group) <= 1 {
		return group
	}
	remaining := append([]ServiceTarget(nil), group...)
	out := make([]ServiceTarget, 0, len(group))
	for len(remaining) > 0 {
		total := 0
		for _, t := range remaining {
			w := t.Weight
			if w <= 0 {
				w = 1
			}
			total += w
		}
		pick := rand.Intn(total)
		idx := 0
		for i, t := range remaining {
			w := t.Weight
			if w <= 0 {
				w = 1
			}
			pick -= w
			if pick < 0 {
				idx = i
				break
			}
		}
		out = append(out, remaining[idx])
		remaining = append(remaining[:idx], remaining[idx+1:]...)
	}
	return out
}

// forwardUnifiedService 按统一服务配置的目标顺序依次尝试转发，支持跨节点/部署/外部端点/第三方上游自动容错。
func (s *Server) forwardUnifiedService(w http.ResponseWriter, r *http.Request, svc UnifiedService, body []byte) {
	ordered := orderedServiceTargets(svc.Targets)
	var lastErr string

	for _, t := range ordered {
		targetModel := t.TargetModel
		if targetModel == "" {
			targetModel = svc.Name
		}
		reqBody := rewriteRequestModel(body, targetModel)
		w.Header().Set("X-AILoom-Service", svc.Name)

		switch t.Type {
		case "upstream":
			if up, ok := s.findUpstreamByName(t.TargetID); ok {
				if err := s.forwardUpstreamTry(w, r, up, targetModel, reqBody); err != nil {
					lastErr = fmt.Sprintf("upstream %s: %v", up.Name, err)
					continue
				}
				return
			}
			if ep, ok := s.findEndpointByIDOrName(t.TargetID); ok && ep.Status != "offline" {
				if err := s.forwardEndpoint(w, r, ep, targetModel, reqBody); err != nil {
					lastErr = fmt.Sprintf("endpoint %s: %v", ep.Name, err)
					continue
				}
				return
			}
			lastErr = fmt.Sprintf("upstream %q unavailable", t.TargetID)
			continue

		case "endpoint":
			ep, ok := s.findEndpointByIDOrName(t.TargetID)
			if !ok || ep.Status == "offline" {
				lastErr = fmt.Sprintf("endpoint %q unavailable", t.TargetID)
				continue
			}
			if err := s.forwardEndpoint(w, r, ep, targetModel, reqBody); err != nil {
				lastErr = fmt.Sprintf("endpoint %s: %v", ep.Name, err)
				continue
			}
			return

		case "deployment":
			cands := s.deploymentCandidates(t.TargetID, targetModel)
			if len(cands) == 0 {
				lastErr = fmt.Sprintf("deployment %q has no online replicas", t.TargetID)
				continue
			}
			written, errMsg := s.tryNodeCandidates(w, r, targetModel, reqBody, cands)
			if written {
				return
			}
			lastErr = errMsg

		case "node":
			var cands []Candidate
			if t.TargetID != "" {
				if sess, ok := s.registry.Get(t.TargetID); ok && sess.HasInferenceStream() {
					cands = []Candidate{{NodeID: t.TargetID, Session: sess}}
				}
			} else {
				cands = s.registry.FindCandidates(targetModel, s.routeOptions(targetModel))
			}
			if len(cands) == 0 {
				lastErr = fmt.Sprintf("no online compute node for %q", targetModel)
				continue
			}
			written, errMsg := s.tryNodeCandidates(w, r, targetModel, reqBody, cands)
			if written {
				return
			}
			lastErr = errMsg
		}
	}

	writeJSON(w, http.StatusBadGateway, map[string]string{
		"error": fmt.Sprintf("unified service %q failed on all targets: %s", svc.Name, lastErr),
	})
}

func (s *Server) findUpstreamByName(name string) (config.UpstreamConfig, bool) {
	for _, u := range s.upstreams.List() {
		if u.Name == name {
			return u, true
		}
	}
	return config.UpstreamConfig{}, false
}

func (s *Server) findEndpointByIDOrName(idOrName string) (ExternalEndpoint, bool) {
	for _, ep := range s.store.ListEndpoints() {
		if ep.ID == idOrName || ep.Name == idOrName {
			return ep, true
		}
	}
	return ExternalEndpoint{}, false
}

func (s *Server) deploymentCandidates(depIDOrName, modelID string) []Candidate {
	for _, d := range s.store.ListDeployments() {
		if d.ID != depIDOrName && d.Name != depIDOrName {
			continue
		}
		if d.Status == "stopped" || d.Status == "failed" {
			return nil
		}
		cands := make([]Candidate, 0, len(d.ReplicaSet))
		for _, r := range d.ReplicaSet {
			if r.Status != "running" || r.NodeID == "" {
				continue
			}
			if sess, ok := s.registry.Get(r.NodeID); ok && sess.HasInferenceStream() {
				cands = append(cands, Candidate{
					NodeID:     r.NodeID,
					InstanceID: r.InstanceID,
					Session:    sess,
					Weight:     d.Weight,
				})
			}
		}
		return cands
	}
	return nil
}

// forwardUpstreamTry 转发到第三方 OpenAI 上游；未写出响应字节前的连接错误或 5xx 返回 error 以便继续兜底。
func (s *Server) forwardUpstreamTry(w http.ResponseWriter, r *http.Request, up config.UpstreamConfig, model string, body []byte) error {
	targetURL := strings.TrimRight(up.BaseURL, "/") + r.URL.Path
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
	if up.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+up.APIKey)
	}

	start := time.Now()
	resp, err := s.endpointClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		s.metrics.RecordLatency(model, "upstream:"+up.Name, time.Since(start).Milliseconds(), false)
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-AILoom-Upstream", up.Name)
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
	s.metrics.RecordLatency(model, "upstream:"+up.Name, time.Since(start).Milliseconds(), true)
	s.logger.Infof("routing service model=%s → upstream=%s status=%d", model, up.Name, resp.StatusCode)
	return nil
}

// tryNodeCandidates 按候选列表尝试节点推理；written=true 表示已写出响应字节（或客户端取消）。
func (s *Server) tryNodeCandidates(w http.ResponseWriter, r *http.Request, model string, body []byte, candidates []Candidate) (written bool, lastErr string) {
	fwdHeaders := map[string]string{
		"Content-Type": r.Header.Get("Content-Type"),
		"Accept":       r.Header.Get("Accept"),
	}
	breaker := time.Duration(s.cfg.CircuitBreakerSec) * time.Second

candidateLoop:
	for _, cand := range candidates {
		sess := cand.Session
		nodeID := cand.NodeID
		if !sess.HasInferenceStream() {
			continue
		}
		metricTarget := "node:" + nodeID
		attemptStart := time.Now()
		reqID, respCh, err := sess.StartInference(&ailoomv1.InferenceStart{
			ModelId:      model,
			InstanceId:   cand.InstanceID,
			EndpointPath: r.URL.Path,
			Headers:      fwdHeaders,
			InitialBody:  body,
		})
		if err != nil {
			lastErr = fmt.Sprintf("node %s instance %s: %v", nodeID, instanceLabel(cand.InstanceID), err)
			s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
			s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
			continue
		}
		s.logger.Infof("routing model=%s → node=%s instance=%s active=%d",
			model, nodeID, instanceLabel(cand.InstanceID), sess.ActiveInferences())

		flusher, _ := w.(http.Flusher)
		headerWritten := false

		for {
			select {
			case <-r.Context().Done():
				sess.CancelInference(reqID, "client disconnected")
				return true, ""
			case frame, open := <-respCh:
				if !open {
					if !headerWritten {
						lastErr = fmt.Sprintf("node %s instance %s disconnected", nodeID, instanceLabel(cand.InstanceID))
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
					return true, ""
				}
				switch p := frame.GetPayload().(type) {
				case *ailoomv1.InferenceAgentFrame_Header:
					code := int(p.Header.GetStatusCode())
					if code <= 0 {
						code = http.StatusOK
					}
					if !headerWritten && code >= 500 {
						sess.CancelInference(reqID, fmt.Sprintf("backend returned HTTP %d", code))
						lastErr = fmt.Sprintf("node %s instance %s returned HTTP %d", nodeID, instanceLabel(cand.InstanceID), code)
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					for k, v := range p.Header.GetHeaders() {
						w.Header().Set(k, v)
					}
					w.Header().Set("X-AILoom-Node-ID", nodeID)
					if cand.InstanceID != "" {
						w.Header().Set("X-AILoom-Instance-ID", cand.InstanceID)
					}
					w.WriteHeader(code)
					headerWritten = true
					if flusher != nil {
						flusher.Flush()
					}
				case *ailoomv1.InferenceAgentFrame_OutputChunk:
					if !headerWritten {
						w.Header().Set("X-AILoom-Node-ID", nodeID)
						if cand.InstanceID != "" {
							w.Header().Set("X-AILoom-Instance-ID", cand.InstanceID)
						}
						w.WriteHeader(http.StatusOK)
						headerWritten = true
					}
					_, _ = w.Write(p.OutputChunk)
					if flusher != nil {
						flusher.Flush()
					}
				case *ailoomv1.InferenceAgentFrame_End:
					endErr := p.End.GetErrorMessage()
					if endErr != "" && !headerWritten {
						lastErr = fmt.Sprintf("node %s instance %s: %s", nodeID, instanceLabel(cand.InstanceID), endErr)
						s.registry.MarkModelFailure(nodeID, cand.InstanceID, model, breaker)
						s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), false)
						continue candidateLoop
					}
					s.metrics.RecordLatency(model, metricTarget, time.Since(attemptStart).Milliseconds(), endErr == "")
					return true, ""
				}
			}
		}
	}
	return false, lastErr
}
