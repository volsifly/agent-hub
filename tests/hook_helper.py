# -*- coding: utf-8 -*-
"""测试共享 helper：本地 hook 回调服务器 + 终态轮询。

模拟调度员的 POST /api/events 入口：收到 task_hook_runner 推送的
agent_completed 事件后，在主事件循环里执行 cli_agents.finalize_run_from_event
（落账 + 拉起排队中的下一个 run），与生产链路 server.push_event → pipeline 一致。
"""
import asyncio
import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

TERMINAL = {"done", "failed", "timeout", "canceled", "interrupted"}


def start_hook_server(cli_agents, results: list | None = None):
    """起一个本地回调服务器，返回 (server, received)。received 收完整事件 body。

    需在 asyncio.run(main()) 内（有运行中事件循环时）调用；
    也可传 loop= 显式指定。"""
    try:
        loop = asyncio.get_running_loop()
    except RuntimeError:
        loop = asyncio.new_event_loop()
        asyncio.set_event_loop(loop)

    def _finalize(payload):
        try:
            cli_agents.finalize_run_from_event(payload)
            if results is not None:
                results.append(("finalized", payload.get("run_id")))
        except Exception as exc:  # noqa: BLE001
            if results is not None:
                results.append(("error", f"{type(exc).__name__}: {exc}"))

    class Handler(BaseHTTPRequestHandler):
        def do_POST(self):
            n = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(n))
            if results is not None:
                results.append(("event", body))
            # 在主事件循环线程执行落账（finalize 会 create_task 触发 resume 降级重派）
            loop.call_soon_threadsafe(_finalize, body.get("payload") or {})
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b'{"ok":true}')

        def log_message(self, *a):  # noqa: ANN002
            pass

    srv = HTTPServer(("127.0.0.1", 0), Handler)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, []


def hook_url(srv) -> str:
    return f"http://127.0.0.1:{srv.server_address[1]}/api/events"


async def wait_run_done(db, message_id: int, timeout: float = 20.0) -> dict:
    """轮询等待某 message 的 run 到终态（detached 派发即返，结果由 hook 异步回报）。"""
    deadline = asyncio.get_event_loop().time() + timeout
    while asyncio.get_event_loop().time() < deadline:
        rows = db.get_runs_for_message(message_id)
        if rows and rows[0]["status"] in TERMINAL:
            return rows[0]
        await asyncio.sleep(0.1)
    raise TimeoutError(f"message={message_id} 的 run 未在 {timeout}s 内到终态")
