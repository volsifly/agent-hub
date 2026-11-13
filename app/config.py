# -*- coding: utf-8 -*-
"""项目配置：加载 .env，定义路径、调度 LLM、CLI agent 命令模板。"""
import json
import os
import sys
from pathlib import Path

from dotenv import load_dotenv

BASE_DIR = Path(__file__).resolve().parent.parent
load_dotenv(BASE_DIR / ".env")

# ---------- 共享会话（小满的设计：所有渠道、所有对话共享同一个上下文） ----------
# 所有入站渠道（web / 钉钉 / 微信 / 事件 / 邮件）都归入这一个 session，
# 不按渠道或用户切分；渠道来源改由 messages.channel 显式标识（见 db.py）。
SHARED_SESSION_ID = "default"


# ---------- 路径 ----------
DATA_DIR = Path(os.getenv("AGENT_HUB_DATA_DIR", BASE_DIR / "data"))
DB_PATH = Path(os.getenv("AGENT_HUB_DB", DATA_DIR / "agent_hub.sqlite3"))
WORKSPACE_DIR = Path(os.getenv("AGENT_HUB_WORKSPACE", BASE_DIR / "agent_workspace"))
MEMORY_PATH = Path(os.getenv("AGENT_HUB_MEMORY", DATA_DIR / "memory.md"))
# AGENTS.md：调度员核心记忆，默认注入系统提示；调度员可自我修改（自进化）
AGENTS_MD_PATH = Path(os.getenv("AGENT_HUB_AGENTS_MD", DATA_DIR / "AGENTS.md"))
# 调度员自建 skill 目录（write_skill 工具写入，每次事件处理时动态加载）
CUSTOM_SKILLS_DIR = Path(os.getenv("AGENT_HUB_CUSTOM_SKILLS", DATA_DIR / "skills"))
# 运行时设置文件（Web 设置页写入）；优先级 settings.json > .env > 代码默认值
SETTINGS_PATH = Path(os.getenv("AGENT_HUB_SETTINGS", DATA_DIR / "settings.json"))

# ---------- 附件 / I/O 分层（io_layers） ----------
# 输入侧上传目录与出站登记共用统一存储；大小上限与扩展名白名单可配置。
UPLOAD_DIR = Path(os.getenv("AGENT_HUB_UPLOAD_DIR", DATA_DIR / "uploads"))
# 渠道收到的图片/媒体落盘目录（钉钉/微信入站下载统一放这里，与上传目录分开便于审计）
MEDIA_DIR = Path(os.getenv("AGENT_HUB_MEDIA_DIR", DATA_DIR / "media"))
OUTBOX_DIR = Path(os.getenv("AGENT_HUB_OUTBOX_DIR", DATA_DIR / "outbox"))
MAX_UPLOAD_MB = float(os.getenv("AGENT_HUB_MAX_UPLOAD_MB", "20"))
# 逗号分隔扩展名白名单；留空 = 不限制。示例："txt,md,pdf,png,jpg,csv,json,py"
_raw_exts = os.getenv("AGENT_HUB_UPLOAD_EXTS", "")
UPLOAD_ALLOWED_EXTS = {e.strip().lower().lstrip(".") for e in _raw_exts.split(",") if e.strip()}

# ---------- 调度 LLM（编排器的大脑，留空则退化为 @前缀直连路由） ----------
# LLM_PROVIDER: openai_compatible（DeepSeek/火山方舟/本地 vLLM 等一切 OpenAI 兼容端点）
#               | deepseek（DeepSeek 官方） | dashscope（阿里百炼）
LLM_PROVIDER = os.getenv("LLM_PROVIDER", "openai_compatible")
LLM_API_KEY = os.getenv("LLM_API_KEY", "")
LLM_BASE_URL = os.getenv("LLM_BASE_URL", "")
LLM_MODEL = os.getenv("LLM_MODEL", "")
# 采样温度；留空（None）表示用模型/服务端默认值
_LLM_TEMP_RAW = os.getenv("LLM_TEMPERATURE", "")
LLM_TEMPERATURE = float(_LLM_TEMP_RAW) if _LLM_TEMP_RAW.strip() else None


def llm_configured() -> bool:
    return bool(LLM_API_KEY and LLM_MODEL)


# ---------- 对话模型直接多模态看图（主链路：AgentScope 2.x DataBlock + URLSource） ----------
# 开启后（默认 true），微信/钉钉/网页入站落盘的图片按 AgentScope 2.x 官方规范构造为
# DataBlock(source=URLSource(url="file:///...", media_type=mime))，与 TextBlock 装入同一条
# UserMsg 交给对话模型（LLM_MODEL）；业务层不再全量读文件转 base64 或手拼裸 dict，底层协议序列化
# 交由 AgentScope 内置 Formatter 处理。内置纯文本模型（由 ModelCard.input_types 判定）自动零报错
# 降级保留 file:// 路径；未知模型若报 400 等错误则自动降级重试一次纯文本，不阻塞事件流。
CHAT_VISION_ENABLED = os.getenv("CHAT_VISION_ENABLED", "true").lower() in {"1", "true", "yes", "on"}
# 单条消息最多附带几张图片进入多模态 content 数组（超出截断并在文本里注明）
CHAT_VISION_MAX_IMAGES = int(os.getenv("CHAT_VISION_MAX_IMAGES", "4"))
# 单张图片大小上限 MB（沿用 20MB；超出或读取失败降级为文本占位 `[图片读取失败: ...]`）
CHAT_VISION_MAX_IMAGE_MB = float(os.getenv(
    "CHAT_VISION_MAX_IMAGE_MB", os.getenv("VISION_MAX_IMAGE_MB", "20")))
