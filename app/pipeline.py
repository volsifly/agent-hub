# -*- coding: utf-8 -*-
"""事件处理管线。

用户消息事件：存 DB → 路由（@前缀直连后台提交 / LLM 事件调度 / 无 LLM 提示）→ 回执落库。
任务完成钩子等其余事件：由 handle_event 处理——调度员判断要不要回复用户，
需要回复则产出输出事件（assistant 消息），[静默] 开头则不打扰。
"""
import re

from . import cli_agents, cli_breaker, config, db, events, io_layers, orchestrator

# @前缀直连路由：@opcnode（= opencode，经 ACP 接入）/ @opencode 别名同义
_PREFIX_RE = re.compile(r"^@(opcnode|opencode|codex|claude|codebuddy|mock)\b\s*(.*)",
                        re.IGNORECASE | re.DOTALL)

# 前缀别名 → AGENT_SPECS 规范名
_PREFIX_ALIAS = {"opencode": "opcnode"}

_SILENT_MARK = "[静默]"


async def _default_emit(event: str, payload: dict) -> None:
    pass


def _tail(text: str, limit: int) -> str:
    text = text.strip()
    if len(text) <= limit:
        return text
    return "…\n" + text[-limit:]


def _compose_accepted_reply(label: str, task: str) -> str:
    """后台提交式派发的回执（输出事件）。"""
    return (
        f"📨 已提交给 **{label}** 后台执行（提交即返回，不阻塞对话）。\n\n"
        f"**任务**：{task[:300]}\n\n"
        f"完成后会通过任务完成钩子自动汇报结果，期间你可以继续聊别的。"
    )


def _compose_completion_report(payload: dict) -> str:
    """无 LLM 时的任务完成汇报模板（有 LLM 时由调度员润色生成）。"""
    status = payload.get("status", "unknown")
    icon = "✅" if status == "done" else "❌"
    parts = [
        f"{icon} 后台任务执行结束：**{payload.get('label') or payload.get('agent')}**"
        f"（状态 `{status}`，退出码 `{payload.get('exit_code')}`，"
        f"耗时 {(payload.get('duration_ms') or 0) / 1000:.1f}s）"
    ]
    if payload.get("error"):
        parts.append(f"错误信息：{payload['error']}")
    tail = _tail(payload.get("output") or "", config.REPLY_OUTPUT_TAIL_CHARS)
    if tail:
        parts.append(f"**输出节选**：\n\n```\n{tail}\n```")
    if payload.get("cwd"):
        parts.append(f"工作目录：`{payload['cwd']}`")
    if payload.get("cli_session_id"):
        reused = "复用" if payload.get("session_reused") else "新建"
        parts.append(f"CLI session：`{payload['cli_session_id']}`（{reused}）")
    return "\n\n".join(parts)


def _no_llm_hint(content: str) -> str:
    return (
        "当前未配置调度 LLM（`.env` 里的 `LLM_API_KEY` / `LLM_MODEL` 为空），"
        "我还不能理解自然语言并自动选择 agent。\n\n"
        "请用 **@前缀** 直接指定执行者，例如：\n"
        "- `@codex 写一个快速排序并用示例验证`\n"
        "- `@codebuddy 在 workspace 里创建一个输出当前时间的脚本并运行`\n\n"
        "配置好 LLM 后，直接说需求（不加前缀）即可由我自动调度。"
    )


def _bind_reply_attachments(session_id: str, task_id: str | None,
                            reply_id: int) -> None:
    """回复落库后，把调度员 attach_file 挂上的出站附件回填到该回复。

    - 有 task_id（用户消息/任务完成事件）：附件行已带 task_id，直接按它回填；
    - 无 task_id（邮件/系统/外部事件，事件总线串行处理）：从暂存区 pop 按 token 回填。
    best-effort：任何异常只记日志，不影响回复链路。
    """
    try:
        if task_id:
            db.bind_attachments_to_message(task_id, reply_id)
        staged = io_layers.pop_pending_outbound(session_id)
        if staged:
            db.bind_attachments_to_message(None, reply_id,
                                           tokens=[a.token for a in staged])
            if task_id:
                print(f"[pipeline] 回复 #{reply_id} 额外挂载暂存附件 "
                      f"{[a.orig_name for a in staged]}", flush=True)
    except Exception as exc:  # noqa: BLE001
        print(f"[pipeline] 回复附件绑定失败（忽略，附件仍可用 /files/<token> 访问）: "
              f"{type(exc).__name__}: {exc}", flush=True)


