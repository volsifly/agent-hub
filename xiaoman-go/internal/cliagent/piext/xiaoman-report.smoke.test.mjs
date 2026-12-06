// xiaoman-report.smoke.test.mjs — pi 自报扩展 xiaoman-report.ts 的行为级自验。
//
// Go 侧测试（piext_test.go）只验证「扩展文件被安装」；本脚本用 pi 自带的 jiti
// 加载器真实加载同一个 TS 文件（与 pi 运行时同一加载路径），伪造 pi 事件与 ctx，
// 起本地 HTTP 服务接收 POST，断言扩展的核心契约：
//   1. 用户自启会话（无 XIAOMAN_RUN_ID）：session_shutdown(quit) → POST
//      agent_completed（channel=agent_hook, source=pi_extension），dedup_key=pi:sess:*；
//   2. 小满派发会话（XIAOMAN_RUN_ID 等上下文齐全）：payload 带数值 run_id、
//      dedup_key=pi:run:<id>，且 POST 前先写结果侧车文件（hook-runner 对账来源）；
//   3. 模型失败（turn_end outcome=error）→ status=failed（不看出错退出码）；
//   4. 中断（agent_settled aborted=true）→ status=failed；
//   5. 会话替换（reason=new/resume/fork/reload）不回报；
//   6. 同一进程幂等：两次 quit 只报一次；
//   7. hub 不可达：不抛异常、有限窗口内放弃（8次×3s 退避 ≈50s 设计窗口），
//      且失败后保留 spool 文件待下会话补投；
//   8. spool 补投：预置一个过期的 spool 文件，新会话 session_start 自动补投
//      （POST 到达 + 文件删除）；
//   9. 相对路径侧车（历史 ENOENT 现场）解析成绝对路径落盘（场景 2 覆盖）。
//
// 运行：node internal/cliagent/piext/xiaoman-report.smoke.test.mjs
// （jiti 取自 pi 安装目录，无需额外安装依赖；不调模型、不需要 agent-hub 在跑；
//   spool 目录隔离到临时目录，不污染真实 ~/.pi）

import { createServer } from "node:http";
import { createRequire } from "node:module";
import { existsSync, mkdirSync, readFileSync, rmSync, utimesSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

// 隔离：清掉继承自派发环境的 XIAOMAN_*（本测试可能就在 pi 会话里跑，会继承
// XIAOMAN_RUN_ID 等），spool 目录指到临时目录，避免污染真实 ~/.pi 与生产 hub。
for (const k of Object.keys(process.env)) {
  if (k.startsWith("XIAOMAN_")) delete process.env[k];
}
const SPOOL_TEST_DIR = join(tmpdir(), `pi-smoke-spool-${process.pid}`);
rmSync(SPOOL_TEST_DIR, { recursive: true, force: true });
mkdirSync(SPOOL_TEST_DIR, { recursive: true });
process.env.XIAOMAN_SPOOL_DIR = SPOOL_TEST_DIR;

const PI_DIR =
  process.env.PI_DIR ||
  "/home/volsifly/.nvm/versions/node/v22.22.2/lib/node_modules/@earendil-works/pi-coding-agent";

const require = createRequire(PI_DIR + "/package.json");
const { createJiti } = require("jiti");
const jiti = createJiti(import.meta.url);
const mod = await jiti.import("./xiaoman-report.ts");
if (typeof mod.default !== "function") {
  console.error("FAIL: 扩展缺少 default export 函数");
  process.exit(1);
}

// ---------- 测试基建 ----------
const server = createServer(() => {});
await new Promise((r) => server.listen(0, "127.0.0.1", r));
const port = server.address().port;

let failures = 0;
function check(name, cond, detail = "") {
  if (cond) console.log(`PASS: ${name}`);
  else {
    failures++;
    console.error(`FAIL: ${name}${detail ? " — " + detail : ""}`);
  }
}

function makePi() {
  const handlers = {};
  return {
    handlers,
    pi: {
      on(event, handler) {
        (handlers[event] ||= []).push(handler);
      },
    },
  };
}

async function emit(handlers, event, ...rest) {
  for (const fn of handlers[event] || []) await fn(...rest);
}

function receiveOne() {
  return new Promise((resolve, reject) => {
    const t = setTimeout(() => reject(new Error("等待 POST 超时")), 10000);
    server.once("request", (req, res) => {
      let body = "";
      req.on("data", (c) => (body += c));
      req.on("end", () => {
        clearTimeout(t);
        res.writeHead(200, { "Content-Type": "application/json" });
        res.end('{"ok":true}');
        try {
          resolve({ req, body: JSON.parse(body) });
        } catch (e) {
          reject(e);
        }
      });
    });
  });
}

function withEnv(env, fn) {
  const saved = { ...process.env };
  for (const [k, v] of Object.entries(env)) process.env[k] = v;
  return Promise.resolve(fn()).finally(() => {
    for (const k of Object.keys(env)) delete process.env[k];
    Object.assign(process.env, saved);
  });
}

const userCtx = {
  cwd: "/tmp/demo",
  sessionManager: {
    getSessionId: () => "2026-11-19T01-00-00-000Z_user-sess",
  },
};

// ---------- 场景 1：用户自启会话，正常完成 ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  const waiter = receiveOne();
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  await emit(handlers, "turn_end", {
    outcome: "completed",
    message: {
      role: "assistant",
      content: [{ type: "text", text: "仓库结构如下：xiaoman-go/…\n第二行。" }],
      stopReason: "stop",
    },
  });
  await emit(handlers, "agent_settled", { aborted: false });
  await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  const { body } = await waiter;
  check("自启会话 event_name=agent_completed", body.event_name === "agent_completed", body.event_name);
  check("自启会话 channel=agent_hook", body.channel === "agent_hook", body.channel);
  check("自启会话 source=pi_extension", body.source === "pi_extension", body.source);
  check("自启会话 metadata.extension=xiaoman-report", body.metadata?.extension === "xiaoman-report");
  check("自启会话 dedup_key=pi:sess:*", String(body.payload?.dedup_key || "").startsWith("pi:sess:"), body.payload?.dedup_key);
  check("自启会话 不带 run_id", body.payload?.run_id === undefined);
  check("自启会话 status=done", body.payload?.status === "done", body.payload?.status);
  check("自启会话 cli_session_id 回传", body.payload?.cli_session_id === "2026-11-19T01-00-00-000Z_user-sess", body.payload?.cli_session_id);
  check("自启会话 session_id 兜底 default", body.session_id === "default", body.session_id);
  check("自启会话 content 含输出首行", String(body.content || "").includes("仓库结构如下"), body.content);
  check("自启会话 report_source=pi_extension", body.payload?.report_source === "pi_extension");
});

