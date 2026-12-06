// Package cliagent CLI agent 执行器（对应 app/cli_agents.py）：
// 把任务派发给本机 codex / claude / codebuddy / opcnode / omp / pi / antigravity。
//
// 派发解耦（hook 驱动回报，无监督进程）：
//   - 每个 run 以独立会话（setsid）拉起 `xiaoman hook-runner <meta.json>`，
//     脱离调度员进程生命周期——调度员重启不会带走正在执行的 agent；
//     stdout/stderr 重定向到 data/task_runs/<run_id>.log，退出码由 hook 执行器
//     写入 <run_id>.exit.json。
//   - 完成回报走 hook：hook-runner 在 CLI 结束后向调度员本地事件入口
//     （POST /api/events，event_name=agent_completed）推"状态 + 退出码 + 输出
//     文件路径 + 摘要"，有限次重试跨过调度员重启窗口。
//   - 进程内不等待/不监视 agent 结果：提交后立即返回；兜底对账只依据
//     文件信号（.heartbeat / .hook.json / .exit.json），绝不轮询/探活子进程；
//     进程级操作（killpg）仅发生在用户主动点停（stop_run）的链路上。
package cliagent

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/cliproc"
	"xiaoman/internal/codexapp"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/events"
)

// QuotaCheckDispatch 额度预检钩子（quota_guard 接入点；默认放行）。
var QuotaCheckDispatch = func(agent string) (bool, string) { return true, "" }

// QuotaRecordUsageLimitFailure 额度兜底记录钩子（quota_guard 接入点）。
var QuotaRecordUsageLimitFailure = func(agent, output string) {}

// CwdWorkspaceRoots cwd 解析的工作根目录：只在这些白名单根下匹配项目，绝不落到 /tmp。
var CwdWorkspaceRoots = []string{"/home/volsifly/AI-WORK-SPACE"}

// 心跳失联阈值（> 3×心跳间隔，容忍调度延迟）与旧版遗留 run 的冗余时间。
const (
	HeartbeatStaleSeconds = 120.0
	OrphanExtraSeconds    = 600.0
)

// Engine CLI 派发引擎。
type Engine struct {
	cfg      *config.Config
	database *db.DB
	bus      *events.Bus
	selfExe  string

	lifecycleMu sync.Mutex // 串行执行停止、派发、认领和对账

	mu     sync.Mutex
	bgKeys map[string]struct{} // 尚未完成提交的后台派发

	mgrOnce  sync.Once
	codexMgr *codexapp.Manager
}

// CodexManager codex app-server 单例管理器（mode=appserver 时启用）。
func (e *Engine) CodexManager() *codexapp.Manager {
	if e.cfg.CodexMode != "appserver" {
		return nil
	}
	e.mgrOnce.Do(func() {
		e.codexMgr = codexapp.NewManager(e.cfg)
	})
	return e.codexMgr
}

// New 构造引擎。
func New(cfg *config.Config, database *db.DB, bus *events.Bus) *Engine {
	selfExe, err := os.Executable()
	if err != nil {
		selfExe = os.Args[0]
	}
	return &Engine{
		cfg:      cfg,
		database: database,
		bus:      bus,
		selfExe:  selfExe,
		bgKeys:   map[string]struct{}{},
	}
}

// lock 串行执行停止、派发、认领和对账（进程内互斥 + 跨进程文件锁），返回解锁函数。
func (e *Engine) lock() func() {
	e.lifecycleMu.Lock()
	_ = os.MkdirAll(e.cfg.TaskRunsDir, 0o755)
	unlock, err := cliproc.FileLock(filepath.Join(e.cfg.TaskRunsDir, ".lifecycle.lock"))
	if err != nil {
		return e.lifecycleMu.Unlock
	}
	return func() {
		unlock()
		e.lifecycleMu.Unlock()
	}
}

func logf(format string, args ...any) {
	log.Printf("[cli-agents] "+format, args...)
}

// metaPathOf run 行 → meta.json 路径（<run>.exit.json → <run>.meta.json）。
func (e *Engine) metaPathOf(row *db.Run) string {
	if row.ExitPath != nil && *row.ExitPath != "" {
		s := strings.TrimSuffix(*row.ExitPath, ".json")
		s = strings.TrimSuffix(s, ".exit")
		return s + ".meta.json"
	}
	return filepath.Join(e.cfg.TaskRunsDir, fmt.Sprintf("%d.meta.json", row.ID))
}

