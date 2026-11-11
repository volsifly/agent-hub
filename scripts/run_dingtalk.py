#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""钉钉通道独立进程入口（可选）。

通常建议与 agent-hub 主服务同进程运行（run.py 已自动拉起，无需本脚本）。
若希望钉钉长连接独立于 FastAPI 服务运行，可：

    .venv/bin/python scripts/run_dingtalk.py

本脚本与主服务共用同一个 SQLite，通过 DB 解耦：入站消息进任务队列（写在 DB），
由主服务进程的 worker 消费；注意：任务队列 worker 依赖 asyncio 内存队列，
独立进程入队的任务只有本进程内 worker 能执行——因此独立运行时本进程也会启动
事件总线和任务队列 worker（两者均只写 DB + 本进程执行），主服务不再重复消费
同一任务（任务行有状态机，先取到者执行）。
"""
import asyncio
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import db, dingtalk, events, pipeline, task_queue  # noqa: E402


async def main() -> None:
    db.init_db()
    if not dingtalk.status()["configured"]:
        print("[dingtalk] 凭据未配置（DINGTALK_APP_KEY/APP_SECRET/ROBOT_CODE），退出", flush=True)
        return
    task_queue.create_task  # noqa: B018  确认模块可用
    events.set_handler(pipeline.handle_event)
    await task_queue.start()
    await events.start()
    channel = dingtalk.get_channel()
    await channel.start()
    print("[dingtalk] 独立进程已启动，Ctrl-C 退出", flush=True)
    try:
        while True:
            await asyncio.sleep(3600)
    finally:
        await dingtalk.stop()
        await events.stop()
        await task_queue.stop()


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
