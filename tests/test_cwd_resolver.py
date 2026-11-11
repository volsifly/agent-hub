# -*- coding: utf-8 -*-
"""resolve_cwd 单测：临时目录验证四层优先级与不可写兜底，不碰真实数据。

运行：AGENT_HUB_DATA_DIR=/tmp/cwd-test .venv/bin/python tests/test_cwd_resolver.py
"""
import os
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app import cli_agents, config  # noqa: E402

tmp = Path(tempfile.mkdtemp(prefix="cwd_resolver_test_"))
projects = tmp / "projects"
ws = tmp / "agent_workspace"
(projects / "agent-hub").mkdir(parents=True)
(ws / "default").mkdir(parents=True)
(ws / "s-123").mkdir(parents=True)
ro = tmp / "ro_session"          # 模拟不可写的会话目录
ro.mkdir()
os.chmod(ro, 0o500)

cli_agents.CWD_WORKSPACE_ROOTS = [projects]  # 白名单根指到临时目录
config.WORKSPACE_DIR = ws

fails = []


def check(name, got, want):
    ok = Path(got).resolve() == Path(want).resolve()
    print(("PASS" if ok else "FAIL"), name, "->", got)
    if not ok:
        fails.append(name)


# ① 显式 override
check("①显式override", cli_agents.resolve_cwd(
    "claude", "随便", "default", explicit=str(projects / "agent-hub")),
    projects / "agent-hub")
# ①显式但不存在 → 降级
check("①override不存在→②关键词", cli_agents.resolve_cwd(
    "claude", "修复 /no/such/dir 里的 agent-hub 问题", "default"),
    projects / "agent-hub")
# ② 任务关键词命中项目根
check("②关键词命中", cli_agents.resolve_cwd(
    "codex", "帮我把 agent-hub 的测试跑一遍", "default"), projects / "agent-hub")
# ③ 无命中 → 会话专属目录
check("③会话目录", cli_agents.resolve_cwd(
    "codebuddy", "整理笔记", "s-123"), ws / "s-123")
check("③默认会话", cli_agents.resolve_cwd(
    "codex", "整理笔记", "default"), ws / "default")
# ④ 会话目录不可写 → agent scratch（chmod 放在 ③ 之后）
os.chmod(ws / "s-123", 0o500)
check("④不可写→scratch", cli_agents.resolve_cwd(
    "claude", "整理笔记", "s-123"), ws / "claude" / "scratch")
os.chmod(ws / "s-123", 0o700)
# 绝不落 /tmp：所有结果都在临时工作区下
for args in [("claude", "x", "default"), ("codex", "agent-hub", "default")]:
    p = cli_agents.resolve_cwd(*args)
    assert str(p).startswith(str(tmp)), f"落到了工作区之外: {p}"

os.chmod(ro, 0o700)
print("\n全部通过" if not fails else f"\n失败: {fails}")
sys.exit(1 if fails else 0)
