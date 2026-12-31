package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
	"github.com/ailoom-io/ailoom/internal/protocol"
	"github.com/ailoom-io/ailoom/pkg/security"
	"github.com/ailoom-io/ailoom/pkg/telemetry"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
)

const (
	Version           = "0.2.7"
	nodeIDMetadataKey = "x-ailoom-node-id"
	BuiltinLogsAction = "__ailoom_logs"
	// deployedInstanceConcurrency 是 Hub 下发部署出来的实例的并发上限：
	// 容器真实并发能力未知，取与配置实例一致的默认值，避免把请求串行化。
	deployedInstanceConcurrency = 4
)

type Agent struct {
	cfg           *config.AgentConfig
	credsMu       sync.RWMutex
	creds         credentials.TransportCredentials
	certRenewLead time.Duration
	executor      *SafeExecutor
	proxy         *LocalAIProxy
	deployer      *Deployer
	collector     telemetry.Collector
	logger        *logging.Logger

	telMu        sync.Mutex
	lastTelErr   string
	telErrStreak int
}

func New(cfg *config.AgentConfig) (*Agent, error) {
	creds, err := security.NewClientCredentials(cfg.TLS)
	if err != nil {
		return nil, err
	}
	effectiveActions, err := cfg.EffectiveActions()
	if err != nil {
		return nil, err
	}
	exec, err := NewSafeExecutor(effectiveActions)
	if err != nil {
		return nil, err
	}
	collector, err := telemetry.New(cfg.Telemetry)
	if err != nil {
		return nil, err
	}
	logger, err := logging.New("agent:"+cfg.NodeID, cfg.LogFile, 500)
	if err != nil {
		return nil, err
	}
	return &Agent{
		cfg:       cfg,
		creds:     creds,
		executor:  exec,
		proxy:     NewLocalAIProxy(cfg.NodeID, cfg.AIBackends),
		deployer:  NewDeployer(cfg.NodeID, cfg.Docker, cfg.K8s, cfg.GPUAllow, logger),
		collector: collector,
		logger:    logger,
	}, nil
}

