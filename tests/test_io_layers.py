# -*- coding: utf-8 -*-
"""I/O 分层（io_layers）最小自测：临时目录 + 临时 DB，不触碰真实 data/。

运行：.venv/bin/python tests/test_io_layers.py

用例：
1. save_upload 正常落盘 + 登记，token 可反查；
2. 路径穿越文件名被清洗（../../etc/passwd → 安全名）；
3. 超大小上限 / 非白名单扩展名被拒绝；
4. 附件绑定 task → message，enrich_task_with_attachments 输出绝对路径段落；
5. register_outgoing_file + attachments_for_message 回路；
6. dingtalk._extract_files 兼容多种消息形态。
"""
import sys
import tempfile
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent
sys.path.insert(0, str(ROOT))

import app.config as config  # noqa: E402

_TMP = Path(tempfile.mkdtemp(prefix="agent_hub_io_test_"))
config.DB_PATH = _TMP / "test.sqlite3"
config.UPLOAD_DIR = _TMP / "uploads"
config.OUTBOX_DIR = _TMP / "outbox"
config.MAX_UPLOAD_MB = 1
config.UPLOAD_ALLOWED_EXTS = {"txt", "md", "png"}

from app import db, io_layers  # noqa: E402

db.init_db()
fails = []


def check(name, cond, detail=""):
    print(("PASS " if cond else "FAIL ") + name + (f"  {detail}" if detail else ""))
    if not cond:
        fails.append(name)


# 1. 正常上传
att = io_layers.save_upload(b"hello world", "note.txt", channel="web")
check("save_upload 落盘", Path(att.local_path).read_bytes() == b"hello world")
check("token 反查", io_layers.get_attachment_by_token(att.token).orig_name == "note.txt")
check("mime 推断", att.mime == "text/plain", att.mime)

# 2. 路径穿越清洗
evil = io_layers.save_upload(b"x", "../../etc/passwd.txt")
check("目录穿越被清洗", "/" not in evil.orig_name and ".." not in evil.orig_name,
      evil.orig_name)
check("清洗后落 uploads 目录", str(Path(evil.local_path).parent) == str(config.UPLOAD_DIR))

# 3. 拒绝规则
try:
    io_layers.save_upload(b"z" * (2 * 1024 * 1024), "big.txt")
    check("超上限拒绝", False)
except ValueError:
    check("超上限拒绝", True)
try:
    io_layers.save_upload(b"z", "evil.exe")
    check("白名单拒绝", False)
except ValueError as e:
    check("白名单拒绝", "不允许" in str(e))

# 4. 绑定与任务说明
tokens = [att.token, evil.token]
task_id = "t" * 32
db.bind_attachments_to_task(tokens, task_id)
db.bind_attachments_to_message(task_id, 101)
check("按 task 绑定消息", len(db.attachments_for_message(101)) == 2)
enriched = io_layers.enrich_task_with_attachments("处理这个文件", [att])
check("任务说明含绝对路径", str(att.local_path) in enriched and "附件文件" in enriched)

# 5. 出站登记回路
out = io_layers.register_outgoing_file(Path(att.local_path), message_id=202,
                                       channel="dingtalk")
check("出站登记", out.direction == "outbound" and out.message_id == 202)
check("出站查询", any(a.token == out.token for a in io_layers.attachments_for_message(202)))

# 6. dingtalk 附件形态提取（不依赖网络）
from app.dingtalk import DingTalkChannel  # noqa: E402
f1 = DingTalkChannel._extract_files({"content": {"type": "file",
                                                 "downloadCode": "DC1",
                                                 "fileName": "报告.pdf"}})
f2 = DingTalkChannel._extract_files({"content": {"content": [
    {"type": "image", "downloadCode": "DC2", "fileName": "img.png"}]}})
f3 = DingTalkChannel._extract_files({"content": {"text": {"content": "纯文本"}}})
check("file 消息提取", len(f1) == 1 and f1[0]["download_code"] == "DC1")
check("富媒体列表提取", len(f2) == 1 and f2[0]["type"] == "image")
check("纯文本无附件", f3 == [])

print()
print("全部通过" if not fails else f"失败 {len(fails)} 项: {fails}")
sys.exit(1 if fails else 0)
