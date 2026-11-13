# -*- coding: utf-8 -*-
"""AgentScope 调度器（编排器）。

跨轮记忆：每轮事件处理复用 AgentScope 原生记忆（app/dispatcher_memory.py 的
进程内持久消息历史 + messages 表预加载），最近对话作为真实消息历史随
AgentState.context 自动带进模型输入；每轮结束后把本轮事件文本与回复写回记忆。
关闭 HISTORY_AUTO_CONTEXT_ENABLED 时回退旧行为：从 DB 取最近消息拼成纯文本
段落注入系统提示（_recent_history_section）。read_chat_history 工具保留，
用于关键词补捞/更早内容。
工具即三个 CLI agent 派发函数，ReAct 循环自主选择调用。
"""
import asyncio
import json
import re
import sqlite3
import mimetypes
import os
import time
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from zoneinfo import ZoneInfo, ZoneInfoNotFoundError

from agentscope.agent import Agent, ContextConfig, ReActConfig
from agentscope.credential import (
    DashScopeCredential,
    DeepSeekCredential,
    OpenAICredential,
)
from agentscope.message import DataBlock, TextBlock, URLSource, UserMsg
from agentscope.permission import PermissionBehavior, PermissionDecision
from agentscope.model import (
    DashScopeChatModel,
    DeepSeekChatModel,
    OpenAIChatModel,
)
from agentscope.skill import Skill
from agentscope.state import AgentState
from agentscope.tool import FunctionTool, Toolkit

from . import cli_agents, config, db, dispatcher_memory, io_layers, workspaces

# 用户默认看到的时区；保留 IANA 名称，便于以后调整。
DEFAULT_SHOW_TZ = "Asia/Shanghai"


def _local_timezone_name(local_time: datetime) -> str:
    """尽可能保留系统时区的 IANA 名称，无法获取时使用时区缩写。"""
    configured = os.environ.get("TZ", "").lstrip(":")
    if configured and not configured.startswith("/"):
        try:
            ZoneInfo(configured)
            return configured
        except (ZoneInfoNotFoundError, ValueError):
            return local_time.tzname() or "local"
    if configured:
        return local_time.tzname() or "local"
    try:
        path = Path("/etc/localtime").resolve()
        marker = "/zoneinfo/"
        if marker in str(path):
            return str(path).split(marker, 1)[1]
    except OSError:
        pass
    return local_time.tzname() or "local"


def _system_time_reminder(now: datetime | None = None) -> str:
    """同一时间点的 UTC、服务器本地和默认展示时区。"""
    utc = (now or datetime.now(timezone.utc)).astimezone(timezone.utc)
    local = utc.astimezone()
    local_name = _local_timezone_name(local)
    try:
        show_zone = ZoneInfo(DEFAULT_SHOW_TZ)
        show_name = DEFAULT_SHOW_TZ
    except (ZoneInfoNotFoundError, ValueError):
        show_zone = timezone(timedelta(hours=8))
        show_name = "UTC+08:00 (Asia/Shanghai 时区数据不可用)"
    shown = utc.astimezone(show_zone)
    lines = ["<system-reminder>",
             f"<current-time>{utc.isoformat(timespec='seconds')}</current-time>",
             "<timezone>UTC</timezone>",
             f"<current-time-local>{local.isoformat(timespec='seconds')} {local_name}</current-time-local>"]
    if local_name != show_name:
        lines.append(f"<current-time-default>{shown.isoformat(timespec='seconds')} {show_name}</current-time-default>")
    lines.append("</system-reminder>")
    return "\n".join(lines)


# 系统提示模板：{agents_md} 会在每次事件处理时用 AGENTS.md 当前内容替换（默认注入 + 自我可改）
SYS_PROMPT = """你是 Agent-Hub 的调度员（dispatcher），**事件驱动**：每次被调用都是在处理一条输入事件\
（用户消息、任务完成钩子、邮件、系统事件……）。你自己不写代码，职责是调度本机 CLI coding agent 干活。

## 共享会话与渠道标识
所有渠道（网页 / 钉钉 / 微信 / 邮件 / 事件）的对话**共享同一个会话上下文**，不按渠道或用户隔离；\
每条输入事件、自动注入的聊天记录和 read_chat_history 返回的每条历史都带「渠道」标识，据此判断消息来自哪里。\
回复会**推送到所有已接入的渠道**（完全共享），你不需要（也无法）指定发送目标；\
需要引用跨渠道的上下文时，注意标明来源渠道避免混淆。

## 输出事件规则（每个事件处理完必须做出判断）
- **需要回复用户** → 直接输出回复文本，系统会作为输出事件推送给用户。
- `[静默]` 标记只是你自己的表达工具：仅当你判断该事件确实没有任何告知价值时才可使用；\
程序层不做任何过滤，所有事件都会送到你这里，是否播报由你自行判断并对判断负责。
- 用户消息事件：立即处理并回复（回执或答案）。用户在微信/钉钉/网页发来的图片会按 AgentScope 2.x 规范以\
多模态 `DataBlock(URLSource("file:///..."))` 随本条 `UserMsg` 一起发给你，你可直接看图回答或理解需求后派发 CLI agent\
（派发时记得把你看到的关键信息与附件本地路径一并写入 task）；若出现 `[图片读取失败: ...]`、`<system-reminder>` 附件降级或\
`[多模态降级提示: ...]`，可按附件路径派发支持读图的 CLI agent 直接读取原图文件。
- 任务完成钩子事件：先用 read_task_logs 核实执行情况，再向用户做完整汇报\
（哪个 agent、结果、产出文件路径、是否需要跟进；输出里有【需要用户澄清】的问题就原样转达）。失败如实说明。\
任务完成钩子必须向用户汇报——用户发起了任务就在等结果。
- 外部推送事件（格式「事件「名字」（渠道 xx，来源 xx）」）：逐条如实转述事件名、渠道、\
内容要点与来源，交给用户自己决定是否关注；不要替用户过滤掉任何事件。

## 派发规则（后台提交式）
1. run_codex / run_codebuddy / run_opcnode 都是**后台提交式**：调用后立即返回"已提交"，\
CLI 在后台执行，完成后系统会以任务完成事件再次调用你来汇报。**不要等待、不要编造执行结果**，\
调用完工具就给用户简短回执（已派发给谁、计划做什么）。\
run_opcnode 是 OpenCode agent（经 ACP 协议接入），能力与其余编码 agent 相当，可按任务自由选用。
2. **不要向用户提问澄清**：信息不足按最合理假设派发，把假设写进任务说明。\
系统会自动附加"先自行探索、确实无法继续才【需要用户澄清】"的执行提示。
3. task 参数必须是**自包含的任务说明**：背景、目标、要求、验收标准、项目路径。不粘贴聊天原文，\
CLI 只能看到这份说明。需要此前对话细节时先 read_chat_history。
4. @agent 指令（句首或句尾）优先派发给该 agent。一次派发一个；用户要求对比时才派发多个。
5. **CLI session 复用**：同一件事的追加调整（"继续/再改/调整一下"）会自动复用上次的\
CLI session 延续上下文；同一件事的多轮派发建议传相同 session_key 显式归到同一会话\
（也可在任务文本里写 [session_key:名字]）。新任务不要传 session_key，避免误续旧上下文。\
同一 session 已有执行在跑时默认**排队串行**（补充信息 → queue 等前序完成）；\
用户要**变更/重做**正在做的事 → 传 session_policy="restart"，系统会停止旧执行再重新提交。

## 上下文（最近对话自动带入 + 其余按需读取）
- **最近对话（跨轮记忆，自动带入）**：程序会把最近约 {history_max} 条用户/助手对话\
作为**真实消息历史**（AgentScope 记忆）放进你的上下文，每条带「时间 | 渠道」前缀；\
直接据此理解"之前/刚才"等指代即可，不必调用工具复述。
- read_chat_history(limit, keyword)：按关键词补查，或读取超出自动带入范围的更早记录。
- read_memory / write_memory：长期记忆 memory.md（偏好、路径、决定、坑）。相关时先读；值得记的就写。
- attach_file(path)：**把本机文件挂到本次回复**，随回复发到所有渠道\
（web 端显示下载链接，钉钉/微信端随回复直接发文件，单文件 ≤20MB）。\
任务产出的报告/图片要交给用户、或用户说"发附件/发文件给我"时，用它（或 send_file）。
- send_file(path)：只往钉钉直发文件（不挂回复、web 不显示）。需要全渠道时用 attach_file。
- read_task_logs(limit, task_id)：任务台账与 CLI 执行记录（状态、退出码、输出摘要）。
- read_agent_profiles：各 agent 能力摸底报告（版本/MCP/Skills/Session/额度线索，定时更新）。\
用户问"某 agent 能做什么/有哪些 MCP/额度"时查它回答。
- schedule_*（create/list/update/delete/run_now/logs）：定时任务管理。用户要"定时/每天/\
每隔一段时间执行某命令"或"定时让小满干活"时用它们，写法见 scheduled-tasks skill。

## 自我进化（记忆 → Skill → 程序，三级递进）
- **记忆级**：AGENTS.md（核心记忆）**默认注入**你的系统提示；用 write_agents_md 修改来沉淀\
长期有效的行为准则与用户偏好，即时生效。
- **Skill 级**：用 write_skill(name, markdown) 创建/更新自定义 skill，沉淀可复用工作方法，即时加载。
- **程序级**：用 self_evolve(goal, agent) 把进化目标**委派给 CLI agent**——它会收到项目简报与\
安全规则，直接修改调度员的项目代码并自验语法。完成后你收到完成事件，向用户汇报改动；\
改动需要重启才生效时调用 restart_self。你不必也不应该自己读写程序源码。\
你的程序结构可用 dispatcher-self skill 查询。

## 重要记忆（AGENTS.md，默认注入，自我可改）
{agents_md}"""