async def handle_user_message(session_id: str, content: str,
                              emit=_default_emit,
                              task_id: str | None = None,
                              attachment_tokens: list[str] | None = None,
                              channel: str = "") -> tuple[int, int]:
    """处理"用户消息"输入事件，返回 (用户消息 id, 回执消息 id)。

    task_id：任务队列里的任务 id，透传给派发链路用于 CLI session 复用关联与台账记录。
    attachment_tokens：输入层附件（io_layers.save_upload 产出），落库后回填
    message_id，并把附件绝对路径追加进派发给 CLI agent 的任务说明。
    channel：入站渠道（web/dingtalk/wechat/…），由适配层经 tasks.channel 显式传入。
    共享会话下 session_id 不再能区分来源，user 与 assistant 消息都靠它标识与路由。
    """
    # 0. 停止指令（目标 C）：不经 LLM，直接中断本会话全部在途任务与自动重试链
    if content.strip().lower() in config.STOP_COMMANDS:
        from . import task_queue
        channel = (channel or "").strip() or db.channel_of_session(session_id)
        message_id = db.insert_message(session_id, "user", None, content, channel=channel)
        summary = task_queue.stop_session_tasks(session_id)
        pending = summary.get("stopping_runs", [])
        if summary["stopped_tasks"] or summary["stopped_runs"] or pending:
            reply_text = (f"🛑 已取消任务 {len(summary['stopped_tasks'])} 个，"
                          f"已停止 CLI 执行 {len(summary['stopped_runs'])} 个。")
            if pending:
                reply_text += f"尚未确认退出的执行：{pending}。"
        else:
            reply_text = "当前没有在途任务，无需停止。"
        reply_id = db.insert_message(session_id, "assistant", "dispatcher",
                                     reply_text, channel=channel)
        print(f"[pipeline] 停止指令已执行 session={session_id}: {summary}", flush=True)
        return message_id, reply_id

    # 1. 用户消息先落库（带渠道标识）；附件绑定到该消息
    channel = (channel or "").strip() or db.channel_of_session(session_id)
    message_id = db.insert_message(session_id, "user", None, content, channel=channel)
    if attachment_tokens or task_id:
        db.bind_attachments_to_message(task_id, message_id,
                                       tokens=attachment_tokens or None)
    await emit("message_saved", {"message_id": message_id,
                                 "attachments": attachment_tokens or []})

    # 输入层：附件绝对路径写进任务说明，CLI agent 可直接读取
    from . import io_layers
    att_rows = db.attachments_for_message(message_id)
    attachments = [io_layers.Attachment(
        token=r["token"], orig_name=r["orig_name"], mime=r["mime"], size=r["size"],
        local_path=r["local_path"], channel=r["channel"], direction=r["direction"],
        message_id=r["message_id"],
    ) for r in att_rows]
    # 图片理解：在事件交给调度员主流程（orchestrator）之前，先把 wechat/dingtalk
    # 入站图片交给独立视觉模型转成结构化中文描述，写回附件 vision_description，
    # 由 enrich_task_with_attachments 追加进任务正文（即调度员上下文）。
    # 未配置 / 超时 / 失败 / 超限一律降级为占位文本，绝不阻塞事件流。
    if attachments:
        try:
            from . import vision
            await vision.describe_attachments(attachments, channel=channel)
        except Exception as exc:  # noqa: BLE001  识图任何意外都不允许阻断事件
            print(f"[pipeline] 图片识别预处理异常（忽略，继续处理事件）: "
                  f"{type(exc).__name__}: {exc}", flush=True)
    if attachments:
        content = io_layers.enrich_task_with_attachments(content, attachments)
        await emit("attachments_attached", {
            "message_id": message_id,
            "attachments": [a.to_api() for a in attachments],
        })

    # 2. 路由：@前缀直连后台提交 → LLM 事件调度（图片直接走对话模型多模态输入） → 无 LLM 提示
    #    （最近聊天记录由 orchestrator 程序注入模型输入；任务日志/记忆/摸底是调度员工具，按需读取）
    match = _PREFIX_RE.match(content.strip())
    if match:
        agent_name = match.group(1).lower()
        agent_name = _PREFIX_ALIAS.get(agent_name, agent_name)
        task = match.group(2).strip() or content.strip()
        try:
            config.require_agent_enabled(agent_name)
            # 额度预检（quota_guard）：codex 7 天窗口耗尽/接近耗尽 → 拒绝派发，
            # 回执给用户明确原因与可选替代 agent（用户点名也不能派给已耗尽的 codex）
            from . import quota_guard
            verdict = await quota_guard.check_dispatch(agent_name)
            if not verdict["allowed"]:
                reply_text = f"⛔ 未派发：{verdict['reason']}"
            else:
                spec = config.get_agent_specs()[agent_name]
                await cli_agents.schedule_cli_agent(
                    agent_name, task, session_id, message_id, emit=emit, task_id=task_id,
                )
                reply_text = _compose_accepted_reply(spec["label"], task)
        except ValueError as exc:
            reply_text = str(exc)
        producer = "dispatcher"
    elif config.llm_configured():
        event_text = (f"[输入事件: 用户消息 | 渠道: {channel}]\n"
                      f"用户说：{content.strip()}")
        reply_text = await orchestrator.run_event_dispatcher(
            session_id, message_id, event_text, emit,
            task_id=task_id, attachments=attachments,
        )
        # 用户主动发来的消息必须有可见回复；静默仅供非用户事件使用。
        if not (reply_text or "").strip() or reply_text.strip().startswith(_SILENT_MARK):
            print(f"[pipeline] 用户消息回复为空或被标记静默，使用确认回复 "
                  f"session={session_id} channel={channel} task_id={task_id}", flush=True)
            reply_text = "收到。"
        producer = "dispatcher"
    else:
        reply_text = _no_llm_hint(content)
        producer = "dispatcher"

    # 3. 回执（输出事件）落库：与用户消息同渠道，供出站按渠道精确投递
    reply_id = db.insert_message(session_id, "assistant", producer, reply_text,
                                 channel=channel)
    _bind_reply_attachments(session_id, task_id, reply_id)
    runs = db.get_runs_for_message(message_id)
    await emit("final", {
        "message_id": reply_id,
        "producer": producer,
        "content": reply_text,
        "runs": [
            {"run_id": r["id"], "agent": r["agent_name"], "status": r["status"],
             "exit_code": r["exit_code"], "duration_ms": r["duration_ms"]}
            for r in runs
        ],
    })
    return message_id, reply_id


