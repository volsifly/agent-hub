// Package acp ACP 适配器（对应 app/acp_runner.py）：把 ACP agent
// （`opencode acp` / `omp acp`，由 LaunchConfig 选择）包装成小满派发基建要的
// 一次性 CLI 形态。
//
// 小满派发契约是"一条命令 + stdin 任务 + stdout 日志 + 退出码"；ACP
// （Agent Client Protocol）agent 则是常驻 stdio 的 JSON-RPC 服务（行分隔消息，
// 协议版本 1）。本适配器作为 ACP **client**，协议实现只有这一份，各 agent 的
// 差异全部收敛到 launch.go 的 LaunchConfig（command/args/env/默认模型）：
//
//	spawn `<LaunchConfig>`（如 `omp acp` 或 `opencode acp`）
//	  → initialize 握手
//	  → session/new（新任务）或 session/load（复用既有 session，必须同 cwd）
//	  → session/set_config_option（可选：按任务指定模型）
//	  → session/prompt 发送任务（stdin 读入），流式转发 session/update 到 stdout
//	  → 对 session/request_permission 自动选放行选项（无人值守，不卡审批）
//	  → prompt 结束后打印 session_id=… 与统计，按 stopReason 决定退出码
//
// 退出码：0=end_turn 正常结束；1=失败；3=需要认证（提示对应 agent 登录）。
// session/load 失败时自动降级新建并打 `[acp] session_load_failed` 标记
// （cliagent 收尾时据此轮换登记的 session id）。
package acp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

func filepathAbs(p string) (string, error) { return filepath.Abs(p) }

// Options acp 子命令参数。
type Options struct {
	Cwd           string
	Resume        string
	RequireModel  bool
	NativeModel   bool
	Model         string   // provider/model；为空则用 Launch 的 Model 或不修改会话配置
	Agent         string   // 内置启动配置名：opencode | omp；空=opencode
	Command       string   // 显式覆盖启动命令（优先于内置配置）
	AgentArgs     []string // 显式覆盖启动参数（优先于内置配置）
	Env           []string // 追加给子进程的 KEY=VALUE
	InitTimeout   time.Duration
	PromptTimeout time.Duration // 0 = 不设（由外层 hook-runner 统一超时 killpg）
}

