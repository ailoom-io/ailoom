package hub

import (
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
)

const (
	defaultAdminUsername = "admin"
	defaultAdminPassword = "admin123"
	passwordPBKDF2Iter   = 210000
	passwordSaltBytes    = 16
	passwordHashBytes    = 32
)

// UserRecord 表示一个管理面账号（数组结构，预留多用户与角色扩展能力）。
// 密码只存随机盐 + PBKDF2-SHA256 哈希，绝不明文落盘。
type UserRecord struct {
	ID                 string `json:"id"`
	Username           string `json:"username"`
	Role               string `json:"role"` // admin | viewer（当前默认 admin）
	PasswordSalt       string `json:"password_salt"`
	PasswordHash       string `json:"password_hash"`
	MustChangePassword bool   `json:"must_change_password"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

type RegisteredModel struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Version     string `json:"version"`
	Format      string `json:"format"`                // gguf | safetensors | onnx | ollama | custom
	SourceType  string `json:"source_type,omitempty"` // upload | huggingface | hf_mirror | modelscope | url | local
	SourceURL   string `json:"source_url,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	SizeBytes   int64  `json:"size_bytes,omitempty"`
	FileName    string `json:"file_name,omitempty"`
	Description string `json:"description,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// DeploymentReplica 是部署的一个副本：落在哪个节点、占哪几张卡、Agent 分配的端口。
// 副本粒度是灰度与滚动重启的最小单位，父记录的 Status 只是副本状态的汇总。
type DeploymentReplica struct {
	NodeID     string `json:"node_id"`
	InstanceID string `json:"instance_id,omitempty"` // Agent 侧实例标识 <node>/deployed-<model>-<idx>
	GPUs       []int  `json:"gpus,omitempty"`
	Port       int    `json:"port,omitempty"`
	Runtime    string `json:"runtime,omitempty"` // docker | simulated
	Status     string `json:"status"`            // pending | deploying | running | failed | stopped
	LastError  string `json:"last_error,omitempty"`
}

type ServiceDeployment struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ModelID    string `json:"model_id"`
	TargetNode string `json:"target_node"`       // 指定 node_id 或 "auto"
	NodeID     string `json:"node_id,omitempty"` // 实际落点（auto 时由放置器填充）
	Backend    string `json:"backend"`           // edge_grpc | upstream | docker
	Engine     string `json:"engine,omitempty"`  // vllm | ollama | triton | llamacpp | custom
	GPUs       []int  `json:"gpus,omitempty"`    // 指定卡；空表示授权池内自选
	Replicas   int    `json:"replicas"`
	SourceURL  string `json:"source_url,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Runtime    string `json:"runtime,omitempty"`     // docker | process | simulated
	InstanceID string `json:"instance_id,omitempty"` // 容器 ID / PID（取首个副本，便于旧 UI 展示）
	LastError  string `json:"last_error,omitempty"`
	Status     string `json:"status"` // pending, deploying, running, failed, stopped
	Endpoint   string `json:"endpoint"`
	// 部署策略
	ReplicaSet []DeploymentReplica `json:"replica_set,omitempty"`
	Strategy   string              `json:"strategy,omitempty"` // spread（默认，唯一已实现策略）
	Weight     int                 `json:"weight"`             // 灰度权重，默认 100；0 表示不接流量
	Revision   int                 `json:"revision"`           // 滚动重启成功后才前移
	Degraded   bool                `json:"degraded,omitempty"` // 部分副本不可用，仍在承接流量
	CreatedAt  string              `json:"created_at"`
	UpdatedAt  string              `json:"updated_at,omitempty"`
}

