// manager.go app-server 生命周期管理：
//   - 单实例复用：整个调度进程共享一条 app-server 连接（惰性建立 + initialize 握手）；
//   - 空闲回收：无在跑 turn 且空闲超过 AGENT_HUB_CODEX_IDLE_TIMEOUT（默认 1800s）→
//     断开/回收子进程，下次任务按需重连；
//   - 崩溃自动重启：连接死亡（子进程退出/socket 断开）后下次使用前自动重建；
//   - 并发排队：同一 thread 串行（threadGate），不同 thread 并行（信号量上限
//     AGENT_HUB_CODEX_MAX_CONCURRENT，默认 4）；
//   - 不留僵尸：子进程 Setpgid + Wait 收尸 + Pdeathsig，空闲回收与进程退出均会终止。
package codexapp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"xiaoman/internal/config"
)

func logf(format string, args ...any) {
	fmt.Printf("[codex-appserver] "+format+"\n", args...)
}

// notifQueueSize 通知队列容量：满时对非关键通知计数降级、对关键通知背压阻塞。
const notifQueueSize = 1024

// Job 一次 app-server turn 执行请求（由 cliagent 派发层构造）。
type Job struct {
	RunID         int64
	SessionID     string // 调度会话 id（完成事件回报用）
	Label         string
	Prompt        string // ComposePrompt 后的完整任务 prompt
	Cwd           string
	CLISessionID  string // 复用的 thread id（外部 rollout uuid）；空=新建 thread
	LogPath       string
	ExitPath      string
	MetaPath      string
	Timeout       time.Duration
	HookURL       string
	RetryTimes    int
	RetryInterval float64
	Payload       map[string]any // 完成事件载荷基础字段（对应 meta.payload）
}

// runHandle 一个在跑 turn 的句柄。
// ctx/cancel/done/notif 全部在 Submit 中「同步构造完成后」才注册到 runs 表，
// 保证停止链路随时能取到一个已可取消的句柄，不存在注册空窗（也不会 nil cancel）。
type runHandle struct {
	job        Job
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	once       sync.Once
	notif      chan *Message // 通知队列（FIFO）：满时非关键降级、关键背压
	threadID   string        // 解析完成后回填（经 runMu 保护）
	logFile    *os.File      // 经 runMu 保护
	stopReason atomic.Value  // *string：stopNone | stopByUser | stopByTimer

	// requestedThreadID / resumeFallback 仅在 execTurn→finalize 同一 goroutine
	// 读写：记录调用方请求续接的原始 thread id，以及 thread/resume 失败回退
	// 新建 thread 的原因（收尾时在输出尾部显著告警，避免"看似续接实则新建"）。
	requestedThreadID string
	resumeFallback    string
}

func (h *runHandle) finish() {
	h.once.Do(func() { close(h.done) })
}

// Manager app-server 单例管理器。
type Manager struct {
	cfg    *config.Config
	policy *Policy

	mu       sync.Mutex
	conn     *conn
	tr       *transport
	lastUsed time.Time
	closed   bool

	// dialFn 连接工厂（测试可注入；nil 时用默认 dialTransport）
	dialFn func(cfg *config.Config) (*transport, error)

	runMu sync.Mutex
	runs  map[int64]*runHandle

	threadMu    sync.Mutex
	threadGates map[string]*threadGate

	sem       chan struct{}
	reaperCap sync.Once

	// 审批记录（最近 50 条，供诊断/上报）
	approvalsMu     sync.Mutex
	recentApprovals []string

	// droppedNotif 常规通知队列满时累计降级丢弃数（诊断用）。
	droppedNotif atomic.Int64
}

// threadGate 同一 thread 的串行闸门。
type threadGate struct {
	mu sync.Mutex
}

func (g *threadGate) enter() { g.mu.Lock() }
func (g *threadGate) exit()  { g.mu.Unlock() }

// NewManager 构造管理器（进程内单例，由 cliagent.Engine 持有）。
func NewManager(cfg *config.Config) *Manager {
	maxC := cfg.CodexMaxConcurrent
	if maxC <= 0 {
		maxC = 4
	}
	return &Manager{
		cfg:         cfg,
		policy:      &Policy{Mode: cfg.CodexApproval, Whitelist: cfg.CodexApprovalWhitelist},
		runs:        map[int64]*runHandle{},
		threadGates: map[string]*threadGate{},
		sem:         make(chan struct{}, maxC),
	}
}

