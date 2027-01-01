// 小满（Xiaoman）Go 版启动入口（对应 Python 版 run.py）。
//
// 子命令（单二进制多形态，对应 Python 版独立脚本）：
//
//	xiaoman                服务主体（HTTP + 调度员 + 通道 + 定时任务）
//	xiaoman hook-runner <meta.json>   任务完成 hook 执行器（detached 拉起）
//	xiaoman restart-check --session …  重启后自检守护进程
//	xiaoman acp --cwd … [--agent omp|antigravity] [--resume …]   ACP 适配器（opcnode / omp / antigravity 的 argv 模板）
//	xiaoman mock-agent [--session-id …|--resume …]   本地 mock agent（MOCK_AGENT=1 联调用）
//	xiaoman tools-list    打印调度员当前注册的工具名清单（部署验收用）
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"

	"xiaoman/internal/acp"
	"xiaoman/internal/agentprofiles"
	"xiaoman/internal/agycli"
	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/dingtalk"
	"xiaoman/internal/dispatcher"
	"xiaoman/internal/events"
	"xiaoman/internal/learning"
	"xiaoman/internal/pipeline"
	"xiaoman/internal/quota"
	"xiaoman/internal/scheduler"
	"xiaoman/internal/server"
	"xiaoman/internal/settings"
	"xiaoman/internal/taskqueue"
	"xiaoman/internal/wechat"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "hook-runner":
			if len(args) < 2 {
				fmt.Fprintln(os.Stderr, "用法: xiaoman hook-runner <meta.json>")
				os.Exit(2)
			}
			os.Exit(hookrunnerMain(args[1]))
		case "restart-check":
			os.Exit(restartCheckMain(args[1:]))
		case "acp":
			os.Exit(acpMain(args[1:]))
		case "agy-cli":
			os.Exit(agyCLIMain(args[1:]))
		case "mock-agent":
			os.Exit(mockAgentMain(args[1:]))
		case "tools-list":
			os.Exit(toolsListMain())
		}
	}
	runServer()
}

// toolsListMain 打印调度员本轮实际注册给 LLM 的工具名清单（部署验收用）。
// 重建 bin/xiaoman 后运行它，确认输出含 file_read/write/append/list_dir。
func toolsListMain() int {
	names, err := dispatcher.RegisteredToolNames()
	if err != nil {
		fmt.Fprintln(os.Stderr, "读取工具清单失败:", err)
		return 1
	}
	fmt.Println("dispatcher registered tools:")
	for _, name := range names {
		fmt.Println(" -", name)
	}
	return 0
}

