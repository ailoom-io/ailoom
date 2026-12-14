package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

// DeployOutcome reports how a model instance was started or stopped.
type DeployOutcome struct {
	Runtime      string // docker | k8s | simulated
	InstanceID   string
	AssignedGPUs int
	Port         int // 节点本地监听端口；Hub 用它派生推理实例地址
	Err          error
}

type engineSpec struct {
	Image    string
	InPort   int
	BaseArgs []string
}

// engineSpecs maps a declared engine to its official image and in-container port.
// Weights are always mounted read-only from the host model root, never baked into images.
var engineSpecs = map[string]engineSpec{
	"vllm":      {Image: "vllm/vllm-openai:latest", InPort: 8000},
	"ollama":    {Image: "ollama/ollama:latest", InPort: 11434},
	"triton":    {Image: "nvcr.io/nvidia/tritonserver:24.01-py3-min", InPort: 8000, BaseArgs: []string{"--model-repository=/models"}},
	"llama_cpp": {Image: "ghcr.io/ggerganov/llama.cpp:server", InPort: 8080},
	"custom":    {},
}

func normalizeEngine(engine string) string {
	switch strings.ToLower(strings.TrimSpace(engine)) {
	case "llamacpp", "llama.cpp", "llama_cpp":
		return "llama_cpp"
	default:
		return strings.ToLower(strings.TrimSpace(engine))
	}
}

// runCmdFunc 执行一条命令并返回合并输出；抽成字段便于单测注入 fake。
// stdin 为空表示不需要标准输入（kubectl apply -f - 需要传清单）。
type runCmdFunc func(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error)

func execRun(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if len(stdin) > 0 {
		cmd.Stdin = strings.NewReader(string(stdin))
	}
	return cmd.CombinedOutput()
}

// DeploySpec 是执行器的输入：选卡、SHA256 校验、端口分配、命名都已在 Deployer 内完成，
// 执行器只关心「如何把副本落地」，不再参与策略判断。
type DeploySpec struct {
	WorkloadName string // 工作负载名：docker 容器名 / k8s 资源名前缀
	ModelID      string
	Engine       string
	ReplicaIndex int
	Image        string
	InPort       int // 容器内监听端口
	HostPort     int // 本机回环映射端口（Agent 侧实例地址）
	Args         []string
	GPUs         []int // 已按授权池校验过的卡
	ModelRoot    string
}

// DeployExecutor 抽象副本落地方式：本机 Docker 容器或 K8s 工作负载。
type DeployExecutor interface {
	Kind() string
	Available(ctx context.Context) bool
	Deploy(ctx context.Context, spec DeploySpec) (instanceID string, err error)
	Remove(ctx context.Context, spec DeploySpec) error
}

// Deployer 负责「部署策略」：选卡、校验权重、分配端口、生成工作负载名，再交给执行器落地。
type Deployer struct {
	nodeID    string
	dockerCFG config.DockerConfig
	k8sCFG    config.K8sConfig
	gpuAllow  []int
	logger    *logging.Logger
	docker    DeployExecutor
	k8s       DeployExecutor
}

func NewDeployer(nodeID string, dockerCFG config.DockerConfig, k8sCFG config.K8sConfig, gpuAllow []int, logger *logging.Logger) *Deployer {
	root := modelRootOf(dockerCFG)
	return &Deployer{
		nodeID:    nodeID,
		dockerCFG: dockerCFG,
		k8sCFG:    k8sCFG,
		gpuAllow:  gpuAllow,
		logger:    logger,
		docker:    newDockerExecutor(dockerCFG, root, logger),
		k8s:       newK8sExecutor(nodeID, k8sCFG, root, logger),
	}
}

func modelRootOf(cfg config.DockerConfig) string {
	if strings.TrimSpace(cfg.ModelRoot) != "" {
		return cfg.ModelRoot
	}
	return "./models"
}

// pickExecutor 决定本次落地方式：显式开启的 K8s 优先，其次 Docker；
// 都不可用时返回 nil，由调用方降级为 simulated（保持控制面链路可跑通）。
func (d *Deployer) pickExecutor(ctx context.Context) DeployExecutor {
	if d.k8sCFG.Enabled {
		if d.k8s.Available(ctx) {
			return d.k8s
		}
		d.logger.Warnf("k8s executor enabled but cluster is unreachable, falling back to simulated")
		return nil
	}
	if d.dockerCFG.Enabled {
		if d.docker.Available(ctx) {
			return d.docker
		}
		d.logger.Warnf("docker unavailable, falling back to simulated")
	}
	return nil
}

