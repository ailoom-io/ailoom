package hub

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/protocol"
)

// pendingInference 封装单次推理的响应通道，保证并发投递与取消关闭绝不触发 send on closed channel。
type pendingInference struct {
	ch     chan *ailoomv1.InferenceAgentFrame
	done   chan struct{}
	once   sync.Once
	mu     sync.Mutex
	closed bool
}

func newPendingInference() *pendingInference {
	return &pendingInference{
		ch:   make(chan *ailoomv1.InferenceAgentFrame, 64),
		done: make(chan struct{}),
	}
}

func (p *pendingInference) deliver(frame *ailoomv1.InferenceAgentFrame, isEnd bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	select {
	case p.ch <- frame:
	case <-p.done:
		return false
	}
	if isEnd {
		p.closed = true
		close(p.ch)
	}
	return true
}

func (p *pendingInference) close() {
	// 先关闭 done 唤醒可能阻塞在 ch<- 的投递协程，再拿锁关闭 ch，避免死锁与竞态。
	p.once.Do(func() { close(p.done) })
	p.mu.Lock()
	if !p.closed {
		p.closed = true
		close(p.ch)
	}
	p.mu.Unlock()
}

type pendingDeploy struct {
	ch       chan *ailoomv1.DeployResult
	activity chan struct{}
}

// NodeSession manages the active reverse gRPC streams for a single connected edge node.
type NodeSession struct {
	mu         sync.RWMutex
	info       protocol.NodeInfo
	certSerial string

	activeInferences int64

	kickOnce sync.Once
	kickCh   chan struct{}

	ctrlMu         sync.Mutex
	ctrlStream     ailoomv1.TunnelService_ControlStreamServer
	pendingActions map[string]chan *ailoomv1.ActionResult
	pendingDeploys map[string]*pendingDeploy

	inferMu           sync.Mutex
	inferStream       ailoomv1.TunnelService_InferenceStreamServer
	pendingInferences map[string]*pendingInference
}

func newNodeSession(info protocol.NodeInfo, ctrlStream ailoomv1.TunnelService_ControlStreamServer) *NodeSession {
	info.LastSeen = time.Now().UTC()
	return &NodeSession{
		info:              info,
		kickCh:            make(chan struct{}),
		ctrlStream:        ctrlStream,
		pendingActions:    make(map[string]chan *ailoomv1.ActionResult),
		pendingDeploys:    make(map[string]*pendingDeploy),
		pendingInferences: make(map[string]*pendingInference),
	}
}

func (s *NodeSession) SetCertSerial(serial string) {
	s.mu.Lock()
	s.certSerial = serial
	s.mu.Unlock()
}

func (s *NodeSession) CertSerial() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.certSerial
}

// Kick immediately signals the ControlStream and InferenceStream handlers to terminate with PermissionDenied.
func (s *NodeSession) Kick() {
	s.kickOnce.Do(func() {
		close(s.kickCh)
	})
}

func (s *NodeSession) Kicked() <-chan struct{} {
	return s.kickCh
}

func (s *NodeSession) Info() protocol.NodeInfo {
	s.mu.RLock()
	info := s.info
	s.mu.RUnlock()
	info.InferenceReady = s.HasInferenceStream()
	info.ActiveInferences = atomic.LoadInt64(&s.activeInferences)
	return info
}

func (s *NodeSession) ActiveInferences() int64 {
	return atomic.LoadInt64(&s.activeInferences)
}

// UpdateHeartbeat 刷新在线时间与遥测；models 非空时覆盖实例快照（Agent 是实例状态唯一来源）。
func (s *NodeSession) UpdateHeartbeat(gpus []protocol.GpuMetrics, models []protocol.ModelDescriptor) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.info.LastSeen = time.Now().UTC()
	if gpus != nil {
		s.info.GPUs = gpus
	}
	if models != nil {
		s.info.Models = models
	}
}

func (s *NodeSession) SendControl(frame *ailoomv1.HubControlFrame) error {
	s.ctrlMu.Lock()
	defer s.ctrlMu.Unlock()
	if s.ctrlStream == nil {
		return fmt.Errorf("control stream is closed")
	}
	return s.ctrlStream.Send(frame)
}

