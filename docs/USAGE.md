# AILoom 使用说明

本文档说明如何编译、配置并部署 `ailoom-hub`（云端控制面与统一网关）和 `ailoom-agent`（本地边缘算力节点）。

---

## 1. 编译与安装

环境要求：Go 1.24+（单二进制输出，运行期零外部依赖）。

```powershell
# Windows (PowerShell)
go build -o bin\ailoom-hub.exe .\cmd\ailoom-hub
go build -o bin\ailoom-agent.exe .\cmd\ailoom-agent
```

```bash
# Linux / macOS
go build -o bin/ailoom-hub ./cmd/ailoom-hub
go build -o bin/ailoom-agent ./cmd/ailoom-agent
```

---

## 2. 一键生成 mTLS 双向认证证书

AILoom 默认启用 **TLS 1.3 mTLS（双向认证）**，无需手动敲 `openssl` 命令：

```bash
./bin/ailoom-hub -init-certs \
  -certs-dir certs \
  -hub-hosts "hub.example.com,localhost,127.0.0.1" \
  -node-id edge-gpu-01
```

执行后会在 `certs/` 下生成 6 个文件：
- `ca.crt` / `ca.key`：根 CA 证书与私钥（**`ca.key` 仅保留在安全位置，不要分发给边缘节点**）
- `hub.crt` / `hub.key`：部署在云端 `ailoom-hub`
- `agent.crt` / `agent.key`：分发给本地节点 `ailoom-agent`（同时需要 `ca.crt`）

> 提示：本地开发调试时，也可以把配置文件中 `tls.mode` 临时改为 `"insecure"` 跳过证书。**公网部署务必保持 `"mode": "tls"` 且 `"require_client_cert": true`。**

---

## 3. 配置与启动云端 Hub

复制 `configs/hub.example.json` 为 `configs/hub.json` 并按需修改：

```json
{
  "grpc_listen_addr": "0.0.0.0:9443",
  "http_listen_addr": "0.0.0.0:9800",
  "heartbeat_interval_sec": 15,
  "tls": {
    "mode": "tls",
    "ca_cert_file": "certs/ca.crt",
    "cert_file": "certs/hub.crt",
    "key_file": "certs/hub.key",
    "require_client_cert": true
  },
  "auth": {
    "api_keys": [
      "sk-ailoom-replace-with-strong-secret"
    ]
  },
  "upstreams": [
    {
      "name": "deepseek-cloud",
      "base_url": "https://api.deepseek.com",
      "api_key": "sk-your-deepseek-key",
      "models": ["deepseek-chat", "deepseek-reasoner"]
    }
  ]
}
```

关键字段说明：
- **`auth.api_keys`**：保护所有 `/api/*` 和 `/v1/*` 接口。请求需在 Header 中携带 `Authorization: Bearer <key>` 或 `X-API-Key: <key>`。
- **`upstreams`**：可选。配置外部第三方 OpenAI 兼容 API（如 DeepSeek、OpenAI、One API 等），Hub 会将边缘节点模型与云端模型统一聚合在同一个 `/v1/models` 和 `/v1/chat/completions` 地址下。

启动 Hub：

```bash
./bin/ailoom-hub -config configs/hub.json
```

---

## 4. 配置与启动本地边缘 Agent

复制 `configs/agent.example.json` 为 `configs/agent.json`：

```json
{
  "node_id": "edge-gpu-01",
  "hub_addr": "hub.example.com:9443",
  "role": "cloud",
  "capabilities": ["infer", "deploy", "actions"],
  "gpu_allow": [0, 1],
  "labels": {
    "env": "lab"
  },
  "docker": {
    "enabled": true,
    "model_root": "./models"
  },
  "tls": {
    "mode": "tls",
    "ca_cert_file": "certs/ca.crt",
    "cert_file": "certs/agent.crt",
    "key_file": "certs/agent.key",
    "server_name": "hub.example.com"
  },
  "telemetry": {
    "driver": "auto",
    "timeout_sec": 3
  },
  "ai_backends": [
    {
      "name": "inst-qwen",
      "engine": "ollama",
      "protocol": "openai_http",
      "endpoint": "http://127.0.0.1:11434",
      "models": ["qwen2.5:14b", "qwen2.5:7b"],
      "max_concurrency": 4
    },
    {
      "name": "inst-vllm",
      "engine": "vllm",
      "protocol": "openai_http",
      "endpoint": "http://127.0.0.1:8001",
      "models": ["qwen2.5-32b-awq"],
      "max_concurrency": 8
    }
  ],
  "actions": [
    {
      "name": "gpu_status",
      "description": "Query NVIDIA GPU utilization",
      "command": ["nvidia-smi", "--query-gpu=utilization.gpu,memory.used,memory.total", "--format=csv,noheader"],
      "timeout_sec": 5,
      "max_output_bytes": 16384
    }
  ]
}
```

