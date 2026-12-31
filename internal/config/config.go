package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/ailoom-io/ailoom/pkg/security"
	"github.com/ailoom-io/ailoom/pkg/telemetry"
)

// UpstreamConfig configures an external third-party OpenAI-compatible API provider
// exposed through Hub's unified /v1/* gateway alongside local edge nodes.
type UpstreamConfig struct {
	Name    string   `json:"name"`
	BaseURL string   `json:"base_url"` // e.g. "https://api.deepseek.com"
	APIKey  string   `json:"api_key,omitempty"`
	Models  []string `json:"models"`
}

type AuthConfig struct {
	APIKeys       []string `json:"api_keys,omitempty"`
	AdminUsername string   `json:"admin_username,omitempty"`
	AdminPassword string   `json:"admin_password,omitempty"`
}

type HubConfig struct {
	GRPCListenAddr       string `json:"grpc_listen_addr"`
	HTTPListenAddr       string `json:"http_listen_addr"`
	AdminListenAddr      string `json:"admin_listen_addr,omitempty"` // 可选：配置后将 Web 管理台与 /api/v1/* 独立到该端口，http_listen_addr 仅暴露 /v1/* 推理出口
	PublicHTTPURL        string `json:"public_http_url,omitempty"`   // 可选：前置 Nginx/反向代理对外暴露的 HTTP(S) 基址（如 https://ai.example.com），用于控制台展示与 join 命令
	PublicGRPCAddr       string `json:"public_grpc_addr,omitempty"`  // 可选：节点直连 Hub gRPC 隧道的对外地址（如 1.2.3.4:9443），用于控制台展示与 join 自动配置
	HeartbeatIntervalSec int    `json:"heartbeat_interval_sec"`
	DeploymentTimeoutSec int    `json:"deployment_timeout_sec,omitempty"` // 等待节点部署回执的超时
	CircuitBreakerSec    int    `json:"circuit_breaker_sec,omitempty"`    // 节点路由失败后的熔断窗口
	LatencySLAMs         *int   `json:"latency_sla_ms,omitempty"`         // 推理首字延迟（TTFT）P95 告警阈值（ms），默认 5000，设 0 关闭
	// 边端溢出：edge 节点平均 GPU 利用率达到阈值时，其候选被排到 cloud 之后（降权而非剔除），
	// 让边端算力吃满后自动把峰值流量让给云端。
	EdgeOverflowEnabled     *bool            `json:"edge_overflow_enabled,omitempty"`      // 默认 true
	EdgeOverflowUtilPercent int              `json:"edge_overflow_util_percent,omitempty"` // 默认 80
	LogFile                 string           `json:"log_file,omitempty"`
	DBFile                  string           `json:"db_file,omitempty"`    // 默认 data/ailoom.db（嵌入式 SQLite，WAL 模式）
	StateFile               string           `json:"state_file,omitempty"` // 旧版 JSON 状态文件；首次启动存在时自动无损迁入 db_file
	Timezone                string           `json:"timezone,omitempty"`   // 统计与配额切分时区（IANA 名称如 "Asia/Shanghai"、"UTC"，留空或 "Local" 表示跟随 Hub 宿主机本地时区）
	AlertWebhookURL         string           `json:"alert_webhook_url,omitempty"` // 告警外发 Webhook（支持飞书/钉钉/企业微信/Slack/通用 HTTP）
	TLS                     security.Config  `json:"tls"`
	Auth                    AuthConfig       `json:"auth,omitempty"`
	Upstreams               []UpstreamConfig `json:"upstreams,omitempty"`
}

// AIBackendConfig 描述 Agent 上的一个推理实例：引擎 + 地址 + 承载模型。
// 一个 Agent 可以声明多个实例，Hub 侧按实例粒度展示、路由与熔断。
type AIBackendConfig struct {
	Name           string   `json:"name"`               // 实例名，节点内唯一
	Engine         string   `json:"engine,omitempty"`   // vllm | ollama | triton | llama_cpp | custom
	Protocol       string   `json:"protocol,omitempty"` // openai_http | triton_v2
	Endpoint       string   `json:"endpoint"`
	Models         []string `json:"models,omitempty"` // 承载模型；为空时回落为 name（单模型旧配置）
	MaxConcurrency int      `json:"max_concurrency"`
}

// InstanceID 生成节点内唯一的实例标识，Hub 用它做实例级路由与熔断键。
func (b AIBackendConfig) InstanceID(nodeID string) string {
	return nodeID + "/" + b.Name
}

// EffectiveEngine 返回实例引擎；未声明时按 custom 处理。
func (b AIBackendConfig) EffectiveEngine() string {
	if engine := strings.TrimSpace(b.Engine); engine != "" {
		return engine
	}
	return "custom"
}

// EffectiveProtocol 返回实例接口协议；未声明时按 openai_http 处理。
func (b AIBackendConfig) EffectiveProtocol() string {
	if p := strings.TrimSpace(b.Protocol); p != "" {
		return p
	}
	return "openai_http"
}