# 多模态对话调用超时（秒，沿用 60s）
CHAT_VISION_TIMEOUT_SECONDS = float(os.getenv(
    "CHAT_VISION_TIMEOUT_SECONDS", os.getenv("VISION_TIMEOUT_SECONDS", "60")))


# ---------- 调度员跨轮记忆（AgentScope 原生消息历史，自动带入上下文） ----------
# 每轮事件处理时，把最近 N 条用户/助手对话作为真实消息历史（AgentScope Msg）
# 放进调度员 AgentState.context 随模型输入自动带上（app/dispatcher_memory.py）：
# 进程内持久记忆跨请求复用，事件结束后把本轮 UserMsg/回复写回记忆；冷启动/重启后
# 从 messages 表预加载。历史文本带「时间 | 渠道」前缀，与 read_chat_history 一致。
# 关闭时回退旧行为：最近聊天记录以纯文本段落注入系统提示（HISTORY_INJECTION_*）。
HISTORY_AUTO_CONTEXT_ENABLED = os.getenv(
    "HISTORY_AUTO_CONTEXT_ENABLED", "1").lower() in {"1", "true", "yes", "on"}
# 记忆保留最近多少条（默认 30）；≤0 视为关闭
HISTORY_AUTO_CONTEXT_MAX_MESSAGES = int(os.getenv("HISTORY_AUTO_CONTEXT_MAX_MESSAGES", "30"))


# ---------- 程序注入最近聊天记录（旧机制，记忆关闭时的回退路径） ----------
# 由调度员程序自己在构造每轮模型输入时，从 SQLite messages 表读取最近 N 条
# 用户/助手纯文本对话，按「[时间 | 渠道] 角色: 内容」格式拼进系统提示。
# messages 表只存最终文本（用户消息与调度员回复），不含思考过程与工具调用记录
# （那些在 agent_runs 表，天然不注入）；agent_hook 的任务汇报是压缩摘要，保留。
# 默认路径已改为 AgentScope 原生记忆（HISTORY_AUTO_CONTEXT_*）。
HISTORY_INJECTION_ENABLED = os.getenv(
    "HISTORY_INJECTION_ENABLED", "1").lower() in {"1", "true", "yes", "on"}
# 注入最近多少条（默认 30）；≤0 视为关闭
HISTORY_INJECTION_MAX_MESSAGES = int(os.getenv("HISTORY_INJECTION_MAX_MESSAGES", "30"))


# ---------- 调度员跨轮记忆（AgentScope 原生消息历史，自动带入上下文） ----------
# 每轮事件处理时，把最近 N 条对话作为**真实消息历史**（AgentScope Msg）随
# AgentState.context 带进调度员的模型输入（见 app/dispatcher_memory.py）：
# - 进程内持久记忆跨请求复用，每轮事件结束后把本轮事件文本与回复写回记忆；
# - 冷启动/重启后从 messages 表预加载最近 N 条，文本带渠道前缀，
#   格式与 read_chat_history 输出一致。
# 关闭或预加载失败时回退旧行为：最近聊天记录以纯文本段落注入系统提示
# （HISTORY_INJECTION_* 仍然生效）。read_chat_history 工具保留，用于关键词
# 补捞或读取超出记忆范围的更早记录。
HISTORY_AUTO_CONTEXT_ENABLED = os.getenv(
    "HISTORY_AUTO_CONTEXT_ENABLED", "1").lower() in {"1", "true", "yes", "on"}
# 跨轮记忆保留最近多少条（默认 30）；≤0 视为关闭
HISTORY_AUTO_CONTEXT_MAX_MESSAGES = int(os.getenv("HISTORY_AUTO_CONTEXT_MAX_MESSAGES", "30"))


