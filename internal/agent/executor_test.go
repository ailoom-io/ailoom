package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

func testLogger(t *testing.T) *logging.Logger {
	t.Helper()
	logger, err := logging.New("agent-test", "", 50)
	if err != nil {
		t.Fatalf("logging.New: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	return logger
}

// fakeRunner 记录所有 kubectl/docker 调用，便于断言生成的参数。
type fakeRunner struct {
	mu    sync.Mutex
	calls []string
	// respond 返回 ni（nil 表示成功）与输出；args 已去掉二进制名。
	respond func(name string, args []string, stdin []byte) ([]byte, error)
	stdin   []byte
}

func (f *fakeRunner) run(_ context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	if len(stdin) > 0 {
		f.stdin = stdin
	}
	f.mu.Unlock()
	if f.respond == nil {
		return nil, nil
	}
	return f.respond(name, args, stdin)
}

func (f *fakeRunner) contains(sub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			return true
		}
	}
	return false
}

func (f *fakeRunner) found(sub string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if strings.Contains(c, sub) {
			return c
		}
	}
	return ""
}

func TestDockerExecutorDeployUsesFixedTemplate(t *testing.T) {
	runner := &fakeRunner{respond: func(name string, args []string, _ []byte) ([]byte, error) {
		if len(args) > 0 && args[0] == "run" {
			return []byte("cid-123\n"), nil
		}
		return nil, nil
	}}
	exec := &dockerExecutor{
		cfg:       config.DockerConfig{Enabled: true, ModelRoot: "/data/models", Network: "host"},
		modelRoot: "/data/models",
		run:       runner.run,
		logger:    testLogger(t),
	}

	id, err := exec.Deploy(context.Background(), DeploySpec{
		WorkloadName: "ailoom-node-qwen-1-0",
		ModelID:      "qwen",
		Image:        "vllm/vllm-openai:latest",
		InPort:       8000,
		HostPort:     18001,
		Args:         []string{"--model", "/models/qwen"},
		GPUs:         []int{0, 1},
		ModelRoot:    "/data/models",
	})
	if err != nil {
		t.Fatalf("docker deploy: %v", err)
	}
	if id != "cid-123" {
		t.Fatalf("expected container id cid-123, got %q", id)
	}
	cmd := runner.found("docker run")
	for _, want := range []string{
		"--name ailoom-node-qwen-1-0",
		"--gpus device=0,1",
		"-v /data/models:/models:ro",
		"--network host",
		"-p 127.0.0.1:18001:8000",
		"vllm/vllm-openai:latest",
		"--model /models/qwen",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("docker run 缺少 %q: %s", want, cmd)
		}
	}
}

func TestDockerExecutorRemoveIsIdempotent(t *testing.T) {
	runner := &fakeRunner{respond: func(string, []string, []byte) ([]byte, error) {
		return []byte("Error response from daemon: No such container: x"), errors.New("exit status 1")
	}}
	exec := &dockerExecutor{cfg: config.DockerConfig{Enabled: true}, run: runner.run, logger: testLogger(t)}
	if err := exec.Remove(context.Background(), DeploySpec{WorkloadName: "ailoom-x"}); err != nil {
		t.Fatalf("容器不存在时应视为成功，实际 %v", err)
	}
}

// newFakeK8sExecutor 构造注入了 fake 的 K8s 执行器；namespace 查询默认成功。
func newFakeK8sExecutor(t *testing.T, runner *fakeRunner) *k8sExecutor {
	t.Helper()
	exec := newK8sExecutor("edge-gpu-01", config.K8sConfig{
		Enabled:       true,
		ModelHostPath: "/data/models",
		Namespace:     "ailoom",
	}, "/data/models", testLogger(t))
	exec.run = runner.run
	exec.startForward = func(ctx context.Context, args []string) error {
		<-ctx.Done()
		return nil
	}
	return exec
}

