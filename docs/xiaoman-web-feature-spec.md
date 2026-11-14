# 小满网页版 功能说明文档（UI 设计输入）

> 依据：真实源码 `xiaoman-go/internal/server/`（路由）、`static/index.html`、`static/admin.html`、`static/event-api.html`、`xiaoman-go/internal/db/db.go`（表结构），并经 `curl --noproxy '*' http://192.168.27.4:8058/...` 对运行中服务（pm2 `agent-hub-go`）实测确认。生成日期 2026-11-14。

## 1. 产品定位与目标用户

一句话：**小满（Xiaoman）是个人开发者的多渠道 CLI Agent 调度员**——在同一个网页里用自然语言把编码任务派发给 Codex / CodeBuddy / OpenCode / OMP 等 CLI Agent，由调度 LLM 自动路由，任务在服务端独立执行、完成后自动汇报，并配套任务台账、工作区台账、定时任务、技能/记忆管理等多渠道（网页/钉钉/微信/事件 API）管理后台。

目标用户：管理多台 CLI Agent 的个人开发者/小团队（中文界面）。

## 2. 信息架构：页面与标签层级

服务监听 `192.168.27.4:8058`，共 **3 个 HTML 页面**，均无前端框架（原生 HTML/JS/CSS 单文件）：

```
小满网页版
├── ① 问答首页  GET /                （title：小满（Xiaoman）— CLI Agent 调度系统）
│   ├── 视图切换（左上固定）：[问答] [管理]
│   ├── 问答视图：会话线程（消息流 + 任务卡片 + 执行卡片）+ 底部输入坞
│   └── 管理视图：内嵌 <iframe src="/admin">（首次切入才加载）
├── ② 管理页  GET /admin             （title：小满管理页面；可带 token 鉴权）
│   ├── 概览
│   ├── Agent 管理
│   ├── 设置
│   ├── 任务
│   ├── 工作区
│   ├── 定时任务
│   ├── 运行日志
│   ├── Skills
│   ├── 记忆
│   └── 渠道
└── ③ 事件接口说明  GET /event-api.html（title：小满（Xiaoman）— 事件接口说明）
```

辅助路径：`/settings` → 302 到 `/admin#settings`；`/index.html` 等同 `/`；未知路径 SPA 兜底回 `index.html`；附件下载 `GET /files/{token}`。管理页所有数据走 `/admin/api/*`（可用 `X-Admin-Token` 头或 `?token=` 鉴权，未设 `AGENT_HUB_ADMIN_TOKEN` 时免鉴权）。

会话模型：网页与钉钉/微信等所有渠道**共用单一 `default` 会话线程**，每条消息带来源渠道标签（网页/钉钉/微信/邮件/事件/任务钩子/CI/系统）。

## 3. 页面明细：功能点、交互、数据来源

### 3.1 问答首页（`GET /`，`static/index.html`）

**布局**：全屏聊天流为主体；左上角「问答/管理」视图切换；右上角浮动层（半透明，hover 变实）：Agent 状态 chips、LLM 状态 chip、「事件接口」按钮；底部固定输入坞（附件按钮 📎 + 自增高文本框 + 发送按钮）；输入坞上方浮动文件 chip 条。

**核心功能点与交互**：

