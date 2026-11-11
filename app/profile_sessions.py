# -*- coding: utf-8 -*-
"""摸底历史 session 纳入管理（db59b4c2 补做项）。

扫描各 CLI 的本机既有 session 存储，以 source='profile_scan' 的只读会话清单
同步进 agent_sessions 表：

- claude:    ~/.claude/projects/<编码路径>/<session-uuid>.jsonl
             （优先读 sessions-index.json 的 projectPath/firstPrompt，缺则从
               目录名反解路径、从 jsonl 首条用户消息提取主题）
- codex:     ~/.codex/sessions/<y>/<m>/<d>/rollout-*.jsonl
             （首行 session_meta 含 session_id / cwd；用户消息行提取主题）
- codebuddy: ~/.codebuddy/sessions/<pid>.json（sessionId + cwd）

幂等：按 agent + session_id 唯一去重（session_key = agent|profile|<id>），
重复同步不产生重复行；不覆盖调度自己记录的 session 状态。同步只做登记，
是否复用由派发时 resolve_session 的 profile 匹配步骤决定（resume 失败有
自动降级新建兜底）。
"""
import json
import re
import uuid
from datetime import datetime, timezone
from pathlib import Path

from . import agent_sessions, db

_log_prefix = "[profile-sessions]"

# 单个 CLI 最多登记的历史 session 数（防止全量扫描拖慢启动）
MAX_SESSIONS_PER_AGENT = 200


def _ts(mtime: float) -> str:
    return datetime.fromtimestamp(mtime).isoformat(timespec="seconds")


def _dir_to_project_path(dir_name: str) -> str:
    """Claude Code 项目目录名（-home-volsifly-work-x）反解为路径。"""
    if not dir_name.startswith("-"):
        dir_name = "-" + dir_name
    return dir_name.replace("-", "/")


def _first_user_text(jsonl_path: Path, limit_lines: int = 50) -> str:
    """从会话 jsonl 里提取第一条用户消息文本（尽力而为，失败返回空）。"""
    return _peek_jsonl(jsonl_path, limit_lines)[0]


def _peek_jsonl(jsonl_path: Path, limit_lines: int = 50) -> tuple[str, str]:
    """一次扫描返回 (首条真实用户消息文本, cwd)；跳过系统注入文本。"""
    text_found, cwd = "", ""
    try:
        with jsonl_path.open("r", encoding="utf-8", errors="replace") as f:
            for i, line in enumerate(f):
                if i >= limit_lines and text_found and cwd:
                    break
                line = line.strip()
                if not line:
                    continue
                try:
                    obj = json.loads(line)
                except Exception:  # noqa: BLE001
                    continue
                cwd = cwd or (obj.get("cwd") or "")
                text = ""
                # claude 格式：{"type":"user","message":{"role":"user","content":...}}
                if obj.get("type") == "user" and isinstance(obj.get("message"), dict):
                    content = obj["message"].get("content")
                    if isinstance(content, str):
                        text = content.strip()
                    elif isinstance(content, list):
                        for part in content:
                            if isinstance(part, dict) and part.get("type") == "text":
                                text = (part.get("text") or "").strip()
                                if text:
                                    break
                # codex 格式：{"type":"response_item","payload":{"role":"user",...}}
                payload = obj.get("payload") or {}
                if payload.get("role") == "user":
                    for part in payload.get("content") or []:
                        text = text or (part.get("text") or "").strip()
                # 过滤系统注入（<task>/<环境提示>/# 开头的说明文本），取真实需求
                if text and not text.startswith(("<", "#", "Caveat:", "This session")):
                    text_found = text_found or text[:200]
                if text_found and cwd:
                    break
    except Exception:  # noqa: BLE001
        pass
    return text_found, cwd