func TestK8sExecutorDeployAndRemove(t *testing.T) {
	runner := &fakeRunner{respond: func(_ string, args []string, _ []byte) ([]byte, error) {
		switch {
		case contains(args, "get") && contains(args, "namespace"):
			return []byte("ailoom"), nil
		case contains(args, "apply"):
			return []byte("deployment.apps/x created"), nil
		case contains(args, "rollout"):
			return []byte("deployment \"x\" successfully rolled out"), nil
		case contains(args, "get") && contains(args, "pods"):
			return []byte("ailoom-pod-abc"), nil
		}
		return nil, nil
	}}
	exec := newFakeK8sExecutor(t, runner)
	forwardArgs := make(chan []string, 1)
	exec.startForward = func(ctx context.Context, args []string) error {
		select {
		case forwardArgs <- args:
		default:
		}
		<-ctx.Done()
		return nil
	}

	spec := DeploySpec{
		WorkloadName: "ailoom-edge_gpu-01-qwen-1-0",
		ModelID:      "qwen",
		Engine:       "vllm",
		Image:        "vllm/vllm-openai:latest",
		InPort:       8000,
		HostPort:     18005,
		Args:         []string{"--model", "/models/qwen", "--port", "8000"},
		GPUs:         []int{0},
		ModelRoot:    "/data/models",
	}
	id, err := exec.Deploy(context.Background(), spec)
	if err != nil {
		t.Fatalf("k8s deploy: %v", err)
	}
	if id != "ailoom-pod-abc" {
		t.Fatalf("expected pod name, got %q", id)
	}

	if !runner.contains("apply -f -") {
		t.Fatal("应通过 kubectl apply -f - 下发清单")
	}
	manifest := string(runner.stdin)
	for _, want := range []string{
		"nodeName: edge-gpu-01",
		"nvidia.com/gpu: \"1\"",
		"path: /data/models",
		"args: [\"--model\",\"/models/qwen\",\"--port\",\"8000\"]",
		"kind: Service",
	} {
		if !strings.Contains(manifest, want) {
			t.Fatalf("清单缺少 %q:\n%s", want, manifest)
		}
	}

	select {
	case args := <-forwardArgs:
		joined := strings.Join(args, " ")
		if !strings.Contains(joined, "port-forward service/ailoom-edge-gpu-01-qwen-1-0-svc 18005:8000") {
			t.Fatalf("port-forward 参数不正确: %s", joined)
		}
		if !strings.Contains(joined, "--address 127.0.0.1") {
			t.Fatalf("port-forward 必须只绑回环: %s", joined)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("未启动 port-forward")
	}

	if err := exec.Remove(context.Background(), spec); err != nil {
		t.Fatalf("k8s remove: %v", err)
	}
	if !runner.contains("delete deployment,service -l ailoom.workload=") {
		t.Fatal("卸载应按托管标签删除资源")
	}
	exec.mu.Lock()
	left := len(exec.forwards)
	exec.mu.Unlock()
	if left != 0 {
		t.Fatalf("卸载后不应残留 port-forward，实际 %d 条", left)
	}
}

func TestK8sRolloutFailureCleansUp(t *testing.T) {
	runner := &fakeRunner{respond: func(_ string, args []string, _ []byte) ([]byte, error) {
		switch {
		case contains(args, "get") && contains(args, "namespace"):
			return []byte("ailoom"), nil
		case contains(args, "rollout"):
			return []byte("Waiting for deployment rollout: 0 of 1 updated replicas are available"), errors.New("exit status 1")
		}
		return nil, nil
	}}
	exec := newFakeK8sExecutor(t, runner)

	_, err := exec.Deploy(context.Background(), DeploySpec{
		WorkloadName: "ailoom-x-0",
		Image:        "img",
		InPort:       8000,
		HostPort:     18006,
		ModelRoot:    "/data/models",
	})
	if err == nil || !strings.Contains(err.Error(), "rollout status failed") {
		t.Fatalf("rollout 失败应返回明确错误，实际 %v", err)
	}
	if !runner.contains("delete deployment,service -l ailoom.workload=") {
		t.Fatal("rollout 失败后应清理半启动的工作负载")
	}
}

func TestK8sManifestRejectsRelativeModelRoot(t *testing.T) {
	exec := newK8sExecutor("n", config.K8sConfig{Enabled: true}, "./models", testLogger(t))
	if _, err := exec.manifest("x", DeploySpec{Image: "img", InPort: 8000, ModelRoot: "./models"}); err == nil {
		t.Fatal("hostPath 必须是绝对路径，相对路径应报错")
	}
}

func TestK8sNameNormalizes(t *testing.T) {
	cases := map[string]string{
		"ailoom-edge_gpu-01-Qwen:14B-0": "ailoom-edge-gpu-01-qwen-14b-0",
		"ailoom-node-qwen2.5:7b-0":      "ailoom-node-qwen2-5-7b-0",
		"123model":                      "a-123model",
		"___":                           "model",
		strings.Repeat("a", 80):         strings.Repeat("a", 59),
	}
	for in, want := range cases {
		if got := k8sName(in); got != want {
			t.Fatalf("k8sName(%q) = %q, want %q", in, got, want)
		}
		if len(k8sName(in)+"-svc") > 63 {
			t.Fatalf("service name %q-svc exceeds 63 chars", k8sName(in))
		}
	}
}

func TestBuildSpecNormalizesLlamaCppAliases(t *testing.T) {
	for _, alias := range []string{"llama_cpp", "llamacpp", "llama.cpp"} {
		spec, err := buildSpec("ailoom-n-m-0", "m", "m", alias, 0, 18000, []int{0}, "/models", false)
		if err != nil {
			t.Fatalf("buildSpec(%q) unexpected err: %v", alias, err)
		}
		if spec.Engine != "llama_cpp" || spec.Image == "" {
			t.Fatalf("buildSpec(%q) got engine=%q image=%q", alias, spec.Engine, spec.Image)
		}
	}
}

func TestResolveLocalRelPathSupportsAliasesAndBasename(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "my-custom-qwen4"), 0755)
	_ = os.MkdirAll(filepath.Join(root, "Qwen4-35B-A3B"), 0755)

	d := NewDeployer("edge-01", config.DockerConfig{
		ModelRoot: root,
		ModelAliases: map[string]string{
			"Qwen/CustomModel": "my-custom-qwen4",
		},
	}, config.K8sConfig{}, nil, testLogger(t))

	if rel, hit := d.resolveLocalRelPath("Qwen/CustomModel"); !hit || rel != "my-custom-qwen4" {
		t.Fatalf("expected alias hit my-custom-qwen4, got hit=%v rel=%q", hit, rel)
	}
	if rel, hit := d.resolveLocalRelPath("Qwen/Qwen4-35B-A3B"); !hit || rel != "Qwen4-35B-A3B" {
		t.Fatalf("expected basename hit Qwen4-35B-A3B, got hit=%v rel=%q", hit, rel)
	}
	if rel, hit := d.resolveLocalRelPath("qwen/qwen4-35b-a3b"); !hit || !strings.EqualFold(rel, "Qwen4-35B-A3B") {
		t.Fatalf("expected case-insensitive hit Qwen4-35B-A3B, got hit=%v rel=%q", hit, rel)
	}

	spec, err := buildSpec("ailoom-w", "Qwen/CustomModel", "my-custom-qwen4", "vllm", 0, 18000, []int{0}, root, true)
	if err != nil {
		t.Fatalf("buildSpec: %v", err)
	}
	if spec.Env["HF_HUB_OFFLINE"] != "1" || spec.Env["MODELSCOPE_OFFLINE"] != "1" {
		t.Fatalf("expected offline env flags when local hit, got %+v", spec.Env)
	}
	joinedArgs := strings.Join(spec.Args, " ")
	if !strings.Contains(joinedArgs, "--model /models/my-custom-qwen4") || !strings.Contains(joinedArgs, "--served-model-name Qwen/CustomModel") {
		t.Fatalf("unexpected vllm args: %s", joinedArgs)
	}
}

