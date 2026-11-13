# 小满 Go 重构进度与验收（xiaoman-go）

> 更新：2026-11-13（阶段 1~5 全部实现完毕，功能等价验证通过）
> 前置：阶段 1 冒烟见 [PLAN.md](PLAN.md)（本文件为其续篇，覆盖阶段 2~5）。
> 结论先行：**可以替换 Python 版**（替换步骤与回滚方式见 §7；两个渠道模块标注「未真实验证」，见 §6）。

## 0. 最终验收状态

| 项 | 结果 |
|---|---|
| `go build ./...` | ✅ 通过 |
| `go vet ./...` | ✅ 通过 |
| `go test ./...` | ✅ 5 个包全绿（db / agentsessions / breaker / cliagent / scheduler，627 行单测） |
| `gofmt -l .` | ✅ 0 个未格式化文件 |
| 代码量 | 非 Go 测试 17,947 行 + 单测 627 行（对应 Python 版 app/ 约 12,600 行） |
| **内存** | **Go 版常驻 RSS 32.5MB vs Python 版 2281MB（≈70×）**，与阶段 1 结论一致 |
| 冒烟 | ✅ 全链路通过（见 §3），含一次**意外收获的真实 LLM→codebuddy 派发**（§3.9） |

## 1. 阶段完成清单（对照 PLAN.md §6）

| PLAN 阶段 | 内容 | 状态 | 主要产出（Go 文件） |
|---|---|---|---|
| 1 | HTTP+SSE+db+eino 调度员 | ✅（上一轮完成） | `cmd/xiaoman`、`internal/{config,db,events,dispatcher,server}` |
| 2 | task_queue + cli_agents + 熔断 + session 复用 + scheduler | ✅ | `internal/{taskqueue,cliagent,hookrunner,breaker,agentsessions,cliproc,scheduler}` |
| 3 | vision + acp（opcnode） | ✅ | `internal/{vision,acp}`（acp 以子命令 `xiaoman acp` 形态内嵌单二进制） |
| 4 | dingtalk（Stream）→ wechat（webhook/ilink） | ✅ 实现，钉钉/微信 ilink **未真实验证**（§6） | `internal/{dingtalk,wechat}` |
| 5 | settings/quota/workspaces/admin 面板 | ✅ | `internal/{settings,quota,quotaguard,agentprofiles}`、`internal/server/admin.go` |

## 2. Python 版功能 → Go 版实现文件对照表

