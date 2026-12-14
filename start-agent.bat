@echo off
chcp 65001 >nul
setlocal
cd /d "%~dp0"

if not exist "bin\ailoom-agent.exe" (
    echo [ERROR] 未找到 bin\ailoom-agent.exe，请先执行编译。
    pause
    exit /b 1
)

if not exist "configs\agent.json" (
    echo [INFO] 未找到 configs\agent.json，正在从 configs\agent.example.json 复制默认配置...
    copy /y "configs\agent.example.json" "configs\agent.json" >nul
)

echo ==================================================
echo   启动 AILoom Agent 边缘节点
echo   配置文件: configs\agent.json
echo ==================================================
"bin\ailoom-agent.exe" -config "configs\agent.json"
pause