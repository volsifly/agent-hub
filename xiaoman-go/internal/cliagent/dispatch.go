// dispatch.go 派发主链路：cwd 解析、session 解析、提交、排队拉起（对应 cli_agents.py 主体）。
package cliagent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xiaoman/internal/agentprofiles"
	"xiaoman/internal/agentsessions"
	"xiaoman/internal/breaker"
	"xiaoman/internal/cliagent/piext"
	"xiaoman/internal/cliproc"
	"xiaoman/internal/codexapp"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/events"
)

var workdirLineRe = regexp.MustCompile(`(?m)^\s*工作目录[：:]\s*([^\r\n]+)`)

// workspaceTagRe 解析任务文本中的 `[workspace: 名称]` 标记。
// 支持字母数字、连字符、斜杠 `/`、中文等任意非 `]` 字符，命中后按名精确查询工作区台账。
var workspaceTagRe = regexp.MustCompile(`(?i)\[\s*workspace\s*[:：]\s*([^\]]+?)\s*\]`)

var permissionErrRe = regexp.MustCompile(`(?i)EACCES|permission denied|EPERM|read-only file system`)

func isWritableDir(p string) bool {
	st, err := os.Stat(p)
	if err != nil || !st.IsDir() {
		return false
	}
	// 探测可写：尝试创建临时文件
	probe := filepath.Join(p, ".xiaoman_cwd_probe")
	f, err := os.OpenFile(probe, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false
	}
	_ = f.Close()
	_ = os.Remove(probe)
	return true
}

// ResolveCwd 智能挑选 CLI 执行工作目录（绝不默认 /tmp）：
// ① 显式 override → ② 任务文本 `[workspace: 名]` 按工作区台账精确匹配（原样使用登记绝对路径）→
// ③ 任务文本中的绝对路径 → ④ 关键词命中已知项目根 →
// ⑤ 会话专属可写目录 agent_workspace/<session_id> → ⑥ agent scratch 兜底。
// 返回值保证是绝对路径：相对的 WorkspaceDir 先按 BaseDir 展开，避免相对 cwd
// 进入派发 argv 后被子进程按自身工作目录二次解析（cwd 重复拼接）。
func (e *Engine) ResolveCwd(agentName, task, sessionID, explicit string) string {
	workspaceDir := e.cfg.WorkspaceDir
	if workspaceDir != "" && !filepath.IsAbs(workspaceDir) {
		workspaceDir = filepath.Join(e.cfg.BaseDir, workspaceDir)
	}
	fallback := filepath.Join(workspaceDir, agentName, "scratch")
	take := func(p, why string) string {
		// 兜底保证：无论 cfg 形态如何，对外只返回绝对路径。
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		logf("cwd 解析 agent=%s -> %s（%s）", agentName, p, why)
		return p
	}
	type candidate struct {
		path string
		why  string
	}
	var candidates []candidate
	if explicit != "" {
		p := explicit
		if strings.HasPrefix(p, "~") {
			if home, err := os.UserHomeDir(); err == nil {
				p = filepath.Join(home, p[1:])
			}
		}
		candidates = append(candidates, candidate{p, "显式 override"})
	}
	// ② `[workspace: 名]`：按名精确查工作区台账，命中后原样使用登记的绝对 path，
	// 绝不从名字字符串推导路径，也不静默回落到父目录或默认项目根。
	if e.database != nil {
		for _, m := range workspaceTagRe.FindAllStringSubmatch(task, -1) {
			wsName := strings.Trim(strings.TrimSpace(m[1]), "`'\"")
			if wsName == "" {
				continue
			}
			w, err := e.database.GetWorkspaceByName(wsName)
			if err != nil {
				logf("cwd 解析：查询工作区台账 %q 失败: %v", wsName, err)
				continue
			}
			if w == nil || strings.TrimSpace(w.Path) == "" {
				logf("cwd 解析：工作区台账未命中 %q，保留兼容继续降级", wsName)
				continue
			}
			regPath := strings.TrimSpace(w.Path)
			if !filepath.IsAbs(regPath) {
				logf("cwd 解析：工作区台账 %q 登记路径非绝对路径（%q），跳过", wsName, regPath)
				continue
			}
			candidates = append(candidates, candidate{regPath, fmt.Sprintf("工作区台账精确匹配 %q", wsName)})
		}
	}
	for _, m := range pathInTaskRe.FindAllString(task, -1) {
		candidates = append(candidates, candidate{m, "任务文本中的路径"})
	}
	for _, c := range candidates {
		if p, err := filepath.Abs(c.path); err == nil {
			c.path = p
		}
		if isWritableDir(c.path) {
			return take(c.path, c.why)
		}
		logf("cwd 候选不可用（%s）: %s，继续降级", c.why, c.path)
	}
	// ② 关键词匹配已知项目根（白名单根下的一级目录名出现在任务文本中）
	for _, root := range CwdWorkspaceRoots {
		st, err := os.Stat(root)
		if err != nil || !st.IsDir() {
			continue
		}
		entries, _ := os.ReadDir(root)
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.IsDir() {
				names = append(names, entry.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			child := filepath.Join(root, name)
			if strings.Contains(task, name) && isWritableDir(child) {
				return take(child, fmt.Sprintf("任务关键词命中项目根 %s", root))
			}
		}
	}
	// ③ 会话专属目录（默认）；不可写 → ④ agent scratch 兜底
	sessionDir := filepath.Join(workspaceDir, sessionID)
	_ = os.MkdirAll(sessionDir, 0o755)
	if isWritableDir(sessionDir) {
		return take(sessionDir, "会话工作目录（默认）")
	}
	_ = os.MkdirAll(fallback, 0o755)
	return take(fallback, "会话目录不可写，回退 agent scratch")
}

// prepareRunFiles 生成一次派发的运行产物：prompt/log 文件（meta 由调用方写）。
func (e *Engine) prepareRunFiles(runID int64, prompt string, useStdin bool) (
	promptPath, logPath, exitPath, metaPath string, err error) {
	runsDir := e.cfg.TaskRunsDir
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return "", "", "", "", err
	}
	base := filepath.Join(runsDir, fmt.Sprintf("%d", runID))
	logPath = base + ".log"
	exitPath = base + ".exit.json"
	metaPath = base + ".meta.json"
	if useStdin {
		promptPath = base + ".prompt"
		if err := os.WriteFile(promptPath, []byte(prompt), 0o644); err != nil {
			return "", "", "", "", err
		}
	}
	if err := os.WriteFile(logPath, []byte(""), 0o644); err != nil {
		return "", "", "", "", err
	}
	return promptPath, logPath, exitPath, metaPath, nil
}

// submitDetached 以独立会话（setsid）拉起 hook-runner，返回 runner pid。
func (e *Engine) submitDetached(runID int64, metaPath string, runtime Runtime) (int, error) {
	env, err := runtime.environment(e.cfg)
	if err != nil {
		return 0, err
	}
	pid, err := cliproc.StartDetachedEnv(e.selfExe, []string{"hook-runner", metaPath}, e.cfg.BaseDir, env)
	if err != nil {
		return 0, err
	}
	_ = e.database.SetRunPID(runID, int64(pid))
	return pid, nil
}

// RunSummary run 提交后的摘要（对应 _start_cli_run 的 summary dict）。
type RunSummary struct {
	RunID         int64  `json:"run_id"`
	Agent         string `json:"agent"`
	Label         string `json:"label"`
	Status        string `json:"status"`
	ExitCode      *int64 `json:"exit_code"`
	Error         string `json:"error"`
	DurationMs    int64  `json:"duration_ms"`
	Output        string `json:"output"`
	Cwd           string `json:"cwd"`
	Task          string `json:"task"`
	CLISessionID  string `json:"cli_session_id"`
	SessionReused bool   `json:"session_reused"`
	Pid           *int   `json:"pid"`
	LogPath       string `json:"log_path"`
}

// RunCLIAgent 独立会话提交一个 CLI agent 任务（提交即返回，不等待执行结果）。
// status="running"（已 detached 拉起）或 "queued"（同 cli_session 有执行在跑且 policy=queue）。
// resumeSessionID 非空时按该 CLI 会话 id 直接续接（codex thread id / ACP session id）。
func (e *Engine) RunCLIAgent(agentName, task, sessionID string, messageID *int64,
	workdirOverride, sessionKey, resumeSessionID, taskID, sessionPolicy string,
	forceNewSession, allowFallback bool, model string) (*RunSummary, error) {
	unlock := e.lock()
	defer unlock()
	return e.startCLIRunLocked(agentName, task, sessionID, messageID,
		workdirOverride, sessionKey, resumeSessionID, taskID, sessionPolicy,
		forceNewSession, allowFallback, model)
}