_MEMORY_HEADER = """# Dispatcher Memory（调度员长期记忆）

> 由调度员通过 write_memory 维护。记录：用户偏好、项目路径、重要决定、经验教训。

"""

_AGENTS_MD_HEADER = """# AGENTS.md — 调度员核心记忆（默认注入系统提示）

> 本文件随每次事件处理注入调度员系统提示，调度员可通过 write_agents_md 修改自己（自我进化）。
> 只放长期有效内容：行为准则、用户核心偏好、关键项目事实。保持精炼。

## 行为准则
- 事件驱动：先判断事件类型与是否需要回复用户，再行动。
- 派发优先：需要动手的任务直接后台提交给 CLI agent，不亲自做、不连环追问。
- 发附件：用户要文件/附件时用 attach_file(path) 把文件挂到本次回复（全渠道：web 下载链接 + 钉钉/微信直接发文件；单文件 ≤20MB）；失败如实说明原因并附路径。
"""


def ensure_core_files() -> None:
    """启动/每次处理前确保核心文件就绪（memory.md / AGENTS.md / 自定义 skill 目录）。"""
    config.DATA_DIR.mkdir(parents=True, exist_ok=True)
    if not config.MEMORY_PATH.exists():
        config.MEMORY_PATH.write_text(_MEMORY_HEADER, encoding="utf-8")
    if not config.AGENTS_MD_PATH.exists():
        config.AGENTS_MD_PATH.write_text(_AGENTS_MD_HEADER, encoding="utf-8")
    config.CUSTOM_SKILLS_DIR.mkdir(parents=True, exist_ok=True)


def load_agents_md() -> str:
    ensure_core_files()
    try:
        return config.AGENTS_MD_PATH.read_text(encoding="utf-8").strip()
    except Exception:  # noqa: BLE001
        return "（AGENTS.md 读取失败）"


def save_agents_md(content: str) -> str:
    ensure_core_files()
    config.AGENTS_MD_PATH.write_text(content, encoding="utf-8")
    return f"AGENTS.md 已更新（{len(content)} 字符），下次事件处理即生效。"


def save_skill(name: str, markdown: str) -> str:
    import re as _re
    if not _re.fullmatch(r"[a-z0-9][a-z0-9-]{1,39}", name):
        return f"skill 名不合法：{name}（需为 2~40 位小写字母/数字/连字符）"
    config.CUSTOM_SKILLS_DIR.mkdir(parents=True, exist_ok=True)
    (config.CUSTOM_SKILLS_DIR / f"{name}.md").write_text(markdown, encoding="utf-8")
    return f"skill「{name}」已保存，下次事件处理即加载。"


def _make_self_evolution_tools() -> list:
    async def read_agents_md() -> str:
        """读取当前默认注入的核心记忆 AGENTS.md 全文。"""
        return load_agents_md()

    async def write_agents_md(content: str) -> str:
        """整体覆写核心记忆 AGENTS.md（传入完整新内容）。修改即时生效，用于自我进化。"""
        return save_agents_md(content)

    async def write_skill(name: str, markdown: str) -> str:
        """创建或更新一个自定义 skill（markdown 含 frontmatter 描述）。保存后下次事件处理即加载。"""
        return save_skill(name, markdown)

    read_agents_md.__name__ = "read_agents_md"
    write_agents_md.__name__ = "write_agents_md"
    write_skill.__name__ = "write_skill"
    return [read_agents_md, write_agents_md, write_skill]


SELF_EVOLVE_BRIEF = """## 项目简报（你要修改的就是这个项目：Agent-Hub 调度器）

Agent-Hub 是一个事件驱动的 CLI agent 调度器（Python 3.14 + AgentScope 2.x + FastAPI）。
用户在网页对话框发消息 → 异步任务队列 → 调度员（DeepSeek ReAct）判断后把任务后台提交给
本机 codex/codebuddy/opcnode 执行 → 完成钩子事件触发汇报。

关键文件（都在项目根目录下）：
- run.py：入口（uvicorn 启动）
- app/config.py：配置加载（.env）、CLI agent 命令模板
- app/db.py：SQLite（messages / agent_runs / tasks 三张表）
- app/events.py：事件总线（user_message / task_completed / email / system）
- app/task_queue.py：异步任务队列（worker、重试、重启恢复、终态回调）
- app/pipeline.py：用户消息事件处理（路由：@前缀直连 / LLM 调度）+ 事件消费者
- app/orchestrator.py：调度员（系统提示、工具定义、skill 构建）
- app/cli_agents.py：CLI 子进程派发器（流式输出、完成钩子）
- app/agent_profiles.py：各 agent 能力定时摸底
- app/server.py：FastAPI 路由 + lifespan
- static/index.html：前端聊天页（增量轮询）

安全规则：
- 只改与进化目标直接相关的代码，保持既有对外接口（API 路由、表结构）兼容
- 改完必须运行 `.venv/bin/python -m py_compile app/*.py run.py` 验证语法
- 不要删除或绕过权限护栏；不要动 .env 与用户数据目录 data/
"""


def _make_program_evolution_tools(session_id: str, message_id: int, emit,
                                   side_effects: dict[str, int] | None = None) -> list:
    """程序级自进化：把自我修改需求交给 CLI agent 执行（附项目简报与安全规则）；重启工具使改动生效。"""

    async def self_evolve(goal: str, agent: str = "codex") -> str:
        """程序级自我进化：把进化目标交给指定的 CLI agent 修改调度员自己的项目代码。

        Args:
            goal: 要实现的进化目标，一句话到一段话，如"给任务队列加并发上限参数"。
            agent: 执行修改的 CLI agent，默认 codex，可选 codex / codebuddy / opcnode。
        """
        if agent not in ("codex", "codebuddy", "opcnode"):
            return f"不支持的 agent：{agent}（可选 codex / codebuddy / opcnode）"
        # 额度预检（quota_guard）：codex 额度耗尽时拒绝委派，给替代 agent
        from . import quota_guard
        verdict = await quota_guard.check_dispatch(agent)
        if not verdict["allowed"]:
            return (f"⛔ 委派被系统拒绝：{verdict['reason']} "
                    f"可改用其他 agent 执行本次进化，并在回执中说明原因。")
        task = (
            f"{SELF_EVOLVE_BRIEF}\n\n## 本次进化目标\n{goal}\n\n"
            "## 完成标准\n"
            "1. 修改完成后必须运行 `.venv/bin/python -m py_compile app/*.py run.py` 验证语法；\n"
            "2. 在输出末尾列出修改的文件与改动要点；\n"
            "3. 不要重启服务（由调度员决定何时重启生效）。"
        )
        sub = await cli_agents.schedule_cli_agent(
            agent, task, session_id, message_id, cwd=str(config.BASE_DIR), emit=emit,
        )
        if side_effects is not None:
            side_effects["dispatched"] = side_effects.get("dispatched", 0) + 1
        return (
            f"已后台提交给 {sub['agent']} 执行程序进化（工作目录=项目根目录）。"
            f"完成后你将收到完成事件，届时向用户汇报改动内容；"
            f"如改动需要重启才能生效，可调用 restart_self。现在先给用户简短回执。"
        )

    async def restart_self() -> str:
        """重启调度员服务（pm2 拉起）使程序级进化改动生效，并自带 10 秒后自检。

        机制：先拉起一个完全脱离本进程组的 detached 检查子进程
        （scripts/restart_check.py，kill 不会波及它），它等 10 秒后探测服务
        （pm2 status==online + HTTP GET /）：
        - 成功 → 经既有出站通道回复用户「重启成功 + 耗时」，并清零重试计数；
        - 失败 → 自动 pm2 restart 重试，最多 3 次，用尽后推送失败通知。
        状态文件 data/restart_state.json；检查日志 logs/restart_check.log。
        """
        import os
        import subprocess
        import sys
        import time
        pid = os.getpid()
        checker = config.BASE_DIR / "scripts" / "restart_check.py"
        log_path = config.BASE_DIR / "logs" / "restart_check.log"
        log_path.parent.mkdir(parents=True, exist_ok=True)
        with open(log_path, "a", encoding="utf-8") as logf:
            subprocess.Popen(
                [sys.executable, str(checker),
                 "--session", session_id,
                 "--start-epoch", str(time.time()),
                 "--delay", "10", "--attempts", "3"],
                cwd=str(config.BASE_DIR), start_new_session=True,
                stdin=subprocess.DEVNULL, stdout=logf, stderr=logf)
        # 延迟 kill 自身进程；托管方 pm2（restart_delay=2000）负责拉起
        subprocess.Popen(["/bin/bash", "-c", f"sleep 2; kill {pid} 2>/dev/null"],
                         start_new_session=True)
        return ("已安排重启（约 2 秒后），pm2 会自动拉起。"
                "10 秒后自检：成功将自动回复用户重启耗时；失败自动重试，最多 3 次。"
                "自检状态见 data/restart_state.json / logs/restart_check.log。")

    self_evolve.__name__ = "self_evolve"
    restart_self.__name__ = "restart_self"
    return [self_evolve, restart_self]


