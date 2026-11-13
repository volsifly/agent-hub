# -*- coding: utf-8 -*-
"""调度员跨轮记忆自测（纯本地离线，临时 DB/目录，不联网）。

运行：.venv/bin/python tests/test_dispatcher_memory.py

覆盖验证：
1. 配置默认值：HISTORY_AUTO_CONTEXT_ENABLED 默认开启、条数默认 30；
2. 冷启动预加载：从 messages 表预加载最近 N 条用户/助手消息为 AgentScope Msg，
   文本带「时间 | 渠道:xx」前缀（与 read_chat_history 输出格式一致，跨渠道可区分），
   exclude_message_id 正确排除当前触发消息；
3. 每轮写回：record_round 把本轮事件文本 + 调度员回复写回持久记忆，并按上限裁剪；
4. 端到端离线自测（stub 模型，不联网）：
   - 跨轮记忆注入后，模型收到的消息里包含最近对话（含渠道前缀）与本轮事件文本；
   - 调度员能正常调用工具（stub 模型返回 read_chat_history 工具调用 → 工具真实执行
     → 工具结果回到下一轮模型输入）；
   - ReAct 的工具调用记录不污染持久记忆（记忆只存干净文本）；
   - 下一轮事件自动带上上一轮的用户输入与回复（跨轮上下文）；
5. pipeline 主链路：handle_user_message 落库的用户消息作为当前输入不重复注入，
   回复写回记忆；
6. 回退路径：HISTORY_AUTO_CONTEXT_ENABLED=false 时回退为系统提示文本注入。
"""
import asyncio
import json
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_memory_test_"))
config.DATA_DIR = _TMP
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.MEDIA_DIR = _TMP / "media"
config.WECHAT_MEDIA_DIR = _TMP / "media" / "wechat"
config.WORKSPACE_DIR = _TMP / "ws"
config.MEMORY_PATH = _TMP / "memory.md"
config.AGENTS_MD_PATH = _TMP / "AGENTS.md"
config.CUSTOM_SKILLS_DIR = _TMP / "skills"
config.TASK_RUNS_DIR = _TMP / "task_runs"
for _d in (config.UPLOAD_DIR, config.MEDIA_DIR, config.WECHAT_MEDIA_DIR, config.WORKSPACE_DIR):
    _d.mkdir(parents=True, exist_ok=True)

from agentscope.message import TextBlock, ToolCallBlock  # noqa: E402
from agentscope.model import ChatModelBase, ChatResponse  # noqa: E402
from agentscope.formatter import OpenAIChatFormatter  # noqa: E402

from app import db, dispatcher_memory, orchestrator, pipeline  # noqa: E402

db.init_db()

results: list[str] = []


def check(name: str, cond: bool, detail: str = "") -> None:
    line = f"{'PASS' if cond else 'FAIL'}  {name}" + (f"  ({detail})" if detail else "")
    results.append(line)
    if not cond:
        print("\n".join(results))
        raise SystemExit(1)


def msg_text(m) -> str:
    """Msg → 纯文本（content 可能是 str 或 block 列表）。"""
    c = m.content
    if isinstance(c, str):
        return c
    return "\n".join(b.text for b in c if getattr(b, "text", None))


def all_text(raw_msgs) -> str:
    return "\n".join(msg_text(m) for m in raw_msgs)


def tool_result_count(raw_msgs) -> int:
    n = 0
    for m in raw_msgs:
        c = m.content
        if isinstance(c, list):
            n += sum(1 for b in c if getattr(b, "type", "") == "tool_result")
    return n


class StubChatModel(ChatModelBase):
    """不联网的本地测试对话模型：记录每次模型输入（原始 Msg 列表），按序返回预设回复。"""

    def __init__(self, replies, seen):
        super().__init__(
            credential=None,
            model="stub-chat-model",
            parameters=None,
            stream=False,
            max_retries=0,
            retry_delay=0.01,
        )
        self._replies = list(replies)
        self._seen = seen  # 外部传入的 list，按调用顺序记录 (formatted, raw_msgs)
        self.formatter = OpenAIChatFormatter()

    @classmethod
    def _get_retryable_exceptions(cls):
        return ()

    async def _call_api(self, model_name, messages, tools=None, tool_choice=None, **kwargs):
        formatted = await self.formatter.format(messages)
        self._seen.append((formatted, list(messages)))
        reply = self._replies.pop(0)
        if callable(reply):
            reply = reply()
        if isinstance(reply, str):  # 纯文本回复包装成 TextBlock（ChatResponse 只收 block 列表）
            reply = [TextBlock(text=reply)]
        return ChatResponse(content=reply, is_last=True)


