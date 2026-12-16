package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
)

// instanceUnhealthyWindow 实例请求失败后的隔离窗口：窗口内不再被选中，
// 避免坏实例持续吃流量；窗口结束后自动重试，下次失败再隔离。
const instanceUnhealthyWindow = 30 * time.Second

// backendInstance 是一个推理实例的运行时状态（引擎 + 地址 + 并发信号量 + 健康度）。
type backendInstance struct {
	id           string
	cfg          config.AIBackendConfig
	sem          chan struct{}
	autoDiscover bool // models 留空且为 lmstudio/ollama/vllm/llama_cpp 时自动探测 /v1/models
	skipProbe    bool // simulated 模拟部署不监听真实端口，跳过 TCP 探活

	mu               sync.RWMutex
	status           string // ready | unhealthy
	lastErr          string
	retryAfter       time.Time
	probed           bool
	discoveredModels []string
}

func (i *backendInstance) currentModels() []string {
	i.mu.RLock()
	discovered := i.discoveredModels
	probed := i.probed
	i.mu.RUnlock()
	if i.autoDiscover {
		if len(discovered) > 0 {
			out := make([]string, len(discovered))
			copy(out, discovered)
			return out
		}
		if probed {
			return nil
		}
	}
	if len(discovered) > 0 {
		out := make([]string, len(discovered))
		copy(out, discovered)
		return out
	}
	return i.cfg.EffectiveModels()
}

// snapshot 生成上报给 Hub 的实例描述，Hub 据此展示与路由。
func (i *backendInstance) snapshot() *ailoomv1.ModelDescriptor {
	models := i.currentModels()
	engine := i.cfg.EffectiveEngine()

	i.mu.RLock()
	status := i.status
	retryAfter := i.retryAfter
	i.mu.RUnlock()
	// 隔离窗口结束后自动回到 ready，与 available() 的选择逻辑保持一致
	if status == "unhealthy" && time.Now().After(retryAfter) {
		status = "ready"
	}
	if status == "" {
		status = "ready"
	}
	primaryModel := ""
	if len(models) > 0 {
		primaryModel = models[0]
	}

	return &ailoomv1.ModelDescriptor{
		ModelId:        primaryModel,
		Backend:        engine,
		Status:         status,
		InstanceId:     i.id,
		Engine:         engine,
		Endpoint:       i.cfg.Endpoint,
		MaxConcurrency: int32(i.cfg.MaxConcurrency),
		Models:         models,
		Protocol:       protoInferenceProtocol(i.cfg.EffectiveProtocol()),
	}
}

func (i *backendInstance) available() bool {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.status == "" || i.status == "ready" || time.Now().After(i.retryAfter)
}

func (i *backendInstance) markUnhealthy(cause error) {
	i.mu.Lock()
	i.status = "unhealthy"
	i.lastErr = cause.Error()
	i.retryAfter = time.Now().Add(instanceUnhealthyWindow)
	i.mu.Unlock()
}

func (i *backendInstance) markHealthy() {
	i.mu.Lock()
	i.status = "ready"
	i.lastErr = ""
	i.retryAfter = time.Time{}
	i.mu.Unlock()
}

func protoInferenceProtocol(protocol string) ailoomv1.InferenceProtocol {
	switch protocol {
	case "triton_v2":
		return ailoomv1.InferenceProtocol_INFERENCE_PROTOCOL_TRITON_V2
	default:
		return ailoomv1.InferenceProtocol_INFERENCE_PROTOCOL_OPENAI_HTTP
	}
}

// LocalAIProxy forwards inference requests to loopback-only local AI instances
// (Ollama, vLLM, Triton, local Python worker) with per-instance concurrency and
// health isolation: 一个实例故障只影响它承载的模型。
type LocalAIProxy struct {
	nodeID     string
	mu         sync.RWMutex
	instances  []*backendInstance
	byID       map[string]*backendInstance
	byModel    map[string][]*backendInstance
	httpClient *http.Client
}