# ---------- CLI 派发熔断器（阻止 0 秒失败 → 自动改派 → 无限轮转） ----------
# 连续多少次"快速失败"（failed/timeout 且 exit=None 或耗时 ≤ 阈值）后熔断该任务
CLI_FAST_FAIL_THRESHOLD = int(os.getenv("CLI_FAST_FAIL_THRESHOLD", "2"))
# 快速失败的耗时阈值（毫秒）：0 秒级退出判据
CLI_FAST_FAIL_MS = int(os.getenv("CLI_FAST_FAIL_MS", "3000"))
# 熔断退避基数（秒）：第 n 次触发退避 base * 2^(n-1)，退避期内拒绝自动改派
CLI_BREAKER_BACKOFF_SECONDS = float(os.getenv("CLI_BREAKER_BACKOFF_SECONDS", "30"))
# session 快速失败后多久内视为可疑（派发前自愈：强制新建 session 不 resume）
CLI_SESSION_HEAL_COOLDOWN_SECONDS = float(os.getenv("CLI_SESSION_HEAL_COOLDOWN_SECONDS", "600"))
# 用户停止指令（精确匹配，忽略大小写）：中断该会话在途任务与自动重试链
STOP_COMMANDS = {s.strip().lower() for s in os.getenv(
    "AGENT_HUB_STOP_COMMANDS", "停,停止,停下,停下来,stop,取消,别做了,中断").split(",")
    if s.strip()}

# ---------- 独立视觉模型识图（微信/钉钉图片 → 中文描述，主流程前注入上下文） ----------
# OpenAI 兼容 /v1/chat/completions 多模态端点。三项核心配置齐全才启用；任一为空
# 则功能自动禁用（不报错、不调用，仅注入「识别失败: 原因」占位文本，见 app/vision.py）。
#   VISION_BASE_URL：形如 https://<兼容端点>/v1（代码自动补 /chat/completions）
#   VISION_API_KEY ：该端点的 API Key（与调度 LLM 的 LLM_API_KEY 相互独立）
#   VISION_MODEL   ：支持图片输入的多模态模型名（如 qwen-vl-max / gpt-4o / glm-4v）
VISION_BASE_URL = os.getenv("VISION_BASE_URL", "").strip()
VISION_API_KEY = os.getenv("VISION_API_KEY", "").strip()
VISION_MODEL = os.getenv("VISION_MODEL", "").strip()
# 单张图片大小上限 MB（默认 20）；单次识别超时秒（默认 60）
VISION_MAX_IMAGE_MB = float(os.getenv("VISION_MAX_IMAGE_MB", "20"))
VISION_TIMEOUT_SECONDS = float(os.getenv("VISION_TIMEOUT_SECONDS", "60"))
# 总开关（兼容旧 AGENT_HUB_VISION）：显式置 0/false 可强制关闭；留空按三项配置自动判定
VISION_ENABLED = os.getenv("AGENT_HUB_VISION", "").strip().lower() not in {"0", "false", "no", "off"}


def vision_configured() -> bool:
    """独立视觉模型是否可用：总开关打开且三项核心配置齐全。"""
    return bool(VISION_ENABLED and VISION_BASE_URL and VISION_API_KEY and VISION_MODEL)


# ---------- 调度行为 ----------
CONTEXT_MESSAGE_LIMIT = int(os.getenv("CONTEXT_MESSAGE_LIMIT", "12"))
CLI_TIMEOUT_SECONDS = int(os.getenv("CLI_TIMEOUT_SECONDS", "600"))
OUTPUT_LIMIT_CHARS = int(os.getenv("OUTPUT_LIMIT_CHARS", "200000"))
LLM_RESULT_LIMIT_CHARS = int(os.getenv("LLM_RESULT_LIMIT_CHARS", "8000"))
REPLY_OUTPUT_TAIL_CHARS = int(os.getenv("REPLY_OUTPUT_TAIL_CHARS", "2500"))
MOCK_AGENT_ENABLED = os.getenv("MOCK_AGENT", "").lower() in {"1", "true", "yes"}

HOST = os.getenv("AGENT_HUB_HOST", "192.168.27.4")
PORT = int(os.getenv("AGENT_HUB_PORT", "8058"))

# ---------- 派发解耦（detached 派发 + 完成回调） ----------
# 独立会话派发的运行产物目录：每个 run 一组文件 <run_id>.prompt / .log / .exit.json / .meta.json
TASK_RUNS_DIR = Path(os.getenv("AGENT_HUB_TASK_RUNS_DIR", DATA_DIR / "task_runs"))
# CLI 结束后完成 hook 的回调地址（task_hook_runner.py 有限次重试 POST 该入口）。
# 默认本机事件入口；改端口/主机时同步调整。事件名约定见 docs/event-api.md。
AGENT_HUB_HOOK_URL = os.getenv("AGENT_HUB_HOOK_URL",
                               f"http://127.0.0.1:{PORT}/api/events")
# hook 回调重试次数与间隔（调度员重启期间回调会暂时失败，靠重试跨过窗口）
HOOK_RETRY_TIMES = int(os.getenv("AGENT_HUB_HOOK_RETRY_TIMES", "6"))
HOOK_RETRY_INTERVAL_SECONDS = float(os.getenv("AGENT_HUB_HOOK_RETRY_INTERVAL", "3"))

