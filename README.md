# 小满（Xiaoman）Go 版

<img src="assets/xiaoman.jpg" alt="小满，CLI Agent 调度员的形象" width="160">

小满是一套以事件驱动调度员为核心的 CLI agent 调度系统。仓库当前只保留 **Go 实现**（`xiaoman-go/`），采用单二进制部署；SQLite 保存调度与执行台账，记忆、技能、记事本等以 `data/` 下的可读文件保存。

调度员自己不执行编码任务，而是把用户需求**后台提交**给本机 CLI agent（`codex` / `claude` / `codebuddy` / `opcnode` / `omp` / `pi` / `antigravity`）执行，通过 agent 主动上报 / hook 事件接收完成回调、落库并向用户汇报。

## 核心能力

- **事件驱动，全渠道共享会话**：网页、钉钉、微信、邮件、定时任务和外部 HTTP 事件都进入同一事件链路，共用同一个会话上下文；回复落库后经网页 SSE 与已绑定的钉钉 / 微信会话推送。
- **后台提交式派发**：`run_codex` 等工具调用后立即返回，CLI 在后台执行；完成后由任务完成事件再次唤起调度员汇报，不阻塞对话。
- **多 agent 接入**：Codex 支持常驻 App Server 或一次性 `exec`；`opcnode` / `omp` / `antigravity` 经 ACP（stdio JSON-RPC）接入；`pi` 为直接 CLI 接入；`claude` / `codebuddy` 为 CLI 子进程。
- **CLI session 复用**：同一事项的多轮调整自动续接上次 session；支持 `session_key` 显式归组、`session_id` 续接已知（含外部）会话；同一 session 默认排队串行，`session_policy=restart` 可停止旧执行后重做。
- **工作区台账**：`workspaces` 表登记候选运行目录（名称、绝对路径、用途、常用 agent、最近任务、任务说明）；调度员据此选目录并在派发前读取约束，管理页提供增删改查与异步摘要刷新。
- **小满记事本**：以 `topic_key` 为单位，把每个事项的结果总结持续追加到 `data/notebook/<topic_key>.md`；支持归档 / 恢复、网页「记事本」页签回溯。
- **定时任务**：支持 cron 与固定间隔，任务类型分 `command`（直接跑 shell）和 `agent`（把 payload 作为用户消息交给调度员）；重启后自动恢复启用中的任务。
- **三级自我进化**：记忆级（`AGENTS.md`）→ Skill 级（`data/skills/`）→ 程序级（`self_evolve` 委派 CLI 修改自身代码，`restart_self` 重启生效）。
- **附件与看图**：消息附件落盘后把本地路径写入任务说明；`attach_file` 把本机文件挂到本次回复（全渠道），`send_file` 只直发钉钉；微信 / 钉钉图片默认以 data URL 内联给主模型识别，也可配置独立视觉模型。
- **Agent 能力摸底**：启动即采集，之后按 `AGENT_PROFILE_SURVEY_HOURS`（默认 24 小时）探测各 CLI 的版本 / 模型 / MCP / Skills / 会话能力，写入 `data/agent_profiles.md`，供 `read_agent_profiles` 查询。
- **可靠性与审计**：每次 CLI 执行都有命令、工作目录、输出、退出码和耗时台账；任务队列支持重试与重启恢复；CLI 快速失败熔断、Codex 额度预检、启动对账用于兜底残留执行。

## 架构与数据流

```text
浏览器聊天页 / 钉钉 / 微信 / 邮件 / 定时任务 / 外部事件
   │ POST /api/tasks（用户消息）或 POST /api/events（事件）
   ▼
Go HTTP Server（internal/server）── SSE /api/stream ──▶ 前端实时刷新
   ▼
任务队列（internal/taskqueue）──▶ SQLite.tasks
   ▼
事件处理管线（internal/pipeline）
   ├─ 停止指令 / @agent 前缀：确定性处理（不经 LLM）
   └─ 无前缀 + 已配置 LLM：ReAct 调度员（internal/dispatcher）选工具
   ▼
后台派发器（internal/cliagent）
   ├─ codex：App Server 常驻 JSON-RPC，失败回退一次性 exec
   ├─ opcnode / omp / antigravity：xiaoman acp 子命令（ACP 协议）
   ├─ pi：pi --print 直接 CLI
   └─ claude / codebuddy：CLI 子进程
   ▼
hook-runner 守护进程 ──▶ 日志 / 退出码 / 心跳 / 结果侧车（对账兜底）
agent 侧主动上报 ──▶ POST /api/events ──▶ 完成事件 → 调度员汇报
```

