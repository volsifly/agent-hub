# 小满 Go 重构计划（xiaoman-go）

> 状态：**阶段 1~5 全部完成并通过冒烟**（2026-11-13，详见 [PROGRESS.md](PROGRESS.md)）。
> Python 版继续由 pm2 托管，两版并行灰度；Go 版监听独立端口，切流靠改端口/反代。
> 选型已确认：LLM 编排用 **cloudwego/eino**（替代 agentscope），钉钉接入用官方
> dingtalk-stream-sdk-go；微信 ilink 协议逐段移植；调度器用内置秒级扫描（等价 Python 降级实现）。

## 0. 阶段 1 冒烟结果（2026-11-13）

| 项 | 结果 |
|---|---|
| 编译/vet/gofmt | ✅ 通过（eino v0.9.23 + eino-ext openai v0.1.13 + modernc sqlite，锁 go.mod） |
| HTTP 契约 | ✅ /api/health /api/agents /api/history /api/messages /api/tasks(POST/GET/detail/unfinished) /api/events(POST 校验+落库+总线 / GET) /api/files /files/{token} |
| SSE | ✅ `id: N\ndata: <json>\n\n` + 15s `: ping` 心跳，与 Python 版逐字节一致 |
| 事件链路 | ✅ event_logs 落库 → 总线 → 调度员 → assistant 落库；400 校验与 Python 版文案一致 |
| LLM 链路 | ✅ provider=deepseek 映射官方端点，任务 pending→done 1.4s，回复落库 |
| 降级链路 | ✅ LLM 未配置时任务回执兜底（对应 EXTERNAL_EVENT_FALLBACK_ANNOUNCE 语义） |
| **内存** | **Go 版 26~31MB vs Python 版 2281MB（≈75×）** |
| 暂缺（按计划在后续阶段） | CLI 派发/session 复用/熔断（阶段2）、附件上传（阶段2）、钉钉/微信（阶段4） |


## 1. 目标与非目标

**目标**
- 内存：从 Python 版的 2GB+ 降到 100MB 量级；单静态二进制部署（systemd 替代 pm2+venv）
- 行为对齐：对外 API / SSE 协议 / DB schema 与 Python 版一致，灰度期可随时切回

**非目标（明确不做）**
- 不重写 Web 前端（`static/` 原样复用）
- 不追求逐行翻译：以「契约对齐」为准（API 出入参、SSE 帧格式、DB 表结构、提示词语义）

## 2. 技术选型

| 关注点 | 选型 | 说明 |
|---|---|---|
| LLM 编排 | `github.com/cloudwego/eino` | `flow/agent/react.NewAgent` 即 ReAct 循环；`MessageModifier` 注入系统提示（对应 agentscope 的 AgentState.context 注入） |
| 模型接入 | `eino-ext/components/model/openai` | OpenAI 兼容端点，GLM/DeepSeek/火山方舟通吃（对应 `LLM_BASE_URL/LLM_API_KEY/LLM_MODEL`） |
| 工具 | `eino/components/tool/utils.InferTool` | 按函数签名反射生成 JSON Schema（对应 orchestrator 的 `_TOOL_DOC`） |
| SQLite | `modernc.org/sqlite` | 纯 Go 免 CGO；schema 与 Python 版完全一致，**共用同一 DDL** |
| .env | `github.com/joho/godotenv` | 直接复用现有 `.env`，零迁移 |
| 钉钉 | `github.com/open-dingtalk/dingtalk-stream-sdk-go` | 官方 Stream 模式 SDK；webhook/oToMessages 为普通 REST 调用 |
| 定时任务 | `robfig/cron/v3`（阶段 2） | 对应 scheduler.py（APScheduler） |

## 3. 目录结构

```
xiaoman-go/
├── cmd/xiaoman/main.go          # 启动入口（横幅/信号处理，对应 run.py）
└── internal/
    ├── config/config.go         # .env + 环境变量（对应 app/config.py）
    ├── db/db.go                 # sqlite + schema + messages 读写（对应 app/db.py 子集）
    ├── events/bus.go            # 事件总线：channel + 单 worker（对应 app/events.py）
    ├── dispatcher/dispatcher.go # eino ReAct 调度员 + read_chat_history 工具（对应 orchestrator/dispatcher_memory）
    └── server/                  # HTTP 路由 + SSE + 静态托管（对应 app/server.py）
        ├── server.go
        └── sse.go
```

## 4. 模块映射（文件级）

