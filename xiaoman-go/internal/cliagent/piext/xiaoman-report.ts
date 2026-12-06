/**
 * xiaoman-report —— pi 扩展：会话结束时把任务结果「主动 POST」回小满（agent-hub）事件接口。
 *
 * 架构约定（2026-11-19 返工后的唯一正确设计）：
 *   小满派发任务 → 任务/agent 完成时由 agent 侧（本扩展，运行在 pi 进程内）
 *   主动把结果 POST 回小满事件接口（POST /api/events，event_name=agent_completed，
 *   channel=agent_hook）。调度侧不再依赖 hook-runner 守进程、读退出码拼完成事件。
 *
 * 生效范围：安装在全局扩展目录 ~/.pi/agent/extensions/（由 xiaoman 派发 pi 时自动
 * 同步，见 internal/cliagent/piext），print 模式与交互模式都会自动加载。因此无论
 * pi 会话由小满派发（上下文经环境变量注入）还是用户本机手动启动，都会上报。
 *
 * 上报时机：session_shutdown 且 reason=quit。pi 的正常退出、Ctrl+D、SIGTERM、
 * SIGHUP 都会先触发 session_shutdown 再退出（handler 会被 await，POST 能在进程
 * 退出前完成）。/new /resume /fork /reload 只是会话替换、进程仍存活，不回报。
 * （SIGKILL/断电进程内无从感知，台账由调度侧心跳失联对账兜底。）
 *
 * 状态判定完全来自 pi 自身事件（不看出错退出码——pi 模型失败也可能退出码 0）：
 *   - turn_end 的 outcome：completed / error / aborted；
 *   - 最后一条 assistant 消息的 errorMessage；
 *   - agent_settled 的 aborted 标志；
 *   - 派发会话若一次模型输出都没有（turnCount=0）→ failed。
 *   模型失败/中断如实按 failed 上报，杜绝「模型挂了却被记成 done」。
 *
 * 幂等（去重）：单进程只上报一次（reported 标志）+ payload.dedup_key
 * （派发 run 用 pi:run:<run_id>，自用会话用 pi:sess:<session_id>:<启动毫秒>）。
 * 服务端 agent_runs 收账本就按 run_id 幂等（重复事件返回 already_finalized）。
 *
 * v2 强化（2026-11-22，完成事件偶发丢失返工）：
 *   1. 侧车相对路径解析：派发注入的 XIAOMAN_RESULT_PATH 等是相对小满仓库根的
 *      相对路径，而 pi 进程 cwd 是任务工作目录 → 直接 writeFileSync 必 ENOENT
 *      （11-21 run 404/408/410/413/414 全部踩中，hook-runner 纠偏对账因此失效）。
 *      现按「cwd 链向上找 + 部署根兜底」解析成绝对路径再写。
 *   2. spool 补投：POST 前先把事件体落 ~/.pi/agent/xiaoman-report-spool/，
 *      POST 成功才删除；会话启动时补投积压（>60s 旧、单次 ≤20 条），关停前
 *      await 未完成的补投。小满重启段（restart_self ≈17s 不监听）或事件总线
 *      僵死时段的完成事件不再「重试耗尽即永久丢失」——最多延迟到下一次 pi 会话。
 *   3. POST 重试窗口保持 run#416 加深的 8 次 × 3s 退避 + 4s 超时（≈50s）。
 *
 * 所有异常都就地吞掉（只写 stderr），绝不影响 pi 本身的执行与退出。
 */

import { mkdirSync, readFileSync, readdirSync, statSync, unlinkSync, writeFileSync } from "node:fs";
import { homedir } from "node:os";
import * as path from "node:path";

const HOOK_URL_DEFAULT = "http://127.0.0.1:8058/api/events";
const OUTPUT_LIMIT = 4000;
const CONTENT_LIMIT = 20000;
// POST 重试加深（8 次 × 3s 退避 + 4s 超时 ≈ 50s 窗口）：小满服务重启（pm2
// restart_self）约 17s 不监听，3 次×1s 的旧窗口会撞上重启段导致完成事件丢失、
// 只能靠对账静默收尾（用户看不到汇报）。完成事件是 agent 侧唯一一次上报机会，
// 必须扛过短暂不可用。
const POST_ATTEMPTS = 8;
const POST_TIMEOUT_MS = 4000;
const POST_BACKOFF_MS = 3000;
// 补投（drain）参数：只补「足够旧」的 spool（新文件可能是活跃进程刚写的），
// 单会话单次补投上限防止风暴。目录可用 XIAOMAN_SPOOL_DIR 覆盖（测试/运维隔离用）。
const SPOOL_DIR = envStr("XIAOMAN_SPOOL_DIR") ||
    path.join(homedir(), ".pi", "agent", "xiaoman-report-spool");
