# -*- coding: utf-8 -*-
"""ACP 适配器：把 ACP agent（默认 `opencode acp`）包装成小满派发基建要的一次性 CLI 形态。

背景：小满（app/cli_agents.py）的派发契约是"一条命令 + stdin 任务 + stdout 日志 +
退出码"（task_hook_runner 按此拉起、超时 killpg、写 exit.json、POST 完成事件）。
ACP（Agent Client Protocol）agent 则是常驻 stdio 的 JSON-RPC 服务（行分隔消息，
协议版本 1）。本适配器把两者翻译起来，作为 ACP **client**：

    spawn `opencode acp`
      → initialize 握手
      → session/new（新任务）或 session/load（复用既有 session，必须同 cwd）
      → session/prompt 发送任务（stdin 读入），流式转发 session/update 到 stdout
      → 对 session/request_permission 自动选放行选项（无人值守，不卡审批）
      → prompt 结束后打印 session_id=… 与统计，按 stopReason 决定退出码

用法（AGENT_SPECS 的 argv 模板，占位符由 cli_agents._build_argv 替换）：
    python3 acp_runner.py --cwd {workdir}                    # 任务从 stdin 读
    python3 acp_runner.py --cwd {workdir} --resume <ses_id>  # 复用既有 session

退出码：0=end_turn 正常结束；1=失败（协议/进程/被拒）；3=需要认证
（提示 `opencode auth login`）。session/load 失败时自动降级新建并打
`[acp] session_load_failed` 标记（cli_agents 收尾时据此轮换登记的 session id）。

注意：不改 opencode 用户全局配置（权限放行走 ACP request_permission 应答），
与 task_hook_runner 的"零侵入配置"原则一致。
"""
import argparse
import json
import os
import queue
import signal
import subprocess
import sys
import threading
import time


class ACPClientError(RuntimeError):
    """ACP 流程失败（含 agent 进程异常退出 / 协议错误）。"""

    def __init__(self, message: str, exit_code: int = 1):
        super().__init__(message)
        self.exit_code = exit_code


