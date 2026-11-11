# -*- coding: utf-8 -*-
"""输入层 / 输出层统一抽象（I/O layers）。

背景：此前没有正式的输入/输出层——Web（POST /api/tasks 纯 JSON）与钉钉
（stream 入站）各自硬编码取纯文本，回复也是纯文本落库、各渠道自行轮询推送，
没有"附件"概念。本模块把两侧统一：

输入层（渠道 → 统一 IncomingMessage）：
    save_upload()      任意渠道的文件字节 → 清洗/校验 → data/uploads/ → Attachment
    IncomingMessage    {session_id, text, attachments, channel, sender}
    统一入口：task_queue.create_task(..., attachment_tokens=[...])
              → pipeline.handle_user_message（自动把附件绝对路径写进任务说明）

输出层（统一 OutgoingReply → 按渠道分发）：
    OutgoingReply      {text, attachments: [Attachment]}
    Web 渠道：/files/{token} 下载路由（token 查库定位，天然防目录穿越）；
              /api/messages 每条消息带 attachments 列表
    钉钉渠道：dingtalk.push_reply 自动附带文件（/media/upload 上传 →
              sampleFile 消息下发；失败优雅降级为纯文本+提示，只记日志）

附件元数据统一存 db.attachments 表（token 唯一），消息经 message_id 关联。
"""
import mimetypes
import re
import uuid
from dataclasses import dataclass, field
from pathlib import Path

from . import config, db

# 文件名中的非法/危险字符（路径分隔符、控制符等）
_UNSAFE_CHARS_RE = re.compile(r"[^\w.\-()\[\] ]+", re.UNICODE)


@dataclass
class Attachment:
    """附件元数据（输入与输出共用）。"""
    token: str
    orig_name: str
    mime: str
    size: int
    local_path: str
    channel: str = ""              # web | dingtalk | api
    direction: str = "inbound"     # inbound | outbound
    message_id: int | None = None

    def to_api(self) -> dict:
        return {
            "token": self.token, "filename": self.orig_name, "mime": self.mime,
            "size": self.size, "url": f"/files/{self.token}",
            "channel": self.channel, "direction": self.direction,
        }


@dataclass
class IncomingMessage:
    """输入层统一消息模型：渠道解析完成后交给 task_queue/pipeline。"""
    session_id: str
    text: str
    channel: str                    # web | dingtalk | email | ...
    sender: str = ""
    attachments: list[Attachment] = field(default_factory=list)

    def attachment_tokens(self) -> list[str]:
        return [a.token for a in self.attachments]


@dataclass
class OutgoingReply:
    """输出层统一回复模型：文本 + 附件列表，由各渠道适配发送。"""
    text: str
    message_id: int | None = None
    attachments: list[Attachment] = field(default_factory=list)


# ---------- 输入侧：附件落盘 ----------

def sanitize_filename(name: str) -> str:
    """清洗文件名：取 basename、去危险字符、防隐藏文件与目录穿越。"""
    name = (name or "").replace("\\", "/").split("/")[-1].strip()
    name = _UNSAFE_CHARS_RE.sub("_", name).lstrip(".")
    return (name or "file")[:120]


def _extension_allowed(filename: str) -> bool:
    allowed = config.UPLOAD_ALLOWED_EXTS
    if not allowed:  # 空集合 = 不限制
        return True
    ext = Path(filename).suffix.lower().lstrip(".")
    return ext in allowed


def save_upload(data: bytes, filename: str, *, channel: str = "web",
                mime: str | None = None, directory: str | Path | None = None) -> Attachment:
    """把上传字节清洗、校验后落盘，登记 attachments 表并返回元数据。

    directory 可指定落盘目录（如渠道收到的图片放 data/media/）；缺省 data/uploads/。
    抛 ValueError：超大小上限 / 类型不在白名单。
    """
    max_bytes = config.MAX_UPLOAD_MB * 1024 * 1024
    if len(data) > max_bytes:
        raise ValueError(f"附件超过大小上限 {config.MAX_UPLOAD_MB}MB")
    safe_name = sanitize_filename(filename)
    if not _extension_allowed(safe_name):
        raise ValueError(f"附件类型不允许：.{Path(safe_name).suffix.lower().lstrip('.')}"
                         f"（白名单：{sorted(config.UPLOAD_ALLOWED_EXTS)}）")
    base = Path(directory) if directory else config.UPLOAD_DIR
    base.mkdir(parents=True, exist_ok=True)
    token = uuid.uuid4().hex
    local_path = base / f"{token}_{safe_name}"
    local_path.write_bytes(data)
    mime = mime or mimetypes.guess_type(safe_name)[0] or "application/octet-stream"
    att_id = db.insert_attachment(
        token=token, orig_name=safe_name, mime=mime, size=len(data),
        local_path=str(local_path), channel=channel, direction="inbound",
    )
    return Attachment(token=token, orig_name=safe_name, mime=mime, size=len(data),
                      local_path=str(local_path), channel=channel, message_id=None)


def attachment_section(attachments: list[Attachment]) -> str:
    """生成写进 CLI 任务说明的附件段落（C 项：绝对路径，CLI 直接读）。"""
    if not attachments:
        return ""
    lines = ["", "附件文件（可直接读取）："]
    for a in attachments:
        lines.append(f"- {a.local_path}（{a.orig_name}，{a.mime}，{a.size} 字节）")
    return "\n".join(lines)


def enrich_task_with_attachments(task: str, attachments: list[Attachment]) -> str:
    if not attachments:
        return task
    return task.rstrip() + "\n\n" + attachment_section(attachments).strip()


# ---------- 输出侧：按渠道取附件 ----------

def attachments_for_message(message_id: int) -> list[Attachment]:
    return [Attachment(**{k: row[k] for k in
                          ("token", "orig_name", "mime", "size", "local_path",
                           "channel", "direction", "message_id")})
            for row in db.attachments_for_message(message_id)]


def get_attachment_by_token(token: str) -> Attachment | None:
    row = db.get_attachment_by_token(token)
    if not row:
        return None
    return Attachment(token=row["token"], orig_name=row["orig_name"],
                      mime=row["mime"], size=row["size"],
                      local_path=row["local_path"], channel=row["channel"],
                      direction=row["direction"], message_id=row["message_id"])


def register_outgoing_file(path: str | Path, *, message_id: int | None = None,
                           channel: str = "web") -> Attachment:
    """把一个本地产出文件登记为出站附件（已在本机的文件，不复制）。

    典型用途：CLI agent 产出的报告/图片等要作为回复附件下发。
    """
    p = Path(path)
    if not p.is_file():
        raise ValueError(f"出站附件不存在：{p}")
    size = p.stat().st_size
    token = uuid.uuid4().hex
    db.insert_attachment(
        token=token, orig_name=sanitize_filename(p.name),
        mime=mimetypes.guess_type(p.name)[0] or "application/octet-stream",
        size=size, local_path=str(p.resolve()), channel=channel, direction="outbound",
        message_id=message_id,
    )
    return get_attachment_by_token(token)