// RunTaskID meta.json 里记录的任务 id（对应 cli_agents.run_task_id）。
func (e *Engine) RunTaskID(row *db.Run) string {
	meta := cliproc.ReadJSON(e.metaPathOf(row))
	payload, _ := meta["payload"].(map[string]any)
	if payload == nil {
		return ""
	}
	s, _ := payload["task_id"].(string)
	return s
}

// stopRun 关闭启动闸门，确认 CLI 和 runner 退出后才持久化 terminated。
// 调用方必须已持有生命周期锁。
func (e *Engine) stopRun(row *db.Run, reason string) bool {
	current, err := e.database.GetRun(row.ID)
	if err != nil || current == nil ||
		(current.Status != "running" && current.Status != "queued" && current.Status != "stopping") {
		return false
	}
	metaPath := e.metaPathOf(current)
	stopPath := cliproc.Artifact(metaPath, "stop.json")
	unlock, err := cliproc.FileLock(cliproc.Artifact(metaPath, "launch.lock"))
	if err != nil {
		logf("run#%d 启动锁失败: %v", current.ID, err)
		return false
	}
	identities := e.runIdentities(current, metaPath)
	// 停止处理中即使迟到 hook 到达，也不得改写结果或拉起排队项。
	stopInfo := map[string]any{
		"reason": reason, "run_id": current.ID, "boot_id": cliproc.BootID,
		"identities": identities, // nil → JSON null，与 Python 版一致
	}
	_ = cliproc.WriteJSON(stopPath, stopInfo)
	_ = e.database.MarkRunStopping(current.ID, reason)
	unlock()

	// app-server 运行：无 CLI 进程组可终止，协作式中断 turn 后由本函数补 terminated 收尾
	if execMode, _ := cliproc.ReadJSON(metaPath)["exec_mode"].(string); execMode == "appserver" {
		if mgr := e.CodexManager(); mgr != nil {
			mgr.InterruptRun(current.ID)
		}
		exitPath := cliproc.Artifact(metaPath, "exit.json")
		if current.ExitPath != nil && *current.ExitPath != "" {
			exitPath = *current.ExitPath
		}
		if _, err := os.Stat(exitPath); err != nil {
			_ = cliproc.WriteJSON(exitPath, map[string]any{
				"run_id": current.ID, "status": "terminated", "exit_code": nil,
				"error": reason, "signal": "interrupt", "duration_ms": 0,
				"finished_at": float64(time.Now().UnixMilli()) / 1000,
			})
		}
		if current.ExitPath == nil || *current.ExitPath == "" {
			_ = e.database.SetRunPaths(current.ID, strOrEmpty(current.LogPath), exitPath)
		}
		logf("run#%d app-server turn 已中断并收尾（terminated）", current.ID)
		finish, _ := e.database.FinishRun(current.ID, "terminated", nil, &reason, 0, current.Output)
		return finish
	}

	if identities == nil {
		logf("run#%d 无法核验旧进程身份，等待人工确认", current.ID)
		return false
	}
	gracefulPid := 0
	if config.IsACPAgent(current.AgentName) && len(identities) > 1 {
		gracefulPid = identities[len(identities)-1].PID
	}
	dead := cliproc.TerminateGroups(
		func() []*cliproc.PInfo { return e.runMembers(identities) }, gracefulPid)
	if !dead {
		logf("run#%d 仍有活进程，保留 stopping", current.ID)
		return false
	}
	exitPath := cliproc.Artifact(metaPath, "exit.json")
	if current.ExitPath != nil && *current.ExitPath != "" {
		exitPath = *current.ExitPath
	}
	_ = cliproc.WriteJSON(exitPath, map[string]any{
		"run_id": current.ID, "status": "terminated", "exit_code": nil,
		"error": reason, "signal": "SIGTERM;SIGKILL", "duration_ms": 0,
		"finished_at": float64(time.Now().UnixMilli()) / 1000,
	})
	if current.ExitPath == nil || *current.ExitPath == "" {
		_ = e.database.SetRunPaths(current.ID, strOrEmpty(current.LogPath), exitPath)
	}
	logf("run#%d 已确认 runner/CLI 全部退出", current.ID)
	finish, _ := e.database.FinishRun(current.ID, "terminated", nil, &reason, 0, current.Output)
	return finish
}