// runServer 服务主体（对应 server.py lifespan）。
func runServer() {
	cfg := config.Load()

	// 开关语义（E）：默认 appserver；非法值必须在启动日志明确告警并说明回退 exec，不允许静默。
	if cfg.CodexModeInvalid != "" {
		log.Printf("[codex][WARN] AGENT_HUB_CODEX_MODE=%q 为非法值（仅支持 appserver|exec），已回退到 exec 一次性子进程模式", cfg.CodexModeInvalid)
	} else {
		log.Printf("[codex] AGENT_HUB_CODEX_MODE=%s（appserver=常驻 app-server JSON-RPC；exec=一次性子进程；appserver 初始化失败自动回退 exec）", cfg.CodexMode)
	}

	// 默认 ACP agent 开关（E）：默认 omp；非法值必须启动 WARN 并说明回退，不静默。
	if cfg.ACPDefaultAgentInvalid != "" {
		log.Printf("[acp][WARN] ACP_DEFAULT_AGENT=%q 为非法值（仅支持 omp|opencode），已回退默认 omp", cfg.ACPDefaultAgentInvalid)
	} else {
		log.Printf("[acp] 默认 ACP agent=%s（对外默认工具 %s；opcnode 仍可用 run_opcnode 点名；由 ACP_DEFAULT_AGENT=omp|opencode 控制）",
			cfg.ACPDefaultAgent, cfg.DefaultACPToolName())
	}

	database, err := db.Open(cfg.DBPath)
	if err != nil {
		log.Fatalf("打开数据库失败: %v", err)
	}
	defer database.Close()
	if err := database.InitSchema(); err != nil {
		log.Fatalf("初始化 schema 失败: %v", err)
	}

	// 运行时设置：data/settings.json 覆盖 .env/默认值（settings.json > .env > 默认）
	settings.Bind(cfg)
	settings.Load()
	// 工作区台账：从 memory.md 的「## 工作区台账」章节导入（只对新增/变化条目 upsert）
	if memB, err := os.ReadFile(cfg.MemoryPath); err == nil {
		if changed, err := database.SyncWorkspacesFromMemory(string(memB)); err == nil && changed > 0 {
			log.Printf("[workspaces] 记忆台账已导入 %d 条变更", changed)
		}
	}

	_ = os.MkdirAll(cfg.WorkspaceDir, 0o755)
	_ = os.MkdirAll(cfg.TaskRunsDir, 0o755)

	// 核心组件装配
	ctx := context.Background()
	bus := events.NewBus(256)
	engine := cliagent.New(cfg, database, bus)
	queue := taskqueue.New(cfg, database, engine)
	sched := scheduler.New(cfg, database)
	disp := dispatcher.New(ctx, cfg, database, engine, sched)
	learningCtx, stopLearning := context.WithCancel(ctx)
	defer stopLearning()
	go (learning.Store{DB: database.SQL()}).Daily(learningCtx)
	if os.Getenv("AGENT_HUB_LEARNING_REFLECT") == "1" {
		go disp.Reflect(learningCtx)
	}
	dingtalkCh := dingtalk.NewChannel(cfg, database)
	wechatCh := wechat.NewChannel(cfg, database)
	pl := pipeline.New(cfg, database, disp, engine, queue)

	// 额度预检与兜底记录（quota_guard 接线）
	cliagent.QuotaCheckDispatch = func(agent string) (bool, string) {
		allowed, reason := quotaguardCheckDispatch(agent)
		return allowed, reason
	}
	cliagent.QuotaRecordUsageLimitFailure = func(agent, output string) {
		quotaguardRecordFailure(agent, output)
	}
	// send_file 工具后端：钉钉通道（未启用时返回明确失败原因）
	dispatcher.SendFileFn = func(sessionID, path, filename string) (map[string]any, error) {
		return dingtalkCh.SendFile(sessionID, path, filename)
	}
	// wechat 共享会话与附件落库注入
	wechat.SetSharedSession(func() string { return cfg.SharedSessionID })
	wechat.SetUploadDB(database)
	wechat.SetMediaDir(func() string { return cfg.WechatMediaDir })
	wechat.SessionID = cfg.SharedSessionID
	dingtalkCh.SetQueue(queue)
	wechatCh.SetQueue(queue)
	sched.SetQueue(queue)
	queue.SetExecutor(pl.Executor())

	srv := server.New(cfg, database, bus, disp, engine, queue, sched,
		dingtalkCh, wechatCh, pl)
	bus.Start(pl.HandleEvent) // 事件总线 → pipeline

	// 邮件能力统一由外部 CLI 工具 go-mail-tool（mailtool）提供（2026-11-21）：
	//   - 账户/凭据统一在 ~/.go-mail-tool/config.json（含 Gmail OAuth2 与 SOCKS5 代理）；
	//   - 定时收取由 mailtool serve 常驻轮询，新邮件 POST 回本服务 /api/events；
	//   - mail_fetch / mail_read / mail_send / mail_search 等按需工具经 mailtool 执行。
	// 自建邮件栈（internal/mail、cmd/mailpoll、data/mail.json）已退役删除。

	// 任务队列（重启恢复 + workers）
	if err := queue.Start(); err != nil {
		log.Fatalf("任务队列启动失败: %v", err)
	}
	// 定时任务调度器（重启后自动加载 enabled=1 的任务）
	if err := sched.Start(); err != nil {
		log.Printf("[scheduler] 调度器启动失败（忽略）: %v", err)
	}

	handler := srv.Handler()
	httpSrv := &http.Server{
		Addr:              cfg.Addr(),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	listeners := []net.Listener{mustListen(cfg.Addr())}
	// .env 里常配置内网 IP 供 agent hook 回调；Web 浏览器也可能使用 127.0.0.1。
	// 显式绑定内网地址时补一个 loopback 监听，避免本机访问 /admin 落不到服务上。
	if needsLoopbackListener(cfg.Host) {
		loopAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Port))
		loopLn, err := net.Listen("tcp", loopAddr)
		if err != nil {
			log.Fatalf("HTTP 回环监听失败 %s: %v", loopAddr, err)
		}
		listeners = append(listeners, loopLn)
	}
	servers := make([]*http.Server, 0, len(listeners))
	for i, ln := range listeners {
		httpServer := httpSrv
		if i > 0 {
			httpServer = &http.Server{
				Addr:              ln.Addr().String(),
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}
		}
		servers = append(servers, httpServer)
		addr := ln.Addr().String()
		go func(server *http.Server, listener net.Listener, listenAddr string) {
			log.Printf("[server] 监听 %s", listenAddr)
			if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
				log.Fatalf("HTTP 服务异常退出: %v", err)
			}
		}(httpServer, ln, addr)
	}

	llmState := "未配置（用 @前缀直连）"
	if cfg.LLMConfigured() {
		llmState = "已配置 " + cfg.LLMModel
	}
	fmt.Printf(`
╭──────────────────────────────────────────────────╮
│   小满（Xiaoman）Go 版 — CLI Agent 调度系统          │
│   http://%s:%d                          │
│   调度 LLM: %s
│   引擎: eino ReAct（替代 AgentScope）                │
╰──────────────────────────────────────────────────╯
`, cfg.Host, cfg.Port, llmState)

	// 启动对账（兜底，文件信号驱动）：把"钩子已不可能回来但台账仍 running"的
	// 残留 run 置 interrupted、从 .exit.json 收尾 hook 未送达的 run、拉起卡住的排队 run
	go func() {
		report := engine.ReconcileStaleRuns()
		for _, runID := range report["interrupted"] {
			row, err := database.GetRun(runID)
			if err != nil || row == nil {
				continue
			}
			task := row.Task
			r := []rune(task)
			if len(r) > 200 {
				task = string(r[:200])
			}
			_ = bus.Emit(events.Event{
				Type: events.TypeSystem, SessionID: cfg.SharedSessionID,
				Name: "agent_interrupted", Channel: "agent_hook", Source: "startup_reconcile",
				Content: fmt.Sprintf("启动对账：run#%d（%s）钩子已不可能回来但台账仍 running，已标记 interrupted。任务：%s",
					runID, row.AgentName, task),
				Payload: map[string]any{
					"event_name": "agent_interrupted", "channel": "agent_hook",
					"source": "startup_reconcile",
					"content": fmt.Sprintf("启动对账：run#%d（%s）钩子已不可能回来但台账仍 running，已标记 interrupted。任务：%s",
						runID, row.AgentName, task),
					"run_id": runID, "agent": row.AgentName,
				},
			})
		}
		if len(report["interrupted"])+len(report["finalized"])+len(report["promoted"]) > 0 {
			log.Printf("[server] 启动对账完成: interrupted=%v finalized=%v promoted=%v",
				report["interrupted"], report["finalized"], report["promoted"])
		}
	}()

	done := make(chan struct{})
	// 运行期对账循环（45s，文件信号驱动）
	go engine.ReconcileRunsPeriodically(done)
	// agent 摸底（启动即采集一次，之后按间隔）
	go agentprofiles.SurveyLoop(cfg, database, done)
	// 用量快照自动清理
	go quota.CleanupLoop(database, done)
	// 钉钉通道（凭据未配置时内部自动禁用）
	go func() {
		if err := dingtalkCh.Start(); err != nil {
			log.Printf("[dingtalk] 通道启动失败（忽略）: %v", err)
		}
	}()
	// 微信通道（默认启用 ilink；未扫码时只跑二维码轮询）
	go func() {
		if err := wechatCh.Start(); err != nil {
			log.Printf("[wechat] 通道启动失败（忽略）: %v", err)
		}
	}()

	// 优雅退出：Ctrl+C / SIGTERM → 停 HTTP → 停通道/调度器/队列/总线
	sig := make(chan os.Signal, 1)
	signalNotify(sig)
	<-sig
	log.Println("[server] 收到退出信号，开始优雅关闭…")
	// 兜底看门狗：bus/queue 的 Stop 会等待在途处理，若组件不响应取消会永久卡死
	// （进程僵死但 pm2 仍报 online，端口已不监听），超时强制退出，保证 pm2 能重新拉起。
	go func() {
		time.Sleep(15 * time.Second)
		log.Println("[server] 优雅关闭超时，强制退出")
		os.Exit(0)
	}()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, httpServer := range servers {
		_ = httpServer.Shutdown(shutdownCtx)
	}
	// 优雅关闭（C）：终止所有 app-server 子进程（Manager.Close → SIGTERM→超时 SIGKILL），
	// 保证退出后不残留常驻子进程；exec 模式下 CodexManager() 返回 nil，无操作。
	if mgr := engine.CodexManager(); mgr != nil {
		mgr.Close()
	}
	close(done)
	wechatCh.Stop()
	dingtalkCh.Stop()
	sched.Stop()
	bus.Stop()
	queue.Stop()
	log.Println("[server] 已退出")
}

