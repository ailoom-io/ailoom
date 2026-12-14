package hub

import (
	"math/rand"
	"sort"
	"sync"
	"time"

	ailoomv1 "github.com/ailoom-io/ailoom/gen/go/ailoom/v1"
	"github.com/ailoom-io/ailoom/internal/protocol"
)

// Registry tracks online node sessions, their advertised capabilities, and
// per-model circuit-breaker state used by the inference router.
type Registry struct {
	mu       sync.RWMutex
	sessions map[string]*NodeSession
	blocked  map[string]time.Time // nodeID + "\x00" + modelID → 熔断截止时间
}

func NewRegistry() *Registry {
	return &Registry{
		sessions: make(map[string]*NodeSession),
		blocked:  make(map[string]time.Time),
	}
}

func (r *Registry) RegisterControl(info protocol.NodeInfo, stream ailoomv1.TunnelService_ControlStreamServer) *NodeSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess := newNodeSession(info, stream)
	r.sessions[info.NodeID] = sess
	// 节点重新注册说明它已恢复，清掉该节点所有熔断记录
	prefix := info.NodeID + "\x00"
	for k := range r.blocked {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			delete(r.blocked, k)
		}
	}
	return sess
}

func (r *Registry) UnregisterControl(nodeID string, stream ailoomv1.TunnelService_ControlStreamServer) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess, ok := r.sessions[nodeID]
	if !ok {
		return false
	}
	if sess.CloseControl(stream) {
		delete(r.sessions, nodeID)
		return true
	}
	return false
}

func (r *Registry) Get(nodeID string) (*NodeSession, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	sess, ok := r.sessions[nodeID]
	return sess, ok
}

func (r *Registry) List() []protocol.NodeInfo {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]protocol.NodeInfo, 0, len(r.sessions))
	for _, s := range r.sessions {
		out = append(out, s.Info())
	}
	return out
}

// HasCapability reports whether a node declared (or derived) the given capability.
func HasCapability(info protocol.NodeInfo, capability string) bool {
	for _, c := range info.Capabilities {
		if c == capability {
			return true
		}
	}
	return false
}

// Candidate 表示一次推理路由候选：节点会话 + 该节点上的具体推理实例。
// InstanceID 为空表示交给 Agent 按 model 自选实例（旧 Agent 兼容路径）。
type Candidate struct {
	NodeID     string
	InstanceID string
	Session    *NodeSession
	Weight     int  // 灰度权重；缺省 100，0 已在候选生成时排除
	Overflow   bool // 边端利用率已达阈值：只降权，不剔除
}

func blockKey(nodeID, instanceID, modelID string) string {
	return nodeID + "\x00" + instanceID + "\x00" + modelID
}

// instanceIDOf 归一化实例标识：旧 Agent 未上报 instance_id 时按 <node>/<model> 合成。
func instanceIDOf(nodeID string, m protocol.ModelDescriptor) string {
	if m.InstanceID != "" {
		return m.InstanceID
	}
	return nodeID + "/" + m.ModelID
}

