# 同 CLI session 排队与停止机制

> 背景：复用同一 `cli_session_id` 并发派发时，codex 报 "thread ... already has an
> active writer" 直接失败（见 `agent_self_reports/dispatch_failure_rca.md`）。
> 本文描述修复后的两种并发语义及其实现。

## 语义（派发侧 `session_policy` 参数，默认 `queue`）

| policy | 含义 | 行为 |
|---|---|---|
| `queue`（默认） | **追加信息**：同一件事继续补充、带相同 session_key 或命中同一 `agent_sessions` 行的新派发 | 同 session 内**排队串行**：新 run 落 `agent_runs.status='queued'`，等前序 run 结束（锁释放）后自动转 `running` 继续，保留上下文，绝不并发 |
| `restart` | **变更内容**：用户想把之前那件事改掉/重做 | 先**停止**该 session 正在运行的执行（kill 进程组、置 canceled），随后立即提交并执行新 run |

对外参数（全部可选、有默认值，不破坏既有调用）：
- 派发工具 `run_codex / run_claude_code / run_codebuddy`：`dispatch(task, session_key="", session_policy="queue")`
- `schedule_cli_agent(..., session_policy="queue")` → `run_cli_agent(..., session_policy="queue")`
- HTTP：`POST /api/agent_sessions/stop` `{"cli_session_id": "...", "reason": "..."}`（回复投递层的显式停止入口）

## 机制与 DB 字段

### 排队（进程内 asyncio.Lock + DB 状态）
- `cli_agents._session_locks: dict[cli_session_id, asyncio.Lock]`：同一服务进程内
  跨 task_queue 多 worker 生效（同事件循环）。只要 run 确定了 `cli_session_id`
  （含首个新建且已 `--session-id` 预固定 id 的 run）即持锁。
- 会话行**派发即落库**（`agent_sessions` upsert 在 `run_cli_agent` 开头），
  并发派发才能在此刻查到可复用 session（此前只在 run 结束时写，排队判重会漏）。
- DB 状态：`agent_runs.status` 取值扩展为
  `queued → running → done/failed/timeout/canceled`。
  排队 run 以 `status='queued'` 插入，获得锁后 `update_run_status(running)` 并发
  `run_resumed` 事件。超时与失败重试逻辑不变（task_queue 层最多 3 次）。

### 停止（进程组级 kill + canceled）
- 子进程以 `start_new_session=True` 派生（独立进程组，pgid = CLI pid），CLI 派生的
  子进程一并结束；`agent_runs` 新增 `pid` 列记录进程号（幂等迁移 `ALTER TABLE`）。
- `cli_agents.stop_cli_session(cli_session_id, reason)`：
  1. 进程内注册表精确 kill：置停止标记 → `os.killpg(pgid, SIGKILL)` →
     `agent_runs.status='canceled'`；执行协程读到 EOF 后以
     `status='canceled'、error='用户变更内容，已停止'` 收尾并释放 session 锁。
  2. 跨进程兜底：DB 里该 session 仍 `running` 且有 `pid` 的 run，按 pid 直接 killpg。
- restart 流程：发现锁占用 → `stop_cli_session` → 等旧协程释放锁 → 新 run 立即执行。

## 验证方式

```bash
.venv/bin/python tests/test_session_queue.py    # 排队 + 停止（假 CLI sleep 模拟，临时 DB）
.venv/bin/python tests/test_session_reuse.py    # session 复用回归
.venv/bin/python -m py_compile app/*.py run.py  # 语法
python -c "import app.server"                    # 启动导入 + 幂等迁移检查
```

`tests/test_session_queue.py`（临时 DB + 假 CLI `sleep=<n>` 模拟）断言：
a) 同 session 两次提交 → 第二个 `status='queued'`，第一个完成后自动继续，
   且第二个子进程的开始时间戳 ≥ 第一个的结束时间戳（严格串行）；
b) `session_policy="restart"` → 旧 run 进程组被杀（pid 存活检查）、状态 `canceled`、
   error 注明"用户变更内容，已停止"，新 run 未等旧进程的 5s 睡眠即完成且复用同一 session。
当前结果：13/13 PASS（见运行输出）。

## 备注
- 排队是**进程内**锁；若未来部署为多进程（多 uvicorn worker），`queue` 语义仍由
  单进程内序列化保证不并发（同一 session 的派发都落在同一进程的事件循环里），
  跨进程侧由 `pid + status='running'` 兜底停止，不做跨进程排队锁。
- CLI 不支持 resume 的降级路径（`tests/test_session_reuse.py` 用例 4）不受影响。
- 改动涉及 `run_cli_agent` 行为，**需重启服务生效**。