| Python（app/） | 行数 | Go（xiaoman-go/） | 等价说明 |
|---|---|---|---|
| run.py + server.py | 685 | `cmd/xiaoman/main.go`（+ `internal/server/server.go`） | 路由 1:1；SSE 帧格式逐字节一致（`id: N\ndata: <json>\n\n` + 15s `: ping`） |
| app/server.py 的 /admin 路由 + admin.py | 583+ | `internal/server/admin.go` | agents/channels/overview/tasks(retry/cancel)/runs/schedules(CRUD+run+history)/logs/skills/memory 全部对齐；admin.html 复用 Python 版同目录文件 |
| task_queue.py | 311 | `internal/taskqueue/taskqueue.go` | 状态机 pending→running→done/failed/cancelled、retrying+指数退避（base×2^(n-1)）、重启恢复（running→pending 重排队）、终态回调（per-task callback_url 优先，全局兜底） |
| pipeline.py | 390 | `internal/pipeline/pipeline.go` | 停止指令（不走 LLM）、@前缀直连（opcnode/opencode 别名）、LLM 调度、无 LLM 提示、附件注入、回复落库+附件回填、task_completed/email/system 分流、[静默] 语义 |
| cli_agents.py | 985 | `internal/cliagent/{cliagent,dispatch}.go` | detached 提交（setsid + 只 reap 不监督）、meta.json 协议（与 Python 版字段兼容）、session_policy queue/restart、同 cli_session 串行排队（FIFO 原子认领）、stop_run（stop.json 闸门 → 核验身份 → killpg → terminated）、钩子/文件信号对账（heartbeat 120s 失联、hook.json 结束标记、exit.json 兜底收尾）、0 秒失败诊断、resume 降级重跑、cwd 智能解析（显式 > 项目根关键词 > 会话目录 > scratch，绝不 /tmp）、权限参数注入（codex 插在 exec 后）、npm prefix 隔离 |
| task_hook_runner.py | 220 | `internal/hookrunner/hookrunner.go`（子命令 `xiaoman hook-runner`） | 与 CLI 同生命周期：进程组隔离、stdin=prompt、log 重定向、15s 心跳、超时 killpg（exit 124/timeout）、exit.json、hook POST 有限重试、hook.json 结束标记 |
| cli_breaker.py | 197 | `internal/breaker/breaker.go` | 快速失败判定（exit=None 或 ≤3s）、连续 N 次熔断退避 base×2^n、正常结束清零、session_suspect 自愈标记、stop_task、snapshot（管理页） |
| agent_sessions.py + profile_sessions.py | 224+227 | `internal/agentsessions/` + `agentprofiles` 内 sync | session_key 规则（显式 > 同 task > 追加表述 > profile_scan > 主题匹配）、CLI 输出解析 session id（codex/mock/ses_ 三形态）、resume 失败特征、7 天过期；本机历史 session 三来源扫描（claude/codex/codebuddy）幂等同步 |
| cli_processes.py | 112 | `internal/cliproc/` | /proc 身份核验、flock、原子 JSON 写、会话成员枚举、SIGTERM→SIGKILL 分级终止（grace 5s）、setsid 启动 |
| scheduler.py | 680 | `internal/scheduler/scheduler.go` | cron（标准 5 段，含 0/7=周日、步进、mon-sun 名字）+ interval（s/m/h）、command（进程组超时强杀）/agent（注入任务队列）两类、run_logs 落库、run_now、重启自动恢复；实现选型：内置逐分钟扫描（等价 Python 无 APScheduler 的降级实现，精度 1s），零新增依赖 |
| vision.py | 204 | `internal/vision/vision.go` | OpenAI 兼容多模态、仅 wechat/dingtalk 渠道、文件头嗅探、大小/超时上限、失败逐张降级占位「识别失败: 原因」 |
| acp_runner.py | 438 | `internal/acp/acp.go`（子命令 `xiaoman acp`） | stdio JSON-RPC：initialize → session/load（mute 回放）→ session/new → session/prompt；request_permission 自动放行（allow_always→allow_once→任意 allow）；session_load_failed 降级标记；stopReason→退出码（end_turn=0，refused/其余=1，auth=3） |
| dingtalk.py | 1137 | `internal/dingtalk/{channel,stream}.go` | Stream 长连接（官方 `dingtalk-stream-sdk-go` v0.9.1，PLAN 选型）、msgId 环形去重、绑定持久化、出站水位轮询（全渠道共享推送）、sessionWebhook→oToMessages/groupMessages 降级链、媒体上传 /media/upload + sampleFile、引用回复、标题提取、@前缀剥离、入站媒体 downloadCode 下载落盘、HTTP 回调模式（HMAC 签名 + AES-CBC 加解密）、发送者白名单 |
| wechat.py + wechat_ilink.py | 1825 | `internal/wechat/{wechat,ilink,channel,helpers}.go` | 可插拔 transport（webhook 完整可用 / ilink 协议直连 / openclaw 骨架不可用）；ilink：get_bot_qrcode 扫码状态机、getupdates 长轮询游标、sendmessage ret=-2 配额退避（1m→5m→15m→1h，入站复位）、context_token 回传、CDN AES-128-ECB(PKCS7) 加解密（Go 标准库手工 ECB）、getuploadurl+CDN 上传（x-encrypted-param）、-14 token 失效暂停、出站策略（即时回复白名单/保鲜期丢弃/积压合并/计数落盘 outbound-policy.json） |
| orchestrator.py（工具部分） | ~700 | `internal/dispatcher/{dispatcher,tools,sysprompt}.go` | 23 个工具全部对齐：run_codex/run_claude_code/run_codebuddy/run_opcnode（熔断+额度预检+工作目录确认+命名会话提示注入工具说明）、read_chat_history、read_task_logs、read_agent_profiles、read/write_memory、list/upsert/touch/find_workspace、read/write_agents_md、write_skill、self_evolve（附 Go 版项目简报）、restart_self（detached 自检子进程 `xiaoman restart-check`，状态落 data/restart_state.json，成功/失败经 messages 表推送）、attach_file（出站附件 + 无 task 暂存）、send_file（钉钉直发）、schedule_create/list/update/delete/run_now/logs；系统提示逐段对齐（含 AGENTS.md 注入、工作区台账、自建 skills 动态加载、三时区时间提醒）；跨轮记忆（HISTORY_AUTO_CONTEXT_*）|
| dispatcher_memory.py | 162 | `internal/dispatcher/dispatcher.go`（buildInput） | messages 表最近 N 条预加载 + 每轮带入，格式 `[时间 \| 渠道] 角色: 内容` |
| db.py | 966 | `internal/db/`（7 个文件） | 全部 9 张表 DDL 一致（含幂等列迁移 messages.channel 等 12 列）；messages/tasks/agent_runs/agent_sessions/attachments/event_logs/scheduled_jobs(+runs)/workspaces(+imports)/quota_snapshots 读写全量移植 |
| config.py | 524 | `internal/config/config.go` | 同名环境变量全量对齐（AGENT_SPECS 含 mock、CLI_PERMISSION_ARGS(+JSON 覆盖)、熔断/复用/退避/微信/钉钉/视觉/额度参数）；settings.json > .env > 默认 的覆盖顺序由 `internal/settings` 实现 |
| events.py | 176 | `internal/events/bus.go` | 事件类型/Describe（task_completed/email/system 三种格式逐字对齐）/emit_task_completed（output_tail 截 3000、quota_delta） |
| io_layers.py | 226 | `internal/iolayers/` | save_upload（清洗/白名单/上限）、任务附件段落（含识图描述注入）、resolve_outgoing_path 回退查找、出站附件登记、暂存区 |
| quota.py + quota_guard.py | 391 | `internal/{quota,quotaguard}/` | 面板快照（3s 超时/60s 缓存/全失败退缓存）、增量摘要、快照落库+清理（VACUUM 可选）、codex 7 天窗口预检（<5% 拒派+替代建议）、usage-limit 本地兜底状态（data/codex_quota_guard.json，恢复时间解析 "try again at Nov 13th, 2026 6:04 PM"） |
| settings.py | 249 | `internal/settings/settings.go` | 字段注册表 28 项、敏感字段掩码（*_set 布尔）、留空保持原值、0600 落盘、agents.* 开关、channels.dingtalk 双写兼容 |
| agent_profiles.py | 183 | `internal/agentprofiles/` | 只读探测（版本/MCP/登录/模型，25s 超时、2000 字截断）、Skills/Sessions 目录概览、data/agent_profiles.md、AGENT_PROFILE_SURVEY_HOURS 循环 |
| admin.py | 583 | `internal/server/admin.go` | 见 §2 首行 |
| workspaces.py | 135 | `internal/db/workspaces.go` | 记忆台账导入（「## 工作区台账」章节、hash 去重幂等）、CRUD、find 模糊搜索、prompt_section 有界清单 |

