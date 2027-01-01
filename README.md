# 小满（Xiaoman）Go 版

<img src="assets/xiaoman.jpg" alt="小满，CLI Agent 调度员的形象" width="160">

小满是一个能长期跟进工作的个人 AI 调度员。你可以在网页上交代一件事，离开电脑后用手机追问进度，第二天再接着做。小满负责协调本机的多个 Agent，把执行结果、你的决定和下一步行动记在同一个任务里。

[快速开始](#快速开始) · [工作台、能力库与档案馆](docs/memory-compiler.md) · [小满记事本](#小满记事本) · [测试](#测试)

## 设计目标

**今天交代的事，明天能接着做。今天纠正的错误，下次有办法查出来。**

小满想减少长期协作里最费心的三件事：反复交代背景、在多个执行者之间追进度、为同一类错误反复返工。衡量它有没有进步，可以问两个问题。隔了一周再回来，你能否马上知道下一步该做什么？换一个项目再遇到相似问题，上次的教训能否帮你提前发现遗漏？

## 小满的特别之处

### 一件事可以跨越多个窗口、会话和执行者

你可以在网页上交代工作，在钉钉上补充条件，晚上再用微信确认结果。小满把这些渠道接入同一条事件处理流程，用记事本主题持续记录同一个目标。**工作目标、执行尝试和 Agent 会话分别记录**，一次执行失败、重试或换人接手，都可以保留在同一件事的来龙去脉里。

小满根据工作区、Agent 的职责和可用工具选择执行者。适合续做时，可以接回原来的 CLI 会话。耗时任务在后台运行，你可以继续聊别的事。Agent 的回执、定时任务和外部系统事件都能再次唤起小满，让它跟进工作，无需你一直开着对话窗口轮询。

### 工作台让你看见，下一步轮到谁

短期记忆的寿命由工作进度决定。跟了半年的项目，只要还有待办，就值得留在眼前。昨天完成的一次查询，今天就可以归档。

| 你想知道什么 | 去哪里看 | 小满保留什么 |
| --- | --- | --- |
| 现在有哪些事需要我处理？ | 工作台 | 当前结论、下一步、等你决策、等回执、阻塞或待验收的原因 |
| 同类工作下次怎样做得更好？ | 能力库 | 提炼后的经验、规则、技巧和方法，以及各自的适用条件和例外 |
| 当时为什么这样决定？ | 档案馆 | 历史正文、已关联的消息和执行记录，以及从这件事提炼出的能力 |

三处可以沿着同一主题互相追溯。日常工作优先看当前结论，需要核对时再查原文。对于散落在记忆文件、笔记和技能里的线索，小满支持中文全文检索，也可结合语义检索寻找措辞不同的相似经历。

### 测试驱动的记忆优化，让一次纠偏影响下一次工作

假设你反馈：“手机版的链接能点开了，但长按没法复制文字。”

编码 Agent 修复后返回“构建成功”。小满可以把这次执行记为成功，同时把整个目标留在**待验收**，写下“在同一台手机上分别验证轻点打开链接、长按选择文字”。两项结果可以同时成立，因为构建记录和用户体验回答的是不同问题。

下次怎样少走这一步弯路？可以把这次纠偏提炼为一项“移动端链接交互验收”能力。约定请求中出现“移动端链接验收”时，检查轻点和长按两项证据。下面三条案例就能检验这项规则。

| 模拟任务 | 已提供的证据 | 规则应当返回 |
| --- | --- | --- |
| 移动端链接验收 | 轻点打开链接 | 缺少长按选择文字的验证 |
| 移动端链接验收 | 轻点打开链接、长按选择文字 | 所需证据齐全 |
| 修改桌面版链接颜色 | 无 | 不适用，跳过检查 |

**纠偏可以单独保存成回归案例。** 假如原规则漏掉了“手机端外链验收”这种说法，你可以把这条真实请求和预期结果加入独立案例。以后修改规则时，小满会同时回放候选版本自带的案例、历次发布版本的案例和独立案例。任何一条结果不符，都会阻止新版本替换当前版本。独立案例不会提供给后台提炼模型。

这里测试的是规则能否发现遗漏。证据检查只核对提交的证据名称，手机上的交互效果仍要靠真机验证。可以直接查看[规则解释器](xiaoman-go/internal/learning/program.go)、[发布与回滚检查](xiaoman-go/internal/learning/store.go)和[回归测试](xiaoman-go/internal/server/learning_test.go)。

### 让经验成为可执行、可撤销的能力

一次普通任务可以只归档。遇到反复出现的问题，小满可以从多次经历中提炼共同方法，保留来源快照。能明确表达的部分写成受限规则，指定在哪个主题生效、什么情况触发、哪些例外应跳过、需要什么证据，以及禁止调用哪些调度工具。

例如，“只读排查”可以关联一份检查清单，也可以限制指定的写入工具。调度员调用受控工具前会重新检查已发布规则。这个约束只覆盖接入检查的工具，外部 Agent 的执行权限仍需单独管理。

新提案由人审核发布。发现规则泛化过度时，可以缩小范围、补充反例、停用或回滚。经验、程序与测试保存在模型之外，更换底层模型后仍能复用，也能用同一组案例重新检查规则行为。

### 后台复盘，持续检验哪些经验值得留下

小满每天在本地整理能力库，提示触发词重叠、长期未用、反复收到纠偏或独立案例未通过的能力。低频的安全规则也许很重要，因此整理结果交给人复核。开启可选的模型复盘后，小满还会分析已跟踪的完成或异常任务，提出改进建议。没有新知识时可以跳过。

成长报告把**召回、实际检查、用户认可和纠偏**分开统计。某条经验经常被找到，却很少用于检查，值得重新审视触发条件。如果同一版本多次收到纠偏，就可以沿着原任务找反例，修订后再回放。

[查看记忆系统的设计、配置和验收方法](docs/memory-compiler.md)

## 技术实现

小满采用 Go 单二进制部署。调度员负责派发和接收事件，编码任务由本机 CLI Agent 执行。SQLite 保存调度与执行台账、任务进度、能力版本和回放案例，核心记忆文件、技能和记事本保存在 `data/` 下。

## 核心能力

- **事件驱动，全渠道共享会话**：网页、钉钉、微信、邮件、定时任务和外部 HTTP 事件都进入同一事件链路，共用同一个会话上下文；回复落库后经网页 SSE 与已绑定的钉钉 / 微信会话推送。
- **后台提交式派发**：`run_codex` 等工具调用后立即返回，CLI 在后台执行；完成后由任务完成事件再次唤起调度员汇报，不阻塞对话。
- **多 agent 接入**：Codex 支持常驻 App Server 或一次性 `exec`；`opcnode` / `omp` / `antigravity` 经 ACP（stdio JSON-RPC）接入；`pi` 为直接 CLI 接入；`claude` / `codebuddy` 为 CLI 子进程。
- **CLI session 复用**：同一事项的多轮调整自动续接上次 session；支持 `session_key` 显式归组、`session_id` 续接已知（含外部）会话；同一 session 默认排队串行，`session_policy=restart` 可停止旧执行后重做。
- **工作区台账**：`workspaces` 表登记候选运行目录（名称、绝对路径、用途、常用 agent、最近任务、任务说明）；调度员据此选目录并在派发前读取约束，管理页提供增删改查与异步摘要刷新。
- **小满记事本**：以 `topic_key` 为单位，维护一份持续更新的 Markdown 正文，支持重写前自动备份、关联任务与事件、归档和恢复。
- **任务记忆与能力复用**：工作台按目标归集进度和下一步，档案馆保留完成事项与历史证据。可复用的经验、规则、技巧和方法进入能力库，经案例回放和人工审核后生效。
- **L1+L2 混合记忆检索与安全写入**：
  - `read_memory` / `patch_memory`（增量替换与追加）/ `write_memory`（内置防误冲护栏与 `data/backup/` 滚动快照）；
  - `internal/memsearch` + `search_memory` 工具：复用 `agent_hub.sqlite3` 实现 **L1（SQLite FTS5 中文 Bigram + BM25）** 与 **L2（纯 Go 内存余弦向量检索 + RRF 融合排序）**，毫秒级渐进式召回 `memory.md`、`notebook/`（含 `archive/` 归档）与 `skills/`；配置 `EMBEDDING_BASE_URL` / `EMBEDDING_API_KEY` / `EMBEDDING_MODEL` 自动启用 L2，未配置时优雅降级为纯 L1；
  - 提供 `scripts/backup-memory-git.sh` 自动将核心记忆文件推送到自建轻量 Git 服务（如 Forgejo）做版本化异地备份。
- **定时任务与防重入调度**：支持 cron 与固定间隔，任务类型分 `command`（直接跑 shell）和 `agent`（把 payload 作为用户消息交给调度员）；重启后自动恢复启用中的任务，`internal/scheduler` 内置同任务并发互斥锁与 2 分钟防抖，避免双触发并发。
- **多渠道接入**：钉钉（Stream 长连接或 HTTP 回调）、微信 ilink（扫码登录，见下「渠道」节）、邮件（`mailtool serve` 聚合新邮件为 `new_mail_batch` 事件）与网页共用同一事件链路，渠道凭据齐全才启用对应通道。
- **额度预检与用量快照**：派发前经 `quotaguard` 检查 Codex 周窗口剩余（低于 `CODEX_WEEKLY_BLOCK_REMAINING_PCT` 时拒绝派发）；用量快照可经 `/api/quota` 查询、`/api/quota/cleanup` 清理（保留期与清理间隔由 `QUOTA_*` 配置）。
- **职责路由数据化与三级自我进化**：
  - 派发依据以「Agent 管理」中各 agent 的 `info`（特点、擅长、专属/兜底职责与禁派护栏）及当前工具清单为准，支持 `update_agent_info` 实时同步；
  - 记忆级（`memory.md` / `AGENTS.md`）→ Skill 级（`data/skills/`）→ 程序级（`self_evolve` 委派 CLI 修改自身代码，`restart_self` 重启生效），并支持通过每日例行反思任务统一完成记事本整理、失败任务复盘、长期记忆增量更新、Agent 信息核对与 Skill 翻新。
- **Web 交互与 3D 形象**：网页端支持毛玻璃工作区样式与 Three.js 3D 小满形象展示（`static/mascot.js`、`static/xiaoman.glb`）。
- **附件与看图**：消息附件落盘后把本地路径写入任务说明；`attach_file` 把本机文件挂到本次回复（全渠道），`send_file` 只直发钉钉；微信 / 钉钉图片默认以 data URL 内联给主模型识别，也可配置独立视觉模型。
- **Agent 能力摸底**：启动即采集，之后按 `AGENT_PROFILE_SURVEY_HOURS`（默认 24 小时）探测各 CLI 的版本 / 模型 / MCP / Skills / 会话能力，写入 `data/agent_profiles.md`，供 `read_agent_profiles` 查询。
- **可靠性与审计**：每次 CLI 执行都有命令、工作目录、输出、退出码和耗时台账；任务队列支持失败退避，重启时重新排队 pending 和 running 任务（retrying 任务需人工核对）；CLI 快速失败熔断、Codex 额度预检、启动对账用于兜底残留执行。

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

完成回报以 agent / 适配器主动 POST 为准：Codex App Server 在回合结束直接上报；CodeBuddy 走自身完成 hook 脚本；`pi` 由内嵌扩展 `xiaoman-go/internal/cliagent/piext/xiaoman-report.ts`（派发时自动同步到 `~/.pi/agent/extensions/xiaoman-report.ts`，内容变更时清理 jiti 缓存；仓库根 `extensions/pi-xiaoman-report.ts` 为不经 hook-runner 的手动 pi 会话补报扩展）在会话结束上报真实 stopReason；`opcnode` / `omp` / `antigravity` 由 ACP 适配器在拿到 `stopReason` 后上报并写结果侧车。无自报载体的 CLI（如 `claude`、Codex 回退 `exec`）由 hook-runner 代发。hook-runner 同时负责进程守护、日志落盘、心跳与侧车，并用于兜底对账，不再单凭退出码判定完成。

## 快速开始

要求 Go 1.26+。

```bash
# 构建二进制
cd xiaoman-go
go build -o bin/xiaoman ./cmd/xiaoman
cd ..

# 如已有 .env 请直接修改；仅在首次配置时复制模板
cp -n .env.example .env

# 从仓库根目录启动，首次使用仅监听本机。已有实例时请先看下方说明
AGENT_HUB_HOST=127.0.0.1 AGENT_HUB_PORT=8058 ./xiaoman-go/bin/xiaoman
```

默认监听地址为 `AGENT_HUB_HOST:AGENT_HUB_PORT`（默认 `192.168.27.4:8058`）。显式绑定内网地址时，服务会额外监听 `127.0.0.1:<PORT>`，便于本机访问管理页。已有实例时，避免第二个进程恢复同一批任务。以下示例使用独立数据目录和端口，跳过仓库 .env。进程仍继承当前环境、CLI 登录状态和工作区配置。

```bash
demo_dir=$(mktemp -d)
AGENT_HUB_ENV_FILE=/dev/null \
AGENT_HUB_DATA_DIR="$demo_dir" \
AGENT_HUB_DB="$demo_dir/agent_hub.sqlite3" \
AGENT_HUB_HOST=127.0.0.1 \
AGENT_HUB_PORT=18058 \
./xiaoman-go/bin/xiaoman
```

以下入口使用 8058，运行开发示例时请换成 18058。

```text
http://127.0.0.1:8058/          聊天页（问答 / 记事本 / 管理切换）
http://127.0.0.1:8058/notebook  小满记事本
http://127.0.0.1:8058/admin#learning    工作台、能力库、档案馆与成长报告
http://127.0.0.1:8058/admin     管理页（概览、Agent 管理、设置、任务、工作区、定时任务、运行日志、Skills、记忆、渠道、事件接口）
```

`/event-api.html` 保留为兼容跳转页，事件接口说明已并入管理页「事件接口」标签；接口契约见 `docs/event-api.md`。

## 使用方式

| 输入 | 行为 |
|---|---|
| `@codex 分析这个目录的代码结构并画一张模块图` | 直连派发 Codex |
| `@codebuddy 在 workspace 写个输出当前时间的脚本并运行` | 直连派发 CodeBuddy |
| `@claude 实现这个多步骤功能` | 派发 Claude Code（默认关闭，需在管理页「Agent 管理」开启，见表下说明） |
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

除派发工具外，调度员还有一组围绕「上下文核实 / 记忆技能 / 文件送达 / 自我进化」的工具（按已配置能力注册）：

| 类别 | 工具 | 说明 |
|---|---|---|
| 上下文核实 | `read_chat_history` / `read_task_logs` / `read_agent_profiles` | 读最近聊天记录（可按关键词过滤）、按任务查执行台账与输出尾部、查 Agent 能力摸底报告 |
| 经验提炼与验证 | `propose_capability`、`capability_check` | 关联记事本来源并提交候选能力，检查已发布能力所需的证据 |
| 记忆与技能 | `read_memory` / `write_memory`、`read_agents_md` / `write_agents_md`、`write_skill` | 维护长期记忆、核心记忆（`AGENTS.md`）与 `data/skills/` 下的技能 |
| 文件送达 | `attach_file` / `send_file` | `attach_file` 把本机文件挂到本次回复（全渠道）；`send_file` 只直发钉钉 |
| 自我进化 | `self_evolve` / `restart_self` | 委派 CLI 修改自身代码并重启生效（见「自我进化」节） |
| 工作区 / 记事本 / 定时 / 邮件 | `list_workspaces` 等 / `notebook_*` / `schedule_*` / `mail_*` | 见下方各专节 |

## 工作区台账

`workspaces` 表（SQLite）登记候选运行目录：名称、绝对路径、用途、常用 agent、最近任务，以及任务说明（`task_desc`）。台账摘要（含任务说明摘要）每轮按预算注入调度员系统提示，超出预算时提示改用工具查询。

- `list_workspaces` / `find_workspace`：列出或按名称、路径、用途搜索工作区，附带任务说明前 300 字摘要。
- `upsert_workspace`：按名称建档或更新（路径必须是磁盘上存在的绝对目录）；`touch_workspace`：任务结束后更新最近任务。
- `read_workspace_task` / `update_workspace_task`：读写任务说明全文（读取单次 20KB 截断，写入上限 512KB）。
- 管理页「工作区」标签提供增删改查、目录浏览选择与「更新摘要」（异步派发只读 agent 生成摘要，接口在 `/admin/api/workspaces`）；`memory.md` 的「## 工作区台账」章节在启动时幂等同步进表，且不覆盖 `task_desc`。
- 任务说明存 `task_desc` 字段，不再使用目录内 `TASK.md`。调度员选中工作区后把路径写进任务说明；派发器的 `ResolveCwd` 优先采用任务文本中的可写绝对路径（或白名单项目根），否则回退 `agent_workspace/<session>/`。

## 工作台与能力库

打开 [管理页的工作台](http://127.0.0.1:8058/admin#learning)，按状态查看任务。工作台与记事本共用主题和连续正文。同一目标跨会话继续推进，完成后可从档案馆查回。

在任务详情展开“提炼或改进能力”，填写适用场景、教训、方法和回放示例。到能力库核对来源和适用范围，审核发布后才参与调度。成长报告分别统计召回、证据检查、认可和纠偏。

升级时同步 Go 程序、`static/admin.html` 和 `static/learning.js`。备份需覆盖 SQLite 和记事本。历史回填、后台复盘和回退步骤见[记忆系统说明](docs/memory-compiler.md)。

## 小满记事本

在聊天页切到「记事本」，或打开 `/notebook`。同一事项沿用同一个 `topic_key`。正文按主题保存，关联任务、会话、执行记录和事件的详情从 SQLite 台账解析。

| 默认路径 | 用途 |
|---|---|
| `data/notebook/<topic_key>.md` | 当前正文，支持 YAML 状态、一级标题和 Markdown 内容 |
| `data/notebook/archive/<topic_key>.md` | 归档正文，继续写入时保持归档 |
| `data/notebook/.backup/` | 调度员重写已有主题前保存的快照，每个主题最多 20 份 |
| `data/notebook/.task-index.json` | 主题到任务引用的映射 |

调度员先用 `notebook_list` 查重，读旧文后用 `notebook_write` 合并进展。默认 `mode=rewrite`，需传有效的 `status` 和完整正文 `summary`，可用 `task_ref` 关联任务。只传本轮增量会覆盖旧正文。旧时间戳格式可用 `mode=append` 追加。续作时用 `notebook_task_index` 查询引用。

| 方法 | 路径 | 行为 |
|---|---|---|
| GET | `/api/notebook/topics` | 按更新时间倒序，可传 `keyword`、`archived=true`、`limit`（默认 50，范围 1–200） |
| GET | `/api/notebook/topic?key=demo` | 读取主题、正文、结论与关联记录 |
| POST | `/api/notebook/entry` | 以 `topic_key` 和 `summary` 追加，主题不存在时创建 |
| POST | `/api/notebook/topic` | 用 `topic_key` 指定已有主题，可更新 `content`、`title`、`status`，此入口不自动留快照 |
| POST | `/api/notebook/topic/archive`、`/api/notebook/topic/restore` | 归档、恢复 |
| DELETE | `/api/notebook/topic?key=demo` | 删除正文，快照与索引仍保留，同名重建可能继承旧关联 |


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

自动收取由 `mailtool serve` 常驻轮询，把一轮新邮件聚合成一条 `new_mail_batch` 事件 POST 到 `/api/events`，复用既有事件与汇报链路。账户配置在 `~/.go-mail-tool/config.json`，不属于本仓库。细节（账户/OAuth 与代理、常用命令、PM2 托管与小满重启姿势）见 [`docs/mail.md`](docs/mail.md)。

## 渠道（钉钉 / 微信）

网页之外，小满通过同一事件链路接入钉钉与微信；管理页「渠道」标签展示各通道状态与连接信息。凭据不齐时对应通道自动禁用，不影响网页与 `@agent` 直连。

- **钉钉**：Stream 长连接与 HTTP 回调（`POST /api/dingtalk/callback`）二选一或并存，状态查 `GET /api/dingtalk/status`；可配合 `DINGTALK_ALLOWED_SENDERS` 白名单、`DINGTALK_AT_SENDER` 与引用回复相关开关。完整配置与开放平台侧设置见 [`docs/dingtalk.md`](docs/dingtalk.md)。
- **微信**：默认走 ilink 传输（`WECHAT_ENABLED=1`、`WECHAT_TRANSPORT=ilink`），首次使用用手机微信扫 `GET /api/wechat/qrcode` 返回的二维码完成授权，状态查 `GET /api/wechat/status`，回调为 `POST /api/wechat/callback`（`webhook` 传输模式见 `.env.example`）。入站消息自动进调度员任务队列，图片默认内联给主模型识别（见「附件与看图」）。
- **邮件渠道**：见上「邮件」节，`mailtool serve` 聚合的 `new_mail_batch` 事件同样进事件链路。

## 配置说明

配置读取优先级：`data/settings.json` > 环境变量 > `.env` > Go 代码默认值。常用项：

| 变量 | 说明 |
|---|---|
| `LLM_PROVIDER` / `LLM_API_KEY` / `LLM_BASE_URL` / `LLM_MODEL` | 调度 LLM；留空时仍可用 `@agent` 前缀直连 |
| `AGENT_HUB_HOST` / `AGENT_HUB_PORT` | HTTP 监听地址，默认 `192.168.27.4:8058` |
| `AGENT_HUB_DATA_DIR` / `AGENT_HUB_DB` | 数据目录与 SQLite 路径，默认 `data` / `data/agent_hub.sqlite3` |
| `AGENT_HUB_STATIC_DIR` | 静态页目录，默认 `static` |
| `AGENT_HUB_LEARNING_REFLECT` | 设为 `1` 并重启后，额外调用调度模型复盘已跟踪的完成或异常任务，每小时最多五项。默认关闭，可能产生模型费用；本地每日整理不依赖此开关 |
| `AGENT_HUB_MEMORY` / `AGENT_HUB_AGENTS_MD` | 长期记忆与核心记忆，默认 `data/memory.md` / `data/AGENTS.md` |
| `AGENT_HUB_CUSTOM_SKILLS` | 自定义技能目录，默认 `data/skills` |
| `AGENT_HUB_NOTEBOOK_DIR` | 记事本目录，默认 `data/notebook` |
| `AGENT_HUB_SETTINGS` | 运行时设置路径，默认 `data/settings.json`（优先级最高） |
| `AGENT_HUB_WORKSPACE` | CLI 工作区根目录，默认 `agent_workspace` |
| `AGENT_HUB_MAX_UPLOAD_MB` | 上传大小上限，默认 20MB |
| `MOCK_AGENT` | `1` 启用 mock agent |
| `CLI_TIMEOUT_SECONDS` | CLI 执行超时，默认 86400 秒（24h，可被 data/settings.json 覆盖；设 0 在 settings.json 会被校验拒绝） |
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
| `AGENT_HUB_ENV_FILE` | `.env` 路径覆盖，默认仓库根 `.env` |
| `LLM_TEMPERATURE` / `CLI_PERMISSION_ARGS_JSON` | 调度 LLM 温度、CLI 权限参数 JSON 覆盖（留空用代码默认） |
| `DISPATCHER_MAX_STEPS` | 调度员单轮最大步数（模型/工具往返），默认 30 |
| `HISTORY_AUTO_CONTEXT_ENABLED` / `HISTORY_AUTO_CONTEXT_MAX_MESSAGES` | 调度员跨轮自动上下文开关与条数，默认开 / 30；关闭后回退 `HISTORY_INJECTION_ENABLED` / `HISTORY_INJECTION_MAX_MESSAGES`（默认开 / 30） |
| `CONTEXT_MESSAGE_LIMIT` | 程序注入上下文的最近消息条数，默认 12（`read_chat_history` 无参时同此值） |
| `OUTPUT_LIMIT_CHARS` / `LLM_RESULT_LIMIT_CHARS` / `REPLY_OUTPUT_TAIL_CHARS` | CLI 输出落盘上限（200000）、回喂 LLM 的结果截断（8000）、回复输出尾部节选（2500） |
| `AGENT_HUB_CALLBACK_URL` / `AGENT_HUB_HOOK_URL` | 外部回调地址；hook-runner 上报事件的地址，默认 `http://127.0.0.1:<PORT>/api/events` |
| `AGENT_HUB_HOOK_RETRY_TIMES` / `AGENT_HUB_HOOK_RETRY_INTERVAL` | hook 上报重试次数（6）与间隔秒数（3） |
| `CLI_FAST_FAIL_THRESHOLD` / `CLI_FAST_FAIL_MS` / `CLI_BREAKER_BACKOFF_SECONDS` | CLI 快速失败熔断阈值、窗口毫秒与退避秒数（2 / 3000 / 30） |
| `CLI_SESSION_HEAL_COOLDOWN_SECONDS` | CLI 会话自愈冷却秒数，默认 600 |
| `AGENT_HUB_SESSION_RESUME` / `AGENT_HUB_SESSION_REUSE_DAYS` | CLI session 复用开关（默认开）与复用天数窗（7） |
| `AGENT_HUB_UPLOAD_DIR` / `AGENT_HUB_MEDIA_DIR` / `AGENT_HUB_OUTBOX_DIR` / `AGENT_HUB_TASK_RUNS_DIR` | 上传、媒体、发件与任务运行目录，默认均在 `data/` 下（`uploads` / `media` / `outbox` / `task_runs`）；`AGENT_HUB_UPLOAD_EXTS` 限定允许的上传扩展名 |
| `OPENCODE_BIN` | OpenCode 可执行路径覆盖（ACP 启动用，默认 PATH 中的 `opencode`） |
| `AGENT_HUB_CODEX_APPSERVER_ADDR` / `AGENT_HUB_CODEX_APPROVAL_WHITELIST` / `AGENT_HUB_CODEX_ASK_FOR_APPROVAL` / `AGENT_HUB_CODEX_IDLE_TIMEOUT` | Codex App Server 地址、审批白名单、申请审批模式（`on-request`）与空闲超时秒数（1800） |
| `CHAT_VISION_MAX_IMAGES` / `CHAT_VISION_MAX_IMAGE_MB` / `CHAT_VISION_TIMEOUT_SECONDS` | 对话看图最多图片数（4）、单图上限 MB 与超时秒数；独立视觉模型三项齐全（`VISION_BASE_URL` / `VISION_API_KEY` / `VISION_MODEL`）才启用，`AGENT_HUB_VISION` 可整体关闭 |
| `QUOTA_RETENTION_DAYS` / `QUOTA_CLEANUP_INTERVAL_HOURS` / `QUOTA_CLEANUP_VACUUM` | 用量快照保留天数（7）、清理间隔小时（6）与清理后是否 VACUUM（默认否） |
| `DINGTALK_*` | 钉钉渠道全套：`DINGTALK_ENABLED`（默认开，凭据齐全才真正启用）、`DINGTALK_APP_KEY` / `DINGTALK_APP_SECRET` / `DINGTALK_ROBOT_CODE`、`DINGTALK_CALLBACK_TOKEN` / `DINGTALK_CALLBACK_AES_KEY`、`DINGTALK_ALLOWED_SENDERS`、`DINGTALK_AT_SENDER`、`DINGTALK_POLL_INTERVAL`、`DINGTALK_REPLY_TITLE` 等，见 [`docs/dingtalk.md`](docs/dingtalk.md) |
| `WECHAT_*` / `AGENT_HUB_WECHAT_*` | 微信渠道：`WECHAT_ENABLED`（1）、`WECHAT_TRANSPORT`（`ilink` 默认 / `webhook`）、`WECHAT_CALLBACK_TOKEN` / `WECHAT_WEBHOOK_URL`，媒体与 ilink 状态目录由 `AGENT_HUB_WECHAT_MEDIA_DIR` / `AGENT_HUB_WECHAT_ILINK_STATE_DIR` 指定 |

基础模板见 `.env.example`。

## pm2 部署

从仓库根目录构建并确认配置后执行。页面从磁盘加载，发布时同步 `static/`。

```bash
pm2 start ./xiaoman-go/bin/xiaoman --name agent-hub-go --cwd "$PWD"
pm2 save
```

重启前核对运行中和等待重试的任务。当前队列关闭可能阻塞，重启后检查任务状态和 `pm2 logs agent-hub-go`。

## 测试

```bash
cd xiaoman-go
go build ./...
go vet ./...
go test ./...
```

主模型看图链路可单独自检（直连 `LLM_*` 配置把本地图片以 data URL 发给主模型，不依赖 `VISION_*`）：

```bash
cd xiaoman-go
go run ./cmd/visioncheck -img /path/to/img.jpg
```

退出码 0 为成功、1 为失败；带 `-expect "21.76,2026/11/02"` 时要求识别结果命中全部期望字符串。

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
│   ├── cmd/visioncheck/      # 主模型看图链路自检小工具（data URL 直连 LLM_*）
│   ├── cmd/opencode-http-poc/ # OpenCode HTTP 接入验证 POC
│   ├── internal/server/      # HTTP、SSE、管理页、记事本 API、静态托管
│   ├── internal/pipeline/    # 事件处理、@前缀路由、完成汇报
│   ├── internal/dispatcher/  # ReAct 调度员、系统提示与工具集
│   ├── internal/cliagent/    # CLI 派发、排队、session 复用、执行台账（含 piext：pi 内嵌上报扩展同步）
│   ├── internal/breaker/     # CLI 快速失败熔断器
│   ├── internal/cliproc/     # detached run 的进程身份、启动互斥与退出标记
│   ├── internal/iolayers/    # 输入/输出层统一抽象
│   ├── internal/agentsessions/ # CLI session 复用表与短前缀解析
│   ├── internal/agentprofiles/ # agent 能力摸底、历史 session 同步与 data/agent_profiles.md
│   ├── internal/hookrunner/  # CLI 进程守护、日志/心跳/结果侧车与兜底对账
│   ├── internal/taskqueue/   # 异步任务队列、重试、重启恢复
│   ├── internal/scheduler/   # 定时任务（cron / interval）
│   ├── internal/events/      # 事件总线与事件文本描述
│   ├── internal/notebook/    # 记事本 markdown 存储与归档
│   ├── internal/vision/      # 图片理解与主模型内联
│   ├── internal/outputclean/ # 完成汇报的输出节选清洗
│   ├── internal/quota/       # 用量快照
│   ├── internal/quotaguard/  # 派发前额度预检（Codex 周窗口等）
│   ├── internal/codexapp/    # Codex App Server 接入
│   ├── internal/acp/         # ACP 客户端（opcnode / omp / antigravity）与完成上报
│   ├── internal/dingtalk/    # 钉钉机器人适配层（Stream 长连接 + HTTP 回调）
│   ├── internal/wechat/      # 微信渠道适配层（ilink / webhook）
│   ├── internal/db/          # SQLite schema、工作区台账与查询
│   ├── internal/settings/    # settings.json 运行时覆盖
│   └── internal/config/      # .env / agent 规格
├── static/                   # 聊天页、管理页、记事本页、事件接口跳转页
├── extensions/               # pi 手动会话的主动上报扩展（不经 hook-runner）
├── docs/                     # 事件接口、邮件等说明
├── data/                     # SQLite、memory.md、AGENTS.md、skills、notebook、media、task_runs
└── assets/                   # 项目形象资源
```

## 相关文档与附图

- [`docs/event-api.md`](docs/event-api.md)：`POST /api/events` 事件接口与各类 agent hook / 主动完成上报约定、降级对账路径。
- [`docs/mail.md`](docs/mail.md)：邮件工具链 `mailtool` 的账户、自动收取、PM2 托管与运维注意。
- [`docs/dingtalk.md`](docs/dingtalk.md)：钉钉机器人通道接入、配置、状态调试与开放平台侧设置。
- [`docs/xiaoman-web-feature-spec.md`](docs/xiaoman-web-feature-spec.md) 与 [`docs/mockup/`](docs/mockup/README.md)：Web 界面功能规格与浅色主题设计稿对照。
- 项目附图（`assets/`）：[总览](assets/xiaoman-overview.jpg) · [功能](assets/xiaoman-features.jpg) · [架构](assets/xiaoman-architecture.jpg) · [自我进化](assets/xiaoman-evolution.jpg)。

## 安全说明

- 服务默认面向内网，不要直接暴露公网。
- LLM API key、钉钉 / 微信凭据只放在 `.env` 或运行时设置中；`.env` 已被 `.gitignore` 排除。
- CLI 默认在 `agent_workspace/<session>/` 中工作；任务说明指定可写的绝对路径（或命中白名单项目根）时会切换到该目录。Codex 默认 `workspace-write` 沙箱与白名单审批。
- `AGENT_HUB_ADMIN_TOKEN` 用于受保护的管理接口，未覆盖记事本读写和删除。多人网络环境下应在接入层限制整个服务的访问。
- 附件发送单文件上限 20MB；记事本与记忆是可读明文文件，注意数据目录权限。

## 许可证与商业授权

小满的自有程序代码按 [GNU Affero General Public License 第 3 版](LICENSE)（`AGPL-3.0-only`）发布。允许遵守许可条款的商业使用。修改后通过网络向用户提供交互服务时，须向这些用户显著提供免费获取该修改版对应源代码的途径。分发程序时请遵守许可证中的声明和源码提供要求。

如需在其他条款下使用小满的自有代码，例如闭源集成，可通过 [GitHub Issues](https://github.com/volsifly/agent-hub/issues) 联系维护者洽谈单独的书面商业授权。请勿在公开议题中披露商业机密。

第三方组件保留各自的许可条款，见 [Three.js 许可声明](static/mascot-three.LICENSE.txt) 等。上述代码授权不包含小满的品牌标识、角色形象、模型及影音素材。