// EffectiveModels 返回实例承载的模型列表（去重）；未声明时回落为实例名。
func (b AIBackendConfig) EffectiveModels() []string {
	seen := make(map[string]struct{}, len(b.Models))
	out := make([]string, 0, len(b.Models))
	for _, m := range b.Models {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		out = append(out, m)
	}
	if len(out) == 0 {
		out = append(out, b.Name)
	}
	return out
}

type ParamRule struct {
	Pattern  string `json:"pattern"`
	Required bool   `json:"required"`
}

type ActionConfig struct {
	Name           string               `json:"name"`
	Description    string               `json:"description"`
	Command        []string             `json:"command"`
	Params         map[string]ParamRule `json:"params,omitempty"`
	TimeoutSec     int                  `json:"timeout_sec"`
	MaxOutputBytes int                  `json:"max_output_bytes"`
}

// DockerConfig configures the Agent-side container runner used for model deploy/unload.
type DockerConfig struct {
	Enabled      bool              `json:"enabled"`
	ModelRoot    string            `json:"model_root,omitempty"`    // 权重根目录，容器内统一挂载为 /models
	Network      string            `json:"network,omitempty"`       // docker --network，默认 bridge
	ModelAliases map[string]string `json:"model_aliases,omitempty"` // 模型 ID → 本地 model_root 下实际目录/文件名映射
}

// K8sConfig configures the optional Kubernetes executor.
// 一期只支持「Pod 钉在 Agent 所在节点」的单机集群形态：模型目录用 hostPath 挂载，
// 端口用 kubectl port-forward 映射到 127.0.0.1，实例地址仍是回环地址。
type K8sConfig struct {
	Enabled           bool   `json:"enabled"`
	Kubeconfig        string `json:"kubeconfig,omitempty"`          // 空则用 KUBECONFIG / ~/.kube/config
	Context           string `json:"context,omitempty"`             // kubectl --context
	Namespace         string `json:"namespace,omitempty"`           // 默认 ailoom
	ModelHostPath     string `json:"model_host_path,omitempty"`     // 节点上模型目录（hostPath），默认取 docker.model_root
	RuntimeClass      string `json:"runtime_class,omitempty"`       // 如 nvidia
	ImagePullPolicy   string `json:"image_pull_policy,omitempty"`   // 默认 IfNotPresent
	RolloutTimeoutSec int    `json:"rollout_timeout_sec,omitempty"` // 等 rollout 完成的超时，默认 300
}

type AgentConfig struct {
	NodeID       string            `json:"node_id"`
	HubAddr      string            `json:"hub_addr"`
	LogFile      string            `json:"log_file,omitempty"`
	Role         string            `json:"role,omitempty"`         // edge | cloud，空值按 edge
	Capabilities []string          `json:"capabilities,omitempty"` // infer | deploy | actions
	GPUAllow     []int             `json:"gpu_allow,omitempty"`    // 授权卡池，空表示全部卡
	Labels       map[string]string `json:"labels,omitempty"`
	TLS          security.Config   `json:"tls"`
	Telemetry    telemetry.Config  `json:"telemetry,omitempty"`
	Docker       DockerConfig      `json:"docker,omitempty"`
	K8s          K8sConfig         `json:"k8s,omitempty"`
	AIBackends    []AIBackendConfig `json:"ai_backends,omitempty"`
	ActionPresets []string          `json:"action_presets,omitempty"` // lmstudio | ollama | nvidia | docker | k8s
	Actions       []ActionConfig    `json:"actions,omitempty"`
}

// EffectiveActions 返回展开 action_presets 并合并自定义 actions 后的最终动作列表。
func (c *AgentConfig) EffectiveActions() ([]ActionConfig, error) {
	return ExpandActionPresets(c.ActionPresets, c.Actions)
}

func LoadHubConfig(path string) (*HubConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read hub config: %w", err)
	}
	var cfg HubConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse hub config: %w", err)
	}
	if cfg.GRPCListenAddr == "" {
		cfg.GRPCListenAddr = "0.0.0.0:9443"
	}
	if cfg.HTTPListenAddr == "" {
		cfg.HTTPListenAddr = "0.0.0.0:9800"
	}
	if cfg.HeartbeatIntervalSec <= 0 {
		cfg.HeartbeatIntervalSec = 15
	}
	if cfg.DeploymentTimeoutSec <= 0 {
		cfg.DeploymentTimeoutSec = 300
	}
	if cfg.CircuitBreakerSec <= 0 {
		cfg.CircuitBreakerSec = 60
	}
	if cfg.EdgeOverflowUtilPercent <= 0 {
		cfg.EdgeOverflowUtilPercent = 80
	}
	if cfg.EdgeOverflowEnabled == nil {
		enabled := true
		cfg.EdgeOverflowEnabled = &enabled
	}
	if cfg.DBFile == "" {
		cfg.DBFile = "data/ailoom.db"
	}
	if cfg.StateFile == "" {
		cfg.StateFile = "data/hub-state.json"
	}
	if _, err := cfg.EffectiveLocation(); err != nil {
		return nil, fmt.Errorf("hub config: %w", err)
	}
	return &cfg, nil
}