// AggregateReplicas 按副本状态汇总父部署状态：
// 全 running → running；部分 running → running + degraded；全失败 → failed；其余在部署中。
// 同时把首个副本的落点/运行时同步到旧字段，保持既有 UI 与接口字段可用。
func (d *ServiceDeployment) AggregateReplicas() {
	if len(d.ReplicaSet) == 0 {
		return
	}
	running, failed, deploying, stopped := 0, 0, 0, 0
	for _, r := range d.ReplicaSet {
		switch r.Status {
		case "running":
			running++
		case "failed":
			failed++
		case "stopped":
			stopped++
		default:
			deploying++
		}
	}
	switch {
	case running == len(d.ReplicaSet):
		d.Status, d.Degraded, d.LastError = "running", false, ""
	case running > 0:
		d.Status, d.Degraded = "running", true
	case failed == len(d.ReplicaSet):
		d.Status, d.Degraded = "failed", false
	case stopped == len(d.ReplicaSet):
		d.Status = "stopped"
		d.Degraded = false
	default:
		d.Status = "deploying"
	}
	first := d.ReplicaSet[0]
	d.NodeID = first.NodeID
	d.Runtime = first.Runtime
	d.InstanceID = first.InstanceID
}

// FirstReplicaError 返回首个带错误的副本信息，供告警与日志使用。
func (d ServiceDeployment) FirstReplicaError() string {
	for _, r := range d.ReplicaSet {
		if r.LastError != "" {
			return fmt.Sprintf("%s: %s", r.NodeID, r.LastError)
		}
	}
	return d.LastError
}

// ReplicaSummary 生成 "node:status" 列表，便于日志与 UI 快速判断副本分布。
func (d ServiceDeployment) ReplicaSummary() string {
	if len(d.ReplicaSet) == 0 {
		return "-"
	}
	parts := make([]string, 0, len(d.ReplicaSet))
	for _, r := range d.ReplicaSet {
		parts = append(parts, r.NodeID+":"+r.Status)
	}
	return strings.Join(parts, ",")
}

// APIKeyRecord 只保存 Key 的哈希与展示片段，明文 secret 只在创建响应里出现一次。
type APIKeyRecord struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	KeyHash         string   `json:"key_hash,omitempty"` // sha256(secret) 的 hex，列表接口不返回
	KeyPrefix       string   `json:"key_prefix"`         // 例如 sk-ailoom-abcd，供 UI 识别
	KeyLast4        string   `json:"key_last4"`
	QPSLimit        int      `json:"qps_limit"`
	AllowedServices  []string `json:"allowed_services,omitempty"` // 空 = 允许访问全部服务/模型
	RequestCount     int64    `json:"request_count,omitempty"`
	ErrorCount       int64    `json:"error_count,omitempty"`
	PromptTokens     int64    `json:"prompt_tokens,omitempty"`
	CompletionTokens int64    `json:"completion_tokens,omitempty"`
	TotalTokens      int64    `json:"total_tokens,omitempty"`
	LastUsedAt       string   `json:"last_used_at,omitempty"`
	Active          bool     `json:"active"`
	CreatedAt       string   `json:"created_at"`
}

// ExternalEndpoint 表示一台「已经跑好推理服务、但没有安装 Agent」的机器。
// 它与 Node 的本质区别：不在信任边界内，不能接受部署/动作下发，只承接推理流量，
// 因此不参与放置，也不出现在节点列表里。
type ExternalEndpoint struct {
	ID            string            `json:"id"`
	Name          string            `json:"name"`
	Protocol      string            `json:"protocol"` // openai_http（triton_v2 见 P1-7）
	BaseURL       string            `json:"base_url"`
	APIKey        string            `json:"api_key,omitempty"`
	Models        []string          `json:"models"`
	Labels        map[string]string `json:"labels,omitempty"`
	Status        string            `json:"status"`          // online | offline | unknown
	LastLatencyMS int64             `json:"last_latency_ms"` // 最近一次 /v1/models 探测耗时
	LastCheckAt   string            `json:"last_check_at,omitempty"`
	LastError     string            `json:"last_error,omitempty"`
	CreatedAt     string            `json:"created_at"`
}

