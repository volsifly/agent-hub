# Agent-Hub（小满调度员）实现文档

> 基于 2026-11-10 工作区源码（commit 前后，`app/` 共约 5300 行 Python）通读整理。所有路径与行号以当前代码为准；不确定处标注「待确认」。本文供项目主人审核当前实现方式。

---

## 1. 整体架构与目录结构

### 1.1 一句话架构

**FastAPI 单进程 + asyncio 事件驱动**：输入事件（钉钉 Stream / Web 页 / API）→ 异步任务队列 → 每事件新建一个 AgentScope `Agent`（ReAct）实例做调度决策 → 通过工具把任务后台提交给本机 CLI coding agent（codex / claude / codebuddy）子进程 → CLI 完成钩子再次触发调度员向用户汇报。调度员无跨请求内存，记忆全部外置（SQLite + markdown 文件）。

```
┌──────────┐  Stream   ┌────────────────────────────────────────────┐
│  钉钉     │──────────▶│ FastAPI (app/server.py, uvicorn run.py)    │
└──────────┘           │  ├─ 钉钉通道 app/dingtalk.py（入/出站）      │
┌──────────┐  HTTP     │  ├─ 任务队列 app/task_queue.py（2 worker）  │
│ Web 页    │──────────▶│  │    └─▶ pipeline.handle_user_message    │
│static/    │           │  │          ├─ @前缀直连                    │
└──────────┘           │  │          └─▶ orchestrator（AgentScope） │
┌──────────┐  HTTP     │  ├─ 事件总线 app/events.py                  │
│ API      │──────────▶│  │    └─ task_completed → 调度员汇报        │
└──────────┘           │  ├─ CLI 执行器 app/cli_agents.py（子进程）   │
                       │  └─ SQLite data/agent_hub.sqlite3          │
                       └────────────────────────────────────────────┘
                                   │ 后台提交（schedule_cli_agent）
                                   ▼
                     codex exec / claude -p / codebuddy -p（子进程，独立进程组）
```

### 1.2 模块清单（`app/`）

| 模块 | 行数 | 职责 |
|---|---|---|
| `run.py` | 19 | 入口：uvicorn 启动 `app.server:app`（HOST/PORT 来自 config） |
| `app/server.py` | 402 | FastAPI 路由 + lifespan（启动/停止队列、事件总线、钉钉通道、摸底任务、quota 清理） |
| `app/config.py` | 270 | .env 加载、路径常量、LLM/视觉/钉钉配置、CLI agent 命令模板（`AGENT_SPECS`） |
| `app/task_queue.py` | 240 | 异步任务队列：create/cancel/retry/重启恢复/终态 HTTP 回调 |
| `app/pipeline.py` | 188 | 用户消息事件处理（路由）+ 事件总线消费者（task_completed/email） |
| `app/orchestrator.py` | 600 | AgentScope 调度员：系统提示、全部工具定义、skill 构建、ReAct 执行 |
| `app/cli_agents.py` | 382 | CLI 子进程派发器：流式输出、超时/停止、session 锁、完成钩子投递 |
| `app/agent_sessions.py` | 220 | CLI session 复用解析（session_key 规则、resume 降级） |
| `app/events.py` | 168 | 进程内异步事件总线（user_message/task_completed/email/system） |
| `app/db.py` | 648 | SQLite 全部表 DDL 与查询（幂等列迁移 `_ensure_column`） |
| `app/io_layers.py` | — | 附件 I/O 抽象：save_upload / token 下载 / 附件绑定与任务说明注入 |
| `app/dingtalk.py` | ~830 | 钉钉 Stream 机器人：入站 ingest、出站轮询推送、媒体上传/下载 |
| `app/vision.py` | 203 | 识图：图片附件 → 视觉模型/CLI 兜底描述，best-effort 降级 |
| `app/agent_profiles.py` | ~150 | 定时摸底各 CLI agent（版本/MCP/Skills/Session/额度）→ data/agent_profiles.md |
| `app/quota.py` | — | GLM/Codex 用量快照采集与自动清理（quota_snapshots 表） |
| `app/settings.py` | 214 | 运行时可变设置 data/settings.json（优先级 settings.json > .env > 默认值），Web 设置页写入 |
| `static/index.html` | — | Web 聊天前端（增量轮询 /api/messages，附件上传） |