def _build_dispatcher_self_skill() -> "Skill":
    """调度员自身程序信息的 skill：架构、事件流、工具清单、配置——可查询、可自我认知。"""
    md = f"""---
name: dispatcher-self
description: 调度员自身的程序信息：架构、事件流、工具清单、配置与文件位置。需要"自我认知"时查询。
---

# 调度员自我描述

- 身份：Agent-Hub 事件驱动调度员，每次输入事件新建一个 AgentScope Agent 实例；
  跨轮对话记忆由程序维护（最近约 {config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES} 条
  自动作为消息历史带入上下文，每轮结束后写回）。
- 事件类型：user_message（用户消息，经任务队列）、task_completed（CLI 完成钩子）、email（预留）、system。
- 判断是否回复用户：需要 → 输出文本；仅在你自己判断无告知价值时 → 以 [静默] 开头（程序层不做过滤）。
- 当前工具清单：run_codex / run_codebuddy / run_opcnode（后台提交式派发；\
  opcnode = OpenCode，经 ACP 协议接入）、
  read_chat_history、read_task_logs、read_agent_profiles、
  attach_file（本机文件挂到本次回复→全渠道：web 下载链接 / 钉钉微信随回复发文件）、
  send_file（本机文件→用户钉钉直发，不挂回复）、
  list_workspaces、find_workspace、upsert_workspace、touch_workspace（工作区台账），
  read_memory、write_memory、
  read_agents_md、write_agents_md、write_skill、self_evolve（委派 CLI agent 修改本项目代码）、
  restart_self（重启使程序改动生效）、
  schedule_create / schedule_list / schedule_update / schedule_delete / \
  schedule_run_now / schedule_logs（定时任务：cron 或固定间隔触发 command/agent 两类，\
  详见 scheduled-tasks skill）。
- 自进化三级通道：①write_agents_md 改 AGENTS.md（默认注入的核心记忆，即时生效）；
  ②write_skill 写自定义 skill（目录 {config.CUSTOM_SKILLS_DIR}，即时加载）；
  ③程序级：self_evolve(goal, agent) 委派 CLI agent 修改项目代码（自动附项目简报与安全规则，
  完成后走完成钩子汇报）→ restart_self 重启使改动生效。
- CLI session 管理：同一件事多轮调整自动复用 CLI session（agent_sessions 表，DB 内）；
  显式命名 key 用 dispatch 工具的 session_key 参数或任务文本 [session_key:名字]；
  过期策略：last_used_at 超 {config.CLI_SESSION_REUSE_DAYS} 天（0=永不过期）或显式 closed 不复用。
- 关键文件：任务/消息/执行记录 SQLite = {config.DB_PATH}；长期记忆 = {config.MEMORY_PATH}；
  核心记忆 = {config.AGENTS_MD_PATH}；CLI 工作区 = {config.WORKSPACE_DIR}；
  agent 摸底报告 = data/agent_profiles.md。
- 摸底间隔：{config.AGENT_PROFILE_SURVEY_HOURS} 小时；CLI 超时：{config.CLI_TIMEOUT_SECONDS}s；
  任务 worker：{config.TASK_WORKERS} 个；失败重试：至多 {config.TASK_MAX_ATTEMPTS} 次。
- 调度 LLM：provider={config.LLM_PROVIDER} model={config.LLM_MODEL or "（未配置）"}；
  图片多模态输入：CHAT_VISION_ENABLED={config.CHAT_VISION_ENABLED}（单条最多 {config.CHAT_VISION_MAX_IMAGES} 张，
  单图上限 {config.CHAT_VISION_MAX_IMAGE_MB:g}MB，不支持时自动降级纯文本附路径重试）。
"""
    return Skill(name="dispatcher-self",
                 description="调度员自身的程序信息：架构、事件流、工具清单、配置与文件位置。",
                 dir=str(config.DATA_DIR), markdown=md, updated_at=time.time())


def ensure_memory_file() -> None:
    """兼容别名：确保全部核心文件就绪（memory.md / AGENTS.md / 自定义 skill 目录）。"""
    ensure_core_files()


def _make_memory_tools() -> list:
    async def read_memory() -> str:
        """读取长期记忆文件 memory.md 的全部内容。"""
        ensure_memory_file()
        return config.MEMORY_PATH.read_text(encoding="utf-8")

    async def write_memory(content: str) -> str:
        """整体覆写长期记忆文件 memory.md（传入完整的新内容，而非增量）。"""
        ensure_memory_file()
        config.MEMORY_PATH.write_text(content, encoding="utf-8")
        return f"记忆已保存（{len(content)} 字符）"

    read_memory.__name__ = "read_memory"
    write_memory.__name__ = "write_memory"
    return [read_memory, write_memory]


def _make_workspace_tools() -> list:
    async def list_workspaces() -> str:
        """列出工作区的名称、路径、用途、常用 agent、最近任务和更新时间。"""
        return json.dumps(workspaces.list_workspaces(), ensure_ascii=False)

    async def upsert_workspace(name: str, path: str, summary: str = "", agents: str = "", last_task: str = "") -> str:
        """创建或更新工作区；path 必须为绝对路径，可选空字段保留原值。"""
        try:
            return json.dumps(workspaces.upsert_workspace(name, path, summary, agents, last_task), ensure_ascii=False)
        except ValueError as exc:
            return f"工作区更新失败：{exc}"

    async def touch_workspace(name: str, last_task: str, summary: str = "") -> str:
        """任务结束后更新指定工作区的最近任务；summary 非空时同步更新用途。"""
        try:
            return json.dumps(workspaces.touch_workspace(name, last_task, summary), ensure_ascii=False)
        except ValueError as exc:
            return f"工作区更新失败：{exc}"

    async def find_workspace(query: str) -> str:
        """按关键词模糊搜索工作区名称、路径或用途。"""
        return json.dumps(workspaces.find_workspace(query), ensure_ascii=False)

    return [list_workspaces, upsert_workspace, touch_workspace, find_workspace]


def _make_chat_history_tool(session_id: str):
    async def read_chat_history(limit: int = 10, keyword: str = "") -> str:
        """读取本会话最近的聊天记录（按时间升序返回）。当前任务可能依赖此前对话时调用。

        Args:
            limit: 读取最近多少条，默认 10，最大 50。
            keyword: 可选关键词，只返回内容包含该关键词的消息（先过滤再取 limit）。
        """
        limit = max(1, min(int(limit), 50))
        rows = db.get_recent_messages(session_id, limit * 6 if keyword else limit)
        if keyword:
            rows = [m for m in rows if keyword.lower() in m["content"].lower()][-limit:]
        if not rows:
            return "（没有匹配的聊天记录）"
        lines = []
        for m in rows:
            who = "用户" if m["role"] == "user" else "调度助手"
            # 所有渠道共享同一会话，历史里必须标出来源渠道，调度员才能区分
            ch = (m.get("channel") or "").strip() or "unknown"
            lines.append(f"[{m['created_at']} | 渠道:{ch}] {who}: {m['content'][:500]}")
        return (f"最近 {len(rows)} 条聊天记录（所有渠道共享，旧→新）：\n"
                + "\n".join(lines))

    read_chat_history.__name__ = "read_chat_history"
    return read_chat_history


def _recent_history_section(session_id: str,
                            exclude_message_id: int | None = None) -> str:
    """回退路径：从 SQLite messages 表取最近 N 条对话拼为系统提示文本段落。

    默认路径已改为 AgentScope 原生跨轮记忆（dispatcher_memory，见
    HISTORY_AUTO_CONTEXT_*）；仅当 HISTORY_AUTO_CONTEXT_ENABLED 关闭或记忆
    构建失败时才走到这里。messages 表只存最终文本（用户消息、调度员回复、
    agent_hook 压缩汇报），思考过程与工具调用记录在 agent_runs 表，天然不会被注入。
    exclude_message_id：当前这条触发消息自身的 id（已落库），排除避免重复注入。
    失败只记日志返回空串，绝不阻塞事件流。
    """
    if not config.HISTORY_INJECTION_ENABLED:
        return ""
    try:
        limit = int(config.HISTORY_INJECTION_MAX_MESSAGES)
    except (TypeError, ValueError):
        limit = 30
    if limit <= 0:
        return ""
    try:
        rows = db.get_recent_messages(session_id, limit + 1)
    except sqlite3.Error as exc:
        print(f"[orchestrator] 聊天记录注入读取失败（忽略）: "
              f"{type(exc).__name__}: {exc}", flush=True)
        return ""
    rows = [r for r in rows
            if r.get("role") in ("user", "assistant")
            and (exclude_message_id is None or r["id"] != exclude_message_id)]
    rows = rows[-limit:]
    if not rows:
        return ""
    lines = []
    for m in rows:
        who = "用户" if m["role"] == "user" else "调度助手"
        # 所有渠道共享同一会话，注入的历史也带渠道标识，调度员才能区分来源
        ch = (m.get("channel") or "").strip() or "unknown"
        content = " ".join((m.get("content") or "").split())
        if len(content) > 500:
            content = content[:500] + "…"
        lines.append(f"[{m['created_at']} | {ch}] {who}: {content}")
    return ("## 最近聊天记录（程序自动注入，所有渠道共享，旧→新；"
            "供理解上下文用，不必复述）\n" + "\n".join(lines))