| 功能 | 交互 | 数据来源 |
|---|---|---|
| Agent 状态条 | 页面加载即拉取，chip 高亮已启用 agent（Codex/CodeBuddy/Claude/OMP/OpenCode），停用的显示「（已停用）」 | `GET /api/agents` |
| LLM 状态 chip | `LLM: <model>`（已配置，accent 色）或「LLM 未配置（@前缀模式）」 | 同上 `llm_configured/llm_model` |
| 历史消息分页 | 首屏 30 条；滚到顶（或顶部上滚轮）点「加载更早消息」按 `before_id` 游标翻页；失败可点击重试 | `GET /api/history?session_id=default&limit=30[&before_id=]`，`messages` 表 |
| 实时新消息 | 优先 SSE 长连（服务端每秒查增量、15s 心跳），断线退回 4s 轮询；按消息 id 去重 | `GET /api/stream`（SSE）/ `GET /api/messages?after_id=`，`messages` 表 |
| 发消息（无附件） | Enter 发送、Shift+Enter 换行；3 秒内同内容防重复提交；先渲染本地乐观气泡，随后任务卡片接管 | `POST /api/tasks {session_id, content}` → `tasks` 表，任务进队列异步执行 |
| 发消息（带附件） | 📎 选文件（可多个）→ chip 条预览/移除 → multipart 上传随消息派发 | `POST /api/tasks/upload`（multipart，上限 32MB 内存缓冲），文件入 `attachments` 表 |
| 任务卡片 | 「排队中/执行中/失败待重试/完成/失败/已取消」状态徽章 + 短 task_id（点击复制全 id）+「详情/取消」折叠区（错误信息 + 取消按钮）；1.5s 轮询直至终态 | `GET /api/tasks/{id}`、`DELETE /api/tasks/{id}`，`tasks` 表 |
| 任务恢复 | 刷新页面后自动恢复进行中任务卡片并继续轮询，提示「任务在服务端独立执行，刷新/关闭页面不影响进度」 | `GET /api/tasks/unfinished?session_id=` |
| 执行卡片（run-card） | 每条 assistant 消息下附 CLI 执行记录：agent 名 + 状态徽章（运行中/完成 N.Ns/failed·exit N）+ 命令行 + 可折叠实时输出 `<pre>` | 消息接口附带的 `runs`（`agent_runs` 表） |
| 消息气泡 | 用户右对齐（深蓝气泡）、assistant 左对齐带头像与「小满 · agent 名」；轻量 markdown 渲染（围栏代码块/行内代码/粗体）；附件渲染为 `/files/{token}` 下载链接；来源渠道小标签 | `messages` + `attachments` 表 |
| 系统提示 | 居中胶囊：空线程引导语（示例 `@codebuddy …`）、加载状态、错误气泡（派发失败/任务失败红色居中） | 前端生成 |
| 管理视图切换 | 点「管理」→ 全屏 iframe 加载 `/admin`（懒加载）；点管理页内「返回对话」切回 | `/admin` |

**发送后的完整体验**：乐观用户气泡 → 任务卡片（轮询）→ 完成后任务卡片移除 → 回执与完成汇报经增量通道进入线程（assistant 气泡 + run 卡片）。

### 3.2 管理页（`GET /admin`，`static/admin.html`）

顶部：logo + 「小满管理与设置」+「返回对话」按钮 + 10 个标签按钮（active 用主色填充）+ 右侧时钟。主体每标签若干卡片（`.card`），操作反馈统一右上/右下 toast（3.5s 自动消失），危险操作 `confirm()` 二次确认。

#### ① 概览（默认标签）
- 服务卡：running 徽章、PID、运行时长（分钟）、监听地址、运行时（API 字段仍叫 `python` 以兼容旧前端，Go 版填 `runtime.Version()`）、DB 路径。
- 调度 LLM 卡：Provider / Model / 是否已配置（未配置提示「@前缀直连模式」）。
- 任务队列卡：Workers、积压、最大尝试次数、任务状态分布（`pending:N running:N…`）、CLI 执行分布。
- 通道 / Agent 卡：钉钉启用状态、完成 hook URL、已启用 agents、Skills 目录、日志目录。
- 最近事件表：时间 / 事件名 / 内容（截断 80 字）。
- 数据来源：`GET /admin/api/overview`（聚合 `tasks`、`agent_runs`、`event_logs` 计数 + 最近 10 条事件）。

#### ② Agent 管理
- 表格：名称（label+name）/ 类型（CLI/ACP）/ 启用状态 / 实时状态（探测可执行文件：可执行/未找到）/ 操作（启用⇄停用）。
- 说明文案：只查可执行文件，不检测登录/额度；停用后新任务与排队任务不启动，已运行任务不受影响。
- 交互：「刷新状态」；每行启停按钮（PUT 后刷新表格）。
- 数据：`GET /admin/api/agents`、`PUT /admin/api/agents/{name}`（写 `data/settings.json` 的 agents 开关）。

#### ③ 设置
- 大模型卡：provider 下拉（openai_compatible / deepseek / dashscope）、model、api_key（密码框，已保存显示 ****、留空保持不变）、base_url、temperature（0–2）；「测试 LLM 连通」按钮 + 内联结果（绿/红）。
- 调度行为卡：CLI 超时秒数、上下文条数、Agent 摸底间隔（小时）。
- 「保存设置」→ 即时生效提示；支持 `#settings` hash 直达（`/settings` 跳转落地页）。
- 数据：`GET /api/settings`、`POST /api/settings`、`POST /api/settings/test/llm`（落 `data/settings.json`）。