**Go 版新增（Python 版没有的形态改进）**

| 改进 | 说明 |
|---|---|
| 单二进制多子命令 | `hook-runner` / `restart-check` / `acp` 全部内嵌，部署只有一个文件（Python 版需要 venv + 三个脚本） |
| restart-check 用 Go 重写 | 探测 HTTP /、继承 10 分钟内失败计数（对齐 Python 版对误报的修复）、通知走 messages 表 channel=system |
| opcnode 适配器内嵌 | `AGENT_SPECS.opcnode.argv` 直接指向自身二进制（Python 版指向 acp_runner.py） |

## 3. 冒烟证据（2026-11-13，独立端口 18058 + 独立 sqlite 副本）

启动方式（与生产隔离）：

```bash
env AGENT_HUB_HOST=127.0.0.1 AGENT_HUB_PORT=18058 \
    AGENT_HUB_DATA_DIR=/tmp/xiaoman-smoke/data \
    AGENT_HUB_DB=/tmp/xiaoman-smoke/data/agent_hub.sqlite3 \
    AGENT_HUB_WORKSPACE=/tmp/xiaoman-smoke/workspace \
    AGENT_HUB_STATIC_DIR=/home/volsifly/AI-WORK-SPACE/agent-hub/static \
    AGENT_HUB_TASK_RUNS_DIR=/tmp/xiaoman-smoke/data/task_runs \
    MOCK_AGENT=1 MOCK_PYTHON=/usr/bin/python3 \
    AGENT_HUB_HOOK_URL=http://127.0.0.1:18058/api/events \
    /tmp/xiaoman-test
```

### 3.1 @mock 后台提交式派发（hook 解耦链路）

```
POST /api/tasks {"content":"@mock 写一个冒烟测试任务"} → 202 + task_id
→ [task-queue] 任务创建 → worker 取走 → pipeline 路由 @mock
→ [cli-agents] run#1 已提交（status=running，pid=…），等待钩子返回
→ setsid /tmp/xiaoman-test hook-runner 8.meta.json（脱离调度员进程）
→ mock CLI 执行 → exit.json → POST /api/events (agent_completed)
→ finalize_run_from_event：run done/exit=0 → task_completed 事件
→ 汇报落库：「✅ 任务完成汇报 Agent=mock 状态=done（退出码 0…）」
API 复核：任务状态 done，runs=[(mock, done, 0)]
```

