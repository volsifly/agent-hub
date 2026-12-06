// pi-xiaoman-report.ts —— pi 会话结束 → 主动上报调度员小满（agent-hub）。
//
// 背景：小满派发的 pi 任务由 hook-runner 守着进程退出码并 POST agent_completed；
// 但用户手动启动的 pi 对话没有 hook-runner，小满收不到任何通知。本扩展补齐这条路：
// 在 pi 会话/运行结束时，把会话 id、结束状态（done / failed / aborted）、输出 tail、
// 实际生效模型等 POST 到小满现有的事件接收端点（POST /api/events，event_name=agent_completed，
// channel=agent_hook），复用小满既有完成汇报链路，不另起服务。
//
// 触发时机：
//   - 非交互模式（print / json / rpc，一次进程 ≈ 一次对话）：agent_settled 即上报；
//   - 交互 TUI 模式：每次 agent_settled 只更新状态，进程退出（session_shutdown reason=quit）
//     时汇总上报一次，避免每条 prompt 都打扰小满。
//
// 去重（关键）：小满派发的 pi 是 hook-runner 的直接子进程（bash -c "...; exec pi" 后
// ppid 仍为 hook-runner）。检测 /proc/<ppid>/cmdline 含 "hook-runner" 时本扩展完全不注册、
// 不上报，完成通知仍由 hook-runner 独家负责，不会重复。另设环境开关 PI_XIAOMAN_NO_REPORT=1。
//
// 状态判定（修复「模型挂了仍记 done」）：取本次 run 最后一条 assistant 消息的
// stopReason（pi-agent-core：error / aborted / 正常），叠加 after_provider_response 的
// HTTP 状态与 agent_settled.aborted：aborted > error > done。
//
// 安装：复制到 ~/.pi/agent/extensions/pi-xiaoman-report.ts（pi 全局扩展目录，见
// @earendil-works/pi-coding-agent 包内 docs/extensions.md「Extension Locations」）。
// 端点：env AGENT_HUB_HOOK_URL 优先，默认 http://127.0.0.1:8058/api/events。
import { appendFileSync, readFileSync } from "node:fs";

// ---------- 状态 ----------
interface ReportState {
  runs: number; // 已开始的 run 数（before_agent_start 次数）
  reported: boolean; // 本进程是否已上报（防重复）
  firstRunAt: number; // 首次 run 开始时间（算 duration）
  firstPrompt: string; // 首个用户 prompt（作 task 摘要）
  lastAssistantText: string; // 最后一条 assistant 文本（作 output tail）
  lastStopReason?: string; // 最后 assistant 消息的 stopReason（error/aborted/…）
  lastErrorMessage?: string; // 对应 errorMessage
  providerError?: string; // provider HTTP >= 400 记录
  lastAborted: boolean; // agent_settled.aborted
  model: string; // 实际生效模型（model_select / ctx.model）
}

const state: ReportState = {
  runs: 0,
  reported: false,
  firstRunAt: 0,
  firstPrompt: "",
  lastAssistantText: "",
  lastAborted: false,
  model: "",
};

// ---------- 工具函数 ----------
function safe<T>(fn: () => T, fallback: T): T {
  try {
    const v = fn();
    return v === undefined || v === null ? fallback : v;
  } catch {
    return fallback;
  }
}

function truncate(s: string, limit: number): string {
  const r = Array.from(s || "");
  if (r.length <= limit) return s || "";
  return r.slice(0, limit).join("") + "…";
}

function modelStr(m: any): string {
  if (!m) return "";
  const id = m.id || m.modelId || m.name || "";
  if (!id) return "";
  return m.provider ? `${m.provider}/${id}` : String(id);
}

function msgText(m: any): string {
  if (!m) return "";
  if (typeof m.content === "string") return m.content;
  if (Array.isArray(m.content)) {
    return m.content
      .filter((c: any) => c && c.type === "text" && c.text)
      .map((c: any) => c.text)
      .join("\n");
  }
  return "";
}

// 去重：父进程是 xiaoman hook-runner → 本进程由小满派发，完成上报归 hook-runner 管。
function parentIsHookRunner(): boolean {
  try {
    const cmd = readFileSync(`/proc/${process.ppid}/cmdline`, "utf8");
    return cmd.includes("hook-runner");
  } catch {
    return false;
  }
}

const SKIP = process.env.PI_XIAOMAN_NO_REPORT === "1" || parentIsHookRunner();
const HOOK_URL = process.env.AGENT_HUB_HOOK_URL || "http://127.0.0.1:8058/api/events";

// ---------- 上报 ----------
function outcome(): { status: string; exitCode: number; errMsg: string | null } {
  if (state.lastAborted || state.lastStopReason === "aborted") {
    return { status: "aborted", exitCode: 130, errMsg: "会话被中断（aborted）" };
  }
  if (state.lastStopReason === "error" || state.providerError) {
    return {
      status: "failed",
      exitCode: 1,
      errMsg: state.lastErrorMessage || state.providerError || "模型/执行错误",
    };
  }
  return { status: "done", exitCode: 0, errMsg: null };
}