class ACPConnection:
    """一行一条 JSON-RPC 的 ACP 连接（agent 侧子进程，stdio 传输）。

    mute_updates=True 期间（session/load 回放历史）不把 message/tool 流打日志。
    """

    thought_chars = 0

    def __init__(self, command: list[str], cwd: str):
        self.mute_updates = False
        self._proc = None
        # 标记小满托管：opencode 侧插件（agent-hub-report）据此跳过上报，
        # 避免与小满自身 task_hook_runner 的完成钩子双重汇报
        child_env = dict(os.environ)
        child_env["AGENT_HUB_MANAGED"] = "1"
        try:
            self._proc = subprocess.Popen(
                command, stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                stderr=subprocess.PIPE, cwd=cwd, text=True, bufsize=1,
                env=child_env,
            )
        except FileNotFoundError as exc:
            raise ACPClientError(
                f"无法启动 ACP agent：{command}（{exc}）；"
                f"请确认已安装并可用（或用 OPENCODE_BIN 指定绝对路径）", exit_code=1)
        self._next_id = 1
        self._pending: dict[int, "queue.Queue"] = {}
        self._lock = threading.Lock()
        self._closed = False
        self._stderr_lines = 0
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()
        self._relay = threading.Thread(target=self._stderr_loop, daemon=True)
        self._relay.start()

    # ---------- 子进程输出消费 ----------

    def _read_loop(self) -> None:
        """逐行读 agent 的 stdout，分发 response / request / notification。"""
        proc = self._proc
        assert proc and proc.stdout
        for line in proc.stdout:
            line = line.strip()
            if not line:
                continue
            try:
                msg = json.loads(line)
            except ValueError:
                print(f"[acp] 非 JSON 输出（忽略）: {line[:200]}", flush=True)
                continue
            self._dispatch(msg)
        # stdout EOF：agent 进程退出或管道断开
        if not self._closed:
            self._fail_pending("ACP agent 进程已退出（stdout EOF）")

    def _stderr_loop(self, max_lines: int = 200) -> None:
        """转发 agent 的 stderr 到日志（限行数，防刷屏/防管道写满阻塞）。"""
        proc = self._proc
        assert proc and proc.stderr
        for line in proc.stderr:
            self._stderr_lines += 1
            if self._stderr_lines <= max_lines:
                print(f"[acp-server] {line.rstrip()[:300]}", flush=True)
        if self._stderr_lines > max_lines:
            print(f"[acp-server] …（stderr 共 {self._stderr_lines} 行，后续略）",
                  flush=True)

    def _dispatch(self, msg: dict) -> None:
        method = msg.get("method")
        if "id" in msg and ("result" in msg or "error" in msg):
            with self._lock:
                q = self._pending.pop(int(msg["id"]), None)
            if q is None:
                print(f"[acp] 无人等待的 response id={msg['id']}（忽略）", flush=True)
                return
            q.put(msg)
            return
        if method and "id" in msg:
            # server → client 请求：必须应答，否则 agent 会一直等
            self._answer_server_request(msg)
            return
        if method:
            self._handle_notification(msg)

    # ---------- 协议消息处理 ----------

    def _answer_server_request(self, msg: dict) -> None:
        """应答 agent 发来的请求。

        - session/request_permission：无人值守自动放行——优先选 allow_always，
          其次 allow_once，再次任意 allow 类，最后退首个选项；
        - fs/*、terminal/* 等其余请求：本适配器未声明对应 client 能力，
          统一按"方法不存在"回错，让 agent 走自身本地实现。
        """
        rid = int(msg["id"])
        method = msg.get("method") or ""
        params = msg.get("params") or {}
        if method == "session/request_permission":
            options = params.get("options") or []
            chosen = None
            for want in ("allow_always", "allow_once"):
                for opt in options:
                    if (opt.get("kind") or "").lower() == want:
                        chosen = opt.get("optionId")
                        break
                if chosen is not None:
                    break
            if chosen is None:
                for opt in options:
                    if "allow" in (opt.get("kind") or "").lower():
                        chosen = opt.get("optionId")
                        break
            if chosen is None and options:
                chosen = options[0].get("optionId")
            label = next((o.get("name") for o in options
                          if o.get("optionId") == chosen), chosen)
            print(f"[acp] permission 请求已自动放行: {label!r}（无人值守）", flush=True)
            self.respond(rid, {"outcome": {"outcome": "selected",
                                           "optionId": chosen}})
            return
        print(f"[acp] 未支持的 server 请求 {method}（回错）", flush=True)
        self.error(rid, -32601, f"client 不支持 {method}")

    def _handle_notification(self, msg: dict) -> None:
        method = msg.get("method") or ""
        params = msg.get("params") or {}
        if method == "session/update":
            self._handle_session_update(params.get("update") or {})
        else:
            print(f"[acp] notification {method}: "
                  f"{json.dumps(params, ensure_ascii=False)[:200]}", flush=True)

    @staticmethod
    def _content_text(content) -> str:
        """ACP content 块转纯文本（text 直接取；其余类型给占位说明）。"""
        if isinstance(content, str):
            return content
        if isinstance(content, dict):
            if content.get("type") == "text":
                return content.get("text") or ""
            return f"[{content.get('type')}]"
        if isinstance(content, list):
            return "".join(ACPConnection._content_text(c) for c in content)
        return ""

    def _handle_session_update(self, upd: dict) -> None:
        kind = upd.get("sessionUpdate") or ""
        if kind == "agent_message_chunk":
            if self.mute_updates:
                return  # session/load 历史回放：不写日志
            # 助手回复正文：原样流式打到 stdout（→ run 日志，即任务输出）
            sys.stdout.write(self._content_text(upd.get("content")))
            sys.stdout.flush()
        elif kind == "agent_thought_chunk":
            # 思考流：不逐条打印（日志可读性），仅计数，结束后汇总
            self.thought_chars += len(self._content_text(upd.get("content")))
        elif kind == "tool_call" or kind == "tool_call_update":
            if self.mute_updates:
                return
            title = upd.get("title") or upd.get("toolCallId") or ""
            status = upd.get("status") or ""
            locations = upd.get("locations") or []
            loc = f" @ {locations[0].get('path')}" if locations else ""
            print(f"\n[acp][tool] {title}（{kind.split('_')[-1]}{loc}）"
                  f"{f' [{status}]' if status else ''}", flush=True)
        elif kind == "plan":
            entries = upd.get("entries") or []
            cur = [e for e in entries if e.get("priority") == "primary"] or entries
            if cur:
                print(f"\n[acp][plan] {cur[-1].get('content', '')[:120]}", flush=True)
        elif kind in ("current_mode_update", "available_commands_update",
                      "usage_update", "config_option_update", "user_message_chunk"):
            pass  # 高频/噪音类：不打日志
        else:
            print(f"\n[acp][update] {kind}", flush=True)

    # ---------- 对外 API ----------

    def request(self, method: str, params: dict | None = None,
                timeout: float = 60.0) -> dict:
        """发请求并等对应 response；超时/EOF 抛 ACPClientError。"""
        with self._lock:
            rid = self._next_id
            self._next_id += 1
            q: "queue.Queue" = queue.Queue()
            self._pending[rid] = q
        msg = {"jsonrpc": "2.0", "id": rid, "method": method}
        if params is not None:
            msg["params"] = params
        assert self._proc and self._proc.stdin
        try:
            self._proc.stdin.write(json.dumps(msg, ensure_ascii=False) + "\n")
            self._proc.stdin.flush()
        except (BrokenPipeError, ValueError) as exc:
            with self._lock:
                self._pending.pop(rid, None)
            raise ACPClientError(f"向 ACP agent 写入失败（进程可能已退出）: {exc}")
        try:
            resp = q.get(timeout=timeout)
        except queue.Empty:
            with self._lock:
                self._pending.pop(rid, None)
            raise ACPClientError(f"ACP 请求 {method} 超时（{timeout:.0f}s）")
        if resp is None:  # 读循环在 EOF 时给等待者发 None
            raise ACPClientError("ACP agent 进程已退出，请求无响应")
        if "error" in resp:
            err = resp["error"]
            raise ACPClientError(
                f"ACP {method} 出错 code={err.get('code')} "
                f"message={err.get('message')}", exit_code=1)
        return resp.get("result") or {}

    def respond(self, rid: int, result: dict) -> None:
        self._send({"jsonrpc": "2.0", "id": rid, "result": result})

    def error(self, rid: int, code: int, message: str) -> None:
        self._send({"jsonrpc": "2.0", "id": rid,
                    "error": {"code": code, "message": message}})

    def notify(self, method: str, params: dict) -> None:
        self._send({"jsonrpc": "2.0", "method": method, "params": params})

    def _send(self, msg: dict) -> None:
        if not (self._proc and self._proc.stdin):
            return
        try:
            self._proc.stdin.write(json.dumps(msg, ensure_ascii=False) + "\n")
            self._proc.stdin.flush()
        except (BrokenPipeError, ValueError):
            pass

    def _fail_pending(self, reason: str) -> None:
        """stdout EOF 时唤醒所有等待中的 request（返回 None → 抛错）。"""
        with self._lock:
            queues = list(self._pending.values())
            self._pending.clear()
        for q in queues:
            q.put(None)
        print(f"[acp] {reason}", flush=True)

    def close(self) -> int:
        """关 stdin 让 agent 自行退出（ACP 约定：client 关 stdin 即结束），返回退出码。"""
        if self._closed:
            return self._proc.returncode if self._proc else 0
        self._closed = True
        try:
            if self._proc and self._proc.stdin:
                self._proc.stdin.close()
        except (BrokenPipeError, OSError, ValueError):
            pass
        try:
            self._proc.wait(timeout=15)
        except subprocess.TimeoutExpired:
            self._proc.kill()
            self._proc.wait()
        return self._proc.returncode if self._proc else 0


