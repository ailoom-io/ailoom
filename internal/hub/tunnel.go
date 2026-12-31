package hub

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"strings"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/protocol"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
)

const NodeIDMetadataKey = "x-ailoom-node-id"

type tunnelService struct {
	ailoomv1.UnimplementedTunnelServiceServer
	hub *Server
}

// verifyPeerNodeCert enforces mTLS identity binding (cert CN == node_id) and checks certificate revocation.
// When running in insecure dev mode (no peer TLS certificate), verification is skipped.
func (t *tunnelService) verifyPeerNodeCert(ctx context.Context, nodeID string) (string, error) {
	p, ok := peer.FromContext(ctx)
	if !ok || p == nil || p.AuthInfo == nil {
		return "", nil
	}
	tlsInfo, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok {
		return "", nil
	}
	var cert *x509.Certificate
	if len(tlsInfo.State.VerifiedChains) > 0 && len(tlsInfo.State.VerifiedChains[0]) > 0 {
		cert = tlsInfo.State.VerifiedChains[0][0]
	} else if len(tlsInfo.State.PeerCertificates) > 0 {
		cert = tlsInfo.State.PeerCertificates[0]
	}
	if cert == nil {
		return "", nil
	}
	cn := strings.TrimSpace(cert.Subject.CommonName)
	serialHex := strings.ToLower(cert.SerialNumber.Text(16))
	if cn != nodeID {
		t.hub.logger.Warnf("rejected node connection: cert CN=%q does not match claimed node_id=%q (serial=%s)", cn, nodeID, serialHex)
		return "", status.Errorf(codes.PermissionDenied, "client certificate CN %q does not match node_id %q", cn, nodeID)
	}
	if t.hub.store.IsCertRevoked(serialHex) {
		t.hub.logger.Warnf("rejected revoked node certificate: node=%q serial=%s", nodeID, serialHex)
		return "", status.Errorf(codes.PermissionDenied, "client certificate for node %q has been revoked", nodeID)
	}
	checkCertExpiryAlert(t.hub.alerts, nodeID, cert)
	return serialHex, nil
}

