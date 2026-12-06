// ACP 完成回调：适配器在 ACP 协议层拿到任务真实结局（session/prompt 的
// stopReason）后，主动把完成事件 POST 回小满事件接口（/api/events，
// event_name=agent_completed），并同步写结果侧车文件（<run>.agent-result.json）。
//
// 设计铁律（2026-11-19 起，用户多次明确）：任务完成上报 = agent/任务完成后
// 主动 POST 回事件接口；调度侧（hook-runner）不得用退出码/进程状态判定完成。
// opencode/opcnode/omp 走 ACP 接入，agent 侧的"主动上报"载体就是本适配器——
// 它是唯一在 ACP 协议层亲眼看到 stopReason 的组件，由它代 agent 发出完成回调
// （与 codex/codebuddy 的 hook 脚本 POST、pi 的 piext 扩展 POST 同一契约）。
// hook-runner 侧 report_mode=agent_self_report 据此跳过代发，侧车仅用于
// 纠偏 exit.json 状态与兜底对账。
//
// 事件载荷形状与 hook-runner 的 BuildEventBody 保持一致（服务端同一收账入口）；
// 本包保持叶子依赖（不 import 内部包，避免 acp↔config 环）。
//
// 上报上下文全部来自派发时注入的环境变量（XIAOMAN_*，见 cliagent.dispatch.go
// 的 applyAgentSelfReportMeta）；XIAOMAN_RUN_ID 缺失视为非派发会话（用户手动
// 跑 xiaoman acp），不回报。
package acp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// 完成事件 POST 重试参数：6 次 × 3s 退避、单次 10s 超时。完成事件是 agent 侧
// 唯一一次上报机会，服务端短暂重启（pm2 restart_self ≈17s）不得丢。
const (
	reportAttempts  = 6
	reportInterval  = 3 * time.Second
	reportTimeout   = 10 * time.Second
	reportTailLimit = 4000
)

// reportContext 一次派发 run 的上报上下文（全部来自环境变量）。
type reportContext struct {
	RunID         int64
	Agent         string
	HookURL       string
	SessionID     string
	TaskID        string
	Label         string
	Task          string
	LogPath       string
	ExitPath      string
	ResultPath    string
	CLISessionID  string
	SessionReused bool
	Model         string
}

// reportContextFromEnv 从进程环境解析上报上下文；非派发会话（无 XIAOMAN_RUN_ID）
// 返回 nil，调用方跳过上报。
func reportContextFromEnv() *reportContext {
	runID, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("XIAOMAN_RUN_ID")), 10, 64)
	if err != nil || runID <= 0 {
		return nil // 非派发会话：不回报
	}
	return &reportContext{
		RunID:         runID,
		Agent:         envOr("XIAOMAN_AGENT", "opencode"),
		HookURL:       envOr("XIAOMAN_HOOK_URL", ""),
		SessionID:     envOr("XIAOMAN_SESSION_ID", ""),
		TaskID:        envOr("XIAOMAN_TASK_ID", ""),
		Label:         envOr("XIAOMAN_LABEL", ""),
		Task:          envOr("XIAOMAN_TASK", ""),
		LogPath:       envOr("XIAOMAN_LOG_PATH", ""),
		ExitPath:      envOr("XIAOMAN_EXIT_PATH", ""),
		ResultPath:    envOr("XIAOMAN_RESULT_PATH", ""),
		CLISessionID:  envOr("XIAOMAN_CLI_SESSION_ID", ""),
		SessionReused: envOr("XIAOMAN_SESSION_REUSED", "") == "1",
		Model:         envOr("XIAOMAN_MODEL", ""),
	}
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// report 发出完成回调：写结果侧车（hook-runner 纠偏/跳过代发的依据）+
// POST agent_completed 事件到小满。任何失败只记 stderr，绝不影响适配器退出码。
// cliSessionID 传适配器实际拿到的 ACP session id（resume 降级新建时与请求值不同，
// 服务端据此轮换复用表）。
func (r *reportContext) report(status, errMsg string, exitCode int64,
	durationMs int64, cliSessionID string) {
	if r == nil {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			fmt.Printf("[acp] 完成回调异常（忽略）: %v\n", rec)
		}
	}()

	tail := logTail(r.LogPath, reportTailLimit)
	payload := map[string]any{
		"agent":          r.Agent,
		"label":          r.Label,
		"task":           r.Task,
		"cwd":            mustCwd(),
		"task_id":        r.TaskID,
		"session_reused": r.SessionReused,
		"run_id":         r.RunID,
		"status":         status,
		"exit_code":      exitCode,
		"error":          nilIfEmpty(errMsg),
		"duration_ms":    durationMs,
		"output":         tail,
		"output_tail":    tail,
		"report_source":  "acp_adapter",
		"dedup_key":      fmt.Sprintf("acp:run:%d", r.RunID),
		"log_path":       r.LogPath,
		"exit_path":      r.ExitPath,
	}
	if cliSessionID != "" {
		payload["cli_session_id"] = cliSessionID
	}
	if r.CLISessionID != "" {
		payload["requested_cli_session_id"] = r.CLISessionID
	}
	if r.Model != "" {
		payload["requested_model"] = r.Model
	}
	label := r.Label
	if label == "" {
		label = r.Agent
	}
	firstLine := ""
	for _, line := range strings.Split(tail, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if rr := []rune(line); len(rr) > 120 {
				line = string(rr[:120])
			}
			firstLine = line
			break
		}
	}
	content := fmt.Sprintf("%s 任务结束：status=%s exit_code=%d run_id=%d %s",
		label, status, exitCode, r.RunID, firstLine)
	if cliSessionID != "" {
		content += fmt.Sprintf(" [session: %s]", cliSessionID)
	}
	body := map[string]any{
		"event_name": "agent_completed",
		"channel":    "agent_hook",
		"source":     "acp_adapter",
		"session_id": orDefault(r.SessionID, "default"),
		"content":    content,
		"payload":    payload,
		"metadata": map[string]any{
			"hook": "acp_adapter", "report_mode": "agent_self_report",
		},
	}

	// 1) 先同步写结果侧车：hook-runner 读到后据此纠偏 exit.json 并跳过代发。
	//    派发方仍在跑旧二进制时会注入相对路径（相对小满仓库根），而 ACP 进程
	//    cwd 是任务工作目录 → 直接写必 ENOENT、侧车永久缺失。这里按「cwd 祖先链
	//    找到父目录存在的根 → 部署根兜底」解析成绝对路径（与 pi 扩展同口径）。
	if r.ResultPath != "" {
		res := map[string]any{
			"run_id":         r.RunID,
			"session_id":     r.SessionID,
			"cli_session_id": cliSessionID,
			"status":         status,
			"exit_code":      exitCode,
			"error":          nilIfEmpty(errMsg),
			"duration_ms":    durationMs,
			"output_tail":    tail,
			"dedup_key":      fmt.Sprintf("acp:run:%d", r.RunID),
			"finished_at":    float64(time.Now().UnixMilli()) / 1000,
		}
		resultPath := resolveHubPath(r.ResultPath)
		if err := writeJSONFile(resultPath, res); err != nil {
			fmt.Printf("[acp] 写结果侧车失败 %s: %v\n", resultPath, err)
		}
	}

	// 2) POST 完成事件到小满（有限次重试；失败只记日志，不影响适配器退出）。
	hookURL := r.HookURL
	if hookURL == "" {
		fmt.Println("[acp] ⚠️ 未配置 XIAOMAN_HOOK_URL，完成事件无法上报")
		return
	}
	if !postEvent(hookURL, body) {
		fmt.Printf("[acp] ⚠️ 完成事件 POST 失败（重试耗尽）: %s run=%d status=%s\n",
			hookURL, r.RunID, status)
	}
}

