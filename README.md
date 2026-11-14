# 小满（Xiaoman）

<img src="assets/xiaoman.jpg" alt="小满，CLI Agent 调度员的形象" width="160">

小满是一套以事件驱动的调度员「小满」为核心的 CLI agent 调度系统。

一个实验项目：在网页对话框里提需求，**调度 agent（dispatcher）自己不干活**，而是把任务派发给本机的
CLI coding agent（`codex` / `claude` / `codebuddy` / `opcnode`（OpenCode，经 ACP 协议））执行，实时接收它们的输出回调，落库后汇报结果。

核心设计约定：

- **SQLite 是唯一事实源**：用户消息先落库，再从 DB 取最近记录作为调度上下文
- **调度 agent 无连续对话能力**：每次请求新建一个 AgentScope `Agent` 实例，用 DB 历史播种临时记忆，用完即弃
- **任务说明自包含**：派发给 CLI 的是调度 LLM 消化后写成的任务说明（背景/目标/验收标准/路径），**不把聊天记录原文丢给 CLI**
- **session 匹配**：任务记录自己的 session 且同线程复用（当前为固定 `default` 单线程，前端不再随机开新对话），钩子回传的回复一定写回任务所属 session
- **调度员记忆**：`data/memory.md`——调度员通过 `read_memory` / `write_memory` 工具维护长期记忆（用户偏好、项目路径、决定、坑）
- **上下文按需读取**：最近聊天记录**不自动注入**调度器；调度员通过 `read_chat_history(limit, keyword)` 工具自行判断是否需要此前对话（配套 chat-history skill 指引判断时机）
- **Agent 摸底**：后台定时（默认按天，`AGENT_PROFILE_SURVEY_HOURS=168` 即按周）采集各 CLI agent 的版本/MCP/Skills/Session/额度线索到 `data/agent_profiles.md`，调度员通过 `read_agent_profiles` 工具查阅
- **事件驱动调度员**：用户消息、任务完成钩子、邮件（预留）、系统事件都是输入事件；调度员判断要不要回复用户，回复即输出事件，`[静默]` 开头则不打扰。派发为**后台提交式**：提交即回执，CLI 完成钩子再触发汇报（两段式）
- **三级自我进化**：① AGENTS.md 核心记忆默认注入（`write_agents_md` 自改，即时生效）；② 自定义 skill（`write_skill`，`data/skills/*.md` 即时加载）；③ 程序级 `self_evolve`——把进化目标**委派给 CLI agent**（自动附项目简报与安全规则，改完自验语法），`restart_self` 重启生效（serve.sh 为监督进程，退出自动拉起）
- **一切皆工具/Skill**：read_chat_history / read_task_logs / read_agent_profiles / read_memory / write_memory / read_agents_md / write_agents_md / write_skill / self_evolve / restart_self + 内置 skill（chat-history / task-logs / agent-capabilities / dispatcher-self 自我认知）
- **执行记录也进 DB**：CLI 的每次执行（命令、工作目录、输出、退出码、耗时）都有完整台账

## 架构与数据流

```
浏览器聊天页 (static/index.html)
   │ POST /api/tasks ──▶ 立即返回 task_id + status（202，不阻塞）
   ▼
FastAPI (app/server.py) ──▶ task_queue.create_task（任务落 SQLite.tasks 并入队）
   │
   ▼ 后台 worker（asyncio，数量 TASK_WORKERS）
task_queue._execute (app/task_queue.py)
   │
   ├─ ① 任务置 running，用户消息 ──写入──▶ SQLite.messages
   ├─ ② SELECT 最近 N 条 ──▶ 上下文（DB 是唯一事实源）
   ├─ ③ 路由（app/pipeline.py）
   │     ├─ "@codex/@claude/@codebuddy" 前缀 ──▶ 直连派发（无需 LLM）
   │     ├─ 无前缀 + 已配 LLM ──▶ AgentScope ReActAgent 自主选工具
   │     └─ 无前缀 + 无 LLM  ──▶ 返回 @前缀使用指引
   ├─ ④ cli_agents.run_cli_agent：asyncio 子进程
   │     stdin 喂任务 ──▶ 逐行读 stdout（= 接收回调）
   │     └─ 节流 ──▶ SQLite.agent_runs.output 增量落库
   ├─ ⑤ 助手回复 ──写入──▶ SQLite.messages，任务置 done、结果落 SQLite.tasks
   └─ ⑥ 终态钩子：终端日志 + 可选 HTTP 回调（AGENT_HUB_CALLBACK_URL / per-task callback_url）

浏览器轮询 GET /api/tasks/{task_id}（1.5s）更新任务卡片；
刷新页面后 GET /api/tasks/unfinished 恢复进行中的任务并继续轮询。
```