// EffectiveLocation 返回 Hub 统计与配额切分使用的时区。
// 留空或 "Local" 表示跟随 Hub 宿主机本地时区；否则按 IANA 时区名称解析（如 "Asia/Shanghai"、"UTC"）。
func (c *HubConfig) EffectiveLocation() (*time.Location, error) {
	tz := strings.TrimSpace(c.Timezone)
	if tz == "" || strings.EqualFold(tz, "local") {
		return time.Local, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", c.Timezone, err)
	}
	return loc, nil
}

// EffectiveLatencySLAMs 返回推理 TTFT P95 告警阈值（毫秒）；<=0 表示关闭该告警。
func (c *HubConfig) EffectiveLatencySLAMs() int64 {
	if c.LatencySLAMs == nil {
		return 5000
	}
	if *c.LatencySLAMs <= 0 {
		return 0
	}
	return int64(*c.LatencySLAMs)
}

// EdgeOverflowUtil 返回边端溢出降权阈值（百分比）；<=0 表示关闭溢出降权。
// 未显式关闭时返回默认阈值，因此零值 HubConfig 也保持安全行为。
func (c *HubConfig) EdgeOverflowUtil() float64 {
	if c.EdgeOverflowEnabled != nil && !*c.EdgeOverflowEnabled {
		return 0
	}
	if c.EdgeOverflowUtilPercent <= 0 {
		return 80
	}
	return float64(c.EdgeOverflowUtilPercent)
}

func LoadAgentConfig(path string) (*AgentConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read agent config: %w", err)
	}
	var cfg AgentConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse agent config: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *AgentConfig) Validate() error {
	if c.NodeID == "" {
		return fmt.Errorf("agent config: node_id is required")
	}
	if c.HubAddr == "" {
		return fmt.Errorf("agent config: hub_addr is required")
	}
	switch c.Role {
	case "", "edge", "cloud":
	default:
		return fmt.Errorf("agent config: role must be \"edge\" or \"cloud\", got %q", c.Role)
	}
	for _, capability := range c.Capabilities {
		switch capability {
		case "infer", "deploy", "actions":
		default:
			return fmt.Errorf("agent config: unknown capability %q (infer|deploy|actions)", capability)
		}
	}
	for _, id := range c.GPUAllow {
		if id < 0 {
			return fmt.Errorf("agent config: gpu_allow must be non-negative, got %d", id)
		}
	}

	seenBackends := make(map[string]struct{}, len(c.AIBackends))
	for _, b := range c.AIBackends {
		if b.Name == "" {
			return fmt.Errorf("agent config: ai_backend name is required")
		}
		if _, dup := seenBackends[b.Name]; dup {
			return fmt.Errorf("agent config: duplicate ai_backend name %q", b.Name)
		}
		seenBackends[b.Name] = struct{}{}
		switch b.Engine {
		case "", "vllm", "ollama", "triton", "llama_cpp", "llamacpp", "lmstudio", "custom":
		default:
			return fmt.Errorf("agent config: ai_backend %q unknown engine %q (vllm|ollama|triton|llama_cpp|lmstudio|custom)", b.Name, b.Engine)
		}
		switch b.Protocol {
		case "", "openai_http", "triton_v2":
		default:
			return fmt.Errorf("agent config: ai_backend %q unknown protocol %q (openai_http|triton_v2)", b.Name, b.Protocol)
		}
		for _, m := range b.Models {
			if strings.TrimSpace(m) == "" {
				return fmt.Errorf("agent config: ai_backend %q declares an empty model name", b.Name)
			}
		}
		if err := validateLoopbackEndpoint(b.Endpoint); err != nil {
			return fmt.Errorf("agent config: ai_backend %q: %w", b.Name, err)
		}
	}

	if _, err := ExpandActionPresets(c.ActionPresets, nil); err != nil {
		return err
	}

	seenActions := make(map[string]struct{}, len(c.Actions))
	for _, a := range c.Actions {
		if a.Name == "" {
			return fmt.Errorf("agent config: action name is required")
		}
		if _, dup := seenActions[a.Name]; dup {
			return fmt.Errorf("agent config: duplicate action %q", a.Name)
		}
		seenActions[a.Name] = struct{}{}
		if len(a.Command) == 0 || a.Command[0] == "" {
			return fmt.Errorf("agent config: action %q must define a non-empty command array", a.Name)
		}
		for paramName, rule := range a.Params {
			if rule.Pattern != "" {
				if _, err := regexp.Compile(rule.Pattern); err != nil {
					return fmt.Errorf("agent config: action %q param %q invalid regex: %w", a.Name, paramName, err)
				}
			}
		}
	}
	return nil
}

// validateLoopbackEndpoint ensures local AI backends bind only to loopback by default,
// preventing SSRF into arbitrary LAN hosts through the agent.
func validateLoopbackEndpoint(rawURL string) error {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid endpoint %q", rawURL)
	}
	host := u.Hostname()
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("endpoint %q must point to a loopback address (127.0.0.1, ::1, or localhost)", rawURL)
	}
	return nil
}