定时任务由 `internal/scheduler` 独立驱动：`command` 直接执行并记录 stdout/stderr，`agent` 包装成「来源: scheduled」的用户消息注入任务队列。调度时区统一为 `Asia/Shanghai`。

完成回报以 agent / 适配器主动 POST 为准：Codex App Server 在回合结束直接上报；CodeBuddy 走自身完成 hook 脚本；`pi` 由 `extensions/pi-xiaoman-report.ts`（派发时自动同步到 `~/.pi/agent/extensions/`，内容变更时清理 jiti 缓存）在会话结束上报真实 stopReason；`opcnode` / `omp` / `antigravity` 由 ACP 适配器在拿到 `stopReason` 后上报并写结果侧车。无自报载体的 CLI（如 `claude`、Codex 回退 `exec`）由 hook-runner 代发。hook-runner 同时负责进程守护、日志落盘、心跳与侧车，并用于兜底对账，不再单凭退出码判定完成。

## 快速开始

要求 Go 1.26+。

```bash
# 构建二进制
cd xiaoman-go
go build -o bin/xiaoman ./cmd/xiaoman
cd ..

# 如已有 .env 请直接修改；仅在首次配置时复制模板
cp -n .env.example .env

# 启动（默认读取仓库根目录 .env 与 data/）
./xiaoman-go/bin/xiaoman
```

默认监听地址为 `AGENT_HUB_HOST:AGENT_HUB_PORT`（默认 `192.168.27.4:8058`）。显式绑定内网地址时，服务会额外监听 `127.0.0.1:<PORT>`，便于本机访问管理页。开发验证可用：

```bash
AGENT_HUB_ENV_FILE=/dev/null \
AGENT_HUB_DATA_DIR=/tmp/xiaoman-data \
AGENT_HUB_DB=/tmp/xiaoman-data/agent_hub.sqlite3 \
AGENT_HUB_HOST=127.0.0.1 \
AGENT_HUB_PORT=18058 \
./xiaoman-go/bin/xiaoman
```

页面入口：

```text
http://127.0.0.1:8058/          聊天页（问答 / 记事本 / 管理切换）
http://127.0.0.1:8058/notebook  小满记事本
http://127.0.0.1:8058/admin     管理页（概览、Agent 管理、设置、任务、工作区、定时任务、运行日志、Skills、记忆、渠道、事件接口）
```

`/event-api.html` 保留为兼容跳转页，事件接口说明已并入管理页「事件接口」标签；接口契约见 `docs/event-api.md`。

## 使用方式

| 输入 | 行为 |
|---|---|
| `@codex 分析这个目录的代码结构并画一张模块图` | 直连派发 Codex |
| `@codebuddy 在 workspace 写个输出当前时间的脚本并运行` | 直连派发 CodeBuddy |
| `@opcnode 把这个函数重构成更可测的写法` | 派发 OpenCode（ACP） |
| `@omp 检查这个仓库的构建状态` | 派发 OMP（ACP，默认模型不占 GLM 套餐） |
| `@pi 修一下这个 Python 脚本的报错` | 派发 pi CLI（默认 GLM Coding Plan） |
| `@antigravity 实现这个小功能` | 派发 Antigravity（ACP，额度走 Google/Gemini 账号） |
| `@acp 继续刚才的编码任务` | 派发给 `ACP_DEFAULT_AGENT` 指定的默认 ACP agent（默认 `omp`） |
| `让 codex 写个 hello world 脚本` | 已配置调度 LLM 时，由 ReAct 自动选择工具 |
| `停止` / `取消` / `stop` | 不经 LLM，立即取消本会话全部在途任务并停止对应 CLI 执行（可用 `AGENT_HUB_STOP_COMMANDS` 扩展） |

`@opencode` 与 `@opcnode` 同义。`@claude` 默认关闭（`AgentEnabled` 默认不启用 claude），需在管理页「Agent 管理」或运行时设置中开启；`@mock` 仅在 `MOCK_AGENT=1` 时可用。CLI 默认在 `agent_workspace/<session>/` 内执行，产出文件按会话隔离；任务说明里带可写的绝对路径（或命中白名单项目根）时优先切换到该目录。输出实时写 run 日志并落库。

## 派发工具

调度员按配置的 agent 注册对应工具，参数统一为 `task`（自包含任务说明）、`session_key`、`session_id`、`session_policy`，ACP / pi 工具额外支持 `model`（`provider/model`，留空用默认）。`session_id` 支持唯一前缀解析：台账/通知里常见的 8 位短 id 会回溯成完整 id，歧义时拒绝派发；工具说明会附上该 agent 现有的命名会话，避免同一事项另起 `session_key`。