调度 agent（`app/orchestrator.py`）用 AgentScope 2.x 构建：

```
Agent(name="dispatcher", system_prompt=调度规则,
      model=OpenAIChatModel/DeepSeekChatModel/DashScopeChatModel,  # .env 选择
      toolkit=Toolkit(run_codex / run_claude_code / run_codebuddy,
                      read_chat_history,          # 按需读最近对话（配 chat-history skill）
                      read_memory / write_memory, # 长期记忆 memory.md
                      read_agent_profiles),       # 各 agent 能力摸底报告
      state=AgentState(session_id=...))
# 上下文零注入：不自动播种历史，调度员按需调用工具获取
```

## 快速开始

```bash
cd agent-hub
python3 -m venv .venv
.venv/bin/pip install -r requirements.txt

# 可选：配置调度 LLM（不配也能用 @前缀模式）
cp .env.example .env && vim .env

# 启动
.venv/bin/python run.py
# 打开 http://127.0.0.1:8058
```

零成本联调（不消耗真实 agent 额度）：

```bash
MOCK_AGENT=1 .venv/bin/python run.py     # 启用 @mock 假 agent
MOCK_AGENT=1 .venv/bin/python scripts/smoke_test.py   # 冒烟测试
```

## 使用方式

| 输入 | 行为 |
|---|---|
| `@codebuddy 在 workspace 写个输出当前时间的脚本并运行` | 直连派发 CodeBuddy，不需要 LLM |
| `@codex 分析这个目录的代码结构并画一张模块图` | 直连派发 Codex |
| `@opcnode 把这个函数重构成更可测的写法`（`@opencode` 等价） | 直连派发 OpenCode（经 ACP 协议接入），不需要 LLM |
| `让 codex 写个 hello world 脚本`（需配 LLM） | ReAct 自动选择 agent 并派发 |
| `对比一下 codex 和 codebuddy 对同一任务的处理`（需配 LLM） | ReAct 可连续派发多个工具 |

CLI 在 `agent_workspace/<session_id>/` 目录内以**可写权限**执行
（codex `--sandbox workspace-write`，claude `-p --dangerously-skip-permissions`，codebuddy `-p -y`），
产出的文件按会话隔离在该目录下，输出实时回流页面并存 DB。

### opcnode（OpenCode，ACP 接入）

`opcnode` 不是一次性跑 `opencode` CLI，而是以 **ACP（Agent Client Protocol）** 接入：
Go 版用 `xiaoman acp`（Python 回滚版用 `app/acp_runner.py`）充当 ACP client，拉起 `opencode acp`（stdio 行分隔 JSON-RPC，协议 v1），
按 `initialize → session/new 或 session/load → session/prompt` 完成一次派发，流式转发
`session/update` 到 run 日志。要点：

- **无人值守权限放行**：对 `session/request_permission` 自动选择 allow 选项，不改 opencode 全局配置；
- **session 复用**：session id（`ses_…`）由 OpenCode 生成，首次执行后解析落库，后续同一件事
  经 `session/load` 续接（必须同工作目录；目录不一致/加载失败时自动降级新建并轮换登记的 id）；
- **按任务选模型（Go 版）**：`run_opcnode` 的可选参数 `model` 接受完整的 `provider/model`，例如
  `{"task":"检查项目构建","model":"moss/nex-n2.6"}`。优先使用任务参数，其次使用 `AGENT_HUB_OPENCODE_MODEL`；
  两者留空时不改会话配置。指定时在建/加载会话后通过 `session/set_config_option` 设置，不修改 OpenCode 全局配置。
  设置被拒时会记录原因，并继续发送任务；实际模型以 OpenCode 回传的会话配置为准，读不到时标记「未能确认」。
  直接使用 `@opcnode` 时可用环境变量默认值，任务正文里的模型名不会触发选模；
- **前置条件**：模型凭据沿用 opencode 自身配置，未登录先 `opencode auth login`；
  opencode 不在 PATH 时设 `OPENCODE_BIN` 绝对路径。

