# -*- coding: utf-8 -*-
"""派发前额度预检（quota guard）：codex 7 天窗口耗尽/接近耗尽时拒绝派发。

背景（2026-11-12 事故）：调度员把任务派给已耗尽 7 天窗口的 codex，CLI 7 秒
exit=1 报 usage limit。此前额度规则只存在于 skill task-dispatch（提示词自觉），
程序层派发链路没有任何强制预检——本模块补上最小防护：

- 预检数据走 app/quota.py 的既有快照（60 秒缓存，避免每次事件都打面板）；
- codex 7 天窗口剩余 < 阈值（默认 5%）→ 拒绝派发，给出原因与可选替代 agent；
- 面板不可达时不阻塞派发，但读本地兜底状态（最近一次 codex usage-limit 失败
  及解析出的恢复时间，见 record_usage_limit_failure）：恢复时间未到 → 拒派；
  两者都拿不到 → 放行并在 reason 如实注明"无法探针"。

隔离原则：预检失败绝不抛错、绝不拖垮派发链路；所有异常吞掉按"放行+说明"处理。
"""
import json
import re
import time
from datetime import datetime
from pathlib import Path

from . import config, quota

# 7 天窗口剩余低于该百分比（%）即拒绝派发 codex；0 = 关闭预检
BLOCK_REMAINING_PCT = float(getattr(config, "CODEX_WEEKLY_BLOCK_REMAINING_PCT", 5.0))
# codex 5 小时窗口占用量低于该值（%）时，GLM 视为有富余，优先推荐改派 opcnode
GLM_OK_USED_PCT = 80.0

_STATE_FILE = "codex_quota_guard.json"

# usage limit 失败特征 + "try again at <美式日期>" 恢复时间（codex CLI 输出实证：
# "You've hit your usage limit ... try again at Nov 13th, 2026 6:04 PM"）
_USAGE_LIMIT_RE = re.compile(r"usage limit", re.IGNORECASE)
_RESET_RE = re.compile(r"try again at\s+(.+?)(?:\.\s|\n|\r|$)", re.IGNORECASE)
_RESET_FORMATS = ("%b %d, %Y %I:%M %p", "%b %d %Y %I:%M %p", "%B %d, %Y %I:%M %p")


def _state_path() -> Path:
    """调用时取路径（而非模块加载时），测试可临时替换 config.DATA_DIR。"""
    return config.DATA_DIR / _STATE_FILE


def _parse_reset_time(text: str) -> str | None:
    """从 "try again at Nov 13th, 2026 6:04 PM" 解析恢复时间，返回本地 ISO 字符串。"""
    m = _RESET_RE.search(text or "")
    if not m:
        return None
    raw = re.sub(r"(\d+)(st|nd|rd|th)", r"\1", m.group(1).strip().rstrip("."))
    for fmt in _RESET_FORMATS:
        try:
            # CLI 输出的是本机时区时间；naive → astimezone() 即本地时区
            return datetime.strptime(raw, fmt).astimezone().isoformat(timespec="seconds")
        except ValueError:
            continue
    return None


def record_usage_limit_failure(agent: str, output: str) -> dict | None:
    """CLI 输出命中 usage limit → 记录失败时间与解析出的恢复时间（本地兜底状态）。

    由完成钩子落账路径（cli_agents.finalize_run_from_event）调用；任何异常由
    调用方兜底，不影响落账主流程。未命中返回 None，不写文件。
    """
    if not _USAGE_LIMIT_RE.search(output or ""):
        return None
    reset_at = _parse_reset_time(output or "")
    state = {
        "agent": agent,
        "failed_at": datetime.now().astimezone().isoformat(timespec="seconds"),
        "reset_at": reset_at,
        "source": "cli-output",
    }
    _state_path().write_text(json.dumps(state, ensure_ascii=False, indent=2),
                             encoding="utf-8")
    print(f"[quota-guard] 记录 usage-limit 失败 agent={agent} reset_at={reset_at}",
          flush=True)
    return state


def _load_local_state() -> dict | None:
    """读本地兜底状态；文件缺失/损坏返回 None。"""
    try:
        data = json.loads(_state_path().read_text(encoding="utf-8"))
        return data if isinstance(data, dict) else None
    except (OSError, ValueError):
        return None


def _alternatives(snapshot: dict | None) -> str:
    """按同一快照挑可选替代 agent：GLM 5h 有富余优先 opcnode，codebuddy 兜底。"""
    glm = (snapshot or {}).get("glm") or {}
    used = glm.get("window_5h_used_pct")
    parts = []
    if used is None:
        parts.append("opcnode（GLM 5h 剩余未知）")
    elif used <= GLM_OK_USED_PCT:
        parts.append(f"opcnode（GLM 5h 剩 {100 - used:g}%）")
    parts.append("codebuddy")
    return "、".join(parts)


def _fmt_reset(reset_at) -> str:
    """面板给出的 epoch 秒 → 本地时间文本；解析失败原样返回。"""
    try:
        return datetime.fromtimestamp(float(reset_at)).astimezone()\
            .isoformat(timespec="seconds")
    except (TypeError, ValueError, OSError, OverflowError):
        return str(reset_at)


async def check_dispatch(agent_name: str) -> dict:
    """派发前预检：返回 {"allowed": bool, "reason": str}。

    reason 在拒绝时给调度员可读的原因与替代 agent；放行时可能带
    "无法探针"等如实说明（空串表示无附加说明）。绝不抛错。
    """
    if agent_name != "codex" or BLOCK_REMAINING_PCT <= 0:
        return {"allowed": True, "reason": ""}
    try:
        snapshot = await quota.get_quota_snapshot()  # 内部 60s 缓存，廉价
    except Exception:  # noqa: BLE001
        snapshot = None
    codex = (snapshot or {}).get("codex") if snapshot else None
    if codex:
        used = codex.get("weekly_used_pct")
        if isinstance(used, (int, float)):
            remaining = 100.0 - float(used)
            if remaining < BLOCK_REMAINING_PCT:
                reset = _fmt_reset(codex.get("weekly_reset_at"))
                degree = "已耗尽" if remaining <= 0 else f"仅剩 {remaining:g}%"
                return {
                    "allowed": False,
                    "reason": (f"codex 7 天窗口{degree}（已用 {used:g}%，"
                               f"恢复时间 {reset}），按额度规则禁止派发给 codex。"
                               f"可选替代：{_alternatives(snapshot)}。"
                               f"请改派替代 agent 并在回执写明「codex 已耗尽，改派 X」；"
                               f"如确需 codex，等恢复时间后再派。"),
                }
            return {"allowed": True,
                    "reason": f"codex 7 天窗口剩余 {remaining:g}%"}
    # 面板无 codex 数据（不可达或解析失败）→ 本地兜底状态
    state = _load_local_state()
    if state and state.get("reset_at"):
        try:
            reset = datetime.fromisoformat(str(state["reset_at"]))
        except ValueError:
            reset = None
        if reset and reset.timestamp() > time.time():
            failed = state.get("failed_at") or "（未知时间）"
            return {
                "allowed": False,
                "reason": (f"面板不可达，无法探针（如实记录）；本地兜底：上次 codex "
                           f"usage-limit 失败（{failed}）解析的恢复时间 "
                           f"{state['reset_at']} 未到，拒绝派发。"
                           f"可选替代：{_alternatives(snapshot)}。"),
            }
    return {"allowed": True,
            "reason": "面板不可达，无法探针（本地无未到期的 usage-limit 记录），"
                      "额度未校验"}
