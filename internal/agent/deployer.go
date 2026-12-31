package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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

	rtMu     sync.Mutex
	runtimes map[string]string // workload -> "lmstudio" | "ollama" | "docker" | "k8s"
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
		runtimes:  make(map[string]string),
	}
}

func (d *Deployer) setWorkloadRuntime(workload, rt string) {
	d.rtMu.Lock()
	d.runtimes[workload] = rt
	d.rtMu.Unlock()
}

func (d *Deployer) popWorkloadRuntime(workload string) string {
	d.rtMu.Lock()
	rt := d.runtimes[workload]
	delete(d.runtimes, workload)
	d.rtMu.Unlock()
	return rt
}

func modelRootOf(cfg config.DockerConfig) string {
	if strings.TrimSpace(cfg.ModelRoot) != "" {
		return cfg.ModelRoot
	}
	return "./models"
}

// ProgressFunc reports deployment/download progress back to Hub.
type ProgressFunc func(stage string, percent float32, message string)

// pickExecutor 决定本次落地方式：显式开启的 K8s 优先，其次 Docker；
// 显式开启但守护进程不可达时直接报错（不再静默伪装成 simulated）；
// 两者均未开启时返回 nil，走无容器测试环境的 simulated 路径。
func (d *Deployer) pickExecutor(ctx context.Context) (DeployExecutor, error) {
	if d.k8sCFG.Enabled {
		if d.k8s.Available(ctx) {
			return d.k8s, nil
		}
		return nil, fmt.Errorf("k8s executor is enabled in agent.json but cluster is unreachable")
	}
	if d.dockerCFG.Enabled {
		if d.docker.Available(ctx) {
			return d.docker, nil
		}
		return nil, fmt.Errorf("docker is enabled in agent.json but Docker daemon is unreachable (start Docker Desktop / dockerd or disable docker.enabled)")
	}
	return nil, nil
}