角色与能力说明：
- `role`：`edge`（默认，零值）或 `cloud`。只表达可信与运维边界，不区分硬件型号。
- `capabilities`：`infer`（承接推理）、`deploy`（接受模型部署）、`actions`（执行白名单动作）；留空时按现有资产推导。
- `gpu_allow`：授权给平台的卡号，留空表示全部。授权池之外的卡不上报遥测，也不能被部署占用。
- `docker`：部署/卸载使用容器执行器；权重放在 `model_root` 下只读挂载，Docker 不可用时自动降级为模拟实例。
- `ai_backends`：**每一项是一个推理实例**，`name` 是实例名（节点内唯一，实例 ID 为 `<node_id>/<name>`），`engine` 取 `vllm|ollama|triton|llama_cpp|custom`，`protocol` 取 `openai_http|triton_v2`，`models` 是该实例承载的模型列表（留空时回落为 `name`，兼容单模型旧配置）。Hub 的 `/v1/models` 以 `owned_by=instance:<实例ID>` 展示，路由与熔断都下沉到实例粒度：某个实例故障只影响它承载的模型，其余模型继续可用；实例连续失败会被隔离 30s 并在心跳中上报 `unhealthy`。
  - **协议说明**：当前只实现 `openai_http` 的转发与流式透传（OpenAI 兼容入口）。Triton 若开启 OpenAI 兼容前端，直接按 `protocol=openai_http` 登记即可；`triton_v2` 仅作为协议占位，**未实现 v2 请求/响应转换**（见 ROADMAP #7 决策）。

### K8s 执行器（可选）

Agent 所在机器本身就是 K8s 节点（k3s / kind / 单机集群）时，可以让部署走 K8s 工作负载而不是本机容器。**Hub 协议与 API 完全不变**，只是 `runtime` 回传 `k8s`。

```json
{
  "k8s": {
    "enabled": true,
    "namespace": "ailoom",
    "model_host_path": "/data/models",
    "runtime_class": "nvidia",
    "image_pull_policy": "IfNotPresent",
    "rollout_timeout_sec": 300
  }
}
```

- 执行器优先级：`k8s.enabled` → `docker.enabled` → `simulated`。开了 K8s 但集群不可达时降级为 `simulated` 并打警告日志，不会阻塞控制面。
- 每个副本 = 1 个 Deployment（`replicas: 1`）+ 1 个 ClusterIP Service，**用 `nodeName` 钉在 Agent 所在节点**，保证 hostPath 里的模型目录可见。
- 端口用 `kubectl port-forward service/<name>-svc <hostPort>:<inPort> --address 127.0.0.1` 映射到本机回环，因此“`ai_backends.endpoint` 只允许回环地址”的安全边界继续成立。port-forward 断链会按 1s→30s 指数退避自动重连；重连期间请求失败会让该实例被隔离 30s、Hub 自动摘流。
- `model_host_path` 必须是节点上的绝对路径（hostPath），留空则回退 `docker.model_root`；相对路径会直接拒绝部署。

前置条件：

1. Agent 机器上有 `kubectl` 且能访问集群（`kubeconfig` / `context` 可留空走默认）。
2. 命名空间不存在时 Agent 会自动创建（`kubectl create namespace`）。
3. GPU：需要节点已装 NVIDIA device plugin；K8s 只按**数量**申请 `nvidia.com/gpu`，不能指定具体卡号（与 Docker 的 `--gpus device=0,1` 的能力差异）。`gpu_allow` 在 K8s 模式下退化为“数量上限校验”。
4. 最小 RBAC（`deployments` / `services` / `pods` 读写）：

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: ailoom-agent
  namespace: ailoom
rules:
  - apiGroups: ["apps"]
    resources: ["deployments"]
    verbs: ["get", "list", "watch", "create", "delete", "patch"]
  - apiGroups: [""]
    resources: ["services", "pods", "pods/log", "namespaces"]
    verbs: ["get", "list", "watch", "create", "delete"]
