package protocol

import "time"

// Domain types mirroring proto/ailoom/v1/tunnel.proto.
// Once protobuf stubs are generated via scripts/gen-proto.ps1, transport adapters
// map between gen/go/ailoom/v1 messages and these internal domain types.

type GpuMetrics struct {
	Index              int     `json:"index"`
	Name               string  `json:"name"`
	VRAMUsedMB         uint64  `json:"vram_used_mb"`
	VRAMTotalMB        uint64  `json:"vram_total_mb"`
	UtilizationPercent float32 `json:"utilization_percent"`
	TemperatureC       float32 `json:"temperature_c"`
}

// ModelDescriptor 描述节点上的一个推理实例：引擎、地址、并发上限与承载模型。
// 实例由 Agent 按 ai_backends 展开，instance_id 形如 <node_id>/<backend_name>。
type ModelDescriptor struct {
	ModelID        string   `json:"model_id"` // 主模型（= models[0]）
	InstanceID     string   `json:"instance_id,omitempty"`
	Backend        string   `json:"backend"` // 兼容旧字段：等价于 engine
	Engine         string   `json:"engine,omitempty"`
	Protocol       string   `json:"protocol,omitempty"`
	Endpoint       string   `json:"endpoint,omitempty"`
	MaxConcurrency int      `json:"max_concurrency,omitempty"`
	Models         []string `json:"models,omitempty"`
	Status         string   `json:"status"`
}

// AllModels 返回实例承载的全部模型；未声明 models 时回落到主模型。
func (m ModelDescriptor) AllModels() []string {
	if len(m.Models) > 0 {
		return m.Models
	}
	if m.ModelID != "" {
		return []string{m.ModelID}
	}
	return nil
}

// ServesModel 报告实例是否承载指定模型。
func (m ModelDescriptor) ServesModel(modelID string) bool {
	for _, model := range m.AllModels() {
		if model == modelID {
			return true
		}
	}
	return false
}

// Ready 报告实例是否可用；空状态按 ready 处理以兼容旧 Agent。
func (m ModelDescriptor) Ready() bool {
	return m.Status == "" || m.Status == "ready"
}

type ActionDescriptor struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	ParamNames  []string `json:"param_names,omitempty"`
}

type NodeInfo struct {
	NodeID           string             `json:"node_id"`
	AgentVersion     string             `json:"agent_version"`
	Role             string             `json:"role"` // edge | cloud
	Capabilities     []string           `json:"capabilities,omitempty"`
	GPUAllow         []int              `json:"gpu_allow,omitempty"`
	Labels           map[string]string  `json:"labels,omitempty"`
	Models           []ModelDescriptor  `json:"models,omitempty"`
	Actions          []ActionDescriptor `json:"actions,omitempty"`
	GPUs             []GpuMetrics       `json:"gpus,omitempty"`
	InferenceReady   bool               `json:"inference_ready"`
	ActiveInferences int64              `json:"active_inferences"`
	LastSeen         time.Time          `json:"last_seen"`
}

type ActionResult struct {
	ExitCode     int    `json:"exit_code"`
	Stdout       string `json:"stdout"`
	Stderr       string `json:"stderr"`
	ErrorMessage string `json:"error_message,omitempty"`
}
