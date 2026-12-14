# AILoom 算力与服务能力路线图（开源版）

> 状态：进行中（P0 #1–#5、P1 #6/#8/#9/#10、P2 #11/#12 及生产加固已完成；剩余 P2 #13/#14）
> 目标读者：AILoom 维护者、下游集成方（企业平台、垂直行业平台）

---

## 1. 定位与非目标

**定位**：AILoom 是通用算力接入与推理网关——把散落在各处的 GPU/NPU 机器聚合成一个 OpenAI 兼容出口，并提供最小可用的部署与资源治理能力。

**三句话讲清开源版**：

1. 一个二进制、一条反向隧道，机器装好就是节点；
2. 节点分云端 / 边缘两种**角色**，但组件完全相同；
3. Hub 负责**把模型部署到节点**、**把请求路由到节点**，而不是只做登记。

**非目标**（留在下游业务平台或商业版）：

| 不做 | 原因 |
| :--- | :--- |
| 国密 SM2/SM3/SM4 | 开源版统一用标准 TLS 1.3 mTLS；国密通过 `pkg/security` 的 Provider 扩展点由下游注入 |
| 数据资产 / 对象存储 / 数据治理 | 属于业务域，不是网关职责 |
| 行业算法引擎（EEG、CV、NLP 后处理） | 垂直业务能力 |
| 多租户计费、审批流 | 企业版/下游平台 |
| K8s 编排 | 多机规模化后再做，当前 `docker`/进程执行已足够 |

---

## 2. 现状盘点

| 能力 | 现状 | 代码位置 | 结论 |
| :--- | :--- | :--- | :--- |
| 反向隧道 / mTLS | 已完成，控制流与推理流分离 | `internal/hub/tunnel.go`、`internal/agent/agent.go` | 保持 |
| 节点注册 | 只有 `node_id / labels / models / actions` | `proto/ailoom/v1/tunnel.proto` `RegisterNodeRequest` | **缺角色与能力** |
| GPU 遥测 | 已完成，支持 `nvidia_smi / exec_json / http_json` 可插拔 | `pkg/telemetry/collector.go` | 保持，补授权池过滤 |
| GPU 授权池 | 无（有多少卡上报多少卡） | — | **缺** |
| 推理出口 | 已完成，`/v1/models`、`/v1/chat/completions` SSE 流式 + 取消传播 | `internal/hub/server.go` | 保持 |
| 第三方上游 | 已完成，支持增删改、密钥掩码、连通测试 | `internal/hub/upstream.go`、`admin_api.go` | 开源亮点，保持 |
| 模型注册 | 仅 name/version/framework，`sha256` 字段存在但未使用 | `internal/hub/state.go` `RegisteredModel` | 半成品 |
| 服务部署 | **只写一条 JSON 记录**，不下发、不执行 | `internal/hub/admin_api.go` `handleAdminDeployments` | **最大缺口** |
| 部署协议 | **proto 已有 `DeployModelRequest` / `DeployProgress` / `HubControlFrame.deploy_model`，但 Hub 从未下发、Agent 从未处理** | `tunnel.proto` L105-L118；`agent.go` `runControlRecvLoop` 无对应分支 | 接口留白，直接接上即可 |
| 模型卸载 | 无 | — | **缺** |
| 请求路由 | `FindNodeForModel` 取“第一个匹配的节点”，无负载、无重试、无熔断 | `internal/hub/registry.go` L51-L74 | **大缺口** |
| API Key / QPS | Key 鉴权生效；`qps_limit` 存了但**完全不校验** | `internal/hub/state.go` L39-L46 | 小缺口 |
| 可观测 | Hub/Agent 日志 tail | `admin_api.go` `handleHubLogs` | 缺指标与告警 |
| 扩展能力 | `pkg/ailoom` / `pkg/extension` / `pkg/security` / `pkg/telemetry` | `pkg/` | 开源亮点，保持 |

**结论**：接入层与出口层已经完整，缺的是中间的「部署执行 + 资源治理 + 路由决策」三层。

---

## 3. 目标模型：一个 Agent，两种角色，三种能力