| 工具 | Agent | 接入方式 | 默认模型 / 额度 |
|---|---|---|---|
| `run_codex` | Codex CLI | App Server 常驻或一次性 `exec` | Codex 自身配置 |
| `run_claude_code` | Claude Code | CLI 子进程 | 默认关闭 |
| `run_codebuddy` | CodeBuddy | CLI 子进程 | CodeBuddy 自身配置 |
| `run_opcnode` | OpenCode | ACP（`xiaoman acp`） | OpenCode 默认，可用 `AGENT_HUB_OPENCODE_MODEL` 覆盖 |
| `run_omp` | OMP | ACP（spawn `omp acp`） | `deepseek/deepseek-flash`，不占 GLM 套餐 |
| `run_pi` | pi coding agent | 直接 CLI（`pi --print --mode text`） | `zai-coding-cn/glm-5.3-flash`（GLM Coding Plan） |
| `run_antigravity` | Google Antigravity | ACP（spawn `agy acp`） | 跟随 agy 本机 `settings.json`，额度走 Google/Gemini 账号 |

## 工作区台账

`workspaces` 表（SQLite）登记候选运行目录：名称、绝对路径、用途、常用 agent、最近任务，以及任务说明（`task_desc`）。台账摘要（含任务说明摘要）每轮按预算注入调度员系统提示，超出预算时提示改用工具查询。

- `list_workspaces` / `find_workspace`：列出或按名称、路径、用途搜索工作区，附带任务说明前 300 字摘要。
- `upsert_workspace`：按名称建档或更新（路径必须是磁盘上存在的绝对目录）；`touch_workspace`：任务结束后更新最近任务。
- `read_workspace_task` / `update_workspace_task`：读写任务说明全文（读取单次 20KB 截断，写入上限 512KB）。
- 管理页「工作区」标签提供增删改查、目录浏览选择与「更新摘要」（异步派发只读 agent 生成摘要，接口在 `/admin/api/workspaces`）；`memory.md` 的「## 工作区台账」章节在启动时幂等同步进表，且不覆盖 `task_desc`。
- 任务说明存 `task_desc` 字段，不再使用目录内 `TASK.md`。调度员选中工作区后把路径写进任务说明；派发器的 `ResolveCwd` 优先采用任务文本中的可写绝对路径（或白名单项目根），否则回退 `agent_workspace/<session>/`。

## 小满记事本

记事本 v2 使用**纯 markdown 文件存储**，不再写入 SQLite：

```text
data/notebook/<topic_key>.md        # 每个主题一个文件
data/notebook/archive/<topic_key>.md  # 归档区
```

文件结构为 `# 标题` + 多条 `## YYYY-MM-DD HH:MM` 时间戳段，每段是一条结果总结。归档即把文件移入 `archive/` 子目录，恢复即移回；归档主题继续追加时仍写回归档区，不会自动取消归档。

调度员工具：

- `notebook_write(topic_key, title?, summary)`：新事项自动建档；派发、进展、完成/失败、中断/恢复时追加结果总结。同一事项必须始终用同一个 `topic_key`。
- `notebook_list(keyword?, limit?, archived?)`：按更新时间倒序列出主题、最新结论与文件路径。

归档 / 恢复 / 删除主题没有调度员工具，通过下列 HTTP 接口或网页「记事本」操作。

