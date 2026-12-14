@echo off
setlocal
cd /d "%~dp0"

if not exist "bin\ailoom-hub.exe" (
    echo [ERROR] bin\ailoom-hub.exe not found. Please build first.
    pause
    exit /b 1
)

if not exist "configs\hub.json" (
    echo [INFO] configs\hub.json not found. Copying from configs\hub.example.json...
    copy /y "configs\hub.example.json" "configs\hub.json" >nul
)

if not exist "certs\hub.crt" (
    echo [INFO] mTLS certs not found. Initializing local test certs...
    "bin\ailoom-hub.exe" -init-certs -certs-dir certs -hub-hosts "hub.ailoom.local,localhost,127.0.0.1" -node-id edge-gpu-01
)

echo ==================================================
echo   Starting AILoom Hub
echo   Web Dashboard: http://127.0.0.1:9800
echo   gRPC Listen  : 0.0.0.0:9443 (mTLS)
echo ==================================================
"bin\ailoom-hub.exe" -config "configs\hub.json"
pause