#### ④ 任务
- 任务台账表：task_id 前 8 位+创建时间 / 状态徽章+尝试次数 / 内容（160 字）/ 结果或错误 / 关联 CLI 执行（每条 run 一行，含「详情」弹全文）/ 操作（重试、取消；`confirm()` 确认）。状态筛选下拉（6 态）+ 刷新。
- CLI 执行记录表（`agent_runs`）：# / Agent / 状态徽章 / 退出码 / 时间 / 关联任务 / 输出摘要 / 「全文」弹窗（模态 `<pre>`）。状态筛选（running/done/failed/queued/canceled/timeout/interrupted）。
- 数据：`GET /admin/api/tasks[?status=]`、`GET /admin/api/runs[?status=]`、`GET /admin/api/runs/{id}`、`POST /admin/api/tasks/{id}/retry`、`POST /admin/api/tasks/{id}/cancel`。

#### ⑤ 工作区（workspaces 台账，完整 CRUD）
- 列表表：名称（粗体）/ 绝对路径（不存在时路径前显示 ⚠，悬停说明）/ 用途摘要 / 常用 agent / 最近任务 / 更新时间 / 操作（查看、编辑、删除）。
- 分页：每页 20 条，上一页/下一页 + 「共 N 个工作区，本页 x-y」。
- 新增/编辑/查看共用**弹窗**（`#ws-modal`）：name（唯一必填）、path（必填，**手动输入绝对路径**）、summary、agents、last_task、task_desc 大文本域（≥170px）；弹窗顶部黄色警告条（path 不存在等 warnings）；点遮罩或 ESC 关闭；保存中禁用按钮；名称冲突 409 toast 报错；有 warnings 时保存后不自动关窗（让用户看到警告）。
- 「查看」= 只读模式展示 task_desc 全文；删除需**两次 confirm**（提示只删台账不动磁盘目录）。
- 数据：`GET /admin/api/workspaces?limit=&offset=`、`GET /{id|name}`（详情含 task_desc 全文 + warnings）、`POST`、`PUT|PATCH /{key}`（指针字段未传=保留原值）、`DELETE /{key}`；表 `workspaces`（name 唯一，409 `code=name_conflict`）。

#### ⑥ 定时任务（`scheduled_jobs`，时区 Asia/Shanghai）
- 列表表：# / 名称 / 类型（command/agent）/ 触发规则（cron 五段或 `interval:300`，附超时/session_key）/ 启停徽章 / 上次执行（+结果徽章）/ 下次执行 / payload（100 字）/ 操作（**立即执行**、禁用/启用、日志、删除）。
- 顶部调度器状态：运行中/未运行徽章 + backend + 时区。
- 新建表单卡：名称（唯一）、类型下拉、触发规则（placeholder 给出示例）、payload 文本域（command=shell 命令；agent=给小满的任务说明）、session_key（可选，agent 类复用 CLI 会话）、超时秒数（仅 command，默认 300）；创建成功 toast 显示下次触发时间并清空表单。
- 「日志」弹模态：该任务执行历史表（新→旧 20 条）：开始时间 / 触发（手动/周期）/ 状态徽章 / 退出码 / 耗时 ms / 输出尾部。
- 删除带 confirm（提示连同执行历史不可恢复，只想暂停用禁用）。
- 数据：`GET|POST /admin/api/schedules`、`POST /{id}/update`、`POST /{id}/run`、`DELETE /{id}`、`GET /{id}/runs`；表 `scheduled_jobs` + `scheduled_job_runs`。

#### ⑦ 运行日志
- 日志文件下拉（名称+大小 KB+修改时间）+ 行数输入（默认 200）+「查看」/「刷新列表」；只读尾部 `<pre>`（超 512KB 截断提示「仅显示尾部」，上限 800 行）。
- 数据：`GET /admin/api/logs`、`GET /admin/api/logs/view?name=&lines=`（读 `logs/` 目录）。

#### ⑧ Skills
- Skill 下拉（名称，标注 目录式/平铺）+ 表格（名称/文件/描述/修改时间）+ 目录说明（平铺 `*.md` 与 `<name>/SKILL.md` 均加载，即时生效）。
- 编辑器：选中后展开文本域 + 「保存（自动 .bak 备份）」；confirm 确认；保存即时生效。
- 数据：`GET /admin/api/skills`、`GET /admin/api/skills/view?path=`、`POST /admin/api/skills/save`（`data/skills/`）。