# ---------- 外部事件统一处理（POST /api/events → 调度员判断 / 播报） ----------
# 程序层不做信息过滤/去重/静默决策：所有外部事件全量透传给调度员（LLM agent），
# 是否播报、播报什么由调度员自行判断（回复 [静默] 是调度员自己的选择，非程序过滤）。
# agent 不可用时降级为简洁纯文本播报，绝不静默丢弃。仅保留运行级保护
# （异常日志隔离，保证处理器崩溃不挂掉事件总线）。


def _event_channel(event: "events.Event") -> str:
    """事件/钩子产出的 assistant 消息的渠道标识。

    优先用事件自带的 channel（如 ci / agent_hook / dingtalk…）；缺省按事件类型兜底。
    共享会话下每条落库消息都带来源，出站轮询据此精确路由。
    """
    ch = (event.payload.get("channel") or "").strip()
    if ch:
        return ch
    if event.type == events.TASK_COMPLETED:
        return "agent_hook"
    if event.type == events.EMAIL:
        return "email"
    return "api"


def _fallback_announce_external_event(event: "events.Event") -> bool:
    """降级/兜底播报：不经 LLM，直接生成一条简洁纯文本通知（落库后由出站通道推送）。

    用于：调度 LLM 未配置/调用失败/超时，或 EXTERNAL_EVENT_AGENT_HANDLED 关闭时。
    异常隔离：任何失败只记日志返回 False，绝不影响事件总线消费。
    """
    p = event.payload
    try:
        summary = " ".join((p.get("content") or "").strip().split())
        if len(summary) > config.EXTERNAL_EVENT_SUMMARY_CHARS:
            summary = summary[:config.EXTERNAL_EVENT_SUMMARY_CHARS] + "…"
        source = (p.get("source") or "").strip()
        text = (f"【事件】{p.get('event_name', '')} · {p.get('channel', '')}"
                f" · {summary}" + (f" · {source}" if source else ""))
        db.insert_message(event.session_id, "assistant", "event", text,
                          channel=_event_channel(event))
        print(f"[pipeline] 事件降级播报已生成 session={event.session_id} "
              f"name={p.get('event_name')} channel={p.get('channel')} "
              f"（{len(text)} 字符，待出站通道推送）", flush=True)
        return True
    except Exception as exc:  # noqa: BLE001  播报失败不影响总线
        print(f"[pipeline] 事件降级播报失败（忽略） name={p.get('event_name')}: {exc}",
              flush=True)
        return False