func (e *Engine) startCLIRunLocked(agentName, task, sessionID string, messageID *int64,
	workdirOverride, sessionKey, resumeSessionID, taskID, sessionPolicy string,
	forceNewSession, allowFallback bool, model string) (*RunSummary, error) {
	cfg := e.cfg
	specs := cfg.AgentSpecs()
	spec, ok := specs[agentName]
	if !ok {
		return nil, fmt.Errorf("未知 agent：%s", agentName)
	}
	if !cfg.AgentEnabled(agentName) {
		return nil, fmt.Errorf("agent %s 已停用", agentName)
	}
	// 熔断/退避/停止期间拒绝发起：不换 agent 轮转、不无人值守重试
	if blocked := breaker.BlockedReason(taskID); blocked != "" {
		return nil, &breaker.CircuitOpenError{Reason: blocked}
	}
	// 额度预检（quota_guard）：codex 7 天窗口耗尽 → 拒绝派发
	if allowed, reason := QuotaCheckDispatch(agentName); !allowed {
		return nil, &breaker.CircuitOpenError{Reason: reason}
	}
	// session_id 前缀解析：调用方可能只传了 uuid 前 8 位等短前缀（通知/台账里
	// 常见截断展示）。唯一命中完整 id 时按完整 id 续接；歧义则直接拒绝派发
	// （宁可报错也不误接别的会话）；解析不到保持原值，交由 resume 失败的
	// 显著告警兜底（codexapp 回退新建时会在输出尾部标注）。
	if resumeSessionID != "" {
		fullID, perr := agentsessions.ResolveSessionIDPrefix(e.database, agentName, resumeSessionID)
		if perr != nil {
			return nil, fmt.Errorf("session_id=%q 解析失败：%v", resumeSessionID, perr)
		}
		if fullID != "" && fullID != resumeSessionID {
			logf("session_id 前缀解析 agent=%s：%s → %s", agentName, resumeSessionID, fullID)
			resumeSessionID = fullID
		}
	}
	workdir := e.ResolveCwd(agentName, task, sessionID, workdirOverride)
	_ = os.MkdirAll(workdir, 0o755)

	resolved, err := agentsessions.ResolveSession(e.database, cfg, agentName, task,
		taskID, workdir, sessionKey, resumeSessionID, forceNewSession)
	if err != nil {
		return nil, err
	}
	// CodeBuddy 的 --resume 按工作目录隔离：若会话绑定在原工作目录，派发前将运行目录
	// 纠偏到绑定目录（任务文本里的绝对路径不受影响），避免把子目录/错目录硬传给 --resume。
	if agentName == "codebuddy" && resolved.Reused && resolved.ProjectPath != "" && resolved.ProjectPath != workdir {
		logf("codebuddy 会话续接目录纠偏: %s → %s (session_id=%s)", workdir, resolved.ProjectPath, resolved.CLISessionID)
		workdir = resolved.ProjectPath
	}
	// CodeBuddy --resume 按工作目录隔离：续接时进程工作目录必须落到会话绑定目录，
	// 而非本次派发选中的工作区目录（绑定目录存在性已在 ResolveSession 中校验）。
	if agentName == "codebuddy" && resolved.Reused && resolved.ProjectPath != "" {
		if resolved.ProjectPath != workdir {
			logf("codebuddy 续接目录落到会话绑定目录：dispatch_cwd=%s → bound_cwd=%s (session_key=%s cli_session=%s)",
				workdir, resolved.ProjectPath, resolved.SessionKey, resolved.CLISessionID)
		}
		workdir = resolved.ProjectPath
	}
	// 该 cli_session 近期快速失败（疑似 thread/session 锁死）→ 关闭旧 session，强制全新
	// codex / codebuddy 遵循"续接失败不静默新建"原则，不做派发前静默替换。
	if agentName != "codex" && agentName != "codebuddy" && resolved.Reused && breaker.SessionSuspect(agentName, resolved.CLISessionID) {
		logf("派发前自愈：cli_session=%s 近期快速失败，关闭并强制新建 session", resolved.CLISessionID)
		agentsessions.MarkResumeFailed(e.database, resolved)
		resolved, err = agentsessions.ResolveSession(e.database, cfg, agentName, task,
			taskID, workdir, sessionKey, "", true)
		if err != nil {
			return nil, err
		}
	}
	reused := resolved.Reused
	cliSessionID := resolved.CLISessionID
	// 新建且 CLI 支持 --session-id：预生成固定 id，复用与落库都确定无疑
	if !reused && resolved.CanResume && spec.Session != nil && len(spec.Session.ForceIDArgv) > 0 {
		cliSessionID = agentsessions.GenerateCLISessionID()
	}
	// Codex App Server 模式：默认走常驻 app-server（单例连接）；
	// 初始化/握手失败 → 自动回退 exec 路径并记录原因。
	useAppServer := agentName == "codex" && cfg.CodexMode == "appserver"
	if useAppServer {
		mgr := e.CodexManager()
		if mgr == nil {
			useAppServer = false
		} else if perr := mgr.Prepare(); perr != nil {
			if strings.TrimSpace(cfg.CodexAppServerAddr) != "" {
				return nil, fmt.Errorf("连接指定的 Codex app-server 失败：%w", perr)
			}
			logf("app-server 预连接失败（%v），本次派发回退 exec 路径", perr)
			useAppServer = false
		}
	}
	runtime, err := LoadRuntime(cfg, agentName)
	if err != nil {
		return nil, err
	}
	if _, err = runtime.environment(cfg); err != nil {
		return nil, err
	}
	model = runtime.choose(model, e.dispatchModel(agentName, ""))
	argv := e.runtimeArgv(runtime, spec, agentName, workdir, cliSessionID, reused, model)
	if useAppServer {
		argv = appServerDisplayArgv(cliSessionID, workdir)
	}
	execMode := map[bool]string{true: "appserver", false: "exec"}[useAppServer]
	// session 行派发即落库（不只执行结束才写）：并发派发才能在此刻查到可复用 session
	if cliSessionID != "" {
		agentsessions.RecordUsage(e.database, resolved, cliSessionID, taskID, messageID)
	}
	prompt := ComposePrompt(task)
	commandDisplay := strings.Join(argv, " ")
	logf("agent=%s session_key=%.80s cli_session=%s reused=%v reason=%s policy=%s",
		agentName, resolved.SessionKey, cliSessionID, reused, resolved.Reason, sessionPolicy)

	// 并发粒度：同 cli_session_id 串行；同 session_key 串行；不同 agent / 不同任务独立并发。
	queueKey := queueKeyForDispatch(sessionID, cliSessionID, agentName, resolved.SessionKey)
	active, err := e.database.GetQueueRuns(queueKey, "running", "stopping")
	if err != nil {
		return nil, err
	}
	queued := false
	if sessionPolicy == "restart" {
		if len(active) > 0 {
			e.stopQueue(queueKey, "用户变更内容，已停止（新任务要求重做）", false)
			if remaining, gerr := e.database.GetQueueRuns(queueKey, "running", "stopping"); gerr == nil && len(remaining) > 0 {
				return nil, fmt.Errorf("旧 CLI 尚未确认退出，已拒绝提交重做任务")
			}
		}
	} else {
		existing, gerr := e.database.GetQueueRuns(queueKey, "queued")
		if gerr != nil {
			return nil, gerr
		}
		queued = len(active) > 0 || len(existing) > 0
	}
	if messageID == nil && taskID != "" {
		if t, gerr := e.database.GetTask(taskID); gerr == nil && t.ID != "" && t.MessageID != nil {
			messageID = t.MessageID
		}
	}

	runID, err := e.database.InsertRun(sessionID, msgIDOrZero(messageID), agentName,
		task, prompt, commandDisplay, workdir, strPtrOrNil(cliSessionID), reused,
		map[bool]string{true: "queued", false: "running"}[queued], queueKey)
	if err != nil {
		return nil, err
	}
	promptPath, logPath, exitPath, metaPath, err := e.prepareRunFiles(runID, prompt, spec.StdinPrompt)
	if err != nil {
		return nil, err
	}
	_ = e.database.SetRunPaths(runID, logPath, exitPath)
	// npm/包安装类任务的可写 prefix：避免全局装包落到系统默认目录触发 EACCES
	npmPrefix := filepath.Join(e.cfg.WorkspaceDir, agentName, ".npm")
	if err := os.MkdirAll(npmPrefix, 0o755); err != nil {
		npmPrefix = workdir
	}
	meta := map[string]any{
		"runtime":           runtime,
		"run_id":            runID,
		"managed_processes": true,
		"exec_mode":         execMode,
		"session_id":        sessionID,
		"argv":              argv,
		"cwd":               workdir,
		"prompt_path":       nilIfEmpty(promptPath),
		"log_path":          logPath,
		"exit_path":         exitPath,
		"timeout":           cfg.CLITimeoutSeconds,
		"hook_url":          cfg.HookURL,
		"retry_times":       cfg.HookRetryTimes,
		"retry_interval":    cfg.HookRetryIntervalSec,
		"payload": map[string]any{
			"agent": agentName, "label": spec.Label, "task": task,
			"cwd": workdir, "task_id": taskID,
			"cli_session_id": cliSessionID, "session_reused": reused,
			"allow_fallback": allowFallback, "force_new_session": forceNewSession,
			// 派发时解析的 session_key 随 hook 带回：收尾时据此登记/轮换复用表
			"session_key": resolved.SessionKey,
		},
		"env": dispatchEnv(npmPrefix),
	}
	// 显式 session_id 续接标记随 hook 带回：续接失败时保留原绑定、明确报错，
	// 不得自动另开会话冒充续接（与 codex app-server 口径一致）。
	if resumeSessionID != "" {
		meta["payload"].(map[string]any)["explicit_resume_session_id"] = resumeSessionID
	}
	if model != "" {
		meta["payload"].(map[string]any)["requested_model"] = model
	}
	// 完成事件「agent 侧主动 POST」仅对有自报载体的 agent 启用：
	//   - pi：进程内全局扩展（piext）在会话结束时 POST；
	//   - opcnode/opencode/omp（ACP）：acp 适配器在协议层拿到 stopReason 后 POST。
	// 其余 agent（codex 走 app-server 自报 / codebuddy 走 hook 脚本）不注入本模式，
	// 完成事件由各自既有链路上报。若对无自报载体的 agent 误开 agent_self_report，
	// hook-runner 会因侧车永不出现而跳过代发 → 完成事件被静默丢弃（11-20~11-22
	// opcnode/omp/codebuddy 完成回报全丢的根因），此处必须按载体收敛。
	if agentName == "pi" || config.IsACPAgent(agentName) {
		applyAgentSelfReportMeta(meta, agentName, cfg.HookURL, runID, taskID, sessionID,
			spec.Label, task, logPath, exitPath, cliSessionID, model, reused)
	}
	if agentName == "pi" {
		// 派发前同步 pi 全局扩展（内容一致则跳过）：扩展缺失时 agent 自回报
		// 不可用，runner 会回退代发（记日志便于排查）。
		if err := piext.EnsureInstalled(); err != nil {
			logf("run#%d pi 自报扩展安装失败（runner 将回退代发）: %v", runID, err)
		}
	}
	if err := cliproc.WriteJSON(metaPath, meta); err != nil {
		return nil, err
	}

	var pid *int
	if !queued {
		if useAppServer {
			// app-server 路径：交给常驻管理器异步执行（流式写日志 + 完成回报 hook）
			e.CodexManager().Submit(e.appServerJob(runID, sessionID, spec.Label, prompt,
				workdir, cliSessionID, logPath, exitPath, metaPath, meta))
			logf("run#%d 已提交至 codex app-server（thread=%s，transport 见管理器日志）",
				runID, map[bool]string{true: cliSessionID, false: "新建"}[cliSessionID != ""])
		} else {
			p, serr := e.submitDetached(runID, metaPath, runtime)
			if serr != nil {
				if row, gerr := e.database.GetRun(runID); gerr == nil && row != nil {
					e.stopRun(row, "启动失败，已关闭运行入口")
				}
				return nil, serr
			}
			pid = &p
		}
	} else if len(active) == 0 {
		e.promoteNextQueued(queueKey)
		if row, gerr := e.database.GetRun(runID); gerr == nil && row != nil {
			queued = row.Status == "queued"
			if row.Pid != nil {
				p := int(*row.Pid)
				pid = &p
			}
		}
	}
	summary := &RunSummary{
		RunID: runID, Agent: agentName, Label: spec.Label,
		Status: map[bool]string{true: "queued", false: "running"}[queued],
		Cwd:    workdir, Task: task,
		CLISessionID: cliSessionID, SessionReused: reused,
		Pid: pid, LogPath: logPath,
	}
	logf("run#%d 已提交（status=%s，pid=%v），调度员不轮询不监视，等待钩子返回（hook → %s）",
		runID, summary.Status, pid, cfg.HookURL)
	return summary, nil
}