// Deploy verifies the weight digest, enforces the authorized GPU pool, then starts
// the workload through the configured executor. When no executor is usable it
// degrades to a simulated instance so the control-plane chain still completes.
//
// replicaIndex 区分同一模型在同一节点上的多个副本：工作负载名与默认端口都带上序号，
// 否则多副本会互相覆盖。
func (d *Deployer) Deploy(ctx context.Context, modelID, engine, wantSHA string, gpus []int32, port, replicaIndex int) DeployOutcome {
	modelID = strings.TrimSpace(modelID)
	if modelID == "" {
		return DeployOutcome{Err: fmt.Errorf("model_id is required")}
	}

	requested := make([]int, 0, len(gpus))
	for _, g := range gpus {
		requested = append(requested, int(g))
	}
	selected, err := d.resolveGPUs(requested)
	if err != nil {
		return DeployOutcome{Err: err}
	}

	if err := d.verifyWeights(modelID, wantSHA); err != nil {
		return DeployOutcome{Err: err}
	}

	hostPort := port
	if hostPort <= 0 {
		hostPort = defaultHostPort(modelID, replicaIndex)
	}
	workload := d.workloadName(modelID, replicaIndex)

	exec := d.pickExecutor(ctx)
	if exec == nil {
		return DeployOutcome{Runtime: "simulated", InstanceID: "sim-" + workload, AssignedGPUs: len(selected), Port: hostPort}
	}

	spec, err := buildSpec(workload, modelID, engine, replicaIndex, hostPort, selected, d.modelRoot())
	if err != nil {
		return DeployOutcome{Err: err}
	}
	instanceID, err := exec.Deploy(ctx, spec)
	if err != nil {
		return DeployOutcome{Runtime: exec.Kind(), Err: err}
	}
	return DeployOutcome{Runtime: exec.Kind(), InstanceID: instanceID, AssignedGPUs: len(selected), Port: hostPort}
}

// Close 释放执行器持有的后台资源（如 K8s port-forward）。
func (d *Deployer) Close() {
	if k, ok := d.k8s.(*k8sExecutor); ok && k != nil {
		k.Close()
	}
}

// Unload stops and removes the workload created for a model replica.
func (d *Deployer) Unload(ctx context.Context, modelID string, replicaIndex int) DeployOutcome {
	spec := DeploySpec{
		WorkloadName: d.workloadName(modelID, replicaIndex),
		ModelID:      modelID,
		ReplicaIndex: replicaIndex,
		ModelRoot:    d.modelRoot(),
	}
	switch {
	case d.k8sCFG.Enabled && d.k8s.Available(ctx):
		if err := d.k8s.Remove(ctx, spec); err != nil {
			return DeployOutcome{Runtime: "k8s", Err: err}
		}
		return DeployOutcome{Runtime: "k8s"}
	case d.dockerCFG.Enabled && d.docker.Available(ctx):
		if err := d.docker.Remove(ctx, spec); err != nil {
			return DeployOutcome{Runtime: "docker", Err: err}
		}
		return DeployOutcome{Runtime: "docker"}
	default:
		return DeployOutcome{Runtime: "simulated"}
	}
}

// buildSpec 把 engine 声明翻译成执行器可用的镜像、端口与启动参数。
func buildSpec(workload, modelID, engine string, replicaIndex, hostPort int, selected []int, modelRoot string) (DeploySpec, error) {
	norm := normalizeEngine(engine)
	spec, ok := engineSpecs[norm]
	if !ok {
		spec = engineSpecs["custom"]
	}
	if spec.Image == "" {
		return DeploySpec{}, fmt.Errorf("engine %q has no container image mapping", engine)
	}
	args := make([]string, 0, len(spec.BaseArgs)+6)
	args = append(args, spec.BaseArgs...)
	args = append(args, engineArgs(norm, modelID, spec.InPort)...)
	return DeploySpec{
		WorkloadName: workload,
		ModelID:      modelID,
		Engine:       norm,
		ReplicaIndex: replicaIndex,
		Image:        spec.Image,
		InPort:       spec.InPort,
		HostPort:     hostPort,
		Args:         args,
		GPUs:         selected,
		ModelRoot:    modelRoot,
	}, nil
}