# ---------- 异步任务队列 ----------
TASK_MAX_ATTEMPTS = int(os.getenv("TASK_MAX_ATTEMPTS", "3"))
TASK_RETRY_BACKOFF_SECONDS = float(os.getenv("TASK_RETRY_BACKOFF_SECONDS", "3"))
TASK_WORKERS = int(os.getenv("TASK_WORKERS", "2"))
# 任务完成/失败后的可选回调：POST JSON 到该 URL；留空则静默跳过
AGENT_HUB_CALLBACK_URL = os.getenv("AGENT_HUB_CALLBACK_URL", "")
# 发起任务时可携带 per-task 回调地址；为兼容旧字段保留全局默认
TASK_LISTEN_QUEUE_WARN_SECONDS = float(os.getenv("TASK_QUEUE_WARN_SECONDS", "10"))

# ---------- CLI agent session 复用 ----------
# 同一件事的多轮调整复用同一 CLI session（延续上下文）。
# 总开关；过期天数：active session 的 last_used_at 超过该天数后不再复用（默认宽松 7 天）
SESSION_REUSE_ENABLED = os.getenv("AGENT_HUB_SESSION_RESUME", "1").lower() in {"1", "true", "yes"}
CLI_SESSION_REUSE_DAYS = float(os.getenv("AGENT_HUB_SESSION_REUSE_DAYS", "7"))

# ---------- Agent 完成通知来源 ----------
# 已废弃（向后兼容保留）：派发解耦后进程侧不再等待 CLI 退出，完成通知只可能
# 来自 hook 推送（task_hook_runner → POST /api/events，event_name=agent_completed，
# 约定见 docs/event-api.md）；hook 未送达时由完成标记文件 + 启动对账兜底。
COMPLETION_EVENT_DRIVEN = os.getenv(
    "AGENT_COMPLETION_EVENT_DRIVEN", "1").lower() in {"1", "true", "yes"}

# ---------- Agent 摸底 ----------
# 各 CLI agent 能力/MCP/Skills/Session/额度摸底的间隔（小时）：默认 24（按天），168 即按周
AGENT_PROFILE_SURVEY_HOURS = float(os.getenv("AGENT_PROFILE_SURVEY_HOURS", "24"))

# ---------- 用量快照采集与自动清理 ----------
# 快照明细（quota_snapshots 表）保留天数：超过该天数的行由定时任务自动删除
QUOTA_RETENTION_DAYS = float(os.getenv("QUOTA_RETENTION_DAYS", "7"))
# 自动清理间隔（小时）：服务启动后注册的后台定时任务周期
QUOTA_CLEANUP_INTERVAL_HOURS = float(os.getenv("QUOTA_CLEANUP_INTERVAL_HOURS", "6"))
# 清理后是否回收空间（VACUUM）；在大库上可能有短暂 IO 开销，默认关闭
QUOTA_CLEANUP_VACUUM = os.getenv("QUOTA_CLEANUP_VACUUM", "").lower() in {"1", "true", "yes"}

# ---------- 派发前额度预检（quota_guard） ----------
# codex 7 天窗口剩余低于该百分比（%）时拒绝派发 codex（走 quota.py 快照，60s 缓存）；
# 0 = 关闭预检。面板不可达时按本地 usage-limit 失败记录（data/codex_quota_guard.json）兜底
CODEX_WEEKLY_BLOCK_REMAINING_PCT = float(os.getenv("CODEX_WEEKLY_BLOCK_REMAINING_PCT", "5"))

# ---------- 外部事件处理策略（POST /api/events → 调度员判断 / 播报） ----------
# 默认开启：外部事件统一交给调度员（LLM agent）判断是否播报及播报内容；
# 置 0/false 回退为直接纯文本播报（不经 LLM）
EXTERNAL_EVENT_AGENT_HANDLED = os.getenv("EXTERNAL_EVENT_AGENT_HANDLED", "1").lower() in {"1", "true", "yes"}
# 兜底纯文本播报：LLM 不可用/调用失败时一律播报，不再支持静默入库（程序层不做过滤）。
# 常量仅为向后兼容保留，已无代码引用。
EXTERNAL_EVENT_FALLBACK_ANNOUNCE = os.getenv("EXTERNAL_EVENT_FALLBACK_ANNOUNCE", "1").lower() in {"1", "true", "yes"}
# 去重窗口（秒）：已废弃——程序层不做事件去重/静默过滤，所有事件全量透传调度员。
# 常量仅为向后兼容保留，已无代码引用。
EXTERNAL_EVENT_DEDUP_TTL_SECONDS = float(os.getenv("EXTERNAL_EVENT_DEDUP_TTL_SECONDS", "300"))
# 播报/摘要文案里内容截断的最大字符数
EXTERNAL_EVENT_SUMMARY_CHARS = int(os.getenv("EXTERNAL_EVENT_SUMMARY_CHARS", "200"))

# ---------- 邮件事件源（预留） ----------
# 配置后可接入 IMAP 收件轮询，把新邮件作为输入事件交给调度员；留空则禁用
EVENT_EMAIL_IMAP_HOST = os.getenv("EVENT_EMAIL_IMAP_HOST", "")
EVENT_EMAIL_USER = os.getenv("EVENT_EMAIL_USER", "")
EVENT_EMAIL_PASS = os.getenv("EVENT_EMAIL_PASS", "")