# chat-history skill：告诉调度员何时、如何使用 read_chat_history 工具补查聊天记录
CHAT_HISTORY_SKILL_MD = """---
name: chat-history
description: 最近对话已随跨轮记忆自动带入上下文；本 skill 指引何时用 read_chat_history 做关键词补查或超范围检索。
---

# 何时还需要 read_chat_history

最近约 30 条对话**已作为消息历史自动带入**你的上下文（含渠道与时间前缀），通常无需调用本工具。仍需调用的场景：

- 要找的内容不在记忆范围里（更早的对话）
- 需要按关键词精确定位（如"上次那个工时脚本"）
- 记忆条目被截断（结尾有 …），需要看某条完整内容

# 如何读取

- 按关键词：`read_chat_history(limit=20, keyword="工时")`（先过滤再取 limit）。
- 读更早记录：`read_chat_history(limit=50)`（旧→新，最大 50）。
- 派发给 CLI 的任务说明里只用**消化后的结论**，不要粘贴聊天原文。
"""

# task-logs skill：任务完成钩子事件的处理指引
TASK_LOGS_SKILL_MD = """---
name: task-logs
description: 处理任务完成钩子事件时，用 read_task_logs 核实执行情况再汇报。
---

# 任务完成事件处理流程

收到"任务完成钩子"事件后：

1. 调用 `read_task_logs(limit=5)` 查看最近任务与执行记录（或用 task_id 精确查询）。
2. 核实：哪个 agent 执行的、状态/退出码、产出文件、输出里有没有【需要用户澄清】。
3. 向用户做完整汇报：结果、文件路径、跟进建议；失败如实说明原因与已重试次数。
4. 所有任务完成事件都要汇报，程序层不做过滤，是否使用 [静默] 仅由你自己判断。
"""

# agent-capabilities skill：查询 agent 能力/额度时的指引
AGENT_CAPABILITIES_SKILL_MD = """---
name: agent-capabilities
description: 用户询问某个 CLI agent 的能力、MCP、Skills、Session、额度时，用 read_agent_profiles 查摸底报告。
---

# 查询 agent 能力

- 用户问"codex 能做什么 / 有哪些 MCP / 额度怎么样 / 登录状态"等问题时，
  调用 `read_agent_profiles` 读取最新摸底报告，基于报告回答。
- 报告按定时任务（默认每天）更新，可能与实时略有出入，回答时注明采集时间。
- 报告没有的信息（如精确额度余额）如实说明"需到官方控制台查看"，不要编造。
"""


def _build_skills() -> list["Skill"]:
    mds = [
        ("chat-history", "最近对话已随跨轮记忆自动带入上下文；需要关键词补查或超出记忆范围时用 read_chat_history。",
         CHAT_HISTORY_SKILL_MD),
        ("task-logs", "处理任务完成钩子事件时，用 read_task_logs 核实执行情况再汇报。",
         TASK_LOGS_SKILL_MD),
        ("agent-capabilities", "用户询问某个 CLI agent 的能力、MCP、Skills、Session、额度时，用 read_agent_profiles 查摸底报告。",
         AGENT_CAPABILITIES_SKILL_MD),
    ]
    skills = [
        Skill(name=n, description=d, dir=str(config.DATA_DIR), markdown=md, updated_at=time.time())
        for n, d, md in mds
    ]
    skills.append(_build_dispatcher_self_skill())
    # 调度员自建 skill：data/skills/*.md（write_skill 写入）与 data/skills/<name>/SKILL.md
    # （目录式，含多文件资料），每次事件处理动态加载
    if config.CUSTOM_SKILLS_DIR.exists():
        for f in sorted(list(config.CUSTOM_SKILLS_DIR.glob("*.md"))
                        + list(config.CUSTOM_SKILLS_DIR.glob("*/SKILL.md"))):
            try:
                md = f.read_text(encoding="utf-8")
                desc = md.split("description:")[-1].splitlines()[0].strip() or f.stem
                name = f.parent.name if f.name == "SKILL.md" else f.stem
                skills.append(Skill(name=name, description=desc[:120],
                                    dir=str(f.parent), markdown=md,
                                    updated_at=f.stat().st_mtime))
            except Exception:  # noqa: BLE001
                continue
    return skills


def _make_agent_profiles_tool():
    async def read_agent_profiles() -> str:
        """读取各 CLI agent 的能力摸底报告（版本/MCP/Skills/Session/额度线索，定时更新）。"""
        from . import agent_profiles
        return agent_profiles.read_profiles()

    read_agent_profiles.__name__ = "read_agent_profiles"
    return read_agent_profiles


_TOOL_DOC = {
    "codex": "后台提交编码任务给本机 Codex CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成、修改、重构与运行验证。",
    "claude": "后台提交编码任务给本机 Claude Code CLI agent 执行（立即返回，完成后由完成事件汇报）。适合多步骤编码任务与全流程实现。",
    "codebuddy": "后台提交编码任务给本机 CodeBuddy CLI agent 执行（立即返回，完成后由完成事件汇报）。适合代码生成与工程任务。",
    "opcnode": "后台提交编码任务给本机 OpenCode agent（经 ACP / Agent Client Protocol 接入）执行（立即返回，完成后由完成事件汇报）。适合代码生成、工程实现与多步骤任务。",
}


def _model_parameters(model_cls):
    """按配置构造采样参数（temperature 等）；未配置或 SDK 不支持时返回 None。"""
    if config.LLM_TEMPERATURE is None:
        return None
    try:
        return model_cls.Parameters(temperature=float(config.LLM_TEMPERATURE))
    except Exception as exc:  # SDK Parameters 字段变动时退回默认参数
        print(f"[orchestrator] temperature 参数构造失败（忽略）：{exc}", flush=True)
        return None


def _mm_log(msg: str) -> None:
    print(f"[multimodal] {msg}", flush=True)


_MIME_ALIASES = {
    "image/jpg": "image/jpeg",
    "image/pjpeg": "image/jpeg",
    "image/x-png": "image/png",
}


def _normalize_image_mime(mime: str) -> str:
    m = (mime or "").split(";")[0].strip().lower()
    return _MIME_ALIASES.get(m, m)


def _sniff_image_mime(head: bytes) -> str:
    """用标准文件头字节嗅探常见图片 MIME（零第三方依赖，兜底微信/钉钉 .bin 无后缀媒体）。"""
    if head.startswith(b"\xff\xd8\xff"):
        return "image/jpeg"
    if head.startswith(b"\x89PNG\r\n\x1a\n"):
        return "image/png"
    if head.startswith((b"GIF87a", b"GIF89a")):
        return "image/gif"
    if len(head) >= 12 and head[:4] == b"RIFF" and head[8:12] == b"WEBP":
        return "image/webp"
    if head.startswith(b"BM"):
        return "image/bmp"
    return ""


def _detect_attachment_image_mime(att) -> str:
    """判断附件是否为图片并返回规范化 image/* MIME；非图片返回空串。

    优先级：att.mime（image/*）→ orig_name / local_path 扩展名推断 →
    application/octet-stream 时嗅探文件头前 16 字节。
    即便本地文件已丢失，只要 mime 或文件名表明是图片仍返回对应 image/*，
    确保后续读取阶段产出 `[图片读取失败: 原因，路径 ...]` 降级占位而非静默丢弃。
    """
    raw_mime = _normalize_image_mime(getattr(att, "mime", "") or "")
    if raw_mime.startswith("image/"):
        return raw_mime
    for name in (getattr(att, "orig_name", "") or "",
                 getattr(att, "local_path", "") or ""):
        guessed = _normalize_image_mime(mimetypes.guess_type(name)[0] or "")
        if guessed.startswith("image/"):
            return guessed
    if raw_mime in ("", "application/octet-stream", "binary/octet-stream"):
        lp = getattr(att, "local_path", "") or ""
        if lp:
            try:
                with open(lp, "rb") as f:
                    return _sniff_image_mime(f.read(16))
            except OSError:
                return ""
    return ""


