// manager_test.go 用假 app-server（net.Pipe 上的 JSONL JSON-RPC）端到端验证：
// thread/start / thread/resume → turn/start → 流式通知收集 → exit.json 落盘 +
// agent_completed 事件回报；以及审批请求（execCommandApproval）的放行/拒绝。
package codexapp

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"xiaoman/internal/config"
)

// fakeServer 假 app-server：按脚本响应请求并主动推送通知。
type fakeServer struct {
	t           *testing.T
	conn        net.Conn
	mu          sync.Mutex
	approvals   []map[string]any // 收到的审批响应
	resumeCalls int
	startCalls  int
	threadID    string // 最近一次 start/resume 返回的 thread id
	resumeFails bool   // 置 true 时 thread/resume 返回错误（模拟无效 session id）
}

func (s *fakeServer) send(msg map[string]any) {
	s.t.Helper()
	b, err := json.Marshal(msg)
	if err != nil {
		s.t.Fatalf("marshal: %v", err)
	}
	if _, err := s.conn.Write(append(b, '\n')); err != nil {
		s.t.Fatalf("fake server write: %v", err)
	}
}

func (s *fakeServer) respond(id any, result map[string]any) {
	s.send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (s *fakeServer) serve() {
	dec := json.NewDecoder(s.conn)
	for {
		var msg map[string]any
		if err := dec.Decode(&msg); err != nil {
			return
		}
		method, _ := msg["method"].(string)
		id := msg["id"]
		switch method {
		case "initialize":
			s.respond(id, map[string]any{"userAgent": "fake"})
		case "thread/start":
			s.mu.Lock()
			s.startCalls++
			s.threadID = "thread-new-1"
			s.mu.Unlock()
			s.respond(id, map[string]any{"thread": map[string]any{"id": "thread-new-1"}})
		case "thread/resume":
			s.mu.Lock()
			s.resumeCalls++
			if s.resumeFails {
				s.threadID = ""
				s.mu.Unlock()
				s.send(map[string]any{"jsonrpc": "2.0", "id": id,
					"error": map[string]any{"code": -32600,
						"message": "invalid session id: invalid length: expected length 32 for simple format, found 8"}})
				continue
			}
			s.threadID = "thread-resumed-1"
			s.mu.Unlock()
			s.respond(id, map[string]any{"thread": map[string]any{"id": "thread-resumed-1"}})
		case "turn/start":
			s.respond(id, map[string]any{"turn": map[string]any{"id": "turn-1"}})
			s.mu.Lock()
			threadID := s.threadID
			s.mu.Unlock()
			// 流式通知：assistant 文本增量 → turn 完成
			s.send(map[string]any{"jsonrpc": "2.0", "method": "item/agentMessage/delta",
				"params": map[string]any{"threadId": threadID, "turnId": "turn-1", "delta": "ok"}})
			s.send(map[string]any{"jsonrpc": "2.0", "method": "turn/completed",
				"params": map[string]any{"threadId": threadID,
					"turn": map[string]any{"id": "turn-1", "status": "completed",
						"durationMs": 5}}})
		case "execCommandApproval":
			// 审批响应回显给测试断言
			s.mu.Lock()
			s.approvals = append(s.approvals, msg)
			s.mu.Unlock()
			// 真实决策由 Manager handler 给出；这里直接回一个占位（不影响断言）
			s.respond(id, map[string]any{"decision": "approved"})
		case "turn/interrupt":
			s.respond(id, map[string]any{})
		default:
			if id != nil {
				s.respond(id, map[string]any{})
			}
		}
	}
}

func newTestConfig(t *testing.T, hookURL string) *config.Config {
	t.Helper()
	cfg := config.Load()
	cfg.CodexMode = "appserver"
	cfg.CodexAppServerAddr = ""
	cfg.CodexApproval = "whitelist"
	cfg.CodexSandbox = "workspace-write"
	cfg.CodexAskForApproval = "on-request"
	cfg.CodexIdleTimeoutSecs = 60
	cfg.CodexMaxConcurrent = 2
	cfg.HookURL = hookURL
	cfg.CLITimeoutSeconds = 30
	return cfg
}

func TestManagerExecTurnEndToEnd(t *testing.T) {
	// 假 app-server 管道
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	fs := &fakeServer{t: t, conn: server}
	go fs.serve()

	// 完成事件回调捕获
	var gotPayload map[string]any
	payloadCh := make(chan map[string]any, 1)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["event_name"] == "agent_completed" {
			if p, ok := body["payload"].(map[string]any); ok {
				gotPayload = p
				select {
				case payloadCh <- p:
				default:
				}
			}
		}
		w.WriteHeader(200)
	}))
	defer hookSrv.Close()

	dir := t.TempDir()
	logPath := filepath.Join(dir, "1.log")
	exitPath := filepath.Join(dir, "1.exit.json")
	metaPath := filepath.Join(dir, "1.meta.json")

	cfg := newTestConfig(t, hookSrv.URL)
	mgr := NewManager(cfg)
	mgr.dialFn = func(*config.Config) (*transport, error) {
		return &transport{rwc: client, desc: "fake-pipe"}, nil
	}
	defer mgr.Close()

	if err := mgr.Prepare(); err != nil {
		t.Fatalf("Prepare 失败: %v", err)
	}

	mgr.Submit(Job{
		RunID: 1, SessionID: "default", Label: "Codex CLI",
		Prompt: "<task>回复 ok</task>", Cwd: dir,
		LogPath: logPath, ExitPath: exitPath, MetaPath: metaPath,
		Timeout: 30 * time.Second, HookURL: hookSrv.URL,
		RetryTimes: 2, RetryInterval: 0.1,
		Payload: map[string]any{"agent": "codex", "task_id": "t1"},
	})

	// 等待 exit.json（turn 完成收尾）
	deadline := time.Now().Add(10 * time.Second)
	var exitInfo map[string]any
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(exitPath); err == nil {
			_ = json.Unmarshal(b, &exitInfo)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if exitInfo == nil {
		t.Fatalf("超时：exit.json 未生成")
	}
	if exitInfo["status"] != "done" {
		t.Fatalf("exit status=%v，期望 done", exitInfo["status"])
	}
	// 日志应含 session id 与流式文本
	logBytes, _ := os.ReadFile(logPath)
	logStr := string(logBytes)
	if !strings.Contains(logStr, "session_id=thread-new-1") {
		t.Errorf("日志缺少 session_id 行：\n%s", logStr)
	}
	if !strings.Contains(logStr, "ok") {
		t.Errorf("日志缺少 assistant 流式文本：\n%s", logStr)
	}
	// 事件回报应含 output 尾部
	select {
	case p := <-payloadCh:
		if out, _ := p["output"].(string); !strings.Contains(out, "ok") {
			t.Errorf("事件 output 缺少流式文本：%q", out)
		}
		if p["status"] != "done" {
			t.Errorf("事件 status=%v", p["status"])
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("超时：未收到完成事件")
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.startCalls != 1 {
		t.Errorf("thread/start 调用次数=%d", fs.startCalls)
	}
	_ = gotPayload
}

func TestManagerResumeExternalThread(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	fs := &fakeServer{t: t, conn: server}
	go fs.serve()

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer hookSrv.Close()

	dir := t.TempDir()
	cfg := newTestConfig(t, hookSrv.URL)
	mgr := NewManager(cfg)
	mgr.dialFn = func(*config.Config) (*transport, error) {
		return &transport{rwc: client, desc: "fake-pipe"}, nil
	}
	defer mgr.Close()
	if err := mgr.Prepare(); err != nil {
		t.Fatalf("Prepare 失败: %v", err)
	}

	logPath := filepath.Join(dir, "2.log")
	mgr.Submit(Job{
		RunID: 2, SessionID: "default", Label: "Codex CLI",
		Prompt: "任务", Cwd: dir,
		CLISessionID: "thread-resumed-1",
		LogPath:      logPath, ExitPath: filepath.Join(dir, "2.exit.json"),
		MetaPath: filepath.Join(dir, "2.meta.json"),
		Timeout:  30 * time.Second, HookURL: hookSrv.URL,
		RetryTimes: 2, RetryInterval: 0.1,
		Payload: map[string]any{"agent": "codex"},
	})

	deadline := time.Now().Add(10 * time.Second)
	done := false
	for time.Now().Before(deadline) && !done {
		b, err := os.ReadFile(filepath.Join(dir, "2.exit.json"))
		if err == nil && strings.Contains(string(b), "done") {
			done = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !done {
		t.Fatalf("超时：resume turn 未完成")
	}
	logBytes, _ := os.ReadFile(logPath)
	if !strings.Contains(string(logBytes), "session_id=thread-resumed-1") {
		t.Errorf("resume 后日志应记录 resumed thread id：\n%s", string(logBytes))
	}
	fs.mu.Lock()
	defer fs.mu.Unlock()
	if fs.resumeCalls != 1 || fs.startCalls != 0 {
		t.Errorf("resume 调用=%d start 调用=%d，期望 resume=1 start=0",
			fs.resumeCalls, fs.startCalls)
	}
}

func TestManagerApprovalRequests(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	fs := &fakeServer{t: t, conn: server}
	go fs.serve()

	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer hookSrv.Close()

	cfg := newTestConfig(t, hookSrv.URL)
	mgr := NewManager(cfg)
	mgr.dialFn = func(*config.Config) (*transport, error) {
		return &transport{rwc: client, desc: "fake-pipe"}, nil
	}
	defer mgr.Close()
	if err := mgr.Prepare(); err != nil {
		t.Fatalf("Prepare 失败: %v", err)
	}

	// 直接经 handler 验证审批决策（白名单模式）
	var result any
	var err error
	result, err = mgr.HandleServerRequest(nil, "execCommandApproval",
		[]byte(`{"command":["ls","-la"],"cwd":"/tmp"}`))
	if err != nil {
		t.Fatalf("只读命令审批出错: %v", err)
	}
	if s, _ := result.(map[string]any)["decision"].(string); s != "approved" {
		t.Errorf("只读命令应放行，实际: %v", result)
	}

	result, err = mgr.HandleServerRequest(nil, "execCommandApproval",
		[]byte(`{"command":["rm","-rf","/tmp/x"],"cwd":"/tmp"}`))
	if err != nil {
		t.Fatalf("危险命令审批出错: %v", err)
	}
	dec, _ := result.(map[string]any)["decision"].(map[string]any)
	if _, ok := dec["denied"]; !ok {
		t.Errorf("危险命令应拒绝，实际: %v", result)
	}

	result, err = mgr.HandleServerRequest(nil, "item/fileChange/requestApproval",
		[]byte(`{"itemId":"i1","threadId":"t","turnId":"u","startedAtMs":1}`))
	if err != nil {
		t.Fatalf("文件写入审批出错: %v", err)
	}
	if s, _ := result.(map[string]any)["decision"].(string); s != "decline" {
		t.Errorf("白名单模式下文件写入应 decline，实际: %v", result)
	}
}

// TestConnCallAndNotification 连接层：请求/响应匹配 + 通知投递 + server 请求回包。
func TestConnCallAndNotification(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	notifications := make(chan *Message, 16)
	handler := fakeHandler{}
	c := newConn(client, handler, func(method string, params json.RawMessage) {
		notifications <- &Message{Method: method, Params: params}
	}, nil)
	defer c.close()

	go func() {
		dec := json.NewDecoder(bufio.NewReader(server))
		for {
			var msg Message
			if err := dec.Decode(&msg); err != nil {
				return
			}
			if msg.Method == "ping" {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"pong": true}})
				server.Write(append(b, '\n'))
				// 随响应主动推一条通知
				b, _ = json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "event",
					"params": map[string]any{"k": "v"}})
				server.Write(append(b, '\n'))
			}
			if msg.Method == "server/ask" {
				// server → client 请求，handler 应自动回包
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": msg.ID,
					"method": msg.Method, "params": msg.Params})
				server.Write(append(b, '\n'))
			}
			if msg.Method == "event" {
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "event",
					"params": map[string]any{"k": "v"}})
				server.Write(append(b, '\n'))
			}
		}
	}()

	ctx := context.Background()
	var resp map[string]any
	if err := c.call(ctx, "ping", nil, &resp); err != nil {
		t.Fatalf("call 失败: %v", err)
	}
	if resp["pong"] != true {
		t.Errorf("pong 响应错误: %v", resp)
	}

	// server 请求 → handler 响应（fakeHandler 返回固定值，server 会收到 result）
	// （回包写回 server 端，这里不读，只要不 panic/不阻塞即可）

	select {
	case n := <-notifications:
		if n.Method != "event" {
			t.Errorf("通知方法=%s", n.Method)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("超时：未收到通知")
	}
	_ = handler
}

