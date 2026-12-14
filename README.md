# AILoom

**AILoom** is a lightweight, zero-inbound-port edge AI gateway and control plane written in Go.

It weaves distributed local GPU/NPU nodes (Ollama, vLLM, llama.cpp, or custom local workers), third-party OpenAI-compatible APIs, and strictly whitelisted local operations into a single unified cloud gateway over **reverse gRPC + TLS 1.3 mTLS**—with an embedded Web Dashboard and clean Go extension hooks.

## Architecture

```text
                       Public Network (gRPC over mTLS)              Loopback Only (127.0.0.1)
[Clients / Web UI] ──(OpenAI API / Control API)──▶ [ailoom-hub] ◀═════════════════════▶ [ailoom-agent] ◀──▶ [Ollama / vLLM / Worker]
                                                        │                                      │
                                                        ├─ Embedded Web Dashboard (//go:embed) ├─ Zero inbound ports
                                                        ├─ Bearer API Key auth                 ├─ Local declarative action whitelist
                                                        ├─ 3rd-party OpenAI upstream routing   └─ Pluggable GPU/NPU telemetry
                                                        └─ Pluggable backend & UI extensions
```

## Key Features

- **Zero Inbound Ports & Default TLS 1.3 mTLS**: Edge and cloud nodes initiate outbound-only gRPC streams (`ControlStream` + `InferenceStream`) with one-command certificate bootstrapping (`ailoom-hub -init-certs`).
- **Role-Based Compute & GPU Authorization Pools**: Unified `ailoom-agent` binary supporting `edge` / `cloud` roles, fine-grained capabilities (`infer`, `deploy`, `actions`), and authorized GPU pools (`gpu_allow`).
- **Model Deployment & Traffic Policies**: Async multi-replica placement (`spread`), SHA256 weight verification, Docker (loopback-bound) & Kubernetes executors with graceful fallback, canary weights, rolling restart with rollback, and edge-to-cloud overflow routing.
- **Least-Privilege Local Execution**: Whitelisted local actions with regex parameter validation, **no shell invocation**, timeout enforcement, and output truncation. Local AI backends are restricted to loopback (`127.0.0.1` / `localhost` / `::1`).
- **Unified OpenAI-Compatible Gateway**: Aggregates local edge/cloud instances, agentless external OpenAI endpoints, and third-party API upstreams behind `/v1/models` and `/v1/chat/completions` with real-time SSE streaming, circuit breaking, and per-key QPS rate limiting.
- **Observability & Auth Governance**: Built-in 15s metrics ring buffer, P95 latency SLA & 4-category alerting, hashed dynamic API keys, admin login rate limiting, and session logout/expiration cleanup.
- **Embedded Single-Binary Web Dashboard**: Zero external frontend runtime required; inspect nodes, accelerator VRAM, deployments, metrics/alerts, trigger whitelisted actions, and test live streaming inference.
- **Built for Extension (`pkg/`)**:
  - `pkg/ailoom`: Embed Hub/Agent directly into downstream Go applications.
  - `pkg/extension`: Mount custom backend HTTP routes and Web Dashboard UI tabs.
  - `pkg/security`: Register custom gRPC `TransportCredentials` providers.
  - `pkg/telemetry`: Register custom GPU/NPU/accelerator telemetry collectors.

## Quick Start

### 1. Build Binaries

```bash
go build -o bin/ailoom-hub ./cmd/ailoom-hub
go build -o bin/ailoom-agent ./cmd/ailoom-agent
```

### 2. Generate mTLS Certificates (One Command)

```bash
./bin/ailoom-hub -init-certs -certs-dir certs -hub-hosts "hub.ailoom.local,localhost,127.0.0.1" -node-id edge-gpu-01
```

### 3. Start Hub and Agent

```bash
# Terminal 1: start Hub (copy configs/hub.example.json -> configs/hub.json and set auth.api_keys)
./bin/ailoom-hub -config configs/hub.json

# Terminal 2: start Agent (copy configs/agent.example.json -> configs/agent.json)
./bin/ailoom-agent -config configs/agent.json
```

Open `http://127.0.0.1:8080/` in your browser, click **API Key**, and enter the key configured in `hub.json`.

## Documentation

- [Usage Guide (使用说明)](docs/USAGE.md): Deployment, mTLS setup, API authentication, upstream third-party APIs, and accelerator telemetry configuration.
- [Development & Extension Guide (二次开发说明)](docs/DEVELOPMENT.md): Embedding AILoom via `pkg/ailoom`, adding custom backend APIs & Web UI pages, and registering custom security or hardware telemetry drivers.

## License

Apache License 2.0. See [LICENSE](LICENSE).