const SPOOL_MIN_AGE_MS = 60_000;
const SPOOL_DRAIN_LIMIT = 20;
const DRAIN_POST_ATTEMPTS = 3;

function envStr(name: string): string {
    const v = process.env[name];
    return typeof v === "string" ? v.trim() : "";
}

function truncate(text: string, limit: number): string {
    if (text.length <= limit) return text;
    return text.slice(0, limit) + "\n...[输出过长已截断]...";
}

/** 提取消息里的纯文本（content 可能是 string，也可能是 text 块数组）。 */
function textOf(content: unknown): string {
    if (typeof content === "string") return content;
    if (Array.isArray(content)) {
        const parts: string[] = [];
        for (const block of content as any[]) {
            if (block && block.type === "text" && typeof block.text === "string") {
                parts.push(block.text);
            }
        }
        return parts.join("\n");
    }
    return "";
}

/**
 * 把小满派发时注入的相对路径（data/task_runs/xxx.json，相对小满仓库根）解析成
 * 绝对路径：pi 进程 cwd 是任务工作目录（往往是别的仓库），直接写必 ENOENT。
 * 解析顺序：cwd 及其祖先链里第一个「目标父目录存在」的根 → 部署根兜底
 * （~/AI-WORK-SPACE/agent-hub）→ 原样返回（让写失败继续走 stderr 告警）。
 */
function resolveHubPath(raw: string): string {
    if (!raw || path.isAbsolute(raw)) return raw;
    const candidates: string[] = [];
    let dir = process.cwd();
    for (;;) {
        candidates.push(path.join(dir, raw));
        const parent = path.dirname(dir);
        if (parent === dir) break;
        dir = parent;
    }
    candidates.push(path.join(homedir(), "AI-WORK-SPACE", "agent-hub", raw));
    for (const cand of candidates) {
        try {
            statSync(path.dirname(cand));
            return cand;
        } catch {
            // 该根下没有 data/task_runs，继续找下一个候选
        }
    }
    return raw;
}

function spoolPathFor(dedupKey: string): string {
    const safe = dedupKey.replace(/[^A-Za-z0-9._-]/g, "-");
    return path.join(SPOOL_DIR, `${safe}.json`);
}

/** 事件体先落本地 spool：POST 成功后删除；失败保留，等后续会话补投。 */
function spoolBody(dedupKey: string, body: unknown): string {
    const p = spoolPathFor(dedupKey);
    try {
        mkdirSync(SPOOL_DIR, { recursive: true });
        writeFileSync(p, JSON.stringify(body));
        return p;
    } catch (e) {
        console.error(`[xiaoman-report] 写 spool 失败 ${p}: ${e}`);
        return "";
    }
}

function clearSpool(p: string): void {
    try {
        unlinkSync(p);
    } catch {
        // 删不掉也无妨：服务端按 dedup_key 幂等，重复补投无害
    }
}

/**
 * 补投积压的完成事件（上一进程 POST 失败/被杀留下的 spool）。
 * 只补 mtime 超过 SPOOL_MIN_AGE_MS 的文件，单次最多 SPOOL_DRAIN_LIMIT 条。
 * 返回未完成的补投 Promise（调用方可在进程退出前 await）。
 */
let drainPromise: Promise<void> = Promise.resolve();

/** POST 完成事件到小满（有限次重试；4xx 除 429 不重试）。模块级：shutdown 上报与 spool 补投共用。 */
async function postEvent(url: string, body: unknown, attempts: number): Promise<boolean> {
    for (let attempt = 1; attempt <= attempts; attempt++) {
        const ctrl = new AbortController();
        const timer = setTimeout(() => ctrl.abort(), POST_TIMEOUT_MS);
        try {
            const resp = await fetch(url, {
                method: "POST",
                headers: { "content-type": "application/json" },
                body: JSON.stringify(body),
                signal: ctrl.signal,
            });
            if (resp.ok) return true;
            // 4xx（除 429）是服务端明确拒绝，重试无意义
            if (resp.status >= 400 && resp.status < 500 && resp.status !== 429) {
                console.error(`[xiaoman-report] 完成事件被拒绝 HTTP ${resp.status}: ${url}`);
                return false;
            }
            console.error(`[xiaoman-report] 完成事件 POST 失败（${attempt}/${attempts}）: HTTP ${resp.status}`);
        } catch (e) {
            console.error(`[xiaoman-report] 完成事件 POST 失败（${attempt}/${attempts}）: ${e}`);
        } finally {
            clearTimeout(timer);
        }
        if (attempt < attempts) await new Promise((r) => setTimeout(r, POST_BACKOFF_MS));
    }
    return false;
}