func NewLocalAIProxy(nodeID string, backends []config.AIBackendConfig) *LocalAIProxy {
	p := &LocalAIProxy{
		nodeID:    nodeID,
		instances: make([]*backendInstance, 0, len(backends)),
		byID:      make(map[string]*backendInstance, len(backends)),
		byModel:   make(map[string][]*backendInstance, len(backends)),
		httpClient: &http.Client{
			// No global timeout so long streaming responses are controlled by request context.
			Timeout: 0,
		},
	}
	for _, b := range backends {
		inst := newNodeInstance(nodeID, b)
		p.instances = append(p.instances, inst)
		p.byID[inst.id] = inst
		for _, model := range b.EffectiveModels() {
			p.byModel[model] = append(p.byModel[model], inst)
		}
	}
	return p
}

func newNodeInstance(nodeID string, b config.AIBackendConfig) *backendInstance {
	limit := b.MaxConcurrency
	if limit <= 0 {
		limit = 4
	}
	eng := strings.ToLower(strings.TrimSpace(b.Engine))
	autoDiscover := len(b.Models) == 0 && (eng == "lmstudio" || eng == "ollama" || eng == "vllm" || eng == "llama_cpp" || eng == "llamacpp")
	return &backendInstance{
		id:           b.InstanceID(nodeID),
		cfg:          b,
		sem:          make(chan struct{}, limit),
		autoDiscover: autoDiscover,
	}
}

// RefreshDiscoveredModels 在连接注册与每次心跳时对本机所有推理实例做轻量健康探活：
//   - 自动发现实例（LM Studio / Ollama / vLLM / llama.cpp 且未手写 models）：请求 GET /v1/models，
//     不可达时标为 unhealthy 并清空已发现模型；可达时标为 ready 并同步当前实际加载的模型清单；
//   - 静态配置或部署容器实例（已声明 models）：做 1s 本机回环 TCP 端口探测，进程/容器未启动时标为 unhealthy，恢复后回到 ready。
func (p *LocalAIProxy) RefreshDiscoveredModels(ctx context.Context) {
	p.mu.RLock()
	targets := make([]*backendInstance, len(p.instances))
	copy(targets, p.instances)
	p.mu.RUnlock()
	if len(targets) == 0 {
		return
	}

	probeClient := &http.Client{Timeout: 2 * time.Second}
	modelsChanged := false
	for _, inst := range targets {
		if inst.skipProbe {
			continue
		}
		if !inst.autoDiscover {
			if err := probeTCPReachable(ctx, inst.cfg.Endpoint); err != nil {
				inst.markUnhealthy(err)
			} else {
				inst.markHealthy()
			}
			continue
		}

		probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		probeURL := strings.TrimRight(inst.cfg.Endpoint, "/") + "/v1/models"
		req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, probeURL, nil)
		if err != nil {
			cancel()
			inst.markUnhealthy(err)
			inst.mu.Lock()
			inst.probed = true
			if len(inst.discoveredModels) > 0 {
				inst.discoveredModels = nil
				modelsChanged = true
			}
			inst.mu.Unlock()
			continue
		}
		resp, err := probeClient.Do(req)
		cancel()
		if err != nil {
			inst.markUnhealthy(err)
			inst.mu.Lock()
			inst.probed = true
			if len(inst.discoveredModels) > 0 {
				inst.discoveredModels = nil
				modelsChanged = true
			}
			inst.mu.Unlock()
			continue
		}
		var payload struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		statusOK := resp.StatusCode >= 200 && resp.StatusCode < 300
		models := make([]string, 0)
		if statusOK {
			if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&payload); err == nil {
				seen := make(map[string]struct{}, len(payload.Data))
				for _, m := range payload.Data {
					id := strings.TrimSpace(m.ID)
					if id == "" {
						continue
					}
					if _, dup := seen[id]; dup {
						continue
					}
					seen[id] = struct{}{}
					models = append(models, id)
				}
			}
			inst.markHealthy()
		} else {
			inst.markUnhealthy(fmt.Errorf("probe /v1/models returned HTTP %d", resp.StatusCode))
		}
		_ = resp.Body.Close()

		inst.mu.Lock()
		inst.probed = true
		if !sameStringSlice(inst.discoveredModels, models) {
			inst.discoveredModels = models
			modelsChanged = true
		}
		inst.mu.Unlock()
	}
	if !modelsChanged {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	byModel := make(map[string][]*backendInstance, len(p.instances))
	for _, inst := range p.instances {
		for _, m := range inst.currentModels() {
			byModel[m] = append(byModel[m], inst)
		}
	}
	p.byModel = byModel
}