// Run maintains a persistent outbound gRPC connection to Hub with exponential backoff reconnect.
func (a *Agent) Run(ctx context.Context) error {
	defer a.deployer.Close()
	defer a.logger.Close()
	a.reconcileWorkloads(ctx)
	a.logger.Infof("starting node_id=%s version=%s hub=%s security=%s backends=%d actions=%d",
		a.cfg.NodeID, Version, a.cfg.HubAddr, a.creds.Info().SecurityProtocol, len(a.proxy.Descriptors()), len(a.executor.Descriptors()))

	backoff := time.Second
	const maxBackoff = 30 * time.Second

	for {
		if ctx.Err() != nil {
			a.logger.Infof("shutting down gracefully")
			return nil
		}

		connectedAt := time.Now()
		err := a.connectAndServe(ctx)
		if ctx.Err() != nil {
			a.logger.Infof("shutting down gracefully")
			return nil
		}

		// Reset backoff if the session stayed healthy for a while.
		if time.Since(connectedAt) > 15*time.Second {
			backoff = time.Second
		}
		a.logger.Warnf("tunnel disconnected (%v), reconnecting in %s...", err, backoff)

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
}

func (a *Agent) connectAndServe(ctx context.Context) error {
	a.credsMu.RLock()
	creds := a.creds
	a.credsMu.RUnlock()

	dialOpts := []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                20 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}

	conn, err := grpc.NewClient(a.cfg.HubAddr, dialOpts...)
	if err != nil {
		return fmt.Errorf("create grpc client: %w", err)
	}
	defer conn.Close()

	client := ailoomv1.NewTunnelServiceClient(conn)

	sessionCtx, cancelSession := context.WithCancel(ctx)
	defer cancelSession()

	ctrlStream, err := client.ControlStream(sessionCtx)
	if err != nil {
		return fmt.Errorf("open control stream: %w", err)
	}

	var ctrlSendMu sync.Mutex
	sendCtrl := func(frame *ailoomv1.AgentControlFrame) error {
		ctrlSendMu.Lock()
		defer ctrlSendMu.Unlock()
		return ctrlStream.Send(frame)
	}

	a.proxy.RefreshDiscoveredModels(sessionCtx)
	if err := sendCtrl(&ailoomv1.AgentControlFrame{
		RequestId:       "register",
		TimestampUnixMs: time.Now().UnixMilli(),
		Payload: &ailoomv1.AgentControlFrame_Register{
			Register: a.buildRegisterRequest(),
		},
	}); err != nil {
		return fmt.Errorf("send register frame: %w", err)
	}

	ackFrame, err := ctrlStream.Recv()
	if err != nil {
		return fmt.Errorf("recv register ack: %w", err)
	}
	ack := ackFrame.GetRegisterAck()
	if ack == nil || !ack.GetAccepted() {
		return fmt.Errorf("registration rejected by hub: %v", ack.GetMessage())
	}

	hbSec := int(ack.GetHeartbeatIntervalSec())
	if hbSec <= 0 {
		hbSec = 15
	}
	a.logger.Infof("registered with hub=%s (heartbeat=%ds)", a.cfg.HubAddr, hbSec)

	// Start heartbeat loop (sends an immediate telemetry snapshot on connect).
	go func() {
		sendHeartbeat := func() bool {
			a.proxy.RefreshDiscoveredModels(sessionCtx)
			gpus := a.collectProtoGPUs(sessionCtx)
			if err := sendCtrl(&ailoomv1.AgentControlFrame{
				TimestampUnixMs: time.Now().UnixMilli(),
				Payload: &ailoomv1.AgentControlFrame_Heartbeat{
					Heartbeat: &ailoomv1.Heartbeat{
						NodeId: a.cfg.NodeID,
						Gpus:   gpus,
						// 每次心跳带上实例快照，Hub 覆盖式更新，实例级 unhealthy 随心跳可见
						Models: a.proxy.Descriptors(),
						// 显式声明「本次快照完整」，空列表即代表实例已全部注销
						ModelsReported: true,
					},
				},
			}); err != nil {
				cancelSession()
				return false
			}
			return true
		}

		if !sendHeartbeat() {
			return
		}
		ticker := time.NewTicker(time.Duration(hbSec) * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				if !sendHeartbeat() {
					return
				}
			}
		}
	}()

	// Background mTLS client certificate auto-renewal (renews when <30d remaining and triggers seamless reconnect).
	go func() {
		check := func() {
			renewed, rerr := a.maybeRenewCert(sessionCtx, conn)
			if rerr != nil {
				a.logger.Warnf("certificate auto-renewal check failed: %v", rerr)
				return
			}
			if renewed {
				cancelSession()
			}
		}
		initTimer := time.NewTimer(250 * time.Millisecond)
		defer initTimer.Stop()
		select {
		case <-sessionCtx.Done():
			return
		case <-initTimer.C:
			check()
		}
		ticker := time.NewTicker(6 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-sessionCtx.Done():
				return
			case <-ticker.C:
				check()
			}
		}
	}()

	// Open separate InferenceStream on the same HTTP/2 connection so inference traffic
	// never blocks control heartbeats or action calls.
	errCh := make(chan error, 2)
	go func() {
		errCh <- a.runInferenceLoop(sessionCtx, client)
	}()
	go func() {
		errCh <- a.runControlRecvLoop(sessionCtx, ctrlStream, sendCtrl)
	}()

	err = <-errCh
	cancelSession()
	return err
}