async def handle_external_event(event: events.Event) -> None:
    """统一外部事件处理器：覆盖 system/api/ci/deploy 及用户自定义 hook 事件。

    事件先整理为标准调度输入（走 orchestrator 同一入口），由 agent 判断是否播报：
    - 回复以 [静默] 开头 → 不推送（这是调度员自己的判断，程序层不做过滤）；
    - 其他回复 → 落库，由既有出站通道（钉钉轮询）推送。
    降级链：agent 开关关闭 / LLM 未配置 / agent 调用失败或超时 → 纯文本兜底播报。
    程序层不做去重/静默过滤，所有事件全量处理。
    """
    p = event.payload
    name = p.get("event_name") or ""
    try:
        reply_text: str | None = None
        if config.EXTERNAL_EVENT_AGENT_HANDLED and config.llm_configured():
            print(f"[pipeline] 外部事件交调度员处理 name={name} channel={p.get('channel')}",
                  flush=True)
            try:
                reply_text = await orchestrator.run_event_dispatcher(
                    event.session_id, None, event.describe(), _default_emit,
                )
                print(f"[pipeline] 调度员处理外部事件完成 name={name} "
                      f"产出 {len(reply_text or '')} 字符", flush=True)
            except Exception as exc:  # noqa: BLE001  LLM 失败/超时 → 降级播报，不静默丢弃
                print(f"[pipeline] 调度员处理外部事件失败 name={name}: "
                      f"{type(exc).__name__}: {exc}（降级为纯文本播报）", flush=True)
                reply_text = None
            if reply_text is not None:
                if reply_text.strip().startswith(_SILENT_MARK):
                    print(f"[pipeline] 调度员判定外部事件 {name} 静默，不推送", flush=True)
                    return
                reply_id = db.insert_message(event.session_id, "assistant",
                                             "dispatcher", reply_text,
                                             channel=_event_channel(event))
                _bind_reply_attachments(event.session_id,
                                        p.get("task_id") or None, reply_id)
                print(f"[pipeline] 外部事件 {name} 的调度员回复已落库 session={event.session_id}",
                      flush=True)
                return
        else:
            print(f"[pipeline] 外部事件 {name} 走兜底播报"
                  f"（agent 开关={config.EXTERNAL_EVENT_AGENT_HANDLED}，"
                  f"LLM 配置={config.llm_configured()}）", flush=True)
        # 兜底：agent 开关关闭 / LLM 未配置 / 调用失败 → 一律播报，不静默（程序层不做过滤）
        _fallback_announce_external_event(event)
    except Exception as exc:  # noqa: BLE001  处理器任何异常都不允许挂掉事件总线
        print(f"[pipeline] 外部事件处理异常（忽略，继续消费） name={name}: "
              f"{type(exc).__name__}: {exc}", flush=True)