// ServiceTarget 描述统一对外服务的一条路由目标（节点/部署/第三方上游/外部端点）。
// Priority 数字越小越优先（同优先级按 Weight 加权分流，低优先级作故障兜底）。
type ServiceTarget struct {
	Type        string `json:"type"`                   // node | deployment | upstream | endpoint
	TargetID    string `json:"target_id,omitempty"`    // node_id / deployment_id / upstream_name / endpoint_id；node 类型留空表示自动调度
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

type persistentState struct {
	Users       []UserRecord            `json:"users,omitempty"`
	Models      []RegisteredModel       `json:"models"`
	Deployments []ServiceDeployment     `json:"deployments"`
	Services    []UnifiedService        `json:"services,omitempty"`
	APIKeys     []APIKeyRecord          `json:"api_keys"`
	Upstreams   []config.UpstreamConfig `json:"upstreams"`
	Endpoints       []ExternalEndpoint      `json:"endpoints"`
	Alerts          []Alert                 `json:"alerts"`
	AlertWebhookURL string                  `json:"alert_webhook_url,omitempty"`
}

// StateStore manages lightweight JSON-persisted management plane state (models,
// deployments, API keys, and dynamic third-party upstreams) with zero external DB deps.
type StateStore struct {
	mu            sync.RWMutex
	filePath      string
	state         persistentState
	lastUsageSave time.Time
}

func NewStateStore(filePath string, initialUpstreams []config.UpstreamConfig) (*StateStore, error) {
	st := &StateStore{
		filePath: filePath,
		state: persistentState{
			Users:       []UserRecord{},
			Models:      []RegisteredModel{},
			Deployments: []ServiceDeployment{},
			Services:    []UnifiedService{},
			APIKeys:     []APIKeyRecord{},
			Upstreams:   append([]config.UpstreamConfig(nil), initialUpstreams...),
			Endpoints:   []ExternalEndpoint{},
			Alerts:      []Alert{},
		},
	}
	if filePath != "" {
		if raw, err := os.ReadFile(filePath); err == nil {
			var loaded persistentState
			if err := json.Unmarshal(raw, &loaded); err == nil {
				st.state = loaded
				if len(st.state.Upstreams) == 0 && len(initialUpstreams) > 0 {
					st.state.Upstreams = append([]config.UpstreamConfig(nil), initialUpstreams...)
				}
			}
		}
	}
	// 旧结构把 Key 明文落盘（key 字段），新结构只认哈希；这类记录已无法鉴权，直接丢弃。
	// 开源版尚未发布，不做旧格式迁移。
	valid := make([]APIKeyRecord, 0, len(st.state.APIKeys))
	for _, rec := range st.state.APIKeys {
		if rec.KeyHash != "" {
			valid = append(valid, rec)
		}
	}
	st.state.APIKeys = valid
	return st, nil
}

func (s *StateStore) saveLocked() {
	if s.filePath == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(s.filePath), 0755)
	raw, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return
	}
	tmpPath := s.filePath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0600); err != nil {
		return
	}
	_ = os.Rename(tmpPath, s.filePath)
}

func cloneDeployment(d ServiceDeployment) ServiceDeployment {
	if len(d.GPUs) > 0 {
		d.GPUs = append([]int(nil), d.GPUs...)
	}
	if len(d.ReplicaSet) > 0 {
		reps := make([]DeploymentReplica, len(d.ReplicaSet))
		for i, r := range d.ReplicaSet {
			if len(r.GPUs) > 0 {
				r.GPUs = append([]int(nil), r.GPUs...)
			}
			reps[i] = r
		}
		d.ReplicaSet = reps
	}
	return d
}

func (s *StateStore) ListModels() []RegisteredModel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RegisteredModel, len(s.state.Models))
	copy(out, s.state.Models)
	return out
}

func (s *StateStore) AddModel(m RegisteredModel) RegisteredModel {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = "mdl-" + shortRandID()
	}
	if m.CreatedAt == "" {
		m.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	s.state.Models = append(s.state.Models, m)
	s.saveLocked()
	return m
}

func (s *StateStore) GetModel(id string) (RegisteredModel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Models {
		if m.ID == id {
			return m, true
		}
	}
	return RegisteredModel{}, false
}

func (s *StateStore) FindModelByName(nameOrID string) (RegisteredModel, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Models {
		if m.ID == nameOrID || m.Name == nameOrID {
			return m, true
		}
	}
	return RegisteredModel{}, false
}

