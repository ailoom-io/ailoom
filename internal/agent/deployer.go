package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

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
	case "lmstudio", "lm-studio", "lm_studio":
		return "lmstudio"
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
	ModelPath    string // 相对于 model_root 的实际路径（支持别名/末级目录匹配）
	Engine       string
	ReplicaIndex int
	Image        string
	InPort       int // 容器内监听端口
	HostPort     int // 本机回环映射端口（Agent 侧实例地址）
	Args         []string
	Env          map[string]string // 注入容器的环境变量（如本地命中时设置 HF_HUB_OFFLINE=1）
	GPUs         []int             // 已按授权池校验过的卡
	ModelRoot    string
}

// ReconciledWorkload 表示 Agent 重启对账时从本机 Docker 或 K8s 发现的存活受管工作负载。
type ReconciledWorkload struct {
	WorkloadName string
	InstanceID   string
	ModelID      string
	Engine       string
	ReplicaIndex int
	HostPort     int
	InPort       int
	Runtime      string
}

// DeployExecutor 抽象副本落地方式：本机 Docker 容器或 K8s 工作负载。
type DeployExecutor interface {
	Kind() string
	Available(ctx context.Context) bool
	Deploy(ctx context.Context, spec DeploySpec) (instanceID string, err error)
	Remove(ctx context.Context, spec DeploySpec) error
	Reconcile(ctx context.Context) ([]ReconciledWorkload, error)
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
		docker:    newDockerExecutor(nodeID, dockerCFG, root, logger),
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

// Deploy ensures the weights exist locally (reusing matching SHA-256 files or
// downloading from sourceURL into .part + atomic rename), enforces the authorized
// GPU pool, then starts the workload through the configured executor.
//
// replicaIndex 区分同一模型在同一节点上的多个副本：工作负载名与默认端口都带上序号，
// 否则多副本会互相覆盖。
func (d *Deployer) Deploy(ctx context.Context, modelID, sourceURL, engine, wantSHA string, gpus []int32, port, replicaIndex int) DeployOutcome {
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

	if err := d.ensureWeights(ctx, modelID, sourceURL, wantSHA); err != nil {
		return DeployOutcome{Err: err}
	}
	resolvedPath, localHit := d.resolveLocalRelPath(modelID)

	hostPort := port
	if hostPort <= 0 {
		hostPort = defaultHostPort(modelID, replicaIndex)
	}
	workload := d.workloadName(modelID, replicaIndex)

	exec := d.pickExecutor(ctx)
	if exec == nil {
		return DeployOutcome{Runtime: "simulated", InstanceID: "sim-" + workload, AssignedGPUs: len(selected), Port: hostPort}
	}

	spec, err := buildSpec(workload, modelID, resolvedPath, engine, replicaIndex, hostPort, selected, d.modelRoot(), localHit)
	if err != nil {
		return DeployOutcome{Err: err}
	}
	instanceID, err := exec.Deploy(ctx, spec)
	if err != nil {
		return DeployOutcome{Runtime: exec.Kind(), Err: err}
	}
	return DeployOutcome{Runtime: exec.Kind(), InstanceID: instanceID, AssignedGPUs: len(selected), Port: hostPort}
}

// Reconcile 在 Agent 启动时扫描本机已开启执行器中存活的受管工作负载，供推理代理恢复路由表。
func (d *Deployer) Reconcile(ctx context.Context) []ReconciledWorkload {
	var all []ReconciledWorkload
	if d.k8sCFG.Enabled && d.k8s.Available(ctx) {
		items, err := d.k8s.Reconcile(ctx)
		if err != nil {
			d.logger.Warnf("k8s workload reconcile warning: %v", err)
		} else {
			all = append(all, items...)
		}
	}
	if d.dockerCFG.Enabled && d.docker.Available(ctx) {
		items, err := d.docker.Reconcile(ctx)
		if err != nil {
			d.logger.Warnf("docker workload reconcile warning: %v", err)
		} else {
			all = append(all, items...)
		}
	}
	return all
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
func buildSpec(workload, modelID, modelPath, engine string, replicaIndex, hostPort int, selected []int, modelRoot string, localHit bool) (DeploySpec, error) {
	norm := normalizeEngine(engine)
	spec, ok := engineSpecs[norm]
	if !ok {
		spec = engineSpecs["custom"]
	}
	if spec.Image == "" {
		return DeploySpec{}, fmt.Errorf("engine %q has no container image mapping", engine)
	}
	if strings.TrimSpace(modelPath) == "" {
		modelPath = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(modelID)), "/")
	}
	args := make([]string, 0, len(spec.BaseArgs)+6)
	args = append(args, spec.BaseArgs...)
	args = append(args, engineArgs(norm, modelID, modelPath, spec.InPort)...)
	var env map[string]string
	if localHit && norm == "vllm" {
		// 命中节点本地目录时禁止 vLLM 联网重拉，避免目录名差异或网络抖动导致重复下载。
		env = map[string]string{
			"HF_HUB_OFFLINE":     "1",
			"MODELSCOPE_OFFLINE": "1",
		}
	}
	return DeploySpec{
		WorkloadName: workload,
		ModelID:      modelID,
		ModelPath:    modelPath,
		Engine:       norm,
		ReplicaIndex: replicaIndex,
		Image:        spec.Image,
		InPort:       spec.InPort,
		HostPort:     hostPort,
		Args:         args,
		Env:          env,
		GPUs:         selected,
		ModelRoot:    modelRoot,
	}, nil
}