async def handle_event(event: events.Event) -> None:
    """事件总线的消费者：处理任务完成钩子 / 邮件 / 系统事件。

    调度员判断要不要回复用户：需要 → 输出事件落库；[静默] → 不打扰。
    """
    print(f"[pipeline] handle_event 进入: {event.type}", flush=True)
    if event.type == events.TASK_COMPLETED:
        # 完成回调落账（hook 驱动）：更新 agent_runs 台账 + 拉起同 session 排队中的
        # 下一个 run。放汇报之前，保证调度员读台账时看到的是终态。
        try:
            result = cli_agents.finalize_run_from_event(event.payload)
            # 只跳过"用户已停止"的汇报（落账幂等，不会重复记账）；
            # already_finalized（迟到/重复钩子）仍要汇报，避免完成汇报被吞
            if result and result.get("stopped"):
                return
        except Exception as exc:  # noqa: BLE001  落账失败不阻断汇报
            print(f"[pipeline] 完成事件落账失败（忽略）: "
                  f"{type(exc).__name__}: {exc}", flush=True)
        # 目标 C/A：用户已停止的任务 → hook 只收账，不再有汇报输出
        task_id = str(event.payload.get("task_id") or "")
        if cli_breaker.is_stopped(task_id):
            print(f"[pipeline] task={task_id[:8] or '?'} 已被用户停止，"
                  f"跳过汇报与自动改派", flush=True)
            return
        # 熔断触发（连续 0 秒失败 ≥ 阈值）：不再交调度员自动改派（防止无限轮转），
        # 直接程序化向用户汇报熔断与退避；退避期满恢复后调度员才可再次派发
        blocked = cli_breaker.blocked_reason(task_id)
        if blocked and event.payload.get("status") in ("failed", "timeout"):
            notice = (f"🛑 已熔断，原因：CLI 层启动失败。{blocked}。\n\n"
                      f"已停止自动改派（不再无人值守地换 agent 轮转）。"
                      f"请检查 CLI 环境（session/thread 锁、账号、网络）后"
                      f"重新下发任务；期间你也可以说\"停\"随时中断。")
            db.insert_message(event.session_id, "assistant", "dispatcher", notice,
                              channel=_event_channel(event))
            print(f"[pipeline] task={task_id[:8]} 触发熔断，已程序化汇报"
                  f"（不经调度员，避免自动改派）", flush=True)
            return
        if config.llm_configured():
            reply_text = await orchestrator.run_event_dispatcher(
                event.session_id, None, event.describe(), _default_emit,
                task_id=(event.payload.get("task_id") or None),
            )
            print(f"[pipeline] 调度员产出 {len(reply_text)} 字符: {reply_text[:60]!r}", flush=True)
            producer = "dispatcher"
        else:
            reply_text = _compose_completion_report(event.payload)
            producer = event.payload.get("agent") or "dispatcher"
    elif event.type == events.EMAIL:
        if not config.llm_configured():
            return  # 无 LLM 处理不了邮件事件，静默跳过
        reply_text = await orchestrator.run_event_dispatcher(
            event.session_id, None, event.describe(), _default_emit,
        )
        producer = "dispatcher"
    elif event.type == events.SYSTEM:
        # 外部推送的事件（POST /api/events 等）：接收已落 event_logs 表。
        # 统一交调度员判断是否播报；失败/关闭走纯文本兜底（handle_external_event）。
        await handle_external_event(event)
        return

    if not reply_text or reply_text.strip().startswith(_SILENT_MARK):
        print("[pipeline] 调度员判定静默，不落库", flush=True)
        return  # 调度员判断无需回复用户
    reply_id = db.insert_message(event.session_id, "assistant", producer, reply_text,
                                 channel=_event_channel(event))
    _bind_reply_attachments(event.session_id,
                            event.payload.get("task_id") or None, reply_id)
    print(f"[pipeline] 汇报消息已落库 session={event.session_id} "
          f"channel={_event_channel(event)}", flush=True)