// Prepare 确保连接与 initialize 握手就绪；失败时调用方回退 exec 路径。
func (m *Manager) Prepare() error {
	_, err := m.getConn()
	return err
}

func (m *Manager) gateFor(threadID string) *threadGate {
	key := threadID
	if key == "" {
		key = "__new__" // 新建 thread 也串行化，避免同刻多次 thread/start 抢占
	}
	m.threadMu.Lock()
	defer m.threadMu.Unlock()
	g, ok := m.threadGates[key]
	if !ok {
		g = &threadGate{}
		m.threadGates[key] = g
	}
	return g
}

// newRunHandle 同步构造「已可取消」的 turn 句柄并立即注册到 runs 表。
// 关键：注册必须在任何「标记 running / 真正下发 turn」之前完成，且 cancel 必须在
// 注册前就绪——否则 stop 与 start 同时到达时，停止请求查不到句柄而落空，任务随后
// 照样启动（且对 nil cancel 调用会 panic）。
func (m *Manager) newRunHandle(job Job) *runHandle {
	ctx, cancel := context.WithCancel(context.Background())
	h := &runHandle{
		job:    job,
		ctx:    ctx,
		cancel: cancel,
		done:   make(chan struct{}),
		notif:  make(chan *Message, notifQueueSize),
	}
	m.registerRun(h)
	return h
}

// abortBeforeStart 停止先于启动（或在等待闸门/信号量期间）到达：不下发 turn，
// 立即收尾，使 InterruptRun 等待的 h.done 及时关闭、交给停止链路收尾。
func (m *Manager) abortBeforeStart(h *runHandle) {
	h.setStopReason(stopByUser)
	logf("run#%d 启动前已收到停止请求，跳过 turn 下发", h.job.RunID)
	h.finish()
	m.unregisterRun(h)
}

// Submit 提交一个 turn（异步执行；同一 thread 串行、不同 thread 受全局并行上限约束）。
// 调用前应先 Prepare() 成功（否则会在执行协程里按失败收尾）。
// 句柄在此同步构造并注册：停止链路随后总能找到它并取消其 ctx（修复竞态 A）。
func (m *Manager) Submit(job Job) {
	h := m.newRunHandle(job) // 同步：注册「可取消句柄」，先于任何下发
	gate := m.gateFor(job.CLISessionID)
	go func() {
		// 停止先于启动到达：不占用闸门/信号量，直接收尾
		if h.ctx.Err() != nil {
			m.abortBeforeStart(h)
			return
		}
		gate.enter()
		defer gate.exit()
		// 等待闸门期间停止到达：已终止则中止且不发起 turn
		if h.ctx.Err() != nil {
			m.abortBeforeStart(h)
			return
		}
		select {
		case m.sem <- struct{}{}:
		case <-h.ctx.Done():
			m.abortBeforeStart(h)
			return
		}
		defer func() { <-m.sem }()
		m.execTurn(h)
	}()
}

// InterruptRun 请求中断某 run 的 turn（用户停止链路）。阻塞至 turn 协程收尾（有界等待）。
func (m *Manager) InterruptRun(runID int64) {
	m.runMu.Lock()
	h := m.runs[runID]
	m.runMu.Unlock()
	if h == nil {
		return
	}
	h.cancel()
	select {
	case <-h.done:
	case <-time.After(30 * time.Second):
		logf("run#%d 中断等待超时（turn 协程尚未退出）", runID)
	}
}

// Close 关闭管理器：中断全部在跑 turn 并回收连接/子进程。进程退出前调用（best-effort）。
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	c := m.conn
	tr := m.tr
	m.conn = nil
	m.tr = nil
	m.mu.Unlock()
	m.runMu.Lock()
	for _, h := range m.runs {
		h.cancel()
	}
	m.runMu.Unlock()
	if c != nil {
		_ = c.close()
	}
	if tr != nil && tr.kill != nil {
		tr.kill()
	}
}