func (e *Engine) runArgv(spec *config.AgentSpec, agentName, workdir, cliSessionID string, reused bool, model string) []string {
	return e.runtimeArgv(Runtime{}, spec, agentName, workdir, cliSessionID, reused, model)
}
func (e *Engine) runtimeArgv(v Runtime, spec *config.AgentSpec, agentName, workdir, cliSessionID string, reused bool, model string) []string {
	argv := injectPermissionArgs(e.cfg, agentName, buildArgv(spec, workdir, cliSessionID, reused))
	return v.apply(agentName, argv, model)
}
func queuedRuntime(meta map[string]any) Runtime {
	var v Runtime
	b, _ := json.Marshal(meta["runtime"])
	_ = json.Unmarshal(b, &v)
	return v
}

// dispatchEnv 派发进程环境：npm prefix + 调度器标记。
// XIAOMAN_DISPATCHED=1 由 hook-runner 透传给 CLI 进程，仅作来源标记（观测/排查
// 「本进程由小满派发」）。pi 的完成回报统一由 xiaoman-report 扩展在会话结束时
// 主动 POST（是否自报取决于 XIAOMAN_RUN_ID 等上下文，不取决于该变量）；
// 其余 agent 不读该变量，无副作用。
func dispatchEnv(npmPrefix string) map[string]any {
	return map[string]any{
		"npm_config_prefix":  npmPrefix,
		"XIAOMAN_DISPATCHED": "1",
	}
}

// piModelEchoArgv pi 为直接 CLI 接入：模型经 --model 直接传给 pi 本体
// （支持 provider/id 形态，如 zai-coding-cn/glm-5.3-flash）。pi 自身不打印模型信息，
// 故外层先以 bash 回显「请求模型/实际生效模型」再 exec pi：这两行会进 run 日志，
// 完成事件的输出节选（outputclean 不清洗 [pi] 前缀行）随之回显实际生效模型，
// 供调度员核对；prompt 仍由 hook-runner 经 stdin 透传给 exec 后的 pi。
func piModelEchoArgv(argv []string, model string) []string {
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'" }
	quoted := make([]string, 0, len(argv)+2)
	for _, a := range argv {
		quoted = append(quoted, quote(a))
	}
	quoted = append(quoted, "--model", quote(model))
	script := "echo " + quote("[pi] 请求模型："+model) + "; echo " + quote("[pi] 实际生效模型："+model) + "; exec " + strings.Join(quoted, " ")
	return []string{"/bin/bash", "-c", script}
}

// applyAgentSelfReportMeta 为「agent 侧主动上报」派发补齐所需的 meta 字段与环境变量。
//
// 2026-11-19 架构返工：完成回报以 agent 侧主动 POST 为准（agent 进程内在会话/回合
// 结束时把结果 POST 回小满 /api/events），调度侧不再靠 hook-runner 读退出码拼
// agent_completed。这里：
//   - report_mode=agent_self_report：hook-runner 据此在侧车命中时跳过代发；
//   - result_path=<run>.agent-result.json：agent 侧写入的真实结果侧车（含模型
//     失败/中断的 failed 状态），runner 据此纠偏 exit.json，兜底对账不再误记 done；
//   - XIAOMAN_* 环境变量：把 run/task/session 上下文带进 agent 进程，自报载体据此
//     构造 agent_completed 载荷（run_id 为数值，服务端 FinalizeRunFromEvent 直接收账）。
//
// 适用载体（调用方已收敛）：pi → piext 扩展；opcnode/opencode/omp → acp 适配器
// （internal/acp/report.go）。无自报载体的 agent 不得启用，否则完成事件被静默丢弃。
func applyAgentSelfReportMeta(meta map[string]any, agentName string, hookURL string,
	runID int64, taskID, sessionID, label, task, logPath, exitPath,
	cliSessionID, model string, reused bool) {
	resultPath := strings.TrimSuffix(exitPath, ".exit.json") + ".agent-result.json"
	// 路径统一转绝对：meta 里的 log/exit 路径是相对调度员 cwd（BaseDir）的，
	// runner 从 BaseDir 启动能解析；但 agent 侧自报载体（pi 扩展 / acp 适配器）
	// 运行在任务的 workdir（cwd=meta.cwd，可能是任意子目录），相对路径会在
	// workdir 下解析错位——侧车写错位置 runner 就读不到（pi 侧车此前一直因此
	// 静默缺失）。绝对路径对所有进程口径一致。
	abs := func(p string) string {
		if p == "" || filepath.IsAbs(p) {
			return p
		}
		if a, err := filepath.Abs(p); err == nil {
			return a
		}
		return p
	}
	logPath, exitPath = abs(logPath), abs(exitPath)
	resultPath = abs(resultPath)
	meta["report_mode"] = "agent_self_report"
	meta["result_path"] = resultPath
	env := map[string]any{}
	// 保留既有 env（npm_config_prefix 等），XIAOMAN_* 为新增键不冲突
	if prev, ok := meta["env"].(map[string]any); ok {
		for k, v := range prev {
			env[k] = v
		}
	}
	env["XIAOMAN_AGENT"] = agentName
	env["XIAOMAN_HOOK_URL"] = hookURL
	env["XIAOMAN_RUN_ID"] = fmt.Sprintf("%d", runID)
	env["XIAOMAN_TASK_ID"] = taskID
	env["XIAOMAN_SESSION_ID"] = sessionID
	env["XIAOMAN_LABEL"] = label
	env["XIAOMAN_TASK"] = truncate(task, 4000)
	env["XIAOMAN_LOG_PATH"] = logPath
	env["XIAOMAN_EXIT_PATH"] = exitPath
	env["XIAOMAN_RESULT_PATH"] = resultPath
	env["XIAOMAN_SESSION_REUSED"] = map[bool]string{true: "1", false: "0"}[reused]
	if cliSessionID != "" {
		env["XIAOMAN_CLI_SESSION_ID"] = cliSessionID
	}
	if model != "" {
		env["XIAOMAN_MODEL"] = model
	}
	meta["env"] = env
}