// Deploy ensures the weights exist locally (reusing matching SHA-256 files or
// downloading from sourceURL into .part with HTTP Range resume + atomic rename), enforces the authorized
// GPU pool, then starts the workload through the configured executor.
func (d *Deployer) Deploy(ctx context.Context, modelID, sourceURL, engine, wantSHA string, gpus []int32, port, replicaIndex int, onProgress ...ProgressFunc) DeployOutcome {
	var progress ProgressFunc
	if len(onProgress) > 0 {
		progress = onProgress[0]
	}
	report := func(stage string, pct float32, msg string) {
		if progress != nil {
			progress(stage, pct, msg)
		}
	}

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

	destPath, err := d.ensureWeights(ctx, modelID, sourceURL, wantSHA, report)
	if err != nil {
		return DeployOutcome{Err: err}
	}
	resolvedPath, localHit := d.resolveLocalRelPath(modelID)

	hostPort := port
	if hostPort <= 0 {
		hostPort = defaultHostPort(modelID, replicaIndex)
	}
	workload := d.workloadName(modelID, replicaIndex)
	normEngine := normalizeEngine(engine)

	// LM Studio 为本机原生推理引擎，不走 Docker 容器；权重就绪后自动导入（硬链接优先，跨盘回退拷贝）并加载。
	if normEngine == "lmstudio" {
		return d.deployLMStudio(ctx, workload, modelID, destPath, resolvedPath, len(selected), report)
	}

	// 本机未启用 Docker/K8s 但安装了原生 ollama CLI 时，直接通过 Modelfile 导入并服务。
	if normEngine == "ollama" && !d.k8sCFG.Enabled && !d.dockerCFG.Enabled {
		if _, lookErr := exec.LookPath("ollama"); lookErr == nil {
			return d.deployLocalOllama(ctx, workload, modelID, destPath, len(selected), report)
		}
	}

	execRunner, pickErr := d.pickExecutor(ctx)
	if pickErr != nil {
		return DeployOutcome{Err: pickErr}
	}
	if execRunner == nil {
		report("ready", 100, "simulated runtime ready")
		return DeployOutcome{Runtime: "simulated", InstanceID: "sim-" + workload, AssignedGPUs: len(selected), Port: hostPort}
	}

	report("starting", 99, fmt.Sprintf("starting %s workload (%s)...", normEngine, execRunner.Kind()))
	spec, err := buildSpec(workload, modelID, resolvedPath, engine, replicaIndex, hostPort, selected, d.modelRoot(), localHit)
	if err != nil {
		return DeployOutcome{Err: err}
	}
	instanceID, err := execRunner.Deploy(ctx, spec)
	if err != nil {
		return DeployOutcome{Runtime: execRunner.Kind(), Err: err}
	}
	report("ready", 100, "running")
	return DeployOutcome{Runtime: execRunner.Kind(), InstanceID: instanceID, AssignedGPUs: len(selected), Port: hostPort}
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
	workload := d.workloadName(modelID, replicaIndex)
	spec := DeploySpec{
		WorkloadName: workload,
		ModelID:      modelID,
		ReplicaIndex: replicaIndex,
		ModelRoot:    d.modelRoot(),
	}
	rt := d.popWorkloadRuntime(workload)
	if rt == "lmstudio" {
		if _, err := exec.LookPath("lms"); err == nil {
			out, runErr := execRun(ctx, nil, "lms", "unload", modelID)
			if runErr != nil {
				userRepo := "ailoom/" + sanitizeName(modelID)
				if key := findLMStudioModelKey(ctx, userRepo, modelID, ""); key != "" {
					_, runErr = execRun(ctx, nil, "lms", "unload", key)
				}
			}
			if runErr != nil {
				d.logger.Warnf("lms unload %q warning: %v (%s)", modelID, runErr, truncate(string(out), 160))
			} else {
				d.logger.Infof("unloaded model=%s from LM Studio (VRAM released)", modelID)
			}
		}
		return DeployOutcome{Runtime: "lmstudio"}
	}
	if rt == "ollama" {
		if _, err := exec.LookPath("ollama"); err == nil {
			if out, runErr := execRun(ctx, nil, "ollama", "stop", modelID); runErr != nil {
				d.logger.Warnf("ollama stop %q warning: %v (%s)", modelID, runErr, truncate(string(out), 160))
			} else {
				d.logger.Infof("stopped model=%s in Ollama (VRAM released)", modelID)
			}
		}
		return DeployOutcome{Runtime: "ollama"}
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
// 本地未命中且提供了 sourceURL 时，支持 HTTP Range 断点续传到 .part 临时文件，校验 SHA-256 后再原子落盘。
func (d *Deployer) ensureWeights(ctx context.Context, modelID, sourceURL, want string, report ProgressFunc) (string, error) {
	want = strings.TrimSpace(want)
	sourceURL = strings.TrimSpace(sourceURL)
	if want == "" && sourceURL == "" {
		return "", nil
	}
	root := d.modelRoot()
	base, err := safeJoin(root, modelID)
	if err != nil {
		return "", err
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
			if report != nil {
				report("verified", 95, "reused local weights")
			}
			return path, nil
		}
		if report != nil {
			report("verifying", 90, "verifying local weights SHA-256...")
		}
		sum, hashErr := fileSHA256(path)
		if hashErr != nil {
			return "", fmt.Errorf("hash weights %s: %w", path, hashErr)
		}
		if strings.EqualFold(sum, want) {
			d.logger.Infof("weights verified (local cache hit) model=%s sha256=%s", modelID, sum)
			if report != nil {
				report("verified", 95, "reused verified local weights")
			}
			return path, nil
		}
		mismatchErr = fmt.Errorf("SHA256 mismatch for %s: want %s, got %s", modelID, want, sum)
	}
	if sourceURL == "" {
		if mismatchErr != nil {
			return "", mismatchErr
		}
		return "", fmt.Errorf("weights for %s not found under %s, cannot verify SHA256", modelID, root)
	}
	return d.downloadWeight(ctx, modelID, base, sourceURL, want, report)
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

func (d *Deployer) downloadWeight(ctx context.Context, modelID, basePath, sourceURL, wantSHA string, report ProgressFunc) (string, error) {
	dlURL := normalizeModelDownloadURL(sourceURL)
	destPath := basePath
	if u, err := url.Parse(dlURL); err == nil {
		ext := strings.ToLower(filepath.Ext(u.Path))
		if (ext == ".gguf" || ext == ".onnx" || ext == ".safetensors" || ext == ".bin") && !strings.HasSuffix(strings.ToLower(destPath), ext) {
			destPath += ext
		}
	}
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return "", fmt.Errorf("prepare model dir: %w", err)
	}
	partPath := destPath + ".part"

	var existingSize int64
	if st, err := os.Stat(partPath); err == nil && !st.IsDir() && st.Size() > 0 {
		existingSize = st.Size()
	}

	client := &http.Client{Timeout: 0, Transport: &http.Transport{ResponseHeaderTimeout: 30 * time.Second}}
	doRequest := func(offset int64) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, dlURL, nil)
		if err != nil {
			return nil, fmt.Errorf("build download request: %w", err)
		}
		if offset > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		}
		return client.Do(req)
	}

	resp, err := doRequest(existingSize)
	if err != nil {
		return "", fmt.Errorf("download weights %s: %w", dlURL, err)
	}

	// 若 .part 已完整或超出远端长度（HTTP 416），先校验是否已完整下载；否则清空重下。
	if existingSize > 0 && resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
		_ = resp.Body.Close()
		if wantSHA != "" {
			if sum, herr := fileSHA256(partPath); herr == nil && strings.EqualFold(sum, wantSHA) {
				if err := os.Rename(partPath, destPath); err == nil {
					d.logger.Infof("finalized completed partial weights model=%s sha256=%s path=%s", modelID, sum, destPath)
					return destPath, nil
				}
			}
		}
		existingSize = 0
		_ = os.Remove(partPath)
		resp, err = doRequest(0)
		if err != nil {
			return "", fmt.Errorf("download weights %s: %w", dlURL, err)
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("download weights %s: HTTP %d", dlURL, resp.StatusCode)
	}

	resumed := existingSize > 0 && resp.StatusCode == http.StatusPartialContent
	openFlags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if resumed {
		openFlags = os.O_WRONLY | os.O_APPEND
		d.logger.Infof("resuming weights download model=%s from %s url=%s -> %s", modelID, formatBytesHuman(existingSize), dlURL, destPath)
	} else {
		existingSize = 0
		d.logger.Infof("downloading weights model=%s url=%s -> %s", modelID, dlURL, destPath)
	}

	var totalSize int64
	if resp.ContentLength > 0 {
		totalSize = existingSize + resp.ContentLength
	}

	f, err := os.OpenFile(partPath, openFlags, 0600)
	if err != nil {
		return "", fmt.Errorf("open temp weight file: %w", err)
	}

	startAt := time.Now()
	lastReport := time.Time{}
	downloaded := existingSize
	sessionBytes := int64(0)
	buf := make([]byte, 256*1024)

	emitProgress := func(force bool) {
		if report == nil {
			return
		}
		now := time.Now()
		if !force && now.Sub(lastReport) < time.Second {
			return
		}
		lastReport = now
		elapsed := now.Sub(startAt).Seconds()
		var speed float64
		if elapsed > 0.2 {
			speed = float64(sessionBytes) / elapsed
		}
		var pct float32
		var msg string
		if totalSize > 0 {
			pct = float32(float64(downloaded) * 95.0 / float64(totalSize))
			if pct > 95 {
				pct = 95
			}
			msg = fmt.Sprintf("%s / %s (%.1f%%) · %s/s", formatBytesHuman(downloaded), formatBytesHuman(totalSize), float64(downloaded)*100/float64(totalSize), formatBytesHuman(int64(speed)))
		} else {
			msg = fmt.Sprintf("%s · %s/s", formatBytesHuman(downloaded), formatBytesHuman(int64(speed)))
		}
		if resumed && sessionBytes == 0 {
			msg = "resuming · " + msg
		}
		report("downloading", pct, msg)
	}
	emitProgress(true)

	var copyErr error
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			wn, werr := f.Write(buf[:n])
			downloaded += int64(wn)
			sessionBytes += int64(wn)
			if werr != nil {
				copyErr = werr
				break
			}
			emitProgress(false)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			copyErr = rerr
			break
		}
	}
	closeErr := f.Close()
	if copyErr != nil || closeErr != nil {
		// 中断/断网时保留 .part 文件，下次部署自动断点续传
		if copyErr != nil {
			return "", fmt.Errorf("download interrupted at %s (partial file preserved for resume): %w", formatBytesHuman(downloaded), copyErr)
		}
		return "", fmt.Errorf("close weight file: %w", closeErr)
	}
	emitProgress(true)

	if report != nil {
		report("verifying", 97, "verifying SHA-256...")
	}
	gotSHA, hashErr := fileSHA256(partPath)
	if hashErr != nil {
		return "", fmt.Errorf("hash downloaded weight file: %w", hashErr)
	}
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(partPath)
		return "", fmt.Errorf("downloaded SHA256 mismatch for %s: want %s, got %s", modelID, wantSHA, gotSHA)
	}
	if err := os.Rename(partPath, destPath); err != nil {
		return "", fmt.Errorf("finalize weight file: %w", err)
	}
	d.logger.Infof("weights downloaded & verified model=%s sha256=%s path=%s", modelID, gotSHA, destPath)
	return destPath, nil
}