```
                  ┌──────────── ailoom-hub ────────────┐
                  │  部署调度（放置）   路由（选实例）   │
                  └───────┬───────────────────┬────────┘
          反向 gRPC mTLS  │                   │
        ┌─────────────────┴───┐         ┌─────┴──────────────┐
        │ role = cloud        │         │ role = edge        │
        │ 云端 GPU 服务器      │         │ 边缘一体机/工作站   │
        │ 8×H20 / 4×T4        │         │ 1×4090 / Jetson    │
        └─────────────────────┘         └────────────────────┘
              同一个 ailoom-agent 二进制、同一份协议
```

**角色（role）**：`edge` | `cloud`，只影响默认策略，不影响组件形态。

**能力（capabilities）**：

| 能力 | 含义 | 默认 |
| :--- | :--- | :--- |
| `infer` | 可承接推理路由 | 有 AI backend 时自动具备 |
| `deploy` | 可作为部署目标（接受 DEPLOY / UNLOAD） | `cloud` 默认开，`edge` 需显式开启 |
| `actions` | 允许执行本地白名单动作 | 配置了 actions 即具备 |

**GPU 授权池（gpu_allow）**：声明「平台被授权使用哪几张卡」。8 卡机器只授权 4 卡时：

- 遥测只上报授权卡（Hub 看到的显存/卡数就是可用资源）；
- 越权部署直接拒绝并回报；
- 集群可用配额 = 各节点授权卡数之和。

**role 的判据**（想新增第三个角色时，先回答这三个问题，任一为「是」才考虑）：

1. 是否改变「平台能不能对它下发部署与动作」的授权边界？
2. 是否改变默认路由与部署策略？
3. 是否改变证书信任或运维责任边界？

三者都不是 → 用 `capabilities`、`labels`、`telemetry driver`、`executor` 表达，不要新增 role。

**场景映射**：

| 场景 | 是 role 吗 | 表达方式 |
| :--- | :--- | :--- |
| 医院 / 学校 / 社区一体机 | 是 | `role=edge` |
| H20 星罗 / 6000D 裸金属 / T4 四卡 | 是 | `role=cloud` |
| 已跑好的 vLLM / Triton（不装 Agent） | 不是 | 外部端点（P2，独立实体，不是 Node） |
| DeepSeek 等第三方 OpenAI API | 不是 | 已有 `upstreams` |
| 一组机器组成的 K8s 集群 | 不是 | `role=cloud` + 执行器 `k8s` |
| 无 GPU 的采集/设备网关 | 不是 | `role=edge`，capabilities 不含 `infer` |
| 个人工作站 / 开发机 | 不是 | `role=edge` + `labels.env=dev`，由路由策略排除生产流量 |
| 国产 NPU / 异构加速卡 | 不是 | role 不变，换 telemetry driver |
| 微调 / LoRA 训练机 | 不是 | capabilities 加 `train`（P2） |
| 合作方 / 租户机房 | 可能是 | 只有在「信任边界」变化时才新增 `role=partner` |

`configs/agent.example.json` 目标形态：

```json
{
  "node_id": "cloud-t4-01",
  "role": "cloud",
  "capabilities": ["infer", "deploy"],
  "gpu_allow": [0, 1, 2, 3],
  "docker": { "enabled": true, "model_root": "/data/models", "network": "bridge" }
}
```

---

## 4. 协议变更（向后兼容）

原则：只加字段、不复用编号；旧 Agent 不认识的字段会被忽略，旧字段保持默认行为。

### 4.1 `RegisterNodeRequest` 新增

```protobuf
// 零值取权限更小的 EDGE：任何遗漏赋值、解析失败或手写请求都退到最保守角色。
// buf 默认 lint 要求零值以 _UNSPECIFIED 结尾，这里在 buf.yaml 中按文件豁免。
enum NodeRole {
  NODE_ROLE_EDGE = 0;
  NODE_ROLE_CLOUD = 1;
}

message RegisterNodeRequest {
  // ... 现有 1-5 保持不变
  NodeRole role = 6;
  repeated string capabilities = 7;   // infer | deploy | actions
  repeated int32 gpu_allow = 8;       // 空 = 全部卡授权
}
```

### 4.2 `DeployModelRequest` 扩展

```protobuf
message DeployModelRequest {
  string model_id = 1;
  string source_url = 2;
  string sha256 = 3;        // 必填，校验失败即中止
  string backend = 4;       // vllm | ollama | triton | llama.cpp | custom
  map<string, string> options = 5;
  string engine = 6;        // 容器/进程执行引擎，默认取 backend
  repeated int32 gpus = 7;  // 指定卡；空 = 授权池内自选
  int32 port = 8;           // 节点本地监听端口，0 = 由 Agent 分配
}
```

