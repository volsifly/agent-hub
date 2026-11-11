# -*- coding: utf-8 -*-
"""定时摸底各 CLI agent：版本、MCP、Skills、Session、额度线索。

- 只读探测命令 + 短超时，失败可容忍（记录"不可用"而非报错）
- 结果写入 data/agent_profiles.md，调度员通过 read_agent_profiles 工具查阅
- 频率 AGENT_PROFILE_SURVEY_HOURS 控制：默认 24（按天），设 168 即按周
"""
import asyncio
import time
from datetime import datetime
from pathlib import Path

from . import config

_log_prefix = "[agent-profiles]"

# 每个 agent 的只读探测命令（名称, argv）；命令不存在/超时则记为不可用
SURVEY_COMMANDS = {
    "codex": [
        ("版本", ["codex", "--version"]),
        ("MCP 服务", ["codex", "mcp", "list"]),
        ("登录与额度", ["codex", "login", "status"]),
    ],
    "claude": [
        ("版本", ["claude", "--version"]),
        ("MCP 服务", ["claude", "mcp", "list"]),
    ],
    "codebuddy": [
        ("版本", ["codebuddy", "--version"]),
        ("MCP 服务", ["codebuddy", "mcp", "list"]),
    ],
    # opcnode = OpenCode（经 ACP 接入）；models 列表截断由 _run 的 2000 字上限负责
    "opcnode": [
        ("版本", ["opencode", "--version"]),
        ("可用模型", ["opencode", "models"]),
    ],
}

# 会话存储目录（用于估算历史 session 数量）
SESSION_DIRS = {
    "codex": "~/.codex/sessions",
    "claude": "~/.claude/projects",
    "codebuddy": "~/.codebuddy/projects",
    "opcnode": "~/.local/share/opencode/storage/session",
}

SKILLS_DIRS = {
    "claude": "~/.claude/skills",
    "codebuddy": "~/.codebuddy/skills",
    "codex": "~/.codex/skills",
    "opcnode": "~/.config/opencode/skills",
}

PROFILE_FILE = Path(config.DATA_DIR) / "agent_profiles.md"
_survey_task: asyncio.Task | None = None


def _now() -> str:
    return datetime.now().isoformat(timespec="seconds")


async def _run(argv: list[str], timeout: float = 25.0) -> str:
    """跑一条只读探测命令，返回输出；失败/超时返回不可用说明。"""
    try:
        proc = await asyncio.create_subprocess_exec(
            *argv,
            stdout=asyncio.subprocess.PIPE,
            stderr=asyncio.subprocess.STDOUT,
            stdin=asyncio.subprocess.DEVNULL,
        )
        try:
            out, _ = await asyncio.wait_for(proc.communicate(), timeout=timeout)
        except asyncio.TimeoutError:
            proc.kill()
            await proc.wait()
            return "（探测超时）"
        text = out.decode("utf-8", errors="replace").strip()
        return text[:2000] if text else "（无输出）"
    except FileNotFoundError:
        return "（命令不存在）"
    except Exception as exc:  # noqa: BLE001
        return f"（探测失败: {type(exc).__name__}）"


def _dir_summary(path_str: str, max_items: int = 8) -> str:
    """目录概览：条目数量 + 前 max_items 个名字，用作 Skills/Session 摸底。"""
    p = Path(path_str).expanduser()
    if not p.exists():
        return f"（目录不存在: {path_str}）"
    try:
        entries = sorted(x.name for x in p.iterdir())
    except Exception as exc:  # noqa: BLE001
        return f"（读取失败: {type(exc).__name__}）"
    if not entries:
        return "（空）"
    head = "、".join(entries[:max_items])
    more = f" …等共 {len(entries)} 项" if len(entries) > max_items else ""
    return f"共 {len(entries)} 项：{head}{more}"


async def _survey_agent(name: str) -> str:
    lines = [f"## {name}", ""]
    for label, argv in SURVEY_COMMANDS.get(name, []):
        out = await _run(argv)
        lines.append(f"### {label}")
        lines.append(f"```\n{out}\n```")
        lines.append("")
    skills = _dir_summary(SKILLS_DIRS.get(name, "~/.claude/skills"))
    lines.append("### Skills（本机目录）")
    lines.append(skills)
    lines.append("")
    sessions = _dir_summary(SESSION_DIRS.get(name, "~/.claude/projects"))
    lines.append("### Sessions（本机目录概览）")
    lines.append(sessions)
    lines.append("")
    return "\n".join(lines)


async def run_survey() -> str:
    """采集全部 agent 摸底报告，写入 data/agent_profiles.md 并返回内容。"""
    started = time.monotonic()
    sections = []
    for name in SURVEY_COMMANDS:
        if not config.agent_enabled(name):
            continue
        try:
            sections.append(await _survey_agent(name))
        except Exception as exc:  # noqa: BLE001
            sections.append(f"## {name}\n\n（摸底失败: {type(exc).__name__}: {exc}）")
    doc = (
        f"# CLI Agent 摸底报告\n\n"
        f"- 采集时间：{_now()}\n"
        f"- 采集方式：只读命令与目录概览，定额线索以官方控制台为准\n\n"
        + "\n---\n\n".join(sections)
    )
    PROFILE_FILE.parent.mkdir(parents=True, exist_ok=True)
    PROFILE_FILE.write_text(doc, encoding="utf-8")
    print(f"{_log_prefix} 摸底完成，耗时 {time.monotonic() - started:.1f}s → {PROFILE_FILE}",
          flush=True)
    # 摸底后顺带把历史 session 幂等同步进 agent_sessions（失败不影响摸底结果）
    try:
        from . import profile_sessions
        profile_sessions.sync_profile_sessions()
    except Exception as exc:  # noqa: BLE001
        print(f"{_log_prefix} 历史 session 同步失败（忽略）: {exc}", flush=True)
    return doc


async def survey_loop() -> None:
    """后台循环：启动即采集一次，之后按 AGENT_PROFILE_SURVEY_HOURS 间隔执行。"""
    interval_hours = max(0.5, float(config.AGENT_PROFILE_SURVEY_HOURS))
    while True:
        try:
            await run_survey()
        except Exception as exc:  # noqa: BLE001
            print(f"{_log_prefix} 摸底异常（不影响服务）: {exc}", flush=True)
        await asyncio.sleep(interval_hours * 3600)


def start_background_survey() -> asyncio.Task:
    """在事件循环里挂后台摸底任务（lifespan 启动时调用）。"""
    global _survey_task
    if _survey_task is None or _survey_task.done():
        _survey_task = asyncio.create_task(survey_loop(), name="agent-profile-survey")
    return _survey_task


async def stop_background_survey() -> None:
    global _survey_task
    if _survey_task is not None:
        _survey_task.cancel()
        try:
            await _survey_task
        except asyncio.CancelledError:
            pass
        _survey_task = None


def read_profiles() -> str:
    """读取当前摸底报告（供调度员工具调用）。"""
    if PROFILE_FILE.exists():
        return PROFILE_FILE.read_text(encoding="utf-8")
    return "（摸底报告尚未生成，稍后再试；报告按定时任务自动更新）"