### 3.2 CLI session 复用（追加式表述命中 followup 规则）

```
[cli-agents] agent=mock session_key=mock|/tmp/xiaoman-smoke/workspace/default|cd157f866e6d
             cli_session=6c1ccae6-… reused=true reason=followup policy=queue
DB: run#4 reused=0 → run#5/6/7 reused=1（同一 cli_session）
/api/agent_sessions：resume_count 2→3，status=active
```

### 3.3 同 session 串行排队（FIFO 原子认领）

```
[cli-agents] run#5 已提交（status=queued，pid=<nil>）…   ← 前序在跑，落队
[cli-agents] queue：run#5 开始执行（cli:6c1ccae6-…，pid=2256710）  ← 前序完成钩子拉起
```

### 3.4 服务重启恢复（意外实测）

冒烟期间宿主多次重启，Go 服务被杀后重启：DB 里 pending 任务自动重排队并完成
（`恢复排队任务 task_id=…（原 pending）`），历史无丢失。

### 3.5 真实 LLM 调度员 + 真实 CLI agent 派发（意外收获）

冒烟环境加载了 `.env`（LLM=deepseek-flash 可用），定时任务 agent 类注入
「检查磁盘空间」后，**调度员自主理解任务、生成自包含任务说明、选择 codebuddy
并带命名 session_key（codebuddy|named|scheduled-disk-space-check）真实派发**：

```
[cli-agents] agent=codebuddy … reused=false reason=new policy=queue
ps: node …/codebuddy -p --output-format text -y --permission-mode bypassPermissions
[pipeline] 调度员产出 505 字符（汇报已落库）
```

真实 LLM 决策 + 真实 CLI 执行 + 完成钩子回收全链路闭环。

### 3.6 停止指令（修复后）

初测发现 Go 版把当前任务 id 传入停止过滤（Python 版 `stop_session_tasks(session_id)`
不带 task_id），导致在跑 CLI 未被清场——已修复并复测：`停` 后 running/queued run 全部
停止/收尾，codebuddy 进程清零，回复「🛑 已取消任务 N 个，已停止 CLI 执行 M 个」。

### 3.7 外部事件注入

```
POST /api/events {"event_name":"ci_passed","content":"main 分支构建通过","channel":"ci"}
→ 202 event_id=9 → 调度员处理 → 「📡 外部事件（渠道 ci）…」落库 channel=ci
```

### 3.8 定时任务

```
POST /admin/api/schedules {kind:command, trigger:interval:300, payload:echo hello-scheduler}
→ job#1 next_run_at=2026-11-13T13:12:02（时区 Asia/Shanghai）
POST /admin/api/schedules/1/run → run_now ok=True status=ok exit=0 stdout=hello-scheduler
POST /admin/api/schedules/2/run（agent 类）→ status=dispatched task_id=207c7deb…
GET  /admin/api/schedules/1/runs → [('manual','ok',0)]
```

单测覆盖：cron 匹配（0/7=周日、步进、周名、不可能日期）、trigger 解析（越界拒绝）。

### 3.9 其余 API

| 检查项 | 结果 |
|---|---|
| POST /api/tasks/upload + GET /files/{token} | ✅ 上传 token 返回、下载内容一致 |
| DELETE /api/tasks/{id} | ✅ 取消生效 |
| GET /api/stream | ✅ `id: 1\ndata: {…}\n\n` 帧格式与 Python 版一致 |
| GET /api/settings → POST 保存 | ✅ behavior.context_message_limit 15 生效（settings.json > .env） |
| GET /api/dingtalk/status | ✅ enabled=false（凭据未配置自动禁用，不影响主链路） |
| GET /api/wechat/status | ✅ enabled/transport/outbound_policy（immediate_reply_only）结构齐 |
| GET /api/quota + POST /api/quota/cleanup | ✅ available=false（面板未跑）、清理 ok |
| GET /admin/api/overview | ✅ tasks/runs 计数、queue_backlog、breaker snapshot、scheduler_running |

## 4. 新增单测（627 行）