### codex（App Server 常驻接入，Go 版）

Go 版调度器（`xiaoman-go`）对 codex 的接入默认走 **App Server 常驻进程**（`internal/codexapp`，
基于 codex `app-server` 的 stdio JSON-RPC 2.0 协议），而非每次任务拉起一次性 `codex exec` 子进程：

- **协议流程**：`initialize` 握手 → `thread/start`（新建）或 `thread/resume`（按外部 rollout
  uuid 续接历史会话）→ `turn/start` → 流式接收通知 → `turn/completed` 收尾。
- **流式落日志**：助手文本增量（`item/agentMessage/delta`）、计划（`item/plan/delta`）、
  命令输出（`item/commandExecution/outputDelta`）等通知实时写入 run 日志；完成时以与
  hook-runner 相同形状的 `agent_completed` 事件回报，任务台账链路零改动。
- **会话复用**：任务登记的 session id 即 codex 的 thread id（外部 rollout uuid）；同一线程
  串行执行，不同线程并行（默认上限 4）。
- **审批处理**：无人值守时对 server→client 审批请求自动决策——默认 `whitelist` 策略放行
  只读命令（`ls`/`cat`/`grep`/`git` 只读子命令等）与显式配置的额外前缀，其余（含 `node`/`python -c`
  等任意代码执行、`curl`/`wget` 等网络命令）拒绝并写入任务日志上报。
- **生命周期**：app-server 单实例复用（惰性连接 + 握手）；空闲超时回收（默认 1800s）；
  连接崩溃后按需自动重启；子进程独立进程组 + `Pdeathsig` + `Wait` 收尸，不留僵尸。

配置（`.env`，Go 版）：

| 变量 | 说明 |
|---|---|
| `AGENT_HUB_CODEX_MODE` | `exec`（默认，旧一次性子进程）/ `appserver`（常驻 app-server JSON-RPC，需显式开启）；appserver 握手失败时自动回退 exec 并记录原因 |
| `AGENT_HUB_CODEX_APPSERVER_ADDR` | 连接目标：空=自起 `codex app-server --stdio` 独占单例；`daemon`/`proxy`=经 `codex app-server proxy` 桥接本机常驻共享 daemon；`unix://PATH`=直连 Unix socket；`ws://HOST:PORT`=连已启动的 `--listen ws://` 实例 |
| `AGENT_HUB_CODEX_APPROVAL` | 审批策略：`whitelist`（默认）/ `allow_all` / `deny_all` |
| `AGENT_HUB_CODEX_APPROVAL_WHITELIST` | 额外放行的命令前缀，逗号分隔（如 `make,cmake,pytest`） |
| `AGENT_HUB_CODEX_SANDBOX` | thread 沙箱：`read-only` / `workspace-write`（默认）/ `danger-full-access` |
| `AGENT_HUB_CODEX_ASK_FOR_APPROVAL` | thread 审批策略：`untrusted` / `on-request`（默认）/ `never` |
| `AGENT_HUB_CODEX_IDLE_TIMEOUT` | app-server 空闲回收秒数（默认 1800） |
| `AGENT_HUB_CODEX_MAX_CONCURRENT` | 不同 thread 的 turn 并行上限（默认 4） |

**与用户 TUI 共享会话的限制**：要让小满与用户自己开着的 codex TUI 操作**同一个会话**
（消除 rollout 写锁/占用冲突），必须让两者连到同一个 app-server 实例——即把
`AGENT_HUB_CODEX_APPSERVER_ADDR` 配成 `daemon`/`proxy`/`unix://…`/`ws://…` 之一接入共享实例；
默认的自起单例是独立进程，与 TUI 各自持有会话，消除不了占用冲突。

## 配置说明（.env）