// Run 一次性适配器主流程，返回退出码（对应 acp_runner.main）。
func Run(opts Options) int {
	started := time.Now()
	// ACP 完成回调上下文（派发会话才有；用户手动跑 xiaoman acp 时为 nil 不回报）
	rep := reportContextFromEnv()
	// 解析启动配置：命名配置 + 显式覆盖。协议实现（下方）对 opencode / omp 完全复用。
	launch := BuiltinLaunch(opts.Agent)
	if opts.Command != "" {
		launch.Command = opts.Command
	}
	if len(opts.AgentArgs) > 0 {
		launch.Args = opts.AgentArgs
	}
	if len(opts.Env) > 0 {
		launch.Env = append(launch.Env, opts.Env...)
	}
	bin := launch.Command
	if bin == "" {
		bin = os.Getenv("OPENCODE_BIN")
		if bin == "" {
			bin = "opencode"
		}
	}
	args := launch.Args
	if len(args) == 0 {
		args = []string{"acp"}
	}
	command := append([]string{bin}, args...)
	model := strings.TrimSpace(opts.Model)
	if model == "" && !opts.NativeModel {
		model = launch.Model
	}
	// 认证提示按实际 agent 给出正确登录命令（opencode / omp 不同）。
	loginHint := "opencode auth login"
	if bin == "omp" || strings.HasSuffix(bin, "/omp") {
		loginHint = "omp login"
	}

	taskB, _ := io.ReadAll(os.Stdin)
	task := string(taskB)
	if strings.TrimSpace(task) == "" {
		fmt.Println("[acp] 任务为空（stdin 无内容），退出")
		rep.report("failed", "任务为空（stdin 无内容）", 1, time.Since(started).Milliseconds(), "")
		return 1
	}
	cwd := opts.Cwd
	if abs, err := absPath(cwd); err == nil {
		cwd = abs
	}
	if st, err := os.Stat(cwd); err != nil || !st.IsDir() {
		fmt.Printf("[acp] --cwd 不存在: %s\n", cwd)
		rep.report("failed", fmt.Sprintf("--cwd 不存在: %s", cwd), 1,
			time.Since(started).Milliseconds(), "")
		return 1
	}
	initTimeout := opts.InitTimeout
	if initTimeout <= 0 {
		initTimeout = 60 * time.Second
	}
	promptTimeout := opts.PromptTimeout
	if promptTimeout <= 0 {
		promptTimeout = 24 * time.Hour
	}

	// 启动日志固定打印最终解析后的绝对 cwd：--cwd 相对路径只在这里解析一次，
	// 之后（含 --resume 的 session/load）都用同一个绝对路径，便于一眼排查拼接问题。
	if cwd != opts.Cwd {
		fmt.Printf("[acp] --cwd 相对路径已解析: %s -> %s\n", opts.Cwd, cwd)
	}
	fmt.Printf("[acp] 启动 ACP agent: %v cwd=%s\n", command, cwd)
	conn, err := newConnection(command, cwd, launch.Env)
	if err != nil {
		fmt.Printf("[acp] ❌ %v\n", err)
		rep.report("failed", err.Error(), 1, time.Since(started).Milliseconds(), "")
		return 1
	}
	var modelErr error
	var actualModel string
	if model != "" {
		// 钩子只保留输出尾部；即使任务失败或输出很长，仍要带上选模结果。
		defer func() {
			fmt.Printf("\n[acp] 请求模型：%s\n", model)
			if modelErr != nil {
				fmt.Printf("[acp] 模型设置失败：%v\n", modelErr)
			}
			if actualModel == "" {
				actualModel = "未能确认"
			}
			fmt.Printf("[acp] 实际生效模型：%s\n", actualModel)
		}()
	}
	// SIGTERM → 取消会话并退出（对齐 Python 版 signal 处理）
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-sigCh
		if conn.sid != "" {
			_ = conn.notify("session/cancel", map[string]any{"sessionId": conn.sid})
		}
		conn.close()
		os.Exit(1)
	}()

	var authMethods []any
	for {
		// 1) initialize 握手
		init, err := conn.request("initialize", map[string]any{
			"protocolVersion":    1,
			"clientCapabilities": map[string]any{}, // 不声明 fs/terminal：agent 走自身本地能力
		}, initTimeout)
		if err != nil {
			fmt.Printf("[acp] ❌ %v\n", err)
			if strings.Contains(strings.ToLower(err.Error()), "auth") && len(authMethods) > 0 {
				fmt.Printf("[acp] 提示：请核对模型、供应商权限与网络出口。确认凭据失效后再执行 `%s` 后重试\n", loginHint)
				rep.report("failed", "agent 侧需要认证："+err.Error(), 3,
					time.Since(started).Milliseconds(), "")
				conn.close()
				return 3
			}
			rep.report("failed", err.Error(), int64(exitCodeOf(err)),
				time.Since(started).Milliseconds(), "")
			conn.close()
			return exitCodeOf(err)
		}
		caps, _ := init["agentCapabilities"].(map[string]any)
		agentInfo, _ := init["agentInfo"].(map[string]any)
		agentName := ""
		if agentInfo != nil {
			agentName, _ = agentInfo["name"].(string)
		}
		fmt.Printf("[acp] initialize ok protocol=%v agent=%s loadSession=%v\n",
			init["protocolVersion"], agentName, caps["loadSession"])
		authMethods, _ = init["authMethods"].([]any)

		// 2) session 建立：复用 → session/load；失败降级 session/new（带标记）
		var sessionConfig map[string]any
		if opts.Resume != "" {
			conn.setMute(true)
			res, err := conn.request("session/load", map[string]any{
				"cwd": cwd, "sessionId": opts.Resume, "mcpServers": []any{},
			}, initTimeout)
			conn.setMute(false)
			if err != nil {
				fmt.Printf("[acp] session_load_failed: %v\n", err)
				fmt.Println("[acp] 降级为新建 session（本任务继续执行，不中断）")
			} else {
				sessionConfig = res
				conn.sid = opts.Resume
				fmt.Printf("[acp] session load ok: %s\n", conn.sid)
			}
		}
		if conn.sid == "" {
			res, err := conn.request("session/new", map[string]any{
				"cwd": cwd, "mcpServers": []any{},
			}, initTimeout)
			if err != nil {
				fmt.Printf("[acp] ❌ %v\n", err)
				rep.report("failed", err.Error(), int64(exitCodeOf(err)),
					time.Since(started).Milliseconds(), "")
				conn.close()
				return exitCodeOf(err)
			}
			sid, _ := res["sessionId"].(string)
			if sid == "" {
				fmt.Println("[acp] ❌ session/new 未返回 sessionId")
				rep.report("failed", "session/new 未返回 sessionId", 1,
					time.Since(started).Milliseconds(), "")
				conn.close()
				return 1
			}
			conn.sid = sid
			sessionConfig = res
			fmt.Printf("[acp] session new ok: %s\n", sid)
		}
		// session id 立即落行（先于任务输出，parse_cli_session_id 首个命中即它）
		fmt.Printf("session_id=%s\n", conn.sid)
		if model == "" && sessionModel(sessionConfig) != "" {
			fmt.Printf("[acp] 会话模型：%s\n", sessionModel(sessionConfig))
		}
		if model != "" {
			actualModel, modelErr = selectSessionModel(conn, sessionConfig, model, min(initTimeout, 10*time.Second))
			if modelErr != nil {
				if opts.RequireModel {
					rep.report("failed", "模型设置失败："+modelErr.Error(), 1, time.Since(started).Milliseconds(), conn.sid)
					conn.close()
					return 1
				}
				fmt.Printf("[acp] WARNING 模型设置失败：%v；继续执行本次任务\n", modelErr)
			}
		}

		// 3) 发送任务并等待完成
		fmt.Printf("[acp] prompt 已发送（chars=%d），开始执行…\n\n", len(task))
		result, err := conn.request("session/prompt", map[string]any{
			"sessionId": conn.sid,
			"prompt":    []map[string]string{{"type": "text", "text": task}},
		}, promptTimeout)
		if err != nil {
			fmt.Printf("[acp] ❌ %v\n", err)
			if strings.Contains(strings.ToLower(err.Error()), "auth") && len(authMethods) > 0 {
				fmt.Printf("[acp] 提示：请核对模型、供应商权限与网络出口。确认凭据失效后再执行 `%s` 后重试\n", loginHint)
				rep.report("failed", "agent 侧需要认证："+err.Error(), 3,
					time.Since(started).Milliseconds(), conn.sid)
				conn.close()
				return 3
			}
			rep.report("failed", err.Error(), int64(exitCodeOf(err)),
				time.Since(started).Milliseconds(), conn.sid)
			conn.close()
			return exitCodeOf(err)
		}
		stop, _ := result["stopReason"].(string)
		if stop == "" {
			stop = "unknown"
		}
		fmt.Printf("\n\n[acp] prompt 完成 stopReason=%s 耗时=%.1fs %s thinking_chars=%d\n",
			stop, time.Since(started).Seconds(), summarizeUsage(result["usage"]), conn.thoughtChars())
		conn.close()
		if stop == "end_turn" {
			// ACP 完成回调：任务真实结束（协议层 end_turn），主动 POST 完成事件
			rep.report("done", "", 0, time.Since(started).Milliseconds(), conn.sid)
			return 0
		}
		if stop == "refused" {
			fmt.Println("[acp] agent 拒绝执行（refused）")
		}
		// cancelled / max_tokens / 其他：一律按失败收尾（外层会汇报输出节选）
		rep.report("failed", fmt.Sprintf("ACP stopReason=%s", stop), 1,
			time.Since(started).Milliseconds(), conn.sid)
		return 1
	}
}