func probeTCPReachable(ctx context.Context, rawEndpoint string) error {
	u, err := url.Parse(strings.TrimSpace(rawEndpoint))
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid endpoint %q", rawEndpoint)
	}
	hostPort := u.Host
	if _, _, err := net.SplitHostPort(hostPort); err != nil {
		if u.Scheme == "https" {
			hostPort = net.JoinHostPort(u.Hostname(), "443")
		} else {
			hostPort = net.JoinHostPort(u.Hostname(), "80")
		}
	}
	dialer := &net.Dialer{Timeout: time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return err
	}
	_ = conn.Close()
	return nil
}

func sameStringSlice(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// AddInstance 在运行时注册一个推理实例（部署成功后调用）。
// 同名实例会被替换，等价于「重新部署同一副本」。
func (p *LocalAIProxy) AddInstance(b config.AIBackendConfig) {
	p.addInstance(b, false)
}

// AddSimulatedInstance 注册无真实端口监听的 simulated 模拟部署实例（跳过 TCP 探活）。
func (p *LocalAIProxy) AddSimulatedInstance(b config.AIBackendConfig) {
	p.addInstance(b, true)
}

func (p *LocalAIProxy) addInstance(b config.AIBackendConfig, skipProbe bool) {
	inst := newNodeInstance(p.nodeID, b)
	inst.skipProbe = skipProbe
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, exists := p.byID[inst.id]; exists {
		p.removeLocked(inst.id)
	}
	p.instances = append(p.instances, inst)
	p.byID[inst.id] = inst
	for _, model := range b.EffectiveModels() {
		p.byModel[model] = append(p.byModel[model], inst)
	}
}

// RemoveInstance 注销一个推理实例（卸载成功后调用）。
func (p *LocalAIProxy) RemoveInstance(instanceID string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.removeLocked(instanceID)
}

func (p *LocalAIProxy) removeLocked(instanceID string) bool {
	inst, ok := p.byID[instanceID]
	if !ok {
		return false
	}
	delete(p.byID, instanceID)
	for i, cur := range p.instances {
		if cur == inst {
			p.instances = append(p.instances[:i], p.instances[i+1:]...)
			break
		}
	}
	for model, list := range p.byModel {
		kept := make([]*backendInstance, 0, len(list))
		for _, cur := range list {
			if cur != inst {
				kept = append(kept, cur)
			}
		}
		if len(kept) == 0 {
			delete(p.byModel, model)
			continue
		}
		p.byModel[model] = kept
	}
	return true
}

// Descriptors 返回全部实例快照，用于注册与心跳上报。
func (p *LocalAIProxy) Descriptors() []*ailoomv1.ModelDescriptor {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]*ailoomv1.ModelDescriptor, 0, len(p.instances))
	for _, inst := range p.instances {
		out = append(out, inst.snapshot())
	}
	return out
}

// pick 选择实例：Hub 指定的 instance_id 优先，其次按 model 匹配，最后退到默认实例。
func (p *LocalAIProxy) pick(instanceID, modelID string) *backendInstance {
	p.mu.RLock()
	defer p.mu.RUnlock()
	var candidates []*backendInstance
	switch {
	case instanceID != "" && p.byID[instanceID] != nil:
		candidates = []*backendInstance{p.byID[instanceID]}
	case modelID != "" && len(p.byModel[modelID]) > 0:
		candidates = p.byModel[modelID]
	default:
		candidates = p.instances
	}
	for _, inst := range candidates {
		if inst.available() {
			return inst
		}
	}
	// 全部处于隔离窗口内时仍选出第一个，让请求尽快失败并暴露真实错误。
	if len(candidates) > 0 {
		return candidates[0]
	}
	return nil
}