func (a *Agent) runControlRecvLoop(
	ctx context.Context,
	ctrlStream ailoomv1.TunnelService_ControlStreamClient,
	sendCtrl func(*ailoomv1.AgentControlFrame) error,
) error {
	var cancelMu sync.Mutex
	activeActions := make(map[string]context.CancelFunc)

	for {
		frame, err := ctrlStream.Recv()
		if err == io.EOF {
			return fmt.Errorf("control stream closed by hub")
		}
		if err != nil {
			return fmt.Errorf("control stream recv: %w", err)
		}

		switch p := frame.GetPayload().(type) {
		case *ailoomv1.HubControlFrame_InvokeAction:
			reqID := frame.GetRequestId()
			actionCtx, cancel := context.WithCancel(ctx)
			if frame.GetTimeoutMs() > 0 {
				actionCtx, cancel = context.WithTimeout(ctx, time.Duration(frame.GetTimeoutMs())*time.Millisecond)
			}
			cancelMu.Lock()
			activeActions[reqID] = cancel
			cancelMu.Unlock()

			go func(id string, req *ailoomv1.InvokeActionRequest, runCtx context.Context, runCancel context.CancelFunc) {
				defer func() {
					runCancel()
					cancelMu.Lock()
					delete(activeActions, id)
					cancelMu.Unlock()
				}()

				if req.GetActionName() == BuiltinLogsAction {
					limit := 200
					if rawN := req.GetParams()["limit"]; rawN != "" {
						if parsed, err := strconv.Atoi(rawN); err == nil && parsed > 0 {
							limit = parsed
						}
					}
					payload, _ := json.Marshal(a.logger.Tail(limit))
					_ = sendCtrl(&ailoomv1.AgentControlFrame{
						RequestId:       id,
						TimestampUnixMs: time.Now().UnixMilli(),
						Payload: &ailoomv1.AgentControlFrame_ActionResult{
							ActionResult: &ailoomv1.ActionResult{
								ExitCode: 0,
								Stdout:   string(payload),
							},
						},
					})
					return
				}

				a.logger.Infof("executing whitelisted action=%s req_id=%s", req.GetActionName(), id)
				res := a.executor.Execute(runCtx, req.GetActionName(), req.GetParams())
				a.logger.Infof("completed action=%s exit_code=%d", req.GetActionName(), res.ExitCode)
				_ = sendCtrl(&ailoomv1.AgentControlFrame{
					RequestId:       id,
					TimestampUnixMs: time.Now().UnixMilli(),
					Payload: &ailoomv1.AgentControlFrame_ActionResult{
						ActionResult: &ailoomv1.ActionResult{
							ExitCode:     int32(res.ExitCode),
							Stdout:       res.Stdout,
							Stderr:       res.Stderr,
							ErrorMessage: res.ErrorMessage,
						},
					},
				})
			}(reqID, p.InvokeAction, actionCtx, cancel)

		case *ailoomv1.HubControlFrame_DeployModel:
			req := p.DeployModel
			go func(id string, req *ailoomv1.DeployModelRequest) {
				if !a.hasCapability("deploy") {
					a.logger.Warnf("rejected deploy model=%s: agent does not declare deploy capability", req.GetModelId())
					_ = sendCtrl(&ailoomv1.AgentControlFrame{
						RequestId:       id,
						TimestampUnixMs: time.Now().UnixMilli(),
						Payload: &ailoomv1.AgentControlFrame_DeployResult{
							DeployResult: &ailoomv1.DeployResult{
								ModelId: req.GetModelId(),
								Ok:      false,
								Error:   "agent does not declare deploy capability",
							},
						},
					})
					return
				}
				// 不对大权重下载设硬总超时；随会话上下文取消，并由下载读取看门狗与 Hub 进度保活看门狗检测卡死。
				deployCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				replicaIndex := int(req.GetReplicaIndex())
				a.logger.Infof("deploy model=%s engine=%s replica=%d gpus=%v sha256=%q source=%q",
					req.GetModelId(), req.GetEngine(), replicaIndex, req.GetGpus(), req.GetSha256(), req.GetSourceUrl())
				progressFn := func(stage string, pct float32, msg string) {
					_ = sendCtrl(&ailoomv1.AgentControlFrame{
						RequestId:       id,
						TimestampUnixMs: time.Now().UnixMilli(),
						Payload: &ailoomv1.AgentControlFrame_DeployProgress{
							DeployProgress: &ailoomv1.DeployProgress{
								ModelId:         req.GetModelId(),
								Stage:           stage,
								ProgressPercent: pct,
								Message:         msg,
							},
						},
					})
				}
				out := a.deployer.Deploy(deployCtx, req.GetModelId(), req.GetSourceUrl(), req.GetEngine(), req.GetSha256(), req.GetGpus(), int(req.GetPort()), replicaIndex, progressFn)
				res := &ailoomv1.DeployResult{
					ModelId:      req.GetModelId(),
					Ok:           out.Err == nil,
					Runtime:      out.Runtime,
					InstanceId:   out.InstanceID,
					AssignedGpus: int32(out.AssignedGPUs),
					Port:         int32(out.Port),
				}
				if out.Err != nil {
					res.Error = out.Err.Error()
					a.logger.Warnf("deploy failed model=%s replica=%d: %v", req.GetModelId(), replicaIndex, out.Err)
				} else {
					// 注册为可路由实例：Hub 按 protocol.DeployedInstanceID 约定的标识直接命中，
					// 否则部署出来的模型既不在 /v1/models 也无法承接流量。
					backendCfg := config.AIBackendConfig{
						Name:           protocol.DeployedInstanceName(req.GetModelId(), replicaIndex),
						Engine:         req.GetEngine(),
						Endpoint:       fmt.Sprintf("http://127.0.0.1:%d", out.Port),
						Models:         []string{req.GetModelId()},
						MaxConcurrency: deployedInstanceConcurrency,
					}
					if out.Runtime == "simulated" {
						a.proxy.AddSimulatedInstance(backendCfg)
					} else {
						a.proxy.AddInstance(backendCfg)
					}
					a.logger.Infof("deploy ready model=%s replica=%d runtime=%s port=%d instance=%s",
						req.GetModelId(), replicaIndex, out.Runtime, out.Port, out.InstanceID)
				}
				_ = sendCtrl(&ailoomv1.AgentControlFrame{
					RequestId:       id,
					TimestampUnixMs: time.Now().UnixMilli(),
					Payload:         &ailoomv1.AgentControlFrame_DeployResult{DeployResult: res},
				})
			}(frame.GetRequestId(), req)

		case *ailoomv1.HubControlFrame_UnloadModel:
			req := p.UnloadModel
			go func(id string, req *ailoomv1.UnloadModelRequest) {
				if !a.hasCapability("deploy") {
					a.logger.Warnf("rejected unload model=%s: agent does not declare deploy capability", req.GetModelId())
					_ = sendCtrl(&ailoomv1.AgentControlFrame{
						RequestId:       id,
						TimestampUnixMs: time.Now().UnixMilli(),
						Payload: &ailoomv1.AgentControlFrame_DeployResult{
							DeployResult: &ailoomv1.DeployResult{
								ModelId: req.GetModelId(),
								Ok:      false,
								Error:   "agent does not declare deploy capability",
							},
						},
					})
					return
				}
				unloadCtx, cancel := context.WithTimeout(ctx, time.Minute)
				defer cancel()
				replicaIndex := int(req.GetReplicaIndex())
				a.logger.Infof("unload model=%s replica=%d purge=%v", req.GetModelId(), replicaIndex, req.GetPurgeRuntime())
				out := a.deployer.Unload(unloadCtx, req.GetModelId(), replicaIndex)
				// 无论容器是否真的删除，都要注销实例，避免 Hub 继续往死实例上路由。
				a.proxy.RemoveInstance(protocol.DeployedInstanceID(a.cfg.NodeID, req.GetModelId(), replicaIndex))
				res := &ailoomv1.DeployResult{
					ModelId: req.GetModelId(),
					Ok:      out.Err == nil,
					Runtime: out.Runtime,
				}
				if out.Err != nil {
					res.Error = out.Err.Error()
					a.logger.Warnf("unload failed model=%s replica=%d: %v", req.GetModelId(), replicaIndex, out.Err)
				}
				_ = sendCtrl(&ailoomv1.AgentControlFrame{
					RequestId:       id,
					TimestampUnixMs: time.Now().UnixMilli(),
					Payload:         &ailoomv1.AgentControlFrame_DeployResult{DeployResult: res},
				})
			}(frame.GetRequestId(), req)

		case *ailoomv1.HubControlFrame_Cancel:
			targetID := p.Cancel.GetTargetRequestId()
			cancelMu.Lock()
			if cancel, ok := activeActions[targetID]; ok {
				cancel()
			}
			cancelMu.Unlock()
		}
	}
}