// hookrunnerMain hook-runner 子命令（detached 拉起；退出码即 hookrunner.Main 返回值）。
func hookrunnerMain(metaPath string) int {
	return hookrunnerRun(metaPath)
}

// restartCheckMain 重启后自检守护进程（对应 scripts/restart_check.py）。
//
// 流程：sleep 延迟（等托管方 restart + 服务启动）→ 探测健康（HTTP GET / 返回 200）
// → 成功则经 messages 表推送「重启成功+耗时」（复用既有出站通道）；
// 失败则等待托管方自动重启（Go 版无 pm2 重启动作，依赖 systemd Restart=always /
// pm2 restart_delay），最多 MAX_ATTEMPTS 次后推送失败通知。
// 重试计数持久化在 data/restart_state.json；自检成功后清零。
// 日志：logs/restart_check.log。
func restartCheckMain(argv []string) int {
	fs := flag.NewFlagSet("restart-check", flag.ContinueOnError)
	session := fs.String("session", "default", "通知写入的会话 id")
	startEpoch := fs.Float64("start-epoch", 0, "重启触发时刻（epoch 秒）")
	delay := fs.Float64("delay", 10, "每次探测前等待秒数")
	attempts := fs.Int("attempts", 3, "最大尝试次数")
	baseURL := fs.String("base-url", "", "服务探测地址，缺省按 config")
	dryRun := fs.Bool("dry-run", false, "演练：不写用户消息")
	_ = fs.Parse(argv)

	cfg := config.Load()
	statePath := cfg.DataDir + "/restart_state.json"
	logPath := cfg.BaseDir + "/logs/restart_check.log"
	_ = os.MkdirAll(filepathDir(logPath), 0o755)
	logf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err == nil {
		defer logf.Close()
	}
	logLine := func(format string, args ...any) {
		line := time.Now().Format("2006-01-02 15:04:05") + " " + fmt.Sprintf(format, args...)
		if logf != nil {
			fmt.Fprintln(logf, line)
		}
		log.Printf("%s", line)
	}
	writeState := func(state map[string]any) {
		state["updated_at"] = time.Now().Format("2006-01-02 15:04:05")
		b, _ := json.MarshalIndent(state, "", "  ")
		_ = os.WriteFile(statePath, b, 0o644)
	}
	readState := func() map[string]any {
		b, err := os.ReadFile(statePath)
		if err != nil {
			return map[string]any{}
		}
		var m map[string]any
		if json.Unmarshal(b, &m) != nil || m == nil {
			return map[string]any{}
		}
		return m
	}
	pushUserMessage := func(text string) {
		// 经既有出站通道通知用户：assistant 行写入 messages 表（channel=system）
		database, err := db.Open(cfg.DBPath)
		if err != nil {
			logLine("通知落库失败: %v", err)
			return
		}
		defer database.Close()
		if _, err := database.InsertMessage(*session, "assistant", "restart_check",
			text, "system"); err != nil {
			logLine("通知落库失败: %v", err)
			return
		}
		logLine("通知已写入 messages 表 session=%s channel=system（广播至已接入渠道）", *session)
	}
	// 自检探测的是本机/内网服务地址，必须绕过代理直连：生产进程环境曾带
	// HTTP_PROXY=http://127.0.0.1:10808 且 NO_PROXY 未含内网 IP，Go 默认
	// transport 会把探测请求交给本地代理黑洞，服务就绪后仍 5s 超时假失败
	// （见 logs/restart_check.log 2026-11-15 07:59 段）。
	probeTransport := http.DefaultTransport.(*http.Transport).Clone()
	probeTransport.Proxy = nil
	probeClient := &http.Client{Timeout: 5 * time.Second, Transport: probeTransport}
	// 探测候选地址：未显式指定 --base-url 时取配置监听地址（通配/回环写法
	// 归一化为 127.0.0.1），并附加 127.0.0.1 兜底——LAN IP 漂移或配置过期时，
	// 只要本机回环仍在监听（fe88980 起服务会补绑回环）就不会误报失败。
	probeBases := probeCandidates(*baseURL, cfg.Host, cfg.Port)
	started := *startEpoch
	if started == 0 {
		started = float64(time.Now().Unix())
	}
	// 仅当上一条失败记录足够新（10 分钟内）才继承计数，且最多继承到 attempts-1，
	// 保证本轮至少完整探测一次（对应 Python 版对误报的修复）。
	state := readState()
	inherited := 0
	if result, _ := state["result"].(string); result == "fail" {
		if ts, err := time.ParseInLocation("2006-01-02 15:04:05",
			fmt.Sprintf("%v", state["updated_at"]), time.Local); err == nil {
			if time.Since(ts) <= 10*time.Minute {
				if attF, ok := state["attempt"].(float64); ok {
					lim := *attempts - 1
					if lim < 0 {
						lim = 0
					}
					inherited = minInt(int(attF), lim)
				}
			}
		}
	}
	attempt := inherited + 1
	logLine("=== 自检开始 attempt=%d/%d session=%s candidates=%v delay=%.0fs dry_run=%v pid=%d",
		attempt, *attempts, *session, probeBases, *delay, *dryRun, os.Getpid())
	for attempt <= *attempts {
		time.Sleep(time.Duration(*delay * float64(time.Second)))
		ok, info := probeAny(probeClient, probeBases)
		elapsed := float64(time.Now().Unix()) - started
		if ok {
			logLine("探测成功（耗时 %.1fs）%s", elapsed, info)
			writeState(map[string]any{
				"session": *session, "attempt": attempt, "max_attempts": *attempts,
				"result": "success", "elapsed": int(elapsed*10+0.5) / 10.0,
			})
			if !*dryRun {
				pushUserMessage(fmt.Sprintf("✅ 重启成功，服务已恢复（耗时 %.0f 秒）。程序改动已生效。", elapsed))
			}
			logLine("自检成功，状态已记录（下次触发重置计数）")
			return 0
		}
		logLine("探测失败 attempt=%d: %s", attempt, info)
		writeState(map[string]any{
			"session": *session, "attempt": attempt, "max_attempts": *attempts,
			"result": "fail", "last_probe": info, "log": logPath,
		})
		if attempt >= *attempts {
			break
		}
		logLine("%.0fs 后等待下一次探测（第 %d/%d 次；重启由托管方自动完成）", *delay, attempt+1, *attempts)
		time.Sleep(time.Duration(*delay * float64(time.Second)))
		attempt++
	}
	logLine("自检最终失败，已重试 %d 次，放弃。日志=%s", *attempts, logPath)
	if !*dryRun {
		pushUserMessage(fmt.Sprintf("❌ 重启失败：自检 %d 次均未通过，已停止重试。"+
			"诊断信息见 restart_check.log，可尝试人工重启恢复。", *attempts))
	}
	return 1
}

