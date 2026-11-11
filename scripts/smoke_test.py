# -*- coding: utf-8 -*-
"""冒烟测试：不开真实 CLI、不配 LLM，用 mock agent 验证事件驱动全链路。

    MOCK_AGENT=1 .venv/bin/python scripts/smoke_test.py

覆盖：POST 即返回 → 回执（输出事件）→ CLI 后台执行 → 完成钩子事件 →
调度员汇报消息（按 session 回传）→ 三表落库 → 自包含任务说明 → memory.md。
"""
import asyncio
import os
import sys
import tempfile
from pathlib import Path

# 必须在导入 app 之前设置环境（config 在 import 时读取）
_tmp = tempfile.mkdtemp(prefix="agent-hub-smoke-")
os.environ["MOCK_AGENT"] = "1"
os.environ["AGENT_HUB_DATA_DIR"] = _tmp

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import config, db, events, orchestrator, pipeline, task_queue  # noqa: E402

# 测试"无 LLM"路径：强制禁用（不受本机 .env 实际配置影响）
config.LLM_API_KEY = ""
config.LLM_MODEL = ""

SESSION = "default"  # 与线上一致：固定单一会话线程


def check(name: str, cond: bool, detail: str = "") -> bool:
    mark = "✅" if cond else "❌"
    print(f"  {mark} {name}" + (f"  ({detail})" if detail else ""))
    return cond


async def wait_task(task_id: str, timeout: float = 15.0) -> dict:
    for _ in range(int(timeout * 10)):
        row = db.get_task(task_id)
        if row["status"] in ("done", "failed", "cancelled"):
            return row
        await asyncio.sleep(0.1)
    return db.get_task(task_id)


async def main() -> int:
    db.init_db()
    orchestrator.ensure_memory_file()
    events.set_handler(pipeline.handle_event)
    await task_queue.start()
    await events.start()
    print(f"== 小满（Xiaoman）冒烟测试（数据目录: {_tmp}）==\n")
    ok = True

    # --- 场景 1：@mock 事件驱动全链路（回执 → 后台执行 → 完成钩子汇报） ---
    print("[1] 发送任务: @mock 请输出 hello world 并生成产出文件")
    row = task_queue.create_task(SESSION, "@mock 请输出 hello world 并生成产出文件", None)
    task = await wait_task(row["id"])
    ok &= check("任务很快到达 done（回执即输出事件）", task["status"] == "done",
                f"status={task['status']} error={task['error']}")
    ok &= check("回执是后台提交式（不含执行结果）", "后台执行" in (task["result"] or ""))
    ok &= check("任务记录了 session", task["session_id"] == SESSION)
    ok &= check("任务关联了用户消息 id", bool(task["message_id"]))

    # 等待 CLI 后台执行结束 + 完成钩子事件产出汇报消息
    report = None
    for _ in range(100):
        rows = db.get_messages_after(task["reply_message_id"], SESSION)
        reports = [m for m in rows if m["role"] == "assistant" and "执行结束" in m["content"]]
        if reports:
            report = reports[0]
            break
        await asyncio.sleep(0.1)
    ok &= check("完成钩子事件产出了汇报消息", report is not None)
    ok &= check("汇报消息落在同一 session", report is not None and report["session_id"] == SESSION)

    runs = db.get_runs_for_message(task["message_id"])
    ok &= check("执行记录已通过 message_id 关联到任务",
                len(runs) == 1 and runs[0]["status"] == "done")
    ok &= check("执行输出已写入 DB", "hello world" in (runs[0]["output"] if runs else ""))
    ok &= check("CLI prompt 是自包含任务（带澄清机制、不带对话原文）",
                "hello world" in runs[0]["prompt"]
                and "需要用户澄清" in runs[0]["prompt"]
                and "recent_conversation" not in runs[0]["prompt"])
    ok &= check("mock 产出文件已生成在工作目录",
                (Path(config.WORKSPACE_DIR) / SESSION / "mock_output.txt").exists())

    # --- 场景 2：无前缀 + 无 LLM → 提示路径 ---
    print("\n[2] 发送: 自然语言问题（无 LLM 场景）")
    row2 = task_queue.create_task(SESSION, "帮我写个快速排序", None)
    task2 = await wait_task(row2["id"])
    ok &= check("无 LLM 时回复 @前缀指引", "LLM_API_KEY" in (task2["result"] or ""))
    ok &= check("该任务不产生执行记录", not db.get_runs_for_message(task2["message_id"]))

    # --- 场景 3：调度员记忆文件 memory.md ---
    print("\n[3] 调度员记忆文件")
    ok &= check("memory.md 已创建", config.MEMORY_PATH.exists())
    ok &= check("记忆文件带说明头",
                "Dispatcher Memory" in config.MEMORY_PATH.read_text(encoding="utf-8"))

    # --- 场景 4：事件静默机制 ---
    print("\n[4] 静默事件（调度员判断不回复）")
    await events.emit(events.Event(
        type=events.SYSTEM, session_id=SESSION,
        payload={"note": "纯系统事件测试"},
    ))
    await asyncio.sleep(0.3)  # 事件 worker 同步处理（handler 未设 LLM 路径外默认跳过）
    ok &= check("SYSTEM 事件被静默跳过（无新消息）",
                not db.get_messages_after(task2["reply_message_id"], SESSION))

    # --- 场景 5：无残留任务 ---
    print("\n[5] 恢复与清理")
    ok &= check("未完成任务查询为空", db.get_unfinished_tasks() == [])

    await events.stop()
    await task_queue.stop()
    print("\n" + ("=" * 46))
    print("🎉 冒烟测试全部通过" if ok else "💥 存在失败项，请检查上方标记")
    return 0 if ok else 1


if __name__ == "__main__":
    sys.exit(asyncio.run(main()))