---

## 2. 事件流：从输入到输出

### 2.1 用户消息（以钉钉为例，Web/API 同构）

1. **接入**：钉钉 Stream 模式收到机器人消息 → `DingTalkChannel.ingest_message`（`app/dingtalk.py:360`）：提取文字（含 richText）+ best-effort 下载附件（失败追加"未能接收"提示，媒体消息绝不静默丢弃）→ 会话绑定/白名单校验 → `task_queue.create_task(session_id, text, attachment_tokens=...)`。
2. **入队**：`create_task`（`app/task_queue.py:29`）同步落 `tasks` 表（uuid hex id，status=pending）→ 放入 `asyncio.Queue`。
3. **worker 执行**：默认 2 个 worker（`TASK_WORKERS`），`_worker`（`task_queue.py:123`）取任务 → `_execute`（:150）置 running → 调 `pipeline.handle_user_message(session_id, content, emit, task_id=...)`（`app/pipeline.py:71`）。
4. **pipeline 处理**：
   - 用户消息落 `messages` 表，附件绑定消息并把绝对路径注入任务说明（`io_layers.enrich_task_with_attachments`）；
   - 图片附件走识图（`pipeline.py:103-114`）：`vision.describe_attachments` best-effort，失败只打日志继续（`vision_note=""` 降级）；
   - **路由**（`pipeline.py:118`）：`@codex/@claude/@codebuddy/@mock` 前缀 → `cli_agents.schedule_cli_agent` 直连后台提交 + 固定回执模板；否则若 `config.llm_configured()` → `orchestrator.run_event_dispatcher`；无 LLM → 提示"请用 @前缀"。
5. **调度员 ReAct**：`run_event_dispatcher`（`app/orchestrator.py:551`）每次新建 Agent 实例（无状态），AGENTS.md 注入系统提示（`:589`），工具集见 §3，`react_config=ReActConfig(max_iters=8)`（`:596`）→ `agent.reply(UserMsg(...))` 返回输出文本。
6. **回复/[静默] 判定**：调度员输出以 `[静默]` 开头 → `pipeline.py:133` 直接 return 不落库不推送；否则落 `messages`（role=assistant, producer=dispatcher）并 emit `final` 事件。队列模式下 emit 是降级实现（`task_queue.py:157`：message_saved 回填 tasks.message_id，run_started/run_finished 打终端日志）。
7. **任务终态**：`_execute` 把回复文本写 `tasks.result/reply_message_id`，状态 done，`_fire_callback`（`task_queue.py:205`）可选 POST 到任务级 `callback_url` 或全局 `AGENT_HUB_CALLBACK_URL`；失败按指数退避重试（`TASK_RETRY_BACKOFF_SECONDS * 2^(n-1)`，至多 `TASK_MAX_ATTEMPTS`）。

### 2.2 任务完成钩子（汇报链路，事件驱动）

1. `dispatch` 工具 / `@前缀` 都走 `schedule_cli_agent`（`app/cli_agents.py:332`）：立即返回"已提交"，`asyncio.create_task(_bg)` 后台执行；
2. `_bg`（`cli_agents.py:351`）：`run_cli_agent` 同步跑完子进程并更新台账（agent_runs 状态/输出/耗时）。**默认事件驱动模式**（`AGENT_COMPLETION_EVENT_DRIVEN=1`）下进程侧**不再**自行投递完成事件——完成通知由 CLI agent 的 hook 经 `POST /api/events` 推送（`event_name=agent_completed` 等约定名自动映射为内部 task_completed，payload 约定见 `docs/event-api.md`），是唯一入口，避免重复来源/重复汇报；
3. `POST /api/events`（`server.py`）：接收即落 `event_logs` → hook payload 字段提升到事件顶层（output/output_tail 双写兼容、duration_ms 兜 0）→ 投入事件总线；
4. 事件总线 worker（`events.py:76`）调用 `pipeline.handle_event`（`pipeline.py:157`）：再次走 `run_event_dispatcher`，调度员按 task-logs skill 指引用 `read_task_logs` 核实后汇报；回复落库（`pipeline.py:186`）→ 钉钉出站轮询 `_outbound_loop`（`dingtalk.py:605`）增量推送 sessionWebhook/群消息；
5. `[静默]` 开头的完成汇报不落库（`pipeline.py:183-185`）。