#### ⑨ 记忆
- 文件下拉：`memory.md`（长期记忆）/ `AGENTS.md`（核心记忆/默认提示词）；加载/保存按钮；大文本域；保存自动 `.bak` 备份，confirm 确认；下方显示实际路径；提示「修改即时生效（调度员每次事件处理时重新读取）」。
- 数据：`GET /admin/api/memory`、`POST /admin/api/memory/save`。

#### ⑩ 渠道
- 微信卡：接入状态徽章（已接入/未接入，含「在线」）+ 检测时间；键值网格：通道开关、接入层 transport、接入层可用、连接状态、协议实现（ilink）、登录态、插件/宿主 openclaw、出站 webhook、回调 token、最近错误。
- 二维码位（180×180 虚线框）：已登录显示 ✓ 文案；有待生成 url 时给「打开微信登录链接 ↗」；否则占位说明原因；「刷新二维码」按钮。右侧接入步骤有序列表（6 步，后端下发）。
- 钉钉卡：接入状态徽章；键值网格：凭据齐全、通道启用（Stream 长连接）、绑定文件存在性；启用开关 + app_key / robot_code / app_secret（掩码，留空保持不变）；「保存钉钉配置」（保存后通道自动重连）+「测试钉钉连接」+ 内联结果。
- 数据：`GET /admin/api/channels`、`POST /api/wechat/qrcode/refresh`、`GET /api/wechat/status`、`GET /api/dingtalk/status`、`GET|POST /api/settings`、`POST /api/settings/test/dingtalk`。

### 3.3 事件接口说明页（`GET /event-api.html`）

静态文档页（深色卡片式）：接口概览（`POST /api/events` 落 `event_logs` 表并进事件总线）、请求体字段表（event_name/content 必填，channel/type/source/timestamp/session_id/payload/metadata 可选，各字段长度限制）、curl 与 Go 调用示例、响应示例（200/400 JSON）、常见问题。顶部「← 返回对话页」「管理与设置」链接。入口：问答首页右上「事件接口」按钮（见 §5 缺口 1）。

## 4. 关键跨页面流程

### 4.1 任务派发 → 完成汇报（核心闭环）
1. 用户在问答页输入（可带附件）→ `POST /api/tasks`（立即返回 task_id，状态 pending）。
2. 前端出任务卡片并 1.5s 轮询 `GET /api/tasks/{id}`；服务端任务队列（默认 2 workers，最多 3 次尝试）调度。
3. 路由：`@前缀` 直连指定 agent；否则调度 LLM 判定 agent / 直接答复 / `[静默]`。
4. CLI 执行，产出实时写入 `agent_runs`（run 卡片随消息增量出现）。
5. 完成钩子回投事件 → 管线落账（更新 `agent_runs`、拉起同 session 排队任务）→ 调度员生成完成汇报 → assistant 消息落 `messages` → SSE/轮询推回问答页线程；失败走重试/熔断并有程序化汇报。全流程不依赖页面存活。

### 4.2 新增工作区 → 台账被 Agent 感知/自动更新
1. 管理页「工作区」→「＋ 新增工作区」弹窗手填 → `POST /admin/api/workspaces`（path 不存在仅 warnings，仍保存；name 冲突 409）→ 列表即时刷新。
2. 调度员侧工具（`internal/dispatcher/tools.go`）：`list_workspaces` / `find_workspace` / `upsert_workspace`（**要求 path 真实存在**，比管理页严格）/ `touch_workspace`（更新 last_task/summary）/ `read_workspace_task` / `update_workspace_task`——Agent 干活后可自动把「最近任务、用途摘要、任务说明」写回台账。
3. 回到管理页刷新即可看到 Agent 更新的 summary/last_task/task_desc（双写同一 `workspaces` 表，无缓存）。

### 4.3 定时任务创建 → 执行历史
1. 管理页「定时任务」表单创建 → `POST /admin/api/schedules`（cron 或 interval，最短 10 秒）→ toast 返回下次触发时间。
2. 到点（或点「立即执行」）执行：command 直接跑 shell（超时默认 300s）；agent 类型呼叫小满走任务链路；结果写 `scheduled_job_runs`，`last_run_at/last_status/next_run_at` 回写列表。
3. 「日志」弹窗看执行历史；「禁用」保留配置，「删除」连历史一起清。

### 4.4 外部事件 → 会话线程
外部系统 `POST /api/events`（文档见事件接口页）→ 落 `event_logs` → 进事件总线 → 调度员判断回复则 assistant 消息进入 `default` 线程 → 问答页实时出现；管理页概览「最近事件」可见。

