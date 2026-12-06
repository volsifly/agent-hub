// Package hookrunner 任务完成 hook 执行器（对应 app/task_hook_runner.py）。
//
// 派发解耦方案里的"hook 回调"载体：调度员派发任务时为每个 run 生成一份
// meta.json（含 CLI argv、prompt/log/exit 文件路径、回调地址、事件载荷基础字段），
// 然后以 `xiaoman hook-runner <meta.json>` 独立会话（setsid）拉起本子命令。
//
// 它做的事（与 CLI 同生命周期，跑完即退出）：
//  1. 以独立进程组运行 CLI agent：stdin=prompt 文件、stdout/stderr → log 文件、
//     超时（CLI_TIMEOUT_SECONDS，超时 killpg 整组）；
//  2. 退出码写入 <run_id>.exit.json（完成标记文件，兜底对账的数据来源）；
//  3. 向调度员本地事件入口 POST 一条 agent_completed 事件（有限次重试）。
//
// 文件信号约定（调度员对账只看这些文件，绝不探活本进程）：
//   - <run_id>.heartbeat：心跳文件（每 15s touch），mtime 停止更新即本进程已死；
//   - <run_id>.hook.json：钩子投递结束标记（POST 成功或重试耗尽后写入）。
package hookrunner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"xiaoman/internal/agentsessions"
	"xiaoman/internal/cliproc"
	"xiaoman/internal/db"
)

// HeartbeatInterval 心跳 touch 间隔（秒）。
const HeartbeatInterval = 15.0

func logf(format string, args ...any) {
	fmt.Printf("[task-hook] "+format+"\n", args...)
}

// Meta 一次派发的运行参数（JSON 结构与 Python 版 meta.json 兼容）。
type Meta struct {
	RunID      int64          `json:"run_id"`
	SessionID  string         `json:"session_id"`
	Argv       []string       `json:"argv"`
	Cwd        string         `json:"cwd"`
	PromptPath *string        `json:"prompt_path"`
	LogPath    string         `json:"log_path"`
	ExitPath   string         `json:"exit_path"`
	Timeout    float64        `json:"timeout"`
	HookURL    string         `json:"hook_url"`
	RetryTimes int            `json:"retry_times"`
	RetryIntv  float64        `json:"retry_interval"`
	Payload    map[string]any `json:"payload"`
	Env        map[string]any `json:"env"`

	// CLISessionID agent 侧会话 id（codex thread/rollout uuid、ACP session id 等）。
	// 派发时已知的直接带入；CLI 侧自生成时由 runner 从日志解析后回填，
	// 随完成事件 payload 上报（服务端免回查会话文件）。
	CLISessionID string `json:"cli_session_id,omitempty"`

	// ReportMode 完成事件回报模式：
	//   - ""（缺省）：runner 守进程收尾后代发 agent_completed（codex/omp/opcnode 等沿用）；
	//   - "agent_self_report"：agent 侧（pi 扩展）在会话结束时主动 POST 完成事件，
	//     runner 不再代发（仅在 agent 结果侧车缺失时才回退代发）。
	ReportMode string `json:"report_mode,omitempty"`

	// ResultPath agent 自报结果侧车文件路径（agent_self_report 模式使用）：
	// pi 扩展在会话结束、进程退出前把真实结果（含模型失败/中断的 failed 状态）
	// 同步写入该文件；runner 据此纠偏 exit.json 状态。
	ResultPath string `json:"result_path,omitempty"`

	// MetaPath meta.json 绝对路径（进程内传递，不落盘）
	MetaPath string `json:"-"`
}

func touchHeartbeat(metaFile string) {
	p := cliproc.Artifact(metaFile, "heartbeat")
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
		}
	}
}

func readLogTail(logPath string, limit int) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	readSize := int64(limit * 4)
	if st.Size() < readSize {
		readSize = st.Size()
	}
	buf := make([]byte, readSize)
	if _, err := f.ReadAt(buf, st.Size()-readSize); err != nil {
		return ""
	}
	s := strings.TrimSpace(string(buf))
	r := []rune(s)
	if len(r) > limit {
		s = string(r[len(r)-limit:])
	}
	return s
}