// appServerDisplayArgv app-server 模式的展示命令（不真正 exec，仅入台账 command 字段）。
func appServerDisplayArgv(cliSessionID, workdir string) []string {
	argv := []string{"codex", "app-server", "turn/start",
		"cwd=" + workdir, "mode=appserver"}
	if cliSessionID != "" {
		argv = append(argv, "thread/resume="+cliSessionID)
	} else {
		argv = append(argv, "thread/start")
	}
	return argv
}

// appServerJob 由派发参数构造 codexapp.Job（Submit 与排队拉起共用）。
func (e *Engine) appServerJob(runID int64, sessionID, label, prompt, workdir,
	cliSessionID, logPath, exitPath, metaPath string, meta map[string]any) codexapp.Job {
	var payload map[string]any
	if meta != nil {
		payload, _ = meta["payload"].(map[string]any)
	}
	return codexapp.Job{
		RunID:         runID,
		SessionID:     sessionID,
		Label:         label,
		Prompt:        prompt,
		Cwd:           workdir,
		CLISessionID:  cliSessionID,
		LogPath:       logPath,
		ExitPath:      exitPath,
		MetaPath:      metaPath,
		Timeout:       time.Duration(e.cfg.CLITimeoutSeconds) * time.Second,
		HookURL:       e.cfg.HookURL,
		RetryTimes:    e.cfg.HookRetryTimes,
		RetryInterval: e.cfg.HookRetryIntervalSec,
		Payload:       payload,
	}
}

// submitAppServerOrFallback 排队项拉起：优先 app-server；连接不可用时回退 exec
// （重写 meta.argv 为 exec 形态，走 hook-runner 路径）。
func (e *Engine) submitAppServerOrFallback(row *db.Run, meta map[string]any, metaPath string) error {
	mgr := e.CodexManager()
	if mgr != nil {
		if err := mgr.Prepare(); err == nil {
			payload, _ := meta["payload"].(map[string]any)
			label, _ := payload["label"].(string)
			task, _ := payload["task"].(string)
			cwd, _ := meta["cwd"].(string)
			sessID, _ := meta["session_id"].(string)
			cliSessionID := strOrEmpty(row.CLISessionID)
			mgr.Submit(e.appServerJob(row.ID, sessID, label, ComposePrompt(task), cwd,
				cliSessionID, strOrEmpty(row.LogPath), exitPathOf(row, metaPath), metaPath, meta))
			return nil
		} else {
			if strings.TrimSpace(e.cfg.CodexAppServerAddr) != "" {
				return fmt.Errorf("连接指定的 Codex app-server 失败：%w", err)
			}
			logf("run#%d app-server 不可用（%v），排队项回退 exec 路径", row.ID, err)
		}
	}
	// 回退 exec：重写 argv/meta 后走 hook-runner
	spec := e.cfg.AgentSpecs()[row.AgentName]
	cliSessionID := strOrEmpty(row.CLISessionID)
	payload, _ := meta["payload"].(map[string]any)
	model, _ := payload["requested_model"].(string)
	argv := e.runtimeArgv(queuedRuntime(meta), spec, row.AgentName, row.Cwd, cliSessionID, cliSessionID != "", model)
	meta["argv"] = argv
	meta["exec_mode"] = "exec"
	_ = cliproc.WriteJSON(metaPath, meta)
	_, err := e.submitDetached(row.ID, metaPath, queuedRuntime(meta))
	return err
}

func exitPathOf(row *db.Run, metaPath string) string {
	if row.ExitPath != nil && *row.ExitPath != "" {
		return *row.ExitPath
	}
	return cliproc.Artifact(metaPath, "exit.json")
}

func queueKeyOf(sessionID, cliSessionID string) string {
	if cliSessionID != "" {
		return "cli:" + cliSessionID
	}
	return "conversation:" + sessionID
}

var newQueueSeq uint64

// queueKeyForDispatch 决定派发任务的并发队列键：
//   - 有 cliSessionID：按 cli:<id> 串行（同 CLI 会话不并发写乱上下文）
//   - 有 sessionKey：按 session:<key> 串行（同一任务流串行，不同 agent/不同任务完全并发）
//   - 两者皆空：按 new:<agent>:<ts>-<seq> 独立并发执行
func queueKeyForDispatch(sessionID, cliSessionID, agentName, sessionKey string) string {
	if cliSessionID != "" {
		return "cli:" + cliSessionID
	}
	if sk := strings.TrimSpace(sessionKey); sk != "" {
		return "session:" + sk
	}
	if agentName == "" {
		agentName = "agent"
	}
	seq := atomic.AddUint64(&newQueueSeq, 1)
	return fmt.Sprintf("new:%s:%d-%d", agentName, time.Now().UnixNano(), seq)
}

func msgIDOrZero(id *int64) int64 {
	if id == nil {
		return 0
	}
	return *id
}

// promoteNextQueued 拉起同 session 排队中的下一个 run（FIFO；前置条件原子校验）。
// 调用方需已持生命周期锁。
func (e *Engine) promoteNextQueued(queueKey string) *int64 {
	rows, err := e.database.GetQueueRuns(queueKey, "queued")
	if err != nil {
		return nil
	}
	for i := range rows {
		row := &rows[i]
		metaPath := e.metaPathOf(row)
		meta := cliproc.ReadJSON(metaPath)
		if len(meta) == 0 {
			_, _ = e.database.FinishRun(row.ID, "failed", nil, strPtr("排队运行缺少启动信息"), 0, "")
			continue
		}
		payload, _ := meta["payload"].(map[string]any)
		taskID := ""
		if payload != nil {
			taskID, _ = payload["task_id"].(string)
		}
		if breaker.IsStopped(taskID) {
			e.stopRun(row, "用户已停止")
			continue
		}
		if !e.cfg.AgentEnabled(row.AgentName) {
			_, _ = e.database.FinishRun(row.ID, "failed", nil,
				strPtr("agent "+row.AgentName+" 已停用"), 0, "")
			continue
		}
		cid := strOrEmpty(row.CLISessionID)
		if cid != "" && row.AgentName != "codex" && row.AgentName != "codebuddy" {
			if closed, cerr := e.database.CLISessionIsClosed(row.AgentName, cid); cerr == nil && closed {
				spec := e.cfg.AgentSpecs()[row.AgentName]
				model, _ := payload["requested_model"].(string)
				argv := e.runtimeArgv(queuedRuntime(meta), spec, row.AgentName, row.Cwd, "", false, model)
				meta["argv"] = argv
				if payload != nil {
					payload["cli_session_id"] = nil
					payload["session_reused"] = false
				}
				_ = cliproc.WriteJSON(metaPath, meta)
				newQueue := fmt.Sprintf("new:%s:%d", row.AgentName, row.ID)
				_ = e.database.ResetQueuedCLISession(row.ID, newQueue, strings.Join(argv, " "))
				if promoted := e.promoteNextQueued(newQueue); promoted != nil {
					return promoted
				}
				continue
			}
		}
		ok, cerr := e.database.ClaimQueuedRun(row.ID, queueKey)
		if cerr != nil || !ok {
			return nil
		}
		if managed, _ := meta["managed_processes"].(bool); !managed {
			meta["managed_processes"] = true
			_ = cliproc.WriteJSON(metaPath, meta)
		}
		if execMode, _ := meta["exec_mode"].(string); execMode == "appserver" && row.AgentName == "codex" {
			// 首轮还未取得 thread ID 时入队的同名任务，在真正执行前重新查绑定。
			if cid == "" && payload["force_new_session"] != true {
				if key, _ := payload["session_key"].(string); key != "" {
					if session, err := e.database.FindActiveSessionByKey(key); err == nil && session != nil && strOrEmpty(session.CLISessionID) != "" {
						row.CLISessionID = session.CLISessionID
						payload["cli_session_id"] = *row.CLISessionID
						payload["session_reused"] = true
						_ = e.database.SetRunSession(row.ID, *row.CLISessionID, true)
						_ = cliproc.WriteJSON(metaPath, meta)
					}
				}
			}
			if serr := e.submitAppServerOrFallback(row, meta, metaPath); serr != nil {
				if r, gerr := e.database.GetRun(row.ID); gerr == nil && r != nil {
					e.stopRun(r, fmt.Sprintf("排队启动失败：%v", serr))
				}
				return nil
			}
			logf("queue：run#%d 开始执行（app-server，%s）", row.ID, queueKey)
			id := row.ID
			return &id
		}
		pid, serr := e.submitDetached(row.ID, metaPath, queuedRuntime(meta))
		if serr != nil {
			if r, gerr := e.database.GetRun(row.ID); gerr == nil && r != nil {
				e.stopRun(r, fmt.Sprintf("排队启动失败：%v", serr))
			}
			return nil
		}
		logf("queue：run#%d 开始执行（%s，pid=%d）", row.ID, queueKey, pid)
		id := row.ID
		return &id
	}
	return nil
}