// getConn 取可用连接；失效则重建并完成 initialize 握手。
func (m *Manager) getConn() (*conn, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil, errors.New("codex app-server 管理器已关闭")
	}
	if m.conn != nil && m.conn.alive() {
		m.lastUsed = time.Now()
		return m.conn, nil
	}
	if m.conn != nil {
		// 旧连接已死：回收子进程后重建（崩溃自动重启）
		logf("检测到 app-server 连接失效（%v），重建连接", m.conn.deathErr())
		if m.tr != nil && m.tr.kill != nil {
			m.tr.kill()
		}
		m.conn = nil
		m.tr = nil
	}
	dial := m.dialFn
	if dial == nil {
		dial = dialTransport
	}
	tr, err := dial(m.cfg)
	if err != nil {
		return nil, err
	}
	c := newConn(tr.rwc, m, m.routeNotification, nil)
	initCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var initResp map[string]any
	err = c.call(initCtx, "initialize", map[string]any{
		"clientInfo": map[string]any{
			"name": "xiaoman-agent-hub", "title": "小满调度员", "version": "1.0.0",
		},
		"capabilities": map[string]any{},
	}, &initResp)
	if err != nil {
		_ = c.close()
		if tr.kill != nil {
			tr.kill()
		}
		return nil, fmt.Errorf("app-server initialize 握手失败: %w", err)
	}
	_ = c.notify("initialized", map[string]any{})
	m.conn = c
	m.tr = tr
	m.lastUsed = time.Now()
	m.reaperCap.Do(func() { go m.idleReaper() })
	logf("app-server 已连接（%s），initialize 完成", tr.desc)
	return c, nil
}

// transportDesc 当前连接描述（日志用）。
func (m *Manager) transportDesc() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.tr != nil {
		return m.tr.desc
	}
	return "unknown"
}

// idleReaper 空闲回收：无在跑 turn 且空闲超时 → 断开连接/回收子进程。
func (m *Manager) idleReaper() {
	idle := time.Duration(m.cfg.CodexIdleTimeoutSecs * float64(time.Second))
	if idle <= 0 {
		idle = 30 * time.Minute
	}
	t := time.NewTicker(60 * time.Second)
	defer t.Stop()
	for range t.C {
		m.mu.Lock()
		if m.closed || m.conn == nil {
			m.mu.Unlock()
			if m.closed {
				return
			}
			continue
		}
		if time.Since(m.lastUsed) > idle {
			m.runMu.Lock()
			busy := len(m.runs)
			m.runMu.Unlock()
			if busy > 0 {
				m.mu.Unlock()
				continue
			}
			logf("app-server 空闲超过 %s，回收连接（下次任务按需重连）", idle)
			_ = m.conn.close()
			if m.tr != nil && m.tr.kill != nil {
				m.tr.kill()
			}
			m.conn = nil
			m.tr = nil
		}
		m.mu.Unlock()
	}
}

// ---------- 通知路由 ----------

// isCriticalNotification 判断是否为「绝不静默丢弃」的关键通知。
// 关键 = turn 终态 / 错误 / 审批请求类：一旦丢失会导致 turn 永不收尾或审批无人应答。
func isCriticalNotification(method string) bool {
	switch method {
	case "turn/completed", "turn/aborted", "turn/failed", "error":
		return true
	}
	if strings.HasSuffix(method, "requestApproval") ||
		strings.HasPrefix(method, "execCommandApproval") ||
		strings.HasPrefix(method, "applyPatchApproval") {
		return true
	}
	return false
}

// DroppedNotifications 返回累计被降级丢弃的非关键通知数（诊断用）。
func (m *Manager) DroppedNotifications() int64 { return m.droppedNotif.Load() }

// routeNotification 分发流式通知。
// 做法（对应验收 B）：所有通知共用同一 FIFO 队列以保持顺序（流式增量必须排在
// turn/completed 之前被处理）。队列满时区分类型：
//   - 关键通知（turn/completed、error、审批请求）：背压阻塞（受 h.done 兜底），
//     绝不静默丢弃——否则会丢掉 turn/completed 导致 turn 永不收尾；
//   - 非关键高频通知（delta 等）：计数降级丢弃（日志侧已有落盘增量）。
//
// 理由：独立通道会破坏与流式增量的先后顺序（实测会丢 assistant 文本），故采用
// 「队列满时对关键事件背压阻塞」这一任务允许的做法；关键事件每 turn 极少，
// 背压只在极端积压时短暂作用于读取协程，且由 h.done 保证不死等。
func (m *Manager) routeNotification(method string, params json.RawMessage) {
	m.runMu.Lock()
	handles := make([]*runHandle, 0, len(m.runs))
	for _, h := range m.runs {
		handles = append(handles, h)
	}
	m.runMu.Unlock()
	if len(handles) == 0 {
		return
	}
	// 浅拷贝 params 到独立 Message，避免底层缓冲复用问题
	msg := &Message{Method: method, Params: append(json.RawMessage(nil), params...)}
	critical := isCriticalNotification(method)
	for _, h := range handles {
		if critical {
			// 关键通知：队列满则背压阻塞，绝不静默丢弃；h.done 兜底避免 run 已结束
			// 时仍阻塞连接读取协程。
			select {
			case h.notif <- msg:
			case <-h.done:
			}
			continue
		}
		select {
		case h.notif <- msg:
		default:
			// 非关键通知积压：计数降级丢弃（日志侧已有落盘增量）。
			if n := m.droppedNotif.Add(1); n == 1 || n%1000 == 0 {
				logf("非关键通知队列已满，累计降级丢弃 %d 条（关键通知不受影响）", n)
			}
		}
	}
}