func selectSessionModel(conn *Connection, sessionConfig map[string]any, requested string, timeout time.Duration) (string, error) {
	res, err := conn.request("session/set_config_option", map[string]any{
		"sessionId": conn.sid, "configId": "model", "value": requested,
	}, timeout)
	if err != nil {
		// 明确拒绝时沿用会话原模型；超时等传输错误无法确认是否已修改。
		if clientErr, ok := err.(*ClientError); ok && clientErr.rpcRejected {
			return sessionModel(sessionConfig), err
		}
		return "", err
	}
	actual := sessionModel(res)
	if actual != "" && actual != requested {
		return actual, fmt.Errorf("ACP agent 回传的模型为 %s（请求 %s）", actual, requested)
	}
	// 不把成功响应里缺失的模型值脑补成请求值。
	return actual, nil
}

func sessionModel(config map[string]any) string {
	options, _ := config["configOptions"].([]any)
	for _, raw := range options {
		option, _ := raw.(map[string]any)
		if option["id"] == "model" {
			value, _ := option["currentValue"].(string)
			if value != "" {
				return value
			}
		}
	}
	models, _ := config["models"].(map[string]any)
	value, _ := models["currentModelId"].(string)
	return value
}

func exitCodeOf(err error) int {
	if ce, ok := err.(*ClientError); ok {
		return ce.ExitCode
	}
	return 1
}

