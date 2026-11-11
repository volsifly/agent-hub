#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""微信通道独立进程入口（**可选，通常不需要**）。

主服务 run.py 默认已启用微信（WECHAT_ENABLED=1 / WECHAT_TRANSPORT=ilink），
启动时 lifespan 自动拉起 ilink 长轮询，无需任何环境变量、无需 Node /
openclaw 宿主 / 网关重启。**因此正常情况不要运行本脚本**。

本脚本仅用于「把微信长轮询挪到独立进程」的可选场景：

    .venv/bin/python scripts/run_wechat.py

⚠️ 二选一：主服务默认已启用微信，若再开本独立进程，同一消息会被两个进程
重复消费。用本脚本前须先在主服务侧关闭微信（主 ecosystem.config.cjs 的 env
设 WECHAT_ENABLED="0"）。首次启用还需用手机微信扫一次码
（GET /api/wechat/qrcode）；webhook 接入层另需配 WECHAT_WEBHOOK_URL 与桥接服务。

独立进程与主服务共用同一个 SQLite：入站消息进任务队列（写在 DB），由先取到
任务的进程 worker 执行。与 scripts/run_dingtalk.py 同一套模式。

显式设 WECHAT_ENABLED=0 / WECHAT_TRANSPORT=none 时本脚本立即返回，不连微信。
"""
import asyncio
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import config, db, events, pipeline, task_queue, wechat  # noqa: E402


async def main() -> None:
    db.init_db()
    if not config.wechat_channel_enabled():
        print("[wechat] 未启用（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none），退出。"
              " 启用步骤见 agent_self_reports 报告与 app/wechat.py 顶部说明。",
              flush=True)
        return
    events.set_handler(pipeline.handle_event)
    await task_queue.start()
    await events.start()
    await wechat.start()
    if not wechat.status().get("connected"):
        print(f"[wechat] 接入层不可用，退出：{wechat.status().get('last_error')}", flush=True)
        return
    print("[wechat] 独立进程已启动，Ctrl-C 退出", flush=True)
    try:
        while True:
            await asyncio.sleep(3600)
    finally:
        await wechat.stop()
        await events.stop()
        await task_queue.stop()


if __name__ == "__main__":
    try:
        asyncio.run(main())
    except KeyboardInterrupt:
        pass