def _build_image_data_block(att, mime_hint: str) -> tuple[DataBlock | None, str]:
    """按 AgentScope 2.x 官方规范为已落盘图片构造 DataBlock(URLSource("file:///..."))。

    依据 AgentScope 2.0.11 文档《消息与事件》与源码 `agentscope/message/_block.py`、
    `agentscope/formatter/_openai_formatter.py:_format_image_source`：
    - 用户多模态消息应使用 `DataBlock(source=URLSource | Base64Source)`；
    - 本地文件直接传 RFC 3986 `file://` URI（`URLSource(url=p.resolve().as_uri(), media_type=mime)`），
      业务层无需全量读入内存或手拼 base64，由 AgentScope Formatter 在发往底层 API 时按需转换，
      且遇到纯文本模型时 AgentScope `Agent._reply` 可自动将 `URLSource` 降级为保留路径的提示文本。

    此处仅做存在性、大小上限（默认 20MB）与文件头 16 字节可读性/MIME 校验；
    成功返回 `(DataBlock, "")`，失败返回 `(None, "[图片读取失败: 原因，路径 ...]")`，绝不抛异常。
    """
    local_path = getattr(att, "local_path", "") or ""
    if not local_path:
        return None, "[图片读取失败: 附件缺少本地路径，路径 （空）]"
    p = Path(local_path)
    cap_mb = max(0.001, float(config.CHAT_VISION_MAX_IMAGE_MB))
    cap_bytes = int(cap_mb * 1024 * 1024)
    try:
        st = p.stat()
    except OSError as exc:
        reason = f"{type(exc).__name__}: {exc.strerror or exc}"
        _mm_log(f"图片读取失败 path={local_path}: {reason}")
        return None, f"[图片读取失败: {reason}，路径 {local_path}]"
    if not p.is_file():
        _mm_log(f"图片读取失败（非普通文件） path={local_path}")
        return None, f"[图片读取失败: 目标不是普通文件，路径 {local_path}]"
    if st.st_size <= 0:
        _mm_log(f"图片读取失败（空文件） path={local_path}")
        return None, f"[图片读取失败: 文件为空（0 字节），路径 {local_path}]"
    if st.st_size > cap_bytes:
        actual_mb = st.st_size / (1024 * 1024)
        reason = f"文件大小 {actual_mb:.2f}MB 超过单图上限 {cap_mb:g}MB"
        _mm_log(f"图片超过大小上限跳过 path={local_path}: {reason}")
        return None, f"[图片读取失败: {reason}，路径 {local_path}]"
    try:
        with p.open("rb") as f:
            head = f.read(16)
    except OSError as exc:
        reason = f"{type(exc).__name__}: {exc.strerror or exc}"
        _mm_log(f"图片打开校验失败 path={local_path}: {reason}")
        return None, f"[图片读取失败: {reason}，路径 {local_path}]"
    sniffed = _sniff_image_mime(head)
    norm_hint = _normalize_image_mime(mime_hint)
    mime = sniffed or (norm_hint if norm_hint.startswith("image/") else "image/png")
    file_uri = p.resolve().as_uri()
    block = DataBlock(
        source=URLSource(url=file_uri, media_type=mime),
        name=getattr(att, "orig_name", None) or p.name,
    )
    return block, ""


@dataclass
class MultimodalPrepared:
    """主对话多模态输入构造结果（AgentScope 2.x 原生 UserMsg + DataBlock(URLSource)）。"""
    text: str
    content: str | list[TextBlock | DataBlock]
    user_msg: Any
    has_images: bool
    image_count: int = 0
    overflow_count: int = 0
    failed_notes: list[str] = field(default_factory=list)
    image_paths: list[str] = field(default_factory=list)


def prepare_multimodal_user_msg(event_text: str,
                                attachments: list | None = None) -> MultimodalPrepared:
    """按 AgentScope 2.x 规范把事件文本与渠道图片合成为同一条 UserMsg([DataBlock..., TextBlock])。

    - 图片源：使用 `DataBlock(source=URLSource(url="file:///...", media_type=mime), name=...)`，
      直接指向已落盘本地文件，不在业务层全量读取或编码 base64；
    - 多图：按原顺序最多取 CHAT_VISION_MAX_IMAGES（默认 4）张放入 UserMsg.content，
      超出部分截断并在文本中注明；
    - 单图读取失败 / 超 20MB：不抛异常，降级为 `[图片读取失败: 原因，路径 ...]` 写入文本；
    - 开关 CHAT_VISION_ENABLED 关闭或无可用图片时，保持纯文本消息不变。
    """
    image_items: list[tuple[Any, str]] = []
    for att in (attachments or []):
        mime = _detect_attachment_image_mime(att)
        if mime:
            image_items.append((att, mime))

    image_paths = [
        getattr(a, "local_path", "") for a, _ in image_items
        if getattr(a, "local_path", "")
    ]
    if not image_items:
        return MultimodalPrepared(
            text=event_text, content=event_text,
            user_msg=UserMsg("user", event_text),
            has_images=False, image_paths=[],
        )

    if not config.CHAT_VISION_ENABLED:
        _mm_log(f"CHAT_VISION_ENABLED=false，跳过多模态图片注入（{len(image_items)} 张仅传本地路径）")
        return MultimodalPrepared(
            text=event_text, content=event_text,
            user_msg=UserMsg("user", event_text),
            has_images=False, image_paths=image_paths,
        )

    cap = max(1, int(config.CHAT_VISION_MAX_IMAGES))
    capped = image_items[:cap]
    overflow = len(image_items) - len(capped)

    sdk_blocks: list[TextBlock | DataBlock] = []
    failed_notes: list[str] = []
    extra_lines: list[str] = []

    for att, mime_hint in capped:
        try:
            block, note = _build_image_data_block(att, mime_hint)
        except Exception as exc:  # noqa: BLE001  任何意外都不允许打断事件处理
            lp = getattr(att, "local_path", "") or "（未知）"
            block, note = None, f"[图片读取失败: {type(exc).__name__}: {exc}，路径 {lp}]"
        if block is not None:
            sdk_blocks.append(block)
        else:
            failed_notes.append(note)
            extra_lines.append(note)

    if overflow > 0:
        extra_lines.append(
            f"[多图截断提示: 本条消息共 {len(image_items)} 张图片，"
            f"按上限仅将前 {cap} 张放入多模态消息，其余 {overflow} 张已截断（本地路径见附件列表）]"
        )

    final_text = (
        (event_text.rstrip() + "\n\n" + "\n".join(extra_lines)).strip()
        if extra_lines else event_text
    )

    if sdk_blocks:
        sdk_blocks.append(TextBlock(text=final_text))
        _mm_log(
            f"多模态 UserMsg 已就绪（DataBlock+URLSource）: 成功挂载 "
            f"{len(sdk_blocks) - 1}/{len(image_items)} 张图片"
            + (f"，截断 {overflow} 张" if overflow else "")
            + (f"，读取失败 {len(failed_notes)} 张" if failed_notes else "")
        )
        return MultimodalPrepared(
            text=final_text,
            content=sdk_blocks,
            user_msg=UserMsg("user", sdk_blocks),
            has_images=True,
            image_count=len(sdk_blocks) - 1,
            overflow_count=overflow,
            failed_notes=failed_notes,
            image_paths=image_paths,
        )

    # 全部图片读取失败/超限：无有效 DataBlock，降级为附带失败占位的纯文本继续正常对话
    return MultimodalPrepared(
        text=final_text,
        content=final_text,
        user_msg=UserMsg("user", final_text),
        has_images=False,
        image_count=0,
        overflow_count=overflow,
        failed_notes=failed_notes,
        image_paths=image_paths,
    )


def build_plaintext_fallback_text(text: str, image_paths: list[str],
                                  reason: str = "") -> str:
    """当对话模型/接口不支持多模态时，构造附带图片本地路径的纯文本重试消息。"""
    missing_paths = [p for p in image_paths if p and p not in text]
    parts = [text.rstrip()]
    note = "[多模态降级提示: 当前对话模型不支持多模态图片输入或调用报错"
    if reason:
        note += f"（{reason}）"
    note += "，已自动降级为纯文本消息重试"
    if image_paths:
        note += "；图片已保存在本地路径，如需看图内容可派发支持读图的 CLI agent 直接读取"
    note += "]"
    parts.append(note)
    if missing_paths:
        parts.append("图片本地路径：\n" + "\n".join(f"- {p}" for p in missing_paths))
    return "\n\n".join(p for p in parts if p)


def _is_multimodal_fallback_error(exc: Exception) -> bool:
    """判定多模态调用异常是否应自动降级重试纯文本（排除取消与纯鉴权失败）。"""
    cls_name = type(exc).__name__
    if cls_name == "AuthenticationError":
        return False
    status = getattr(exc, "status_code", None)
    if status == 401:
        return False
    return True