def _scan_claude() -> list[dict]:
    root = Path("~/.claude/projects").expanduser()
    if not root.exists():
        return []
    items: list[dict] = []
    for proj_dir in sorted(root.iterdir()):
        if not proj_dir.is_dir():
            continue
        project_path = ""
        # 优先用 sessions-index.json（含权威 projectPath / firstPrompt）
        index = proj_dir / "sessions-index.json"
        indexed: dict[str, dict] = {}
        if index.exists():
            try:
                data = json.loads(index.read_text(encoding="utf-8", errors="replace"))
                for e in data.get("entries") or []:
                    sid = e.get("sessionId")
                    if sid:
                        indexed[sid] = e
                        project_path = project_path or e.get("projectPath") or ""
            except Exception:  # noqa: BLE001
                pass
        if not project_path:
            project_path = _dir_to_project_path(proj_dir.name)
        for f in proj_dir.glob("*.jsonl"):
            sid = f.stem
            try:
                uuid.UUID(sid)
            except ValueError:
                continue  # 非 session 文件（如 memory 之外的杂项）
            entry = indexed.get(sid) or {}
            first_text, jsonl_cwd = _peek_jsonl(f)
            items.append({
                "agent": "claude",
                "cli_session_id": sid,
                # 路径优先级：索引 projectPath > jsonl 内 cwd > 目录名反解（最不可靠）
                "project_path": agent_sessions.normalize_path(
                    entry.get("projectPath") or jsonl_cwd or project_path),
                "topic": agent_sessions.normalize_topic(
                    entry.get("firstPrompt") or first_text),
                "last_used_at": _ts(entry.get("fileMtime") and
                                    int(entry["fileMtime"]) / 1000 or f.stat().st_mtime),
            })
    return items


def _scan_codex() -> list[dict]:
    root = Path("~/.codex/sessions").expanduser()
    if not root.exists():
        return []
    items: list[dict] = []
    for f in sorted(root.rglob("rollout-*.jsonl")):
        try:
            with f.open("r", encoding="utf-8", errors="replace") as fh:
                first = fh.readline().strip()
                obj = json.loads(first) if first else {}
        except Exception:  # noqa: BLE001
            continue
        payload = obj.get("payload") or {}
        sid = payload.get("session_id") or payload.get("id")
        if not sid:
            continue
        items.append({
            "agent": "codex",
            "cli_session_id": str(sid),
            "project_path": agent_sessions.normalize_path(payload.get("cwd") or ""),
            "topic": agent_sessions.normalize_topic(_first_user_text(f)),
            "last_used_at": _ts(f.stat().st_mtime),
        })
    return items


def _scan_codebuddy() -> list[dict]:
    root = Path("~/.codebuddy/sessions").expanduser()
    if not root.exists():
        return []
    items: list[dict] = []
    for f in sorted(root.glob("*.json")):
        try:
            obj = json.loads(f.read_text(encoding="utf-8", errors="replace"))
        except Exception:  # noqa: BLE001
            continue
        sid = obj.get("sessionId")
        if not sid:
            continue
        started = obj.get("startedAt")
        last_used = (_ts(int(started) / 1000) if isinstance(started, (int, float))
                     else _ts(f.stat().st_mtime))
        items.append({
            "agent": "codebuddy",
            "cli_session_id": str(sid),
            "project_path": agent_sessions.normalize_path(obj.get("cwd") or ""),
            "topic": "",
            "last_used_at": last_used,
        })
    return items


def scan_profile_sessions() -> list[dict]:
    """扫描三个 CLI 的本机既有 session，返回登记条目列表。"""
    items: list[dict] = []
    for scan in (_scan_claude, _scan_codex, _scan_codebuddy):
        try:
            items.extend(scan())
        except Exception as exc:  # noqa: BLE001
            print(f"{_log_prefix} 扫描异常（跳过该来源）: {exc}", flush=True)
    # 每 agent 保留最近 N 条
    by_agent: dict[str, list[dict]] = {}
    for it in items:
        by_agent.setdefault(it["agent"], []).append(it)
    result: list[dict] = []
    for agent, lst in by_agent.items():
        lst.sort(key=lambda x: x["last_used_at"], reverse=True)
        result.extend(lst[:MAX_SESSIONS_PER_AGENT])
    return result


def sync_profile_sessions() -> dict:
    """幂等同步进 agent_sessions 表；返回统计。"""
    items = scan_profile_sessions()
    stats = {"scanned": len(items), "inserted": 0, "refreshed": 0, "skipped": 0}
    for it in items:
        try:
            _, action = db.upsert_profile_session(
                agent=it["agent"], cli_session_id=it["cli_session_id"],
                project_path=it["project_path"], topic=it["topic"],
                last_used_at=it["last_used_at"],
                meta_extra={"source_file": "profile_scan"},
            )
            stats[action] += 1
        except Exception as exc:  # noqa: BLE001
            print(f"{_log_prefix} 登记失败（忽略）{it['agent']}/{it['cli_session_id']}: {exc}",
                  flush=True)
    print(f"{_log_prefix} 同步完成 scanned={stats['scanned']} inserted={stats['inserted']} "
          f"refreshed={stats['refreshed']} skipped={stats['skipped']}", flush=True)
    return stats
