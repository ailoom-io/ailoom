package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

const (
	k8sManagedByLabel   = "app.kubernetes.io/managed-by"
	k8sWorkloadLabel    = "ailoom.workload"
	k8sNodeLabel        = "ailoom.node"
	k8sModelAnnot       = "ailoom.io/model"
	k8sEngineAnnot      = "ailoom.io/engine"
	k8sReplicaAnnot     = "ailoom.io/replica"
	k8sHostPortAnnot    = "ailoom.io/host-port"
	k8sInPortAnnot      = "ailoom.io/in-port"
	defaultK8sNamespace = "ailoom"
	defaultRolloutSec   = 300
)

// k8sExecutor 通过 kubectl 在「Agent 所在节点」上拉起 Deployment + Service，
// 再用 kubectl port-forward 把服务端口映射到 127.0.0.1:<hostPort>，
// 这样实例地址仍是回环地址，Hub 协议与安全边界都不需要变。
type k8sExecutor struct {
	cfg          config.K8sConfig
	nodeID       string
	modelHostDir string
	run          runCmdFunc
	// startForward 阻塞直到 port-forward 子进程退出；抽成字段便于单测注入。
	startForward func(ctx context.Context, args []string) error
	logger       *logging.Logger

	mu       sync.Mutex
	forwards map[string]context.CancelFunc
}

func newK8sExecutor(nodeID string, cfg config.K8sConfig, modelRoot string, logger *logging.Logger) *k8sExecutor {
	hostDir := strings.TrimSpace(cfg.ModelHostPath)
	if hostDir == "" {
		hostDir = modelRoot
	}
	e := &k8sExecutor{
		cfg:          cfg,
		nodeID:       nodeID,
		modelHostDir: hostDir,
		run:          execRun,
		logger:       logger,
		forwards:     make(map[string]context.CancelFunc),
	}
	e.startForward = func(ctx context.Context, args []string) error {
		cmd := exec.CommandContext(ctx, "kubectl", args...)
		cmd.Stdout = io.Discard
		cmd.Stderr = io.Discard
		err := cmd.Run()
		if ctx.Err() != nil {
			return nil // 主动停止按正常退出处理
		}
		return err
	}
	return e
}

func (e *k8sExecutor) Kind() string { return "k8s" }