function startDrain(): Promise<void> {
    const run = async () => {
        let files: string[] = [];
        try {
            files = readdirSync(SPOOL_DIR).filter((f) => f.endsWith(".json")).sort();
        } catch {
            return; // 目录不存在 = 无积压
        }
        const now = Date.now();
        let posted = 0;
        for (const f of files) {
            if (posted >= SPOOL_DRAIN_LIMIT) break;
            const p = path.join(SPOOL_DIR, f);
            try {
                if (now - statSync(p).mtimeMs < SPOOL_MIN_AGE_MS) continue;
                const body = JSON.parse(readFileSync(p, "utf8"));
                const hookURL = envStr("XIAOMAN_HOOK_URL") || HOOK_URL_DEFAULT;
                if (await postEvent(hookURL, body, DRAIN_POST_ATTEMPTS)) {
                    clearSpool(p);
                    posted += 1;
                    console.error(`[xiaoman-report] 已补投积压完成事件: ${f}`);
                }
            } catch (e) {
                console.error(`[xiaoman-report] 补投失败（保留 spool）${f}: ${e}`);
            }
        }
    };
    drainPromise = run().catch((e) => {
        console.error(`[xiaoman-report] 补投流程异常（忽略）: ${e}`);
    });
    return drainPromise;
}