# ---------- 钉钉机器人通道（Stream 模式为主，HTTP 回调模式可选） ----------
# 三项核心凭据齐全时通道自动启用；任一缺失则整条通道自动禁用，不影响本地交互。
# 总开关（Web 设置页可切换）；凭据齐全且开关打开时通道才启用
DINGTALK_ENABLED = os.getenv("DINGTALK_ENABLED", "1").lower() in {"1", "true", "yes"}
DINGTALK_APP_KEY = os.getenv("DINGTALK_APP_KEY", "")
DINGTALK_APP_SECRET = os.getenv("DINGTALK_APP_SECRET", "")
DINGTALK_ROBOT_CODE = os.getenv("DINGTALK_ROBOT_CODE", "")

DINGTALK_API_BASE = os.getenv("DINGTALK_API_BASE", "https://api.dingtalk.com")
DINGTALK_OAPI_BASE = os.getenv("DINGTALK_OAPI_BASE", "https://oapi.dingtalk.com")

# HTTP 回调模式（可选）：配置 token + aesKey 后开放 /api/dingtalk/callback
DINGTALK_CALLBACK_TOKEN = os.getenv("DINGTALK_CALLBACK_TOKEN", "")
DINGTALK_CALLBACK_AES_KEY = os.getenv("DINGTALK_CALLBACK_AES_KEY", "")

# 安全：仅允许这些 staffId 发消息触发调度（逗号分隔）；留空不限制
DINGTALK_ALLOWED_SENDERS = [
    s.strip() for s in os.getenv("DINGTALK_ALLOWED_SENDERS", "").split(",") if s.strip()
]
# 群聊回复时是否 @ 触发人（文本消息用 atUerIds，markdown 前缀 @昵称）
DINGTALK_AT_SENDER = os.getenv("DINGTALK_AT_SENDER", "").lower() in {"1", "true", "yes"}
# 出站推送轮询间隔（秒）与回复默认标题
DINGTALK_POLL_INTERVAL = float(os.getenv("DINGTALK_POLL_INTERVAL", "1.0"))
DINGTALK_REPLY_TITLE = os.getenv("DINGTALK_REPLY_TITLE", "小满消息")
# 钉钉引用回复：回复用户消息时，在正文前前置引用块（markdown blockquote「> 回复：…」），
# 让用户看得出在回哪一句。只对"回复某条钉钉用户消息"生效；完成钩子/系统事件/无法
# 判定被回复消息时不加（宁可少加不要错加）。0 = 关闭。
DINGTALK_QUOTE_REPLY = os.getenv("DINGTALK_QUOTE_REPLY", "1").lower() in {"1", "true", "yes"}
DINGTALK_QUOTE_MAX_CHARS = int(os.getenv("DINGTALK_QUOTE_MAX_CHARS", "60"))

# ---------- 钉钉消息标题生成 ----------
# 标题从回复正文提取，不再调用额外模型。旧 LLM 开关/超时变量保留兼容；
# DINGTALK_TITLE_MAX_CHARS 继续控制正文标题长度。
DINGTALK_TITLE_LLM = os.getenv("DINGTALK_TITLE_LLM", "1").lower() in {"1", "true", "yes"}
DINGTALK_TITLE_LLM_TIMEOUT = float(os.getenv("DINGTALK_TITLE_LLM_TIMEOUT", "4"))
DINGTALK_TITLE_MAX_CHARS = int(os.getenv("DINGTALK_TITLE_MAX_CHARS", "30"))

# ---------- 微信渠道（可插拔接入层；**默认启用，无需任何环境变量**） ----------
# 接入层可替换，见 app/wechat.py。ilink 为按微信官方 ClawBot / ilink 协议用 Python
# 直连的实现（app/wechat_ilink.py）：不需要 openclaw 宿主、不需要 Node、不需要
# 网关重启；唯一仍需要本人操作的是手机微信扫一次码换 bot_token。
# 默认行为：服务一启动就自动拉起 ilink，未登录时自动生成二维码等待扫码；
# 未扫码期间只跑扫码状态轮询，不会收发消息、不影响钉钉/文本/事件任何链路。
# 如需彻底关闭，显式设 WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none 即可覆盖。
WECHAT_ENABLED = os.getenv("WECHAT_ENABLED", "1").lower() in {"1", "true", "yes"}
# 接入层选择：ilink(默认，官方 ClawBot 协议 Python 直连) / none(禁用) /
#             webhook(HTTP 回调收发，自建桥接/企业微信/wechaty 均可) /
#             openclaw(OpenClaw 网关插件骨架，需宿主与网关重启，仅保留兼容)
WECHAT_TRANSPORT = os.getenv("WECHAT_TRANSPORT", "ilink").strip().lower()
# /api/wechat/callback 入站校验口令（可选；留空不校验，生产建议配置）
WECHAT_CALLBACK_TOKEN = os.getenv("WECHAT_CALLBACK_TOKEN", "")
# webhook 接入层：出站回复 POST 目标（由桥接服务消费并转发到微信）
WECHAT_WEBHOOK_URL = os.getenv("WECHAT_WEBHOOK_URL", "")
# 微信入站图片落盘目录（独立于钉钉，便于区分渠道）
WECHAT_MEDIA_DIR = Path(os.getenv("AGENT_HUB_WECHAT_MEDIA_DIR", DATA_DIR / "media" / "wechat"))
# 出站推送轮询间隔（秒）
WECHAT_POLL_INTERVAL = float(os.getenv("WECHAT_POLL_INTERVAL", "1.0"))