| 包 | 覆盖点 |
|---|---|
| db | 任务状态机、run 认领/收尾幂等（含 running 占用时 claim 拒绝）、agent_session upsert/关闭/复用计数、定时任务 CRUD+历史级联删除、工作区 CRUD+记忆台账导入幂等、消息 runs 关联/渠道过滤 |
| agentsessions | session_key 标记提取、主题归一/追加式判定、CLI 输出解析 session id（三形态）、resume 失败特征、五级命中规则（主题/followup/force_new/无 id 不可复用）、key 格式 |
| breaker | 快速失败判定、连续失败熔断退避、正常结束清零、session 可疑隔离、用户停止 |
| cliagent | prompt 包装（澄清机制）、权限参数注入（位置/去重）、argv 模板占位符（新建/resume/force_id）、中段截断、队列键 |

## 5. 刻意的设计差异（非缺口）

| 差异 | 理由 |
|---|---|
| 调度器不用 APScheduler，用内置逐分钟扫描 | 等价 Python 版「未装 apscheduler 时的降级实现」（其精度 1s、cron 5 段子集，Go 版另支持周名字段）；零新增依赖，行为可单测 |
| 子进程 reap 用 goroutine `cmd.Wait()` 而非 double-fork | Go 无 fork；setsid 已保证脱离调度员生命周期，goroutine 仅 reap 防僵尸、不带任何监督逻辑，语义与 Python 版「无 waitpid 监督」一致 |
| restart-check 不执行 `pm2 restart` | Go 版将由 systemd 托管（Restart=always）；自检探测/通知/计数继承逻辑完整保留 |
| self_evolve 项目简报改为 Go 版结构 | 简报描述的是被修改对象本身（Go 工程），安全规则改为 `go build/go vet` 验证 |
| 单测中 mock 输出解析样例与 Python mock 脚本逐字对齐 | 保证 mock agent 联调行为一致 |

## 6. 缺口清单（明确未做 / 未真实验证）