func (a *Agent) runInferenceLoop(ctx context.Context, client ailoomv1.TunnelServiceClient) error {
	mdCtx := metadata.AppendToOutgoingContext(ctx, nodeIDMetadataKey, a.cfg.NodeID)
	stream, err := client.InferenceStream(mdCtx)
	if err != nil {
		return fmt.Errorf("open inference stream: %w", err)
	}

	var sendMu sync.Mutex
	sendInfer := func(frame *ailoomv1.InferenceAgentFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(frame)
	}

	var cancelMu sync.Mutex
	activeInferences := make(map[string]context.CancelFunc)

	for {
		frame, err := stream.Recv()
		if err == io.EOF {
			return fmt.Errorf("inference stream closed by hub")
		}
		if err != nil {
			return fmt.Errorf("inference stream recv: %w", err)
		}

		switch p := frame.GetPayload().(type) {
		case *ailoomv1.InferenceHubFrame_Start:
			reqID := frame.GetRequestId()
			inferCtx, cancel := context.WithCancel(ctx)
			cancelMu.Lock()
			activeInferences[reqID] = cancel
			cancelMu.Unlock()

			go func(id string, start *ailoomv1.InferenceStart, runCtx context.Context, runCancel context.CancelFunc) {
				defer func() {
					runCancel()
					cancelMu.Lock()
					delete(activeInferences, id)
					cancelMu.Unlock()
				}()
				a.proxy.StreamForward(runCtx, id, start, sendInfer)
			}(reqID, p.Start, inferCtx, cancel)

		case *ailoomv1.InferenceHubFrame_Cancel:
			targetID := p.Cancel.GetTargetRequestId()
			cancelMu.Lock()
			if cancel, ok := activeInferences[targetID]; ok {
				cancel()
			}
			cancelMu.Unlock()
		}
	}
}