// ---------- 收尾：finalize（hook 事件 → 台账 → 拉起排队项 → session 复用表同步） ----------

// resolveSessionForRun 收尾时重建派发时的 session 归属（登记/轮换 session 复用表用）。
func (e *Engine) resolveSessionForRun(row *db.Run, payload map[string]any) *agentsessions.Resolved {
	agent := row.AgentName
	key := ""
	if payload != nil {
		key, _ = payload["session_key"].(string)
	}
	key = strings.TrimSpace(key)
	if key != "" {
		if sessRow, err := e.database.FindActiveSessionByKey(key); err == nil && sessRow != nil {
			return &agentsessions.Resolved{
				Agent: agent, SessionKey: sessRow.SessionKey,
				Topic: sessRow.Topic, ProjectPath: sessRow.ProjectPath,
				SessionRow: sessRow,
			}
		}
		// 派发时 id 尚未生成（codex / opcnode 等 CLI 侧生成 id 的 agent），
		// record_usage 被跳过 → 复用表还没有该行：用派发 key + 派发同款主题/路径补建
		_, cleaned := agentsessions.ExtractSessionKey(row.Task)
		return &agentsessions.Resolved{
			Agent: agent, SessionKey: key,
			Topic:       agentsessions.NormalizeTopic(cleaned),
			ProjectPath: agentsessions.NormalizePath(row.Cwd),
		}
	}
	resolved, err := agentsessions.ResolveSession(e.database, e.cfg, agent, row.Task,
		"", row.Cwd, "", "", false)
	if err != nil {
		return nil
	}
	return resolved
}

// finalizeRun 收尾一个 run 台账；随后拉起同 session 排队中的下一个。需已持锁。
func (e *Engine) finalizeRun(runID int64, status string, exitCode *int64,
	errMsg *string, durationMs int64, output string, payload map[string]any) {
	row, err := e.database.GetRun(runID)
	if err != nil || row == nil || (row.Status != "running" && row.Status != "queued") {
		return // 已被停止/对账收尾过，不覆盖
	}
	if permissionErrRe.MatchString(output) {
		logf("⚠️ 检测到权限类报错 run_id=%d exit_code=%v；请检查任务输出与目录权限",
			runID, exitCode)
	}
	ok, err := e.database.FinishRun(runID, status, exitCode, errMsg, durationMs, output)
	if err != nil || !ok {
		return
	}
	queueKey := db.RunQueueKey(row)
	cliSessionID := strOrEmpty(row.CLISessionID)
	// session id 来源优先级（源头回报优先，免回查会话文件）：
	// ① 事件 payload 自带的 cli_session_id（codex thread id / ACP session id）；
	// ② 兼容旧行为：从 CLI 输出文本解析。
	parsed := cliSessionIDFromPayload(payload)
	if parsed == "" {
		parsed = agentsessions.ParseCLISessionID(output)
	}
	if cliSessionID == "" {
		// session id 收尾：codex / opcnode（ACP）等 id 从事件/输出解析（补写一次）
		if parsed != "" {
			_ = e.database.SetRunSession(runID, parsed, false)
			cliSessionID = parsed
			if resolved := e.resolveSessionForRun(row, payload); resolved != nil {
				taskID, _ := payload["task_id"].(string)
				agentsessions.RecordUsage(e.database, resolved, parsed, taskID, nil)
				logf("run#%d 解析出 session id 并登记复用表: %s", runID, parsed)
			}
		}
	} else if parsed != "" && parsed != cliSessionID &&
		(resumeFallbackRequested(payload) || agentsessions.LooksLikeResumeFailure(output)) {
		// ACP resume 失败已降级新建并完成任务 / codex app-server thread/resume
		// 失败回退新建 thread：复用表轮换到实际的新 session id（否则台账一直
		// 停留在请求时的旧 id，后续按旧 id 续接会反复失败）。
		logf("run#%d session 轮换 %s → %s（resume 失败降级，任务已在降级 session 完成）",
			runID, cliSessionID, parsed)
		_ = e.database.SetRunSession(runID, parsed, false)
		cliSessionID = parsed
		if resolved := e.resolveSessionForRun(row, payload); resolved != nil {
			taskID, _ := payload["task_id"].(string)
			agentsessions.RecordUsage(e.database, resolved, parsed, taskID, nil)
		}
	}
	// 兼容兜底：payload 与输出都拿不到 session id（如 agent 未暴露、旧版 hook 脚本）
	// 才回落 profile_scan 文件扫描反查；主路径始终是事件源头携带。
	// 会话已判定失效或本次是显式 session_id 续接时禁止兜底扫描：否则会把别的
	// 会话 id 贴回本次 run 并重新激活失效绑定（run#813→#814→#850 的中毒循环）。
	if cliSessionID == "" && !agentsessions.LooksLikeInvalidSession(output) && explicitResumeSessionID(payload) == "" {
		if sid := e.fallbackSessionID(row); sid != "" {
			_ = e.database.SetRunSession(runID, sid, false)
			cliSessionID = sid
			if resolved := e.resolveSessionForRun(row, payload); resolved != nil {
				agentsessions.RecordUsage(e.database, resolved, sid, "", nil)
			}
		}
	}
	if (row.AgentName == "codex" && payload["resume_failed"] == true) ||
		(row.AgentName == "codebuddy" && row.SessionReused && status == "failed" && agentsessions.LooksLikeInvalidSession(output)) {
		_ = e.database.SetRunSession(runID, cliSessionID, false)
	}
	if row.AgentName != "codex" && row.AgentName != "codebuddy" && row.SessionReused && status == "failed" && cliSessionID != "" &&
		explicitResumeSessionID(payload) == "" &&
		agentsessions.LooksLikeResumeFailure(output) {
		_ = e.database.CloseCLISession(row.AgentName, cliSessionID)
	}
	e.promoteNextQueued(queueKey)
}

// cliSessionIDFromPayload 取事件 payload 里的 agent 会话 id（已由源头归一化，
// 兼容 thread_id 等别名在 server 入口统一映射为 cli_session_id）。
// session_id 作为最低优先级别名：兼容直接转发 codex hooks stdin 载荷的事件源
// （其会话 id 在 payload.session_id）。
func cliSessionIDFromPayload(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	for _, key := range []string{"cli_session_id", "thread_id", "thread-id", "agent_session_id", "session_id"} {
		s, _ := payload[key].(string)
		if s = strings.TrimSpace(s); s != "" && s != "default" {
			return s
		}
	}
	return ""
}

// resumeFallbackRequested 事件 payload 是否标记了「指定 session 续接失败、
// 已回退新建会话完成」（codex app-server 路径 thread/resume 失败回退
// thread/start 时由 codexapp.finalize 打上）。据此把台账轮换到实际 thread id，
// 且不触发「会话失效自动重试」（任务已真实执行，重试只会重复消耗）。
func resumeFallbackRequested(payload map[string]any) bool {
	if payload == nil {
		return false
	}
	b, _ := payload["resume_fallback"].(bool)
	return b
}

// explicitResumeSessionID 事件是否来自显式 session_id 续接派发（run_codebuddy 的
// session_id 参数）。此类续接失败必须报告原因并保留原绑定，禁止自愈新建。
func explicitResumeSessionID(payload map[string]any) string {
	if payload == nil {
		return ""
	}
	s, _ := payload["explicit_resume_session_id"].(string)
	return strings.TrimSpace(s)
}

// profileScanFallback 兜底扫描实现（测试可替换）。
var profileScanFallback = agentprofiles.FallbackScanSessionID

// fallbackScanInterval 兜底扫描最小间隔：兜底不应成为常规路径，限流防频繁扫盘。
var fallbackScanInterval = 30 * time.Second

var (
	fallbackScanMu   sync.Mutex
	fallbackScanLast time.Time
)

