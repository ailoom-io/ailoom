@echo off
chcp 65001 >nul
setlocal
cd /d "%~dp0"

if not exist "bin\ailoom-hub.exe" (
    echo [ERROR] 未找到 bin\ailoom-hub.exe，请先执行编译。
    pause
    exit /b 1
)

if not exist "configs\hub.json" (
    echo [INFO] 未找到 configs\hub.json，正在从 configs\hub.example.json 复制默认配置...
    copy /y "configs\hub.example.json" "configs\hub.json" >nul
)

if not exist "certs\hub.crt" (
    echo [INFO] 未检测到 mTLS 证书，正在自动初始化本地测试证书...
    "bin\ailoom-hub.exe" -init-certs -certs-dir certs -hub-hosts "hub.ailoom.local,localhost,127.0.0.1" -node-id edge-gpu-01
)

echo ==================================================
echo   启动 AILoom Hub 服务端
echo   Web 管理台: http://127.0.0.1:8080
echo   gRPC 端口 : 0.0.0.0:9443 (mTLS)
echo ==================================================
"bin\ailoom-hub.exe" -config "configs\hub.json"
pause