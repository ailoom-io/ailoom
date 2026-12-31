package hub

import (
	"fmt"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
)

const (
	UpstreamKindCloudAPI   = "cloud_api"
	UpstreamKindSelfHosted = "self_hosted"
)

// ExternalEndpoint 统一表示所有无 Agent 外部 OpenAI 兼容推理上游：
//   - kind="cloud_api"   : 第三方云 API（如 DeepSeek / OpenAI），默认直连在线、不跑周期 /v1/models 探针（可按需开启）；
//   - kind="self_hosted" : 自建无 Agent 推理端点（如现成 vLLM / LM Studio），默认开启周期 /v1/models 探活。
type ExternalEndpoint struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Kind          string            `json:"kind"`              // cloud_api | self_hosted
	Protocol      string            `json:"protocol"`          // openai_http
	BaseURL       string            `json:"base_url"`
	APIKey        string            `json:"api_key,omitempty"`
	Models        []string          `json:"models"`
	HealthCheck   bool              `json:"health_check"`      // 是否参与后台周期 /v1/models 探活
	Disabled      bool              `json:"disabled,omitempty"` // 手动停用：停止周期探活、从路由与 /v1/models 摘除
	Labels        map[string]string `json:"labels,omitempty"`
	Status        string            `json:"status"` // online | offline | disabled | unknown
	LastLatencyMS int64             `json:"last_latency_ms"`
	LastCheckAt   string            `json:"last_check_at,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
	CreatedAt     string            `json:"created_at"`
}

// ServiceTarget 描述统一对外服务的一条路由目标（节点/部署/统一外部上游）。
// Priority 数字越小越优先（同优先级按 Weight 加权分流，低优先级作故障兜底）。
type ServiceTarget struct {
	Type        string `json:"type"`                   // node | deployment | upstream | endpoint
	TargetID    string `json:"target_id,omitempty"`    // node_id / deployment_id / upstream id or name
	TargetModel string `json:"target_model,omitempty"` // 转发时改写的目标模型名；空则沿用原请求 model
	Priority    int    `json:"priority"`               // 1 为最高优先级
	Weight      int    `json:"weight"`                 // 权重 1-100，默认 100
}

// UnifiedService 是统一对外服务（逻辑模型路由层）：对外暴露一个稳定名称，
// 将请求按优先级/权重路由并自动改写 model 名到任意后端来源。
type UnifiedService struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Enabled     bool            `json:"enabled"`
	Targets     []ServiceTarget `json:"targets"`
	CreatedAt   string          `json:"created_at"`
	UpdatedAt   string          `json:"updated_at"`
}

func cloneEndpoint(ep ExternalEndpoint) ExternalEndpoint {
	if len(ep.Models) > 0 {
		ep.Models = append([]string(nil), ep.Models...)
	} else if ep.Models == nil {
		ep.Models = []string{}
	}
	if len(ep.Labels) > 0 {
		lbl := make(map[string]string, len(ep.Labels))
		for k, v := range ep.Labels {
			lbl[k] = v
		}
		ep.Labels = lbl
	}
	return ep
}

// ListAllUpstreams 返回统一模型下的全部外部上游（包含 cloud_api 与 self_hosted）。
func (s *StateStore) ListAllUpstreams() []ExternalEndpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ExternalEndpoint, len(s.state.Endpoints))
	for i, ep := range s.state.Endpoints {
		out[i] = cloneEndpoint(ep)
	}
	return out
}

// ListEndpoints 返回 kind=self_hosted 的自建外部端点列表（保持 /api/v1/endpoints 与监控统计兼容）。
func (s *StateStore) ListEndpoints() []ExternalEndpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ExternalEndpoint, 0, len(s.state.Endpoints))
	for _, ep := range s.state.Endpoints {
		if ep.Kind == "" || ep.Kind == UpstreamKindSelfHosted {
			out = append(out, cloneEndpoint(ep))
		}
	}
	return out
}

// ListUpstreams 返回 kind=cloud_api 的第三方云上游投影（保持旧字段兼容）。
func (s *StateStore) ListUpstreams() []config.UpstreamConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]config.UpstreamConfig, 0, len(s.state.Endpoints))
	for _, ep := range s.state.Endpoints {
		if ep.Kind == UpstreamKindCloudAPI {
			out = append(out, config.UpstreamConfig{
				Name:    ep.Name,
				BaseURL: ep.BaseURL,
				APIKey:  ep.APIKey,
				Models:  append([]string(nil), ep.Models...),
			})
		}
	}
	return out
}

// GetEndpoint 按 ID 或 Name 在统一外部上游表中查找记录。
func (s *StateStore) GetEndpoint(idOrName string) (ExternalEndpoint, bool) {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return ExternalEndpoint{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ep := range s.state.Endpoints {
		if ep.ID == idOrName || ep.Name == idOrName {
			return cloneEndpoint(ep), true
		}
	}
	return ExternalEndpoint{}, false
}

// SaveEndpoint 在统一外部上游表中插入或更新一条记录（支持 cloud_api 与 self_hosted）。
func (s *StateStore) SaveEndpoint(ep ExternalEndpoint) ExternalEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	ep = cloneEndpoint(ep)
	ep.Name = strings.TrimSpace(ep.Name)
	ep.BaseURL = strings.TrimRight(strings.TrimSpace(ep.BaseURL), "/")
	if ep.Protocol == "" {
		ep.Protocol = "openai_http"
	}
	switch strings.ToLower(strings.TrimSpace(ep.Kind)) {
	case UpstreamKindCloudAPI:
		ep.Kind = UpstreamKindCloudAPI
		if ep.Status == "" {
			ep.Status = "online"
		}
	default:
		ep.Kind = UpstreamKindSelfHosted
		if !ep.HealthCheck {
			ep.HealthCheck = true
		}
		if ep.Status == "" {
			ep.Status = "unknown"
		}
	}
	if ep.Disabled {
		ep.Status = "disabled"
		ep.LastError = ""
		ep.LastLatencyMS = 0
	}

	now := time.Now().UTC().Format(time.RFC3339)
	for i, existing := range s.state.Endpoints {
		sameID := ep.ID != "" && existing.ID == ep.ID
		sameName := ep.ID == "" && existing.Name == ep.Name && existing.Kind == ep.Kind
		if !sameID && !sameName {
			continue
		}
		ep.ID = existing.ID
		if ep.CreatedAt == "" {
			ep.CreatedAt = existing.CreatedAt
		}
		if ep.APIKey == "" || strings.Contains(ep.APIKey, "****") {
			ep.APIKey = existing.APIKey
		}
		s.state.Endpoints[i] = ep
		s.saveLocked()
		return cloneEndpoint(ep)
	}
	if ep.ID == "" {
		prefix := "ep-"
		if ep.Kind == UpstreamKindCloudAPI {
			prefix = "up-"
		}
		ep.ID = prefix + shortRandID()
	}
	if ep.CreatedAt == "" {
		ep.CreatedAt = now
	}
	s.state.Endpoints = append(s.state.Endpoints, ep)
	s.saveLocked()
	return cloneEndpoint(ep)
}

// AddUpstream 兼容旧接口：将第三方云上游写入统一外部上游表（kind=cloud_api）。
func (s *StateStore) AddUpstream(u config.UpstreamConfig) error {
	if strings.TrimSpace(u.Name) == "" || strings.TrimSpace(u.BaseURL) == "" {
		return fmt.Errorf("upstream name and base_url are required")
	}
	s.SaveEndpoint(ExternalEndpoint{
		Name:        u.Name,
		Kind:        UpstreamKindCloudAPI,
		Protocol:    "openai_http",
		BaseURL:     u.BaseURL,
		APIKey:      u.APIKey,
		Models:      u.Models,
		HealthCheck: false,
		Status:      "online",
	})
	return nil
}

// UpdateEndpointHealth 更新健康检查结果；模型列表仅在未显式声明时补齐。
func (s *StateStore) UpdateEndpointHealth(id, status string, latencyMS int64, lastErr string, models []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Endpoints {
		if s.state.Endpoints[i].ID != id {
			continue
		}
		ep := &s.state.Endpoints[i]
		changed := ep.Status != status || ep.LastError != lastErr
		ep.Status = status
		ep.LastLatencyMS = latencyMS
		ep.LastCheckAt = time.Now().UTC().Format(time.RFC3339)
		ep.LastError = lastErr
		if len(models) > 0 && len(ep.Models) == 0 {
			ep.Models = append([]string(nil), models...)
			changed = true
		}
		if changed {
			s.saveLocked()
		}
		return
	}
}

func (s *StateStore) DeleteEndpoint(idOrName string) bool {
	idOrName = strings.TrimSpace(idOrName)
	if idOrName == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, ep := range s.state.Endpoints {
		if ep.ID == idOrName || ep.Name == idOrName {
			s.state.Endpoints = append(s.state.Endpoints[:i], s.state.Endpoints[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) DeleteUpstream(nameOrID string) bool {
	return s.DeleteEndpoint(nameOrID)
}

func cloneService(svc UnifiedService) UnifiedService {
	if len(svc.Targets) > 0 {
		svc.Targets = append([]ServiceTarget(nil), svc.Targets...)
	}
	return svc
}

func (s *StateStore) ListServices() []UnifiedService {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UnifiedService, len(s.state.Services))
	for i, svc := range s.state.Services {
		out[i] = cloneService(svc)
	}
	return out
}

func (s *StateStore) FindServiceByName(name string) (UnifiedService, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, svc := range s.state.Services {
		if svc.Name == name {
			return cloneService(svc), true
		}
	}
	return UnifiedService{}, false
}

func (s *StateStore) SaveService(svc UnifiedService) UnifiedService {
	s.mu.Lock()
	defer s.mu.Unlock()
	svc = cloneService(svc)
	now := time.Now().UTC().Format(time.RFC3339)
	for i, existing := range s.state.Services {
		sameID := svc.ID != "" && existing.ID == svc.ID
		sameName := svc.ID == "" && existing.Name == svc.Name
		if !sameID && !sameName {
			continue
		}
		svc.ID = existing.ID
		if svc.CreatedAt == "" {
			svc.CreatedAt = existing.CreatedAt
		}
		svc.UpdatedAt = now
		s.state.Services[i] = svc
		s.saveLocked()
		return cloneService(svc)
	}
	if svc.ID == "" {
		svc.ID = "svc-" + shortRandID()
	}
	if svc.CreatedAt == "" {
		svc.CreatedAt = now
	}
	svc.UpdatedAt = now
	s.state.Services = append(s.state.Services, svc)
	s.saveLocked()
	return cloneService(svc)
}

func (s *StateStore) DeleteService(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, svc := range s.state.Services {
		if svc.ID == id {
			s.state.Services = append(s.state.Services[:i], s.state.Services[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}