// ---------- 场景 2：小满派发会话（XIAOMAN_* 上下文齐全，侧车用相对路径复现历史 ENOENT） ----------
{
  const sidecarRel = `pi-smoke-sidecar-${process.pid}.json`;
  const sidecarAbs = join(process.cwd(), sidecarRel);
  rmSync(sidecarAbs, { force: true });
  await withEnv({
    XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events`,
    XIAOMAN_RUN_ID: "123",
    XIAOMAN_TASK_ID: "task-abc",
    XIAOMAN_SESSION_ID: "conversation:default",
    XIAOMAN_LABEL: "Pi CLI",
    XIAOMAN_TASK: "把仓库结构梳理成文档",
    XIAOMAN_RESULT_PATH: sidecarRel,
    XIAOMAN_AGENT: "pi",
  }, async () => {
    const { handlers, pi } = makePi();
    mod.default(pi);
    const waiter = receiveOne();
    await emit(handlers, "session_start", { reason: "startup" }, userCtx);
    await emit(handlers, "turn_end", {
      outcome: "completed",
      message: { role: "assistant", content: "结构梳理完成", stopReason: "stop" },
    });
    await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
    const { body } = await waiter;
    check("派发会话 payload.run_id=123（数值）", body.payload?.run_id === 123, JSON.stringify(body.payload?.run_id));
    check("派发会话 dedup_key=pi:run:123", body.payload?.dedup_key === "pi:run:123", body.payload?.dedup_key);
    check("派发会话 task_id 回传", body.payload?.task_id === "task-abc", body.payload?.task_id);
    check("派发会话 session_id=XIAOMAN_SESSION_ID", body.session_id === "conversation:default", body.session_id);
    check("派发会话 content 含 run_id", String(body.content || "").includes("run_id=123"), body.content);
    check("相对侧车路径解析为绝对路径落盘", existsSync(sidecarAbs), sidecarAbs);
    const side = JSON.parse(readFileSync(sidecarAbs, "utf8"));
    check("结果侧车已写：run_id/status", side.run_id === 123 && side.status === "done", JSON.stringify(side));
    rmSync(sidecarAbs, { force: true });
  });
}

// ---------- 场景 3：模型失败 → failed ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  const waiter = receiveOne();
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  await emit(handlers, "turn_end", {
    outcome: "error",
    message: { role: "assistant", content: [], stopReason: "error", errorMessage: "402 quota exceeded" },
  });
  await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  const { body } = await waiter;
  check("模型失败 status=failed", body.payload?.status === "failed", body.payload?.status);
  check("模型失败 error 带原因", body.payload?.error === "402 quota exceeded", body.payload?.error);
  check("模型失败 exit_code=1", body.payload?.exit_code === 1);
});

// ---------- 场景 4：中断（agent_settled aborted） → failed ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  const waiter = receiveOne();
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  await emit(handlers, "turn_end", {
    outcome: "aborted",
    message: { role: "assistant", content: [{ type: "text", text: "做到一半" }], stopReason: "aborted" },
  });
  await emit(handlers, "agent_settled", { aborted: true });
  await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  const { body } = await waiter;
  check("中断 status=failed", body.payload?.status === "failed", body.payload?.status);
  check("中断 error 注明 aborted", String(body.payload?.error || "").includes("中断"), body.payload?.error);
});

// ---------- 场景 5：会话替换（reason=new）不回报 ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  let got = false;
  server.once("request", () => {
    got = true;
    res200();
  });
  function res200() {}
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  await emit(handlers, "turn_end", { outcome: "completed", message: { role: "assistant", content: "x" } });
  await emit(handlers, "session_shutdown", { reason: "new" }, userCtx);
  await new Promise((r) => setTimeout(r, 500));
  check("reason=new 不回报", !got);
});

// ---------- 场景 6：同进程幂等（两次 quit 只报一次） ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  const waiter = receiveOne();
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  await emit(handlers, "turn_end", { outcome: "completed", message: { role: "assistant", content: "x" } });
  await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  await waiter;
  let second = false;
  server.once("request", () => {
    second = true;
  });
  await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  await new Promise((r) => setTimeout(r, 500));
  check("同进程第二次 quit 不重复上报", !second);
});

// ---------- 场景 7：hub 不可达不抛异常、有限窗口内放弃、失败保留 spool ----------
await withEnv({ XIAOMAN_HOOK_URL: "http://127.0.0.1:1/api/events", XIAOMAN_RUN_ID: "777" }, async () => {
  const { handlers, pi } = makePi();
  mod.default(pi);
  const t0 = Date.now();
  let threw = false;
  try {
    await emit(handlers, "session_start", { reason: "startup" }, userCtx);
    await emit(handlers, "session_shutdown", { reason: "quit" }, userCtx);
  } catch {
    threw = true;
  }
  const cost = Date.now() - t0;
  check("hub 不可达不抛异常", !threw);
  // 8 次 × 3s 退避 + 4s 超时 ≈ 50s 设计窗口（扛小满 restart_self ≈17s 不监听段）；
  // 连接拒绝会快速失败，实际 ≈ 21~30s。失败后必须保留 spool 待下会话补投。
  check("hub 不可达窗口内放弃（≤60s）", cost <= 60000, `${cost}ms`);
  const kept = join(SPOOL_TEST_DIR, "pi-run-777.json");
  check("失败后保留 spool 文件待补投", existsSync(kept), kept);
  rmSync(kept, { force: true });
});

// ---------- 场景 8：spool 补投（上一进程失败遗留 → 新会话启动时补投） ----------
await withEnv({ XIAOMAN_HOOK_URL: `http://127.0.0.1:${port}/api/events` }, async () => {
  const stale = join(SPOOL_TEST_DIR, "pi-run-888.json");
  const staleBody = {
    event_name: "agent_completed",
    channel: "agent_hook",
    source: "pi_extension",
    session_id: "default",
    content: "Pi CLI 任务结束（补投）run_id=888",
    payload: { dedup_key: "pi:run:888", run_id: 888, status: "done" },
  };
  writeFileSync(stale, JSON.stringify(staleBody));
  const old = new Date(Date.now() - 10 * 60 * 1000);
  utimesSync(stale, old, old); // mtime 拨旧 10 分钟，跨过 SPOOL_MIN_AGE_MS
  const { handlers, pi } = makePi();
  mod.default(pi);
  const waiter = receiveOne();
  await emit(handlers, "session_start", { reason: "startup" }, userCtx);
  const { body } = await waiter;
  check("补投到达：dedup_key=pi:run:888", body.payload?.dedup_key === "pi:run:888", JSON.stringify(body.payload?.dedup_key));
  await new Promise((r) => setTimeout(r, 300));
  check("补投成功后 spool 文件已删除", !existsSync(stale), stale);
});

server.close();
if (failures > 0) {
  console.error(`\n${failures} 项断言失败`);
  process.exit(1);
}
console.log("\n全部断言通过 ✔");