func (s *StateStore) DeleteModel(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range s.state.Models {
		if m.ID == id {
			s.state.Models = append(s.state.Models[:i], s.state.Models[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) ListDeployments() []ServiceDeployment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ServiceDeployment, len(s.state.Deployments))
	for i, d := range s.state.Deployments {
		out[i] = cloneDeployment(d)
	}
	return out
}

func (s *StateStore) AddDeployment(d ServiceDeployment) ServiceDeployment {
	s.mu.Lock()
	defer s.mu.Unlock()
	d = cloneDeployment(d)
	if d.ID == "" {
		d.ID = "dep-" + shortRandID()
	}
	if d.Replicas <= 0 {
		d.Replicas = 1
	}
	if d.Strategy == "" {
		d.Strategy = "spread"
	}
	if d.Weight <= 0 {
		d.Weight = 100
	}
	if d.Revision <= 0 {
		d.Revision = 1
	}
	if d.Status == "" {
		d.Status = "pending"
	}
	if d.CreatedAt == "" {
		d.CreatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	d.UpdatedAt = d.CreatedAt
	s.state.Deployments = append(s.state.Deployments, d)
	s.saveLocked()
	return cloneDeployment(d)
}

// UpdateDeployment replaces an existing deployment record by ID.
func (s *StateStore) UpdateDeployment(d ServiceDeployment) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Deployments {
		if s.state.Deployments[i].ID == d.ID {
			d = cloneDeployment(d)
			d.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.state.Deployments[i] = d
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) GetDeployment(id string) (ServiceDeployment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.state.Deployments {
		if d.ID == id {
			return cloneDeployment(d), true
		}
	}
	return ServiceDeployment{}, false
}

// MutateDeployment 在锁内对部署记录做读改写，避免多个副本的并发回写互相覆盖。
// 回调里只允许修改传入的记录；返回 false 表示记录不存在。
func (s *StateStore) MutateDeployment(id string, fn func(*ServiceDeployment)) (ServiceDeployment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Deployments {
		if s.state.Deployments[i].ID != id {
			continue
		}
		d := &s.state.Deployments[i]
		fn(d)
		d.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		s.saveLocked()
		return cloneDeployment(*d), true
	}
	return ServiceDeployment{}, false
}

func (s *StateStore) DeleteDeployment(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, d := range s.state.Deployments {
		if d.ID == id {
			s.state.Deployments = append(s.state.Deployments[:i], s.state.Deployments[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func cloneAPIKey(rec APIKeyRecord) APIKeyRecord {
	if len(rec.AllowedServices) > 0 {
		rec.AllowedServices = append([]string(nil), rec.AllowedServices...)
	}
	return rec
}

func (s *StateStore) ListAPIKeys() []APIKeyRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]APIKeyRecord, len(s.state.APIKeys))
	for i, rec := range s.state.APIKeys {
		out[i] = cloneAPIKey(rec)
	}
	return out
}

// HashAPIKey 返回 Key 的 sha256 hex，用于持久化与查表，避免落盘明文。
func HashAPIKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// FindAPIKeyByHash 按哈希查找有效 Key（鉴权与限流共用），比较使用常量时间。
func (s *StateStore) FindAPIKeyByHash(hash string) (APIKeyRecord, bool) {
	if hash == "" {
		return APIKeyRecord{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, rec := range s.state.APIKeys {
		if rec.Active && subtle.ConstantTimeCompare([]byte(rec.KeyHash), []byte(hash)) == 1 {
			return cloneAPIKey(rec), true
		}
	}
	return APIKeyRecord{}, false
}

// CreateAPIKey 生成新 Key 并返回记录与明文；明文只应在本次响应里返回给调用方。
func (s *StateStore) CreateAPIKey(name string, qps int, allowedServices []string) (APIKeyRecord, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if qps <= 0 {
		qps = 60
	}
	cleanScope := make([]string, 0, len(allowedServices))
	seen := make(map[string]struct{}, len(allowedServices))
	for _, svc := range allowedServices {
		svc = strings.TrimSpace(svc)
		if svc == "" {
			continue
		}
		if _, dup := seen[svc]; dup {
			continue
		}
		seen[svc] = struct{}{}
		cleanScope = append(cleanScope, svc)
	}
	secret := "sk-ailoom-" + longRandToken()
	prefixLen := len("sk-ailoom-") + 4
	if len(secret) < prefixLen+4 {
		prefixLen = len(secret) / 2
	}
	rec := APIKeyRecord{
		ID:              "key-" + shortRandID(),
		Name:            name,
		KeyHash:         HashAPIKey(secret),
		KeyPrefix:       secret[:prefixLen],
		KeyLast4:        secret[len(secret)-4:],
		QPSLimit:        qps,
		AllowedServices: cleanScope,
		Active:          true,
		CreatedAt:       time.Now().UTC().Format(time.RFC3339),
	}
	s.state.APIKeys = append(s.state.APIKeys, rec)
	s.saveLocked()
	return cloneAPIKey(rec), secret
}

// RecordAPIKeyUsage 累加单次推理调用统计与 Token 消耗，并做 10s 节流落盘以兼顾持久化与高 QPS 性能。
func (s *StateStore) RecordAPIKeyUsage(id string, failed bool, promptTokens, completionTokens, totalTokens int64) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.APIKeys {
		if s.state.APIKeys[i].ID != id {
			continue
		}
		s.state.APIKeys[i].RequestCount++
		if failed {
			s.state.APIKeys[i].ErrorCount++
		}
		if promptTokens > 0 {
			s.state.APIKeys[i].PromptTokens += promptTokens
		}
		if completionTokens > 0 {
			s.state.APIKeys[i].CompletionTokens += completionTokens
		}
		if totalTokens > 0 {
			s.state.APIKeys[i].TotalTokens += totalTokens
		} else if promptTokens+completionTokens > 0 {
			s.state.APIKeys[i].TotalTokens += promptTokens + completionTokens
		}
		now := time.Now().UTC()
		s.state.APIKeys[i].LastUsedAt = now.Format(time.RFC3339)
		if now.Sub(s.lastUsageSave) >= 10*time.Second {
			s.lastUsageSave = now
			s.saveLocked()
		}
		return
	}
}

func (s *StateStore) RevokeAPIKey(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.APIKeys {
		if s.state.APIKeys[i].ID == id {
			s.state.APIKeys = append(s.state.APIKeys[:i], s.state.APIKeys[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) ListUpstreams() []config.UpstreamConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]config.UpstreamConfig, len(s.state.Upstreams))
	copy(out, s.state.Upstreams)
	return out
}

func (s *StateStore) AddUpstream(u config.UpstreamConfig) error {
	if u.Name == "" || u.BaseURL == "" {
		return fmt.Errorf("upstream name and base_url are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, existing := range s.state.Upstreams {
		if existing.Name == u.Name {
			if u.APIKey == "" || strings.Contains(u.APIKey, "****") {
				u.APIKey = existing.APIKey
			}
			s.state.Upstreams[i] = u
			s.saveLocked()
			return nil
		}
	}
	s.state.Upstreams = append(s.state.Upstreams, u)
	s.saveLocked()
	return nil
}

func (s *StateStore) DeleteUpstream(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, u := range s.state.Upstreams {
		if u.Name == name {
			s.state.Upstreams = append(s.state.Upstreams[:i], s.state.Upstreams[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
}

func (s *StateStore) ListEndpoints() []ExternalEndpoint {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ExternalEndpoint, len(s.state.Endpoints))
	copy(out, s.state.Endpoints)
	return out
}

func (s *StateStore) GetEndpoint(id string) (ExternalEndpoint, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, ep := range s.state.Endpoints {
		if ep.ID == id {
			return ep, true
		}
	}
	return ExternalEndpoint{}, false
}

// SaveEndpoint 按 ID（或同名）插入/更新外部端点登记信息。
func (s *StateStore) SaveEndpoint(ep ExternalEndpoint) ExternalEndpoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ep.Protocol == "" {
		ep.Protocol = "openai_http"
	}
	if ep.Status == "" {
		ep.Status = "unknown"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	for i, existing := range s.state.Endpoints {
		sameID := ep.ID != "" && existing.ID == ep.ID
		sameName := ep.ID == "" && existing.Name == ep.Name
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
		return ep
	}
	if ep.ID == "" {
		ep.ID = "ep-" + shortRandID()
	}
	if ep.CreatedAt == "" {
		ep.CreatedAt = now
	}
	s.state.Endpoints = append(s.state.Endpoints, ep)
	s.saveLocked()
	return ep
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
			ep.Models = models
			changed = true
		}
		if changed {
			s.saveLocked()
		}
		return
	}
}

func (s *StateStore) DeleteEndpoint(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, ep := range s.state.Endpoints {
		if ep.ID == id {
			s.state.Endpoints = append(s.state.Endpoints[:i], s.state.Endpoints[i+1:]...)
			s.saveLocked()
			return true
		}
	}
	return false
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

func (s *StateStore) GetAlertWebhookURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.AlertWebhookURL
}

func (s *StateStore) SetAlertWebhookURL(rawURL string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AlertWebhookURL = strings.TrimSpace(rawURL)
	s.saveLocked()
}

func (s *StateStore) ListAlerts() []Alert {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Alert, len(s.state.Alerts))
	copy(out, s.state.Alerts)
	return out
}

// SaveAlerts 用内存中的告警列表覆盖持久化副本（数量上限由告警管理器控制）。
func (s *StateStore) SaveAlerts(alerts []Alert) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copied := make([]Alert, len(alerts))
	copy(copied, alerts)
	s.state.Alerts = copied
	s.saveLocked()
}

func shortRandID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func longRandToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// isDefaultWeakPassword 判断密码是否为需要强制修改的默认/占位弱密码。
func isDefaultWeakPassword(pw string) bool {
	switch strings.ToLower(strings.TrimSpace(pw)) {
	case defaultAdminPassword, "admin", "123456", "12345678", "password", "change-me-strong-password":
		return true
	default:
		return false
	}
}

func hashPassword(password string) (saltHex, hashHex string, err error) {
	salt := make([]byte, passwordSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", "", err
	}
	dk, err := pbkdf2.Key(sha256.New, password, salt, passwordPBKDF2Iter, passwordHashBytes)
	if err != nil {
		return "", "", err
	}
	return hex.EncodeToString(salt), hex.EncodeToString(dk), nil
}

func verifyPasswordHash(password, saltHex, hashHex string) bool {
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(hashHex)
	if err != nil || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, salt, passwordPBKDF2Iter, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

// EnsureInitialAdmin 在尚未持久化任何用户时写入初始管理员账号。
// 若已有用户记录则不做任何覆盖，确保已修改的密码永久生效。
func (s *StateStore) EnsureInitialAdmin(username, password string, mustChange bool) (seeded bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Users) > 0 {
		return false, nil
	}
	saltHex, hashHex, err := hashPassword(password)
	if err != nil {
		return false, err
	}
	now := time.Now().UTC().Format(time.RFC3339)
	s.state.Users = append(s.state.Users, UserRecord{
		ID:                 "usr-" + shortRandID(),
		Username:           username,
		Role:               "admin",
		PasswordSalt:       saltHex,
		PasswordHash:       hashHex,
		MustChangePassword: mustChange,
		CreatedAt:          now,
		UpdatedAt:          now,
	})
	s.saveLocked()
	return true, nil
}

func (s *StateStore) ListUsers() []UserRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UserRecord, len(s.state.Users))
	copy(out, s.state.Users)
	return out
}

func (s *StateStore) FindUser(username string) (UserRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.state.Users {
		if subtle.ConstantTimeCompare([]byte(u.Username), []byte(username)) == 1 {
			return u, true
		}
	}
	return UserRecord{}, false
}

func (s *StateStore) VerifyUserPassword(username, password string) (UserRecord, bool) {
	u, ok := s.FindUser(username)
	if !ok {
		return UserRecord{}, false
	}
	if !verifyPasswordHash(password, u.PasswordSalt, u.PasswordHash) {
		return UserRecord{}, false
	}
	return u, true
}

func (s *StateStore) UpdateUserPassword(username, newPassword string) error {
	saltHex, hashHex, err := hashPassword(newPassword)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Users {
		if subtle.ConstantTimeCompare([]byte(s.state.Users[i].Username), []byte(username)) == 1 {
			s.state.Users[i].PasswordSalt = saltHex
			s.state.Users[i].PasswordHash = hashHex
			s.state.Users[i].MustChangePassword = false
			s.state.Users[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.saveLocked()
			return nil
		}
	}
	return fmt.Errorf("user %q not found", username)
}