// runIdentities 从已记录身份或仍在运行的旧 runner 恢复可验证的进程会话。
// nil = 无法安全定位（老 runner 已消失或 PID 已复用）。
func (e *Engine) runIdentities(row *db.Run, metaPath string) []*cliproc.PInfo {
	stopped := cliproc.ReadJSON(cliproc.Artifact(metaPath, "stop.json"))
	bootID, _ := stopped["boot_id"].(string)
	if bootID == cliproc.BootID && stopped["identities"] != nil {
		return identitiesFromJSON(stopped["identities"])
	}
	recorded := cliproc.ReadJSON(cliproc.Artifact(metaPath, "pids.json"))
	if len(recorded) > 0 {
		rb, _ := recorded["boot_id"].(string)
		if rb != cliproc.BootID {
			return []*cliproc.PInfo{}
		}
		var out []*cliproc.PInfo
		for _, key := range []string{"runner", "cli"} {
			if info := processFromJSON(recorded[key]); info != nil {
				out = append(out, info)
			}
		}
		return out
	}
	var rowPid int
	if row.Pid != nil {
		rowPid = int(*row.Pid)
	}
	runner := cliproc.Process(rowPid)
	meta := cliproc.ReadJSON(metaPath)
	if runner != nil && cliproc.MatchesRunner(runner.PID, metaPath, e.selfExe) {
		if managed, _ := meta["managed_processes"].(bool); managed {
			return []*cliproc.PInfo{runner}
		}
		var children []*cliproc.PInfo
		for _, p := range cliproc.Processes() {
			if p.PPid == runner.PID {
				children = append(children, p)
			}
		}
		allSetsid := len(children) > 0
		for _, c := range children {
			if c.SID != c.PID {
				allSetsid = false
				break
			}
		}
		if len(children) > 0 && allSetsid {
			return append([]*cliproc.PInfo{runner}, children...)
		}
		if row.ExitPath != nil && *row.ExitPath != "" {
			if _, err := os.Stat(*row.ExitPath); err == nil {
				return []*cliproc.PInfo{runner}
			}
		}
		return nil
	}
	if managed, _ := meta["managed_processes"].(bool); managed && !cliproc.Alive(runner) {
		return []*cliproc.PInfo{}
	}
	if row.Status == "queued" || (row.Pid == nil && len(meta) == 0) {
		return []*cliproc.PInfo{}
	}
	return nil // 老 runner 已消失或 PID 已复用，无法安全定位孤儿 CLI
}

func identitiesFromJSON(v any) []*cliproc.PInfo {
	list, ok := v.([]any)
	if !ok {
		return []*cliproc.PInfo{}
	}
	var out []*cliproc.PInfo
	for _, item := range list {
		if info := processFromJSON(item); info != nil {
			out = append(out, info)
		}
	}
	return out
}

func processFromJSON(v any) *cliproc.PInfo {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	pidF, _ := m["pid"].(float64)
	if pidF <= 0 {
		return nil
	}
	return cliproc.Process(int(pidF))
}