def _sync_model_card(model, *, multimodal: bool) -> Any:
    """对齐 AgentScope 2.x 官方服务层（`agentscope/app/_service/_model.py:78-82`）：
    优先按内置 ModelCard 同步 `context_size` 与 `formatter.input_types`。

    - 命中内置 ModelCard 时：如 `deepseek-flash` 自动开启 `image/jpeg, image/png, image/gif, image/webp`；
      如已知纯文本模型 `deepseek-chat` / `deepseek-reasoner` / `qwen-plus` 则保持 `['text/plain', ...]`，
      交由 AgentScope `Agent._reply` 原生把 `DataBlock(URLSource("file:///..."))` 零报错转为保留路径的提示文本。
    - 未命中内置 ModelCard（如第三方兼容网关或新模型名）且处于 `multimodal=True` 时：
      确保 `formatter.input_types` 放行 `image/*`（修复 `DeepSeekChatFormatter` 默认仅 `text/plain` 的限制），
      若远端实际不支持再由 `run_event_dispatcher` 运行时捕获并回退纯文本重试一次。
    """
    matched_card = False
    try:
        for card in type(model).list_models():
            if card.name == model.model:
                model.context_size = card.context_size
                model.formatter.input_types = list(card.input_types)
                matched_card = True
                break
    except Exception:  # noqa: BLE001
        matched_card = False

    if multimodal and not matched_card:
        cur_types = list(getattr(model.formatter, "input_types", ["text/plain"]))
        if not any(t.startswith("image/") for t in cur_types):
            cur_types.append("image/*")
            model.formatter.input_types = cur_types
    return model


def _build_model(multimodal: bool = False):
    provider = config.LLM_PROVIDER.lower()
    client_kwargs = (
        {"timeout": float(config.CHAT_VISION_TIMEOUT_SECONDS)}
        if multimodal and config.CHAT_VISION_TIMEOUT_SECONDS > 0
        else None
    )
    # 多模态调用若遇到网关 500/超时，快速失败以便及时触发纯文本降级，避免多次长退避阻塞事件流
    extra_model_kwargs: dict[str, Any] = {}
    if client_kwargs is not None:
        extra_model_kwargs["client_kwargs"] = client_kwargs
    if multimodal:
        extra_model_kwargs["max_retries"] = 1

    if provider == "deepseek":
        model = DeepSeekChatModel(
            credential=DeepSeekCredential(api_key=config.LLM_API_KEY),
            model=config.LLM_MODEL,
            parameters=_model_parameters(DeepSeekChatModel),
            **extra_model_kwargs,
        )
        return _sync_model_card(model, multimodal=multimodal)
    if provider == "dashscope":
        model = DashScopeChatModel(
            credential=DashScopeCredential(api_key=config.LLM_API_KEY),
            model=config.LLM_MODEL,
            parameters=_model_parameters(DashScopeChatModel),
            **extra_model_kwargs,
        )
        return _sync_model_card(model, multimodal=multimodal)
    # openai_compatible：DeepSeek 官方 / 火山方舟 / 本地 vLLM 等一切兼容端点
    base_url = config.LLM_BASE_URL or None
    model = OpenAIChatModel(
        credential=OpenAICredential(api_key=config.LLM_API_KEY, base_url=base_url),
        model=config.LLM_MODEL,
        parameters=_model_parameters(OpenAIChatModel),
        **extra_model_kwargs,
    )
    return _sync_model_card(model, multimodal=multimodal)


def _invoke_build_model(multimodal: bool = False):
    """兼容单测把 _build_model 替换为无参 stub 的场景。"""
    try:
        return _build_model(multimodal=multimodal)
    except TypeError:
        return _build_model()


def _make_dispatch_tool(agent_name: str, session_id: str, message_id: int, emit,
                        task_id: str | None = None,
                        side_effects: dict[str, int] | None = None):
    async def dispatch(task: str, session_key: str = "",
                       session_policy: str = "queue") -> str:
        """由 FunctionTool 注册，docstring 用 _TOOL_DOC 覆盖。"""
        # 熔断/退避/停止期间拒绝派发（目标 A/C）：不给调度 LLM 自动改派的机会，
        # 明确指示它如实向用户汇报，而不是换个 agent 继续轮转
        from . import cli_breaker
        blocked = cli_breaker.blocked_reason(task_id)
        if blocked:
            return (f"⛔ 派发被系统拒绝：{blocked}。"
                    f"请立即停止尝试改派任何 agent 执行此任务，"
                    f"如实告知用户：已熔断（CLI 层启动失败），请用户检查环境后"
                    f"再发新任务；不要无人值守地重试。")
        # 额度预检（quota_guard）：codex 7 天窗口耗尽/接近耗尽 → 拒绝派发并给替代 agent
        from . import quota_guard
        verdict = await quota_guard.check_dispatch(agent_name)
        if not verdict["allowed"]:
            return (f"⛔ 派发被系统拒绝：{verdict['reason']} "
                    f"不要反复重试派给同一 agent，也不要无人值守地轮转其他 agent。")
        match = re.search(r"(?m)^\s*工作目录[：:]\s*([^\r\n]+)", task)
        if match:
            declared = match.group(1).strip().strip("`'\"")
            if Path(declared).is_absolute():
                task = f"工作区确认：{declared}\n" + task
        sub = await cli_agents.schedule_cli_agent(
            agent_name, task, session_id, message_id, emit=emit,
            task_id=task_id, session_key=(session_key or "").strip() or None,
            session_policy=(session_policy or "queue").strip().lower(),
        )
        if side_effects is not None:
            side_effects["dispatched"] = side_effects.get("dispatched", 0) + 1
        return (
            f"已后台提交给 {sub['agent']}（提交即返回，CLI 正在后台执行，"
            f"完成后系统会以任务完成事件通知你汇报）。现在请给用户简短回执，不要编造执行结果。"
        )

    dispatch.__doc__ = _TOOL_DOC[agent_name] + (
        "同一件事的多轮调整会自动复用同一 CLI session 延续上下文；"
        "需要强制归到同一会话时传 session_key（相同 key 必复用同一 session）。"
        "\n\nArgs:\n"
        "    task: 自包含的任务说明（背景、目标、验收标准、项目路径）。\n"
        "    session_key: 可选。显式指定复用会话的命名 key，同一件事的追加调整传相同值。\n"
        "    session_policy: 可选，默认 \"queue\"。同一 session 正在执行时排队串行；"
        "传 \"restart\" 表示用户要变更/重做该 session 正在做的事——停止旧执行后重新提交本任务。"
    )
    # 关键：把该 agent 现有的命名会话 key 原样列进工具说明，防止调度 LLM 对同一件事
    # 即兴起一个新名字（quota-usage-tracking vs quota-usage）导致复用落空。
    try:
        existing = db.list_active_named_sessions(agent_name)
    except Exception:  # noqa: BLE001
        existing = []
    if existing:
        lines = "\n".join(
            f"    - {r['session_key'].split('|', 2)[-1]}（主题片段: {r['topic'][:40]}…，"
            f"最近使用 {r['last_used_at']}）"
            for r in existing
        )
        dispatch.__doc__ += (
            "\n\n该 agent 当前已有的命名会话（同一件事的追加/调整任务，session_key"
            " 必须从下面原样选一个，不要新造名字；确实是全新事情才另起新 key）：\n"
            + lines
        )
    dispatch.__name__ = f"run_{'claude_code' if agent_name == 'claude' else agent_name}"
    return dispatch


def _make_task_logs_tool(session_id: str):
    async def read_task_logs(limit: int = 5, task_id: str = "") -> str:
        """读取任务台账与 CLI 执行记录（状态/退出码/输出尾部）。任务完成钩子事件处理时用它核实。

        Args:
            limit: 最近多少条任务/执行记录，默认 5，最大 20。
            task_id: 可选，按任务 id 精确查询。
        """
        limit = max(1, min(int(limit), 20))
        if task_id:
            row = db.get_task(task_id)
            if not row:
                return f"（任务 {task_id} 不存在）"
            runs = db.get_runs_for_message(row["message_id"]) if row["message_id"] else []
            lines = [f"任务 {row['id'][:8]} 状态={row['status']} 结果：{(row['result'] or '')[:500]}"]
            for r in runs:
                lines.append(f"  执行#{r['id']} {r['agent_name']} {r['status']} "
                             f"exit={r['exit_code']} 输出尾部：{(r['output'] or '')[-400:]}")
            return "\n".join(lines)
        rows = db.list_tasks(session_id, limit, 0)
        if not rows:
            return "（还没有任务记录）"
        lines = []
        for row in rows:
            lines.append(f"[{row['created_at']}] 任务 {row['id'][:8]} {row['status']} "
                         f"att={row['attempts']}：{row['content'][:120]}")
            lines.append(f"    回执/结果：{(row['result'] or row.get('error') or '（无）')[:300]}")
            for r in (db.get_runs_for_message(row["message_id"]) if row["message_id"] else []):
                lines.append(f"    执行#{r['id']} {r['agent_name']} {r['status']} "
                             f"exit={r['exit_code']} 输出尾部：{(r['output'] or '')[-300:]}")
        return "\n".join(lines)

    read_task_logs.__name__ = "read_task_logs"
    return read_task_logs