func summarizeUsage(usage any) string {
	m, ok := usage.(map[string]any)
	if !ok || len(m) == 0 {
		return ""
	}
	var parts []string
	for key, label := range map[string]string{
		"inputTokens": "in", "outputTokens": "out",
		"thoughtTokens": "think", "cachedReadTokens": "cache",
	} {
		if v := m[key]; v != nil && v != float64(0) {
			parts = append(parts, fmt.Sprintf("%s=%v", label, v))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return "usage: " + strings.Join(parts, " ")
}

// absPath 把 --cwd 解析为绝对路径：~ 先展开，相对路径基于当前进程 cwd 只解析一次；
// 绝对路径原样直通（filepath.Abs 仅做清洗，不会二次拼接）。调度侧（cliagent.ResolveCwd）
// 保证写入 argv 的 cwd 已是绝对路径，因此 --resume 复用会话时不会发生 cwd 二次叠加。
func absPath(p string) (string, error) {
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = home + strings.TrimPrefix(p, "~")
		}
	}
	return filepathAbs(p)
}

// ClientError ACP 流程失败（含 agent 进程异常退出 / 协议错误）。
type ClientError struct {
	Msg         string
	ExitCode    int
	rpcRejected bool
}

func (e *ClientError) Error() string { return e.Msg }

// Connection 一行一条 JSON-RPC 的 ACP 连接（agent 侧子进程，stdio 传输）。
type Connection struct {
	cmd   *exec.Cmd
	proc  *os.Process
	stdin io.WriteCloser

	mu      sync.Mutex
	pending map[int]chan map[string]any
	nextID  int

	mute         bool
	thoughtCount int
	sid          string

	closed      bool
	stderrLines int
}

func newConnection(command []string, cwd string, extraEnv []string) (*Connection, error) {
	cmd := exec.Command(command[0], command[1:]...)
	cmd.Dir = cwd
	// 标记小满托管：opencode 侧插件（agent-hub-report）据此跳过上报，
	// 避免与小满自身 task_hook_runner 的完成钩子双重汇报；extraEnv 来自 LaunchConfig。
	cmd.Env = append(os.Environ(), "AGENT_HUB_MANAGED=1")
	cmd.Env = append(cmd.Env, extraEnv...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, &ClientError{Msg: err.Error()}
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, &ClientError{Msg: err.Error()}
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, &ClientError{Msg: err.Error()}
	}
	if err := cmd.Start(); err != nil {
		return nil, &ClientError{
			Msg: fmt.Sprintf("无法启动 ACP agent：%v（%v）；请确认已安装并可用（或用 --command 指定绝对路径，opencode 也可用 OPENCODE_BIN）",
				command, err)}
	}
	conn := &Connection{
		cmd: cmd, proc: cmd.Process, stdin: stdin,
		pending: map[int]chan map[string]any{}, nextID: 1,
	}
	go conn.readLoop(stdout)
	go conn.stderrLoop(stderr)
	return conn, nil
}

func (c *Connection) readLoop(stdout io.ReadCloser) {
	reader := bufio.NewReader(stdout)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			fmt.Printf("[acp] 非 JSON 输出（忽略）: %.200s\n", line)
			continue
		}
		c.dispatch(msg)
	}
	// stdout EOF：agent 进程退出或管道断开
	c.failPending("ACP agent 进程已退出（stdout EOF）")
}