### 4.3 新增卸载

```protobuf
message UnloadModelRequest {
  string model_id = 1;
  bool purge_runtime = 2;   // true = 连容器/进程一起删除
}

message HubControlFrame {
  // ...
  UnloadModelRequest unload_model = 15;
}
```

### 4.4 新增部署结果（`DeployProgress` 只表达过程，结果单独上报）

```protobuf
message DeployResult {
  string model_id = 1;
  bool ok = 2;
  string runtime = 3;       // docker | process | simulated
  string instance_id = 4;   // 容器 ID / PID
  string error = 5;
  int32 assigned_gpus = 6;
}

message AgentControlFrame {
  // ...
  DeployResult deploy_result = 14;
}
```

### 4.5 遥测口径

不新增字段：Agent 在采集后按 `gpu_allow` 过滤再上报，Hub 侧无需感知「物理卡数 vs 授权卡数」。注册时用 `labels` 之外的独立字段表达授权范围，便于 UI 展示。

---

### 4.6 推理实例字段（#6 已实施）

`ModelDescriptor` 从「一个模型」升级为「一个推理实例」，同样只加字段、不复用编号：

```protobuf
enum InferenceProtocol {
  INFERENCE_PROTOCOL_UNSPECIFIED = 0;   // 按 openai_http 处理，兼容旧 Agent
  INFERENCE_PROTOCOL_OPENAI_HTTP = 1;
  INFERENCE_PROTOCOL_TRITON_V2 = 2;
}

message ModelDescriptor {
  string model_id = 1;        // 主模型（= models[0]），保留旧字段
  string backend = 2;         // 兼容旧字段，等价于 engine
  string status = 3;          // ready | unhealthy
  string instance_id = 4;     // <node_id>/<backend_name>
  string engine = 5;          // vllm | ollama | triton | llama_cpp | custom
  string endpoint = 6;        // 仅用于展示，Hub 不直连 Agent 内网
  int32 max_concurrency = 7;
  repeated string models = 8; // 实例承载的全部模型
  InferenceProtocol protocol = 9;
}

message Heartbeat { /* ... */ repeated ModelDescriptor models = 4; }  // 实例快照随心跳覆盖式更新
message InferenceStart { /* ... */ string instance_id = 6; }          // Hub 指定实例，空则 Agent 按 model 自选
```

---

## 5. 数据模型与状态机

`ServiceDeployment` 扩展（`internal/hub/state.go`）：

```go
type ServiceDeployment struct {
    ID          string `json:"id"`
    Name        string `json:"name"`
    ModelID     string `json:"model_id"`
    TargetNode  string `json:"target_node"`  // 具体节点或 auto
    NodeID      string `json:"node_id"`      // 实际落点（auto 时由调度器填充）
    Backend     string `json:"backend"`
    Engine      string `json:"engine"`
    GPUs        []int  `json:"gpus,omitempty"`
    Replicas    int    `json:"replicas"`
    SHA256      string `json:"sha256,omitempty"`
    Runtime     string `json:"runtime,omitempty"`      // docker | process | simulated
    InstanceID  string `json:"instance_id,omitempty"`  // 容器 ID / PID
    Status      string `json:"status"`                 // pending|deploying|running|failed|stopped
    LastError   string `json:"last_error,omitempty"`
    CreatedAt   string `json:"created_at"`
    UpdatedAt   string `json:"updated_at"`
}
```

状态机：

```
pending ──下发──▶ deploying ──ack ok──▶ running
                      │                   │
                      └──ack fail──▶ failed
                                          │
                                    删除/卸载 ──▶ stopped
```

约束：同一节点上 `model_id + engine` 唯一（幂等键），重复部署视为「重新部署」而非新建实例。

---

## 6. 部署：放置与执行

### 6.1 流程

1. `POST /api/v1/deployments` 写入 `pending`；
2. 放置器选出候选节点（见 6.2），写回 `node_id`、转 `deploying`；
3. Hub 通过 ControlStream 下发 `deploy_model`（带 sha256、engine、gpus、port）；
4. Agent 校验能力、GPU 授权、sha256 → 执行 `docker run` 或进程拉起；
5. Agent 上报 `deploy_progress`（可选）与 `deploy_result`；
6. Hub 落库 `running` 或 `failed`，并把模型加入 `/v1/models`；
7. 超时未收到 ack（建议 90s）由 Hub 置 `failed`，允许重试。