// hasCapability 按与 Hub 一致的规则校验节点自身能力，防止未授权节点执行部署或卸载指令。
func (a *Agent) hasCapability(cap string) bool {
	if len(a.cfg.Capabilities) > 0 {
		for _, c := range a.cfg.Capabilities {
			if c == cap {
				return true
			}
		}
		return false
	}
	switch cap {
	case "deploy":
		return a.cfg.Role == "cloud"
	case "infer":
		return len(a.cfg.AIBackends) > 0
	case "actions":
		return len(a.executor.Descriptors()) > 0
	default:
		return false
	}
}

func (a *Agent) buildRegisterRequest() *ailoomv1.RegisterNodeRequest {
	actions := make([]*ailoomv1.ActionDescriptor, 0, len(a.executor.Descriptors()))
	for _, d := range a.executor.Descriptors() {
		actions = append(actions, &ailoomv1.ActionDescriptor{
			Name:        d.Name,
			Description: d.Description,
			ParamNames:  d.ParamNames,
		})
	}
	models := make([]*ailoomv1.ModelDescriptor, 0, len(a.cfg.AIBackends))
	models = append(models, a.proxy.Descriptors()...)
	role := ailoomv1.NodeRole_NODE_ROLE_EDGE
	if a.cfg.Role == "cloud" {
		role = ailoomv1.NodeRole_NODE_ROLE_CLOUD
	}
	gpuAllow := make([]int32, len(a.cfg.GPUAllow))
	for i, id := range a.cfg.GPUAllow {
		gpuAllow[i] = int32(id)
	}
	return &ailoomv1.RegisterNodeRequest{
		NodeId:       a.cfg.NodeID,
		AgentVersion: Version,
		Role:         role,
		Capabilities: a.cfg.Capabilities,
		GpuAllow:     gpuAllow,
		Labels:       a.cfg.Labels,
		Models:       models,
		Actions:      actions,
	}
}

