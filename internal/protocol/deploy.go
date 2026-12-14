package protocol

import (
	"strconv"
	"strings"
)

// 部署实例的标识约定由 Hub 与 Agent 共同遵守：Agent 在部署成功后按该规则注册实例，
// Hub 路由也按同一规则反推实例 ID，因此部署出来的副本天然可被路由命中，
// 不需要额外的「部署 → 实例」映射消息。

// DeployedInstanceName 返回部署副本在节点内的实例名：deployed-<model>-<index>。
func DeployedInstanceName(modelID string, index int) string {
	return "deployed-" + sanitizeModelName(modelID) + "-" + strconv.Itoa(index)
}

// DeployedInstanceID 返回部署副本的全局实例标识：<node_id>/deployed-<model>-<index>。
func DeployedInstanceID(nodeID, modelID string, index int) string {
	return nodeID + "/" + DeployedInstanceName(modelID, index)
}

// sanitizeModelName 把模型名压成可安全用于实例标识与容器名的形式。
func sanitizeModelName(modelID string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(modelID) {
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
	if len(out) > 40 {
		out = out[:40]
	}
	return out
}