async def main() -> None:
    # 固定无独立视觉模型，保证测试可重复、不依赖本机 .env
    config.VISION_BASE_URL = ""
    config.VISION_API_KEY = ""
    config.VISION_MODEL = ""

    # 0. 默认配置检查
    check(
        "默认配置：HISTORY_AUTO_CONTEXT_ENABLED=True 且条数默认 30",
        config.HISTORY_AUTO_CONTEXT_ENABLED is True
        and config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES == 30
        and dispatcher_memory.memory_enabled() is True,
        f"enabled={config.HISTORY_AUTO_CONTEXT_ENABLED} "
        f"max={config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES}",
    )

    # 1. 冷启动预加载：从 messages 表预加载最近 N 条（带渠道前缀，排除当前消息）
    sid = "default"
    rows = [
        ("user", "帮我在 web 上查下天气", "web"),
        ("assistant", "已把天气查询任务提交给 codex。", "web"),
        ("user", "钉钉这边也看一下明天温度", "dingtalk"),
        ("assistant", "收到，明天温度的查询也排上了。", "dingtalk"),
        ("user", "微信发我一份周报模板", "wechat"),
    ]
    ids = [db.insert_message(sid, role, None, content, channel=ch)
           for role, content, ch in rows]
    current_id = ids[-1]  # 模拟"当前触发消息"（不应被预加载进记忆）

    dispatcher_memory.reset(sid)
    seeded = dispatcher_memory.build_context_messages(sid, exclude_message_id=current_id)
    seeded_text = "\n".join(msg_text(m) for m in seeded)
    check(
        "冷启动预加载：排除当前消息后载入其余 4 条，旧→新，角色与 DB 一致",
        len(seeded) == 4
        and [m.role for m in seeded] == ["user", "assistant", "user", "assistant"]
        and msg_text(seeded[0]).endswith("帮我在 web 上查下天气"),
        f"n={len(seeded)} roles={[m.role for m in seeded]}",
    )
    check(
        "渠道标识保留：历史消息带「时间 | 渠道:xx」前缀，与 read_chat_history 格式一致",
        "渠道:web" in seeded_text and "渠道:dingtalk" in seeded_text
        and "渠道:wechat" not in seeded_text  # 当前(微信)消息被排除
        and "调度助手" in seeded_text and "用户" in seeded_text,
        seeded_text[:120] + "…",
    )
    check(
        "预加载结果持久复用：第二次 build 返回同内容（跨请求复用同一记忆列表）",
        dispatcher_memory.build_context_messages(sid) == seeded
        or "\n".join(msg_text(m) for m in dispatcher_memory.build_context_messages(sid)) == seeded_text,
    )

    # 2. 每轮写回：record_round 追加本轮事件文本与回复；超上限裁剪最旧
    dispatcher_memory.record_round(sid, "[输入事件: 用户消息 | 渠道: web]\n用户说：测试一轮",
                                   "测试回复一轮")
    mem = dispatcher_memory.get_memory(sid)
    check(
        "写回：本轮 UserMsg 文本与调度员回复进入持久记忆",
        msg_text(mem[-2]) == "[输入事件: 用户消息 | 渠道: web]\n用户说：测试一轮"
        and msg_text(mem[-1]) == "测试回复一轮"
        and mem[-2].role == "user" and mem[-1].role == "assistant",
    )
    orig_max = config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES
    config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES = 4
    dispatcher_memory.record_round(sid, "再测一轮", "再测回复")
    mem2 = dispatcher_memory.get_memory(sid)
    config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES = orig_max
    check(
        "裁剪：超过 HISTORY_AUTO_CONTEXT_MAX_MESSAGES 时丢最旧条目",
        len(mem2) == 4
        and msg_text(mem2[0]).endswith("测试一轮")
        and msg_text(mem2[-1]) == "再测回复"
        and all("帮我在 web 上查下天气" not in msg_text(m) for m in mem2),
        f"n={len(mem2)}",
    )
    dispatcher_memory.reset(sid)

    # 3. 端到端离线自测：stub 模型两轮调用（先调 read_chat_history 工具，再最终回复）
    orig_build_model = orchestrator._build_model
    seen: list = []
    reply1 = [ToolCallBlock(id="call_1", name="read_chat_history",
                            input=json.dumps({"limit": 3}))]
    reply2 = "记忆链路自测完成：历史已自动带入，工具调用正常。"
    orchestrator._build_model = lambda multimodal=False: StubChatModel([reply1, reply2], seen)

    try:
        out1 = await orchestrator.run_event_dispatcher(
            sid, None, "[输入事件: 用户消息 | 渠道: web]\n用户说：第一轮事件", lambda *a: None)
        # 3a. 第一轮模型输入包含预加载历史（含渠道前缀）+ 本轮事件文本
        first_input = all_text(seen[0][1])
        check(
            "端到端：模型输入包含预加载的最近对话（渠道前缀保留）与本轮事件文本",
            "渠道:web" in first_input and "渠道:dingtalk" in first_input
            and "帮我在 web 上查下天气" in first_input
            and "第一轮事件" in first_input,
            first_input[-120:],
        )
        # 3b. 工具真实执行：第二轮模型输入里出现 read_chat_history 的 tool_result
        check(
            "端到端：调度员正常调用 read_chat_history 工具，工具结果回到模型输入",
            tool_result_count(seen[1][1]) >= 1
            and "第一轮事件" in all_text(seen[1][1]),
            f"tool_results={tool_result_count(seen[1][1])}",
        )
        check("端到端：agent 返回最终回复", out1 == reply2, out1[:60])
        # 3c. 写回：本轮事件文本 + 最终回复进入持久记忆；工具调用记录不污染记忆
        mem_after = dispatcher_memory.get_memory(sid)
        mem_texts = [msg_text(m) for m in mem_after]
        check(
            "端到端：写回本轮 UserMsg/回复，且 ReAct 工具调用记录不进持久记忆",
            mem_texts[-2] == "[输入事件: 用户消息 | 渠道: web]\n用户说：第一轮事件"
            and mem_texts[-1] == reply2
            and all("tool_result" not in t and "read_chat_history" not in t for t in mem_texts),
        )
        # 3d. 跨轮上下文：第二轮事件自动带上第一轮的用户输入与回复
        seen.clear()
        out2 = await orchestrator.run_event_dispatcher(
            sid, None, "[输入事件: 用户消息 | 渠道: dingtalk]\n用户说：第二轮事件",
            lambda *a: None)
        second_input = all_text(seen[0][1])
        check(
            "跨轮上下文：第二轮模型输入自动包含第一轮的事件文本与调度员回复",
            "第一轮事件" in second_input and reply2 in second_input
            and "第二轮事件" in second_input
            and "渠道:dingtalk" in second_input,
        )
    finally:
        orchestrator._build_model = orig_build_model
        dispatcher_memory.reset(sid)

    # 4. pipeline 主链路：当前落库消息不重复注入；回复写回记忆
    orig_llm = config.llm_configured
    config.llm_configured = lambda: True
    seen.clear()
    orchestrator._build_model = lambda multimodal=False: StubChatModel(
        ["已了解，继续。"], seen)
    try:
        u_id, r_id = await pipeline.handle_user_message(
            sid, "网页上问：第一轮历史里有几条？", channel="web")
        model_input = all_text(seen[0][1])
        check(
            "pipeline 主链路：模型输入含 DB 预加载历史，当前消息只出现一次（不重复注入）",
            "帮我在 web 上查下天气" in model_input
            and model_input.count("第一轮历史里有几条") == 1,
            f"count={model_input.count('第一轮历史里有几条')}",
        )
        reply_row = db.get_message(r_id)
        mem_texts = [msg_text(m) for m in dispatcher_memory.get_memory(sid)]
        check(
            "pipeline 主链路：本轮事件文本与回复已写回持久记忆",
            reply_row is not None and "已了解，继续。" in reply_row["content"]
            and any("第一轮历史里有几条" in t for t in mem_texts)
            and any("已了解，继续。" in t for t in mem_texts),
        )
    finally:
        orchestrator._build_model = orig_build_model
        config.llm_configured = orig_llm
        dispatcher_memory.reset(sid)

    # 5. 回退路径：开关关闭时回退系统提示注入，记忆不再写入
    config.HISTORY_AUTO_CONTEXT_ENABLED = False
    try:
        section = orchestrator._recent_history_section(sid, exclude_message_id=None)
        check(
            "回退路径：开关关闭后 _recent_history_section 仍产出系统提示段落",
            bool(section) and "帮我在 web 上查下天气" in section,
        )
        dispatcher_memory.record_round(sid, "不应写入", "不应写入回复")
        check(
            "回退路径：开关关闭后 record_round 为 no-op",
            dispatcher_memory.get_memory(sid) == [],
        )
    finally:
        config.HISTORY_AUTO_CONTEXT_ENABLED = True
        dispatcher_memory.reset(sid)

    print("\n".join(results))
    print(f"\n全部通过：{len(results)} 项检查 ✓")


if __name__ == "__main__":
    asyncio.run(main())