func (a *Agent) reconcileWorkloads(ctx context.Context) {
	if !a.hasCapability("deploy") || a.deployer == nil {
		return
	}
	survived := a.deployer.Reconcile(ctx)
	for _, w := range survived {
		a.proxy.AddInstance(config.AIBackendConfig{
			Name:           protocol.DeployedInstanceName(w.ModelID, w.ReplicaIndex),
			Engine:         w.Engine,
			Endpoint:       fmt.Sprintf("http://127.0.0.1:%d", w.HostPort),
			Models:         []string{w.ModelID},
			MaxConcurrency: deployedInstanceConcurrency,
		})
		a.logger.Infof("reconciled surviving workload runtime=%s model=%s replica=%d port=%d instance=%s",
			w.Runtime, w.ModelID, w.ReplicaIndex, w.HostPort, w.InstanceID)
	}
}

func (a *Agent) collectProtoGPUs(ctx context.Context) []*ailoomv1.GpuMetrics {
	if a.collector == nil {
		return nil
	}
	metrics, err := a.collector.Collect(ctx)
	a.telMu.Lock()
	if err != nil {
		msg := err.Error()
		if msg == a.lastTelErr {
			a.telErrStreak++
		} else {
			a.lastTelErr = msg
			a.telErrStreak = 1
		}
		streak := a.telErrStreak
		a.telMu.Unlock()
		// 首次报错或每隔 10 次重复报错输出一条摘要，避免独显休眠期每 15s 刷屏。
		if streak == 1 || streak%10 == 0 {
			if len(metrics) > 0 {
				a.logger.Warnf("telemetry collect warning (streak=%d, retaining cached GPU snapshot): %v", streak, err)
			} else {
				a.logger.Warnf("telemetry collect warning (streak=%d): %v", streak, err)
			}
		}
		if len(metrics) == 0 {
			return nil
		}
	} else {
		prevStreak := a.telErrStreak
		a.lastTelErr = ""
		a.telErrStreak = 0
		a.telMu.Unlock()
		if prevStreak > 0 {
			a.logger.Infof("telemetry collector recovered after %d warning(s)", prevStreak)
		}
	}
	out := make([]*ailoomv1.GpuMetrics, 0, len(metrics))
	allowed := make(map[int]bool, len(a.cfg.GPUAllow))
	for _, id := range a.cfg.GPUAllow {
		allowed[id] = true
	}
	for _, m := range metrics {
		// 授权卡池之外的卡不上报，Hub 看到的即平台可用资源
		if len(allowed) > 0 && !allowed[m.Index] {
			continue
		}
		out = append(out, &ailoomv1.GpuMetrics{
			Index:              int32(m.Index),
			Name:               m.Name,
			VramUsedMb:         m.VRAMUsedMB,
			VramTotalMb:        m.VRAMTotalMB,
			UtilizationPercent: m.UtilizationPercent,
			TemperatureC:       m.TemperatureC,
		})
	}
	return out
}
