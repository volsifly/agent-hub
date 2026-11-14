# 小满（Xiaoman）Go 版

<img src="assets/xiaoman.jpg" alt="小满，CLI Agent 调度员的形象" width="160">

小满是一套以事件驱动的调度员为核心的 CLI agent 调度系统。仓库当前只保留 **Go 实现**（`xiaoman-go/`）；旧的 Python 回滚版代码、依赖清单和部署脚本已移除。

调度员自己不执行编码任务，而是把用户需求派发给本机 CLI agent（`codex` / `claude` / `codebuddy` / `opcnode` / `omp`）执行，实时接收输出回调、落库并汇报结果。

## 核心设计

- **SQLite 是唯一事实源**：用户消息、任务、执行记录、事件和会话复用信息都落 `data/agent_hub.sqlite3`。
- **任务说明自包含**：派发给 CLI 的任务是调度员整理后的背景 / 目标 / 验收标准 / 路径，不把聊天原文直接丢给 CLI。
- **事件驱动**：网页、钉钉、微信和 agent hook 都进入统一事件链路；任务完成由 hook 回调驱动汇报。
- **session 复用**：同一事项尽量复用 CLI 侧 session；resume 失败时自动降级新建并轮换登记。
- **记忆与技能**：调度员通过 `data/memory.md`、`data/AGENTS.md` 和 `data/skills/` 维护长期记忆、项目规则和可复用技能。
- **执行可审计**：每次 CLI 执行都有命令、工作目录、输出、退出码和耗时段账。

## 架构与数据流

```text
浏览器聊天页 static/index.html
   │ POST /api/tasks
   ▼
Go HTTP Server（xiaoman-go/internal/server）
   ▼
任务队列（internal/taskqueue）──▶ SQLite.tasks
   ▼
事件处理管线（internal/pipeline）
   ├─ @agent 前缀：直接派发
   └─ 无前缀 + 已配置 LLM：ReAct 调度员选工具
   ▼
CLI Agent 执行器（internal/cliagent）
   ├─ codex：App Server 常驻接入或一次性 exec
   ├─ opcnode / omp：xiaoman acp 子命令接入 ACP
   └─ claude / codebuddy：CLI 子进程
   ▼
hook-runner 写 run 日志 ──▶ POST /api/events ──▶ 汇报与台账更新
```

## 快速开始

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

默认监听地址来自 `AGENT_HUB_HOST` / `AGENT_HUB_PORT`。开发验证可用：

```bash
AGENT_HUB_ENV_FILE=/dev/null \
AGENT_HUB_DATA_DIR=/tmp/xiaoman-data \
AGENT_HUB_DB=/tmp/xiaoman-data/agent_hub.sqlite3 \
AGENT_HUB_HOST=127.0.0.1 \
AGENT_HUB_PORT=18058 \
./xiaoman-go/bin/xiaoman
```

管理页与事件说明页：

```text
http://127.0.0.1:8058/admin
http://127.0.0.1:8058/event-api.html
```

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

## 使用方式

| 输入 | 行为 |
|---|---|
| `@codebuddy 在 workspace 写个输出当前时间的脚本并运行` | 直连派发 CodeBuddy，不需要调度 LLM |
| `@codex 分析这个目录的代码结构并画一张模块图` | 直连派发 Codex |
| `@opcnode 把这个函数重构成更可测的写法` | 派发 OpenCode（ACP 协议） |
| `@omp 检查这个仓库的构建状态` | 派发 OMP（ACP 协议） |
| `让 codex 写个 hello world 脚本` | 已配置调度 LLM 时，由 ReAct 自动选择工具 |

CLI 在 `agent_workspace/<session>/` 内执行，产出文件按会话隔离；输出实时写 run 日志并落库。

## 配置说明

配置读取优先级：`data/settings.json` > 环境变量 > `.env` > Go 代码默认值。常用项：

| 变量 | 说明 |
|---|---|
| `LLM_PROVIDER` / `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL` | 调度 LLM；留空时仍可用 `@agent` 前缀直连 |
| `AGENT_HUB_HOST` / `AGENT_HUB_PORT` | HTTP 监听地址，默认 `192.168.27.4:8058` |
| `AGENT_HUB_DB` | SQLite 路径，默认 `data/agent_hub.sqlite3` |
| `AGENT_HUB_STATIC_DIR` | 静态页目录，默认 `static` |
| `AGENT_HUB_MEMORY` | 调度员长期记忆，默认 `data/memory.md` |
| `AGENT_HUB_AGENTS_MD` | 项目规则文件，默认 `data/AGENTS.md` |
| `AGENT_HUB_CUSTOM_SKILLS` | 自定义技能目录，默认 `data/skills` |
| `MOCK_AGENT` | `1` 启用 mock agent |
| `CLI_TIMEOUT_SECONDS` | CLI 执行超时，默认 600 秒 |
| `TASK_WORKERS` / `TASK_MAX_ATTEMPTS` | 任务 worker 数与最大尝试次数 |
| `AGENT_HUB_CODEX_MODE` | `appserver`（默认）或 `exec` |
| `AGENT_HUB_CODEX_APPROVAL` | codex 审批策略：`whitelist` / `allow_all` / `deny_all` |
| `OPENCODE_BIN` / `AGENT_HUB_OPENCODE_MODEL` | OpenCode 二进制与默认模型 |

完整模板见 `.env.example`。

## pm2 部署

仓库提供 Go 版 pm2 配置模板：`ecosystem.go.config.cjs`。

```bash
pm2 start ecosystem.go.config.cjs
pm2 save
```

不要重启或停止当前生产进程时，请由服务负责人执行变更。日志位于 `logs/agent-hub-go.*.log`。

## 目录结构

```text
agent-hub/
├── xiaoman-go/
│   ├── cmd/xiaoman/          # 服务入口与 hook-runner / acp / mock-agent 子命令
│   ├── internal/server/      # HTTP、SSE、管理页
│   ├── internal/pipeline/    # 事件处理与调度入口
│   ├── internal/dispatcher/  # ReAct 调度员
│   ├── internal/cliagent/    # CLI agent 派发与执行台账
│   ├── internal/config/      # .env / settings / agent 规格
│   └── internal/db/          # SQLite schema 与查询
├── static/                   # 聊天页、管理页、事件说明页
├── docs/                     # 架构、接口与设计说明
├── data/                     # 运行时数据：SQLite、memory.md、AGENTS.md、skills
└── assets/                   # 项目形象资源
```

## 安全说明

- 服务默认面向内网，不要直接暴露公网。
- LLM API key、钉钉 / 微信凭据只放在 `.env` 或运行时设置中；`.env` 已被 `.gitignore` 排除。
- CLI agent 在隔离的 `agent_workspace/<session>/` 中工作；codex 默认 `workspace-write` 沙箱。
- 管理页可通过 `AGENT_HUB_ADMIN_TOKEN` 启用访问令牌。