// probeCandidates 构造重启自检的探测地址候选列表。
// 显式传入 baseURL（--base-url）时以其为唯一候选（指向外部实例时不宜引入
// 本机地址造成误报）；否则取配置监听地址：通配/回环写法归一化为 127.0.0.1，
// 具体 IP/主机名原样保留，并始终附加 127.0.0.1 兜底候选（去重）。
func probeCandidates(baseURL, host string, port int) []string {
	if strings.TrimSpace(baseURL) != "" {
		return []string{strings.TrimRight(baseURL, "/")}
	}
	primary := host
	switch {
	case !needsLoopbackListener(host):
		// 空值/0.0.0.0/::/localhost/127.0.0.1 等：探测本机回环即可
		primary = "127.0.0.1"
	case strings.Contains(primary, ":") && !strings.HasPrefix(primary, "["):
		// 裸 IPv6 字面量需加方括号才能构成合法 URL
		primary = "[" + primary + "]"
	}
	bases := []string{fmt.Sprintf("http://%s:%d", primary, port)}
	if fallback := fmt.Sprintf("http://127.0.0.1:%d", port); bases[0] != fallback {
		bases = append(bases, fallback)
	}
	return bases
}

// probeAny 依次探测候选地址：任一返回 2xx/3xx 即成功；全部失败时把每个
// 候选的失败原因拼接返回，随「探测失败」写入 restart_check.log 便于诊断。
func probeAny(client *http.Client, bases []string) (bool, string) {
	reasons := make([]string, 0, len(bases))
	for _, base := range bases {
		ok, info := probeHTTP(client, base)
		if ok {
			return true, fmt.Sprintf("%s -> %s", base, info)
		}
		reasons = append(reasons, fmt.Sprintf("%s -> %s", base, info))
	}
	return false, strings.Join(reasons, "; ")
}

