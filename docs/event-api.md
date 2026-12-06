# 事件接口与 agent hook 推送约定（POST /api/events）

> 目标：agent 完成通知统一经本接口进入事件链路，小满（调度员）不再自己监听/等待
> CLI 进程状态，避免"进程监听 + hook 推送"两套来源产生重复事件与重复汇报。

## 接口

`POST /api/events`，JSON 字段：`event_name`（必填）、`content`（必填）、可选
`channel/type/source/timestamp/session_id/payload/metadata`。返回
`{ok, event_id, status, type, session_id, cli_session_id}`（`cli_session_id`
为从 payload 解析/归一出的 agent 会话 id，可能为空）。接收即落 `event_logs`
表（可审计），并投入内部事件总线（`pipeline.handle_event` 消费）。

## agent 完成通知约定

**事件名**（不区分大小写；`type` 未显式指定或为默认 `system` 时自动映射为内部
`task_completed` 事件，走任务完成汇报链路）：

```
task_completed / agent_completed / agent_done / agent_finish /
agent_finished / agent_hook / hook_completed
```

**payload 字段**（提升为事件顶层，供汇报链路直接读取；除标注外均可选）：

| 字段 | 说明 |
|---|---|
| `task_id` | 任务标识（tasks.id）。hook 脚本若能拿到（如从派发上下文/环境变量），务必带上，便于台账关联与 `read_task_logs(task_id)` 精确核实 |
| `agent` / `source` | 执行 agent 名（codex/claude/codebuddy），source 缺省时用 agent 兜底 |
| `status` | done / failed / timeout |
| `exit_code` | CLI 退出码 |
| `duration_ms` | 耗时毫秒（缺省兜 0；汇报模板会展示） |
| `output` 或 `output_tail` | 输出全文或尾部（自动截尾 3000 字符，双写兼容） |
| `cwd` / `run_id` | 工作目录 / agent_runs 行 id（可选） |
| `cli_session_id` | agent 侧会话 id（codex thread id / opcnode ACP session id）。兼容别名 `thread_id` / `thread-id` / `agent_session_id` / `session_id`，服务端入口统一归一为本字段；台账（agent_runs）与复用表（agent_sessions）据此直接落库，免回查会话文件。`session_id` 别名兜底收录 codex 官方 hooks（Stop/Interrupt/PermissionRequest）stdin 载荷——hook 转发脚本把它放在 `payload.session_id`，同时也写在请求体顶层。payload 里解析不到时，服务端对 hook 类事件（source 含 `hook`、channel 为 `codex`/`zcode`）再从请求体顶层 `thread_id` / `session_id` 兜底补收 |

**最小示例**：

```bash
curl -X POST http://127.0.0.1:8058/api/events -H 'Content-Type: application/json' -d '{
  "event_name": "agent_completed",
  "content": "任务已完成",
  "channel": "agent_hook",
  "source": "codex",
  "session_id": "default",
  "payload": {"task_id": "abc123", "status": "done", "exit_code": 0,
              "duration_ms": 800, "output": "已生成 report.md",
              "cli_session_id": "0198c0a2-7d1a-7f52-9d1a-3c1b5e6f7a88"}
}'
```

session_id 决定汇报落到哪个对话（钉钉会话请传钉钉绑定的 session_id）。
无调度 LLM 时走模板汇报；有 LLM 时调度员按 task-logs skill 用 `read_task_logs`
核实后向用户汇报。

**会话归属渲染**：payload 带 `cli_session_id` 时，任务完成事件的调度员描述
文本会附上会话归属，形如 `……已执行结束（agent=codex，状态=done，退出码=0，
耗时 0.8s，会话 [session: <id>]）`——同一 CLI session 的多次事件可据此归组。
仅当 payload 与 CLI 输出均无 session id 时，服务端才回落 profile_scan 文件
扫描兜底反查（30s 限流，日志标明走了兜底）；主路径始终是事件源头携带。

## codex 生命周期 hook（非完成回报事件）

`~/.codex/config.toml` 的 `[hooks.Stop]` / `[hooks.Interrupt]` /
`[hooks.PermissionRequest]` 指向 `~/.codex/hooks/agent_hub_event.py`，把 codex
原生 hook stdin 载荷（含 `session_id` / `turn_id` / `cwd` /
`last_assistant_message`）转发到本接口，`channel=codex`、`source=codex-hook`、
`type=system`。转发脚本在请求体顶层与 `payload` 内都写 `session_id`，并附
`agent=codex`、`cwd`。

服务端处理：

- 每条事件的来源会话 id 落 `event_logs.cli_session_id` 列（幂等迁移，可审计，
  `GET /api/events` 直接可见）；
- 非 task_completed 的 hook 事件若带可识别 agent 的 session id，幂等登记进
  复用表 `agent_sessions`（`source='event_hook'`，session_key 与 profile_scan
  同构 `agent|profile|<cli_session_id>`）。外部 codex TUI 会话因此可凭事件
  session_id 直接续接（`thread/resume`），不再依赖 profile_scan 扫文件猜测；
  复用匹配 `FindProfileSession` 同时认 `profile_scan` 与 `event_hook` 两种来源。