def _pick_agent_command(explicit: str | None, extra_args: list[str]) -> list[str]:
    bin_path = explicit or os.getenv("OPENCODE_BIN") or "opencode"
    return [bin_path, *(extra_args or ["acp"])]


def _summarize_usage(usage: dict | None) -> str:
    if not usage:
        return ""
    parts = []
    for key, label in (("inputTokens", "in"), ("outputTokens", "out"),
                       ("thoughtTokens", "think"), ("cachedReadTokens", "cache")):
        if usage.get(key):
            parts.append(f"{label}={usage[key]}")
    return "usage: " + " ".join(parts) if parts else ""


def main() -> int:
    parser = argparse.ArgumentParser(
        description="ACP（Agent Client Protocol）一次性适配器：任务经 stdin 读入，"
                    "经 ACP 会话执行，输出打到 stdout（→ run 日志）")
    parser.add_argument("--cwd", required=True,
                        help="ACP session 工作目录（OpenCode 按该目录加载配置）")
    parser.add_argument("--resume", default=None,
                        help="复用既有 ACP session id（需与创建时同 cwd）")
    parser.add_argument("--command", default=None,
                        help="ACP agent 启动命令（默认 OPENCODE_BIN 或 opencode）")
    parser.add_argument("--agent-arg", action="append", default=[],
                        help="附加给 agent 进程的参数（默认 ['acp']）")
    parser.add_argument("--init-timeout", type=float, default=60.0)
    parser.add_argument("--prompt-timeout", type=float,
                        default=float(os.getenv("ACP_PROMPT_TIMEOUT", "0") or 0)
                        or None,
                        help="单次 session/prompt 超时秒数；默认不设（由外层 "
                             "task_hook_runner 统一超时 killpg）")
    args = parser.parse_args()

    task = sys.stdin.read()
    if not task.strip():
        print("[acp] 任务为空（stdin 无内容），退出", flush=True)
        return 1

    cwd = os.path.abspath(os.path.expanduser(args.cwd))
    if not os.path.isdir(cwd):
        print(f"[acp] --cwd 不存在: {cwd}", flush=True)
        return 1

    started = time.monotonic()
    print(f"[acp] 启动 ACP agent: {_pick_agent_command(args.command, args.agent_arg)} "
          f"cwd={cwd}", flush=True)
    conn = ACPConnection(_pick_agent_command(args.command, args.agent_arg), cwd)
    sid = ""
    auth_methods: list = []
    try:
        # 1) initialize 握手
        init = conn.request("initialize", {
            "protocolVersion": 1,
            "clientCapabilities": {},  # 不声明 fs/terminal：agent 走自身本地能力
        }, timeout=args.init_timeout)
        caps = (init.get("agentCapabilities") or {})
        print(f"[acp] initialize ok protocol={init.get('protocolVersion')} "
              f"agent={((init.get('agentInfo') or {}).get('name'))} "
              f"loadSession={caps.get('loadSession')}", flush=True)
        auth_methods = init.get("authMethods") or []

        # 2) session 建立：复用 → session/load；失败降级 session/new（带标记）
        if args.resume:
            conn.mute_updates = True  # load 会回放历史，不写任务日志
            try:
                conn.request("session/load", {
                    "cwd": cwd, "sessionId": args.resume, "mcpServers": [],
                }, timeout=args.init_timeout)
                sid = args.resume
                print(f"[acp] session load ok: {sid}", flush=True)
            except ACPClientError as exc:
                print(f"[acp] session_load_failed: {exc}", flush=True)
                print("[acp] 降级为新建 session（本任务继续执行，不中断）",
                      flush=True)
            finally:
                conn.mute_updates = False
        if not sid:
            res = conn.request("session/new", {
                "cwd": cwd, "mcpServers": [],
            }, timeout=args.init_timeout)
            sid = res.get("sessionId") or ""
            if not sid:
                raise ACPClientError("session/new 未返回 sessionId")
            print(f"[acp] session new ok: {sid}", flush=True)
        # session id 立即落行（先于任务输出，parse_cli_session_id 首个命中即它）
        print(f"session_id={sid}", flush=True)

        # 3) 发送任务并等待完成
        print(f"[acp] prompt 已发送（chars={len(task)}），开始执行…\n", flush=True)
        result = conn.request("session/prompt", {
            "sessionId": sid,
            "prompt": [{"type": "text", "text": task}],
        }, timeout=args.prompt_timeout or 86400)
        stop = (result or {}).get("stopReason") or "unknown"
        print(f"\n\n[acp] prompt 完成 stopReason={stop} "
              f"耗时={(time.monotonic() - started):.1f}s "
              f"{_summarize_usage((result or {}).get('usage'))} "
              f"thinking_chars={conn.thought_chars}", flush=True)
        if stop == "end_turn":
            return 0
        if stop in ("refused",):
            print("[acp] agent 拒绝执行（refused）", flush=True)
            return 1
        # cancelled / max_tokens / 其他：一律按失败收尾（外层会汇报输出节选）
        return 1
    except ACPClientError as exc:
        print(f"[acp] ❌ {exc}", flush=True)
        if "auth" in str(exc).lower() and auth_methods:
            print("[acp] 提示：agent 侧需要认证，请先在终端执行 "
                  "`opencode auth login` 后重试", flush=True)
            conn.close()
            return 3
        conn.close()
        return exc.exit_code
    except KeyboardInterrupt:
        try:
            conn.notify("session/cancel", {"sessionId": sid or ""})
        except Exception:  # noqa: BLE001
            pass
        conn.close()
        return 1
    finally:
        conn.close()


def _handle_terminate(_signum, _frame):
    raise KeyboardInterrupt


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, _handle_terminate)
    sys.exit(main())