func formatBytesHuman(b int64) string {
	if b < 0 {
		b = 0
	}
	const (
		kb = 1024.0
		mb = 1024.0 * 1024.0
		gb = 1024.0 * 1024.0 * 1024.0
	)
	fb := float64(b)
	switch {
	case fb >= gb:
		return fmt.Sprintf("%.2f GB", fb/gb)
	case fb >= mb:
		return fmt.Sprintf("%.1f MB", fb/mb)
	case fb >= kb:
		return fmt.Sprintf("%.1f KB", fb/kb)
	default:
		return fmt.Sprintf("%d B", b)
	}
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

// findLMStudioModelKey queries `lms ls --json` to resolve the exact modelKey LM Studio assigned
// (LM Studio normalizes GGUF filenames by stripping quantization suffixes like -Q4_K_M).
func findLMStudioModelKey(ctx context.Context, userRepo, modelID, fileName string) string {
	out, err := execRun(ctx, nil, "lms", "ls", "--json")
	if err != nil {
		return ""
	}
	var items []struct {
		ModelKey string `json:"modelKey"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(out, &items); err != nil {
		return ""
	}
	repoPrefix := strings.ToLower(strings.TrimRight(userRepo, "/") + "/")
	wantFile := strings.ToLower(strings.TrimSpace(fileName))
	wantID := strings.ToLower(strings.TrimSpace(modelID))
	for _, it := range items {
		if strings.EqualFold(it.ModelKey, modelID) {
			return it.ModelKey
		}
		p := strings.ToLower(filepath.ToSlash(it.Path))
		if repoPrefix != "/" && strings.HasPrefix(p, repoPrefix) {
			return it.ModelKey
		}
		if wantFile != "" && strings.HasSuffix(p, "/"+wantFile) {
			return it.ModelKey
		}
		if wantID != "" && strings.Contains(p, "/"+wantID+"/") {
			return it.ModelKey
		}
	}
	return ""
}

// deployLMStudio closes the full local loop for LM Studio:
// ensure server -> lookup modelKey in `lms ls --json` -> if missing, auto `lms import` (--hard-link, fallback --copy) -> lms load --identifier.
func (d *Deployer) deployLMStudio(ctx context.Context, workload, modelID, destPath, resolvedPath string, gpuCount int, report ProgressFunc) DeployOutcome {
	if _, lookErr := exec.LookPath("lms"); lookErr != nil {
		return DeployOutcome{
			Runtime: "lmstudio",
			Err:     fmt.Errorf("lms CLI not found in PATH; install LM Studio CLI (`lms`) to deploy engine=lmstudio"),
		}
	}
	report("starting", 98, "ensuring LM Studio server is running...")
	_, _ = execRun(ctx, nil, "lms", "server", "start")

	filePath := destPath
	if filePath == "" && resolvedPath != "" {
		filePath = filepath.Join(d.modelRoot(), resolvedPath)
	}
	userRepo := "ailoom/" + sanitizeName(modelID)
	fileName := filepath.Base(filePath)

	tryLoad := func(key string) ([]byte, error) {
		return execRun(ctx, nil, "lms", "load", key, "--identifier", modelID, "--yes")
	}

	// 1. 先查 LM Studio 模型库中是否已有匹配模型，避免重复 import。
	if existingKey := findLMStudioModelKey(ctx, userRepo, modelID, fileName); existingKey != "" {
		report("starting", 99, fmt.Sprintf("loading %s in LM Studio...", existingKey))
		if loadOut, err := tryLoad(existingKey); err == nil {
			d.setWorkloadRuntime(workload, "lmstudio")
			report("ready", 100, "loaded in LM Studio")
			return DeployOutcome{Runtime: "lmstudio", InstanceID: workload, AssignedGPUs: gpuCount, Port: 1234}
		} else {
			return DeployOutcome{
				Runtime: "lmstudio",
				Err:     fmt.Errorf("lms load %q failed: %s", existingKey, truncate(string(loadOut), 240)),
			}
		}
	}

	// 2. 尚未导入：自动导入本地已下载/校验好的权重文件。
	absPath, absErr := filepath.Abs(filePath)
	if absErr != nil || absPath == "" {
		return DeployOutcome{Runtime: "lmstudio", Err: fmt.Errorf("cannot resolve local weight path for %q", modelID)}
	}
	if _, statErr := os.Stat(absPath); statErr != nil {
		return DeployOutcome{Runtime: "lmstudio", Err: fmt.Errorf("weight file not found at %s: %w", absPath, statErr)}
	}

	report("importing", 98, "importing GGUF into LM Studio library...")
	d.logger.Infof("importing weights into LM Studio model=%s repo=%s path=%s", modelID, userRepo, absPath)
	impOut, impErr := execRun(ctx, nil, "lms", "import", "-y", "--hard-link", "--user-repo", userRepo, absPath)
	if impErr != nil {
		// 跨盘符（如 D: -> C:）不支持硬链接，自动回退 --copy
		d.logger.Infof("lms import --hard-link failed (%v), falling back to --copy", impErr)
		impOut, impErr = execRun(ctx, nil, "lms", "import", "-y", "--copy", "--user-repo", userRepo, absPath)
		if impErr != nil {
			return DeployOutcome{
				Runtime: "lmstudio",
				Err:     fmt.Errorf("lms import failed: %s", truncate(string(impOut), 240)),
			}
		}
	}

	// 3. 重新查询 LM Studio 分配的真实 modelKey 并加载，同时固定 API identifier=modelID。
	resolvedKey := findLMStudioModelKey(ctx, userRepo, modelID, fileName)
	if resolvedKey == "" {
		resolvedKey = userRepo
	}
	report("starting", 99, fmt.Sprintf("loading %s in LM Studio...", resolvedKey))
	if loadOut, err := tryLoad(resolvedKey); err != nil {
		return DeployOutcome{
			Runtime: "lmstudio",
			Err:     fmt.Errorf("lms load %q after import failed: %s", resolvedKey, truncate(string(loadOut), 240)),
		}
	}
	d.setWorkloadRuntime(workload, "lmstudio")
	report("ready", 100, "loaded in LM Studio")
	return DeployOutcome{Runtime: "lmstudio", InstanceID: workload, AssignedGPUs: gpuCount, Port: 1234}
}

// deployLocalOllama imports a local GGUF into native Ollama via a temporary Modelfile (or pulls if no file) and exposes :11434.
func (d *Deployer) deployLocalOllama(ctx context.Context, workload, modelID, destPath string, gpuCount int, report ProgressFunc) DeployOutcome {
	if destPath != "" {
		absPath, err := filepath.Abs(destPath)
		if err == nil {
			if _, statErr := os.Stat(absPath); statErr == nil {
				report("importing", 98, "creating Ollama model from local weights...")
				mfPath := absPath + ".Modelfile"
				if werr := os.WriteFile(mfPath, []byte("FROM "+absPath+"\n"), 0600); werr != nil {
					return DeployOutcome{Runtime: "ollama", Err: fmt.Errorf("write Modelfile: %w", werr)}
				}
				defer os.Remove(mfPath)
				if out, cerr := execRun(ctx, nil, "ollama", "create", modelID, "-f", mfPath); cerr != nil {
					return DeployOutcome{Runtime: "ollama", Err: fmt.Errorf("ollama create failed: %s", truncate(string(out), 240))}
				}
				d.setWorkloadRuntime(workload, "ollama")
				report("ready", 100, "ready in local Ollama")
				return DeployOutcome{Runtime: "ollama", InstanceID: workload, AssignedGPUs: gpuCount, Port: 11434}
			}
		}
	}
	report("downloading", 50, "pulling model via local Ollama...")
	if out, err := execRun(ctx, nil, "ollama", "pull", modelID); err != nil {
		return DeployOutcome{Runtime: "ollama", Err: fmt.Errorf("ollama pull failed: %s", truncate(string(out), 240))}
	}
	d.setWorkloadRuntime(workload, "ollama")
	report("ready", 100, "ready in local Ollama")
	return DeployOutcome{Runtime: "ollama", InstanceID: workload, AssignedGPUs: gpuCount, Port: 11434}
}