// probeHTTP 单地址探测：GET <base>/ ，2xx/3xx 视为存活。
func probeHTTP(client *http.Client, base string) (bool, string) {
	resp, err := client.Get(strings.TrimRight(base, "/") + "/")
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	// 2xx/3xx 均视为服务就绪（与旧 httpOK 判定一致）
	return resp.StatusCode < 400, fmt.Sprintf("HTTP %d", resp.StatusCode)
}

// acpMain ACP 子命令（opcnode / omp 的 argv 模板入口；对应 acp_runner.main）。
func acpMain(argv []string) int {
	fs := flag.NewFlagSet("acp", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "ACP session 工作目录（OpenCode 按该目录加载配置）")
	resume := fs.String("resume", "", "复用既有 ACP session id（需与创建时同 cwd）")
	model := fs.String("model", "", "请求 ACP 会话使用的 provider/model（可选）")
	requireModel := fs.Bool("require-model", false, "模型切换失败时停止请求")
	nativeModel := fs.Bool("native-model", false, "使用 Agent 自身模型")
	agent := fs.String("agent", "opencode", "内置 ACP 启动配置：opencode|omp|antigravity（omp 会 spawn `omp acp`，antigravity 会 spawn `agy acp`）")
	command := fs.String("command", "", "显式覆盖 ACP agent 启动命令（优先于 --agent）")
	var agentArgs agentArgsFlag
	fs.Var(&agentArgs, "agent-arg", "显式覆盖 agent 进程参数（优先于 --agent，默认 ['acp']，可重复）")
	initTimeout := fs.Float64("init-timeout", 60, "initialize 握手超时秒数")
	promptTimeout := fs.Float64("prompt-timeout", 0, "单次 session/prompt 超时秒数；0=不设")
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *cwd == "" {
		fmt.Println("[acp] --cwd 必填")
		return 2
	}
	if !acp.ValidLaunchName(*agent) {
		fmt.Printf("[acp][WARN] --agent %q 为未知启动配置（可选 opencode|omp|antigravity），已回退 opencode\n", *agent)
		*agent = "opencode"
	}
	opts := acp.Options{RequireModel: *requireModel, NativeModel: *nativeModel,
		Cwd: *cwd, Resume: *resume, Model: *model, Agent: *agent,
		Command: *command, AgentArgs: agentArgs,
		InitTimeout:   time.Duration(*initTimeout * float64(time.Second)),
		PromptTimeout: time.Duration(*promptTimeout * float64(time.Second)),
	}
	return acp.Run(opts)
}

