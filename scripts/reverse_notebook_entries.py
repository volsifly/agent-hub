#!/usr/bin/env python3
"""一次性存量记事本条目倒序脚本。

功能边界（严格遵守）：
- 处理 data/notebook/ 与 data/notebook/archive/ 下的全部 .md 文件；
- 跳过任何包含 `.sync-conflict-` 的冲突文件；
- 正式执行前将整目录备份到 data/notebook.bak.<YYYYMMDD>（若同名已存在则追加时分秒）；
- 仅对日期条目（以 `## YYYY-MM-DD...` 开头的顶层块）做纯机械倒序（最新在上），
  保留 YAML frontmatter、标题、## 结论 块及其它前导段落位置不变，不改动任何文字内容；
- 不归档、不合并、不删除任何主题文件；
- 写入前校验非空行多重集合 100% 一致，确保零内容丢失、零文字改写。
"""

from __future__ import annotations

import argparse
import datetime
import os
import re
import shutil
import sys
import tempfile
from dataclasses import dataclass
from pathlib import Path

BARE_TS_RE = re.compile(r"^##[ \t]+(\d{4}-\d{2}-\d{2}[ \t]+\d{2}:\d{2})[ \t]*$")
ANY_DATE_H2_RE = re.compile(r"^##[ \t]+(\d{4}-\d{2}-\d{2}(?:[ \t]+\d{2}:\d{2})?)")
FENCE_RE = re.compile(r"^ {0,3}(`{3,}|~{3,})(.*)$")


@dataclass
class Entry:
    index: int
    is_bare: bool
    ts: str
    has_body: bool
    lines: list[str]


def normalize_ts(raw: str) -> str:
    return " ".join(raw.split())


def split_preamble_and_entries(text: str) -> tuple[list[str], list[Entry]]:
    lines = text.replace("\r\n", "\n").replace("\r", "\n").split("\n")
    preamble: list[str] = []
    entries: list[Entry] = []
    fence_char = ""
    fence_len = 0

    for line in lines:
        mf = FENCE_RE.match(line)
        if mf:
            marker, rest = mf.group(1), mf.group(2).strip()
            if fence_len > 0:
                if marker[0] == fence_char and len(marker) >= fence_len and not rest:
                    fence_char = ""
                    fence_len = 0
            else:
                fence_char = marker[0]
                fence_len = len(marker)
            if entries:
                entries[-1].has_body = True
                entries[-1].lines.append(line)
            else:
                preamble.append(line)
            continue

        if fence_len > 0:
            if entries:
                entries[-1].has_body = True
                entries[-1].lines.append(line)
            else:
                preamble.append(line)
            continue

        bm = BARE_TS_RE.match(line)
        if bm:
            entries.append(
                Entry(
                    index=len(entries),
                    is_bare=True,
                    ts=normalize_ts(bm.group(1)),
                    has_body=False,
                    lines=[line],
                )
            )
            continue

        am = ANY_DATE_H2_RE.match(line)
        if am:
            ts = normalize_ts(am.group(1))
            if entries and entries[-1].is_bare:
                cur_ts = entries[-1].ts
                same_day_not_newer = ts[:10] == cur_ts[:10] and (
                    len(ts) == 10 or ts <= cur_ts
                )
                if (not entries[-1].has_body) or same_day_not_newer:
                    entries[-1].has_body = True
                    entries[-1].lines.append(line)
                    continue
            entries.append(
                Entry(
                    index=len(entries),
                    is_bare=False,
                    ts=ts,
                    has_body=False,
                    lines=[line],
                )
            )
            continue

        if entries:
            if line.strip():
                entries[-1].has_body = True
            entries[-1].lines.append(line)
        else:
            preamble.append(line)

    return preamble, entries


def trim_trailing_blank_lines(lines: list[str]) -> list[str]:
    end = len(lines)
    while end > 0 and lines[end - 1].strip() == "":
        end -= 1
    return lines[:end]