// postEvent 直连 POST（Transport 不配 Proxy：完成回调目标是本机/内网地址，
// 不能被 HTTP_PROXY 环境变量劫持——与 opencode 插件 node:http 直连同理由）。
func postEvent(url string, body map[string]any) bool {
	data, err := json.Marshal(body)
	if err != nil {
		fmt.Printf("[acp] 完成事件序列化失败: %v\n", err)
		return false
	}
	client := &http.Client{Timeout: reportTimeout, Transport: &http.Transport{}}
	for attempt := 1; attempt <= reportAttempts; attempt++ {
		resp, err := client.Post(url, "application/json", bytes.NewReader(data))
		if err == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if resp.StatusCode < 400 {
				fmt.Printf("[acp] 完成事件已回报 (第 %d 次尝试) run_id=%d\n", attempt, orZero(body))
				return true
			}
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		fmt.Printf("[acp] 完成事件回调失败（%d/%d）: %v\n", attempt, reportAttempts, err)
		if attempt < reportAttempts {
			time.Sleep(reportInterval)
		}
	}
	return false
}

func logTail(path string, limit int) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(b))
	r := []rune(s)
	if len(r) > limit {
		s = string(r[len(r)-limit:])
	}
	return s
}

func mustCwd() string {
	if wd, err := os.Getwd(); err == nil {
		return wd
	}
	return ""
}

// resolveHubPath 把派发注入的相对路径（data/task_runs/<run>.agent-result.json，
// 相对小满仓库根）解析成绝对路径：ACP 进程 cwd 是任务工作目录，直接写必 ENOENT。
// 解析顺序：cwd 及其祖先链里第一个「父目录已存在」的根 → 部署根兜底 → 原样返回。
func resolveHubPath(raw string) string {
	if raw == "" || filepath.IsAbs(raw) {
		return raw
	}
	dir, err := os.Getwd()
	if err != nil {
		dir = "."
	}
	var candidates []string
	for {
		candidates = append(candidates, filepath.Join(dir, raw))
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		candidates = append(candidates, filepath.Join(home, "AI-WORK-SPACE", "agent-hub", raw))
	}
	for _, cand := range candidates {
		if st, err := os.Stat(filepath.Dir(cand)); err == nil && st.IsDir() {
			return cand
		}
	}
	return raw
}

func writeJSONFile(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orZero(body map[string]any) int64 {
	if payload, ok := body["payload"].(map[string]any); ok {
		if v, ok := payload["run_id"].(int64); ok {
			return v
		}
	}
	return 0
}