HTTP 接口：

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/api/notebook/entry` | 追加一条结果总结（`topic_key` 不存在则自动建档） |
| `GET` | `/api/notebook/topics` | 主题列表，支持 `keyword`、`limit`、`archived=true` |
| `GET` | `/api/notebook/topic?key=` | 单主题 markdown 原文（归档主题也可读） |
| `POST` | `/api/notebook/topic` | 更新主题标题（`status` 兼容接受但忽略） |
| `POST` | `/api/notebook/topic/archive` | 归档主题 |
| `POST` | `/api/notebook/topic/restore` | 恢复主题 |
| `DELETE` | `/api/notebook/topic?key=` | 删除主题文件 |

旧 `notebook_topics` / `notebook_entries` 表仅作只读存档保留。网页主界面「记事本」页签内嵌 `/notebook`，首次切入才加载。

## 定时任务

调度员工具：`schedule_create` / `schedule_list` / `schedule_update` / `schedule_delete` / `schedule_run_now` / `schedule_logs`。管理页「定时任务」标签提供同样的增删改查与执行历史查看（`/admin/api/schedules`）。

- 触发规则：5 段 cron（如 `0 9 * * 1-5`，支持 `*` / `/` / `,` / `-` 基础语法，周字段接受 `0-7` 与 `mon-sun`）或固定间隔（`interval:300`，也接受 `5m` / `1h`），最短 10 秒。
- `command`：执行一条 shell 命令，记录 stdout/stderr/退出码/耗时，超时强杀（默认 300 秒）。
- `agent`：把 payload 包装为一条用户消息事件交给调度员；payload 里的 `@agent` 前缀同样走确定性直连。
- 持久化在 `scheduled_jobs` / `scheduled_job_runs`，服务重启后自动重新注册 `enabled=1` 的任务。

## 自我进化（三级递进）

1. **记忆级**：`data/AGENTS.md` 默认注入系统提示，用 `write_agents_md` 整体覆写，即时生效；`data/memory.md` 通过 `read_memory` / `write_memory` 维护长期偏好与经验。
2. **Skill 级**：用 `write_skill(name, markdown)` 在 `data/skills/` 下创建或更新技能，下一次事件处理即加载。
3. **程序级**：用 `self_evolve(goal, agent)` 把进化目标委派给 `codex` / `codebuddy` / `opcnode` 修改本项目代码（附项目简报与安全规则，要求自验 `go build ./...`、`go vet ./...`）；完成后用 `restart_self` 重启服务生效。`restart_self` 依赖进程托管方拉起，并在 10 秒后自检，状态见 `data/restart_state.json` 与 `logs/restart_check.log`。

调度员不直接读写程序源码；程序级改动由 CLI agent 完成并汇报。

## 邮件

邮件能力统一由外部 CLI 工具 **go-mail-tool**（`mailtool`）提供，小满不再自建 IMAP/SMTP 栈。调度员工具 `mail_fetch` / `mail_list` / `mail_read` / `mail_send` / `mail_search` 封装 `mailtool` 命令；二进制路径可用 `MAILTOOL_BIN` 覆盖。

自动收取由 `mailtool serve` 常驻轮询，把一轮新邮件聚合成一条 `new_mail_batch` 事件 POST 到 `/api/events`，复用既有事件与汇报链路。账户配置在 `~/.go-mail-tool/config.json`，不属于本仓库。

## 配置说明

配置读取优先级：`data/settings.json` > 环境变量 > `.env` > Go 代码默认值。常用项：

| 变量 | 说明 |
|---|---|
| `LLM_PROVIDER` / `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL` | 调度 LLM；留空时仍可用 `@agent` 前缀直连 |
| `AGENT_HUB_HOST` / `AGENT_HUB_PORT` | HTTP 监听地址，默认 `192.168.27.4:8058` |
| `AGENT_HUB_DATA_DIR` / `AGENT_HUB_DB` | 数据目录与 SQLite 路径，默认 `data` / `data/agent_hub.sqlite3` |
| `AGENT_HUB_STATIC_DIR` | 静态页目录，默认 `static` |
| `AGENT_HUB_MEMORY` / `AGENT_HUB_AGENTS_MD` | 长期记忆与核心记忆，默认 `data/memory.md` / `data/AGENTS.md` |
| `AGENT_HUB_CUSTOM_SKILLS` | 自定义技能目录，默认 `data/skills` |
| `AGENT_HUB_NOTEBOOK_DIR` | 记事本目录，默认 `data/notebook` |
| `AGENT_HUB_SETTINGS` | 运行时设置路径，默认 `data/settings.json`（优先级最高） |
| `AGENT_HUB_WORKSPACE` | CLI 工作区根目录，默认 `agent_workspace` |
| `AGENT_HUB_MAX_UPLOAD_MB` | 上传大小上限，默认 20MB |
| `MOCK_AGENT` | `1` 启用 mock agent |
| `CLI_TIMEOUT_SECONDS` | CLI 执行超时，默认 600 秒 |
| `TASK_WORKERS` / `TASK_MAX_ATTEMPTS` / `TASK_RETRY_BACKOFF_SECONDS` | 任务 worker 数、最大尝试次数、重试退避 |
| `ACP_DEFAULT_AGENT` | 默认 ACP agent：`omp`（默认）或 `opencode` |
| `AGENT_HUB_OPENCODE_MODEL` / `AGENT_HUB_OMP_MODEL` / `AGENT_HUB_PI_MODEL` / `AGENT_HUB_ANTIGRAVITY_MODEL` | 各 agent 默认模型覆盖 |
| `AGENT_HUB_CODEX_MODE` | `appserver`（默认）或 `exec` |
| `AGENT_HUB_CODEX_APPROVAL` / `AGENT_HUB_CODEX_SANDBOX` | Codex 审批策略（`whitelist` / `allow_all` / `deny_all`）与沙箱 |
| `AGENT_HUB_CODEX_MAX_CONCURRENT` | Codex App Server 最大并发，默认 4 |
| `CHAT_VISION_ENABLED` / `VISION_*` | 主模型看图开关与可选独立视觉模型 |
| `AGENT_PROFILE_SURVEY_HOURS` | Agent 能力摸底间隔（小时），默认 24 |
| `CODEX_WEEKLY_BLOCK_REMAINING_PCT` | Codex 7 天窗口剩余低于该百分比时拒绝派发，默认 5 |
| `AGENT_HUB_ADMIN_TOKEN` | 管理页访问令牌（`X-Admin-Token` 头或 `?token=`） |
| `AGENT_HUB_STOP_COMMANDS` | 停止指令列表（逗号分隔），默认 `停,停止,停下,停下来,stop,取消,别做了,中断` |
| `MAILTOOL_BIN` | 外部邮件 CLI 路径 |

基础模板见 `.env.example`。

## pm2 部署

仓库提供 Go 版 pm2 配置模板：`ecosystem.go.config.cjs`。

```bash
pm2 start ecosystem.go.config.cjs
pm2 save
```

不要重启或停止当前生产进程时，请由服务负责人执行变更。日志位于 `logs/agent-hub-go.*.log`。

## 测试

```bash
cd xiaoman-go
go build ./...
go vet ./...
go test ./...
```

## 本地 mock agent

设置 `MOCK_AGENT=1` 后，调度器会额外启用 `@mock` agent。mock 已内嵌为 Go 子命令：

```bash
MOCK_AGENT=1 ./xiaoman-go/bin/xiaoman
# 或直接验证子命令
echo '写一个测试文件' | ./xiaoman-go/bin/xiaoman mock-agent --session-id 11111111-2222-3333-4444-555555555555
```

## 目录结构

```text
agent-hub/
├── xiaoman-go/
│   ├── cmd/xiaoman/          # 服务入口与 hook-runner / restart-check / acp / mock-agent 子命令
│   ├── internal/server/      # HTTP、SSE、管理页、记事本 API、静态托管
│   ├── internal/pipeline/    # 事件处理、@前缀路由、完成汇报
│   ├── internal/dispatcher/  # ReAct 调度员、系统提示与工具集
│   ├── internal/cliagent/    # CLI 派发、排队、session 复用、执行台账
│   ├── internal/agentsessions/ # CLI session 复用表与短前缀解析
│   ├── internal/agentprofiles/ # agent 能力摸底、历史 session 同步与 data/agent_profiles.md
│   ├── internal/hookrunner/  # CLI 进程守护、日志/心跳/结果侧车与兜底对账
│   ├── internal/taskqueue/   # 异步任务队列、重试、重启恢复
│   ├── internal/scheduler/   # 定时任务（cron / interval）
│   ├── internal/events/      # 事件总线与事件文本描述
│   ├── internal/notebook/    # 记事本 markdown 存储与归档
│   ├── internal/vision/      # 图片理解与主模型内联
│   ├── internal/outputclean/ # 完成汇报的输出节选清洗
│   ├── internal/quota/       # 用量快照；quotaguard 派发前预检
│   ├── internal/codexapp/    # Codex App Server 接入
│   ├── internal/acp/         # ACP 客户端（opcnode / omp / antigravity）与完成上报
│   ├── internal/db/          # SQLite schema、工作区台账与查询
│   ├── internal/settings/    # settings.json 运行时覆盖
│   └── internal/config/      # .env / agent 规格
├── static/                   # 聊天页、管理页、记事本页、事件接口跳转页
├── extensions/               # pi 会话结束主动上报小满的扩展
├── docs/                     # 事件接口、邮件等说明
├── data/                     # SQLite、memory.md、AGENTS.md、skills、notebook、media、task_runs
└── assets/                   # 项目形象资源
```

## 安全说明

- 服务默认面向内网，不要直接暴露公网。
- LLM API key、钉钉 / 微信凭据只放在 `.env` 或运行时设置中；`.env` 已被 `.gitignore` 排除。
- CLI 默认在 `agent_workspace/<session>/` 中工作；任务说明指定可写的绝对路径（或命中白名单项目根）时会切换到该目录。Codex 默认 `workspace-write` 沙箱与白名单审批。
- 管理页可通过 `AGENT_HUB_ADMIN_TOKEN` 启用访问令牌。
- 附件发送单文件上限 20MB；记事本与记忆是可读明文文件，注意数据目录权限。
