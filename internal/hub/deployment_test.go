package hub

import (
	"context"
	"net/http"
	"strings"
	"testing"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/internal/protocol"
	"google.golang.org/grpc/metadata"
)

// newTestServer 构造只包含放置/部署所需依赖的 Server，避免起真实监听端口。
func newTestServer(t *testing.T) *Server {
	t.Helper()
	store, err := NewStateStore("", nil)
	if err != nil {
		t.Fatalf("NewStateStore: %v", err)
	}
	logger, err := logging.New("hub-test", "", 50)
	if err != nil {
		t.Fatalf("logging.New: %v", err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	return &Server{
		cfg:      &config.HubConfig{DeploymentTimeoutSec: 5, CircuitBreakerSec: 60},
		registry: NewRegistry(),
		store:    store,
		logger:   logger,
		alerts:   NewAlertManager(store, logger),
		mux:      http.NewServeMux(),
	}
}

// nodeInfo 构造一个可部署节点：授权卡池大小由 gpuCount 决定。
func nodeInfo(nodeID, role string, gpuCount int) protocol.NodeInfo {
	allow := make([]int, gpuCount)
	gpus := make([]protocol.GpuMetrics, gpuCount)
	for i := 0; i < gpuCount; i++ {
		allow[i] = i
		gpus[i] = protocol.GpuMetrics{Index: i, VRAMTotalMB: 24576, VRAMUsedMB: 1024}
	}
	return protocol.NodeInfo{
		NodeID:       nodeID,
		Role:         role,
		Capabilities: []string{"infer", "deploy"},
		GPUAllow:     allow,
		GPUs:         gpus,
	}
}

func TestPlaceReplicasSpreadAcrossNodes(t *testing.T) {
	s := newTestServer(t)
	s.registry.RegisterControl(nodeInfo("node-a", "cloud", 4), nil)
	s.registry.RegisterControl(nodeInfo("node-b", "cloud", 4), nil)

	dep := &ServiceDeployment{ModelID: "qwen", TargetNode: "auto"}
	replicas, err := s.placeReplicas(dep, 2)
	if err != nil {
		t.Fatalf("placeReplicas(2): %v", err)
	}
	if replicas[0].NodeID == replicas[1].NodeID {
		t.Fatalf("spread 放置应打散到不同节点，实际都在 %s", replicas[0].NodeID)
	}

	// 3 副本 / 2 节点：前两个各占一个节点，第三个只能复用（容量允许）。
	replicas, err = s.placeReplicas(dep, 3)
	if err != nil {
		t.Fatalf("placeReplicas(3): %v", err)
	}
	seen := map[string]int{}
	for _, r := range replicas {
		seen[r.NodeID]++
	}
	if len(seen) != 2 || seen["node-a"]+seen["node-b"] != 3 {
		t.Fatalf("期望 3 副本分布在 2 个节点，实际 %v", seen)
	}
}

func TestPlaceReplicasRespectsCapacity(t *testing.T) {
	s := newTestServer(t)
	s.registry.RegisterControl(nodeInfo("node-a", "cloud", 2), nil)
	s.registry.RegisterControl(nodeInfo("node-b", "cloud", 2), nil)

	dep := &ServiceDeployment{ModelID: "qwen", TargetNode: "auto"}
	if _, err := s.placeReplicas(dep, 5); err == nil {
		t.Fatal("授权卡池不足时应当拒绝部署")
	}

	// 显式指定节点时同样受容量约束
	dep = &ServiceDeployment{ModelID: "qwen", TargetNode: "node-a"}
	if _, err := s.placeReplicas(dep, 3); err == nil {
		t.Fatal("指定节点容量不足时应当拒绝部署")
	}
}

func TestFindCandidatesWeightedOrder(t *testing.T) {
	s := newTestServer(t)
	infoA := nodeInfo("node-a", "cloud", 1)
	infoA.Models = []protocol.ModelDescriptor{{ModelID: "qwen", InstanceID: "node-a/inst", Status: "ready"}}
	registerWithInferStream(s, infoA)
	infoB := nodeInfo("node-b", "cloud", 1)
	infoB.Models = []protocol.ModelDescriptor{{ModelID: "qwen", InstanceID: "node-b/inst", Status: "ready"}}
	registerWithInferStream(s, infoB)

	opts := RouteOptions{Weights: map[string]int{"node-a/inst": 90, "node-b/inst": 10}}
	const rounds = 2000
	firstA := 0
	for i := 0; i < rounds; i++ {
		cands := s.registry.FindCandidates("qwen", opts)
		if len(cands) != 2 {
			t.Fatalf("期望 2 个候选，实际 %d", len(cands))
		}
		if cands[0].InstanceID == "node-a/inst" {
			firstA++
		}
	}
	// 90:10 的权重下首选 node-a 的比例应显著高于 node-b。
	if firstA < 1700 || firstA > 1900 {
		t.Fatalf("加权随机分布异常：%d/%d 次命中高权重实例", firstA, rounds)
	}

	// 权重 0 表示该副本不接流量，必须整体排除。
	opts = RouteOptions{Weights: map[string]int{"node-a/inst": 0}}
	cands := s.registry.FindCandidates("qwen", opts)
	if len(cands) != 1 || cands[0].InstanceID != "node-b/inst" {
		t.Fatalf("权重 0 的实例应被排除，实际候选 %+v", cands)
	}
}

func TestFindCandidatesEdgeOverflow(t *testing.T) {
	s := newTestServer(t)
	edge := nodeInfo("edge-1", "edge", 1)
	edge.GPUs[0].UtilizationPercent = 90
	edge.Models = []protocol.ModelDescriptor{{ModelID: "qwen", InstanceID: "edge-1/inst", Status: "ready"}}
	registerWithInferStream(s, edge)

	cloud := nodeInfo("cloud-1", "cloud", 1)
	cloud.GPUs[0].UtilizationPercent = 95
	cloud.Models = []protocol.ModelDescriptor{{ModelID: "qwen", InstanceID: "cloud-1/inst", Status: "ready"}}
	registerWithInferStream(s, cloud)

	// 未开启溢出：按利用率升序，边端利用 90% 仍先于云端 95%。
	cands := s.registry.FindCandidates("qwen", RouteOptions{EdgeOverflowUtil: 0})
	if cands[0].NodeID != "edge-1" {
		t.Fatalf("关闭溢出时应按利用率排序，实际首选 %s", cands[0].NodeID)
	}

	// 开启溢出（阈值 80%）：边端 90% 已达阈值，被排到云端之后但不被剔除。
	cands = s.registry.FindCandidates("qwen", RouteOptions{EdgeOverflowUtil: 80})
	if len(cands) != 2 {
		t.Fatalf("溢出降权不应剔除候选，实际 %d 个", len(cands))
	}
	if cands[0].NodeID != "cloud-1" {
		t.Fatalf("边端溢出后应优先云端，实际首选 %s", cands[0].NodeID)
	}
}

// fakeControlStream 模拟节点侧的部署回执，用于验证滚动重启的成败与回滚。
type fakeControlStream struct {
	sess     *NodeSession
	deploy   func(req *ailoomv1.DeployModelRequest) *ailoomv1.DeployResult
	unload   func(req *ailoomv1.UnloadModelRequest) *ailoomv1.DeployResult
	deployN  int
	unloadN  int
	lastPort int
}

func (f *fakeControlStream) Send(frame *ailoomv1.HubControlFrame) error {
	switch p := frame.Payload.(type) {
	case *ailoomv1.HubControlFrame_DeployModel:
		f.deployN++
		res := f.deploy(p.DeployModel)
		f.lastPort = int(res.GetPort())
		go f.sess.DeliverDeployResult(frame.RequestId, res)
	case *ailoomv1.HubControlFrame_UnloadModel:
		f.unloadN++
		res := f.unload(p.UnloadModel)
		go f.sess.DeliverDeployResult(frame.RequestId, res)
	}
	return nil
}

func (f *fakeControlStream) Recv() (*ailoomv1.AgentControlFrame, error) { return nil, nil }
func (f *fakeControlStream) SetHeader(metadata.MD) error                { return nil }
func (f *fakeControlStream) SendHeader(metadata.MD) error               { return nil }
func (f *fakeControlStream) SetTrailer(metadata.MD)                     {}
func (f *fakeControlStream) Context() context.Context                   { return context.Background() }
func (f *fakeControlStream) SendMsg(any) error                          { return nil }
func (f *fakeControlStream) RecvMsg(any) error                          { return nil }

// fakeInferenceStream 只用于让节点具备推理流，从而进入路由候选集合。
type fakeInferenceStream struct{}

func (fakeInferenceStream) Send(*ailoomv1.InferenceHubFrame) error       { return nil }
func (fakeInferenceStream) Recv() (*ailoomv1.InferenceAgentFrame, error) { return nil, nil }
func (fakeInferenceStream) SetHeader(metadata.MD) error                  { return nil }
func (fakeInferenceStream) SendHeader(metadata.MD) error                 { return nil }
func (fakeInferenceStream) SetTrailer(metadata.MD)                       {}
func (fakeInferenceStream) Context() context.Context                     { return context.Background() }
func (fakeInferenceStream) SendMsg(any) error                            { return nil }
func (fakeInferenceStream) RecvMsg(any) error                            { return nil }

// registerWithInferStream 注册节点并挂上推理流，使其成为可路由节点。
func registerWithInferStream(s *Server, info protocol.NodeInfo) {
	sess := s.registry.RegisterControl(info, nil)
	sess.SetInferenceStream(fakeInferenceStream{})
}

func okResult(model string, port int) *ailoomv1.DeployResult {
	return &ailoomv1.DeployResult{ModelId: model, Ok: true, Runtime: "docker", InstanceId: "cid", Port: int32(port)}
}

// setupRestart 准备一个 running 单副本部署，返回可编排回执的 fake stream。
func setupRestart(t *testing.T, deploys []*ailoomv1.DeployResult) (*Server, *fakeControlStream, ServiceDeployment) {
	t.Helper()
	s := newTestServer(t)
	stream := &fakeControlStream{}
	sess := s.registry.RegisterControl(nodeInfo("node-a", "cloud", 2), stream)
	stream.sess = sess
	stream.deploy = func(req *ailoomv1.DeployModelRequest) *ailoomv1.DeployResult {
		if len(deploys) == 0 {
			return &ailoomv1.DeployResult{ModelId: req.GetModelId(), Ok: false, Error: "boom"}
		}
		res := deploys[0]
		deploys = deploys[1:]
		return res
	}
	stream.unload = func(req *ailoomv1.UnloadModelRequest) *ailoomv1.DeployResult {
		return &ailoomv1.DeployResult{ModelId: req.GetModelId(), Ok: true, Runtime: "docker"}
	}

	dep := ServiceDeployment{
		Name:     "svc",
		ModelID:  "qwen",
		Strategy: "spread",
		Weight:   100,
		Replicas: 1,
		Status:   "running",
		Revision: 1,
		ReplicaSet: []DeploymentReplica{{
			NodeID:     "node-a",
			InstanceID: protocol.DeployedInstanceID("node-a", "qwen", 0),
			Status:     "running",
		}},
	}
	created := s.store.AddDeployment(dep)
	return s, stream, created
}

func restartDeployment(t *testing.T, s *Server, id string) {
	t.Helper()
	rec := &recordingResponse{header: http.Header{}}
	req, _ := http.NewRequest(http.MethodPost, "/api/v1/deployments/restart",
		strings.NewReader(`{"id":"`+id+`"}`))
	s.handleDeploymentRestart(rec, req)
	if rec.status != http.StatusOK {
		t.Fatalf("rolling restart 返回 %d: %s", rec.status, rec.body.String())
	}
}

func TestRollingRestartSuccessAdvancesRevision(t *testing.T) {
	s, stream, dep := setupRestart(t, []*ailoomv1.DeployResult{okResult("qwen", 18001)})
	restartDeployment(t, s, dep.ID)

	if stream.unloadN != 1 || stream.deployN != 1 {
		t.Fatalf("期望 1 次卸载 + 1 次部署，实际 unload=%d deploy=%d", stream.unloadN, stream.deployN)
	}
	current, _ := s.store.GetDeployment(dep.ID)
	if current.Revision != 2 {
		t.Fatalf("滚动成功后 Revision 应前移到 2，实际 %d", current.Revision)
	}
	if current.Degraded || current.Status != "running" {
		t.Fatalf("滚动成功后不应 degraded，实际 status=%s degraded=%v", current.Status, current.Degraded)
	}
	if current.ReplicaSet[0].Port != 18001 {
		t.Fatalf("副本应记录 Agent 回传端口 18001，实际 %d", current.ReplicaSet[0].Port)
	}
}

func TestRollingRestartFailureRollsBack(t *testing.T) {
	// 第一次部署失败、回滚重试成功：副本恢复可用，但父记录必须标 degraded 且 Revision 不前移。
	fail := &ailoomv1.DeployResult{ModelId: "qwen", Ok: false, Error: "image pull failed"}
	s, stream, dep := setupRestart(t, []*ailoomv1.DeployResult{fail, okResult("qwen", 18001)})
	restartDeployment(t, s, dep.ID)

	if stream.deployN != 2 {
		t.Fatalf("失败后应回滚重试一次，实际部署次数 %d", stream.deployN)
	}
	current, _ := s.store.GetDeployment(dep.ID)
	if current.Revision != 1 {
		t.Fatalf("滚动失败时 Revision 不应前移，实际 %d", current.Revision)
	}
	if !current.Degraded {
		t.Fatal("滚动失败后父记录应标记 degraded")
	}
	if current.ReplicaSet[0].Status != "running" {
		t.Fatalf("回滚成功时副本应恢复 running，实际 %s", current.ReplicaSet[0].Status)
	}
	if !strings.Contains(current.ReplicaSet[0].LastError, "rolled back") {
		t.Fatalf("副本错误信息应说明已回滚，实际 %q", current.ReplicaSet[0].LastError)
	}
}

func TestRollingRestartAbortsAfterUnrecoverableFailure(t *testing.T) {
	// 两个副本：第一个失败且回滚也失败，第二个必须保持旧版本（不再被拆）。
	s := newTestServer(t)
	stream := &fakeControlStream{}
	sess := s.registry.RegisterControl(nodeInfo("node-a", "cloud", 2), stream)
	stream.sess = sess
	stream.deploy = func(req *ailoomv1.DeployModelRequest) *ailoomv1.DeployResult {
		return &ailoomv1.DeployResult{ModelId: req.GetModelId(), Ok: false, Error: "boom"}
	}
	stream.unload = func(req *ailoomv1.UnloadModelRequest) *ailoomv1.DeployResult {
		return &ailoomv1.DeployResult{ModelId: req.GetModelId(), Ok: true, Runtime: "docker"}
	}
	dep := s.store.AddDeployment(ServiceDeployment{
		Name: "svc", ModelID: "qwen", Status: "running", Revision: 1, Weight: 100,
		Replicas: 2,
		ReplicaSet: []DeploymentReplica{
			{NodeID: "node-a", InstanceID: protocol.DeployedInstanceID("node-a", "qwen", 0), Status: "running"},
			{NodeID: "node-a", InstanceID: protocol.DeployedInstanceID("node-a", "qwen", 1), Status: "running"},
		},
	})
	restartDeployment(t, s, dep.ID)

	if stream.unloadN != 1 {
		t.Fatalf("首个副本失败后应停止滚动，实际卸载次数 %d", stream.unloadN)
	}
	current, _ := s.store.GetDeployment(dep.ID)
	if current.Revision != 1 || !current.Degraded {
		t.Fatalf("失败应保持 Revision=1 且 degraded，实际 revision=%d degraded=%v", current.Revision, current.Degraded)
	}
	if current.ReplicaSet[0].Status != "failed" {
		t.Fatalf("首个副本应标 failed，实际 %s", current.ReplicaSet[0].Status)
	}
	if current.ReplicaSet[1].Status != "running" {
		t.Fatalf("未滚动的副本应保持 running，实际 %s", current.ReplicaSet[1].Status)
	}
}

// recordingResponse 是测试用的最小 http.ResponseWriter 实现。
type recordingResponse struct {
	header http.Header
	status int
	body   strings.Builder
}

func (r *recordingResponse) Header() http.Header { return r.header }
func (r *recordingResponse) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.body.Write(b)
}
func (r *recordingResponse) WriteHeader(status int) { r.status = status }
