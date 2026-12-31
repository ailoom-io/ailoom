package hub

import (
	"fmt"
	"strings"
	"time"
)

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
	Runtime    string `json:"runtime,omitempty"` // docker | k8s | simulated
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
	Engine     string `json:"engine,omitempty"`  // vllm | ollama | triton | llama_cpp | custom
	GPUs       []int  `json:"gpus,omitempty"`    // 指定卡；空表示授权池内自选
	Replicas   int    `json:"replicas"`
	SourceURL  string `json:"source_url,omitempty"`
	SHA256     string `json:"sha256,omitempty"`
	Runtime    string `json:"runtime,omitempty"`     // docker | k8s | simulated
	InstanceID string `json:"instance_id,omitempty"` // 容器 ID / PID（取首个副本，便于旧 UI 展示）
	LastError  string `json:"last_error,omitempty"`
	Status      string  `json:"status"` // pending, deploying, running, failed, stopped
	Stage       string  `json:"stage,omitempty"`
	Progress    float32 `json:"progress,omitempty"`
	ProgressMsg string  `json:"progress_msg,omitempty"`
	Endpoint    string  `json:"endpoint"`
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
		d.Stage, d.Progress, d.ProgressMsg = "ready", 100, ""
	case running > 0:
		d.Status, d.Degraded = "running", true
	case failed == len(d.ReplicaSet):
		d.Status, d.Degraded = "failed", false
		d.Stage = "failed"
	case stopped == len(d.ReplicaSet):
		d.Status = "stopped"
		d.Degraded = false
		d.Stage, d.Progress, d.ProgressMsg = "", 0, ""
	default:
		_ = deploying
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