# ---------- 微信 ilink / ClawBot 协议直连（WECHAT_TRANSPORT=ilink） ----------
# 协议来源：@tencent-weixin/openclaw-weixin@2.4.10（MIT），见项目报告与
# app/wechat_ilink.py 顶部说明。以下默认值与该插件源码常量一致。
WECHAT_ILINK_BASE_URL = os.getenv("WECHAT_ILINK_BASE_URL", "https://ilinkai.weixin.qq.com")
WECHAT_ILINK_CDN_BASE_URL = os.getenv(
    "WECHAT_ILINK_CDN_BASE_URL", "https://novac2c.cdn.weixin.qq.com/c2c")
WECHAT_ILINK_APP_ID = os.getenv("WECHAT_ILINK_APP_ID", "bot")
WECHAT_ILINK_APP_VERSION = os.getenv("WECHAT_ILINK_APP_VERSION", "2.4.10")
WECHAT_ILINK_BOT_TYPE = os.getenv("WECHAT_ILINK_BOT_TYPE", "3")
WECHAT_ILINK_BOT_AGENT = os.getenv("WECHAT_ILINK_BOT_AGENT", "OpenClaw")
# 登录凭证 / 长轮询游标持久化目录（含 bot_token，权限 0600，勿入库、勿贴聊天）
WECHAT_ILINK_STATE_DIR = Path(
    os.getenv("AGENT_HUB_WECHAT_ILINK_STATE_DIR", DATA_DIR / "wechat"))
WECHAT_ILINK_LONG_POLL_MS = int(os.getenv("WECHAT_ILINK_LONG_POLL_MS", "35000"))
WECHAT_ILINK_API_TIMEOUT_MS = int(os.getenv("WECHAT_ILINK_API_TIMEOUT_MS", "15000"))
WECHAT_ILINK_QR_TIMEOUT_MS = int(os.getenv("WECHAT_ILINK_QR_TIMEOUT_MS", "35000"))
WECHAT_ILINK_LOGIN_TTL_S = int(os.getenv("WECHAT_ILINK_LOGIN_TTL_S", "480"))
# token 失效（errcode=-14）后的暂停时长（秒），与官方 session-guard 一致
WECHAT_ILINK_STALE_PAUSE_S = int(os.getenv("WECHAT_ILINK_STALE_PAUSE_S", "3600"))

# ---------- 微信出站投递策略（应对 ilink context_token 配额限制） ----------
# 平台限制（2026-11-12 诊断报告 agent_workspace/default/wechat_delivery_diagnosis.md）：
# ilink 个人微信 bot 每条出站必须挂用户最近一条入站消息的 context_token，每个
# token 约 10 条额度，耗尽后 sendmessage ret=-2（prepare failed）拒收，直到下一条
# 入站消息签发新 token。
# 1) ret=-2 不再按轮询间隔无限重试：按下面退避序列暂停出站（1m→5m→15m→1h 封顶），
#    收到新的微信入站消息（携带新 context_token）后立即复位恢复；
# 2) 微信只推「用户刚在微信说话后的即时回复」（messages.channel='wechat' 的
#    assistant 回复）；任务完成钩子/外部事件/系统通知等推送类消息不再挤占微信
#    出站配额，钉钉与 Web 的全渠道推送保持不变；channel 为空/未知一律按推送类
#    处理（宁可少发微信）。设 WECHAT_IMMEDIATE_REPLY_ONLY=0 回退旧行为。
# 3) 即时回复保鲜期：待发回复超过该秒数（token 长期耗尽/通道离线期间积压的）
#    视为过期，直接放弃并记录（日志 + outbound-policy.json 状态文件），避免把
#    几小时前的旧回复突兀送达。
# 4) 积压合并：一次待发的即时回复达到该条数时合并为一条消息发送，节省配额。
#    设为 1 或 0 = 不合并，逐条发送。
WECHAT_SEND_BACKOFF_SCHEDULE_S = [int(x) for x in os.getenv(
    "WECHAT_SEND_BACKOFF_SCHEDULE_S", "60,300,900,3600").split(",") if x.strip()]
WECHAT_IMMEDIATE_REPLY_ONLY = os.getenv(
    "WECHAT_IMMEDIATE_REPLY_ONLY", "1").lower() in {"1", "true", "yes"}
WECHAT_REPLY_MAX_AGE_S = int(os.getenv("WECHAT_REPLY_MAX_AGE_S", "1800"))
WECHAT_BACKLOG_MERGE_THRESHOLD = int(os.getenv("WECHAT_BACKLOG_MERGE_THRESHOLD", "3"))