| 变量 | 说明 |
|---|---|
| `LLM_PROVIDER` | `openai_compatible`（默认，兼容 DeepSeek 官方/火山方舟/vLLM 等）/ `deepseek` / `dashscope` |
| `LLM_API_KEY` / `LLM_MODEL` | 调度 LLM 凭据；留空则进入 @前缀模式 |
| `LLM_BASE_URL` | openai_compatible 的端点地址 |
| `AGENT_HUB_OPENCODE_MODEL` | Go 版 OpenCode 派发的可选默认模型（`provider/model`）；显式 `run_opcnode.model` 优先 |
| `CONTEXT_MESSAGE_LIMIT` | 每次取最近多少条 DB 消息做上下文（默认 12） |
| `HISTORY_INJECTION_ENABLED` / `HISTORY_INJECTION_MAX_MESSAGES` | 程序注入最近聊天记录：每轮事件构造模型输入时，由调度员程序从 SQLite messages 表读取最近 N 条用户/助手纯文本对话（不含思考过程与工具调用记录；agent_hook 压缩汇报保留），按「`[时间 \| 渠道] 角色: 内容`」格式拼进系统提示。默认开关 `true`、`N=30`（1~200 可调，也可在管理页「调度行为」里改，保存即时生效）；`read_chat_history` 工具仍保留用于关键词补查与超范围检索 |
| `CLI_TIMEOUT_SECONDS` | CLI 执行超时（默认 600s），超时杀进程并记录 `timeout` |
| `MOCK_AGENT` | `1` 启用 mock 假 agent（联调用） |
| `AGENT_HUB_HOST/PORT` | 服务监听地址（默认 127.0.0.1:8058） |
| `TASK_MAX_ATTEMPTS` | 任务最大尝试次数（默认 3，1 = 不重试） |
| `TASK_RETRY_BACKOFF_SECONDS` | 重试退避基数（秒，默认 3，指数退避 3/6/12…） |
| `TASK_WORKERS` | 后台任务 worker 并发数（默认 2） |
| `AGENT_HUB_CALLBACK_URL` | 任务终态回调 URL（POST JSON：task_id/status/result 等），留空跳过；`POST /api/tasks` 请求体里的 `callback_url` 可按任务覆盖 |
| `AGENT_HUB_MEMORY` | 调度员记忆文件路径（默认 `data/memory.md`，启动时自动创建） |
| `CHAT_VISION_ENABLED` / `CHAT_VISION_MAX_IMAGES` | 对话模型直接多模态看图（可选链路，默认 `CHAT_VISION_ENABLED=true`、`CHAT_VISION_MAX_IMAGES=4`）：微信/钉钉/网页发来的已落盘图片按 AgentScope 2.x 官方规范构造为 `DataBlock(source=URLSource(url="file:///...", media_type=...))`，与 `TextBlock` 放进同一条 `UserMsg` 交给对话模型 `LLM_MODEL` 本身理解。单条最多 4 张；单图上限 `CHAT_VISION_MAX_IMAGE_MB=20`（MB）、超时 `CHAT_VISION_TIMEOUT_SECONDS=60`（秒）；读文件失败降级为 `[图片读取失败: 原因，路径 ...]` 文本占位；纯文本模型自动降级保留路径，未知端点报 400 时自动降级重试一次纯文本并记日志。若已启用下方独立视觉模型、只想用中文描述避免重复调用，可设 `CHAT_VISION_ENABLED=false` |
| `VISION_BASE_URL` / `VISION_API_KEY` / `VISION_MODEL` | 独立视觉模型识图（**图片理解主链路**）：微信/钉钉渠道进来的图片，在事件交给调度员主流程之前先经 OpenAI 兼容 `/chat/completions` 多模态端点转成结构化中文描述（图中文字 / UI 元素 / 报错信息 / 表格数据要点），按图片顺序追加到附件信息并注入调度员上下文。三项齐全才启用；未配置自动禁用、不报错退出，图片降级为「识别失败: 未配置视觉模型」占位文本。限额 `VISION_MAX_IMAGE_MB=20`（MB，超限降级）、`VISION_TIMEOUT_SECONDS=60`（秒，超时降级）；格式不支持/识别失败同样降级并记日志，绝不阻塞事件流。详见 `data/reports/image-vision-feature.md` |

CLI 命令模板在 `app/config.py` 的 `AGENT_SPECS` 里，可按需修改参数。

## 数据库表（data/agent_hub.sqlite3）

- `messages(id, session_id, role, agent_name, content, created_at)` — 对话记录
- `agent_runs(id, session_id, message_id, agent_name, task, prompt, command, cwd, status, exit_code, output, error, created_at, finished_at, duration_ms)` — 执行台账
- `tasks(id, session_id, content, status, attempts, max_attempts, message_id, reply_message_id, result, error, callback_url, created_at, updated_at, started_at, finished_at, duration_ms)` — 异步任务队列；status 取值 `pending | running | retrying | done | failed | cancelled`