### 4.5 设置变更 → 全链路生效
设置标签保存 `llm/behavior`（或渠道卡的 dingtalk）→ `POST /api/settings` 落 `data/settings.json` 即时生效；钉钉配置保存后通道自动重连；`api_key/app_secret` 掩码回显、留空保持不变；「测试 LLM/钉钉」给出内联绿/红结果。

## 5. 现状与缺口（已知体验问题，UI 设计应针对性解决）

1. **「事件接口」按钮失效**：问答页右上按钮 `location.href='/docs/event-api'`，但该路径不存在，SPA 兜底落回首页；实际页面在 `/event-api.html`。设计稿应给出固定正确的入口。
2. **工作区路径只能手填**：新增/编辑弹窗 path 为纯文本输入，无目录浏览/补全；path 打错只能靠保存后的 ⚠ 警告发现。**当前代码没有目录浏览组件，也没有「AI 更新摘要」按钮**（摘要更新目前依赖 Agent 通过 `touch_workspace` 等工具回写，管理页无手动触发入口）——若设计稿要这两个能力，属于新功能设计而非现状。
3. **弹窗体系混用**：工作区用内置 `.modal`（支持 ESC/遮罩关闭、警告条），任务 run 详情与定时任务历史用运行时 `openModal` 动态弹窗（仅遮罩关闭、无 ESC），confirm/toast 原生样式与页面风格割裂。设计稿应统一弹窗/反馈体系。
4. **深色主题、无响应式保证**：两页 CSS 各自维护一套变量（`#0f1420` 与 `#0f1117` 两套深色底），视觉不统一；表格在窄屏横向溢出无处理；管理页 `max-width:1200px` 居中而问答页全宽。
5. **额度无 UI**：后端有 `GET /api/quota`（GLM 5h 窗口/Codex 5h+周额度百分比）与 `POST /api/quota/cleanup`，但两个页面都没有额度展示——是明确的可设计增量（额度面板）。
6. **无会话管理 UI**：后端有 `/api/agent_sessions*` 四个接口（CLI 会话复用表），前端无入口。
7. **消息渲染轻量 markdown**：仅代码块/行内代码/粗体/换行，无列表/标题/表格/链接渲染；长输出 `<pre>` 最大高度 220px 滚动。
8. **概览卡「Python」字段**：API 字段名为兼容旧页面保留，但管理页展示文案已改为「运行时」，Go 版填 Go 版本号。
9. **设置页 nonce 细节**：agent 停用文案「不检测登录、额度或模型服务」与概览页 LLM 卡并存，状态语义分散在多处（首页 chips、Agent 管理、概览），缺少统一状态中心。
10. **渠道页信息密度高**：微信卡含 10+ 键值项 + 步骤列表 + 二维码，信息架构未分组折叠；钉钉表单与设置页 LLM 表单风格一致但分居两标签。

## 6. 视觉与设计要点（给设计稿的硬约束与方向）

**硬约束**：浅色主题（本次设计目标）+ 必须有标志性主色系；中文界面；桌面优先（≥1280px，表格型管理页可到 1440px+），需兼顾窄屏的表格滚动策略；信息密度高（表格、键值网格、日志/代码文本是主角），设计要为「长时间盯着的运维台」服务。

**现状基调（供对比）**：当前两页均为深色（底 `#0f1420`/`#0f1117`，主色 `#4f8cff`/`#5b8cff`，辅紫 `#7c6bff`），状态色 绿 `#3fbf6f` / 红 `#e06456` / 黄 `#e0a83f`；字体 `PingFang SC / Microsoft YaHei` 14px，等宽 `JetBrains Mono/Consolas`；圆角 5–12px，徽章全圆。浅色稿需整族换算，不可局部反色。