func (s *NodeSession) InvokeAction(ctx context.Context, actionName string, params map[string]string, timeoutMs int32) (*ailoomv1.ActionResult, error) {
	reqID := newRequestID()
	ch := make(chan *ailoomv1.ActionResult, 1)

	s.ctrlMu.Lock()
	if s.ctrlStream == nil {
		s.ctrlMu.Unlock()
		return nil, fmt.Errorf("node control stream unavailable")
	}
	s.pendingActions[reqID] = ch
	err := s.ctrlStream.Send(&ailoomv1.HubControlFrame{
		RequestId:       reqID,
		TimestampUnixMs: time.Now().UnixMilli(),
		TimeoutMs:       timeoutMs,
		Payload: &ailoomv1.HubControlFrame_InvokeAction{
			InvokeAction: &ailoomv1.InvokeActionRequest{
				ActionName: actionName,
				Params:     params,
			},
		},
	})
	s.ctrlMu.Unlock()

	if err != nil {
		s.deletePendingAction(reqID)
		return nil, fmt.Errorf("send invoke_action: %w", err)
	}

	select {
	case res, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("node disconnected before completing action")
		}
		return res, nil
	case <-ctx.Done():
		s.deletePendingAction(reqID)
		_ = s.SendControl(&ailoomv1.HubControlFrame{
			RequestId:       newRequestID(),
			TimestampUnixMs: time.Now().UnixMilli(),
			Payload: &ailoomv1.HubControlFrame_Cancel{
				Cancel: &ailoomv1.CancelRequest{
					TargetRequestId: reqID,
					Reason:          ctx.Err().Error(),
				},
			},
		})
		return nil, ctx.Err()
	}
}

func (s *NodeSession) DeliverActionResult(reqID string, res *ailoomv1.ActionResult) {
	s.ctrlMu.Lock()
	ch, ok := s.pendingActions[reqID]
	if ok {
		delete(s.pendingActions, reqID)
	}
	s.ctrlMu.Unlock()

	if ok {
		ch <- res
		close(ch)
	}
}

func (s *NodeSession) deletePendingAction(reqID string) {
	s.ctrlMu.Lock()
	delete(s.pendingActions, reqID)
	s.ctrlMu.Unlock()
}

// Deploy sends a DEPLOY_MODEL frame and waits for the matching DeployResult.
func (s *NodeSession) Deploy(ctx context.Context, req *ailoomv1.DeployModelRequest) (*ailoomv1.DeployResult, error) {
	return s.invokeDeploy(ctx, &ailoomv1.HubControlFrame{
		Payload: &ailoomv1.HubControlFrame_DeployModel{DeployModel: req},
	}, 0)
}

// DeployWithIdleTimeout sends a DEPLOY_MODEL frame and resets its stall timer whenever
// DeployProgress frames arrive from the Agent. A multi-hour download never times out
// as long as progress keeps arriving; only an idle stall exceeding idleTimeout fails.
func (s *NodeSession) DeployWithIdleTimeout(ctx context.Context, req *ailoomv1.DeployModelRequest, idleTimeout time.Duration) (*ailoomv1.DeployResult, error) {
	return s.invokeDeploy(ctx, &ailoomv1.HubControlFrame{
		Payload: &ailoomv1.HubControlFrame_DeployModel{DeployModel: req},
	}, idleTimeout)
}

// Unload sends an UNLOAD_MODEL frame and waits for the matching DeployResult.
func (s *NodeSession) Unload(ctx context.Context, req *ailoomv1.UnloadModelRequest) (*ailoomv1.DeployResult, error) {
	return s.invokeDeploy(ctx, &ailoomv1.HubControlFrame{
		Payload: &ailoomv1.HubControlFrame_UnloadModel{UnloadModel: req},
	}, 0)
}

func (s *NodeSession) invokeDeploy(ctx context.Context, frame *ailoomv1.HubControlFrame, idleTimeout time.Duration) (*ailoomv1.DeployResult, error) {
	reqID := newRequestID()
	pd := &pendingDeploy{
		ch:       make(chan *ailoomv1.DeployResult, 1),
		activity: make(chan struct{}, 1),
	}

	s.ctrlMu.Lock()
	if s.ctrlStream == nil {
		s.ctrlMu.Unlock()
		return nil, fmt.Errorf("node control stream unavailable")
	}
	s.pendingDeploys[reqID] = pd
	frame.RequestId = reqID
	frame.TimestampUnixMs = time.Now().UnixMilli()
	err := s.ctrlStream.Send(frame)
	s.ctrlMu.Unlock()

	if err != nil {
		s.deletePendingDeploy(reqID)
		return nil, fmt.Errorf("send deploy frame: %w", err)
	}

	var timer *time.Timer
	var timerC <-chan time.Time
	if idleTimeout > 0 {
		timer = time.NewTimer(idleTimeout)
		defer timer.Stop()
		timerC = timer.C
	}

	for {
		select {
		case res, ok := <-pd.ch:
			if !ok {
				return nil, fmt.Errorf("node disconnected before deploy result")
			}
			return res, nil
		case <-pd.activity:
			if timer != nil {
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(idleTimeout)
			}
		case <-timerC:
			s.deletePendingDeploy(reqID)
			return nil, fmt.Errorf("deploy stalled: no progress for %s", idleTimeout)
		case <-ctx.Done():
			s.deletePendingDeploy(reqID)
			return nil, ctx.Err()
		}
	}
}