func (m *Manager) registerRun(h *runHandle) {
	m.runMu.Lock()
	m.runs[h.job.RunID] = h
	m.runMu.Unlock()
}

func (m *Manager) unregisterRun(h *runHandle) {
	m.runMu.Lock()
	delete(m.runs, h.job.RunID)
	m.runMu.Unlock()
}

// setRunThread / setRunLog 经 runMu 写入 run 标识，与读取方（runLogByThread /
// approvalLogWriter）保持一致，避免并发下的数据竞争。
func (m *Manager) setRunThread(h *runHandle, id string) {
	m.runMu.Lock()
	h.threadID = id
	m.runMu.Unlock()
}

func (m *Manager) setRunLog(h *runHandle, f *os.File) {
	m.runMu.Lock()
	h.logFile = f
	m.runMu.Unlock()
}

// runLogByThread 按 thread id 找到对应 run 的日志（审批请求带 threadId 时定向写入）。
func (m *Manager) runLogByThread(threadID string) io.Writer {
	if threadID == "" {
		return nil
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	for _, h := range m.runs {
		if h.threadID == threadID && h.logFile != nil {
			return h.logFile
		}
	}
	return nil
}

// approvalLogWriter 审批日志落点（修复 D）：把 run/线程标识绑定到具体请求上下文。
//   - 带 thread 标识：定向写对应 run 的日志（命中才写，未命中返回 nil，不猜）；
//   - 无标识：仅在「恰好一个活动 run」时写入，否则返回 nil——并发多 run 时绝不
//     任取一个，避免日志串到别的 run。
func (m *Manager) approvalLogWriter(threadID string) io.Writer {
	if threadID != "" {
		return m.runLogByThread(threadID)
	}
	m.runMu.Lock()
	defer m.runMu.Unlock()
	if len(m.runs) != 1 {
		return nil
	}
	for _, h := range m.runs {
		return h.logFile
	}
	return nil
}

// RecentApprovals 返回最近审批决策记录（诊断接口可选用）。
func (m *Manager) RecentApprovals() []string {
	m.approvalsMu.Lock()
	defer m.approvalsMu.Unlock()
	out := make([]string, len(m.recentApprovals))
	copy(out, m.recentApprovals)
	return out
}

// stopRequested stop.json 是否存在（用户停止链路写入）。
func stopRequested(metaPath string) bool {
	if metaPath == "" {
		return false
	}
	_, err := os.Stat(cliprocArtifact(metaPath, "stop.json"))
	return err == nil
}

// touchHeartbeat 心跳文件 touch（对账信号，与 hook-runner 约定一致）。
func touchHeartbeat(metaPath string) {
	if metaPath == "" {
		return
	}
	p := cliprocArtifact(metaPath, "heartbeat")
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_ = f.Close()
		}
	}
}

// cliprocArtifact 与 internal/cliproc.Artifact 同规则（避免反向依赖）。
func cliprocArtifact(metaPath, name string) string {
	base := metaPath
	if idx := len(base) - len(".meta.json"); idx > 0 && base[idx:] == ".meta.json" {
		base = base[:idx]
	}
	return base + "." + name
}

// idStr 从通知参数里取 threadId / turnId / conversationId。
func idsFromParams(params json.RawMessage) (threadID, turnID string) {
	if len(params) == 0 {
		return "", ""
	}
	var p struct {
		ThreadID       string `json:"threadId"`
		TurnID         string `json:"turnId"`
		ConversationID string `json:"conversationId"`
	}
	if json.Unmarshal(params, &p) != nil {
		return "", ""
	}
	if p.ThreadID == "" {
		p.ThreadID = p.ConversationID
	}
	return p.ThreadID, p.TurnID
}

func rawMessageString(b json.RawMessage) string {
	if len(b) == 0 {
		return ""
	}
	s, _ := strconv.Unquote(string(b))
	return s
}
