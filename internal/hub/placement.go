package hub

import (
	"fmt"

	"github.com/ailoom-io/ailoom/internal/protocol"
)

// placementCandidate 是「可承接部署的节点」及其当前占用与打分。
type placementCandidate struct {
	info  protocol.NodeInfo
	used  int // 已占用的授权卡（含其它部署）
	score float64
}

// placeReplicas 为部署挑选副本落点。
//
// strategy=spread（默认，唯一已实现策略）：按剩余显存与利用率打分，
// 逐个副本优先选本次部署尚未占用的节点（打散到不同节点），
// 所有节点都被占用后再复用算力更强的节点，全程受授权卡池约束。
//
// 指定 target_node 时不做打散：所有副本必须落在该节点，容量不足直接拒绝。
func (s *Server) placeReplicas(dep *ServiceDeployment, replicas int) ([]DeploymentReplica, error) {
	if replicas <= 0 {
		replicas = 1
	}
	requested := len(dep.GPUs)
	if requested == 0 {
		requested = 1
	}
	out := make([]DeploymentReplica, 0, replicas)

	if target := dep.TargetNode; target != "" && target != "auto" {
		sess, ok := s.registry.Get(target)
		if !ok {
			return nil, fmt.Errorf("target node %q is offline", target)
		}
		info := sess.Info()
		if !HasCapability(info, "deploy") {
			return nil, fmt.Errorf("node %q does not declare the deploy capability", target)
		}
		if used := s.allocatedGPUs(target); !hasGPUCapacity(info, used, requested*replicas) {
			return nil, fmt.Errorf("node %q has insufficient authorized GPU capacity for %d replicas", target, replicas)
		}
		for i := 0; i < replicas; i++ {
			out = append(out, newReplica(target, dep.GPUs))
		}
		return out, nil
	}

	cands := s.placementCandidates()
	if len(cands) == 0 {
		return nil, fmt.Errorf("no online node with deploy capability and free GPU capacity")
	}
	planned := make(map[string]int, len(cands))
	for i := 0; i < replicas; i++ {
		picked := -1
		// 第一轮：只在本次部署还没用过的节点里挑，实现跨节点打散。
		for idx := range cands {
			c := &cands[idx]
			if planned[c.info.NodeID] > 0 {
				continue
			}
			if !hasGPUCapacity(c.info, c.used+planned[c.info.NodeID], requested) {
				continue
			}
			picked = idx
			break
		}
		// 第二轮：节点都已用过，允许复用（仍然要求授权卡有余量）。
		if picked < 0 {
			for idx := range cands {
				c := &cands[idx]
				if !hasGPUCapacity(c.info, c.used+planned[c.info.NodeID], requested) {
					continue
				}
				picked = idx
				break
			}
		}
		if picked < 0 {
			return nil, fmt.Errorf("insufficient authorized GPU capacity for %d replicas", replicas)
		}
		nodeID := cands[picked].info.NodeID
		planned[nodeID] += requested
		out = append(out, newReplica(nodeID, dep.GPUs))
	}
	return out, nil
}

func newReplica(nodeID string, gpus []int) DeploymentReplica {
	replica := DeploymentReplica{NodeID: nodeID, Status: "pending"}
	if len(gpus) > 0 {
		replica.GPUs = append([]int(nil), gpus...)
	}
	return replica
}

// placementCandidates 返回可部署节点，按打分从优到劣排列。
func (s *Server) placementCandidates() []placementCandidate {
	var cands []placementCandidate
	for _, info := range s.registry.List() {
		if !HasCapability(info, "deploy") {
			continue
		}
		remainingVRAM, avgUtil := vramSummary(info)
		used := s.allocatedGPUs(info.NodeID)
		cands = append(cands, placementCandidate{
			info:  info,
			used:  used,
			score: remainingVRAM - float64(used)*1024 - avgUtil,
		})
	}
	// 打分从高到低；分数相同时按 node_id 保证放置结果稳定可复现。
	for i := 1; i < len(cands); i++ {
		for j := i; j > 0; j-- {
			better := cands[j].score > cands[j-1].score ||
				(cands[j].score == cands[j-1].score && cands[j].info.NodeID < cands[j-1].info.NodeID)
			if !better {
				break
			}
			cands[j], cands[j-1] = cands[j-1], cands[j]
		}
	}
	return cands
}

// allocatedGPUs counts GPUs already claimed by live deployments on one node.
// 副本集存在时按副本统计（同一部署可能有多副本落在同一节点）。
func (s *Server) allocatedGPUs(nodeID string) int {
	total := 0
	for _, d := range s.store.ListDeployments() {
		if d.Status == "stopped" || d.Status == "failed" {
			continue
		}
		if len(d.ReplicaSet) > 0 {
			for _, r := range d.ReplicaSet {
				if r.NodeID != nodeID {
					continue
				}
				if r.Status != "pending" && r.Status != "deploying" && r.Status != "running" {
					continue
				}
				n := len(r.GPUs)
				if n == 0 {
					n = 1
				}
				total += n
			}
			continue
		}
		// 旧记录（单副本、无副本集）沿用原逻辑
		if d.NodeID != nodeID || (d.Status != "running" && d.Status != "deploying") {
			continue
		}
		n := len(d.GPUs)
		if n == 0 {
			n = 1
		}
		total += n
	}
	return total
}

// hasGPUCapacity compares the requested cards against the node's authorized pool.
// Nodes without telemetry or pool declaration are not hard-limited.
func hasGPUCapacity(info protocol.NodeInfo, used, requested int) bool {
	authorized := len(info.GPUAllow)
	if authorized == 0 {
		authorized = len(info.GPUs)
	}
	if authorized == 0 {
		return true
	}
	return authorized-used >= requested
}

func vramSummary(info protocol.NodeInfo) (remainingMB, avgUtil float64) {
	for _, g := range info.GPUs {
		remainingMB += float64(g.VRAMTotalMB) - float64(g.VRAMUsedMB)
		avgUtil += float64(g.UtilizationPercent)
	}
	if len(info.GPUs) > 0 {
		avgUtil /= float64(len(info.GPUs))
	}
	return remainingMB, avgUtil
}

// RouteOptions 描述一次路由的流量策略：实例权重 + 边端溢出阈值。
type RouteOptions struct {
	Weights          map[string]int // instance_id → 权重；缺省 100，0 表示不接流量
	EdgeOverflowUtil float64        // edge 平均 GPU 利用率阈值；<=0 关闭溢出降权
}

// routeOptions 汇总当前生效的路由策略。
func (s *Server) routeOptions(modelID string) RouteOptions {
	return RouteOptions{
		Weights:          s.deploymentWeights(modelID),
		EdgeOverflowUtil: s.cfg.EdgeOverflowUtil(),
	}
}

// deploymentWeights 把部署的灰度权重映射到具体推理实例。
// 只有 running 的副本参与分流；实例标识按 protocol.DeployedInstanceID 约定生成，
// 与 Agent 部署后注册的实例完全一致，因此不需要额外的映射消息。
func (s *Server) deploymentWeights(modelID string) map[string]int {
	out := make(map[string]int)
	for _, d := range s.store.ListDeployments() {
		if d.ModelID != modelID || d.Status == "stopped" || d.Status == "failed" {
			continue
		}
		for i, r := range d.ReplicaSet {
			if r.Status != "running" || r.NodeID == "" {
				continue
			}
			out[protocol.DeployedInstanceID(r.NodeID, d.ModelID, i)] = d.Weight
		}
	}
	return out
}
