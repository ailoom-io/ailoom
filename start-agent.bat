@echo off
setlocal
cd /d "%~dp0"

if not exist "bin\ailoom-agent.exe" (
    echo [ERROR] bin\ailoom-agent.exe not found. Please build first.
    pause
    exit /b 1
)

if not exist "configs\agent.json" (
    echo [INFO] configs\agent.json not found. Copying from configs\agent.example.json...
    copy /y "configs\agent.example.json" "configs\agent.json" >nul
)

echo ==================================================
echo   Starting AILoom Agent
echo   Config: configs\agent.json
echo ==================================================
"bin\ailoom-agent.exe" -config "configs\agent.json"
pause