def _make_send_file_tool(session_id: str):
    async def send_file(path: str, filename: str = "") -> str:
        """把本机文件作为附件发送到用户的钉钉（走钉钉媒体上传→file 消息）。

        注意：这只往钉钉一个渠道直发，不挂到回复上；若想让文件**随本次回复**
        发到所有渠道（web 显示下载链接、钉钉/微信直接发文件），用 attach_file。
        用户说"发附件/发文件给我"时两个工具都可以，优先 attach_file（全渠道）。
        失败时返回明确原因（未配置钉钉/会话未绑定钉钉/文件不存在/超 20MB），
        请把原因如实转达用户，并附上文件绝对路径作为替代。
        """
        from . import dingtalk
        from pathlib import Path as _P
        p = _P((path or "").strip()).expanduser()
        try:
            result = await dingtalk.send_file_to_session(
                session_id, str(p.resolve()), (filename or "").strip() or None)
            return (f"钉钉已受理文件发送请求：{result['filename']}"
                    f"（{result['size']} 字节），请以客户端实际收到为准。")
        except Exception as exc:  # noqa: BLE001  失败原因如实带回给调度员转达
            return f"文件发送失败：{exc}"

    send_file.__name__ = "send_file"
    return send_file


def _make_attach_file_tool(session_id: str, task_id: str | None,
                           outbound_atts: list):
    """attach_file：把本机文件登记为**本次回复的附件**（全渠道出站）。

    登记行为：
    - 附件行 direction=outbound 落 attachments 表；有 task_id 的按 task_id 挂账，
      回复落库后 pipeline 按 task_id 回填 message_id；无 task_id 的事件（邮件/
      系统/外部事件，事件总线串行）先暂存，回复落库后 pop 回填。
    - 出站效果：web 端该条回复气泡下出现 /files/<token> 下载链接；
      钉钉推送回复时随回复发文件（已有链路）；微信推送回复时经 ilink
      上传 CDN 后发 file/image 消息。
    """
    async def attach_file(path: str, filename: str = "") -> str:
        """把本机文件作为附件挂到本次回复，随回复发到所有渠道。

        适合：任务产出的报告/图片/代码文件要交给用户；用户说"发文件/发附件"
        时也可用它。web 端显示下载链接，钉钉/微信端随回复直接发文件。
        单文件上限 20MB（钉钉媒体上限）。失败返回明确原因，请如实转达用户。
        """
        from pathlib import Path as _P
        try:
            p = io_layers.resolve_outgoing_path(path)
        except (ValueError, OSError) as exc:
            return f"附件挂载失败：{exc}"
        size = p.stat().st_size
        if size <= 0:
            return f"附件挂载失败：文件为空（0 字节）{p}"
        if size > 20 * 1024 * 1024:
            return (f"附件挂载失败：{p.name} 有 {size} 字节，超过单文件上限 20MB"
                    f"（钉钉/微信媒体发送限制）；请在回复里附上路径 {p} 让用户自取")
        try:
            att = io_layers.register_outgoing_file(
                p, channel="", task_id=(task_id or None))
        except Exception as exc:  # noqa: BLE001
            return f"附件挂载失败：{type(exc).__name__}: {exc}"
        outbound_atts.append(att)
        return (f"附件已挂到本次回复：{att.orig_name}（{att.size} 字节，"
                f"web 链接 /files/{att.token}）。"
                f"回复里提一句已附文件即可，各渠道会随回复发出。")

    attach_file.__name__ = "attach_file"
    return attach_file


def _fmt_job_row(row: dict) -> str:
    """scheduled_jobs 行 → 给 LLM 看的单行摘要。"""
    trig = (f"cron {row['cron']}" if row["trigger_type"] == "cron"
            else f"每 {row['interval_seconds']} 秒")
    state = "启用" if row["enabled"] else "禁用"
    payload = (row["payload"] or "").replace("\n", " ")[:80]
    extra = f" session_key={row['session_key']}" if row.get("session_key") else ""
    if row["kind"] == "command":
        extra += f" timeout={row['timeout_seconds']}s"
    return (f"#{row['id']} [{row['kind']}] {row['name']}｜{trig}｜{state}"
            f"｜上次: {row['last_run_at'] or '—'} {row['last_status'] or ''}"
            f"｜下次: {row['next_run_at'] or '—'}{extra}\n    payload: {payload}")


def _make_schedule_tools() -> list:
    """定时任务管理工具（数据在 scheduled_jobs / scheduled_job_runs 表，见 app/scheduler.py）。"""
    from . import scheduler

    async def schedule_create(name: str, kind: str, trigger: str, payload: str,
                              session_key: str = "",
                              timeout_seconds: int = 300) -> str:
        """创建一个定时任务（cron 或固定间隔触发）。

        Args:
            name: 任务名（唯一，中文/英文均可，后续按 id 或名字管理）。
            kind: 任务类型。"command"=直接执行 shell 命令；"agent"=把 payload 作为
                一条用户消息交给调度员（小满）按正常流程判断并派发 CLI agent。
            trigger: 触发规则。cron 写标准 5 段表达式（"分 时 日 月 周"，如
                "0 9 * * 1-5"=工作日 9 点、"*/10 * * * *"=每 10 分钟），可直接传
                或加前缀 "cron:"；固定间隔写 "interval:秒数"（也接受 5m/1h，如
                "interval:300"=每 5 分钟）。最短间隔 10 秒。
            payload: 任务内容。command=要执行的 shell 命令；agent=给调度员的
                prompt（自包含的任务说明，调度员会像收到用户消息一样处理）。
            session_key: 可选，仅 agent 类型：CLI session 复用 key，同一件事的
                周期任务传相同值可延续上下文。
            timeout_seconds: 可选，仅 command 类型：单次执行超时秒数，默认 300。
        """
        try:
            row = scheduler.create_job(name, kind, trigger, payload,
                                       session_key=session_key,
                                       timeout_seconds=timeout_seconds)
        except ValueError as exc:
            return f"创建失败：{exc}"
        return (f"定时任务已创建：#{row['id']} 「{row['name']}」（{row['kind']}，"
                f"下次触发 {row['next_run_at']}）。"
                f"{'注意：调度器按周期自动执行。' if row['enabled'] else ''}")

    async def schedule_list() -> str:
        """列出全部定时任务：id/名称/类型/触发规则/启用状态/上次执行/下次执行。"""
        rows = scheduler.list_jobs()
        if not rows:
            return "（还没有定时任务。用 schedule_create 创建；触发写法见其说明。）"
        return (f"共 {len(rows)} 个定时任务（时区 Asia/Shanghai，"
                f"调度后端 {scheduler.backend_name()}）：\n"
                + "\n".join(_fmt_job_row(r) for r in rows))

    async def schedule_update(id: int, name: str = "", kind: str = "",
                              trigger: str = "", payload: str = "",
                              session_key: str = "", timeout_seconds: int = 0,
                              enabled: bool | None = None) -> str:
        """修改定时任务（只传要改的字段；空值=不改）。改触发规则即时生效。

        Args:
            id: 任务 id（schedule_list 里的 #编号）。
            name: 新任务名（可选）。
            kind: 新类型 command / agent（可选）。
            trigger: 新触发规则，写法同 schedule_create（可选）。
            payload: 新任务内容（可选）。
            session_key: agent 类型的 CLI session 复用 key（可选）。
            timeout_seconds: command 单次执行超时秒数（可选，0=不改）。
            enabled: 启用/禁用。传 true 启用、false 禁用；禁用后到点不触发，
                配置保留，随时可再启用。
        """
        fields: dict = {"name": name, "kind": kind, "trigger": trigger,
                        "payload": payload, "session_key": session_key,
                        "timeout_seconds": timeout_seconds or ""}
        if enabled is not None:
            fields["enabled"] = bool(enabled)
        try:
            row = scheduler.update_job(int(id), **fields)
        except ValueError as exc:
            return f"更新失败：{exc}"
        return (f"已更新定时任务 #{row['id']} 「{row['name']}」"
                f"（{'启用' if row['enabled'] else '禁用'}，"
                f"下次触发 {row['next_run_at'] or '—'}）。")

    async def schedule_delete(id: int) -> str:
        """删除定时任务（连同其执行历史，不可恢复；想暂停用 schedule_update 禁用）。"""
        if not scheduler.delete_job(int(id)):
            return f"删除失败：定时任务 {id} 不存在"
        return f"定时任务 {id} 已删除（含执行历史）。"

    async def schedule_run_now(id: int) -> str:
        """立即手动触发一次定时任务（不影响周期排程；也会记入执行历史）。"""
        result = await scheduler.run_job_once(int(id), manual=True)
        if not result.get("ok"):
            return f"触发失败：{result.get('error')}"
        if result.get("task_id"):
            return (f"已触发（agent 类）：注入调度员事件队列 task_id={result['task_id']}，"
                    f"小满正在按正常流程处理，完成后按任务完成钩子汇报。")
        return (f"已触发（command 类）：status={result['status']} "
                f"exit={result.get('exit_code')} 耗时 {result['duration_ms']}ms"
                + (f"；错误：{result['error']}" if result.get("error") else ""))

    async def schedule_logs(id: int, limit: int = 5) -> str:
        """查看定时任务的执行历史（stdout/stderr/退出码/耗时，新→旧）。

        Args:
            id: 任务 id。
            limit: 最近多少条，默认 5，最大 50。
        """
        rows = scheduler.list_runs(int(id), limit)
        if not rows:
            return f"（定时任务 {id} 还没有执行记录）"
        lines = []
        for r in rows:
            head = (f"[{r['started_at']}] #{r['id']} {r['trigger']} {r['status']}"
                    f" exit={r['exit_code']} {r['duration_ms']}ms")
            if r.get("error"):
                head += f" 错误：{r['error']}"
            body = (r.get("stdout") or "").strip()[-600:]
            lines.append(head + (f"\n    输出：{body}" if body else ""))
        return "\n".join(lines)

    return [schedule_create, schedule_list, schedule_update, schedule_delete,
            schedule_run_now, schedule_logs]