func (t *tunnelService) ControlStream(stream ailoomv1.TunnelService_ControlStreamServer) error {
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	reg := first.GetRegister()
	if reg == nil || reg.GetNodeId() == "" {
		return status.Error(codes.InvalidArgument, "first control frame must be RegisterNodeRequest with non-empty node_id")
	}

	certSerial, err := t.verifyPeerNodeCert(stream.Context(), reg.GetNodeId())
	if err != nil {
		return err
	}

	role := "edge"
	if reg.GetRole() == ailoomv1.NodeRole_NODE_ROLE_CLOUD {
		role = "cloud"
	}
	info := protocol.NodeInfo{
		NodeID:       reg.GetNodeId(),
		AgentVersion: reg.GetAgentVersion(),
		Role:         role,
		Capabilities: normalizeCapabilities(reg.GetCapabilities(), role, len(reg.GetModels()), len(reg.GetActions())),
		GPUAllow:     toProtocolInts(reg.GetGpuAllow()),
		Labels:       reg.GetLabels(),
		Models:       toProtocolModels(reg.GetModels()),
		Actions:      toProtocolActions(reg.GetActions()),
	}

	sess := t.hub.registry.RegisterControl(info, stream)
	if certSerial != "" {
		sess.SetCertSerial(certSerial)
	}
	t.hub.alerts.Resolve(AlertNodeOffline, info.NodeID)
	t.hub.metrics.SampleNow()
	defer func() {
		if t.hub.registry.UnregisterControl(info.NodeID, stream) {
			t.hub.alerts.Raise(AlertNodeOffline, info.NodeID, "critical", "node "+info.NodeID+" disconnected from control stream")
			t.hub.logger.Infof("node disconnected: %s", info.NodeID)
		}
	}()

	if err := sess.SendControl(&ailoomv1.HubControlFrame{
		RequestId:       first.GetRequestId(),
		TimestampUnixMs: time.Now().UnixMilli(),
		Payload: &ailoomv1.HubControlFrame_RegisterAck{
			RegisterAck: &ailoomv1.RegisterNodeAck{
				Accepted:             true,
				Message:              "registered",
				HeartbeatIntervalSec: int32(t.hub.cfg.HeartbeatIntervalSec),
			},
		},
	}); err != nil {
		return fmt.Errorf("send register ack: %w", err)
	}

	t.hub.logger.Infof("node registered: id=%s version=%s actions=%d instances=%d",
		info.NodeID, info.AgentVersion, len(info.Actions), len(info.Models))

	type recvResult struct {
		frame *ailoomv1.AgentControlFrame
		err   error
	}
	recvCh := make(chan recvResult, 1)
	go func() {
		for {
			frame, rerr := stream.Recv()
			select {
			case recvCh <- recvResult{frame: frame, err: rerr}:
			case <-sess.Kicked():
				return
			case <-stream.Context().Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	for {
		var frame *ailoomv1.AgentControlFrame
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-sess.Kicked():
			return status.Errorf(codes.PermissionDenied, "node %q session revoked by administrator", info.NodeID)
		case res := <-recvCh:
			if res.err == io.EOF {
				return nil
			}
			if res.err != nil {
				return res.err
			}
			frame = res.frame
		}

		switch p := frame.GetPayload().(type) {
		case *ailoomv1.AgentControlFrame_Heartbeat:
			// models_reported 明确本次是否携带完整实例快照：
			// 上报且为空表示实例全部注销（需要清空），未上报则保留已有实例（旧 Agent）。
			var models []protocol.ModelDescriptor
			if p.Heartbeat.GetModelsReported() {
				models = toProtocolModels(p.Heartbeat.GetModels())
				if models == nil {
					models = []protocol.ModelDescriptor{}
				}
			}
			hadGPUs := len(sess.Info().GPUs) > 0
			gpus := toProtocolGPUs(p.Heartbeat.GetGpus())
			sess.UpdateHeartbeat(gpus, models)
			if !hadGPUs && len(gpus) > 0 {
				t.hub.metrics.SampleNow()
			}
		case *ailoomv1.AgentControlFrame_ActionResult:
			sess.DeliverActionResult(frame.GetRequestId(), p.ActionResult)
		case *ailoomv1.AgentControlFrame_DeployProgress:
			prog := p.DeployProgress
			sess.TouchDeploy(frame.GetRequestId())
			t.hub.logger.Infof("deploy progress node=%s model=%s stage=%s pct=%.1f%% msg=%s",
				info.NodeID, prog.GetModelId(), prog.GetStage(),
				prog.GetProgressPercent(), prog.GetMessage())
			t.hub.updateDeploymentProgress(info.NodeID, prog.GetModelId(), prog.GetStage(), prog.GetProgressPercent(), prog.GetMessage())
		case *ailoomv1.AgentControlFrame_DeployResult:
			res := p.DeployResult
			t.hub.logger.Infof("deploy result node=%s model=%s ok=%v runtime=%s instance=%s err=%s",
				info.NodeID, res.GetModelId(), res.GetOk(), res.GetRuntime(), res.GetInstanceId(), res.GetError())
			sess.DeliverDeployResult(frame.GetRequestId(), res)
		}
	}
}

func (t *tunnelService) InferenceStream(stream ailoomv1.TunnelService_InferenceStreamServer) error {
	md, ok := metadata.FromIncomingContext(stream.Context())
	if !ok {
		return status.Error(codes.InvalidArgument, "missing metadata")
	}
	vals := md.Get(NodeIDMetadataKey)
	if len(vals) == 0 || vals[0] == "" {
		return status.Errorf(codes.InvalidArgument, "missing %s metadata", NodeIDMetadataKey)
	}
	nodeID := vals[0]
	if _, err := t.verifyPeerNodeCert(stream.Context(), nodeID); err != nil {
		return err
	}

	sess, exists := t.hub.registry.Get(nodeID)
	if !exists {
		return status.Errorf(codes.FailedPrecondition, "node %q must register ControlStream before InferenceStream", nodeID)
	}

	sess.SetInferenceStream(stream)
	defer sess.ClearInferenceStream(stream)

	t.hub.logger.Infof("inference stream attached: node=%s", nodeID)

	type inferRecv struct {
		frame *ailoomv1.InferenceAgentFrame
		err   error
	}
	recvCh := make(chan inferRecv, 1)
	go func() {
		for {
			frame, rerr := stream.Recv()
			select {
			case recvCh <- inferRecv{frame: frame, err: rerr}:
			case <-sess.Kicked():
				return
			case <-stream.Context().Done():
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	for {
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-sess.Kicked():
			return status.Errorf(codes.PermissionDenied, "node %q session revoked by administrator", nodeID)
		case res := <-recvCh:
			if res.err == io.EOF {
				return nil
			}
			if res.err != nil {
				return res.err
			}
			sess.DeliverInferenceFrame(res.frame)
		}
	}
}

// normalizeCapabilities 归一化节点能力声明。未显式声明时按现有资产推导，
// 保证只配置了 ai_backends 的旧式配置也能正常参与推理路由。
func normalizeCapabilities(declared []string, role string, modelCount, actionCount int) []string {
	if len(declared) > 0 {
		out := make([]string, 0, len(declared))
		seen := make(map[string]bool, len(declared))
		for _, c := range declared {
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			out = append(out, c)
		}
		return out
	}
	caps := make([]string, 0, 3)
	if modelCount > 0 {
		caps = append(caps, "infer")
	}
	if role == "cloud" {
		caps = append(caps, "deploy")
	}
	if actionCount > 0 {
		caps = append(caps, "actions")
	}
	return caps
}

func toProtocolInts(in []int32) []int {
	if len(in) == 0 {
		return nil
	}
	out := make([]int, len(in))
	for i, v := range in {
		out[i] = int(v)
	}
	return out
}

func toProtocolModels(in []*ailoomv1.ModelDescriptor) []protocol.ModelDescriptor {
	if len(in) == 0 {
		return nil
	}
	out := make([]protocol.ModelDescriptor, 0, len(in))
	for _, m := range in {
		out = append(out, protocol.ModelDescriptor{
			ModelID:        m.GetModelId(),
			InstanceID:     m.GetInstanceId(),
			Backend:        m.GetBackend(),
			Engine:         m.GetEngine(),
			Protocol:       inferenceProtocolName(m.GetProtocol()),
			Endpoint:       m.GetEndpoint(),
			MaxConcurrency: int(m.GetMaxConcurrency()),
			Models:         m.GetModels(),
			Status:         m.GetStatus(),
		})
	}
	return out
}

// inferenceProtocolName 把协议枚举归一化为配置层字符串，UNSPECIFIED 按 openai_http 处理。
func inferenceProtocolName(p ailoomv1.InferenceProtocol) string {
	switch p {
	case ailoomv1.InferenceProtocol_INFERENCE_PROTOCOL_TRITON_V2:
		return "triton_v2"
	default:
		return "openai_http"
	}
}

func toProtocolActions(in []*ailoomv1.ActionDescriptor) []protocol.ActionDescriptor {
	out := make([]protocol.ActionDescriptor, 0, len(in))
	for _, a := range in {
		out = append(out, protocol.ActionDescriptor{
			Name:        a.GetName(),
			Description: a.GetDescription(),
			ParamNames:  a.GetParamNames(),
		})
	}
	return out
}

func toProtocolGPUs(in []*ailoomv1.GpuMetrics) []protocol.GpuMetrics {
	out := make([]protocol.GpuMetrics, 0, len(in))
	for _, g := range in {
		out = append(out, protocol.GpuMetrics{
			Index:              int(g.GetIndex()),
			Name:               g.GetName(),
			VRAMUsedMB:         g.GetVramUsedMb(),
			VRAMTotalMB:        g.GetVramTotalMb(),
			UtilizationPercent: g.GetUtilizationPercent(),
			TemperatureC:       g.GetTemperatureC(),
		})
	}
	return out
}