func TestDeployerFallsBackToSimulated(t *testing.T) {
	d := NewDeployer("edge-gpu-01", config.DockerConfig{}, config.K8sConfig{}, nil, testLogger(t))
	out := d.Deploy(context.Background(), "qwen", "", "vllm", "", nil, 0, 0)
	if out.Err != nil {
		t.Fatalf("simulated 降级不应报错: %v", out.Err)
	}
	if out.Runtime != "simulated" || out.Port <= 0 || !strings.HasPrefix(out.InstanceID, "sim-") {
		t.Fatalf("unexpected simulated outcome: %+v", out)
	}
}

func TestDeployerDownloadsAndReusesLocalSHA256Cache(t *testing.T) {
	payload := []byte("fake-gguf-model-weights-v1")
	sum := sha256.Sum256(payload)
	wantSHA := hex.EncodeToString(sum[:])

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	root := t.TempDir()
	d := NewDeployer("edge-gpu-01", config.DockerConfig{ModelRoot: root}, config.K8sConfig{}, nil, testLogger(t))

	// First deploy downloads from sourceURL and verifies SHA-256.
	out := d.Deploy(context.Background(), "qwen-test", srv.URL+"/qwen-test.gguf", "llama_cpp", wantSHA, nil, 0, 0)
	if out.Err != nil {
		t.Fatalf("first deploy download failed: %v", out.Err)
	}
	if hits != 1 {
		t.Fatalf("expected 1 HTTP download, got %d", hits)
	}
	if _, err := os.Stat(filepath.Join(root, "qwen-test.gguf")); err != nil {
		t.Fatalf("expected downloaded weight file: %v", err)
	}

	// Second deploy with same SHA-256 must hit local cache (0 additional downloads).
	out2 := d.Deploy(context.Background(), "qwen-test", srv.URL+"/qwen-test.gguf", "llama_cpp", wantSHA, nil, 0, 0)
	if out2.Err != nil {
		t.Fatalf("second deploy cache hit failed: %v", out2.Err)
	}
	if hits != 1 {
		t.Fatalf("expected local SHA-256 cache hit with no extra download, got %d hits", hits)
	}
}