```

5. 超时联动：Hub 的 `deployment_timeout_sec` 要不小于 Agent 的 `rollout_timeout_sec`（默认 300s），否则首次拉镜像会被 Hub 先判超时。

卸载语义：`kubectl delete deployment,service -l ailoom.workload=<name> --ignore-not-found`，并停掉对应的 port-forward；只按 `ailoom.workload` 标签清理平台自己创建的资源，不会碰同命名空间里的其它工作负载。

### 安全边界说明
1. **零入站端口**：本地机器不需要开放任何公网或路由器 NAT 端口。
2. **本地回环强约束**：`ai_backends[*].endpoint` 仅允许指向 `127.0.0.1`、`::1` 或 `localhost`，防止被利用进行局域网 SSRF。
3. **白名单命令执行**：云端只能触发本地 `actions` 中显式声明的动作；所有参数均经过正则校验，且直接通过 `exec.CommandContext` 执行，**绝不经过 Shell 解析**。

### 通用加速器（GPU/NPU）采集配置（`telemetry`）
`telemetry.driver` 支持以下模式：
- `"auto"`：自动检测，存在 `nvidia-smi` 时启用，否则静默降级。
- `"nvidia_smi"`：采集 NVIDIA GPU 指标。
- `"exec_json"`：执行任意自定义脚本/命令（适配 AMD ROCm、华为昇腾 NPU、Apple Silicon 等），要求标准输出为 JSON 数组：
  ```json
  {
    "driver": "exec_json",
    "command": ["python3", "/opt/scripts/read_npu_metrics.py"],
    "timeout_sec": 3
  }
  ```
  JSON 输出格式：
  ```json
  [{"index":0,"name":"Ascend-910B","vram_used_mb":8192,"vram_total_mb":65536,"utilization_percent":35.5,"temperature_c":48}]
  ```
- `"http_json"`：轮询本机 HTTP 接口，返回同上的 JSON 数组。

启动 Agent：

```bash
./bin/ailoom-agent -config configs/agent.json
```

---

## 5. 使用 Web 管理台与 API 调用

### 5.1 Web 管理台
启动 Hub 后，直接访问 `http://<hub-ip>:9800/`：
1. 点击右上角 **API Key**，输入 `hub.json` 中配置的密钥（仅保存在浏览器 `sessionStorage`）。
2. 查看在线边缘节点、加速器显存进度条、模型列表。
3. 点击节点上的 **Run: `<action>`** 触发白名单命令，或在右侧 **Live Inference Playground** 进行流式对话测试（支持点击 **Stop** 即时取消本地推理）。
4. 在 **Serving & Auth** 页签可签发动态 Key：明文只在创建响应里显示一次，Hub 只持久化 `sha256` 哈希，列表仅展示形如 `sk-ailoom-abcd…wxyz` 的前缀片段。

### 5.2 OpenAI 兼容接口调用

```bash
# 查看所有可用模型（包含边缘节点模型和第三方 Upstream 模型）
curl -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  http://127.0.0.1:9800/v1/models

# 流式推理调用（自动路由到对应边缘节点或云端 Upstream）
curl -N -X POST http://127.0.0.1:9800/v1/chat/completions \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "qwen2.5:14b",
    "stream": true,
    "messages": [{"role": "user", "content": "Hello AILoom"}]
  }'
```

### 5.3 触发远程白名单 Action

```bash
curl -X POST http://127.0.0.1:9800/api/v1/nodes/edge-gpu-01/actions \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"action": "gpu_status", "params": {}}'
```

### 5.4 登记「无 Agent」的外部推理端点

裸金属上已经跑好的 vLLM / OpenAI 兼容服务，不需要安装 Agent，直接在 Hub 登记即可参与统一出口：

```bash
# 登记（会立即探测一次 {base_url}/v1/models）
curl -X POST http://127.0.0.1:9800/api/v1/endpoints \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "lab-vllm-a",
    "protocol": "openai_http",
    "base_url": "http://10.0.0.5:8000",
    "models": ["qwen2.5-7b-instruct"]
  }'

# 只探测不登记
curl -X POST http://127.0.0.1:9800/api/v1/endpoints \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"base_url": "http://10.0.0.5:8000", "test": true}'

# 列表 / 删除
curl -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  http://127.0.0.1:9800/api/v1/endpoints
curl -X DELETE -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  "http://127.0.0.1:9800/api/v1/endpoints?id=ep-xxxxxxxx"
```

外部端点每 30s 探测一次，`offline` 不参与路由；`models` 留空表示「接受任意模型」。

### 5.5 部署服务：副本数、灰度权重与滚动重启

部署请求支持 `replicas`、`strategy`、`weight` 三个策略参数：

