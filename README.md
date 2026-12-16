# AILoom

**AILoom** is a lightweight, zero-inbound-port **AI Compute & Inference Gateway** written in Go.

It unifies distributed GPU/NPU compute nodes (LM Studio, Ollama, vLLM, llama.cpp, Triton, or custom local workers), self-hosted OpenAI endpoints, and third-party cloud APIs behind a single OpenAI-compatible gateway over **reverse gRPC + TLS 1.3 mTLS**—complete with an embedded pure-Go **SQLite (WAL)** store, zero-build Web Dashboard, and Go extension SDK.

## Architecture

```text
                        Public Network (gRPC over mTLS)              Loopback Only (127.0.0.1)
[Clients / Web UI] ──(OpenAI API / Control API)──▶ [ailoom-hub] ◀═════════════════════▶ [ailoom-agent] ◀──▶ [LM Studio / Ollama / vLLM / llama.cpp]
                                                        │                                      │
                                                        ├─ Embedded SQLite (WAL, PG-ready)     ├─ Zero inbound ports
                                                        ├─ Embedded Web UI (Native ES Modules) ├─ Auto-discovery & live health probes
                                                        ├─ Unified Services (rewrite/fallback) ├─ Docker & K8s executors + reconciliation
                                                        ├─ Two-tier auth + scoped API keys     ├─ Declarative action presets & validation
                                                        └─ Request logs, TTFT SLA & /metrics   └─ Pluggable GPU/NPU telemetry
```

## Key Features

- **Zero Inbound Ports & TLS 1.3 mTLS**: Compute nodes initiate outbound-only gRPC streams (`ControlStream` + `InferenceStream`) with one-command certificate bootstrapping (`ailoom-hub -init-certs`).
- **Unified OpenAI-Compatible Gateway**: Exposes `/v1/models`, `/v1/chat/completions`, `/v1/completions`, `/v1/embeddings`, and `/v1/rerank` with SSE streaming, 5xx circuit breaking, and real-time instance health awareness.
- **Unified Services & External Upstreams**:
  - Expose stable logical service names with **model-name rewrite**, priority failover, weighted routing, and real-time target health (`healthy` / `degraded` / `unavailable`).
  - Manage both **3rd-Party Cloud APIs** (DeepSeek, OpenAI, etc.) and **Self-Hosted Endpoints** in one unified upstream model with background health probing.
- **Model Registry & Async Multi-Replica Deployments**:
  - Upload weights directly to Hub (streamed with SHA-256 & HMAC-signed Agent downloads) or auto-parse HuggingFace / HF-Mirror / ModelScope links.
  - Deploy via Docker (loopback-bound) or Kubernetes executors with authorized GPU pools (`gpu_allow`), local SHA-256 cache reuse, canary weights, rolling restart with rollback, and automatic container/Pod reconciliation on Agent restart.
- **Two-Tier Security & Auth Governance**:
  - Strict separation between **Control Plane** (`/api/v1/*`, `/metrics`: admin session or root key only) and **Data Plane** (`/v1/*`: scoped `sk-ailoom-*` business API keys with per-key QPS limits, service allowlists, and token usage accounting).
  - Optional physical port split (`admin_listen_addr`), forced first-login password change (`admin` / `admin123` salted PBKDF2-SHA256), login rate limiting, and outbound SSRF cloud-metadata protection.
- **Embedded SQLite Storage & Full Observability**:
  - Pure-Go **SQLite** (`modernc.org/sqlite`, zero CGO, WAL mode, standard SQL schema ready for future PostgreSQL migration) with automatic one-time migration from legacy `hub-state.json`.
  - **Gateway Request Logs** (`/api/v1/request-logs`) with multi-field filtering & pagination, **TTFT (Time-To-First-Token) P95 SLA** (`latency_sla_ms`), Prometheus `/metrics`, and Alert Webhooks (Feishu / DingTalk / WeCom / Slack).
- **Least-Privilege Action Presets**:
  - Built-in cross-platform `action_presets` (`lmstudio`, `ollama`, `nvidia`, `docker`, `k8s`) with strict Hub + Agent parameter validation, **no shell execution**, and Web UI parameter forms.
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
# Terminal 1: start Hub (copy configs/hub.example.json -> configs/hub.json)
./bin/ailoom-hub -config configs/hub.json

# Terminal 2: start Agent (copy configs/agent.example.json -> configs/agent.json)
./bin/ailoom-agent -config configs/agent.json
```

Open `http://127.0.0.1:9800/` in your browser and sign in with the default admin account (`admin` / `admin123`); you will be prompted to set a strong password on first login.

## Production Linux Deployment

### Cross-Compile Release Package (from Windows or Linux)

```powershell
# Builds linux/amd64 binaries, example configs, and systemd units into dist/
.\scripts\build-release.ps1 -Target linux-amd64
```

Supported targets: `linux-amd64`, `linux-arm64`, `windows-amd64`, `all`.

### Deploy with `systemd` or Docker Compose

- **systemd**: Use [deploy/systemd/ailoom-hub.service](deploy/systemd/ailoom-hub.service) and [deploy/systemd/ailoom-agent.service](deploy/systemd/ailoom-agent.service).
- **Docker Compose**: Place `configs/hub.json` and `certs/` in place, then run `docker compose up -d --build`.

## Documentation

- [Usage Guide (使用说明)](docs/USAGE.md): Deployment, mTLS setup, API authentication, upstream third-party APIs, and accelerator telemetry configuration.
- [Development & Extension Guide (二次开发说明)](docs/DEVELOPMENT.md): Embedding AILoom via `pkg/ailoom`, adding custom backend APIs & Web UI pages, and registering custom security or hardware telemetry drivers.

## License

Apache License 2.0. See [LICENSE](LICENSE).