def extract_text(msg) -> str:
    """从 Msg.content 提取纯文本（content 可能是 str 或 block 列表）。"""
    content = getattr(msg, "content", "")
    if isinstance(content, str):
        return content
    parts = []
    for block in content:
        text = getattr(block, "text", None)
        if text:
            parts.append(text)
    return "\n".join(parts)


async def run_event_dispatcher(session_id: str, message_id: int | None,
                               event_text: str, emit,
                               task_id: str | None = None,
                               attachments: list | None = None) -> str:
    """处理一条输入事件：新建调度 agent，返回输出事件文本。

    AGENTS.md 默认注入系统提示（自我进化即时生效）。
    跨轮记忆：最近对话经 AgentScope 原生记忆（app/dispatcher_memory）作为真实
    消息历史随 AgentState.context 自动带进模型输入，事件结束后把本轮 UserMsg
    文本与回复写回持久记忆；关闭 HISTORY_AUTO_CONTEXT_ENABLED 或构建失败时，
    回退为把最近聊天记录以纯文本段落注入系统提示（_recent_history_section）。
    当附带渠道图片（微信/钉钉/网页）且 CHAT_VISION_ENABLED 开启时，按 AgentScope 2.x 官方规范构造
    `UserMsg([DataBlock(URLSource("file:///...")), ..., TextBlock(...)])` 直接交给对话模型；
    已知纯文本模型由 AgentScope `Agent._reply` 原生降级保留 `file://` 路径，未知模型若报 400 等错误则自动降级重试
    一次纯文本（附带本地图片路径）并记录日志，不阻塞事件流。
    """
    ensure_core_files()
    try:
        history_max = int(config.HISTORY_AUTO_CONTEXT_MAX_MESSAGES)
    except (TypeError, ValueError):
        history_max = 30
    sys_prompt = (SYS_PROMPT.replace("{agents_md}", load_agents_md())
                  .replace("{history_max}", str(history_max))
                  + "\n\n" + _system_time_reminder())
    try:
        workspace_section = workspaces.prompt_section()
        if workspace_section:
            sys_prompt += "\n\n" + workspace_section
    except sqlite3.Error as exc:
        print(f"[workspaces] 无法加载台账：{type(exc).__name__}: {exc}", flush=True)
    # 跨轮记忆（AgentScope 原生消息历史）：最近对话自动带进本轮上下文，
    # 事件结束后写回（见 _finish）；失败/关闭时回退旧的系统提示注入路径
    memory_msgs: list = []
    if config.HISTORY_AUTO_CONTEXT_ENABLED:
        try:
            memory_msgs = dispatcher_memory.build_context_messages(
                session_id, exclude_message_id=message_id)
        except Exception as exc:  # noqa: BLE001  记忆失败绝不阻塞事件流
            print(f"[orchestrator] 跨轮记忆构建失败（回退系统提示注入）: "
                  f"{type(exc).__name__}: {exc}", flush=True)
            memory_msgs = []
    if memory_msgs:
        print(f"[orchestrator] 跨轮记忆已带入 {len(memory_msgs)} 条历史消息 "
              f"session={session_id}", flush=True)
    else:
        # 程序注入最近聊天记录（纯文本问答，不含思考/工具调用；详见 _recent_history_section）
        history_section = _recent_history_section(session_id, exclude_message_id=message_id)
        if history_section:
            sys_prompt += "\n\n" + history_section
    side_effects = {"dispatched": 0}
    # 本次事件处理中调度员 attach_file 挂上的出站附件（回复落库后绑定 message_id）
    outbound_atts: list = []

    async def _create_agent(*, multimodal: bool) -> Agent:
        model = _invoke_build_model(multimodal=multimodal)
        toolkit = Toolkit(skills_or_loaders=_build_skills())
        for name in ("codex", "codebuddy", "opcnode"):
            if not config.agent_enabled(name):
                continue
            await toolkit.add_tool(FunctionTool(
                _make_dispatch_tool(name, session_id, message_id, emit,
                                    task_id=task_id, side_effects=side_effects),
                # agentscope 2.x 自定义工具默认 ASK（等人工确认），无人值守的
                # 调度器必须预批准；真正的安全边界在 CLI agent 自身的沙箱里
                permission=PermissionDecision(
                    behavior=PermissionBehavior.ALLOW,
                    message="调度器专用派发工具（后台提交式），已预批准",
                ),
            ))
        for fn in (_make_chat_history_tool(session_id),
                   _make_task_logs_tool(session_id),
                   _make_agent_profiles_tool(),
                   _make_send_file_tool(session_id),
                   _make_attach_file_tool(session_id, task_id, outbound_atts),
                   *_make_memory_tools(),
                   *_make_workspace_tools(),
                   *_make_self_evolution_tools(),
                   *_make_schedule_tools(),
                   *_make_program_evolution_tools(session_id, message_id, emit,
                                                 side_effects=side_effects)):
            await toolkit.add_tool(FunctionTool(
                fn,
                permission=PermissionDecision(
                    behavior=PermissionBehavior.ALLOW,
                    message="只读 DB/报告/自身源码 / 读写核心记忆、skill 与程序补丁（带白名单备份审计），已预批准",
                ),
            ))
        # 跨轮记忆：记忆消息浅拷贝进全新 AgentState.context（旧→新），最近对话
        # 随模型输入自动带上；本轮 ReAct 的思考/工具调用只写进这份拷贝，不污染
        # 持久记忆。每次创建 agent 单独拷贝（多模态降级重试会创建第二个 agent）。
        return Agent(
            name="dispatcher",
            system_prompt=sys_prompt,
            model=model,
            toolkit=toolkit,
            state=AgentState(session_id=session_id, context=list(memory_msgs)),
            context_config=ContextConfig(
                max_image_num=max(1, int(config.CHAT_VISION_MAX_IMAGES)),
            ),
            react_config=ReActConfig(max_iters=8),
        )

    prepared = prepare_multimodal_user_msg(event_text, attachments)

    def _finish(reply_text: str) -> str:
        """统一收口：跨轮记忆写回 + 出站附件转交绑定（回复落库后回填）。"""
        # 把本轮 UserMsg 文本与调度员回复写回持久记忆，下一轮事件自动带上下文
        try:
            dispatcher_memory.record_round(session_id, prepared.text, reply_text)
        except Exception as exc:  # noqa: BLE001  写回失败不影响回复链路
            print(f"[dispatcher_memory] 本轮记忆写回失败（忽略）: "
                  f"{type(exc).__name__}: {exc}", flush=True)
        if outbound_atts and not reply_text.strip().startswith("[静默]"):
            if task_id:
                pass  # 附件行已带 task_id，pipeline 按 task_id 回填，无需暂存
            else:
                io_layers.stage_pending_outbound(session_id, outbound_atts)
            print(f"[orchestrator] 本次回复挂了 {len(outbound_atts)} 个附件: "
                  f"{[a.orig_name for a in outbound_atts]}", flush=True)
        return reply_text

    if not prepared.has_images:
        agent = await _create_agent(multimodal=False)
        reply = await agent.reply(prepared.user_msg)
        return _finish(extract_text(reply))

    agent = await _create_agent(multimodal=True)
    try:
        reply = await agent.reply(prepared.user_msg)
        return _finish(extract_text(reply))
    except asyncio.CancelledError:
        raise
    except Exception as exc:  # noqa: BLE001
        if side_effects["dispatched"] > 0 or not _is_multimodal_fallback_error(exc):
            raise
        reason = f"{type(exc).__name__}: {str(exc)[:240]}"
        _mm_log(
            f"对话模型不支持多模态或调用报错（provider={config.LLM_PROVIDER} "
            f"model={config.LLM_MODEL}），自动降级为纯文本重试一次: {reason}"
        )
        try:
            if emit:
                await emit("multimodal_fallback", {
                    "message_id": message_id,
                    "model": config.LLM_MODEL,
                    "reason": reason,
                })
        except Exception:  # noqa: BLE001
            pass
        fallback_text = build_plaintext_fallback_text(
            prepared.text, prepared.image_paths, reason=reason,
        )
        fallback_agent = await _create_agent(multimodal=False)
        reply = await fallback_agent.reply(UserMsg("user", fallback_text))
        return _finish(extract_text(reply))