**兜底开关**：`AGENT_COMPLETION_EVENT_DRIVEN=0` 恢复旧模式（进程退出即由 `_bg` 调 `events.emit_task_completed` 投递，含 quota_delta）。hook 链路不可靠漏推时临时使用；两套机制不要同时开，否则重复汇报。派发体系自身异常（CLI 没跑起来、hook 不会推送的场景）无论哪种模式都投递失败事件，保证任务不无声消失。

### 2.2.1 旧链路存档（已被事件驱动替代）

- 旧：`_bg` 派发前采 quota 快照 → 子进程退出 → `events.emit_task_completed(summary, ...)`（`app/events.py:131`）投递 `TASK_COMPLETED`（含 output_tail 最后 3000 字符、quota_delta 增量）。现仅 `AGENT_COMPLETION_EVENT_DRIVEN=0` 时启用；
3. 事件总线 worker（`events.py:76`）调用 `pipeline.handle_event`（`pipeline.py:157`）：再次走 `run_event_dispatcher`，调度员按 task-logs skill 指引用 `read_task_logs` 核实后汇报；回复落库（`pipeline.py:186`）→ 钉钉出站轮询 `_outbound_loop`（`dingtalk.py:605`）增量推送 sessionWebhook/群消息；
4. `[静默]` 开头的完成汇报不落库（`pipeline.py:183-185`）。

### 2.4 外部事件推送（POST /api/events，2026-11-10 新增）

- 通用推送入口：`POST /api/events`（`app/server.py`）——字段 event_name / content（必填）、channel / type / source / timestamp / session_id / payload / metadata（可选）。接收即落 `event_logs` 表，再转内部 `events.Event` 进入事件总线（与 system 事件同一入口 `pipeline.handle_event`，无旁路）；event_name 为 task_completed / agent_completed 等 hook 约定名时自动映射为 task_completed（`AGENT_COMPLETION_EVENT_NAMES`）。
- 出队字段形态：`Event.payload` 为扁平 dict，恒定含 event_id / event_name / content / channel / source / timestamp / payload / metadata（后两者为调用方原始 dict，不二次嵌套）。
- 统一处理器（`app/pipeline.py` `handle_external_event`）：外部事件统一交调度员（LLM agent）判断是否播报（仅当调度员自己回复 [静默] 时不推送，否则落库由钉钉出站轮询推送）；agent 开关关闭 / LLM 未配置 / 调用失败时降级为纯文本播报 `_fallback_announce_external_event`（「【事件】名称 · 渠道 · 摘要 · 来源」），不静默丢弃。程序层不做信息过滤与去重（原 `EXTERNAL_EVENT_DEDUP_TTL_SECONDS` 去重窗口已移除，常量仅为兼容保留）。配置常量集中 `config.EXTERNAL_EVENT_*`：`EXTERNAL_EVENT_AGENT_HANDLED`（默认开，关闭回退纯文本）、`EXTERNAL_EVENT_SUMMARY_CHARS`。处理器任何异常只记日志，不影响总线消费。
- 说明页 `/docs/event-api`（`static/event-api.html`），查询 `GET /api/events`。

### 2.3 事件流图

```
用户消息 ──▶ tasks(pending) ──▶ worker ──▶ pipeline ──▶ 路由
                                              │  @前缀 ──▶ schedule_cli_agent(直连回执)
                                              └─ LLM ──▶ AgentScope ReAct ──▶ dispatch 工具
                                                                             │ 立即返回"已提交"
                                                            schedule_cli_agent(_bg 后台)
                                                                            ▼
                                                            run_cli_agent(CLI 子进程，更新台账)
                                                                            ▼ 完成
                                    agent hook ──▶ POST /api/events（event_name=agent_completed）
                                                                            ▼
                                    pipeline.handle_event ──▶ run_event_dispatcher ──▶ 汇报落库
                                                                            ▼
                                                            钉钉出站轮询推送 / Web 轮询展示
```

---

## 3. 工具清单及实现位置