func (e *Engine) runMembers(identities []*cliproc.PInfo) []*cliproc.PInfo {
	seen := map[int]bool{}
	var out []*cliproc.PInfo
	for _, identity := range identities {
		for _, p := range cliproc.SessionMembers(identity) {
			if !seen[p.PID] {
				seen[p.PID] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// StopCLISession 停止某 CLI session 的在跑执行并拉起排队项（API 入口，持锁）。
func (e *Engine) StopCLISession(cliSessionID, reason string, promote bool) []int64 {
	unlock := e.lock()
	defer unlock()
	return e.stopQueue("cli:"+cliSessionID, reason, promote)
}

// stopQueue 停止某队列键下 running/stopping 的 run（调用方需已持锁）。
func (e *Engine) stopQueue(queueKey, reason string, promote bool) []int64 {
	rows, err := e.database.GetQueueRuns(queueKey, "running", "stopping")
	if err != nil {
		return nil
	}
	var stopped []int64
	for i := range rows {
		if e.stopRun(&rows[i], reason) {
			stopped = append(stopped, rows[i].ID)
		}
	}
	if promote && len(stopped) > 0 {
		remaining, _ := e.database.GetQueueRuns(queueKey, "running", "stopping")
		if len(remaining) == 0 {
			e.promoteNextQueued(queueKey)
		}
	}
	return stopped
}

// StopRun 停止单个 run（API/停止链路入口；持生命周期锁）。
func (e *Engine) StopRun(row *db.Run, reason string) bool {
	unlock := e.lock()
	defer unlock()
	return e.stopRun(row, reason)
}

// PromoteQueued 拉起指定队列键的排队项（对外入口；持生命周期锁）。
func (e *Engine) PromoteQueued(queueKey string) *int64 {
	unlock := e.lock()
	defer unlock()
	return e.promoteNextQueued(queueKey)
}

// ComposePrompt 把任务描述包装成发给 CLI 的最终 prompt。
// 刻意不把聊天记录原文带进来——派发方必须给出自包含的任务描述。
func ComposePrompt(task string) string {
	hint := ("补充说明：执行时如遇到缺少关键信息的情况，先尽力探索（读文件、查工具、" +
		"查资料）自行解决，或按任务中写明的假设继续；只有探索后仍无法继续时，" +
		"才在输出末尾以【需要用户澄清】列出具体问题。")
	return fmt.Sprintf("<task>\n%s\n\n%s\n</task>", task, hint)
}

// truncate 中段截断（与 Python _truncate 一致，head 60% + tail 40%）。
func truncate(text string, limit int) string {
	r := []rune(text)
	if len(r) <= limit {
		return text
	}
	head := int(float64(limit) * 0.6)
	tail := limit - head
	return string(r[:head]) + "\n\n...[输出过长，中间已截断]...\n\n" + string(r[len(r)-tail:])
}

// injectPermissionArgs 按 config.CLIPermissionArgs 注入权限放行参数（已存在则去重）。
// codex 的选项必须插在子命令 "exec" 之后；其余 agent 追加到尾部。
func injectPermissionArgs(cfg *config.Config, agentName string, argv []string) []string {
	var perm []string
	if p, ok := cfg.CLIPermissionArgs[agentName]; ok {
		perm = append(perm, p...)
	}
	if len(perm) == 0 {
		return argv
	}
	out := append([]string{}, argv...)
	pos := len(out)
	if len(out) > 0 && out[0] == "codex" {
		for i, a := range out {
			if a == "exec" {
				pos = i + 1
				break
			}
		}
	}
	for _, arg := range perm {
		found := false
		for _, a := range out {
			if a == arg {
				found = true
				break
			}
		}
		if !found {
			out = append(out[:pos], append([]string{arg}, out[pos:]...)...)
			pos++
		}
	}
	return out
}

// buildArgv 构造 CLI argv：复用时用 resume 模板；新建时若支持则用 --session-id 固定 id。
func buildArgv(spec *config.AgentSpec, workdir, cliSessionID string, reuse bool) []string {
	sub := func(tpl string) string {
		return strings.ReplaceAll(
			strings.ReplaceAll(tpl, "{workdir}", workdir),
			"{cli_session_id}", cliSessionID)
	}
	sess := spec.Session
	if reuse && cliSessionID != "" && sess != nil && len(sess.ResumeArgv) > 0 {
		out := make([]string, 0, len(sess.ResumeArgv))
		for _, a := range sess.ResumeArgv {
			out = append(out, sub(a))
		}
		return out
	}
	out := make([]string, 0, len(spec.Argv))
	for _, a := range spec.Argv {
		out = append(out, sub(a))
	}
	if sess != nil && len(sess.ForceIDArgv) > 0 && cliSessionID != "" {
		for _, a := range sess.ForceIDArgv {
			out = append(out, sub(a))
		}
	}
	return out
}

var pathInTaskRe = regexp.MustCompile(`/(?:home|root|data|mnt|srv)[^\s"'` + "`" + `,;)）】]*`)

func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func strPtr(s string) *string { return &s }

func strPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