def wechat_channel_enabled() -> bool:
    """微信通道是否应启用：总开关打开且选择了可用的接入层。默认 false。"""
    return WECHAT_ENABLED and WECHAT_TRANSPORT in {"webhook", "openclaw", "ilink"}


def dingtalk_configured() -> bool:
    """钉钉凭据是否齐全（齐全即启用通道）。"""
    return bool(DINGTALK_APP_KEY and DINGTALK_APP_SECRET and DINGTALK_ROBOT_CODE)


def dingtalk_channel_enabled() -> bool:
    """钉钉通道是否应启用：总开关打开且凭据齐全。"""
    return DINGTALK_ENABLED and dingtalk_configured()


def dingtalk_callback_configured() -> bool:
    return bool(DINGTALK_CALLBACK_TOKEN and DINGTALK_CALLBACK_AES_KEY)


# ---------- CLI agent 权限最大化（无人值守：不卡审批/沙箱/权限弹窗） ----------
# 每 agent 的权限放行参数，由 cli_agents._build_argv 统一注入：
# - codex 插在 "exec" 之后（resume 是子命令，选项必须在 resume 之前才生效）；
# - 其余 agent 追加到 argv 尾部。argv 模板中已存在的参数自动去重。
# 依据（CLI --help 实测，2026-11-10）：
# - codex exec --dangerously-bypass-approvals-and-sandbox：
#   "Skip all confirmation prompts and execute commands without sandboxing"——
#   真正的 无审批+免沙箱（可写任意目录、可联网）；--full-auto 仍受 workspace-write
#   沙箱限制（npm 全局装包会 EACCES），故选前者。
# - claude --dangerously-skip-permissions："Bypass all permission checks"，
#   等价于 --permission-mode bypassPermissions 的最大放行形态。
# - codebuddy -y 即 --dangerously-skip-permissions，但 help 注明
#   "HIGH/CRITICAL still ask"——无人值守仍可能卡审批，因此叠加
#   --permission-mode bypassPermissions（choices 中最宽的一档）。
# 可用环境变量 CLI_PERMISSION_ARGS_JSON（JSON dict）按 agent 覆盖，如：
#   CLI_PERMISSION_ARGS_JSON='{"codex": ["--full-auto"]}'
CLI_PERMISSION_ARGS: dict[str, list[str]] = {
    "codex": ["--dangerously-bypass-approvals-and-sandbox"],
    "claude": ["--dangerously-skip-permissions"],
    "codebuddy": ["-y", "--permission-mode", "bypassPermissions"],
}
_cli_perm_raw = os.getenv("CLI_PERMISSION_ARGS_JSON", "")
if _cli_perm_raw.strip():
    try:
        CLI_PERMISSION_ARGS.update(json.loads(_cli_perm_raw))
    except ValueError as _exc:
        print(f"[config] CLI_PERMISSION_ARGS_JSON 解析失败（忽略，用默认值）: {_exc}",
              flush=True)

# npm/包安装类任务的可写 prefix：CLI 子进程环境注入 npm_config_prefix 指向
# agent_workspace/<agent>/.npm，避免全局装包落到系统/npmr 默认目录触发 EACCES
CLI_NPM_PREFIX_DIRNAME = ".npm"

# ---------- ACP 接入（opcnode = OpenCode，经 Agent Client Protocol） ----------
# acp_runner.py 启动 ACP agent 用的可执行文件；默认 PATH 里的 opencode，
# 找不到时可设绝对路径（如 /home/volsifly/.opencode/bin/opencode）。
OPENCODE_BIN = os.getenv("OPENCODE_BIN", "")