func (d *Deployer) modelRoot() string {
	return modelRootOf(d.dockerCFG)
}

func engineArgs(engine, modelID string, inPort int) []string {
	switch engine {
	case "vllm":
		return []string{"--model", "/models/" + modelID, "--served-model-name", modelID, "--port", fmt.Sprint(inPort)}
	case "triton", "ollama":
		return nil
	case "llama_cpp":
		return []string{"-m", "/models/" + modelID + ".gguf", "--host", "0.0.0.0", "--port", fmt.Sprint(inPort)}
	default:
		return nil
	}
}

// resolveGPUs enforces the authorized pool. Empty pool means "all physical cards".
func (d *Deployer) resolveGPUs(requested []int) ([]int, error) {
	if len(d.gpuAllow) == 0 {
		return requested, nil
	}
	allowed := make(map[int]bool, len(d.gpuAllow))
	for _, id := range d.gpuAllow {
		allowed[id] = true
	}
	if len(requested) == 0 {
		return []int{d.gpuAllow[0]}, nil
	}
	for _, id := range requested {
		if !allowed[id] {
			return nil, fmt.Errorf("GPU %d is outside the authorized pool %v", id, d.gpuAllow)
		}
	}
	return requested, nil
}

// verifyWeights enforces SHA256 when a digest is supplied. The weight file must live
// under the configured model root; paths escaping the root are rejected.
func (d *Deployer) verifyWeights(modelID, want string) error {
	if strings.TrimSpace(want) == "" {
		return nil
	}
	root := d.modelRoot()
	base, err := safeJoin(root, modelID)
	if err != nil {
		return err
	}
	candidates := []string{
		base,
		filepath.Join(base, "model.gguf"),
		filepath.Join(base, "model.bin"),
		filepath.Join(base, "model.safetensors"),
		filepath.Join(base, "model.onnx"),
		base + ".gguf",
	}
	for _, path := range candidates {
		info, statErr := os.Stat(path)
		if statErr != nil || info.IsDir() {
			continue
		}
		sum, hashErr := fileSHA256(path)
		if hashErr != nil {
			return fmt.Errorf("hash weights %s: %w", path, hashErr)
		}
		if !strings.EqualFold(sum, want) {
			return fmt.Errorf("SHA256 mismatch for %s: want %s, got %s", modelID, want, sum)
		}
		d.logger.Infof("weights verified model=%s sha256=%s", modelID, sum)
		return nil
	}
	return fmt.Errorf("weights for %s not found under %s, cannot verify SHA256", modelID, root)
}

func (d *Deployer) workloadName(modelID string, replicaIndex int) string {
	return fmt.Sprintf("ailoom-%s-%s-%08x-%d", sanitizeName(d.nodeID), sanitizeName(modelID), hashOf(modelID), replicaIndex)
}

// defaultHostPort 为副本分配稳定端口：同模型不同副本错开，避免端口冲突。
// 端口只用于本机回环，由 Hub 记录并派生实例地址，不直接对外暴露。
func defaultHostPort(modelID string, replicaIndex int) int {
	if replicaIndex < 0 {
		replicaIndex = 0
	}
	return 18000 + int((hashOf(modelID)+uint32(replicaIndex)*97)%2000)
}

func safeJoin(root, modelID string) (string, error) {
	cleanID := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(modelID)), "/")
	if cleanID == "" || strings.Contains(cleanID, "..") {
		return "", fmt.Errorf("invalid model_id %q", modelID)
	}
	full := filepath.Join(root, filepath.FromSlash(cleanID))
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	absFull, err := filepath.Abs(full)
	if err != nil {
		return "", err
	}
	if absFull != absRoot && !strings.HasPrefix(absFull, absRoot+string(os.PathSeparator)) {
		return "", fmt.Errorf("model path escapes model root: %q", modelID)
	}
	return full, nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func hashOf(s string) uint32 {
	var h uint32 = 2166136261
	for i := 0; i < len(s); i++ {
		h ^= uint32(s[i])
		h *= 16777619
	}
	return h
}

func sanitizeName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "model"
	}
	return out
}

func joinInts(in []int) string {
	parts := make([]string, len(in))
	for i, v := range in {
		parts[i] = fmt.Sprint(v)
	}
	return strings.Join(parts, ",")
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