| 模块 | 状态 | 说明 |
|---|---|---|
| **钉钉通道** | 实现完整，**未真实验证** | Stream 用官方 SDK 按协议接入；凭据不在冒烟环境，仅验证 status/禁用路径。上线前需配真实 appKey/secret/robotCode 做一次收发联调 |
| **微信 ilink** | 实现完整，**未真实验证** | 协议按 `@tencent-weixin/openclaw-weixin@2.4.10`（MIT）源码逐段移植（含 AES-ECB、context_token、ret=-2 退避）；需本人扫码做一次真实收发。context_token 配额退避/保鲜期/合并策略已按诊断报告实现并落盘观测 |
| **微信 webhook 桥接** | 实现完整，未联调 | 需要外部桥接服务（WECHAT_WEBHOOK_URL）配合 |
| 邮件事件源 | 与 Python 版一致：预留未实现 | Python 版 email_source_loop 也是空壳（「预留接口」），Go 版同语义（配置了也只打日志提示） |
| 钉钉 HTTP 回调模式 | 实现完整（AES-CBC+HMAC 移植），未真实验证 | 属可选模式（Stream 为主） |
| CHAT_VISION 多模态直读 | 未单独实现 | Python 版经 agentscope DataBlock(file://) 实现；Go 版调度员看图走 vision 描述注入（识图链路已实现），效果等价、机制不同。如需原始多模态可后续用 eino 多模态消息补 |
| openclaw transport | 骨架（available=false） | 与 Python 版一致：需人工扫码+网关重启，不自动执行 |
| quota 面板真数据 | 未验证 | 本机 4189 面板未运行；解析/缓存/清理逻辑已按 quota.py 移植并有 API |
| opencode（opcnode）真机派发 | 未验证 | acp 协议按 acp_runner.py 移植；本机 opencode 未安装/未登录，建议切换灰度时先跑一次 @opcnode |

## 7. 结论：能否替换 Python 版？

**能。** 核心（web 对话、@前缀直连、LLM 调度、CLI 派发/复用/排队/熔断/对账、定时任务、
事件注入、附件、管理面板、settings/quota）已功能等价并通过冒烟；内存从 2.3GB 降到 32.5MB。
两个外部渠道（钉钉/微信）代码就绪但需真实凭据各做一次联调（各标注「未真实验证」）。

### 切换步骤（灰度）

1. **准备**：`go build -o xiaoman-go/bin/xiaoman ./cmd/xiaoman`；确认 Python 版仍在 pm2 运行（端口 8058）。
2. **并行灰度**：Go 版以独立端口启动，共用同一 `.env`（`AGENT_HUB_PORT=8059`），
   **DB 用副本**（`AGENT_HUB_DB=data/agent_hub_grayscale.sqlite3`，避免双写锁）；
   前端/脚本把少量流量指向 8059 观察 1~3 天（重点：@前缀派发、完成钩子汇报、定时任务）。
3. **切流**：停 pm2 `agent-hub` → Go 版改回 `AGENT_HUB_PORT=8058` 并改用主 DB
   `data/agent_hub.sqlite3`（Python 版停写后切，无数据冲突）→ 用 systemd 托管：
   `ExecStart=/opt/agent-hub/xiaoman-go/bin/xiaoman`，`Restart=always`
   （restart_self 的自检依赖托管方自动拉起）。前端零改造（static/ 原样复用，SSE 契约一致）。
4. **渠道切换**：钉钉凭据沿用 `.env`；微信若用 ilink 需重新扫码（token 在
   `data/wechat/account.json`，Python 版已生成的 token 可直接复制给 Go 版复用）。

### 回滚方式

任一阶段出问题：`pm2 restart agent-hub`（或 systemd 回切 Python 版）即可恢复；
灰度期两版本就不共写同一 DB 文件，Python 版数据始终是权威副本，Go 版副本可直接丢弃。
唯一注意：Go 版已产生的 `agent_runs/tasks/scheduled_jobs` 数据在副本 DB 里，回滚后如需
保留台账，可 `sqlite3 .dump` 摘要回灌或仅作审计存档。

### 上线前必做（缺口收敛）

- [ ] 钉钉：真实凭据联调一次收发（含图片入站 + 文件出站）
- [ ] 微信 ilink：扫码登录一次，验证收发 + ret=-2 退避
- [ ] opencode：`@opcnode` 真机派发一次（验证 ACP initialize/session 流程）
- [ ] quota 面板（4189）在跑时验证一次预检拒绝路径

## 8. 生产切换记录（2026-11-13）

### 8.1 切换动作

| 步骤 | 命令/动作 | 结果 |
|---|---|---|
| 1 | `go build -o xiaoman-go/bin/xiaoman ./cmd/xiaoman` | 36.4MB 单二进制 |
| 2 | `pm2 stop agent-hub` | Python 版（id=22）停止，**保留注册用于回滚** |
| 3 | `pm2 start ecosystem.go.config.cjs` | Go 版（id=25 `agent-hub-go`）上线，监听 `192.168.27.4:8058` |
| 4 | `pm2 save` | 固化进程列表 |

`ecosystem.go.config.cjs` 沿用 Python 版的关键运行参数：清代理 env、`restart_delay=2000`、
`kill_timeout=5000`、日志分别写 `logs/agent-hub-go.{out,err}.log`。

### 8.2 切换后验证

| 项 | 结果 |
|---|---|
| `/api/health` | `{"ok":true}` |
| `/api/agents` | 返回 `codex / codebuddy / opcnode`，LLM=`deepseek-flash` |
| 历史消息连续性 | `messages_max_id=1188`，前端历史与 Python 版无缝衔接 |
| 真实消息端到端 | 1.9s 完成（LLM 调度 → CLI 派发 → 钩子回传 → done） |
| SSE 帧格式 | 与 Python 版逐字段一致（前端零改造） |
| `/admin` 面板 | 可访问，`/admin/api/overview` 正常 |
| `/api/quota` | `available=true` |
| 微信通道 | `enabled=true transport=ilink login=waiting`（待扫码） |
| 钉钉通道 | `enabled=false`（`.env` 无凭据，与 Python 版现状一致） |
| 内存占用 | Go 版 RSS ≈ 32–38MB；Python 版 ≈ 2.2GB |

### 8.3 切换后修复：调度器未启动

- **现象**：`/admin/api/overview` 返回 `scheduler_running=false`，定时任务不会触发。
- **原因**：`cmd/xiaoman/main.go` 只启动了 `queue` / `dingtalk` / `wechat`，漏掉 `sched.Start()`。
- **修复**：在 `queue.Start()` 之后补 `sched.Start()`（失败仅记日志，不阻塞服务启动）。
- **验证**：重启后日志出现 `[scheduler] 定时任务调度器已启动（内置降级实现/Asia/Shanghai）：加载 2 个启用任务`，
  `/admin/api/overview` 返回 `"scheduler_running":true`。

### 8.4 回滚

```bash
pm2 stop agent-hub-go
pm2 restart agent-hub        # Python 版，id=22，数据目录/DB 未改动
pm2 save
```

Go 版与 Python 版共用 `data/agent_hub.sqlite3`，切换期间为单写（同一时刻只有一个版本运行），
回滚后 Python 版可直接读取 Go 版写入的台账与消息，无需迁移。

### 8.5 切换后修复：定时任务收尾写库（`UpdateJobFields`）

- **现象**：定时任务确实按 cron 触发（`scheduled_job_runs` 有 ok 记录），但 `scheduled_jobs.last_run_at`
  被写成 `0`，`next_run_at`/`updated_at` 不更新。
- **原因**：`internal/db/jobs.go` 的 `UpdateJobFields` 把 SET 子句拼成了 `joinAND`（` AND `），
  SQLite 将 `last_run_at = ? AND last_status = ?` 解析成布尔表达式，于是 `last_run_at` 落库为 0，
  其余赋值被丢弃；同一函数也用于管理面板「编辑定时任务」，属同源缺陷。
- **修复**：SET 子句改用 `strings.Join(sets, ", ")`；并修正 `NextFireText` 输出带 `+08:00`
  偏移（对齐 Python 版 APScheduler 的 `isoformat(timespec="seconds")`）。
- **回归测试**：`internal/db/db_test.go` 的 `TestScheduledJobs` 增加 `UpdateJobFields` 断言
  （last_run_at / last_status / next_run_at 三项必须同时写入）。
- **验证**：`POST /admin/api/schedules/2/run` 后 `last_run_at=2026-11-13T13:50:05`、
  `next_run_at=2026-11-13T14:00:00+08:00`、`last_status=ok`，`updated_at` 同步刷新；
  历史脏值 `0` 已修回 `2026-11-13T13:45:02`。自动触发在 13:45 已验证（run#135，status=ok）。

### 8.6 切换后修复：管理面板 API 出参对齐（admin.html 复用 Python 页面）

- **现象**：
  - 概览页 `加载失败：can't access property "pid", d.service is undefined`；
  - 定时任务页 `调度器 未运行（builtin-fallback · ）`；
  - 记忆页空白；渠道页 `w.env is undefined`；
  - 日志页内容空白；Skills 列表缺名称/描述；创建定时任务提示 `d.job.name` 异常。
- **原因**：`/admin` 直接复用 `app/static/admin.html`，前端按 `app/admin.py` 的出参读取字段；
  Go 版早期管理 API 用了自拟字段（`tasks`/`runs`/`queue_backlog`/`agents.enabled` 等），
  且 `errJSON` 返回 `{"error"}` 而前端读 `{"detail"}`。
- **修复**（`internal/server/admin.go`、`server.go`）：
  - overview 补齐 `service{pid,uptime_seconds,python,host,port,db_path}`、`queue{workers,max_attempts,backlog}`、
    `tasks_by_status`、`runs_by_status`、`channels{dingtalk_enabled,completion_hook_url}`、`agents[]`、
    `skills_dir`、`logs_dir`、`recent_events`；
  - schedules 补 `scheduler_running`、`timezone`、`count`、`trigger_desc`，payload 截断 300；
    create/update 返回 `{ok,job}`，run 返回 `{ok,job_id,name,note}`，delete 返回 `{ok,job_id,note}`，
    runs 返回 `{job,runs}`；
  - tasks/runs 补 `count`/`by_status`/`output_summary`；
  - logs 列表 `mtime` 改为 `YYYY-MM-DD HH:MM:SS` 并返回 `logs_dir`/`note`；`logs/view` 返回 `content` 字符串；
  - skills 补 `name/file/dir_style/description`、`mtime` 格式化、`dir`；保存返回 `name/path/backup/note`；
  - memory 返回 `{memory:{path,content}, agents:{path,content}}`，保存接受 `file` 字段并返回 `file/path/backup/note`；
  - channels 按 Python 结构组装 `dingtalk{enabled,credentials_ok,stream_mode,bindings_file,bindings_present}`、
    `wechat{...,env,qr,setup_steps,qr_note}`、`checked_at`；
  - `errJSON` 同时返回 `detail`（FastAPI 兼容）与 `error`；
  - 所有 JSON 响应加 `Cache-Control: no-store`，避免浏览器缓存旧出参。
- **验证**：overview 返回 `service.pid/uptime_seconds`、`queue.workers`；schedules 返回
  `scheduler_running=true`、`timezone=Asia/Shanghai`、`trigger_desc`；memory 返回两个文件的
  `path/content`；channels 的 `wechat.env`/`wechat.qr` 存在；`/admin` 各板块可正常渲染。

### 8.7 切换后修复：微信/钉钉「收发不了消息」根因

两个渠道各有独立的启动缺陷，都不是协议实现问题：

1. **微信：接入层从未启动**
   - `internal/wechat/channel.go` 的 `Start()` 先把 `c.started = true`，再调用
     `ensureConnected()`；而 `ensureConnected()` 用 `started` 判断“是否需要调用
     `transport.Start`（加载 bot_token、注册入站回调、拉起长轮询）”，于是这一段
     被永久跳过。
   - 表现：`/api/wechat/status` 看起来有 `bot_id`（读的是磁盘 account.json），
     但 `data/wechat/sync.json` 不再更新、日志里没有 `收到入站消息`、也不回复。
     上一次能收消息，是因为那个进程里用户重新扫码，`waitLoginLoop` 直接拉起了轮询；
     重启后恢复路径就断了。
   - 修复：`Start()` 不再提前置 `started`，交由 `ensureConnected()` 在
     `transport.Start` 成功后置位；顺带修掉 `ensureConnected` 里对
     `connected/lastError/retryCount` 的未加锁写。

2. **钉钉：把 SDK 的 `Start` 返回当成“断线”**
   - `dingtalk-stream-sdk-go` 的 `StreamClient.Start(ctx)` 只做「取 endpoint → 拨号 →
     `go processLoop()`」然后立即返回 `nil`，不阻塞等待连接结束。
   - 原 `streamLoop` 在 `Start` 返回后马上 `cancel()` + `client.Close()`，连接只活
     1~2 秒，于是出现 2/4/8/16s 递增重连、错误信息为空的循环，任何消息都来不及收到。
   - 修复：`Start` 成功后置 `Connected=true` 并等待 `ctx.Done()`（即停机信号），
     断线重连交给 SDK 内置 `AutoReconnect`；停机时先清空 `AppCredential` 再 `Close`，
     避免 SDK 的自动重连在 `Stop()` 之后又拉起一条僵尸连接导致重复收消息。

验证（生产 8058，14:21）：
- `/api/dingtalk/status`：`configured=true, enabled=true, connected=true`；
  重启后日志无任何「连接断开/连接失败」。
- `/api/wechat/status`：`bot_id=5e2ece0a5d75@im.bot, ilink_connected=true,
  login_status=connected`；`data/wechat/sync.json` 持续更新，日志出现
  「连接建立/重连成功」。
- `go build ./... && go vet ./... && go test ./...` 全绿。

⚠️ 仍需真实消息联调：以上只证明「通道在线 + 长轮询/Stream 在跑」，
入站→建任务→回复→回推的端到端链路需要用户各发一条微信/钉钉消息验证。

### 8.8 修复：钉钉重复推送同一条消息（刷屏）

- **现象**：钉钉每 1~2 秒重复推送同一条回复，日志里同时出现
  `send /v1.0/robot/oToMessages/batchSend -> HTTP 200` 和
  `推送失败 ... 失败 HTTP 200`。
- **根因**：`robotSend` 的失败判定把「成功响应」误判成失败。钉钉发送成功的返回体是
  ```json
  {"flowControlledStaffIdList":[],"invalidStaffIdList":[],"filteredStaffIdList":[],"processQueryKey":"..."}
  ```
  Go 版用 `data["invalidStaffIdList"] != nil` 判断，而空数组反序列化后是
  **非 nil 的 `[]any{}`**，于是每次成功都被当成失败；`pushPendingReplies` 失败时
  `break` 且不推进水位，下一轮（1s 后）又推同一条 → 无限刷屏。
  Python 版用的是真值判断（`data.get("invalidStaffIdList") or ...`），空列表为假，所以没这个问题。
- **修复**（`internal/dingtalk/stream.go`）：
  - 抽出 `sendResponseBad(status, data)`，成员列表改用 `hasItems()`（`nil`/空数组都算正常）；
    判定逻辑与 `app/dingtalk.py` 的 `_robot_send` 对齐；补 `internal/dingtalk/stream_test.go`
    覆盖成功/失败返回体。
  - `sessionWebhook` 返回 `errcode=300001 session 不存在` 时直接判定永久失效并
    `clearSessionWebhook()`（清绑定 + 落盘），后续直接走 `oToMessages/groupMessages`，
    不再每次重试 4 种 payload。
  - `pushPendingReplies` 增加失败冷却（同会话 30s 内不再重试），避免任何持久性错误
    （如 staffId 失效）造成刷屏。
- **验证**：重启后 14:29:00 起日志中 `推送失败` 为 0 条；钉钉 `connected=true`；
  微信 `ilink_connected=true`。