**配色方向建议（浅色 + 主色系）**：
- **主色（品牌/标志性）**：青蓝 Blue 500 `#3B82F6` 一族——主按钮、激活标签、链接、focus 描边、运行中状态；hover `#2563EB`，浅底 `#EFF6FF`。如需与「小满」logo 呼应可在同色相内微调（如偏青的 `#2F7CF6`），关键是**全站只用一个主色相**。
- **辅色（点缀，克制使用）**：紫 Violet 500 `#7C6CEF` 仅用于「Agent 执行中」的品牌动效/渐变 second stop（现状 send 按钮即蓝→紫渐变，可保留为品牌记忆点），不做大面积铺色。
- **背景与卡片**：页面底 `#F5F7FB`（冷灰，衬卡片）；卡片/侧栏 `#FFFFFF`，描边 `#E2E8F0`，阴影 `0 1px 2px rgba(15,23,42,.05)`；弹窗遮罩 `rgba(15,23,42,.45)`。
- **文字**：主文字 `#1E293B`，次级 `#64748B`，占位/禁用 `#94A3B8`；代码/路径/ID 一律等宽字体 + 浅底块（`#F1F5F9`，代码块深底 `#0F172A` 反白保留终端质感）。
- **状态色（沿用语义，浅色化）**：成功 `#16A34A`（底 `#DCFCE7`）、失败/危险 `#DC2626`（底 `#FEE2E2`）、警告/重试 `#D97706`（底 `#FEF3C7`）、运行中/排队 = 主色（底 `#DBEAFE`）、取消/禁用 = 中性灰（底 `#F1F5F9`）。徽章统一「浅底深字」胶囊式，桌面表格状态列即扫即读。
- **字体与字号层级**：中文 `-apple-system, "PingFang SC", "Microsoft YaHei", sans-serif`；正文 14px/1.6，页面标题 18px semibold，卡片标题 15px，表格与辅助文字 13px/12px，日志/代码 12px 等宽。数字（额度百分比、时长、次数）建议 tabular-nums。
- **圆角与间距层级**：控件 6px、卡片 10px、弹窗 12px、徽章/胶囊 999px；间距基准 4 的倍数（卡片内 16、卡片间 12–16、页面留白 20–24）。
- **组件语义映射**：主导航 = 顶部标签条（管理页 10 标签，激活态主色填充或主色下划线二选一并全站统一）；表格操作列用描边小按钮（危险操作红色描边）；toast 固定右下（成功白底主色描边，错误红描边）；首页气泡保留「用户右蓝底/assistant 左白底描边」的对话范式；run/task 卡片做成可复用的「执行卡」组件（头部 agent+状态徽章+命令行，折叠体为终端块）。
- **亮暗一致性建议**：设计稿先出浅色为主版本；CSS 变量沿用现有命名（`--bg/--card/--line/--fg/--dim/--acc/--ok/--err/--warn`）便于以后暗色一键适配，交付时给出两套变量对照表。

## 7. 附：接口清单（页面 → API → 数据表）

**主服务 API（28 条路由）**：`GET /api/health`；`GET /api/agents`；`GET|POST /api/events`；`GET /api/history`；`GET /api/messages`；`GET /api/stream`(SSE)；`POST /api/tasks`；`POST /api/tasks/upload`；`GET /api/tasks/unfinished`；`GET|DELETE /api/tasks/{id}`；`GET /api/agent_sessions`；`GET /api/agent_sessions/{row_id}`；`POST /api/agent_sessions/{row_id}/close`；`POST /api/agent_sessions/stop`；`GET|POST /api/quota`、`POST /api/quota/cleanup`；`GET|POST /api/settings`；`POST /api/settings/test/llm`；`POST /api/settings/test/dingtalk`；`GET /api/dingtalk/status`；`POST /api/dingtalk/callback`；`GET /api/wechat/status`；`POST /api/wechat/callback`；`GET /api/wechat/qrcode`；`POST /api/wechat/qrcode/refresh`；`GET /files/{token}`。

**管理 API（29 条路由，均可带 token）**：agents `GET|PUT`；channels `GET`；overview `GET`；tasks `GET`、`GET /{id}`、`POST /{id}/retry`、`POST /{id}/cancel`；runs `GET`、`GET /{id}`；workspaces `GET|POST`、`GET|PUT|PATCH|DELETE /{id|name}`；schedules `GET|POST`、`POST /{id}/update`、`POST /{id}/run`、`DELETE /{id}`、`GET /{id}/runs`；logs `GET`、`GET /view`；skills `GET`、`GET /view`、`POST /save`；memory `GET`、`POST /save`。

**数据表（SQLite `data/agent_hub.sqlite3`）**：`messages`（会话线程）、`tasks`（任务台账）、`agent_runs`（CLI 执行记录）、`attachments`（附件，token 下载）、`workspaces`（工作区台账）、`workspace_memory_imports`（记忆导入去重）、`agent_sessions`（CLI 会话复用）、`quota_snapshots`（额度快照）、`event_logs`（事件）、`scheduled_jobs` + `scheduled_job_runs`（定时任务与执行历史）。配置文件：`data/settings.json`；Skill/记忆为文件（`data/skills/`、`memory.md`、`AGENTS.md`）。