func (d *Deployer) modelRoot() string {
	return modelRootOf(d.dockerCFG)
}

// resolveLocalRelPath 在 model_root 下查找实际存在的模型目录或文件：
// 1. 优先匹配 docker.model_aliases 显式别名；
// 2. 精确匹配 modelID（或 modelID.gguf）；
// 3. 去掉组织前缀后匹配末级目录名（如 Qwen/Qwen4-35B-A3B → Qwen4-35B-A3B）；
// 4. 顶层目录大小写不敏感匹配。
func (d *Deployer) resolveLocalRelPath(modelID string) (string, bool) {
	root := d.modelRoot()
	cleanID := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(modelID)), "/")
	if cleanID == "" {
		return "", false
	}
	checkCandidate := func(rel string) (string, bool) {
		rel = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(rel)), "/")
		if rel == "" {
			return "", false
		}
		full, err := safeJoin(root, rel)
		if err != nil {
			return "", false
		}
		if _, err := os.Stat(full); err == nil {
			return rel, true
		}
		return "", false
	}

	if d.dockerCFG.ModelAliases != nil {
		if alias, ok := d.dockerCFG.ModelAliases[modelID]; ok {
			if rel, found := checkCandidate(alias); found {
				return rel, true
			}
		}
	}
	if rel, found := checkCandidate(cleanID); found {
		return rel, true
	}
	if rel, found := checkCandidate(cleanID + ".gguf"); found {
		return rel, true
	}
	base := cleanID
	if idx := strings.LastIndex(cleanID, "/"); idx >= 0 && idx+1 < len(cleanID) {
		base = cleanID[idx+1:]
		if rel, found := checkCandidate(base); found {
			return rel, true
		}
		if rel, found := checkCandidate(base + ".gguf"); found {
			return rel, true
		}
	}
	entries, err := os.ReadDir(root)
	if err == nil {
		for _, e := range entries {
			name := e.Name()
			if strings.EqualFold(name, base) || strings.EqualFold(name, base+".gguf") || strings.EqualFold(name, cleanID) {
				return name, true
			}
		}
	}
	return cleanID, false
}