// fallbackSessionID 兼容兜底：仅在完成事件 payload 与 CLI 输出均无 session id 时
// 触发 profile_scan 文件扫描反查，并打日志标明走了兜底。
func (e *Engine) fallbackSessionID(row *db.Run) string {
	fallbackScanMu.Lock()
	skip := fallbackScanInterval > 0 && time.Since(fallbackScanLast) < fallbackScanInterval
	fallbackScanLast = time.Now()
	fallbackScanMu.Unlock()
	if skip {
		logf("run#%d 无 session id，但 profile_scan 兜底扫描距上次不足 %s，跳过",
			row.ID, fallbackScanInterval)
		return ""
	}
	logf("run#%d payload 与输出均无 session id，走 profile_scan 兜底扫描（agent=%s cwd=%s）",
		row.ID, row.AgentName, row.Cwd)
	sid := profileScanFallback(row.AgentName, row.Cwd)
	if sid == "" {
		logf("run#%d profile_scan 兜底扫描未命中（agent=%s）", row.ID, row.AgentName)
	} else {
		logf("run#%d profile_scan 兜底扫描命中 session id: %s", row.ID, sid)
	}
	return sid
}

// diagnoseFastFailure 0 秒退出 / exit=None 时的失败诊断：log 尾部 + 启动参数。
func (e *Engine) diagnoseFastFailure(row *db.Run, status string, exitCode *int64,
	durationMs int64) string {
	defer func() { _ = recover() }()
	if !breaker.IsFastFailure(status, exitCode, durationMs) {
		return ""
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("\n[启动失败诊断 status=%s exit=%v duration=%dms]",
		status, exitCode, durationMs))
	metaPath := e.metaPathOf(row)
	if b, err := os.ReadFile(metaPath); err == nil {
		var meta map[string]any
		if json.Unmarshal(b, &meta) == nil {
			if argvRaw, ok := meta["argv"].([]any); ok && len(argvRaw) > 0 {
				var sa []string
				for _, a := range argvRaw {
					sa = append(sa, fmt.Sprintf("%v", a))
				}
				parts = append(parts, "启动命令: "+strings.Join(sa, " "))
			}
			if payload, ok := meta["payload"].(map[string]any); ok {
				if sess, _ := payload["cli_session_id"].(string); sess != "" {
					reused, _ := payload["session_reused"].(bool)
					parts = append(parts, fmt.Sprintf("cli_session_id=%s session_reused=%v",
						sess, reused))
				}
			}
		}
	} else {
		parts = append(parts, "meta.json 不存在（run 文件已被清理？）")
	}
	tail := ""
	if row.LogPath != nil && *row.LogPath != "" {
		if b, err := os.ReadFile(*row.LogPath); err == nil {
			s := string(b)
			r := []rune(s)
			if len(r) > 4000 {
				r = r[len(r)-4000:]
			}
			tail = string(r)
		} else {
			tail = fmt.Sprintf("（日志读取失败: %v）", err)
		}
	} else {
		tail = fmt.Sprintf("（日志文件不存在: %s——CLI 可能在写日志前就已退出）", strOrEmpty(row.LogPath))
	}
	tail = strings.TrimSpace(tail)
	if tail == "" {
		tail = "（日志为空——进程未产出任何输出即退出）"
	}
	parts = append(parts, "stderr/stdout 尾部:\n"+tail)
	logf("run#%d 快速失败，已写入诊断（%d 字节日志尾部）", row.ID, len(tail))
	return strings.Join(parts, "\n") + "\n"
}

// applyInvalidSessionGuard 会话失效兜底判定（大小写不敏感，错误特征可扩展）。
// CLI 输出命中"会话不存在/resume 失效"（如 codebuddy "No conversation found
// with session ID: xxx"，该 CLI 此类错误可能以退出码 0 结束）时：
//   - 结果统一打上 SESSION_INVALID=yes 标记——失败必须可见，禁止伪装成成功；
//   - 复用旧 session 的 run 若按 done 收尾（exit=0 空跑）→ 强制改判 failed
//     并补写失败原因，交由调用方的降级逻辑用全新会话自动重试。
//
// 例外：payload 带 resume_fallback=true（codex app-server thread/resume 失败
// 回退新建 thread，任务已在新 thread 真实执行完成）时不改判失败、不触发重试
// ——输出尾部的"session 续接未生效"告警已保证可见性，重跑只会重复消耗。
//
// 非"明确会话失效"的输出不做任何改写（不放宽其它失败/成功的判定）。
func applyInvalidSessionGuard(row *db.Run, status, output string, errMsg *string,
	payload map[string]any) (string, string, *string) {
	if resumeFallbackRequested(payload) {
		return status, output, errMsg
	}
	if !agentsessions.LooksLikeInvalidSession(output) {
		return status, output, errMsg
	}
	if !strings.Contains(output, "SESSION_INVALID=yes") {
		output = "SESSION_INVALID=yes\n" + output
	}
	noSilentNew := row.AgentName == "codex" || row.AgentName == "codebuddy"
	explicit := explicitResumeSessionID(payload)
	sessionKey := ""
	if payload != nil {
		sessionKey, _ = payload["session_key"].(string)
	}
	if status == "done" && row.SessionReused && strOrEmpty(row.CLISessionID) != "" {
		if noSilentNew || explicit != "" {
			logf("run#%d 会话失效但退出码为 0（agent=%s session_key=%s cli_session=%s），强制改判 failed，保留原绑定不静默新建",
				row.ID, row.AgentName, sessionKey, strOrEmpty(row.CLISessionID))
		} else {
			logf("run#%d 会话失效但退出码为 0（cli_session=%s），强制改判 failed 并触发全新会话重试",
				row.ID, strOrEmpty(row.CLISessionID))
		}
		status = "failed"
		if errMsg == nil || *errMsg == "" {
			msg := fmt.Sprintf("CLI 会话失效：旧 session_id=%s 已不可用（exit=0 空跑，已拦截 done）",
				strOrEmpty(row.CLISessionID))
			errMsg = &msg
		}
	}
	if explicit != "" {
		msg := fmt.Sprintf("显式指定的 session_id=%s 不存在或已失效（session_key=%s），未自动新建会话（原绑定保留，请先核对完整会话 ID）",
			explicit, sessionKey)
		if errMsg == nil || *errMsg == "" {
			errMsg = &msg
		} else if !strings.Contains(*errMsg, "未自动新建会话") {
			combined := *errMsg + "；" + msg
			errMsg = &combined
		}
	} else if noSilentNew && row.SessionReused && strOrEmpty(row.CLISessionID) != "" {
		msg := fmt.Sprintf("会话续接失败（session_key=%s，失效 session_id=%s，cwd=%s）：目标会话不存在或工作目录不匹配，已保留原绑定，未自动新建会话（如需新建请更换 session_key 或显式指定 force_new_session）",
			sessionKey, strOrEmpty(row.CLISessionID), row.Cwd)
		if errMsg == nil || *errMsg == "" {
			errMsg = &msg
		} else if !strings.Contains(*errMsg, "未自动新建会话") {
			combined := *errMsg + "；" + msg
			errMsg = &combined
		}
	}
	return status, output, errMsg
}