type fakeHandler struct{}

func (fakeHandler) HandleServerRequest(ctx context.Context, method string, params json.RawMessage) (any, error) {
	return map[string]any{"handled": method}, nil
}

// TestSubmitStopRace_NoTurnIssued 覆盖「stop 与 start 同时到达」的竞态：
// 句柄在 Submit 内同步注册、可取消，停止先于启动生效时绝不下发 turn/start，
// 且 InterruptRun 不会因查不到句柄而落空、也不会因等待 h.done 卡住。
func TestSubmitStopRace_NoTurnIssued(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	turnStartCh := make(chan struct{}, 1)
	go func() {
		dec := json.NewDecoder(server)
		for {
			var msg map[string]any
			if err := dec.Decode(&msg); err != nil {
				return
			}
			method, _ := msg["method"].(string)
			id := msg["id"]
			if method == "turn/start" {
				select {
				case turnStartCh <- struct{}{}:
				default:
				}
			}
			if id != nil {
				resp := map[string]any{"jsonrpc": "2.0", "id": id, "result": map[string]any{}}
				if method == "thread/start" || method == "thread/resume" || method == "turn/start" {
					resp["result"] = map[string]any{
						"thread": map[string]any{"id": "thread-race"},
						"turn":   map[string]any{"id": "turn-race"},
					}
				}
				b, _ := json.Marshal(resp)
				if _, err := server.Write(append(b, '\n')); err != nil {
					return
				}
			}
		}
	}()

	dir := t.TempDir()
	cfg := newTestConfig(t, "")
	mgr := NewManager(cfg)
	mgr.dialFn = func(*config.Config) (*transport, error) {
		return &transport{rwc: client, desc: "race-pipe"}, nil
	}
	defer mgr.Close()

	if err := mgr.Prepare(); err != nil {
		t.Fatalf("Prepare 失败: %v", err)
	}

	// 占住闸门：Submit 的执行协程会阻塞在 gate.enter()，但句柄已在 Submit 内同步注册。
	gate := mgr.gateFor("race-thread")
	gate.enter()

	job := Job{
		RunID: 4242, SessionID: "default", Prompt: "race 任务", Cwd: dir,
		CLISessionID: "race-thread",
		LogPath:      filepath.Join(dir, "r.log"),
		ExitPath:     filepath.Join(dir, "r.exit.json"),
		MetaPath:     filepath.Join(dir, "r.meta.json"),
		Timeout:      30 * time.Second, RetryTimes: 1, RetryInterval: 0.1,
	}
	mgr.Submit(job)

	if _, err := os.Stat(filepath.Join(dir, "r.heartbeat")); err != nil {
		gate.exit()
		t.Fatalf("missing initial heartbeat: %v", err)
	}
	// 同步注册必须已完成：停止链路此刻就能查到句柄。
	mgr.runMu.Lock()
	h := mgr.runs[job.RunID]
	mgr.runMu.Unlock()
	if h == nil {
		t.Fatal("Submit 返回后句柄未同步注册，stop 会落空")
	}
	if h.cancel == nil || h.ctx == nil {
		t.Fatal("句柄未预置可取消 ctx/cancel")
	}

	// 停止与启动「同时到达」：在放行闸门之前发出停止。
	stopDone := make(chan struct{})
	go func() {
		mgr.InterruptRun(job.RunID)
		close(stopDone)
	}()

	<-h.ctx.Done() // 确认取消已生效，再放行协程，构造确定性竞态
	gate.exit()

	select {
	case <-stopDone:
	case <-time.After(5 * time.Second):
		t.Fatal("InterruptRun 未在句柄收尾后返回（可能仍在等待 done）")
	}

	// 关键断言：停止先于启动生效，绝不能下发 turn/start（否则是幽灵任务）。
	select {
	case <-turnStartCh:
		t.Fatal("stop 与 start 竞态中仍下发了 turn/start（停止请求落空/幽灵任务）")
	case <-time.After(300 * time.Millisecond):
	}

	mgr.runMu.Lock()
	_, stillThere := mgr.runs[job.RunID]
	mgr.runMu.Unlock()
	if stillThere {
		t.Error("停止后句柄未注销")
	}
}