| Python（行数） | Go | 阶段 | 说明 |
|---|---|---|---|
| run.py / server.py (671) | cmd/xiaoman + internal/server | 1 | 路由 1:1，SSE 帧格式逐字节对齐 |
| events.py | internal/events | 1 | Go channel 替代 asyncio.Queue |
| dispatcher_memory.py + orchestrator 的记忆/系统提示部分 | internal/dispatcher | 1 | 记忆仍走 messages 表预加载（`_MEMORIES` 进程内复用语义保留） |
| db.py (966) | internal/db | 1-2 | 先 messages/tasks/event_logs，再全表 |
| task_queue.py + pipeline.py | internal/taskqueue + internal/pipeline | 2 | 语义对齐：attempts/重试/backoff/回调 |
| cli_agents.py (985) + cli_breaker + cli_processes | internal/cliagent | 2 | os/exec spawn；session 复用/熔断逐条移植 |
| scheduler.py (680) | internal/scheduler | 2 | cron 轮询 + run_logs 落库 |
| vision.py | internal/vision | 3 | OpenAI 兼容多模态，httpx→net/http |
| acp_runner.py | internal/acp | 3 | stdio JSON-RPC（initialize/session/load/prompt） |
| dingtalk.py (1137) | internal/dingtalk | 4 | Stream 模式用官方 SDK；webhook 降级链照抄 |
| wechat.py + wechat_ilink.py (1825) | internal/wechat + ilink | 4 | 协议照抄移植；AES-128-ECB 需手动分块；灰度最长 |
| admin.py / quota.py / settings.py / workspaces.py | internal/admin 等 | 5 | 管理面板与额度守护 |

## 5. 关键契约（灰度比对清单）

- `GET /api/stream`（SSE）：`id: <message_id>\n` + `data: <json>\n\n`，15s 心跳注释 `: ping`
- `POST /api/events`：`{event_type?, event_name, channel?, source?, content, session_id?, timestamp?}` → 202
- `POST /api/tasks`：`{content, agent?, session_id?}` → 202 `{task_id}`；任务状态机 `pending|running|retrying|done|failed|cancelled`
- `GET /api/history` / `GET /api/messages`：messages 表行 + attachments 数组
- DB：同一份 DDL（messages/agent_runs/attachments/tasks/agent_sessions/quota_snapshots/event_logs/scheduled_jobs…），时间格式 `2006-01-02T15:04:05`（对应 Python `isoformat(timespec="seconds")`）
- 记忆注入格式：`[时间 | 渠道] 角色: 内容`，保留最近 `HISTORY_AUTO_CONTEXT_MAX_MESSAGES`(默认30) 条
- 系统提示组装顺序：memory.md → AGENTS.md → 自建 skills → 最近历史（关闭自动记忆时走 HISTORY_INJECTION 回退路径）

## 6. 阶段与验收

| 阶段 | 内容 | 验收标准 |
|---|---|---|
| 1（当前） | HTTP+SSE+db+eino 调度员，Web 渠道可对话 | 与 Python 版并跑：同输入两边回复语义一致；SSE 前端无改造可用 |
| 2 | task_queue + cli_agents（codex/claude/codebuddy spawn + session 复用 + 熔断）+ scheduler | 真实 CLI 任务派发/复用/熔断行为与 Python 版一致 |
| 3 | vision + acp（opcnode） | 图片识图注入、OpenCode ACP 派发可用 |
| 4 | dingtalk（Stream SDK）→ wechat ilink | 钉钉灰度 3 天 → 微信灰度 1 周（context_token 配额策略逐条比对） |
| 5 | admin/quota/settings/workspaces + systemd 单元 | 面板功能齐全；pm2 下线，Python 版归档 |

**回滚**：任一阶段出问题，pm2 重启 Python 版即可（两版共用 DB 文件时注意：灰度期 Go 版建议连 `data/agent_hub.sqlite3` 同一文件只读+写 messages，或复制副本比对；切换期才独占写）。

## 7. 风险清单

1. **提示词对齐**：orchestrator 里系统提示/工具文档是行为核心，移植时逐段比对（已有 `_MEMORY_HEADER`/`_AGENTS_MD_HEADER`/`_TOOL_DOC`）
2. **微信 ilink**：逆向协议，Go 版必须并行观察 ≥1 周；context_token 配额/退避策略（`WECHAT_SEND_BACKOFF_SCHEDULE_S` 等）逐条移植
3. **SQLite 并发**：Go 侧用单写连接 + busy_timeout，与 Python 版共存期间避免锁冲突
4. **eino 版本演进快**：锁 go.mod 版本，升级走独立 PR