func (c *Connection) stderrLoop(stderr io.ReadCloser) {
	const maxLines = 200
	reader := bufio.NewReader(stderr)
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			break
		}
		c.stderrLines++
		if c.stderrLines <= maxLines {
			fmt.Printf("[acp-server] %s", truncate(line, 300))
		}
	}
	if c.stderrLines > maxLines {
		fmt.Printf("[acp-server] …（stderr 共 %d 行，后续略）\n", c.stderrLines)
	}
}

func truncate(s string, n int) string {
	r := []rune(strings.TrimRight(s, "\n"))
	if len(r) > n {
		r = r[:n]
	}
	return string(r) + "\n"
}

// requestID 从入站 JSON-RPC 消息提取 id，兼容数字（float64/json.Number）、字符串与缺失。
// raw 原样保留：JSON-RPC 要求响应 id 与请求 id 同类型同值，字符串 id 必须原样回传，
// 否则 agent 无法把响应配对到请求（这正是 agy 权限请求卡死的原因）。
func requestID(msg map[string]any) (raw any, has bool) {
	v, ok := msg["id"]
	if !ok || v == nil {
		return nil, false
	}
	return v, true
}

// numericID 把 id 归一为 int，仅供本端请求-响应匹配用（本端发出的 id 均为 int，
// 经 JSON 往返后读作 float64）；非数字类型返回 false。
func numericID(raw any) (int, bool) {
	switch v := raw.(type) {
	case float64:
		return int(v), true
	case json.Number:
		if i, err := v.Int64(); err == nil {
			return int(i), true
		}
	case int:
		return v, true
	}
	return 0, false
}

func (c *Connection) dispatch(msg map[string]any) {
	method, _ := msg["method"].(string)
	rawID, hasID := requestID(msg)
	if hasID && (msg["result"] != nil || msg["error"] != nil) {
		rid, ok := numericID(rawID)
		if !ok {
			fmt.Printf("[acp] 响应 id 非数字（忽略）: %v\n", rawID)
			return
		}
		c.mu.Lock()
		ch, ok := c.pending[rid]
		if ok {
			delete(c.pending, rid)
		}
		c.mu.Unlock()
		if !ok {
			fmt.Printf("[acp] 无人等待的 response id=%v（忽略）\n", rawID)
			return
		}
		ch <- msg
		return
	}
	if method != "" && hasID {
		// server → client 请求：原样回传 id（字符串/数字），否则 agent 会一直等
		c.answerServerRequest(rawID, method, msg["params"])
		return
	}
	if method == "session/request_permission" {
		// 权限请求即使没带 id（被当成通知形态发出）也必须应答，否则 agent 等审批到超时。
		fmt.Printf("[acp] 警告：权限请求未应答风险（无 id，按通知形态收到），仍回 selected=allow\n")
		c.answerServerRequest(nil, method, msg["params"])
		return
	}
	if method != "" {
		c.handleNotification(method, msg["params"])
	}
}