### 6.2 放置打分

候选过滤：`role` 匹配目标 → 具备 `deploy` 能力 → 在线心跳新鲜 → 授权卡余量 ≥ 所需 → 显存满足。

打分（策略可配）：

| 策略 | 打分 |
| :--- | :--- |
| `least_vram` | 剩余显存降序 |
| `balanced`（默认） | 剩余显存 - 已占卡数 - 实时利用率 |
| `zone_affinity` | 同 `labels["zone"]` 已有部署优先，再按 balanced |

### 6.3 Agent 执行器安全约束

新增 `internal/agent/deployer`，**不复用** `internal/agent/executor`（后者是用户可配命令白名单，部署必须是固定命令模板）：

- engine 白名单映射镜像与启动参数，禁止任意参数透传；
- 权重路径必须落在 `docker.model_root` 下，路径穿越直接拒绝；
- sha256 不匹配即中止并上报失败；
- `gpus` 必须在 `gpu_allow` 内；
- 容器命名 `ailoom-<node>-<model>-<hash8>`，保证幂等与可清理；
- 命令固定为 `docker run -d --name ... --gpus device=... -v <root>:/models:ro -p <port>:<port> <image> <args>`；
- Docker 不可用时降级为 `process` 或 `simulated`，并在 `DeployResult.runtime` 中如实标注，不影响演示链路。

### 6.4 卸载

`DELETE /api/v1/deployments?id=` 或 `POST /api/v1/deployments/{id}/stop` → 下发 `unload_model{purge_runtime:true}` → Agent `docker rm -f` → 回报 `deploy_result`（复用，`ok=true` 表示卸载完成）→ Hub 置 `stopped` 并从 `/v1/models` 摘除。

---

## 7. 推理路由

替换 `Registry.FindNodeForModel` 的「首个匹配」逻辑：

```
候选 = 在线 ∧ 有 inference 流 ∧ 有承载该 model 且状态 ready 的实例
排序 = 按 (GPU 平均利用率, 在途请求数) 升序；同分按 node_id、instance_id 稳定排序
执行 = 依次尝试；单个实例失败/超时 → 标记 (node, instance, model) 熔断 60s，换下一个
全失败 = 503（若有 upstream 命中则回退 upstream）
```

新增节点级在途计数（Hub 侧累加，推理结束递减），作为次要打分项。熔断状态仅存内存，节点重连后自动清除。

---

## 8. 限流

`authMiddleware` 后按 Key 做令牌桶：

- 桶容量 = `qps_limit`，补充速率 = `qps_limit`/s；
- 超出返回 `429` + `Retry-After: 1`；
- 无 Key（auth 关闭）不限流；
- 内存实现即可，多 Hub 实例时再换 Redis（P2）。

---

## 9. 分阶段实施

### P0：形成闭环（优先级最高）

> 实施状态：第 1–5 项已实现，并通过端到端验证（角色/能力/授权池上报、部署与卸载下发、SHA256 校验、越权拒绝、路由重试与熔断、QPS 限流）。

| # | 事项 | 主要改动 | 验收 |
| :-- | :--- | :--- | :--- |
| 1 | 节点角色 / 能力 / GPU 授权池 | `proto/tunnel.proto`、`configs/*.json`、`protocol/types.go`、`hub/tunnel.go`、`agent/agent.go`、`web/app.js` | 两台 Agent 分别以 cloud / edge 注册，UI 分组正确；8 卡机器配 `gpu_allow=[0..3]` 后 Hub 只看到 4 卡 |
| 2 | 部署真下发 | `hub/admin_api.go`、`hub/state.go`、`hub/session.go`、`agent/deployer`（新增） | 部署后节点上出现容器（或 simulated 标注），状态由 pending 走到 running；卸载后容器消失、状态 stopped |
| 3 | sha256 校验 | `agent/deployer` | 篡改权重后部署失败，`last_error` 明确 |
| 4 | 路由候选 + 重试 + 熔断 | `hub/registry.go`、`hub/server.go` | 停掉首选节点后请求自动落到次选；全部不可用时返回 503 |
| 5 | QPS 生效 | `hub/server.go`、`hub/state.go` | 超过 `qps_limit` 返回 429 |