# ---------- CLI agent 命令模板 ----------
# stdin_prompt=True 表示任务通过 stdin 传入（避免 shell 转义问题）；
# 否则任务作为最后一个参数追加。{workdir} 会被替换为会话工作目录。
AGENT_SPECS = {
    "codex": {
        "label": "Codex CLI",
        "argv": [
            "codex", "exec",
            # 权限参数由 CLI_PERMISSION_ARGS 统一注入（此处不再写 --sandbox）
            "--skip-git-repo-check",
            "-C", "{workdir}",
            "-",
        ],
        "stdin_prompt": True,
        "description": "OpenAI Codex CLI，适合代码生成、修改、重构与运行验证",
        # session 复用：resume 时改用 codex exec ... resume <id>；首次派发的 session id
        # 从 CLI 输出（"session id: ..."）解析落库。
        # 注意：resume 是子命令，--sandbox/-C 等选项必须放在 resume 之前，否则
        # 会被当成位置参数报错（codex-cli 0.167.0 实测）。
        "session": {
            "resume_argv": [
                "codex", "exec",
                "--skip-git-repo-check",
                "-C", "{workdir}",
                "resume", "{cli_session_id}",
                "-",
            ],
        },
    },
    "claude": {
        "label": "Claude Code",
        # 权限参数由 CLI_PERMISSION_ARGS 统一注入（此处不再写 --dangerously-skip-permissions）
        "argv": ["claude", "-p", "--output-format", "text"],
        "stdin_prompt": True,
        "description": "Claude Code CLI，适合多步骤编码任务与全流程实现",
        # session 复用：首次用 --session-id 固定 id（输出不一定回显），复用时 --resume
        "session": {
            "force_id_argv": ["--session-id", "{cli_session_id}"],
            "resume_argv": ["claude", "-p", "--output-format", "text",
                            "--resume", "{cli_session_id}"],
        },
    },
    "codebuddy": {
        "label": "CodeBuddy",
        # 权限参数由 CLI_PERMISSION_ARGS 统一注入（此处不再写 -y / --permission-mode）
        "argv": ["codebuddy", "-p", "--output-format", "text"],
        "stdin_prompt": True,
        "description": "腾讯 CodeBuddy CLI，适合代码生成与工程任务",
        # session 复用：与 Claude Code 同款参数风格；CLI 不支持时自动降级新建
        "session": {
            "resume_argv": ["codebuddy", "-p", "--output-format", "text",
                            "--resume", "{cli_session_id}"],
        },
    },
    # OpenCode（经 ACP / Agent Client Protocol 接入）：
    # 不是直接跑 opencode CLI 的一次性进程，而是由 app/acp_runner.py 作为 ACP
    # client 拉起 `opencode acp`（stdio JSON-RPC），initialize → session/new /
    # session/load → session/prompt 完成一次派发。session id 由 OpenCode 生成
    # （ses_…），复用走 session/load（必须同 cwd，失败时适配器自动降级新建）；
    # 无人值守权限放行走 ACP session/request_permission 应答（适配器自动选
    # allow 选项），不依赖 --dangerously 类 CLI 参数，也不改用户全局配置。
    "opcnode": {
        "label": "OpenCode (ACP)",
        "argv": [sys.executable, str(Path(__file__).resolve().parent / "acp_runner.py"),
                 "--cwd", "{workdir}"],
        "stdin_prompt": True,
        "description": "OpenCode agent（经 ACP 接入），适合代码生成、工程实现与多步骤任务",
        "session": {
            "resume_argv": [sys.executable,
                            str(Path(__file__).resolve().parent / "acp_runner.py"),
                            "--cwd", "{workdir}", "--resume", "{cli_session_id}"],
        },
    },
}

MOCK_SPEC = {
    "label": "Mock Agent",
    "argv": [
        sys.executable, "-c",
        "import sys, time, uuid\n"
        "_args = sys.argv[1:]\n"
        "_sid = None\n"
        "if '--resume' in _args:\n"
        "    _sid = _args[_args.index('--resume') + 1]\n"
        "    print('[mock] resume session:', _sid)\n"
        "elif '--session-id' in _args:\n"
        "    _sid = _args[_args.index('--session-id') + 1]\n"
        "if not _sid:\n"
        "    _sid = str(uuid.uuid4())\n"
        "print('session_id=' + _sid)\n"
        "print('[mock] agent 启动，工作目录:', __import__('os').getcwd())\n"
        "time.sleep(0.2)\n"
        "print('[mock] 收到任务:', sys.stdin.read().strip()[:200])\n"
        "with open('mock_output.txt', 'w', encoding='utf-8') as f:\n"
        "    f.write('mock 产出文件\\n')\n"
        "time.sleep(0.1)\n"
        "print('[mock] 执行完成，已生成 mock_output.txt')\n",
    ],
    "stdin_prompt": True,
    "description": "本地 mock agent，用于零成本联调（MOCK_AGENT=1 启用）",
    "session": {
        "force_id_argv": ["--session-id", "{cli_session_id}"],
        "resume_argv": [
            sys.executable, "-c",
            "import sys, time\n"
            "_args = sys.argv[1:]\n"
            "_sid = _args[_args.index('--resume') + 1] if '--resume' in _args else 'none'\n"
            "print('[mock] resume session:', _sid)\n"
            "print('session_id=' + _sid)\n"
            "print('[mock] agent 启动，工作目录:', __import__('os').getcwd())\n"
            "time.sleep(0.2)\n"
            "print('[mock] 收到任务:', sys.stdin.read().strip()[:200])\n",
            "--resume", "{cli_session_id}",
        ],
    },
}


def get_agent_specs() -> dict:
    """返回当前可用的 agent 注册表（含 mock，若启用）。"""
    specs = dict(AGENT_SPECS)
    if MOCK_AGENT_ENABLED:
        specs["mock"] = MOCK_SPEC
    return specs


# Agent switches default to enabled except Claude; settings.json may override them.
AGENT_ENABLED: dict[str, bool] = {}

def agent_enabled(name: str) -> bool:
    return AGENT_ENABLED.get(name, name != "claude")

def require_agent_enabled(name: str) -> None:
    if name not in get_agent_specs():
        raise ValueError(f"未知 agent：{name}")
    if not agent_enabled(name):
        raise ValueError(f"agent {name} 已停用")