// Available 检查 kubectl 是否可用并预检 RBAC，避免部署时抛出难懂的权限错误。
func (e *k8sExecutor) Available(ctx context.Context) bool {
	if !e.cfg.Enabled {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := e.run(probeCtx, nil, "kubectl", "version", "--client"); err != nil {
		return false
	}
	if _, err := e.run(probeCtx, nil, "kubectl", e.argsFor("auth", "can-i", "create", "deployments")...); err != nil {
		e.logger.Warnf("k8s RBAC 预检失败（需要 deployments/services/pods 的读写权限）: %v", err)
		return false
	}
	return true
}

// argsFor 给 kubectl 补上 kubeconfig / context / namespace 等全局参数。
func (e *k8sExecutor) argsFor(args ...string) []string {
	out := make([]string, 0, len(args)+6)
	if strings.TrimSpace(e.cfg.Kubeconfig) != "" {
		out = append(out, "--kubeconfig", e.cfg.Kubeconfig)
	}
	if strings.TrimSpace(e.cfg.Context) != "" {
		out = append(out, "--context", e.cfg.Context)
	}
	out = append(out, "-n", e.namespace())
	return append(out, args...)
}

func (e *k8sExecutor) namespace() string {
	if strings.TrimSpace(e.cfg.Namespace) != "" {
		return e.cfg.Namespace
	}
	return defaultK8sNamespace
}

func (e *k8sExecutor) rolloutTimeout() time.Duration {
	sec := e.cfg.RolloutTimeoutSec
	if sec <= 0 {
		sec = defaultRolloutSec
	}
	return time.Duration(sec) * time.Second
}

func (e *k8sExecutor) Deploy(ctx context.Context, spec DeploySpec) (string, error) {
	name := k8sName(spec.WorkloadName)
	manifest, err := e.manifest(name, spec)
	if err != nil {
		return "", err
	}
	if err := e.ensureNamespace(ctx); err != nil {
		return "", err
	}

	applyCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if out, err := e.run(applyCtx, []byte(manifest), "kubectl", e.argsFor("apply", "-f", "-")...); err != nil {
		return "", fmt.Errorf("kubectl apply failed: %v (%s)", err, truncate(strings.TrimSpace(string(out)), 400))
	}

	timeout := e.rolloutTimeout()
	rolloutCtx, cancelRollout := context.WithTimeout(ctx, timeout+5*time.Second)
	defer cancelRollout()
	out, err := e.run(rolloutCtx, nil, "kubectl",
		e.argsFor("rollout", "status", "deployment/"+name, "--timeout", fmt.Sprintf("%ds", int(timeout.Seconds())))...)
	if err != nil {
		// 回滚半启动的工作负载，避免留下拉不起镜像的僵尸 Pod
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCleanup()
		_, _ = e.run(cleanupCtx, nil, "kubectl",
			e.argsFor("delete", "deployment,service", "-l", k8sWorkloadLabel+"="+name, "--ignore-not-found")...)
		return "", fmt.Errorf("rollout status failed: %v (%s)", err, truncate(strings.TrimSpace(string(out)), 400))
	}

	pod, err := e.podName(ctx, name)
	if err != nil {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancelCleanup()
		_, _ = e.run(cleanupCtx, nil, "kubectl",
			e.argsFor("delete", "deployment,service", "-l", k8sWorkloadLabel+"="+name, "--ignore-not-found")...)
		return "", err
	}
	e.startPortForward(name, spec)
	return pod, nil
}

func (e *k8sExecutor) Remove(ctx context.Context, spec DeploySpec) error {
	name := k8sName(spec.WorkloadName)
	e.stopPortForward(name)
	rmCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := e.run(rmCtx, nil, "kubectl",
		e.argsFor("delete", "deployment,service", "-l", k8sWorkloadLabel+"="+name, "--ignore-not-found")...)
	if err != nil {
		return fmt.Errorf("kubectl delete failed: %v (%s)", err, truncate(strings.TrimSpace(string(out)), 400))
	}
	return nil
}

// ensureNamespace 保证工作负载所在命名空间存在，避免首次部署直接失败。
func (e *k8sExecutor) ensureNamespace(ctx context.Context) error {
	ns := e.namespace()
	getCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := e.run(getCtx, nil, "kubectl", e.argsFor("get", "namespace", ns)...); err == nil {
		return nil
	}
	createCtx, cancelCreate := context.WithTimeout(ctx, 20*time.Second)
	defer cancelCreate()
	out, err := e.run(createCtx, nil, "kubectl", e.argsFor("create", "namespace", ns)...)
	if err != nil {
		if strings.Contains(string(out), "AlreadyExists") || strings.Contains(string(out), "already exists") {
			return nil
		}
		return fmt.Errorf("create namespace %s failed: %v (%s)", ns, err, truncate(strings.TrimSpace(string(out)), 400))
	}
	return nil
}

func (e *k8sExecutor) podName(ctx context.Context, name string) (string, error) {
	getCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := e.run(getCtx, nil, "kubectl", e.argsFor("get", "pods",
		"-l", k8sWorkloadLabel+"="+name,
		"--field-selector=status.phase=Running",
		"-o", "jsonpath={.items[0].metadata.name}")...)
	if err != nil {
		return "", fmt.Errorf("resolve pod name failed: %v", err)
	}
	pod := strings.TrimSpace(string(out))
	if pod == "" {
		return "", fmt.Errorf("no running pod found for %s", name)
	}
	return pod, nil
}

// startPortForward 起一条常驻的 port-forward，把服务端口映射到本机回环地址。
func (e *k8sExecutor) startPortForward(name string, spec DeploySpec) {
	e.stopPortForward(name)
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.forwards[name] = cancel
	e.mu.Unlock()
	args := e.argsFor("port-forward", "service/"+name+"-svc",
		fmt.Sprintf("%d:%d", spec.HostPort, spec.InPort), "--address", "127.0.0.1")
	go e.superviseForward(ctx, name, args)
}

func (e *k8sExecutor) stopPortForward(name string) {
	e.mu.Lock()
	cancel := e.forwards[name]
	delete(e.forwards, name)
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Close 停止所有后台 port-forward 子进程，防止 Agent 退出后残留孤儿进程。
func (e *k8sExecutor) Close() {
	e.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(e.forwards))
	for name, cancel := range e.forwards {
		if cancel != nil {
			cancels = append(cancels, cancel)
		}
		delete(e.forwards, name)
	}
	e.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

// superviseForward 维持 port-forward 常驻：断链后按指数退避重连（1s → 30s 封顶）。
// 重连期间该实例的连接失败会被推理代理记为 unhealthy，Hub 侧自然摘流 30s。
func (e *k8sExecutor) superviseForward(ctx context.Context, name string, args []string) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := e.startForward(ctx, args)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			e.logger.Warnf("k8s port-forward %s 退出: %v，%s 后重连", name, err, backoff)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// manifest 生成 Deployment + Service 清单。所有可变值都来自已校验的字段：
// 名字走 k8sName，参数以 JSON 数组（合法 YAML 流式序列）注入，不经过 shell。
func (e *k8sExecutor) manifest(name string, spec DeploySpec) (string, error) {
	hostDir := e.modelHostDir
	if !isNodeAbsPath(hostDir) {
		return "", fmt.Errorf("k8s 模式要求 model_root/model_host_path 为节点上的绝对路径（hostPath），当前为 %q", hostDir)
	}
	gpus := len(spec.GPUs)
	if gpus == 0 {
		gpus = 1 // K8s 只能按数量申请，未指定时默认 1 张
	}
	argsJSON := ""
	if len(spec.Args) > 0 {
		raw, err := json.Marshal(spec.Args)
		if err != nil {
			return "", fmt.Errorf("encode container args: %w", err)
		}
		argsJSON = string(raw)
	}
	pullPolicy := strings.TrimSpace(e.cfg.ImagePullPolicy)
	if pullPolicy == "" {
		pullPolicy = "IfNotPresent"
	}
	data := map[string]any{
		"Name":            name,
		"Namespace":       e.namespace(),
		"Node":            k8sLabelValue(e.nodeID),
		"NodeName":        e.nodeID,
		"ModelID":         spec.ModelID,
		"Engine":          spec.Engine,
		"ReplicaIndex":    spec.ReplicaIndex,
		"HostPort":        spec.HostPort,
		"Image":           spec.Image,
		"ImagePullPolicy": pullPolicy,
		"Args":            argsJSON,
		"Env":             spec.Env,
		"InPort":          spec.InPort,
		"GPUs":            gpus,
		"RuntimeClass":    strings.TrimSpace(e.cfg.RuntimeClass),
		"ModelHostPath":   hostDir,
	}
	var buf strings.Builder
	if err := k8sManifestTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render k8s manifest: %w", err)
	}
	return buf.String(), nil
}

var k8sManifestTmpl = template.Must(template.New("manifest").Parse(`apiVersion: apps/v1
kind: Deployment
metadata:
  name: {{.Name}}
  namespace: {{.Namespace}}
  labels:
    {{- /* 统一托管标记：只清理平台自己创建的资源 */}}
    app.kubernetes.io/managed-by: ailoom
    ailoom.workload: {{.Name}}
    ailoom.node: {{.Node}}
  annotations:
    ailoom.io/model: {{printf "%q" .ModelID}}
    ailoom.io/engine: {{printf "%q" .Engine}}
    ailoom.io/replica: "{{.ReplicaIndex}}"
    ailoom.io/host-port: "{{.HostPort}}"
    ailoom.io/in-port: "{{.InPort}}"
spec:
  replicas: 1
  selector:
    matchLabels:
      ailoom.workload: {{.Name}}
  template:
    metadata:
      labels:
        ailoom.workload: {{.Name}}
        ailoom.node: {{.Node}}
    spec:
      nodeName: {{.NodeName}}
      {{- if .RuntimeClass}}
      runtimeClassName: {{.RuntimeClass}}
      {{- end}}
      containers:
        - name: server
          image: {{.Image}}
          imagePullPolicy: {{.ImagePullPolicy}}
          {{- if .Args}}
          args: {{.Args}}
          {{- end}}
          {{- if .Env}}
          env:
          {{- range $k, $v := .Env}}
            - name: {{$k}}
              value: "{{$v}}"
          {{- end}}
          {{- end}}
          ports:
            - containerPort: {{.InPort}}
          resources:
            limits:
              nvidia.com/gpu: "{{.GPUs}}"
          volumeMounts:
            - name: models
              mountPath: /models
              readOnly: true
      volumes:
        - name: models
          hostPath:
            path: {{.ModelHostPath}}
            type: Directory
---
apiVersion: v1
kind: Service
metadata:
  name: {{.Name}}-svc
  namespace: {{.Namespace}}
  labels:
    ailoom.workload: {{.Name}}
spec:
  selector:
    ailoom.workload: {{.Name}}
  ports:
    - port: {{.InPort}}
      targetPort: {{.InPort}}
`))

// Reconcile 扫描集群中属于当前节点的受管 K8s Deployment，自动重建 port-forward 并返回存活实例清单。
func (e *k8sExecutor) Reconcile(ctx context.Context) ([]ReconciledWorkload, error) {
	selector := fmt.Sprintf("%s=ailoom,%s=%s", k8sManagedByLabel, k8sNodeLabel, k8sLabelValue(e.nodeID))
	qCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	rawJSON, err := e.run(qCtx, nil, "kubectl", e.argsFor("get", "deployments", "-l", selector, "-o", "json")...)
	if err != nil {
		return nil, fmt.Errorf("kubectl get deployments reconcile: %w", err)
	}
	var list struct {
		Items []struct {
			Metadata struct {
				Name        string            `json:"name"`
				Annotations map[string]string `json:"annotations"`
			} `json:"metadata"`
		} `json:"items"`
	}
	if err := json.Unmarshal(rawJSON, &list); err != nil {
		return nil, fmt.Errorf("parse k8s deployments json: %w", err)
	}
	out := make([]ReconciledWorkload, 0, len(list.Items))
	for _, item := range list.Items {
		name := strings.TrimSpace(item.Metadata.Name)
		ann := item.Metadata.Annotations
		modelID := strings.TrimSpace(ann[k8sModelAnnot])
		hostPort, _ := strconv.Atoi(strings.TrimSpace(ann[k8sHostPortAnnot]))
		inPort, _ := strconv.Atoi(strings.TrimSpace(ann[k8sInPortAnnot]))
		if name == "" || modelID == "" || hostPort <= 0 || inPort <= 0 {
			continue
		}
		repIdx, _ := strconv.Atoi(strings.TrimSpace(ann[k8sReplicaAnnot]))
		e.startPortForward(name, DeploySpec{
			WorkloadName: name,
			HostPort:     hostPort,
			InPort:       inPort,
		})
		out = append(out, ReconciledWorkload{
			WorkloadName: name,
			InstanceID:   name,
			ModelID:      modelID,
			Engine:       normalizeEngine(ann[k8sEngineAnnot]),
			ReplicaIndex: repIdx,
			HostPort:     hostPort,
			InPort:       inPort,
			Runtime:      "k8s",
		})
	}
	return out, nil
}

// isNodeAbsPath 判断模型目录是否是节点上的绝对路径。
// 单独判断 "/" 前缀是因为 Agent 的开发/CI 环境可能是 Windows，而 K8s 节点是 Linux。
func isNodeAbsPath(p string) bool {
	return strings.HasPrefix(p, "/") || filepath.IsAbs(p)
}

// k8sName 把工作负载名规范化为 RFC-1035 标签（小写、[a-z0-9-]、字母开头、≤59），
// 留出 4 字节余量给 Service 名称的 "-svc" 后缀，确保 Deployment 与 Service 都合法。
func k8sName(s string) string {
	const maxBaseLen = 59 // 63 - len("-svc")
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "model"
	}
	if out[0] < 'a' || out[0] > 'z' {
		out = "a-" + out
	}
	if len(out) > maxBaseLen {
		out = out[:maxBaseLen]
	}
	out = strings.TrimRight(out, "-")
	if out == "" {
		return "model"
	}
	return out
}

// k8sLabelValue 生成合法的 label value（≤63，首尾字母数字）。
func k8sLabelValue(s string) string {
	out := k8sName(s)
	if out == "" {
		return "node"
	}
	return out
}