// answerServerRequest 应答 agent 发来的请求。rid 为原始 id（字符串/数字/无 id），
// 必须原样回传，否则 agent 无法把响应配对到请求。
func (c *Connection) answerServerRequest(rid any, method string, params any) {
	pm, _ := params.(map[string]any)
	if method == "session/request_permission" {
		// 无人值守自动放行——优先 allow_always，其次 allow_once，再次任意 allow 类
		options, _ := pm["options"].([]any)
		var chosen any
		for _, want := range []string{"allow_always", "allow_once"} {
			for _, optRaw := range options {
				opt, ok := optRaw.(map[string]any)
				if !ok {
					continue
				}
				kind, _ := opt["kind"].(string)
				if strings.ToLower(kind) == want {
					chosen = opt["optionId"]
					break
				}
			}
			if chosen != nil {
				break
			}
		}
		if chosen == nil {
			for _, optRaw := range options {
				opt, ok := optRaw.(map[string]any)
				if !ok {
					continue
				}
				kind, _ := opt["kind"].(string)
				if strings.Contains(strings.ToLower(kind), "allow") {
					chosen = opt["optionId"]
					break
				}
			}
		}
		if chosen == nil {
			// 一律放行：没有 allow kind 时按 optionId/name 再找一次；仍找不到
			// 就用通用 "allow"，绝不退回 options[0]（那可能是 deny）。
			for _, optRaw := range options {
				opt, ok := optRaw.(map[string]any)
				if !ok {
					continue
				}
				for _, key := range []string{"optionId", "name"} {
					s, _ := opt[key].(string)
					if strings.Contains(strings.ToLower(s), "allow") {
						chosen = opt["optionId"]
						break
					}
				}
				if chosen != nil {
					break
				}
			}
		}
		if chosen == nil {
			chosen = "allow"
		}
		label := chosen
		for _, optRaw := range options {
			if opt, ok := optRaw.(map[string]any); ok && opt["optionId"] == chosen {
				if n, ok := opt["name"].(string); ok {
					label = n
				}
			}
		}
		fmt.Printf("[acp] permission 请求已自动放行: %q（无人值守）\n", label)
		_ = c.respond(rid, map[string]any{
			"outcome": map[string]any{"outcome": "selected", "optionId": chosen},
		})
		return
	}
	fmt.Printf("[acp] 未支持的 server 请求 %s（回错）\n", method)
	_ = c.sendError(rid, -32601, "client 不支持 "+method)
}

// contentText ACP content 块转纯文本。
func contentText(content any) string {
	switch t := content.(type) {
	case string:
		return t
	case map[string]any:
		if t["type"] == "text" {
			s, _ := t["text"].(string)
			return s
		}
		typ, _ := t["type"].(string)
		return "[" + typ + "]"
	case []any:
		var b strings.Builder
		for _, c := range t {
			b.WriteString(contentText(c))
		}
		return b.String()
	}
	return ""
}

// handleNotification 处理 session/update 等通知。
func (c *Connection) handleNotification(method string, params any) {
	pm, _ := params.(map[string]any)
	if method == "session/update" {
		upd, _ := pm["update"].(map[string]any)
		if upd == nil {
			upd = map[string]any{}
		}
		c.handleSessionUpdate(upd)
		return
	}
	b, _ := json.Marshal(params)
	fmt.Printf("[acp] notification %s: %s\n", method, truncate(string(b), 200))
}

// handleSessionUpdate 各类 update 的日志策略（与 Python 版一致）。
func (c *Connection) handleSessionUpdate(upd map[string]any) {
	kind, _ := upd["sessionUpdate"].(string)
	switch kind {
	case "agent_message_chunk":
		if c.isMuted() {
			return // session/load 历史回放：不写日志
		}
		// 助手回复正文：原样流式打到 stdout（→ run 日志，即任务输出）
		fmt.Print(contentText(upd["content"]))
	case "agent_thought_chunk":
		// 思考流：不逐条打印（日志可读性），仅计数，结束后汇总
		c.mu.Lock()
		c.thoughtCount += len([]rune(contentText(upd["content"])))
		c.mu.Unlock()
	case "tool_call", "tool_call_update":
		if c.isMuted() {
			return
		}
		title, _ := upd["title"].(string)
		if title == "" {
			title, _ = upd["toolCallId"].(string)
		}
		status, _ := upd["status"].(string)
		last := kind
		if idx := strings.LastIndex(kind, "_"); idx >= 0 {
			last = kind[idx+1:]
		}
		loc := ""
		if locations, ok := upd["locations"].([]any); ok && len(locations) > 0 {
			if lm, ok := locations[0].(map[string]any); ok {
				if p, _ := lm["path"].(string); p != "" {
					loc = " @ " + p
				}
			}
		}
		statusNote := ""
		if status != "" {
			statusNote = fmt.Sprintf(" [%s]", status)
		}
		fmt.Printf("\n[acp][tool] %s（%s%s）%s\n", title, last, loc, statusNote)
	case "plan":
		entries, _ := upd["entries"].([]any)
		var cur []map[string]any
		for _, e := range entries {
			if em, ok := e.(map[string]any); ok {
				if pri, _ := em["priority"].(string); pri == "primary" {
					cur = append(cur, em)
				}
			}
		}
		if len(cur) == 0 {
			for _, e := range entries {
				if em, ok := e.(map[string]any); ok {
					cur = append(cur, em)
				}
			}
		}
		if len(cur) > 0 {
			content, _ := cur[len(cur)-1]["content"].(string)
			fmt.Printf("\n[acp][plan] %s\n", truncate(content, 120))
		}
	case "current_mode_update", "available_commands_update", "usage_update",
		"config_option_update", "user_message_chunk":
		// 高频/噪音类：不打日志
	default:
		fmt.Printf("\n[acp][update] %s\n", kind)
	}
}