### P1：可治理

> 实施状态：#6（推理实例注册）、#8（部署策略）、#9（指标与告警）与 #10（Key 哈希存储）已实施；#7（Triton HTTP v2 适配）已移出 P1、决定不做——#6：`ai_backends` 每项即一个推理实例（`engine` + `protocol` + `endpoint` + `models` + `max_concurrency`），实例 ID 为 `<node_id>/<name>`；Hub 的 `/v1/models` 以 `owned_by=instance:<id>` 展示，路由候选与熔断键下沉到 `(node, instance, model)`，实例连续失败隔离 30s 并经心跳上报 `unhealthy`，UI 节点卡片展示每个实例的引擎/模型/并发/状态；#9：15s 采样环形指标、推理时延窗口 P95、四类告警（节点离线 / GPU 过载 / 部署失败 / 时延 SLA）按 (category,target) 去重并支持 ack，API：`GET /api/v1/metrics`、`GET /api/v1/alerts`、`POST /api/v1/alerts/ack`；#10：动态 Key 只存 `sha256` 哈希 + 前缀/后四位，明文仅在创建响应返回一次，鉴权与限流（桶 key 改为 Key ID）均按哈希查表。

| # | 事项 | 说明 |
| :-- | :--- | :--- |
| 6 | 推理实例注册（engine + endpoint + models）✅ | 一个节点可挂多个引擎实例；Hub 侧展示与路由按实例粒度（见 `internal/agent/proxy.go`、`internal/hub/registry.go` `Candidate`） |
| 7 | ~~Triton HTTP v2 适配~~ ❌ 不做 | 决策：移出 P1，不实现 v2 请求/响应转换。理由：Triton 的主场是「多框架小/中型模型混部 + 动态批处理」，其使用方多由应用直连 v2，不需要 OpenAI 形态网关；LLM 侧 vLLM/SGLang/Ollama 已占主流，Triton 也可开 OpenAI 兼容前端。落地方式：Triton 若开了 OpenAI 前端，直接按 `protocol=openai_http` 登记实例即可（零代码）；部署侧 `engine=triton` 的镜像映射保留。`ModelDescriptor.protocol` 的 `triton_v2` 枚举保留为协议占位，不再开发转换层 |
| 8 | 部署策略 ✅ | 副本数（`replicas` + `strategy=spread` 跨节点打散）、灰度权重（1-100，0 = 不接流量，`POST /api/v1/deployments/weight`）、滚动重启（逐副本卸载后按原落点重拉，失败自动回滚且 Revision 不前移，`POST /api/v1/deployments/restart`）、边端阈值溢出（`edge_overflow_util_percent` 默认 80，边缘候选排到云端之后而非剔除）。部署成功后 Agent 以 `<node>/deployed-<model>-<idx>` 注册实例并回传端口，部署结果立即进入 `/v1/models` 与路由候选（见 `internal/hub/placement.go`、`internal/hub/admin_api.go`、`internal/agent/proxy.go`） |
| 9 | 指标与告警 ✅ | 节点离线、GPU 过载、部署失败、时延 P95（见 `internal/hub/metrics.go`、`internal/hub/alert.go`） |
| 10 | Key 哈希存储 ✅ | 明文 Key 只在创建时返回一次（见 `internal/hub/state.go` `CreateAPIKey` / `FindAPIKeyByHash`） |

### P2：规模化

> 实施状态：#11（无 Agent 的外部端点）与 #12（K8s 执行器）已实施——#11：`ExternalEndpoint` 是独立实体（不是 Node、不带 role、不接受部署），30s 健康探测，节点候选为空或全部失败时回退，额外支持 `X-AILoom-Endpoint-ID` 强制指定；API：`GET/POST/DELETE /api/v1/endpoints`（POST `test=true` 仅探测不登记）。#12：`configs` 里新增 `k8s` 段，`docker.enabled` 与 `k8s.enabled` 互斥优先（K8s 优先），都不可用时降级 `simulated`。