// sessionIDFromLog 从本次 run 的日志解析 CLI session id（codex "session id: uuid"、
// opcnode/ACP 首行 "session_id=ses_…"）。读全量日志（设上限防异常大文件），
// 避免"session id 行在日志开头、被 tail 截掉"的漏解析。
func sessionIDFromLog(logPath string) string {
	f, err := os.Open(logPath)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 8<<20))
	if err != nil {
		return ""
	}
	return agentsessions.ParseCLISessionID(string(data))
}

func postEvent(url string, body map[string]any, retries int, interval float64,
	heartbeat func()) (bool, string) {
	return PostEvent(url, body, retries, interval, heartbeat)
}

// completionProxy keeps callbacks to this host on a direct connection, including
// a LAN address used when the dispatcher does not listen on loopback.
func completionProxy(fallback func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		ip := net.ParseIP(req.URL.Hostname())
		if ip != nil {
			if ip.IsLoopback() {
				return nil, nil
			}
			addrs, _ := net.InterfaceAddrs()
			for _, addr := range addrs {
				if local, ok := addr.(*net.IPNet); ok && local.IP.Equal(ip) {
					return nil, nil
				}
			}
		}
		return fallback(req)
	}
}

// PostEvent 向调度员事件入口投递完成事件（有限次重试），供 hook-runner 与
// codexapp（app-server 路径）共用，保证事件载荷形状一致。
func PostEvent(url string, body map[string]any, retries int, interval float64,
	heartbeat func()) (bool, string) {
	data, _ := json.Marshal(body)
	var lastErr string
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = completionProxy(http.ProxyFromEnvironment)
	defer transport.CloseIdleConnections()
	client := &http.Client{Timeout: 10 * time.Second, Transport: transport}
	for attempt := 1; attempt <= retries; attempt++ {
		if heartbeat != nil {
			heartbeat()
		}
		resp, err := client.Post(url, "application/json", bytes.NewReader(data))
		if err == nil {
			_, _ = ioReadAll(resp)
			_ = resp.Body.Close()
			if resp.StatusCode < 400 {
				logf("run#%v 完成事件已回报 (第 %d 次尝试)", body["payload"].(map[string]any)["run_id"], attempt)
				return true, ""
			}
			lastErr = fmt.Sprintf("HTTP %d", resp.StatusCode)
		} else {
			lastErr = err.Error()
		}
		logf("回调失败（%d/%d）: %s", attempt, retries, lastErr)
		if attempt < retries {
			time.Sleep(time.Duration(interval * float64(time.Second)))
		}
	}
	return false, lastErr
}

// BuildEventBody 构造 agent_completed 事件请求体（hook-runner 与 codexapp 共用）。
func BuildEventBody(meta *Meta, status string, exitCode int64, errMsg string,
	durationMs int64, tailLog string) map[string]any {
	payload := map[string]any{}
	for k, v := range meta.Payload {
		payload[k] = v
	}
	payload["run_id"] = meta.RunID
	payload["status"] = status
	payload["exit_code"] = exitCode
	payload["error"] = nilIfEmpty(errMsg)
	payload["duration_ms"] = durationMs
	payload["output"] = tailLog
	payload["output_tail"] = tailLog
	payload["log_path"] = meta.LogPath
	payload["exit_path"] = meta.ExitPath
	// 源头携带 CLI session id（codex thread id / ACP session id 等）：
	// 服务端据此落台账/会话表，不再回查 ~/.codex/sessions 等文件。
	if meta.CLISessionID != "" {
		payload["cli_session_id"] = meta.CLISessionID
	}

	label, _ := payload["label"].(string)
	if label == "" {
		if a, _ := payload["agent"].(string); a != "" {
			label = a
		} else {
			label = "agent"
		}
	}
	firstLine := ""
	if tailLog != "" {
		for _, line := range strings.Split(tailLog, "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				r := []rune(line)
				if len(r) > 120 {
					line = string(r[:120])
				}
				firstLine = line
				break
			}
		}
	}
	content := fmt.Sprintf("%s 任务结束：status=%s exit_code=%d run_id=%d %s",
		label, status, exitCode, meta.RunID, firstLine)
	if sid, _ := payload["cli_session_id"].(string); sid != "" {
		content += fmt.Sprintf(" [session: %s]", sid)
	}
	return map[string]any{
		"event_name": "agent_completed",
		"channel":    "agent_hook",
		"source":     "task_hook_runner",
		"session_id": orDefault(meta.SessionID, "default"),
		"content":    content,
		"payload":    payload,
		"metadata": map[string]any{
			"hook": "task_hook_runner", "meta_path": meta.MetaPath,
		},
	}
}