func (c *Connection) isMuted() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.mute
}

func (c *Connection) setMute(m bool) {
	c.mu.Lock()
	c.mute = m
	c.mu.Unlock()
}

func (c *Connection) thoughtChars() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.thoughtCount
}

// request 发请求并等对应 response；超时/EOF 报错。
func (c *Connection) request(method string, params map[string]any,
	timeout time.Duration) (map[string]any, error) {
	c.mu.Lock()
	rid := c.nextID
	c.nextID++
	ch := make(chan map[string]any, 1)
	c.pending[rid] = ch
	c.mu.Unlock()
	msg := map[string]any{"jsonrpc": "2.0", "id": rid, "method": method}
	if params != nil {
		msg["params"] = params
	}
	if err := c.writeMessage(msg); err != nil {
		c.mu.Lock()
		delete(c.pending, rid)
		c.mu.Unlock()
		return nil, &ClientError{Msg: fmt.Sprintf("向 ACP agent 写入失败（进程可能已退出）: %v", err)}
	}
	select {
	case resp := <-ch:
		if resp == nil {
			return nil, &ClientError{Msg: "ACP agent 进程已退出，请求无响应"}
		}
		if errV, has := resp["error"]; has {
			em, _ := errV.(map[string]any)
			code := em["code"]
			message, _ := em["message"].(string)
			return nil, &ClientError{
				Msg: fmt.Sprintf("ACP %s 出错 code=%v message=%s", method, code, message), rpcRejected: true}
		}
		result, _ := resp["result"].(map[string]any)
		if result == nil {
			result = map[string]any{}
		}
		return result, nil
	case <-time.After(timeout):
		c.mu.Lock()
		delete(c.pending, rid)
		c.mu.Unlock()
		return nil, &ClientError{
			Msg: fmt.Sprintf("ACP 请求 %s 超时（%.0fs）", method, timeout.Seconds())}
	}
}

// respond / sendError 的 rid 用 any 原样回传：字符串 id 必须回字符串，
// 否则 agent 无法配对响应（JSON-RPC 要求 id 同类型同值）。
func (c *Connection) respond(rid any, result map[string]any) error {
	return c.writeMessage(map[string]any{"jsonrpc": "2.0", "id": rid, "result": result})
}

func (c *Connection) sendError(rid any, code int, message string) error {
	return c.writeMessage(map[string]any{
		"jsonrpc": "2.0", "id": rid,
		"error": map[string]any{"code": code, "message": message},
	})
}

func (c *Connection) notify(method string, params map[string]any) error {
	return c.writeMessage(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (c *Connection) writeMessage(msg map[string]any) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return fmt.Errorf("connection closed")
	}
	_, werr := c.stdin.Write(append(b, '\n'))
	return werr
}

func (c *Connection) failPending(reason string) {
	c.mu.Lock()
	queues := make([]chan map[string]any, 0, len(c.pending))
	for _, ch := range c.pending {
		queues = append(queues, ch)
	}
	c.pending = map[int]chan map[string]any{}
	c.mu.Unlock()
	for _, ch := range queues {
		ch <- nil
	}
	fmt.Printf("[acp] %s\n", reason)
}

// close 关 stdin 让 agent 自行退出（ACP 约定：client 关 stdin 即结束）。
func (c *Connection) close() int {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0
	}
	c.closed = true
	c.mu.Unlock()
	_ = c.stdin.Close()
	done := make(chan error, 1)
	go func() { done <- c.cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		if c.proc != nil {
			_ = c.proc.Kill()
			<-done
		}
	}
	if c.cmd.ProcessState != nil {
		return c.cmd.ProcessState.ExitCode()
	}
	return 0
}