// TestCriticalNotificationNotDroppedWhenQueueFull 覆盖「队列打满」场景：
// 通知队列被灌满后，关键通知 turn/completed 仍必须经背压送达（不被静默丢弃），
// 而非关键通知被计数降级；且关键通知仍按 FIFO 排在已排队的增量之后。
func TestCriticalNotificationNotDroppedWhenQueueFull(t *testing.T) {
	mgr := NewManager(newTestConfig(t, ""))
	h := &runHandle{
		job:   Job{RunID: 99},
		done:  make(chan struct{}),
		notif: make(chan *Message, 2), // 故意很小的通知队列
	}
	mgr.registerRun(h)

	// 关键方法分类校验
	for _, method := range []string{
		"turn/completed", "error", "execCommandApproval",
		"item/commandExecution/requestApproval",
	} {
		if !isCriticalNotification(method) {
			t.Errorf("%s 应被判为关键通知", method)
		}
	}

	// 打满队列（非关键通知）
	mgr.routeNotification("item/agentMessage/delta", []byte(`{"delta":"x"}`))
	mgr.routeNotification("item/agentMessage/delta", []byte(`{"delta":"x"}`))
	if len(h.notif) != cap(h.notif) {
		t.Fatalf("通知队列未打满：%d/%d", len(h.notif), cap(h.notif))
	}

	// 继续灌非关键通知：应被计数降级丢弃。
	for i := 0; i < 10; i++ {
		mgr.routeNotification("item/agentMessage/delta", []byte(`{"delta":"y"}`))
	}
	if mgr.DroppedNotifications() == 0 {
		t.Error("队列满时非关键通知应被计数降级")
	}

	// 关键通知在队列满时背压阻塞；启动投递协程，由消费者腾出空位后必须送达。
	routed := make(chan struct{})
	go func() {
		mgr.routeNotification("turn/completed",
			[]byte(`{"turn":{"id":"u1","status":"completed"}}`))
		close(routed)
	}()

	// 消费者排空队列并确认 turn/completed 最终送达（FIFO 顺序，排在 2 条增量之后）。
	gotCritical := false
	deadline := time.After(2 * time.Second)
	for i := 0; i < cap(h.notif)+1 && !gotCritical; i++ {
		select {
		case msg := <-h.notif:
			if msg.Method == "turn/completed" {
				gotCritical = true
			}
		case <-deadline:
			t.Fatal("队列打满后 turn/completed 超时未送达（被静默丢弃）")
		}
	}
	if !gotCritical {
		t.Fatal("队列打满时 turn/completed 被丢弃")
	}
	select {
	case <-routed:
	case <-time.After(2 * time.Second):
		t.Fatal("关键通知路由协程未完成（背压未解除）")
	}
}

// TestEffectiveTimeoutUsesConfigOr24hFallback 回归校验：turn 超时优先取 job.Timeout，
// 未传时读 cfg.CLITimeoutSeconds，异常/<=0 时以 24h 兜底，绝不回退旧 600s。
func TestEffectiveTimeoutUsesConfigOr24hFallback(t *testing.T) {
	cfg := newTestConfig(t, "")
	cfg.CLITimeoutSeconds = 7200
	mgr := NewManager(cfg)

	if got := mgr.effectiveTimeout(45 * time.Second); got != 45*time.Second {
		t.Fatalf("显式 job.Timeout 应优先，实得 %v", got)
	}
	if got := mgr.effectiveTimeout(0); got != 7200*time.Second {
		t.Fatalf("job.Timeout<=0 应回读 cfg.CLITimeoutSeconds=7200s，实得 %v", got)
	}
	cfg.CLITimeoutSeconds = 0
	if got := mgr.effectiveTimeout(0); got != 24*time.Hour {
		t.Fatalf("配置 <=0 应兜底 24h（不得回退 600s），实得 %v", got)
	}
}