// MarkModelFailure opens a circuit breaker for one node/instance/model triple.
func (r *Registry) MarkModelFailure(nodeID, instanceID, modelID string, window time.Duration) {
	if window <= 0 {
		window = 60 * time.Second
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blocked[blockKey(nodeID, instanceID, modelID)] = time.Now().Add(window)
}

func (r *Registry) isBlockedLocked(nodeID, instanceID, modelID string, now time.Time) bool {
	key := blockKey(nodeID, instanceID, modelID)
	until, ok := r.blocked[key]
	if !ok {
		return false
	}
	if now.After(until) {
		delete(r.blocked, key)
		return false
	}
	return true
}

// FindCandidates returns online inference candidates for a model, ordered by
// traffic policy then GPU utilization and in-flight request count.
// Exact instance matches win; if no instance advertises the model, every
// inference-capable node is eligible.
//
// 权重 0 的实例直接排除（灰度下线）；权重不同的候选之间做加权随机；
// 边端节点的平均利用率达到溢出阈值时被整体排到云端之后（降权而非剔除）。
func (r *Registry) FindCandidates(modelID string, opts RouteOptions) []Candidate {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()

	var exact, fallback []Candidate
	for _, sess := range r.sessions {
		if !sess.HasInferenceStream() {
			continue
		}
		info := sess.Info()
		if !HasCapability(info, "infer") {
			continue
		}

		matched := false
		// servesModel 表示节点已声明承载该模型的实例（可能因权重 0 / 故障 / 熔断被排除）：
		// 此时该节点不再是「不知道自己有什么模型」的旧 Agent，不能退化成整节点候选。
		servesModel := false
		for _, m := range info.Models {
			if !m.ServesModel(modelID) {
				continue
			}
			servesModel = true
			// 只认状态 ready 的实例，故障实例不参与精确命中
			if !m.Ready() {
				continue
			}
			instanceID := instanceIDOf(info.NodeID, m)
			if r.isBlockedLocked(info.NodeID, instanceID, modelID, now) {
				continue
			}
			// 权重 0 表示该副本不接流量（灰度放量/回退的手动开关）
			if weight, ok := opts.Weights[instanceID]; ok && weight <= 0 {
				continue
			}
			exact = append(exact, Candidate{
				NodeID:     info.NodeID,
				InstanceID: instanceID,
				Session:    sess,
				Weight:     candidateWeight(opts.Weights, instanceID),
				Overflow:   isOverflow(info, opts.EdgeOverflowUtil),
			})
			matched = true
		}
		if matched || servesModel {
			continue
		}
		if r.isBlockedLocked(info.NodeID, "", modelID, now) {
			continue
		}
		fallback = append(fallback, Candidate{
			NodeID:   info.NodeID,
			Session:  sess,
			Weight:   candidateWeight(opts.Weights, ""),
			Overflow: isOverflow(info, opts.EdgeOverflowUtil),
		})
	}

	candidates := exact
	if len(candidates) == 0 {
		candidates = fallback
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		ii, jj := candidates[i].Session.Info(), candidates[j].Session.Info()
		ui, uj := avgGPUUtil(ii), avgGPUUtil(jj)
		if ui != uj {
			return ui < uj
		}
		if ii.ActiveInferences != jj.ActiveInferences {
			return ii.ActiveInferences < jj.ActiveInferences
		}
		if ii.NodeID != jj.NodeID {
			return ii.NodeID < jj.NodeID
		}
		return candidates[i].InstanceID < candidates[j].InstanceID
	})

	// 溢出候选整体后置，保证云端优先；两组内部各自按权重随机。
	var normal, overflow []Candidate
	for _, c := range candidates {
		if c.Overflow {
			overflow = append(overflow, c)
			continue
		}
		normal = append(normal, c)
	}
	ordered := make([]Candidate, 0, len(candidates))
	ordered = append(ordered, weightedOrder(normal)...)
	ordered = append(ordered, weightedOrder(overflow)...)
	return ordered
}

// candidateWeight 返回实例权重；未配置按 100 处理（与未部署实例一致）。
func candidateWeight(weights map[string]int, instanceID string) int {
	if w, ok := weights[instanceID]; ok {
		return w
	}
	return 100
}

// isOverflow 报告节点是否已达边端溢出阈值（只对 edge 角色生效）。
func isOverflow(info protocol.NodeInfo, threshold float64) bool {
	if threshold <= 0 || info.Role != "edge" {
		return false
	}
	return avgGPUUtil(info) >= threshold
}

// weightedOrder 生成最终尝试顺序：权重全相同或全缺省时保持入参顺序（即按负载排序），
// 存在差异时按权重做无放回加权随机抽样，实现灰度分流。
func weightedOrder(cands []Candidate) []Candidate {
	if len(cands) <= 1 {
		return cands
	}
	uniform := true
	for _, c := range cands[1:] {
		if c.Weight != cands[0].Weight {
			uniform = false
			break
		}
	}
	if uniform {
		return cands
	}

	remaining := make([]Candidate, len(cands))
	copy(remaining, cands)
	out := make([]Candidate, 0, len(cands))
	for len(remaining) > 0 {
		total := 0
		for _, c := range remaining {
			weight := c.Weight
			if weight <= 0 {
				weight = 1
			}
			total += weight
		}
		pick := rand.Intn(total)
		idx := 0
		for i, c := range remaining {
			weight := c.Weight
			if weight <= 0 {
				weight = 1
			}
			pick -= weight
			if pick < 0 {
				idx = i
				break
			}
		}
		out = append(out, remaining[idx])
		remaining = append(remaining[:idx], remaining[idx+1:]...)
	}
	return out
}

func avgGPUUtil(info protocol.NodeInfo) float64 {
	if len(info.GPUs) == 0 {
		return 0
	}
	var sum float64
	for _, g := range info.GPUs {
		sum += float64(g.UtilizationPercent)
	}
	return sum / float64(len(info.GPUs))
}
