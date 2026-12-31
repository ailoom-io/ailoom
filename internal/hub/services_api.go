package hub

import (
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strings"
)

// serviceWithHealth 在列表响应中附带由底层目标实时聚合的健康状态（零额外推理探针开销）。
type serviceWithHealth struct {
	UnifiedService
	Health           string `json:"health"` // healthy | degraded | unavailable | disabled
	AvailableTargets int    `json:"available_targets"`
	TotalTargets     int    `json:"total_targets"`
	DisabledTargets  int    `json:"disabled_targets,omitempty"`
}

func (s *Server) servicesReferencingUpstream(ep ExternalEndpoint) []string {
	out := make([]string, 0)
	for _, svc := range s.store.ListServices() {
		for _, t := range svc.Targets {
			if (t.Type == "upstream" || t.Type == "endpoint") && (t.TargetID == ep.ID || t.TargetID == ep.Name) {
				out = append(out, svc.Name)
				break
			}
		}
	}
	return out
}

// nodeTargetCandidates 检查指定节点是否在线且存在状态为 ready、承载 targetModel 的推理实例。
func (s *Server) nodeTargetCandidates(nodeID, targetModel string) []Candidate {
	sess, ok := s.registry.Get(nodeID)
	if !ok || !sess.HasInferenceStream() {
		return nil
	}
	info := sess.Info()
	cands := make([]Candidate, 0, len(info.Models))
	for _, m := range info.Models {
		if !m.Ready() {
			continue
		}
		if targetModel != "" && !m.ServesModel(targetModel) {
			continue
		}
		cands = append(cands, Candidate{
			NodeID:     nodeID,
			InstanceID: instanceIDOf(nodeID, m),
			Session:    sess,
			Weight:     100,
		})
	}
	return cands
}

func (s *Server) isTargetAvailable(svcName string, t ServiceTarget) bool {
	targetModel := t.TargetModel
	if targetModel == "" {
		targetModel = svcName
	}
	switch t.Type {
	case "node":
		if t.TargetID != "" {
			return len(s.nodeTargetCandidates(t.TargetID, targetModel)) > 0
		}
		return len(s.registry.FindCandidates(targetModel, s.routeOptions(targetModel))) > 0
	case "deployment":
		return len(s.deploymentCandidates(t.TargetID, targetModel)) > 0
	case "upstream", "endpoint":
		ep, ok := s.store.GetEndpoint(t.TargetID)
		if !ok || ep.Disabled {
			return false
		}
		if ep.Kind == UpstreamKindCloudAPI && !ep.HealthCheck {
			return true
		}
		return ep.Status == "online"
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
		if t.Type == "upstream" || t.Type == "endpoint" {
			if ep, ok := s.store.GetEndpoint(t.TargetID); ok && ep.Disabled {
				out.DisabledTargets++
			}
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
			case "node", "deployment", "upstream":
			case "endpoint":
				t.Type = "upstream" // 归一化旧类型到统一外部上游
			default:
				writeJSON(w, http.StatusBadRequest, map[string]string{
					"error": fmt.Sprintf("unsupported target type %q (node|deployment|upstream)", t.Type),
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
	case http.MethodPatch:
		var req struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Enabled *bool  `json:"enabled"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid json"})
			return
		}
		if req.Enabled == nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "enabled field is required"})
			return
		}
		var found UnifiedService
		matched := false
		for _, svc := range s.store.ListServices() {
			if (req.ID != "" && svc.ID == req.ID) || (req.ID == "" && req.Name != "" && svc.Name == req.Name) {
				found = svc
				matched = true
				break
			}
		}
		if !matched {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "service not found"})
			return
		}
		found.Enabled = *req.Enabled
		saved := s.store.SaveService(found)
		s.logger.Infof("toggled unified service id=%s name=%s enabled=%v", saved.ID, saved.Name, saved.Enabled)
		writeJSON(w, http.StatusOK, s.evaluateServiceHealth(saved))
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

// forwardUnifiedService 按统一服务配置的目标顺序依次尝试转发，复用统一的 HTTP 上游与节点隧道转发器。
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
		case "upstream", "endpoint":
			ep, ok := s.store.GetEndpoint(t.TargetID)
			if !ok || ep.Disabled || (ep.HealthCheck && ep.Status == "offline") {
				lastErr = fmt.Sprintf("upstream %q unavailable", t.TargetID)
				continue
			}
			if err := s.forwardHTTPUpstream(w, r, ep, targetModel, reqBody, true); err != nil {
				lastErr = fmt.Sprintf("upstream %s: %v", ep.Name, err)
				continue
			}
			return

		case "deployment":
			cands := s.deploymentCandidates(t.TargetID, targetModel)
			if len(cands) == 0 {
				lastErr = fmt.Sprintf("deployment %q has no online replicas", t.TargetID)
				continue
			}
			written, errMsg := s.forwardNodeCandidates(w, r, targetModel, reqBody, cands)
			if written {
				return
			}
			lastErr = errMsg

		case "node":
			var cands []Candidate
			if t.TargetID != "" {
				cands = s.nodeTargetCandidates(t.TargetID, targetModel)
			} else {
				cands = s.registry.FindCandidates(targetModel, s.routeOptions(targetModel))
			}
			if len(cands) == 0 {
				lastErr = fmt.Sprintf("no ready model %q on compute node %q", targetModel, t.TargetID)
				continue
			}
			written, errMsg := s.forwardNodeCandidates(w, r, targetModel, reqBody, cands)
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

func (s *Server) deploymentCandidates(depIDOrName, modelID string) []Candidate {
	_ = modelID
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