**会话标识保证**：转发脚本从 hook stdin 载荷的 `session_id`（兼容
`thread_id`/`conversation_id`）取会话 id；载荷缺失时按 `cwd → 最近会话 id`
映射文件（`~/.codex/hooks/cwd_sessions.json`，脚本每次收到原生 session_id
都会回写）兜底补齐，并在 payload 里标 `session_id_source=cwd_map`。映射文件
兜底可能把同目录的另一会话误归组，仅作"事件绝不丢会话标识"的保底。

## run_codex 等派发工具的 session_id 续接

`run_codex` / `run_claude_code` / `run_codebuddy` / `run_opcnode` / `run_omp`
除 `task` / `session_key` / `session_policy` 外，支持可选参数 `session_id`：
传 CLI 会话/线程 id（codex thread id 等）直接续接该对话，包括非调度员创建的
外部会话（只要本机 CLI 支持 resume）。优先级：`session_id` > `session_key` >
自动匹配；`session_id` 命中复用表即复用，未命中也按该 id 直接 resume
（session_key 落 `agent|profile|<id>` 与 hook 登记同构，后续事件在同一行收敛）；
CLI 报 resume 失败时按既有降级逻辑新建重跑。不传 `session_id` 时行为不变。

## 替代的原监听机制

原链路：`cli_agents.run_cli_agent` 在调度员进程内等待子进程退出，流式读 stdout，
退出后由小满自己 `events.emit_task_completed` 触发汇报。

**现链路（派发解耦，hook 驱动回报，无监督进程）**：

1. **派发**：`run_cli_agent` 为每个 run 生成 `data/task_runs/<run_id>` 一组文件
   （`.prompt` / `.log` / `.meta.json`，退出码写 `.exit.json`），然后以
   独立会话拉起 Go 版 `xiaoman hook-runner <meta.json>`——
   脱离调度员进程生命周期（调度员重启不带走 agent），**提交即返回**，
   不等待、不流式读取、无独立监督进程。
2. **hook 回调**：`task_hook_runner` 与 CLI 同生命周期（CLI 的父进程，随其结束
   而退出）：CLI 结束 → 写 `.exit.json` → 向
   `AGENT_HUB_HOOK_URL`（默认 `http://127.0.0.1:<PORT>/api/events`）POST
   `event_name=agent_completed` 事件（payload 含 run_id/status/exit_code/
   duration_ms/output/log_path/cli_session_id），失败按 `AGENT_HUB_HOOK_RETRY_TIMES`（默认 6）
   × `AGENT_HUB_HOOK_RETRY_INTERVAL`（默认 3s）重试，可跨过调度员重启窗口。
3. **落账**：事件进 `pipeline.handle_event` → `cli_agents.finalize_run_from_event`
   更新 agent_runs 台账 + 拉起同 CLI session 排队中的下一个 run → 走汇报链路。
4. **为什么不用 CLI 厂商原生 hook**：claude 的 Stop hooks 要改用户全局/项目
   settings、codex 的 notify 要改 `~/.codex/config.toml`——侵入用户配置、随
   cwd/版本漂移、各 agent 不一致。进程级 hook（task_hook_runner）对所有 agent
   行为一致、零配置。派发体系自身异常（CLI 没跑起来、hook 不会触发）仍由
   `schedule_cli_agent` 投递失败事件。

## 降级路径（明确说明，不静默）

hook 回调重试耗尽、或 runner 进程被外部杀死时：`.exit.json` + `.log` 已落盘，任务不丢：

- **钩子/文件信号对账**：`cli_agents.reconcile_stale_runs()` 在服务启动时
  （server lifespan）与运行期每 45s 兜底扫描。**只依据磁盘信号文件判断，
  绝不轮询/探活任何进程**：
  - `.hook.json`（投递结束标记，POST 成功或重试耗尽后写入）或 runner 心跳
    `.heartbeat` 失联（>120s 无 touch，即 runner 已死）且 `.exit.json` 存在
    → 按标记文件收尾（finalized）；
  - 无 `.exit.json` 且钩子已不可能回来（心跳失联 / 派发未完成 / 超时上界
    CLI_TIMEOUT_SECONDS + 回调窗口已过）→ 置 `interrupted`（服务启动时
    逐条作为 `agent_interrupted` 系统事件上报）；
  - 心跳新鲜（钩子在途）→ 不动，继续等钩子事件；
  - `queued` 卡住 → 拉起执行（前序结束事件丢失的兜底）。
- 进程级操作（killpg 等）只发生在用户主动点停链路（stop_run），对账不碰进程。
- 配置项 `AGENT_COMPLETION_EVENT_DRIVEN` 已废弃（向后兼容保留，无代码引用）：
  解耦后调度员进程根本不等待 CLI 退出，不存在"进程退出即投递"的模式。