// instanceCount 返回当前实例数量（含运行时新增的部署实例）。
func (p *LocalAIProxy) instanceCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.instances)
}

func (p *LocalAIProxy) StreamForward(
	ctx context.Context,
	reqID string,
	start *ailoomv1.InferenceStart,
	send func(*ailoomv1.InferenceAgentFrame) error,
) {
	startedAt := time.Now()
	finishWithErr := func(errMsg string) {
		_ = send(&ailoomv1.InferenceAgentFrame{
			RequestId: reqID,
			Payload: &ailoomv1.InferenceAgentFrame_End{
				End: &ailoomv1.InferenceEnd{
					ErrorMessage: errMsg,
					DurationMs:   uint64(time.Since(startedAt).Milliseconds()),
				},
			},
		})
	}

	if p.instanceCount() == 0 {
		finishWithErr("no local AI backends configured on agent")
		return
	}

	inst := p.pick(start.GetInstanceId(), start.GetModelId())
	if inst == nil {
		finishWithErr(fmt.Sprintf("no local AI instance serves model %q", start.GetModelId()))
		return
	}

	select {
	case inst.sem <- struct{}{}:
		defer func() { <-inst.sem }()
	case <-ctx.Done():
		finishWithErr("inference cancelled while waiting for local concurrency slot")
		return
	}

	if start.GetTimeoutMs() > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(start.GetTimeoutMs())*time.Millisecond)
		defer cancel()
	}

	path := start.GetEndpointPath()
	if path == "" {
		path = "/v1/chat/completions"
	}
	targetURL := strings.TrimRight(inst.cfg.Endpoint, "/") + "/" + strings.TrimLeft(path, "/")

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(start.GetInitialBody()))
	if err != nil {
		finishWithErr(fmt.Sprintf("build local backend request: %v", err))
		return
	}
	for k, v := range start.GetHeaders() {
		if v != "" {
			httpReq.Header.Set(k, v)
		}
	}
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}

	resp, err := p.httpClient.Do(httpReq)
	if err != nil {
		// 客户端主动取消不算实例故障，避免误隔离。
		if ctx.Err() == nil {
			inst.markUnhealthy(err)
		}
		finishWithErr(fmt.Sprintf("local backend request failed: %v", err))
		return
	}
	defer resp.Body.Close()

	// 5xx 视为实例故障：标记隔离后仍把状态码回传，便于 Hub 熔断并换实例。
	if resp.StatusCode >= 500 {
		inst.markUnhealthy(fmt.Errorf("instance %s returned %d", inst.id, resp.StatusCode))
	} else {
		inst.markHealthy()
	}

	respHeaders := make(map[string]string)
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		respHeaders["Content-Type"] = ct
	}
	respHeaders["X-AILoom-Instance-ID"] = inst.id
	if err := send(&ailoomv1.InferenceAgentFrame{
		RequestId: reqID,
		Payload: &ailoomv1.InferenceAgentFrame_Header{
			Header: &ailoomv1.InferenceResponseHeader{
				StatusCode: int32(resp.StatusCode),
				Headers:    respHeaders,
			},
		},
	}); err != nil {
		return
	}

	buf := make([]byte, 4096)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			if err := send(&ailoomv1.InferenceAgentFrame{
				RequestId: reqID,
				Payload: &ailoomv1.InferenceAgentFrame_OutputChunk{
					OutputChunk: chunk,
				},
			}); err != nil {
				return
			}
		}
		if readErr == io.EOF {
			finishWithErr("")
			return
		}
		if readErr != nil {
			finishWithErr(fmt.Sprintf("read local backend stream: %v", readErr))
			return
		}
	}
}