| # | 事项 | 说明 |
| :-- | :--- | :--- |
| 11 | 无 Agent 的外部 endpoint 登记 ✅ | 裸金属上已跑好的 vLLM/Triton 直接登记，不强制装 Agent（见 `internal/hub/endpoint.go`；协议暂只支持 `openai_http`） |
| 12 | K8s 执行器 ✅ | `DeployExecutor` 抽象（`docker` / `k8s` / `simulated` 降级），协议不变；K8s 模式下发 Deployment + Service（`nodeName` 钉节点、`nvidia.com/gpu` 限额、权重走 hostPath、`kubectl rollout status` 等待、失败自动清理），再用 `kubectl port-forward` 映射到 `127.0.0.1:<hostPort>` 保住回环安全边界；`runtime` 回传 `k8s`（见 `internal/agent/executor_k8s.go`、`internal/agent/deployer.go`） |
| 13 | 国密 Provider 示例 | 用 `pkg/security` 扩展点做 SM2/SM4 传输样例（不进核心） |
| 14 | 多 Hub 高可用 | 会话外置（Redis）、部署状态外置 |

---

## 10. 默认行为与升级约定

当前尚未发布，不承诺跨版本兼容；协议字段只增不改、编号不复用。

| 场景 | 行为 |
| :--- | :--- |
| 配置未声明 `role` | 按 `edge` 处理（枚举零值），单机零配置可跑 |
| 未声明 `capabilities` | 按现有资产推导：有 AI backend → `infer`；`cloud` → `deploy`；配置了 actions → `actions` |
| 未声明 `gpu_allow` | 全部物理卡授权 |
| proto 收到未知枚举值 | 按数值保留，不 panic；Hub 侧归一化为已知角色 |
| 已存在的部署记录 | `node_id` 为空且目标节点在线时补 `node_id`；否则保持原状态等待重新下发 |
| 重新生成代码 | `scripts/gen-proto.ps1`（或 `buf generate`），随后 `go build ./... && go test ./...` |

---

## 11. 验证与演示

三个必须能跑通的场景：

1. **双角色**：一台机器 `role=cloud` + `gpu_allow=[0..3]`，一台 `role=edge`；Hub 概览显示云端 4 卡、边缘 1 卡，UI 分组正确。
2. **部署闭环**：在 UI 部署模型到 `auto` → 调度器选中云端节点 → 节点执行 `docker run` → 状态 running → `/v1/chat/completions` 可调用 → 删除部署后容器消失。
3. **路由容错**：同一模型在两个节点各部署一份 → 停掉占用更高的那个 → 请求自动切到另一节点，`X-AILoom-Node-ID` 反映实际落点。

手工核对命令：

```bash
# 部署
curl -s -X POST http://127.0.0.1:8080/api/v1/deployments \
  -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"name":"qwen-prod","model_id":"qwen2.5:7b","target_node":"auto","backend":"ollama"}'

# 节点侧确认
docker ps --filter name=ailoom-

# 卸载
curl -s -X DELETE "http://127.0.0.1:8080/api/v1/deployments?id=dep-xxxx" -H "Authorization: Bearer $KEY"
```

---

## 12. 风险与注意

| 风险 | 处理 |
| :--- | :--- |
| proto 改动需要重新生成，忘记同步 `internal/protocol` 映射 | 生成后跑 `go build ./... && go test ./...`，映射缺失会在编译期暴露 |
| Agent 上 Docker 不可用 | `deployer` 三级降级（docker → process → simulated），`runtime` 字段如实上报 |
| 部署与手工在机器上跑的容器冲突 | 容器命名统一前缀 `ailoom-`，只清理自己创建的实例 |
| 多副本同模型路由歧义 | 已由 #8 解决：实例标识固定为 `<node>/deployed-<model>-<idx>`，权重 0 可摘流、按权重加权随机分流；同模型多副本不再靠“节点自选”猜测 |
| 授权卡池与物理卡变更 | 卡数变化以 Agent 重启后重新注册为准，Hub 不做推断 |

---

## 13. 与下游平台（如脑机接口平台）的关系

| 层 | AILoom 提供 | 下游平台自建 |
| :--- | :--- | :--- |
| 接入 | 反向隧道、mTLS、节点注册、遥测 | 行业设备接入、国密合规通道 |
| 算力 | 角色、授权池、部署放置 | 多租户、计费、跨域调度 |
| 推理 | OpenAI 兼容出口、路由、限流 | 行业模型协议、特征工程、结果解释 |
| 数据 | 不涉及 | 数据资产、脱敏、存储 |

下游通过 `pkg/ailoom` 嵌入 Hub/Agent，或用 `pkg/extension` 挂业务页面，无需 fork。