// TouchDeploy resets the idle watchdog for an in-flight deployment when progress arrives.
func (s *NodeSession) TouchDeploy(reqID string) {
	if reqID == "" {
		return
	}
	s.ctrlMu.Lock()
	pd, ok := s.pendingDeploys[reqID]
	s.ctrlMu.Unlock()
	if ok {
		select {
		case pd.activity <- struct{}{}:
		default:
		}
	}
}

func (s *NodeSession) DeliverDeployResult(reqID string, res *ailoomv1.DeployResult) {
	s.ctrlMu.Lock()
	pd, ok := s.pendingDeploys[reqID]
	if ok {
		delete(s.pendingDeploys, reqID)
	}
	s.ctrlMu.Unlock()
	if ok {
		pd.ch <- res
		close(pd.ch)
	}
}

func (s *NodeSession) deletePendingDeploy(reqID string) {
	s.ctrlMu.Lock()
	delete(s.pendingDeploys, reqID)
	s.ctrlMu.Unlock()
}

func (s *NodeSession) SetInferenceStream(stream ailoomv1.TunnelService_InferenceStreamServer) {
	s.inferMu.Lock()
	defer s.inferMu.Unlock()
	s.inferStream = stream
}

func (s *NodeSession) ClearInferenceStream(stream ailoomv1.TunnelService_InferenceStreamServer) {
	s.inferMu.Lock()
	if s.inferStream != stream {
		s.inferMu.Unlock()
		return
	}
	s.inferStream = nil
	pending := make([]*pendingInference, 0, len(s.pendingInferences))
	for id, pi := range s.pendingInferences {
		pending = append(pending, pi)
		delete(s.pendingInferences, id)
		atomic.AddInt64(&s.activeInferences, -1)
	}
	s.inferMu.Unlock()
	for _, pi := range pending {
		pi.close()
	}
}

func (s *NodeSession) HasInferenceStream() bool {
	s.inferMu.Lock()
	defer s.inferMu.Unlock()
	return s.inferStream != nil
}

func (s *NodeSession) StartInference(start *ailoomv1.InferenceStart) (string, <-chan *ailoomv1.InferenceAgentFrame, error) {
	reqID := newRequestID()
	pi := newPendingInference()

	s.inferMu.Lock()
	if s.inferStream == nil {
		s.inferMu.Unlock()
		return "", nil, fmt.Errorf("node inference stream unavailable")
	}
	s.pendingInferences[reqID] = pi
	atomic.AddInt64(&s.activeInferences, 1)
	err := s.inferStream.Send(&ailoomv1.InferenceHubFrame{
		RequestId: reqID,
		Payload: &ailoomv1.InferenceHubFrame_Start{
			Start: start,
		},
	})
	s.inferMu.Unlock()

	if err != nil {
		s.EndInference(reqID)
		return "", nil, fmt.Errorf("send inference start: %w", err)
	}
	return reqID, pi.ch, nil
}

func (s *NodeSession) CancelInference(reqID, reason string) {
	s.inferMu.Lock()
	stream := s.inferStream
	if stream != nil {
		_ = stream.Send(&ailoomv1.InferenceHubFrame{
			RequestId: reqID,
			Payload: &ailoomv1.InferenceHubFrame_Cancel{
				Cancel: &ailoomv1.CancelRequest{
					TargetRequestId: reqID,
					Reason:          reason,
				},
			},
		})
	}
	s.inferMu.Unlock()
	s.EndInference(reqID)
}

func (s *NodeSession) DeliverInferenceFrame(frame *ailoomv1.InferenceAgentFrame) {
	s.inferMu.Lock()
	pi, ok := s.pendingInferences[frame.GetRequestId()]
	_, isEnd := frame.GetPayload().(*ailoomv1.InferenceAgentFrame_End)
	if ok && isEnd {
		delete(s.pendingInferences, frame.GetRequestId())
		atomic.AddInt64(&s.activeInferences, -1)
	}
	s.inferMu.Unlock()

	if !ok {
		return
	}
	pi.deliver(frame, isEnd)
}

func (s *NodeSession) EndInference(reqID string) {
	s.inferMu.Lock()
	pi, ok := s.pendingInferences[reqID]
	if ok {
		delete(s.pendingInferences, reqID)
		atomic.AddInt64(&s.activeInferences, -1)
	}
	s.inferMu.Unlock()
	if ok {
		pi.close()
	}
}

func (s *NodeSession) CloseControl(stream ailoomv1.TunnelService_ControlStreamServer) bool {
	s.ctrlMu.Lock()
	if s.ctrlStream != stream {
		s.ctrlMu.Unlock()
		return false
	}
	s.ctrlStream = nil
	for id, ch := range s.pendingActions {
		close(ch)
		delete(s.pendingActions, id)
	}
	for id, pd := range s.pendingDeploys {
		close(pd.ch)
		delete(s.pendingDeploys, id)
	}
	s.ctrlMu.Unlock()
	return true
}

func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