// agyCLIMain Antigravity CLI 子命令：自动按 cwd 匹配 agy 本机已有 projectId，
// 并以 `agy --print` 模式执行，支持 --resume 复用历史会话。
func agyCLIMain(argv []string) int {
	fs := flag.NewFlagSet("agy-cli", flag.ContinueOnError)
	cwd := fs.String("cwd", "", "agy 工作目录（同时用于自动匹配 projectId）")
	resume := fs.String("resume", "", "复用既有 agy conversation_id（可选）")
	model := fs.String("model", "", "agy 使用的模型 id（可选）")
	project := fs.String("project", "", "显式覆盖 project id/name（留空时按 cwd 自动查找）")
	command := fs.String("command", "", "显式覆盖 agy 可执行程序（默认 agy）")
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *cwd == "" {
		fmt.Fprintln(os.Stderr, "[agy-cli] --cwd 必填")
		return 2
	}
	return agycli.Run(agycli.Options{
		Cwd:     *cwd,
		Resume:  *resume,
		Model:   *model,
		Project: *project,
		Command: *command,
	})
}

type agentArgsFlag []string

func (a *agentArgsFlag) String() string { return strings.Join(*a, " ") }
func (a *agentArgsFlag) Set(v string) error {
	*a = append(*a, strings.Fields(v)...)
	return nil
}

// ---------- 小工具 ----------

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func filepathDir(p string) string {
	if idx := strings.LastIndex(p, "/"); idx >= 0 {
		return p[:idx]
	}
	return "."
}

func mustListen(addr string) net.Listener {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("HTTP 监听失败 %s: %v", addr, err)
	}
	return listener
}

// needsLoopbackListener 判断显式地址是否已经包含本机回环访问。
func needsLoopbackListener(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "", "0.0.0.0", "::", "[::]", "localhost", "127.0.0.1", "::1":
		return false
	default:
		return true
	}
}

var (
	signalNotify            = func(sig chan os.Signal) { signalCaught(sig) }
	hookrunnerRun           = func(metaPath string) int { return realHookRunner(metaPath) }
	quotaguardCheckDispatch = func(agent string) (bool, string) { return realQuotaCheck(agent) }
	quotaguardRecordFailure = func(agent, output string) { realQuotaRecord(agent, output) }
)

var _ = exec.Command
var _ = syscall.SIGTERM
var _ = strconv.Itoa