export default function (pi: any) {
    let startedAt = Date.now();
    let turnCount = 0;
    let lastOutcome = "completed";
    let lastError = "";
    let lastText = "";
    let aborted = false;
    let reported = false;

    // 会话启动/替换：重置本会话的观测状态（扩展实例随会话运行时绑定），
    // 并补投此前失败遗留的完成事件（异步启动，退出前会在 shutdown 里 await）。
    pi.on("session_start", () => {
        startedAt = Date.now();
        turnCount = 0;
        lastOutcome = "completed";
        lastError = "";
        lastText = "";
        aborted = false;
        reported = false;
        startDrain();
    });

    // 每个 turn（一次 LLM 响应 + 工具调用）结束：记录结果与可能的模型错误。
    // outcome 由 pi 按 assistant 消息 stopReason 推导：error / aborted / completed。
    pi.on("turn_end", (event: any) => {
        turnCount += 1;
        if (event && typeof event.outcome === "string") lastOutcome = event.outcome;
        const msg = event?.message;
        if (msg) {
            if (typeof msg.errorMessage === "string" && msg.errorMessage) lastError = msg.errorMessage;
            const t = textOf(msg.content);
            if (t) lastText = t;
        }
    });

    // 一次 agent run 彻底落定（不再自动重试/续跑）后的最终通知。
    pi.on("agent_settled", (event: any) => {
        if (event?.aborted === true) aborted = true;
    });

    // 会话进程退出前（reason=quit）上报最终结果。
    pi.on("session_shutdown", async (event: any, ctx: any) => {
        if (!event || event.reason !== "quit") return; // 会话替换（new/resume/fork/reload）不回报
        if (reported) return; // 幂等：一个会话进程只报一次
        reported = true;

        // 先等启动时的补投结束，避免进程退出把补投 POST 拦腰截断。
        try {
            await drainPromise;
        } catch {
            // 补投失败已留 spool，下个会话继续
        }

        const runIDRaw = envStr("XIAOMAN_RUN_ID");
        const runID = Number(runIDRaw);
        const dispatched = runIDRaw !== "" && Number.isFinite(runID) && runID > 0;

        let cliSessionID = "";
        try {
            cliSessionID = String(ctx?.sessionManager?.getSessionId?.() ?? "");
        } catch {
            // session id 拿不到就不带，服务端可从日志兜底解析
        }

        // 状态推导：模型失败/中断必须如实按 failed 上报（不看出错退出码）。
        let status = "done";
        let error = "";
        if (dispatched && turnCount === 0) {
            status = "failed";
            error = "pi 会话结束但没有任何模型输出（模型调用未发生或未返回）";
        } else if (aborted || lastOutcome === "aborted") {
            status = "failed";
            error = lastError || "执行被中断（aborted）";
        } else if (lastOutcome === "error") {
            status = "failed";
            error = lastError || "模型调用失败（pi turn outcome=error）";
        }

        const exitCode = status === "done" ? 0 : 1;
        const durationMs = Math.max(0, Date.now() - startedAt);
        const output = truncate(lastText, OUTPUT_LIMIT);
        const label = envStr("XIAOMAN_LABEL") || "Pi CLI";
        const dedupKey = dispatched
            ? `pi:run:${runID}`
            : `pi:sess:${cliSessionID || "unknown"}:${startedAt}`;

        const payload: Record<string, unknown> = {
            agent: envStr("XIAOMAN_AGENT") || "pi",
            label,
            task: envStr("XIAOMAN_TASK"),
            cwd: process.cwd(),
            task_id: envStr("XIAOMAN_TASK_ID"),
            status,
            exit_code: exitCode,
            error: error || null,
            duration_ms: durationMs,
            output,
            output_tail: output,
            dedup_key: dedupKey,
            report_source: "pi_extension",
        };
        if (dispatched) payload.run_id = runID;
        if (cliSessionID) payload.cli_session_id = cliSessionID;
        if (envStr("XIAOMAN_SESSION_ID")) payload.session_id = envStr("XIAOMAN_SESSION_ID");
        if (envStr("XIAOMAN_CLI_SESSION_ID")) payload.requested_cli_session_id = envStr("XIAOMAN_CLI_SESSION_ID");
        if (envStr("XIAOMAN_MODEL")) payload.requested_model = envStr("XIAOMAN_MODEL");
        if (envStr("XIAOMAN_SESSION_REUSED")) payload.session_reused = envStr("XIAOMAN_SESSION_REUSED") === "1";
        if (envStr("XIAOMAN_LOG_PATH")) payload.log_path = envStr("XIAOMAN_LOG_PATH");
        if (envStr("XIAOMAN_EXIT_PATH")) payload.exit_path = envStr("XIAOMAN_EXIT_PATH");

        const firstLine = output.split("\n").find((l) => l.trim() !== "") ?? "";
        const content = dispatched
            ? `${label} 任务结束：status=${status} exit_code=${exitCode} run_id=${runID} ${firstLine}`.trim()
            : `${label} 会话结束：status=${status} ${firstLine}`.trim();

        const body = {
            event_name: "agent_completed",
            channel: "agent_hook",
            source: "pi_extension",
            session_id: envStr("XIAOMAN_SESSION_ID") || "default",
            content: truncate(content, CONTENT_LIMIT),
            payload,
            metadata: {
                hook: "pi_extension",
                extension: "xiaoman-report",
                report_mode: "agent_self_report",
            },
        };

        // 1) 先同步写侧车结果文件（派发会话）：hook-runner 兜底对账的真实状态来源。
        //    路径经 resolveHubPath 解析成绝对路径（修复相对路径 ENOENT）。
        const resultPath = resolveHubPath(envStr("XIAOMAN_RESULT_PATH"));
        if (dispatched && resultPath) {
            try {
                writeFileSync(
                    resultPath,
                    JSON.stringify(
                        {
                            run_id: runID,
                            session_id: envStr("XIAOMAN_SESSION_ID"),
                            cli_session_id: cliSessionID,
                            status,
                            exit_code: exitCode,
                            error: error || null,
                            duration_ms: durationMs,
                            output_tail: output,
                            dedup_key: dedupKey,
                            finished_at: Date.now() / 1000,
                        },
                        null,
                        2,
                    ),
                );
            } catch (e) {
                console.error(`[xiaoman-report] 写结果侧车文件失败 ${resultPath}: ${e}`);
            }
        }

        // 2) 先落 spool 再 POST：POST 成功删 spool；失败保留，下个 pi 会话启动补投。
        //    （小满重启段/事件总线僵死时段的完成事件不再永久丢失。）
        const spool = spoolBody(dedupKey, body);
        const hookURL = envStr("XIAOMAN_HOOK_URL") || HOOK_URL_DEFAULT;
        const delivered = await postEvent(hookURL, body, POST_ATTEMPTS);
        if (delivered) {
            if (spool) clearSpool(spool);
        } else {
            console.error(
                `[xiaoman-report] 完成事件 POST 失败（重试耗尽，已留 spool 待补投: ${spool || "spool 也失败"}）: ` +
                    `${hookURL} run=${dispatched ? runID : "-"} status=${status} dedup=${dedupKey}`,
            );
        }
    });
}