async function postEvent(body: unknown): Promise<boolean> {
  const data = JSON.stringify(body);
  for (let attempt = 1; attempt <= 3; attempt++) {
    try {
      const ctrl = new AbortController();
      const timer = setTimeout(() => ctrl.abort(), 5000);
      const resp = await fetch(HOOK_URL, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: data,
        signal: ctrl.signal,
      });
      clearTimeout(timer);
      if (resp.ok || (resp.status >= 200 && resp.status < 400)) return true;
      console.error(`[pi-xiaoman-report] 上报失败（${attempt}/3）：HTTP ${resp.status}`);
    } catch (err: any) {
      console.error(`[pi-xiaoman-report] 上报失败（${attempt}/3）：${err?.message || err}`);
    }
    if (attempt < 3) await new Promise((r) => setTimeout(r, 3000));
  }
  return false;
}

async function report(ctx: any, trigger: string): Promise<void> {
  if (state.reported || state.runs === 0) return;
  state.reported = true;
  try {
    const { status, exitCode, errMsg } = outcome();
    const sid = safe(() => ctx?.sessionManager?.getSessionId() as string, "") || "unknown";
    const mode = safe(() => ctx?.mode as string, "unknown");
    const cwd = safe(() => ctx?.cwd as string, "") || process.cwd();
    const model = modelStr(ctx?.model) || state.model;
    const tail = truncate(state.lastAssistantText, 3000);
    const firstLine = truncate(
      (tail.split("\n").find((l: string) => l.trim()) || "").trim(),
      120,
    );
    const durationMs = state.firstRunAt ? Date.now() - state.firstRunAt : 0;
    const counts =
      state.runs > 1 ? `，本次会话共 ${state.runs} 轮` : "";
    const body = {
      event_name: "agent_completed",
      channel: "agent_hook",
      source: "pi_extension",
      session_id: "default",
      content:
        `Pi CLI 会话结束：status=${status} exit_code=${exitCode}${counts} ` +
        `${firstLine}${sid ? ` [session: ${sid}]` : ""}`.trim(),
      payload: {
        agent: "pi",
        label: "Pi CLI",
        status,
        exit_code: exitCode,
        error: errMsg,
        duration_ms: durationMs,
        task: truncate(state.firstPrompt || `(用户手动启动的 pi ${mode} 会话)`, 500),
        output: tail,
        output_tail: tail,
        cwd,
        cli_session_id: sid,
        model: model || undefined,
        session_mode: mode,
        runs_total: state.runs,
        trigger, // agent_settled | session_shutdown
      },
      metadata: { hook: "pi_xiaoman_report", extension: "pi-xiaoman-report" },
    };
    const ok = await postEvent(body);
    if (!ok) {
      console.error(`[pi-xiaoman-report] ⚠️ 完成事件重试耗尽：${HOOK_URL}`);
      safe(
        () =>
          appendFileSync(
            `${process.env.HOME}/.pi/agent/xiaoman-report-fail.log`,
            JSON.stringify({ at: new Date().toISOString(), url: HOOK_URL, status, sid }) + "\n",
          ),
        undefined,
      );
    }
  } catch (err: any) {
    // 上报绝不影响 pi 本身
    console.error(`[pi-xiaoman-report] 上报异常（忽略）: ${err?.message || err}`);
  }
}

// ---------- 注册 ----------
export default function (pi: any) {
  if (SKIP) return; // 小满派发链路：交给 hook-runner，本扩展静默

  pi.on("before_agent_start", async (ev: any) => {
    try {
      state.runs++;
      if (!state.firstRunAt) state.firstRunAt = Date.now();
      if (!state.firstPrompt && ev?.messageType === "user" && ev.prompt) {
        state.firstPrompt = String(ev.prompt);
      }
    } catch { /* 忽略 */ }
  });

  pi.on("model_select", async (ev: any) => {
    try {
      const m = modelStr(ev?.model);
      if (m) state.model = m;
    } catch { /* 忽略 */ }
  });

  pi.on("after_provider_response", async (ev: any) => {
    try {
      if (ev?.status && ev.status >= 400) {
        state.providerError = `provider HTTP ${ev.status}`;
      }
    } catch { /* 忽略 */ }
  });

  pi.on("agent_end", async (ev: any) => {
    try {
      const msgs = Array.isArray(ev?.messages) ? ev.messages : [];
      for (let i = msgs.length - 1; i >= 0; i--) {
        const m = msgs[i];
        if (m?.role === "assistant") {
          const t = msgText(m);
          if (t) state.lastAssistantText = t;
          if (m.stopReason) {
            state.lastStopReason = String(m.stopReason);
            state.lastErrorMessage = m.errorMessage ? String(m.errorMessage) : undefined;
          }
          break;
        }
      }
    } catch { /* 忽略 */ }
  });

  pi.on("agent_settled", async (ev: any, ctx: any) => {
    try {
      state.lastAborted = !!ev?.aborted;
      // 非交互模式：一次进程一次对话，settled 即终局，立即上报
      if (ctx?.mode !== "tui") await report(ctx, "agent_settled");
    } catch { /* 忽略 */ }
  });

  pi.on("session_shutdown", async (ev: any, ctx: any) => {
    try {
      // TUI：整个对话在进程退出时汇总上报一次；其它模式仅在 settled 未触发时兜底
      if (ev?.reason !== "quit") return;
      if (ctx?.mode === "tui" || !state.reported) await report(ctx, "session_shutdown");
    } catch { /* 忽略 */ }
  });
}