全部在 `app/orchestrator.py`，于 `run_event_dispatcher`（:563-587）注册进 `Toolkit`，全部预批准（`PermissionDecision(ALLOW)`，:569-573——注释注明"无人值守调度器必须预批准，安全边界在 CLI agent 自身沙箱"）。

### 3.1 派发类（后台提交式）
| 工具名 | 定义 | 说明 |
|---|---|---|
| `run_codex` / `run_claude_code` / `run_codebuddy` | `_make_dispatch_tool`（:433） | 三个 agent 各一个工具，同一 `dispatch` 闭包（task / session_key / session_policy="queue"\|"restart"）；docstring 动态追加该 agent 当前已有命名会话清单（:459-473，防调度 LLM 对同一件事新造 key） |

### 3.2 读取类
| 工具名 | 定义 | 说明 |
|---|---|---|
| `read_chat_history` | `_make_chat_history_tool`（:278） | 本会话最近消息（limit≤50，keyword 过滤） |
| `read_task_logs` | `_make_task_logs_tool`（:478） | tasks + agent_runs 台账（limit≤20 或按 task_id） |
| `read_agent_profiles` | `_make_agent_profiles_tool`（:382） | 读 data/agent_profiles.md 摸底报告 |
| `read_memory` | `_make_memory_tools`（:261） | 读 data/memory.md |

