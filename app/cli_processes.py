"""Linux 下 detached run 的进程身份、启动互斥与退出标记。"""
import fcntl
import json
import os
import signal
import tempfile
import time
from contextlib import contextmanager
from pathlib import Path


BOOT_ID = Path("/proc/sys/kernel/random/boot_id").read_text().strip()
STOP_GRACE = 5.0  # SIGTERM 后等待 CLI 优雅收尾（如 codex thread persistence）的时限


@contextmanager
def file_lock(path: Path):
    path.parent.mkdir(parents=True, exist_ok=True)
    with path.open("a") as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        yield


def artifact(meta_path: Path, kind: str) -> Path:
    return meta_path.with_suffix("").with_suffix(f".{kind}")


def read_json(path: Path) -> dict:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
        return value if isinstance(value, dict) else {}
    except (OSError, ValueError):
        return {}


def write_json(path: Path, value: dict) -> None:
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=f".{path.name}.")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            json.dump(value, handle, ensure_ascii=False)
        os.replace(tmp, path)
    finally:
        Path(tmp).unlink(missing_ok=True)


def process(pid: int | None) -> dict | None:
    if not pid or pid <= 1:
        return None
    try:
        stat = Path(f"/proc/{pid}/stat").read_text()
        fields = stat.rsplit(")", 1)[1].split()
        return {"pid": pid, "state": fields[0], "ppid": int(fields[1]),
                "pgid": int(fields[2]), "sid": int(fields[3]), "start": int(fields[19])}
    except (FileNotFoundError, ProcessLookupError, IndexError, ValueError):
        return None


def alive(info: dict | None) -> bool:
    return bool(info and info["state"] not in ("Z", "X", "x"))


def processes() -> list[dict]:
    return [info for entry in Path("/proc").iterdir()
            if entry.name.isdecimal() and alive(info := process(int(entry.name)))]


def matches_runner(pid: int, meta_path: Path, runner: Path) -> bool:
    try:
        args = Path(f"/proc/{pid}/cmdline").read_bytes().split(b"\0")
        return os.fsencode(runner) in args and os.fsencode(meta_path) in args
    except (FileNotFoundError, ProcessLookupError):
        return False


def session_members(identity: dict) -> list[dict]:
    # 活跃会话 leader 的 PID 若已被复用，该会话不再属于本次运行。
    leader = process(identity["sid"])
    if leader and leader["start"] > identity["start"]:
        return []
    return [p for p in processes() if p["sid"] == identity["sid"]
            and p["pid"] != os.getpid()]


def terminate_groups(members, *, graceful_pid: int | None = None) -> bool:
    """按当前已核验的会话成员发信号，忽略僵尸，等待全部活进程退出。"""
    def send(sig):
        for pgid in sorted({p["pgid"] for p in members()}):
            if pgid == os.getpgrp() or pgid <= 1:
                raise RuntimeError(f"拒绝向非隔离进程组 {pgid} 发信号")
            try:
                os.killpg(pgid, sig)
                print(f"[cli-processes] pgid={pgid} signal={sig.name}", flush=True)
            except ProcessLookupError:
                pass

    if graceful_pid and any(p["pid"] == graceful_pid for p in members()):
        # ACP 适配器先尝试向 opencode 子进程发 session/cancel。
        try:
            os.kill(graceful_pid, signal.SIGTERM)
        except ProcessLookupError:
            pass
        time.sleep(0.2)
    for sig, grace in ((signal.SIGTERM, STOP_GRACE), (signal.SIGKILL, 1.0)):
        send(sig)
        deadline = time.monotonic() + grace
        while members():
            if time.monotonic() >= deadline:
                break
            time.sleep(0.05)
        else:
            return True
    return False
