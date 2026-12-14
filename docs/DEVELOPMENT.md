# AILoom 二次开发与扩展说明

AILoom 的核心设计理念是 **Core-as-a-Library（内核即库）**：除了直接运行官方单二进制外，任何外部 Go 项目（如脑机接口平台、物联网中枢、企业内部 AI 平台）都可以通过 `go get` 引入 AILoom，在不 fork 和不修改核心源码的前提下，自由扩展：

1. **自定义后端 HTTP API**
2. **自定义前端 Web 管理页面（自动挂载进 Hub 导航栏）**
3. **自定义传输层安全协议（例如合规/企业专有 TLS 驱动）**
4. **自定义硬件/加速器采集驱动（NPU / 国产 GPU / 专用采集设备）**

---

## 1. 公开扩展包一览

| 包路径 | 用途 |
| :--- | :--- |
| `github.com/ailoom-io/ailoom/pkg/ailoom` | 公开启动门面：创建并运行 `Hub` / `Agent`，挂载扩展 |
| `github.com/ailoom-io/ailoom/pkg/extension` | 后端路由与前端静态 Web 页面扩展接口 |
| `github.com/ailoom-io/ailoom/pkg/security` | 传输安全 `Provider` 注册表（默认 `tls` / `insecure`）与 CA 证书工具 |
| `github.com/ailoom-io/ailoom/pkg/telemetry` | 硬件/加速器指标采集 `Collector` 注册表 |

---

## 2. 在外部项目中引入并扩展后端 API + 前端页面

在你的业务项目中执行：

```bash
go get github.com/ailoom-io/ailoom@latest
```

编写一个实现 `extension.HubExtension` 的业务扩展模块：

```go
package main

import (
	"context"
	"embed"
	"io/fs"
	"log"
	"net/http"

	"github.com/ailoom-io/ailoom/pkg/ailoom"
	"github.com/ailoom-io/ailoom/pkg/extension"
)

//go:embed web_dist/*
var myWebAssets embed.FS

type MyBusinessExtension struct{}

func (e *MyBusinessExtension) Name() string { return "my-domain-ext" }

func (e *MyBusinessExtension) Register(r extension.HubRegistrar) error {
	// 1. 注册自定义后端 API（自动复用 Hub 端口和 API Key 鉴权中间件）
	r.RegisterHTTPRoute("/api/v1/my-biz/ping", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","module":"my-domain-ext"}`))
	}))

	// 2. 注册自定义前端页面（静态文件自动挂载在 /ext/my-biz/，顶部导航栏自动出现切换 Tab）
	subFS, err := fs.Sub(myWebAssets, "web_dist")
	if err != nil {
		return err
	}
	return r.RegisterWebModule(extension.WebModule{
		ID:          "my-biz",
		Title:       "业务控制台",
		Description: "自定义领域管理页面",
		Assets:      subFS,
	})
}

func main() {
	cfg, err := ailoom.LoadHubConfig("configs/hub.json")
	if err != nil {
		log.Fatal(err)
	}
	h, err := ailoom.NewHub(cfg)
	if err != nil {
		log.Fatal(err)
	}

	// 挂载第三方扩展
	if err := h.UseExtension(&MyBusinessExtension{}); err != nil {
		log.Fatal(err)
	}

	log.Fatal(h.Run(context.Background()))
}
```

说明：
- 扩展中通过 `/api/...` 注册的后端接口，**自动受 Hub 的 `auth.api_keys` 鉴权中间件保护**。
- 前端页面可通过 `sessionStorage.getItem("ailoom_api_key")` 复用用户在 Hub 顶部输入的 API Key。

---

## 3. 扩展自定义传输安全协议（`pkg/security`）

如果下游项目需要替换底层 gRPC 加密套件（例如对接特定合规协议或硬件 HSM/KMS），只需实现 `security.Provider` 并在 `init()` 中注册：

```go
package customsec

import (
	"github.com/ailoom-io/ailoom/pkg/security"
	"google.golang.org/grpc/credentials"
)

type customProvider struct{}

func (p *customProvider) ServerCredentials(cfg security.Config) (credentials.TransportCredentials, error) {
	// 从 cfg.CertFile / cfg.KeyFile / cfg.Options["enc_cert_file"] 等读取配置
	// 注意：自定义 TLS 配置需开启 HTTP/2 ALPN ("h2")
	return myCustomServerCreds(cfg)
}

func (p *customProvider) ClientCredentials(cfg security.Config) (credentials.TransportCredentials, error) {
	return myCustomClientCreds(cfg)
}

func init() {
	security.RegisterProvider("custom-tls", &customProvider{})
}
```

随后在 `hub.json` 和 `agent.json` 中将 `tls.mode` 改为 `"custom-tls"` 即可零侵入切换。

---

## 4. 扩展自定义硬件采集器（`pkg/telemetry`）

如果不想通过外部脚本（`exec_json`），而是直接用 Go 调用 SDK / 系统接口采集专用硬件状态：

```go
package customhw

import (
	"context"

	"github.com/ailoom-io/ailoom/pkg/telemetry"
)

type myAccelerator struct{}

func (m *myAccelerator) Collect(ctx context.Context) ([]telemetry.Metrics, error) {
	return []telemetry.Metrics{
		{
			Index:              0,
			Name:               "Custom-Accelerator-0",
			VRAMUsedMB:         4096,
			VRAMTotalMB:        16384,
			UtilizationPercent: 25.0,
			TemperatureC:       45.0,
		},
	}, nil
}

func init() {
	telemetry.Register("my_hw", func(cfg telemetry.Config) (telemetry.Collector, error) {
		return &myAccelerator{}, nil
	})
}
```

在 `agent.json` 中配置 `"telemetry": {"driver": "my_hw"}` 即可自动随心跳上报到 Hub 与 Web 管理台。

---

## 5. 修改 Protobuf 协议与本地测试

协议定义位于 `proto/ailoom/v1/tunnel.proto`。修改后运行：

```powershell
# 推荐使用 buf（纯 Go，无需单独安装 C++ protoc）
./scripts/gen-proto.ps1
```

运行全量单元测试与端到端测试（包含 mTLS 双向认证、反向流推理、白名单拦截、HTTP 鉴权和扩展挂载）：

```bash
go test -v ./...
```