### 3.3 输出/自进化类
| 工具名 | 定义 | 说明 |
|---|---|---|
| `send_file` | `_make_send_file_tool`（:514） | 本机文件 → 钉钉附件（`dingtalk.send_file_to_session`，媒体上传→file 消息；失败原因如实返回） |
| `write_memory` | `_make_memory_tools` | 整体覆写 memory.md |
| `read_agents_md` / `write_agents_md` / `write_skill` | `_make_self_evolution_tools`（:129） | 读写 AGENTS.md（即时生效）/ 建 data/skills/*.md |
| `self_evolve` / `restart_self` | `_make_program_evolution_tools`（:174） | 程序级自进化，见 §6 |

Skill（提示型，非工具）：`chat-history` / `task-logs` / `agent-capabilities`（内置 markdown，:303-352）、`dispatcher-self`（自我认知，:220）、`data/skills/*.md` 自建 skill 每次事件处理动态加载（`_build_skills`，:355-379）。

---

## 4. CLI agent 适配与 session 复用

### 4.1 适配层
- 命令模板在 `app/config.py:168` `AGENT_SPECS`：codex=`codex exec --sandbox workspace-write --skip-git-repo-check -C {workdir} -`（stdin_prompt），claude=`claude -p --output-format text --dangerously-skip-permissions`，codebuddy 同风格；每个 agent 带 `session.resume_argv`（codex 的 resume 是子命令，**flags 必须在 resume 之前**，:181-193 注释记录实测）、可选 `force_id_argv`（claude 的 `--session-id`）。
- 执行：`run_cli_agent`（`cli_agents.py:131`）——`asyncio.create_subprocess_exec` + `start_new_session=True`（独立进程组，停止时 `os.killpg` 连带孙进程，:33-38）；stdout 逐行读、每 2s 节流写 `agent_runs.output`（截断到 `OUTPUT_LIMIT_CHARS`）；超时 `CLI_TIMEOUT_SECONDS`（默认 600s）kill。
- 停止：`stop_cli_session`（:76）进程内注册表精确 kill + DB 中 running 且有 pid 的 run 按 pid killpg 跨进程兜底。
- 串行化：进程内 `asyncio.Lock` per cli_session（:21-30）；DB 侧 pid+status 兜底。
- prompt 包装：`compose_prompt`（:115）`<task>...</task>` + 固定"先自行探索、无法继续才【需要用户澄清】"提示（代码保证，不依赖 LLM 记得）。
- resume 降级：`looks_like_resume_failure`（`agent_sessions.py:106`，`_RESUME_FAIL_RE` 特征）→ 关闭旧 session、force_new 重跑一次（`cli_agents.py:308-318`，`_allow_fallback=False` 防递归）。

### 4.2 session 复用（`app/agent_sessions.py`）
- **session_key**：默认 `f"{agent}|{规范化路径}|{sha1(归一化主题)[:12]}"`（`make_session_key`:83）；显式命名 `{agent}|named|{name}`（:89）。
- **命中优先级**（`resolve_session`:132）：① 显式 key（dispatch 参数 > 任务文本 `[session_key:x]` 标记）→ ② 同 task_id 关联 → ③ 追加式表述（"继续/再改/调整一下…"，`_FOLLOWUP_RE`:28）→ ④ 摸底登记的历史 session（source='profile_scan'，按路径+主题）→ ⑤ 主题完全匹配。显式 key 未命中**不直接新建**，继续走 ②-⑤ 兜底（:155-157 注释：防 LLM 对同一件事起不同名字）。
- **queue/restart 策略**（`cli_agents.py:180-195`）：session 占用中时，queue=run 落 `queued` 状态排队等锁；restart=先 `stop_cli_session`（kill 旧执行、置 canceled、"用户变更内容，已停止"）再提交。
- **过期策略**：`status='closed'` 永不复用；active 且 `last_used_at` 超 `CLI_SESSION_REUSE_DAYS`（默认 7 天，0=永不过期）不再复用（`_fresh`:110）。
- **落库**：派发即 `record_usage`（`cli_agents.py:168-173`，不只结束时写，并发派发才能查到）；codex 等无 `--session-id` 的 CLI 在运行后从输出解析 session id 补写（:298-306）。

---

## 5. 数据层：SQLite 主要表（`app/db.py:25-137`，库 `data/agent_hub.sqlite3`）

| 表 | 关键字段 | 说明 |
|---|---|---|
| `messages` | id, session_id, role(user/assistant), agent_name(dispatcher/codex/…), content, created_at | 聊天消息（含调度员回复与汇报） |
| `tasks` | id(uuid hex PK), session_id, content, status(pending/running/retrying/done/failed/cancelled), attempts/max_attempts, message_id, reply_message_id, result, error, callback_url, created_at/started_at/finished_at, duration_ms | 任务台账 |
| `agent_runs` | id, session_id, message_id, agent_name, task, prompt(实际发 CLI 的完整输入), command, cwd, status(running/done/failed/timeout/canceled/queued), exit_code, output, error, **cli_session_id**, **session_reused**, **pid**（后三列幂等迁移补齐，db.py:140-141）, created_at/finished_at, duration_ms | 每次子进程执行的完整审计记录 |
| `agent_sessions` | id, agent, session_key(UNIQUE), cli_session_id, project_path, topic, status(active/closed), last_task_id, last_message_id, resume_count, meta(JSON 降级原因), created_at, last_used_at | CLI session 复用台账 |
| `attachments` | id, token(UNIQUE，/files/{token} 下载凭据), orig_name, mime, size, local_path, channel(web/dingtalk/api), direction(inbound/outbound), task_id, message_id, created_at | 附件 I/O 层 |
| `quota_snapshots` | id, glm_used_pct, glm_tool_pct, codex_primary_pct, codex_weekly_pct, raw(JSON), created_at | 用量快照，按 `QUOTA_RETENTION_DAYS` 定时清理 |

旧库升级用 `_ensure_column` 幂等补列（不影响数据与启动）。

---

## 6. 自进化三级机制

| 级别 | 工具 | 载体 | 生效方式 |
|---|---|---|---|
| 记忆级 | `write_agents_md` | `data/AGENTS.md`（`_AGENTS_MD_HEADER`:84 定义骨架） | 每次事件处理注入系统提示（`SYS_PROMPT` 的 `{agents_md}` 占位，orchestrator.py:589）——即时生效 |
| Skill 级 | `write_skill` | `data/skills/*.md`（名字校验 `[a-z0-9-]{2,40}`，:122） | `_build_skills` 每次事件处理 glob 加载——即时生效 |
| 程序级 | `self_evolve(goal, agent)` + `restart_self` | 委派 CLI agent 改本项目代码 | `self_evolve`（:177）自动附 `SELF_EVOLVE_BRIEF`（:148，项目结构+安全规则：只改相关代码/保持接口兼容/必跑 py_compile/不动 .env 与 data/）→ `schedule_cli_agent(cwd=项目根)`；完成后走完成钩子汇报；`restart_self`（:202）`sleep 2; kill 自身 pid`，pm2 `restart_delay=2000` 拉起 |

---

## 7. 配置、托管与日志

### 7.1 配置（`app/config.py`）
- 全部读 `.env`（`load_dotenv`）：调度 LLM（`LLM_PROVIDER`=openai_compatible/deepseek/dashscope、`LLM_API_KEY/BASE_URL/MODEL/TEMPERATURE`）；识图（`AGENT_HUB_VISION`、`VISION_MODEL/API_KEY/BASE_URL`、`VISION_MAX_IMAGES=4`、`VISION_MAX_IMAGE_MB=5`、`VISION_TIMEOUT_SECONDS=60`、`VISION_FALLBACK_CLI`）；钉钉（`DINGTALK_APP_KEY/SECRET/ROBOT_CODE`、`DINGTALK_ALLOWED_SENDERS`、`DINGTALK_AT_SENDER`）；路径（`AGENT_HUB_DATA_DIR/DB/WORKSPACE/MEMORY/AGENTS_MD/CUSTOM_SKILLS/UPLOAD_DIR/OUTBOX_DIR`）；队列（`TASK_WORKERS=2`、`TASK_MAX_ATTEMPTS=3`、`TASK_RETRY_BACKOFF_SECONDS=3`、`CLI_TIMEOUT_SECONDS=600`）；session（`AGENT_HUB_SESSION_RESUME=1`、`AGENT_HUB_SESSION_REUSE_DAYS=7`）。
- 运行时可变设置：`data/settings.json`（`app/settings.py`，优先级 settings.json > .env > 默认），Web `/settings` 页保存即时覆盖 config 模块全局值，secret 字段保存后回显脱敏（`public_view`:199）。

### 7.2 托管（pm2）
- `ecosystem.config.cjs`：name=agent-hub，interpreter=.venv/bin/python，script=run.py，`restart_delay=2000`（restart_self 语义），env 清空代理变量，日志 `logs/agent-hub.out.log` / `logs/agent-hub.err.log`。
- systemd 单元 `pm2-volsifly` 已 enabled（开机自启）；旧托管 `scripts/serve.sh` 已停用（`serve.sh.disabled_by_pm2_migration`）。
- 注意：**源码改动需 pm2 重启才生效**（自进化改动靠 restart_self，外部改动靠调度员例行重启）。

---

## 8. 已知限制 / 待改进点（从代码可见）

1. **调度 LLM 单点、无降级重试**：`run_event_dispatcher`（orchestrator.py:551）每次新建 Agent/模型，若 LLM API 失败异常会上抛到 `_execute` 触发整任务重试——用户消息会被重跑而不是只重试 LLM 调用；且未配置 LLM 时只能 `@前缀` 直连（pipeline.py:137-139）。
2. **工具全量预批准（ALLOW）**：orchestrator.py:569/583 对所有工具 `PermissionBehavior.ALLOW`，注释承认"安全边界在 CLI agent 沙箱"；`write_agents_md`/`write_skill`/`send_file`（任意本机路径可外发）均无二次确认，调度 LLM 被注入时可改自身记忆/外发文件。
3. **agent_runs 状态语义有重叠**：DDL 注释写 `running|done|failed|timeout`（db.py:47），实际还有 `queued/canceled`；僵尸 running 记录曾有对账缺口（此前 RCA 已记录，靠重启恢复逻辑兜底 task_queue.py:72-80）。
4. **emit 在队列模式下是降级实现**：task_queue.py:157-165 只处理 3 种事件，`run_output` 等进度事件丢弃（无 SSE/WebSocket 实时流），前端只能靠轮询。
5. **`_execute` 的重试会重跑整个用户消息**：`attempts < max_attempts` 时重新 `handle_user_message`（task_queue.py:168），同一条用户消息可能产生多条 messages 落库（重试期间重复回复风险）。
6. **杂项**：`app/orchestrator.py.bak` 备份文件留在包目录内；`_seen_msg_ids` 去重只在内存（dingtalk.py:194-195、:352，重启后钉钉重推可能重复处理）；`VISION_FALLBACK_CLI` 默认空（.env 实配「待确认」）。

---

*抽查锚点：`run_event_dispatcher`=app/orchestrator.py:551；`create_task`=app/task_queue.py:29；`ingest_message`=app/dingtalk.py:360；`resolve_session`=app/agent_sessions.py:132；`AGENT_SPECS`=app/config.py:168；六表 DDL=app/db.py:25-137。*