func ioReadAll(resp *http.Response) ([]byte, error) {
	buf := make([]byte, 0, 512)
	tmp := make([]byte, 512)
	for {
		n, err := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			return buf, nil
		}
	}
}

// recordCLIPid CLI 真实 pid/pgid 落库（best-effort：失败不阻断执行，pids.json 仍是权威来源）。
func recordCLIPid(runID int64, cliPid int) {
	defer func() { _ = recover() }()
	dbPath := os.Getenv("AGENT_HUB_DB")
	if dbPath == "" {
		dataDir := os.Getenv("AGENT_HUB_DATA_DIR")
		if dataDir == "" {
			dataDir = "data"
		}
		dbPath = dataDir + "/agent_hub.sqlite3"
	}
	database, err := db.Open(dbPath)
	if err != nil {
		return
	}
	defer database.Close()
	info := cliproc.Process(cliPid)
	var pgidPtr *int64
	if info != nil {
		p := int64(info.PGid)
		pgidPtr = &p
	}
	_ = database.SetRunCLIPid(runID, int64(cliPid), pgidPtr)
}

// Main hook-runner 子命令入口：metaPath 为 meta.json 路径。返回进程退出码。
func Main(metaPath string) int {
	b, err := os.ReadFile(metaPath)
	if err != nil {
		logf("读取 meta 失败: %v", err)
		return 1
	}
	var meta Meta
	if err := json.Unmarshal(b, &meta); err != nil {
		logf("解析 meta 失败: %v", err)
		return 1
	}
	started := time.Now()
	metaFile, _ := filepath.Abs(metaPath)
	meta.MetaPath = metaFile
	touchHeartbeat(metaFile) // 首跳：启动即写，调度员对账据此识别"runner 在途"

	// 启动闸门：stop.json 已存在（用户停止）→ 不再启动 CLI
	stopPath := cliproc.Artifact(metaFile, "stop.json")
	unlock, err := cliproc.FileLock(cliproc.Artifact(metaFile, "launch.lock"))
	if err != nil {
		logf("启动锁失败: %v", err)
		return 1
	}
	if _, err := os.Stat(stopPath); err == nil {
		unlock()
		return 0
	}
	runner := cliproc.Process(os.Getpid())
	identities := map[string]any{"boot_id": cliproc.BootID, "runner": runner}
	pidsPath := cliproc.Artifact(metaFile, "pids.json")
	_ = cliproc.WriteJSON(pidsPath, identities)

	// CLI 独立进程组（仍在 runner 会话内），超时可单独停止 CLI 组
	cmd := exec.Command(meta.Argv[0], meta.Argv[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if meta.PromptPath != nil && *meta.PromptPath != "" {
		if pf, err := os.Open(*meta.PromptPath); err == nil {
			defer pf.Close()
			cmd.Stdin = pf
		} else {
			cmd.Stdin = nil
		}
	} else {
		cmd.Stdin = nil
	}
	logFile, err := os.OpenFile(meta.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		logf("打开日志文件失败: %v", err)
		unlock()
		return 1
	}
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.Dir = meta.Cwd
	if meta.Env != nil && len(meta.Env) > 0 {
		env := os.Environ()
		for k, v := range meta.Env {
			if sv, ok := v.(string); ok {
				env = append(env, k+"="+sv)
			}
		}
		cmd.Env = env
	}
	if err := cmd.Start(); err != nil {
		logf("启动 CLI 失败: %v", err)
		_ = logFile.Close()
		unlock()
		// 启动失败也按 failed 收尾（exit.json 兜底对账可读到），任务不被无声吞掉
		writeExit(&meta, "failed", nil, "CLI 启动失败: "+err.Error(), 0)
		return 1
	}
	cliPid := cmd.Process.Pid
	identities["cli"] = cliproc.Process(cliPid)
	_ = cliproc.WriteJSON(pidsPath, identities)
	recordCLIPid(meta.RunID, cliPid)
	unlock()

	cliGroup := func() []*cliproc.PInfo {
		var out []*cliproc.PInfo
		for _, p := range cliproc.SessionMembers(runner) {
			if p.PGid == cliPid {
				out = append(out, p)
			}
		}
		return out
	}

	// 分片等待 CLI 退出，每片 touch 一次心跳；超时只结束 CLI 组，runner 仍写退出标记
	var exitCode int64 = 0
	var status, errMsg string = "", ""
	deadline := time.Time{}
	if meta.Timeout > 0 {
		deadline = started.Add(time.Duration(meta.Timeout * float64(time.Second)))
	}
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	waiting := true
	for waiting {
		touchHeartbeat(metaFile)
		select {
		case err := <-waitDone:
			exitCode = exitCodeOf(err)
			waiting = false
		case <-time.After(time.Duration(HeartbeatInterval * float64(time.Second))):
			if !deadline.IsZero() && time.Now().After(deadline) {
				if !cliproc.TerminateGroups(cliGroup, 0) {
					_ = syscall.Kill(-cliPid, syscall.SIGKILL)
				}
				<-waitDone
				exitCode = 124
				status = "timeout"
				errMsg = fmt.Sprintf("执行超过 %ds，已终止", int(meta.Timeout))
				waiting = false
			}
		}
	}
	if status == "" {
		if exitCode == 0 {
			status = "done"
		} else {
			status = "failed"
			errMsg = fmt.Sprintf("CLI 以退出码 %d 结束", exitCode)
		}
	}
	_ = logFile.Close()
	if len(cliGroup()) > 0 && !cliproc.TerminateGroups(cliGroup, 0) {
		logf("CLI 退出后仍有进程占用执行组")
	}
	durationMs := time.Since(started).Milliseconds()

	// 用户停止：不写退出标记、不回报（停止链路自己写 terminated）
	if _, err := os.Stat(stopPath); err == nil {
		return 0
	}

	// agent 自报结果侧车（agent_self_report 模式）：pi 扩展在进程退出前已把真实
	// 结果写入侧车文件（模型失败/中断按 failed，修正"退出码 0 但模型失败"的误报）。
	// 侧车命中 → runner 只负责把纠偏后的状态落进 exit.json（兜底对账数据源），
	// 完成事件由 agent 侧自行 POST，runner 不再代发、也不写 hook.json
	// （对账靠心跳失联阈值兜底，避免抢在扩展事件之前按标记文件收尾）。
	agentSelfReported := false
	if meta.ReportMode == "agent_self_report" {
		if res := waitForAgentResult(meta.ResultPath, agentResultGrace); res != nil {
			agentSelfReported = true
			if finishStatusValid(res.Status) {
				status = res.Status
			}
			if status == "done" {
				errMsg = ""
			} else if res.Error != "" {
				errMsg = res.Error
			} else if errMsg == "" {
				errMsg = "agent 上报失败（未提供错误详情）"
			}
			if res.ExitCode != nil {
				exitCode = *res.ExitCode
			}
			if res.DurationMs > 0 {
				durationMs = res.DurationMs
			}
			logf("run#%d 已读取 agent 自报结果侧车：status=%s exit_code=%d", meta.RunID, status, exitCode)
		}
	}
	writeExit(&meta, status, &exitCode, errMsg, durationMs)

	if meta.ReportMode == "agent_self_report" {
		if agentSelfReported {
			logf("run#%d agent 自回报模式：完成事件由 agent 侧（pi 扩展）POST，runner 跳过代发", meta.RunID)
			return 0
		}
		if status != "timeout" {
			// 设计铁律（2026-11-19 用户明确）：pi 的完成通知唯一来源是 agent 侧主动
			// POST（pi 扩展 → /api/events），runner 不得读退出码拼完成事件兜底。
			// 侧车缺失（扩展未装载 / 扩展 POST 重试耗尽）时到此为止：exit.json 里的
			// 退出码仅作观察数据，完成事件等待 agent POST，收尾靠心跳失联对账。
			logf("⚠️ run#%d 未发现 agent 自报结果侧车（%s），按 POST-only 设计不代发完成事件（exit_code=%d 仅作观察）",
				meta.RunID, meta.ResultPath, exitCode)
			return 0
		}
		// 执行超时是调度器主动终止（扩展进程被杀、无机会自报）：由 runner 通报
		// timeout 事件。status 来自 deadline 判定而非退出码，不属于退出码判完成。
		logf("⚠️ run#%d 执行超时被终止且无 agent 侧车，由 runner 通报 timeout 事件", meta.RunID)
	}

	tailLog := readLogTail(meta.LogPath, 4000)
	// 源头带 session id：派发时未预生成（codex / opcnode 等 id 由 CLI 侧生成）→
	// 从本次 run 的日志解析实际 id，随事件 payload 上报，服务端免回查会话文件。
	if meta.CLISessionID == "" {
		if sid := sessionIDFromLog(meta.LogPath); sid != "" {
			meta.CLISessionID = sid
			logf("run#%d 从日志解析出 CLI session id: %s", meta.RunID, sid)
		}
	}
	body := BuildEventBody(&meta, status, exitCode, errMsg, durationMs, tailLog)
	retries := meta.RetryTimes
	if retries <= 0 {
		retries = 6
	}
	intv := meta.RetryIntv
	if intv <= 0 {
		intv = 3
	}
	ok, postErr := postEvent(meta.HookURL, body, retries, intv,
		func() { touchHeartbeat(metaFile) })
	_ = cliproc.WriteJSON(cliproc.Artifact(metaFile, "hook.json"), map[string]any{
		"run_id": meta.RunID, "delivered": ok, "error": postErr,
		"finished_at": float64(time.Now().UnixMilli()) / 1000,
	})
	if !ok {
		// 明确降级：不静默。事件没送出去，exit.json/log 已落盘，等对账收尾。
		logf("⚠️ 完成事件重试耗尽（降级为标记文件对账）: %s", postErr)
		return 2
	}
	return 0
}

func exitCodeOf(err error) int64 {
	if err == nil {
		return 0
	}
	if ee, ok := err.(*exec.ExitError); ok {
		return int64(ee.ExitCode())
	}
	return -1
}

func writeExit(meta *Meta, status string, exitCode *int64, errMsg string, durationMs int64) {
	info := map[string]any{
		"run_id": meta.RunID, "status": status, "exit_code": exitCode,
		"error": nilIfEmpty(errMsg), "duration_ms": durationMs,
		"finished_at": float64(time.Now().UnixMilli()) / 1000,
	}
	_ = cliproc.WriteJSON(meta.ExitPath, info)
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// ---------- agent 自报结果侧车（agent_self_report 模式，pi 扩展写入） ----------

// agentResultGrace 结果侧车文件的等待宽限：pi 扩展在 session_shutdown（进程退出前）
// 同步写文件，正常情况下 CLI 退出时文件已就绪（首读即中）；宽限只为兜住极端调度延迟。
var agentResultGrace = 6 * time.Second

// AgentResult pi 扩展写入的结果侧车：真实执行状态（含模型失败/中断），
// 供 runner 纠偏 exit.json；POST 失败时调度侧对账据此拿到正确状态。
type AgentResult struct {
	RunID        int64   `json:"run_id"`
	SessionID    string  `json:"session_id"`
	CLISessionID string  `json:"cli_session_id"`
	Status       string  `json:"status"`
	ExitCode     *int64  `json:"exit_code"`
	Error        string  `json:"error"`
	DurationMs   int64   `json:"duration_ms"`
	OutputTail   string  `json:"output_tail"`
	DedupKey     string  `json:"dedup_key"`
	FinishedAt   float64 `json:"finished_at"`
}

// waitForAgentResult 轮询读取 agent 自报结果侧车，grace 内未出现（或格式损坏）
// 返回 nil，调用方回退 runner 代发。
func waitForAgentResult(path string, grace time.Duration) *AgentResult {
	if path == "" {
		return nil
	}
	deadline := time.Now().Add(grace)
	for {
		if b, err := os.ReadFile(path); err == nil {
			var res AgentResult
			if json.Unmarshal(b, &res) == nil && res.Status != "" {
				return &res
			}
			logf("解析 agent 自报结果侧车失败（按缺失处理）: %s", path)
			return nil
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// finishStatusValid 侧车状态必须是台账认可的终态，防止扩展异常写脏对账数据。
func finishStatusValid(s string) bool {
	switch s {
	case "done", "failed", "timeout", "interrupted", "terminated", "canceled":
		return true
	}
	return false
}
