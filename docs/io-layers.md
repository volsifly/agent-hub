# 输入层 / 输出层勘察与抽象说明（io-layers）

日期：2026-11-10

## 勘察结论（改造前）

改造前**没有**正式的输入/输出层抽象：两条入站硬编码——Web 走 `POST /api/tasks`（纯 JSON 文本）、钉钉走 `dingtalk.ingest_message`（只取纯文本），各自直接调 `task_queue.create_task → pipeline.handle_user_message(content: str)`；出站为 assistant 纯文本落 `messages` 表，Web 由前端轮询 `/api/messages` 拉取、钉钉由 `_outbound_loop` 轮询后按 binding 推 markdown/text。无附件概念、无统一回复模型。

## 改造后的抽象（app/io_layers.py）

- **输入层**：渠道 → `IncomingMessage`（含附件元数据：文件名/mime/大小/本地路径/来源渠道）。附件统一经 `save_upload()` 清洗（防穿越、白名单、大小上限）落 `data/uploads/`，登记 `attachments` 表，经 token 绑定到任务与消息；`enrich_task_with_attachments()` 把"附件文件：<绝对路径>"段落写进 CLI 任务说明。
- **输出层**：`OutgoingReply`（文本 + 附件列表）→ 渠道分发：Web 走 `GET /files/{token}`（token 查库定位，防穿越）；钉钉走 `upload_media(/media/upload)` + `sampleFile` 下发，失败降级为文本附链接。

## 已接入

Web 上传（`POST /api/tasks/upload`）、Web 下载（`/files/{token}`）、消息 API 带 attachments、钉钉入站文件下载（`messageFiles/download`）、钉钉出站文件发送、pipeline 附件→任务说明、task_queue 附件绑定。

## TODO（未接入与原因）

- 调度员/CLI 自动产出出站附件：机制已备（`io_layers.register_outgoing_file`），但尚未在任务完成钩子里自动识别 CLI 产出文件——避免误把中间产物当附件轰炸用户，待约定产出目录（如 `data/outbox/`）后接入。
- 邮件渠道附件：`events.email_source_loop` 未解析附件，因当前邮件源未实际启用。
- 前端 index.html 上传控件：后端 `/api/tasks/upload` 已就绪，UI 改造待做（不影响 curl/API 使用）。