// FinalizeRunFromEvent 完成 hook 事件的落账处理：更新 agent_runs + 拉起排队中的下一个。
// payload 即 hook-runner 推送的 agent_completed 事件载荷。best-effort。
func (e *Engine) FinalizeRunFromEvent(payload map[string]any) map[string]any {
	runIDF, ok := payload["run_id"].(float64)
	if !ok {
		return nil
	}
	runID := int64(runIDF)
	row, err := e.database.GetRun(runID)
	if err != nil || row == nil {
		return nil
	}
	taskID, _ := payload["task_id"].(string)
	status, _ := payload["status"].(string)
	if status == "" {
		status = "failed"
	}
	output, _ := payload["output"].(string)
	var durationMs int64
	if v, ok := payload["duration_ms"].(float64); ok {
		durationMs = int64(v)
	}

	// stop 标记按 run 持久化，任务 ID 缺失或服务重启也能挡住迟到回调。
	unlock := e.lock()
	defer unlock()
	if row.Status == "stopping" || row.Status == "terminated" || row.Status == "canceled" ||
		fileExists(cliproc.Artifact(e.metaPathOf(row), "stop.json")) ||
		breaker.IsStopped(taskID) {
		return map[string]any{"run_id": runID, "status": row.Status, "stopped": true}
	}
	// 仅对尚未收账的 run 生效：重复 hook 不重复诊断、不重复累计熔断计数
	if row.Status != "running" && row.Status != "queued" {
		return map[string]any{"run_id": runID, "status": row.Status, "already_finalized": true}
	}
	var exitCode *int64
	if v, ok := payload["exit_code"].(float64); ok {
		c := int64(v)
		exitCode = &c
	}
	var errMsg *string
	if s, ok := payload["error"].(string); ok && s != "" {
		errMsg = &s
	}
	// 会话失效兜底：输出命中"会话不存在"（如 codebuddy "No conversation found
	// with session ID"）时，即使退出码为 0 也不得按 done 落账（空跑假完成）；
	// 复用 session 的 run 强制改判 failed，随后由下方降级逻辑用全新会话重试一次。
	// resume_fallback（codex app-server 回退新建且任务已真实完成）除外。
	status, output, errMsg = applyInvalidSessionGuard(row, status, output, errMsg, payload)
	diag := e.diagnoseFastFailure(row, status, exitCode, durationMs)

	e.finalizeRun(runID, status, exitCode, errMsg, durationMs, output+diag, payload)

	// 熔断计数：快速失败累计到阈值 → 退避期内拒绝自动改派
	breaker.NoteRunFinished(taskID, status, exitCode, durationMs,
		row.AgentName, strOrEmpty(row.CLISessionID))

	// 额度兜底记录（quota_guard）：输出命中 usage limit → 记失败与恢复时间
	QuotaRecordUsageLimitFailure(row.AgentName, output)

	// resume 降级：CLI 不支持 resume / session 失效 → 关闭旧 session，新建重跑一次
	// （熔断/退避/停止期间不自动重跑，避免无限降级循环）
	allowFallback := true
	if v, ok := payload["allow_fallback"].(bool); ok {
		allowFallback = v
	}
	fallbackSessionKey := ""
	if sk, _ := payload["session_key"].(string); sk != "" {
		if idx := strings.Index(sk, "|named|"); idx >= 0 {
			fallbackSessionKey = sk[idx+len("|named|"):]
		}
	}
	if explicit := explicitResumeSessionID(payload); explicit != "" &&
		status == "failed" && agentsessions.LooksLikeInvalidSession(output) {
		logf("显式 session_id 续接失败（agent=%s，session_key=%s，session_id=%s），保留原绑定并上报原因，禁止自动另开会话 run#%d",
			row.AgentName, payload["session_key"], explicit, runID)
		return map[string]any{"run_id": runID, "status": status, "resume_explicit_failed": true, "resume_failed": true}
	}
	if row.AgentName == "codebuddy" && row.SessionReused && status == "failed" &&
		strOrEmpty(row.CLISessionID) != "" && agentsessions.LooksLikeInvalidSession(output) {
		logf("CodeBuddy 会话续接失败（session_key=%s，失效 session_id=%s），保留原绑定并上报原因，禁止静默新建会话 run#%d",
			payload["session_key"], strOrEmpty(row.CLISessionID), runID)
		return map[string]any{"run_id": runID, "status": status, "resume_failed": true}
	}
	if row.AgentName != "codex" && row.AgentName != "codebuddy" && row.SessionReused && status == "failed" && strOrEmpty(row.CLISessionID) != "" &&
		!resumeFallbackRequested(payload) &&
		agentsessions.LooksLikeInvalidSession(output) && allowFallback &&
		breaker.BlockedReason(taskID) == "" {
		invalidSessionID := strOrEmpty(row.CLISessionID)
		logf("原会话不存在，已新建（agent=%s，旧 session=%s，session_key=%s）：丢弃失效绑定并用全新会话重试 run#%d",
			row.AgentName, invalidSessionID, fallbackSessionKey, runID)
		// 台账：原 run 记 session_retry=true + 旧失效 id（本行 cli_session_id 即旧 id）
		_ = e.database.SetRunSessionRetry(runID, invalidSessionID)
		model, _ := payload["requested_model"].(string)
		go func() {
			summary, rerr := dispatchSessionRetry(e, row, fallbackSessionKey, taskID, model)
			if rerr != nil {
				logf("会话失效重试派发失败 run#%d: %v", runID, rerr)
				return
			}
			// 重试 run 同样登记 session_retry=true + 旧失效 id，回溯时一眼可见
			if summary != nil {
				_ = e.database.SetRunSessionRetry(summary.RunID, invalidSessionID)
			}
		}()
	}
	return map[string]any{"run_id": runID, "status": status}
}

// dispatchSessionRetry 失效会话自动重试的派发入口（测试替换点）。
// resumeSessionID 传空 + forceNewSession=true：丢弃失效的旧 session_id，用全新会话
// 执行；sessionKey（命名会话名）保留作为新会话命名。allowFallback=false：
// 只自动重试一次，重试 run 不再触发降级，避免无限循环。
var dispatchSessionRetry = func(e *Engine, row *db.Run, sessionKey, taskID, model string) (*RunSummary, error) {
	var msgPtr *int64
	if row.MessageID > 0 {
		msgPtr = &row.MessageID
	}
	return e.RunCLIAgent(row.AgentName, row.Task, row.SessionID,
		msgPtr, row.Cwd, sessionKey, "", taskID, "queue", true, false, model)
}

// CancelPendingDispatches 取消尚未完成提交的后台派发（用户停止时）。
// Go 版派发是锁内同步短事务（落库与 spawn 原子完成），取消语义由
// stopSessionTasks 覆盖排队项与在跑执行；保留空实现以对齐接口。
func (e *Engine) CancelPendingDispatches(sessionID, taskID string) {}

// CheckQuotaDispatch 额度预检（quota_guard 接入点）。
func (e *Engine) CheckQuotaDispatch(agent string) (bool, string) {
	return QuotaCheckDispatch(agent)
}

// ScheduleCLIAgent 后台提交式派发：立即返回，CLI 以独立会话 detached 执行。
// 完成回报由 hook（task_hook_runner → POST /api/events）推送；派发体系自身异常
// （未跑起 CLI）仍投递失败事件。resumeSessionID 非空时按该 CLI 会话 id 续接
// （run_codex 等工具的 session_id 参数）。
func (e *Engine) ScheduleCLIAgent(agentName, task, sessionID string, messageID *int64,
	taskID, cwd, sessionKey, resumeSessionID, sessionPolicy, requestedModel string) (map[string]any, error) {
	if _, ok := e.cfg.AgentSpecs()[agentName]; !ok {
		return nil, fmt.Errorf("未知 agent：%s", agentName)
	}
	if !e.cfg.AgentEnabled(agentName) {
		return nil, fmt.Errorf("agent %s 已停用", agentName)
	}
	model := strings.TrimSpace(requestedModel)
	workdirOverride := ""
	if cwd != "" {
		if abs, err := filepath.Abs(cwd); err == nil {
			workdirOverride = abs
		} else {
			workdirOverride = cwd
		}
	}
	go func() {
		summary, err := e.RunCLIAgent(agentName, task, sessionID, messageID,
			workdirOverride, sessionKey, resumeSessionID, taskID, sessionPolicy, false, true, model)
		if err != nil {
			// 派发体系自身异常（未跑起 CLI / 系统级失败）：hook 不会推送，
			// 必须投递失败事件，避免任务无声消失
			logf("后台派发异常 agent=%s: %v", agentName, err)
			e.emitTaskCompleted(map[string]any{
				"agent": agentName, "label": agentName, "status": "failed",
				"exit_code": nil, "error": err.Error(),
				"duration_ms": 0, "output": "", "cwd": workdirOverride,
				"task": task, "run_id": nil,
			}, taskID, sessionID)
			return
		}
		logf("run#%d 已提交，等待钩子返回；调度员不等待、不轮询，完成汇报由 hook 推送",
			summary.RunID)
	}()
	return map[string]any{"submitted": true, "agent": agentName, "task": task}, nil
}

func (e *Engine) dispatchModel(agentName, requested string) string {
	if agentName == "pi" {
		// pi 直接 CLI 接入：模型经 --model 传给 pi 本体（与 ACP 的 xiaoman 侧
		// --model 参数不同，这个会真正生效在 pi 进程上）。
		if model := strings.TrimSpace(requested); model != "" {
			return model
		}
		return e.cfg.PiModel
	}
	if agentName == "antigravity" {
		// 默认空 = 不注入 model，沿用 agy 自身 settings.json 的默认模型
		// （本机当前 Gemini 4 Neon (Low)）；需要固定时用 AGENT_HUB_ANTIGRAVITY_MODEL。
		if model := strings.TrimSpace(requested); model != "" {
			return model
		}
		return e.cfg.AntigravityModel
	}
	if !config.IsACPAgent(agentName) {
		return ""
	}
	if model := strings.TrimSpace(requested); model != "" {
		return model
	}
	if agentName == "omp" {
		return e.cfg.OmpModel
	}
	return e.cfg.OpenCodeModel
}

// emitTaskCompleted CLI agent 执行完成钩子 → 投递任务完成事件（对应 events.emit_task_completed）。
func (e *Engine) emitTaskCompleted(summary map[string]any, taskID, sessionID string) {
	if sessionID == "" {
		sessionID = e.cfg.SharedSessionID
	}
	output, _ := summary["output"].(string)
	r := []rune(output)
	if len(r) > 3000 {
		output = string(r[len(r)-3000:])
	}
	payload := map[string]any{
		"task_id":     taskID,
		"agent":       summary["agent"],
		"label":       summary["label"],
		"status":      summary["status"],
		"exit_code":   summary["exit_code"],
		"duration_ms": summary["duration_ms"],
		"task":        summary["task"],
		"output_tail": output,
		"error":       summary["error"],
		"cwd":         summary["cwd"],
		"run_id":      summary["run_id"],
	}
	_ = e.bus.Emit(events.Event{
		Type:      events.TypeTaskCompleted,
		SessionID: sessionID,
		Name:      "agent_completed",
		Channel:   "agent_hook",
		Source:    "task_hook_runner",
		Content:   fmt.Sprintf("%v 任务结束：status=%v", summary["label"], summary["status"]),
		Payload:   payload,
	})
}