```bash
# 在 2 个可部署节点上各起一个副本（strategy=spread 跨节点打散），灰度权重 100
curl -X POST http://127.0.0.1:9800/api/v1/deployments \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{
    "name": "prod-qwen",
    "model_id": "qwen2.5:14b",
    "engine": "vllm",
    "target_node": "auto",
    "replicas": 2,
    "strategy": "spread",
    "weight": 100
  }'
```

- `replicas`：副本数（1-32）。`target_node=auto` 时按 `strategy` 放置；显式指定节点则所有副本落在该节点，容量不足直接拒绝。
- `strategy`：目前只有 `spread`（打散到不同节点；节点都用满后才复用），按剩余显存与利用率打分排序。
- `weight`：灰度权重 1-100，默认 100。同一模型存在多个部署时，Hub 按权重做加权随机分流。
- 响应里的 `replica_set` 逐个副本给出 `node_id / instance_id / port / status`；`degraded=true` 表示部分副本不可用但仍在服务。
- 部署成功后 Agent 会以 `<node_id>/deployed-<model>-<idx>` 注册推理实例，因此部署出来的模型立即出现在 `/v1/models` 并可被路由，端口由 Agent 回传。`runtime` 取值 `docker|k8s|simulated`：本机容器、K8s 工作负载或无执行器时的模拟实例（见「K8s 执行器（可选）」）。

运行时调整权重与滚动重启：

```bash
# 权重调到 0：该部署的副本暂时不接流量（快速回退，不删除部署）
curl -X POST http://127.0.0.1:9800/api/v1/deployments/weight \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"id": "dep-xxxxxxxx", "weight": 0}'

# 滚动重启：逐个副本「卸载 → 按原落点重新拉起」
curl -X POST http://127.0.0.1:9800/api/v1/deployments/restart \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" \
  -d '{"id": "dep-xxxxxxxx"}'
```

滚动重启失败的处理：立即停止滚动（后面的副本保持旧版本继续服务），对刚拆掉的副本按旧配置重试一次回滚；父记录标 `degraded=true` 并触发 `deploy_failed` 告警，`revision` 不前移。全部副本成功才把 `revision` +1。

**边端阈值溢出**：Hub 配置 `edge_overflow_enabled`（默认 `true`）与 `edge_overflow_util_percent`（默认 80）。`role=edge` 的节点平均 GPU 利用率达到阈值后，其候选会被排到云端之后而不是被剔除 —— 边端吃满后让出峰值流量，云端全挂时仍能回落到边端。

### 5.6 指标与告警

```bash
# 资源曲线（15s 采样，保留最近 30 分钟）+ 时延 P50/P95/P99
curl -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  http://127.0.0.1:9800/api/v1/metrics

# 告警列表 / 确认告警
curl -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  http://127.0.0.1:9800/api/v1/alerts
curl -X POST http://127.0.0.1:9800/api/v1/alerts/ack \
  -H "Authorization: Bearer sk-ailoom-replace-with-strong-secret" \
  -H "Content-Type: application/json" -d '{"id": "alert-xxxxxxxx"}'
```

告警规则：`node_offline`（控制流断开）、`gpu_overload`（GPU 平均利用率 ≥90% 连续 3 个采样点）、`deploy_failed`（部署失败）、`latency_sla`（推理 P95 > 3000ms 且样本数 ≥20）。同一 `(category, target)` 未解决前只保留一条记录（重复触发累加 `count`），最多保留 200 条并随状态文件持久化。

### 5.7 统一出口路由优先级

```
X-AILoom-Endpoint-ID（强制外部端点）
  > X-AILoom-Node-ID（强制节点）
  > upstreams 命中
  > 在线节点候选（云/边分池 → 灰度权重加权随机 → GPU 利用率、在途数，失败换下一个并熔断 60s）
  > 外部端点候选（离线自动跳过）
```

节点候选的排序细节：先按 `role` 与边端溢出阈值分组（溢出的 edge 排到 cloud 之后，但不剔除），再在组内按灰度权重做加权随机（权重全相同则退化为按利用率排序），权重 `0` 的实例直接不接流量。

---

## 6. 生产部署建议（Nginx / SLB）

- **gRPC 端口（`:9443`）**：如果前端有 Nginx 或云厂商负载均衡，请使用 **四层 TCP 透传（Nginx `stream` 模块或云 NLB）**，让 `ailoom-hub` 直接终结 mTLS 握手。
- **HTTP 网关端口（`:9800`）**：建议前置 HTTPS 反代，并关闭响应缓冲（Nginx 配置 `proxy_buffering off;`）以保证 SSE 流式 Token 低延迟输出。
