"""工作区台账：从记忆导入，并由调度员维护。"""
import hashlib
import json
import re
from pathlib import Path

from . import db


def _clean_name(name: str) -> str:
    return (name or "").strip()


def _path(path: str) -> str:
    text = (path or "").strip()
    if not text or not Path(text).is_absolute():
        raise ValueError("工作区路径必须为绝对路径")
    return str(Path(text))


def parse_memory(text: str) -> list[dict]:
    """解析指定章节，其他记忆不参与导入；不读取或修改路径下的内容。"""
    section = re.search(r"(?m)^##\s+工作区台账\s*$([\s\S]*?)(?=^##\s+|\Z)", text)
    if not section:
        return []
    records = []
    for block in re.split(r"(?m)(?=^###\s+)", section.group(1)):
        header = re.match(r"###\s+(.+?)\s*$", block, re.M)
        if not header:
            continue
        name = re.sub(r"\s*[（(][^（）()]*[）)]\s*$", "", header.group(1)).strip()
        fields = {}
        for key, value in re.findall(r"(?m)^\s*[-*]\s*(路径|主要内容|占用者|常用 agent|最近任务)[：:]\s*(.*?)\s*$", block):
            fields[key] = value.strip().strip('`')
        path = fields.get("路径", "")
        if not name or not path or not Path(path).is_absolute():
            continue
        records.append({"name": name, "path": _path(path),
                        "summary": fields.get("主要内容", ""),
                        "agents": fields.get("占用者", fields.get("常用 agent", "")),
                        "last_task": fields.get("最近任务", "")})
    return records


def sync_from_memory(path: Path) -> int:
    """只对新增或发生变化的原始条目执行 upsert，避免旧记忆覆盖后续台账更新。"""
    try:
        text = Path(path).read_text(encoding="utf-8")
    except FileNotFoundError:
        return 0
    except (OSError, UnicodeError) as exc:
        print(f"[workspaces] 读取记忆台账失败：{type(exc).__name__}: {exc}", flush=True)
        return 0
    records = parse_memory(text)
    changed = 0
    with db._connect() as conn:
        for row in records:
            digest = hashlib.sha256(json.dumps(row, ensure_ascii=False, sort_keys=True).encode()).hexdigest()
            previous = conn.execute("SELECT source_hash FROM workspace_memory_imports WHERE name=?", (row["name"],)).fetchone()
            exists = conn.execute("SELECT 1 FROM workspaces WHERE name=?", (row["name"],)).fetchone()
            if previous and previous[0] == digest and exists:
                continue
            conn.execute("""INSERT INTO workspaces(name,path,summary,agents,last_task,updated_at)
                VALUES(:name,:path,:summary,:agents,:last_task,:updated_at)
                ON CONFLICT(name) DO UPDATE SET path=excluded.path,
                summary=CASE WHEN excluded.summary='' THEN workspaces.summary ELSE excluded.summary END,
                agents=CASE WHEN excluded.agents='' THEN workspaces.agents ELSE excluded.agents END,
                last_task=CASE WHEN excluded.last_task='' THEN workspaces.last_task ELSE excluded.last_task END,
                updated_at=excluded.updated_at""",
                {**row, "updated_at": db._now()})
            conn.execute("INSERT INTO workspace_memory_imports(name,source_hash) VALUES(?,?) ON CONFLICT(name) DO UPDATE SET source_hash=excluded.source_hash", (row["name"], digest))
            changed += 1
    return changed


def list_workspaces() -> list[dict]:
    with db._connect() as conn:
        return [dict(r) for r in conn.execute("SELECT id,name,path,summary,agents,last_task,updated_at FROM workspaces ORDER BY updated_at DESC,id DESC")]


def upsert_workspace(name: str, path: str, summary: str = "", agents: str = "", last_task: str = "") -> dict:
    name = _clean_name(name)
    if not name:
        raise ValueError("工作区名称不能为空")
    path = _path(path)
    with db._connect() as conn:
        conn.execute("""INSERT INTO workspaces(name,path,summary,agents,last_task,updated_at)
            VALUES(?,?,?,?,?,?) ON CONFLICT(name) DO UPDATE SET path=excluded.path,
            summary=CASE WHEN excluded.summary='' THEN workspaces.summary ELSE excluded.summary END,
            agents=CASE WHEN excluded.agents='' THEN workspaces.agents ELSE excluded.agents END,
            last_task=CASE WHEN excluded.last_task='' THEN workspaces.last_task ELSE excluded.last_task END,
            updated_at=excluded.updated_at""", (name, path, summary.strip(), agents.strip(), last_task.strip(), db._now()))
        return dict(conn.execute("SELECT * FROM workspaces WHERE name=?", (name,)).fetchone())


def touch_workspace(name: str, last_task: str, summary: str = "") -> dict:
    name, last_task = _clean_name(name), (last_task or "").strip()
    if not name or not last_task:
        raise ValueError("工作区名称和最近任务不能为空")
    with db._connect() as conn:
        result = conn.execute("UPDATE workspaces SET last_task=?, summary=CASE WHEN ?='' THEN summary ELSE ? END, updated_at=? WHERE name=?", (last_task, summary.strip(), summary.strip(), db._now(), name))
        if result.rowcount == 0:
            raise ValueError(f"工作区不存在：{name}")
        return dict(conn.execute("SELECT * FROM workspaces WHERE name=?", (name,)).fetchone())


def find_workspace(query: str) -> list[dict]:
    query = (query or "").strip()
    if not query:
        return []
    pattern = "%" + query.replace("\\", "\\\\").replace("%", "\\%").replace("_", "\\_") + "%"
    with db._connect() as conn:
        return [dict(r) for r in conn.execute("SELECT id,name,path,summary,agents,last_task,updated_at FROM workspaces WHERE name LIKE ? ESCAPE '\\' OR path LIKE ? ESCAPE '\\' OR summary LIKE ? ESCAPE '\\' ORDER BY updated_at DESC,id DESC", (pattern, pattern, pattern))]


def prompt_section(limit: int = 1500) -> str:
    """按更新时间生成有界清单；不截断路径，超出预算的记录交给工具查询。"""
    rows = list_workspaces()
    if not rows:
        return ""
    header = "## 工作区台账\n派发前按台账选择工作目录；任务结束后调用 touch_workspace 更新。\n"
    lines = []
    for row in rows:
        short = lambda v: " ".join((v or "").split())[:90]
        line = f"{row['name']} | {row['path']} | {short(row['summary'])} | 最近任务: {short(row['last_task'])}"
        if len(header) + sum(len(x) + 1 for x in lines) + len(line) + 1 > limit:
            break
        lines.append(line)
    if len(lines) < len(rows):
        note = "更多工作区请调用 list_workspaces / find_workspace。"
        while lines and len(header) + sum(len(x) + 1 for x in lines) + len(note) > limit:
            lines.pop()
        if len(header) + sum(len(x) + 1 for x in lines) + len(note) <= limit:
            lines.append(note)
    return (header + "\n".join(lines))[:limit]