func engineArgs(engine, modelID, modelPath string, inPort int) []string {
	switch engine {
	case "vllm":
		return []string{"--model", "/models/" + modelPath, "--served-model-name", modelID, "--port", fmt.Sprint(inPort)}
	case "triton", "ollama":
		return nil
	case "llama_cpp":
		target := "/models/" + modelPath
		if !strings.HasSuffix(strings.ToLower(target), ".gguf") {
			target += ".gguf"
		}
		return []string{"-m", target, "--host", "0.0.0.0", "--port", fmt.Sprint(inPort)}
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

// ensureWeights 优先复用节点本地已有的权重文件（只要 SHA-256 匹配就免下载，支持用户手工拷贝）；
// 本地未命中且提供了 sourceURL 时，先下载到 .part 临时文件，校验 SHA-256 后再原子落盘。
func (d *Deployer) ensureWeights(ctx context.Context, modelID, sourceURL, want string) error {
	want = strings.TrimSpace(want)
	sourceURL = strings.TrimSpace(sourceURL)
	if want == "" && sourceURL == "" {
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
	var mismatchErr error
	for _, path := range candidates {
		info, statErr := os.Stat(path)
		if statErr != nil || info.IsDir() {
			continue
		}
		if want == "" {
			d.logger.Infof("weights cache hit (local) model=%s path=%s", modelID, path)
			return nil
		}
		sum, hashErr := fileSHA256(path)
		if hashErr != nil {
			return fmt.Errorf("hash weights %s: %w", path, hashErr)
		}
		if strings.EqualFold(sum, want) {
			d.logger.Infof("weights verified (local cache hit) model=%s sha256=%s", modelID, sum)
			return nil
		}
		mismatchErr = fmt.Errorf("SHA256 mismatch for %s: want %s, got %s", modelID, want, sum)
	}
	if sourceURL == "" {
		if mismatchErr != nil {
			return mismatchErr
		}
		return fmt.Errorf("weights for %s not found under %s, cannot verify SHA256", modelID, root)
	}
	return d.downloadWeight(ctx, modelID, base, sourceURL, want)
}

// normalizeModelDownloadURL 将常见的 HuggingFace / HF-Mirror / ModelScope 网页链接自动转为直链。
func normalizeModelDownloadURL(raw string) string {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case strings.Contains(host, "huggingface.co") || strings.Contains(host, "hf-mirror.com"):
		u.Path = strings.Replace(u.Path, "/blob/", "/resolve/", 1)
		return u.String()
	case strings.Contains(host, "modelscope.cn"):
		u.Path = strings.Replace(u.Path, "/file/view/", "/resolve/", 1)
		return u.String()
	default:
		return raw
	}
}

func (d *Deployer) downloadWeight(ctx context.Context, modelID, basePath, sourceURL, wantSHA string) error {
	dlURL := normalizeModelDownloadURL(sourceURL)
	destPath := basePath
	if u, err := url.Parse(dlURL); err == nil {
		ext := strings.ToLower(filepath.Ext(u.Path))
		if (ext == ".gguf" || ext == ".onnx" || ext == ".safetensors" || ext == ".bin") && !strings.HasSuffix(strings.ToLower(destPath), ext) {
			destPath += ext
		}
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return fmt.Errorf("prepare model dir: %w", err)
	}
	partPath := destPath + ".part"
	_ = os.Remove(partPath)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
	if err != nil {
		return fmt.Errorf("build download request: %w", err)
	}
	d.logger.Infof("downloading weights model=%s url=%s -> %s", modelID, dlURL, destPath)
	client := &http.Client{Timeout: 0, Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("download weights %s: %w", dlURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("download weights %s: HTTP %d", dlURL, resp.StatusCode)
	}

	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return fmt.Errorf("create temp weight file: %w", err)
	}
	hasher := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(f, hasher), resp.Body)
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		_ = os.Remove(partPath)
		if copyErr != nil {
			return fmt.Errorf("write weight file: %w", copyErr)
		}
		return fmt.Errorf("close weight file: %w", closeErr)
	}
	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(partPath)
		return fmt.Errorf("downloaded SHA256 mismatch for %s: want %s, got %s", modelID, wantSHA, gotSHA)
	}
	if err := os.Rename(partPath, destPath); err != nil {
		_ = os.Remove(partPath)
		return fmt.Errorf("finalize weight file: %w", err)
	}
	d.logger.Infof("weights downloaded & verified model=%s sha256=%s path=%s", modelID, gotSHA, destPath)
	return nil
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