### 异步任务的生命周期（重启行为）

任务在服务端独立执行，**刷新/关闭页面不影响进度**；前端初始化时通过
`GET /api/tasks/unfinished` 恢复未完成任务的卡片并继续轮询。

服务重启时（`task_queue.start()` 恢复逻辑）：

| 重启前状态 | 重启后行为 |
|---|---|
| `pending` / `retrying` | 重新入队，正常执行 |
| `running`（进程被硬杀/崩溃） | 结果未知 → 置回 `pending` 重新执行（attempts 已计入，不会无限重试） |
| `done` / `failed` / `cancelled` | 结果已落库，永久可查（`GET /api/tasks/{id}`），不受重启影响 |
| `running`（优雅关闭，收到 SIGINT/SIGTERM） | `task_queue.stop()` 标记为 `failed`（error="服务关闭，任务中断"） |

### 手工验证「刷新不中断」

1. `MOCK_AGENT=1 .venv/bin/python run.py` 启动
2. 页面发送 `@mock 长任务`，看到任务卡片「执行中」
3. **立刻刷新页面** → 卡片应恢复并继续轮询；任务照常完成，结果气泡照常出现
4. `curl http://127.0.0.1:8058/api/tasks/<task_id>` 也能直接查到状态与结果

查询示例：

```bash
sqlite3 data/agent_hub.sqlite3 "SELECT agent_name, status, duration_ms FROM agent_runs ORDER BY id DESC LIMIT 10"
```

## 新增一个 CLI agent

1. `app/config.py` 的 `AGENT_SPECS` 加一项（argv 模板 + stdin_prompt + 描述）
2. `app/pipeline.py` 的 `_PREFIX_RE` 加上它的名字
3. `app/orchestrator.py`：`_TOOL_DOC` 加一条描述、循环里注册工具名

三处各一行，调度 LLM 即可在 ReAct 中自动选用它。

## 安全说明

- `--dangerously-skip-permissions` / `-y` 等"免审批"参数只对 CLI 生效，且 CLI 被 `cwd` 限制在项目内
  的 `agent_workspace/<session>/` 目录；codex 另有 `--sandbox workspace-write` 沙箱兜底。
  但 Bash 类工具仍可能访问目录外资源，**请勿把服务暴露到公网**，默认只监听 127.0.0.1。
- LLM key 只放在 `.env`（已被 .gitignore 排除）。

## 目录结构

```
agent-hub/
├── run.py                  # 启动入口
├── requirements.txt
├── .env.example            # 配置模板
├── app/
│   ├── config.py           # 配置加载 + CLI 命令模板
│   ├── db.py               # SQLite 读写（messages / agent_runs / tasks）
│   ├── cli_agents.py       # CLI 派发器：子进程 + 流式回调 + 落库
│   ├── orchestrator.py     # AgentScope 调度器（无状态，每请求新建）
│   ├── pipeline.py         # 消息处理管线（落库 → 上下文 → 路由 → 执行 → 回复）
│   ├── task_queue.py       # 异步任务队列：worker / 重试 / 重启恢复 / 终态回调
│   └── server.py           # FastAPI：/api/tasks /api/history /api/agents 等
├── static/index.html       # 聊天页（原生 JS，无构建）
└── scripts/smoke_test.py   # 冒烟测试（mock agent 全链路）
```

## 已验证

- ✅ 冒烟测试：mock agent 全链路（落库→取上下文→执行→回调→落库→回复→任务队列 done）
- ✅ 任务队列：发起即返回 task_id、后台 worker 执行、失败重试、重启恢复、终态回调
- ✅ 浏览器实测：发送消息、任务卡片轮询更新、刷新后恢复进行中的任务、历史从 DB 恢复

## API 一览

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/api/tasks` | 发起异步任务，立即返回 task_id（202） |
| GET | `/api/tasks/{task_id}` | 查询任务状态与结果 |
| GET | `/api/tasks` | 分页列出任务（可按 session_id 过滤） |
| GET | `/api/tasks/unfinished` | 未到终态的任务（前端刷新恢复用） |
| DELETE | `/api/tasks/{task_id}` | 取消任务 |
| GET | `/api/history` | 会话消息历史（含执行记录） |
| GET | `/api/agents` | 可用 agent 与 LLM 配置状态 |
