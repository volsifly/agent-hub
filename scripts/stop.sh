#!/bin/bash
# 小满（Xiaoman）停止脚本：先停监督进程，再停服务进程
cd "$(dirname "$0")/.."
STOPPED=0
if [ -f data/server.pid ]; then
    SUP=$(cat data/server.pid)
    if kill -0 "$SUP" 2>/dev/null; then
        kill "$SUP" 2>/dev/null
        STOPPED=1
    fi
    rm -f data/server.pid
fi
# 精确匹配本项目的 run.py 进程（脚本内不会出现在你的交互命令行里）
pkill -9 -f "python run\.py" 2>/dev/null && STOPPED=1
sleep 1
if [ "$STOPPED" = "1" ]; then
    echo "已停止"
else
    echo "没有在运行的实例"
fi