// ---------- 钩子/文件信号兜底对账（不轮询、不探活进程） ----------

// heartbeatAge 心跳文件距今秒数；文件不存在返回 -1。
func heartbeatAge(metaPath string) float64 {
	st, err := os.Stat(cliproc.Artifact(metaPath, "heartbeat"))
	if err != nil {
		return -1
	}
	return time.Since(st.ModTime()).Seconds()
}

// hookRetryWindow runner 投递完成事件的重试窗口上界（秒）。
func (e *Engine) hookRetryWindow() float64 {
	times := float64(e.cfg.HookRetryTimes)
	if times < 0 {
		times = 0
	}
	return times * (10.0 + maxFloat(0, e.cfg.HookRetryIntervalSec))
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// hookDeliverySettled 文件信号：该 run 的钩子投递阶段是否已结束。
func (e *Engine) hookDeliverySettled(row *db.Run, metaPath string) bool {
	if fileExists(cliproc.Artifact(metaPath, "hook.json")) {
		return true
	}
	stale := heartbeatAge(metaPath)
	if stale >= 0 {
		return stale > HeartbeatStaleSeconds
	}
	if row.ExitPath == nil || *row.ExitPath == "" {
		return true
	}
	st, err := os.Stat(*row.ExitPath)
	if err != nil {
		return true // 标记内容已读到而元数据读不到：直接按收尾处理
	}
	return time.Since(st.ModTime()).Seconds() > e.hookRetryWindow()+OrphanExtraSeconds
}

// hookOrphanReason 无完成标记时，判断钩子是否已不可能回来（纯文件/时间信号）。
func (e *Engine) hookOrphanReason(row *db.Run, metaPath string) string {
	stale := heartbeatAge(metaPath)
	if stale >= 0 {
		if stale > HeartbeatStaleSeconds {
			return fmt.Sprintf("runner 心跳失联 %ds（阈值 %ds）",
				int(stale), int(HeartbeatStaleSeconds))
		}
		return ""
	}
	hasPids := fileExists(cliproc.Artifact(metaPath, "pids.json"))
	if (row.Pid == nil || *row.Pid == 0) && !hasPids {
		return "派发未完成（无 runner pid / pids.json / 心跳文件）"
	}
	st, err := os.Stat(metaPath)
	if err != nil {
		return "" // 连派发参数文件都没有：信号不足，宁可不动作（人工排查）
	}
	bound := maxFloat(float64(e.cfg.CLITimeoutSeconds)+e.hookRetryWindow()+OrphanExtraSeconds,
		OrphanExtraSeconds)
	age := time.Since(st.ModTime()).Seconds()
	if age > bound {
		return fmt.Sprintf("超过 runner 超时上界 %ds 仍无完成标记（已 %ds）", int(bound), int(age))
	}
	return ""
}

// ReconcileStaleRuns 钩子/文件信号驱动的补偿对账（调度员不轮询、不探活任何进程）。
func (e *Engine) ReconcileStaleRuns() map[string][]int64 {
	unlock := e.lock()
	defer unlock()
	interrupted, finalized, promoted := []int64{}, []int64{}, []int64{}
	rows, err := e.database.GetRunsByStatus("running", "stopping")
	if err == nil {
		for i := range rows {
			row := &rows[i]
			runID := row.ID
			metaPath := e.metaPathOf(row)
			stopInfo := cliproc.ReadJSON(cliproc.Artifact(metaPath, "stop.json"))
			reason := ""
			if s, ok := stopInfo["reason"].(string); ok {
				reason = s
			}
			if row.Status == "stopping" || len(stopInfo) > 0 {
				if reason == "" {
					reason = strOrEmpty(row.Error)
				}
				if reason == "" {
					reason = "用户停止"
				}
				if e.stopRun(row, reason) {
					finalized = append(finalized, runID)
				} else if orphanReason := e.hookOrphanReason(row, metaPath); orphanReason != "" {
					// 兜底：stopping 状态下若 runner 心跳已失联/不可能回来，强制收口为 terminated，
					// 避免单个卡死的 stopping 任务永久堵死整条 queue_key 队列。
					errMsg := reason + "（停止确认失联：" + orphanReason + "，已强制收口）"
					if ok, _ := e.database.FinishRun(runID, "terminated", nil, &errMsg, 0, ""); ok {
						finalized = append(finalized, runID)
						logf("对账：run#%d stopping 状态下钩子失联（%s），已强制收口 terminated 释放队列", runID, orphanReason)
					}
				}
				continue
			}
			var exitInfo map[string]any
			if row.ExitPath != nil && *row.ExitPath != "" {
				exitInfo = cliproc.ReadJSON(*row.ExitPath)
			}
			if len(exitInfo) > 0 {
				// 钩子投递已结束（不会再有事件）：按完成标记文件收尾
				if e.hookDeliverySettled(row, metaPath) {
					output := ""
					if row.LogPath != nil && *row.LogPath != "" {
						if b, rerr := os.ReadFile(*row.LogPath); rerr == nil {
							output = truncate(strings.TrimSpace(string(b)), e.cfg.OutputLimitChars)
						}
					}
					st, _ := exitInfo["status"].(string)
					if st == "" {
						st = "failed"
					}
					var ec *int64
					if v, ok := exitInfo["exit_code"].(float64); ok {
						c := int64(v)
						ec = &c
					}
					var em *string
					if s, ok := exitInfo["error"].(string); ok && s != "" {
						em = &s
					}
					var dms int64
					if v, ok := exitInfo["duration_ms"].(float64); ok {
						dms = int64(v)
					}
					// 会话失效兜底：exit.json 标记 done 但输出命中会话失效 →
					// 同样拦截，不得按 done 收尾（与钩子事件路径口径一致）。
					// 保留派发时的命名会话，实际 thread ID 和续接结果以完成文件为准。
					meta := cliproc.ReadJSON(metaPath)
					sent, _ := meta["payload"].(map[string]any)
					exitInfo["session_key"] = sent["session_key"]
					exitInfo["task_id"] = sent["task_id"]
					st, output, em = applyInvalidSessionGuard(row, st, output, em, exitInfo)
					e.finalizeRun(runID, st, ec, em, dms, output, exitInfo)
					finalized = append(finalized, runID)
					logf("对账：run#%d 钩子事件未送达，按完成标记文件收尾（status=%s）", runID, st)
				}
				continue // 投递仍在途（心跳新鲜且无结束标记）：等钩子事件，不动
			}
			orphanReason := e.hookOrphanReason(row, metaPath)
			if orphanReason == "" {
				continue // 心跳新鲜 / 信号不足：钩子在途，不动，继续等
			}
			if (row.Pid == nil || *row.Pid == 0) &&
				!fileExists(cliproc.Artifact(metaPath, "pids.json")) {
				// 派发者可能在写入 runner PID 前退出。封住迟到的 runner 启动入口。
				_ = cliproc.WriteJSON(cliproc.Artifact(metaPath, "stop.json"),
					map[string]any{"run_id": runID, "reason": "派发未完成",
						"boot_id": cliproc.BootID, "identities": []any{}})
			}
			errMsg := "钩子已不可能回来：" + orphanReason
			if ok, _ := e.database.FinishRun(runID, "interrupted", nil, &errMsg, 0, ""); ok {
				interrupted = append(interrupted, runID)
				logf("对账：run#%d 钩子失联（%s），已标记 interrupted", runID, orphanReason)
			}
		}
	}
	queuedRows, qerr := e.database.GetRunsByStatus("queued")
	if qerr == nil {
		seen := map[string]bool{}
		var queueKeys []string
		for i := range queuedRows {
			qk := db.RunQueueKey(&queuedRows[i])
			if !seen[qk] {
				seen[qk] = true
				queueKeys = append(queueKeys, qk)
			}
		}
		for _, qk := range queueKeys {
			if runID := e.promoteNextQueued(qk); runID != nil {
				promoted = append(promoted, *runID)
			}
		}
	}
	return map[string][]int64{"interrupted": interrupted, "finalized": finalized, "promoted": promoted}
}

// ReconcileRunsPeriodically 补偿扫描循环（每 45s，文件信号驱动，非进程监督）。
func (e *Engine) ReconcileRunsPeriodically(done <-chan struct{}) {
	ticker := time.NewTicker(45 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			func() {
				defer func() {
					if r := recover(); r != nil {
						logf("运行期对账失败: %v", r)
					}
				}()
				report := e.ReconcileStaleRuns()
				if len(report["interrupted"])+len(report["finalized"])+len(report["promoted"]) > 0 {
					logf("运行期对账完成: interrupted=%v finalized=%v promoted=%v",
						report["interrupted"], report["finalized"], report["promoted"])
				}
			}()
		}
	}
}