def reorder_markdown(text: str) -> tuple[str, bool, int]:
    preamble, entries = split_preamble_and_entries(text)
    if len(entries) < 2:
        return text, False, len(entries)

    # 若时间戳已呈非递增且首条晚于末条，说明该文件已处于倒序状态，直接幂等跳过
    # （避免误重跑时翻转同一分钟内两条记录的相对顺序）
    if (
        all(entries[i].ts >= entries[i + 1].ts for i in range(len(entries) - 1))
        and entries[0].ts > entries[-1].ts
    ):
        return text, False, len(entries)

    reordered = sorted(entries, key=lambda e: (e.ts, e.index), reverse=True)
    if [e.index for e in reordered] == [e.index for e in entries]:
        return text, False, len(entries)

    sections: list[str] = []
    pre_trimmed = trim_trailing_blank_lines(preamble)
    if pre_trimmed:
        sections.append("\n".join(pre_trimmed))
    for entry in reordered:
        ent_trimmed = trim_trailing_blank_lines(entry.lines)
        sections.append("\n".join(ent_trimmed))

    new_text = "\n\n".join(sections) + "\n"

    # 严格内容无损校验：所有非空行必须逐字完全一致（只允许调整条目块顺序）
    orig_non_blank = sorted(
        l for l in text.replace("\r\n", "\n").replace("\r", "\n").split("\n") if l.strip()
    )
    new_non_blank = sorted(l for l in new_text.split("\n") if l.strip())
    if orig_non_blank != new_non_blank:
        raise ValueError("内容一致性校验失败：重排前后非空行不完全一致，已拒绝写入")

    return new_text, True, len(entries)


def make_backup(notebook_dir: Path) -> Path:
    date_tag = datetime.datetime.now().strftime("%Y%m%d")
    candidate = notebook_dir.parent / f"{notebook_dir.name}.bak.{date_tag}"
    if candidate.exists():
        ts_tag = datetime.datetime.now().strftime("%Y%m%d-%H%M%S")
        candidate = notebook_dir.parent / f"{notebook_dir.name}.bak.{ts_tag}"
    shutil.copytree(notebook_dir, candidate, symlinks=True)
    return candidate


def collect_target_files(notebook_dir: Path) -> tuple[list[Path], list[Path]]:
    targets: list[Path] = []
    skipped_conflicts: list[Path] = []
    for sub in (notebook_dir, notebook_dir / "archive"):
        if not sub.is_dir():
            continue
        for entry in sorted(sub.iterdir(), key=lambda p: p.name):
            if not entry.is_file():
                continue
            if ".sync-conflict-" in entry.name:
                skipped_conflicts.append(entry)
                continue
            if entry.suffix == ".md":
                targets.append(entry)
    return targets, skipped_conflicts


def atomic_write_preserve_mtime(path: Path, content: str) -> None:
    st = path.stat()
    fd, tmp_path = tempfile.mkstemp(prefix=".nb-rev-", suffix=".tmp", dir=str(path.parent))
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="\n") as f:
            f.write(content)
        os.chmod(tmp_path, st.st_mode & 0o777)
        os.utime(tmp_path, ns=(st.st_atime_ns, st.st_mtime_ns))
        os.replace(tmp_path, path)
    except Exception:
        if os.path.exists(tmp_path):
            os.unlink(tmp_path)
        raise


def main() -> int:
    parser = argparse.ArgumentParser(description="将记事本存量 md 文件条目纯机械倒序（最新在上）")
    parser.add_argument(
        "--notebook-dir",
        default="data/notebook",
        help="记事本根目录（默认 data/notebook）",
    )
    parser.add_argument(
        "--dry-run",
        action="store_true",
        help="只演练统计与校验，不备份、不改写文件",
    )
    parser.add_argument(
        "--no-backup",
        action="store_true",
        help="跳过目录备份（默认会备份到 data/notebook.bak.<日期>）",
    )
    args = parser.parse_args()

    notebook_dir = Path(args.notebook_dir).resolve()
    if not notebook_dir.is_dir():
        print(f"错误：目录不存在：{notebook_dir}", file=sys.stderr)
        return 1

    targets, skipped_conflicts = collect_target_files(notebook_dir)
    backup_path: Path | None = None
    if not args.dry_run and not args.no_backup:
        backup_path = make_backup(notebook_dir)
        print(f"[backup] 已整目录备份至：{backup_path}")

    scanned = 0
    reordered_count = 0
    unchanged_count = 0
    active_reordered = 0
    archive_reordered = 0

    for path in targets:
        scanned += 1
        orig = path.read_text(encoding="utf-8")
        new_text, changed, _ = reorder_markdown(orig)
        if not changed:
            unchanged_count += 1
            continue
        if not args.dry_run:
            atomic_write_preserve_mtime(path, new_text)
        reordered_count += 1
        if path.parent.name == "archive":
            archive_reordered += 1
        else:
            active_reordered += 1

    mode = "DRY-RUN" if args.dry_run else "EXECUTED"
    print(f"[{mode}] 扫描 md 文件：{scanned} 个（跳过 .sync-conflict-*：{len(skipped_conflicts)} 个）")
    print(
        f"[{mode}] 已倒序重排：{reordered_count} 个（主目录 {active_reordered} 个，归档区 {archive_reordered} 个）；无需改动（0/1 条或已倒序）：{unchanged_count} 个"
    )
    if backup_path is not None:
        print(f"[{mode}] 备份路径：{backup_path}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