func TestNormalizeModelDownloadURL(t *testing.T) {
	cases := map[string]string{
		"https://huggingface.co/Qwen/Qwen2.5-7B-GGUF/blob/main/qwen.gguf":      "https://huggingface.co/Qwen/Qwen2.5-7B-GGUF/resolve/main/qwen.gguf",
		"https://hf-mirror.com/Qwen/Qwen2.5-7B-GGUF/blob/main/qwen.gguf":       "https://hf-mirror.com/Qwen/Qwen2.5-7B-GGUF/resolve/main/qwen.gguf",
		"https://modelscope.cn/models/Qwen/Qwen2.5/file/view/master/qwen.gguf": "https://modelscope.cn/models/Qwen/Qwen2.5/resolve/master/qwen.gguf",
	}
	for in, want := range cases {
		if got := normalizeModelDownloadURL(in); got != want {
			t.Fatalf("normalizeModelDownloadURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLMStudioAutoDiscoversModels(t *testing.T) {
	lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"qwen2.5-7b-instruct"},{"id":"deepseek-r1-8b"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer lmSrv.Close()

	proxy := NewLocalAIProxy("edge-lm-01", []config.AIBackendConfig{
		{Name: "lmstudio-local", Engine: "lmstudio", Endpoint: lmSrv.URL},
	})
	proxy.RefreshDiscoveredModels(context.Background())

	descs := proxy.Descriptors()
	if len(descs) != 1 || len(descs[0].GetModels()) != 2 {
		t.Fatalf("expected 2 discovered LM Studio models, got %+v", descs)
	}
	if descs[0].GetModels()[0] != "qwen2.5-7b-instruct" {
		t.Fatalf("unexpected discovered model: %+v", descs[0].GetModels())
	}
}

func TestDeployerPrefersK8sExecutor(t *testing.T) {
	root := t.TempDir()
	runner := &fakeRunner{respond: func(_ string, args []string, _ []byte) ([]byte, error) {
		switch {
		case contains(args, "get") && contains(args, "namespace"):
			return []byte("ailoom"), nil
		case contains(args, "get") && contains(args, "pods"):
			return []byte("pod-k8s-1"), nil
		}
		return nil, nil
	}}
	d := NewDeployer("edge-gpu-01", config.DockerConfig{Enabled: true, ModelRoot: root},
		config.K8sConfig{Enabled: true, ModelHostPath: root, Namespace: "ailoom"}, []int{0}, testLogger(t))
	k8s := d.k8s.(*k8sExecutor)
	k8s.run = runner.run
	k8s.startForward = func(ctx context.Context, _ []string) error {
		<-ctx.Done()
		return nil
	}

	out := d.Deploy(context.Background(), "qwen", "", "vllm", "", nil, 18100, 0)
	if out.Err != nil {
		t.Fatalf("k8s deploy: %v", out.Err)
	}
	if out.Runtime != "k8s" || out.InstanceID != "pod-k8s-1" || out.Port != 18100 {
		t.Fatalf("应优先使用 K8s 执行器: %+v", out)
	}
	if runner.contains("docker run") {
		t.Fatal("K8s 模式下不应调用 docker")
	}
	d.Unload(context.Background(), "qwen", 0)
	if !runner.contains("delete deployment,service") {
		t.Fatal("卸载应调用 kubectl delete")
	}
}

func contains(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func TestDockerAndK8sExecutorReconcileSurvivingWorkloads(t *testing.T) {
	// 1. Docker Reconcile recovers surviving ailoom.managed=true containers for this node.
	dockerRunner := &fakeRunner{respond: func(_ string, args []string, _ []byte) ([]byte, error) {
		switch {
		case len(args) > 0 && args[0] == "ps":
			return []byte("cid-survive-1\n"), nil
		case len(args) > 0 && args[0] == "inspect":
			return []byte(`[{
				"Id": "cid-survive-1",
				"Name": "/ailoom-edge-gpu-01-Qwen-Qwen2.5-7B-0",
				"State": {"Running": true},
				"Config": {
					"Labels": {
						"ailoom.managed": "true",
						"ailoom.node": "edge-gpu-01",
						"ailoom.model": "Qwen/Qwen2.5:7b",
						"ailoom.engine": "vllm",
						"ailoom.replica": "0",
						"ailoom.host_port": "18234",
						"ailoom.in_port": "8000"
					}
				}
			}]`), nil
		}
		return nil, nil
	}}
	dExec := &dockerExecutor{
		nodeID:    "edge-gpu-01",
		cfg:       config.DockerConfig{Enabled: true, ModelRoot: "/data/models"},
		modelRoot: "/data/models",
		run:       dockerRunner.run,
		logger:    testLogger(t),
	}
	survivedDocker, err := dExec.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("docker reconcile failed: %v", err)
	}
	if len(survivedDocker) != 1 || survivedDocker[0].ModelID != "Qwen/Qwen2.5:7b" || survivedDocker[0].HostPort != 18234 {
		t.Fatalf("unexpected docker reconciled workloads: %+v", survivedDocker)
	}

	// 2. K8s Reconcile recovers surviving deployments and restarts loopback port-forward.
	k8sRunner := &fakeRunner{respond: func(_ string, args []string, _ []byte) ([]byte, error) {
		if contains(args, "get") && contains(args, "deployments") {
			return []byte(`{
				"items": [{
					"metadata": {
						"name": "ailoom-edge-gpu-01-qwen-0",
						"annotations": {
							"ailoom.io/model": "Qwen/Qwen2.5:7b",
							"ailoom.io/engine": "vllm",
							"ailoom.io/replica": "1",
							"ailoom.io/host-port": "18333",
							"ailoom.io/in-port": "8000"
						}
					}
				}]
			}`), nil
		}
		return nil, nil
	}}
	kExec := newFakeK8sExecutor(t, k8sRunner)
	t.Cleanup(kExec.Close)
	fwStarted := make(chan []string, 1)
	kExec.startForward = func(ctx context.Context, args []string) error {
		select {
		case fwStarted <- args:
		default:
		}
		<-ctx.Done()
		return nil
	}
	survivedK8s, err := kExec.Reconcile(context.Background())
	if err != nil {
		t.Fatalf("k8s reconcile failed: %v", err)
	}
	if len(survivedK8s) != 1 || survivedK8s[0].ModelID != "Qwen/Qwen2.5:7b" || survivedK8s[0].ReplicaIndex != 1 || survivedK8s[0].HostPort != 18333 {
		t.Fatalf("unexpected k8s reconciled workloads: %+v", survivedK8s)
	}
	select {
	case fwArgs := <-fwStarted:
		if !strings.Contains(strings.Join(fwArgs, " "), "18333:8000") {
			t.Fatalf("expected reconciled port-forward 18333:8000, got %v", fwArgs)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected k8s reconcile to restart port-forward")
	}
}

func TestLocalAIProxyRefreshMarksDownBackendsUnhealthyAndClearsModels(t *testing.T) {
	// 1. Auto-discover backend (e.g. LM Studio) returns 1 model while up, then goes down.
	lmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"google/gemma-4-12b"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	proxy := NewLocalAIProxy("edge-gpu-01", []config.AIBackendConfig{
		{Name: "lmstudio-local", Engine: "lmstudio", Endpoint: lmSrv.URL, MaxConcurrency: 4},
	})

	proxy.RefreshDiscoveredModels(context.Background())
	descs := proxy.Descriptors()
	if len(descs) != 1 || descs[0].Status != "ready" || len(descs[0].Models) != 1 || descs[0].Models[0] != "google/gemma-4-12b" {
		t.Fatalf("expected ready lmstudio with gemma-4-12b, got %+v", descs)
	}

	// Stop LM Studio -> next refresh must mark unhealthy and clear discovered models.
	lmSrv.Close()
	proxy.RefreshDiscoveredModels(context.Background())
	descs = proxy.Descriptors()
	if len(descs) != 1 || descs[0].Status != "unhealthy" || len(descs[0].Models) != 0 || descs[0].ModelId != "" {
		t.Fatalf("expected unhealthy lmstudio with 0 models after stop, got %+v", descs)
	}
}

func TestActionPresetsAndStrictParamValidation(t *testing.T) {
	allPresets := config.ValidActionPresets()
	if len(allPresets) < 5 {
		t.Fatalf("expected at least 5 action presets, got %v", allPresets)
	}
	expanded, err := config.ExpandActionPresets(allPresets, nil)
	if err != nil {
		t.Fatalf("ExpandActionPresets: %v", err)
	}
	if _, err := config.ExpandActionPresets([]string{"nonexistent_pack"}, nil); err == nil {
		t.Fatal("expected error for unknown action_preset")
	}

	exec, err := NewSafeExecutor(expanded)
	if err != nil {
		t.Fatalf("NewSafeExecutor: %v", err)
	}

	// 1. Missing required param.
	if res := exec.Execute(context.Background(), "lms_load", nil); res.ExitCode != -1 || !strings.Contains(res.ErrorMessage, "missing required parameter") {
		t.Fatalf("expected missing required parameter error, got %+v", res)
	}
	// 2. Unknown undeclared param.
	if res := exec.Execute(context.Background(), "lms_load", map[string]string{"model": "google/gemma-4-12b", "inject": "1"}); res.ExitCode != -1 || !strings.Contains(res.ErrorMessage, "unknown parameter") {
		t.Fatalf("expected unknown parameter error, got %+v", res)
	}
	// 3. Control character injection.
	if res := exec.Execute(context.Background(), "lms_load", map[string]string{"model": "gemma\nrm"}); res.ExitCode != -1 || !strings.Contains(res.ErrorMessage, "invalid control characters") {
		t.Fatalf("expected control char rejection, got %+v", res)
	}
	// 4. Regex whitelist violation.
	if res := exec.Execute(context.Background(), "lms_load", map[string]string{"model": "gemma;whoami"}); res.ExitCode != -1 || !strings.Contains(res.ErrorMessage, "failed whitelist validation") {
		t.Fatalf("expected regex whitelist rejection, got %+v", res)
	}
}
