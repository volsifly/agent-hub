// turn.go 一次 app-server turn 的执行：thread 解析（resume/start）→ turn/start →
// 流式通知收集（assistant 文本、plan、命令输出、item 生命周期）→ 收尾（exit.json +
// agent_completed 事件回报，与 hook-runner 载荷形状一致，台账链路零改动）。
package codexapp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"xiaoman/internal/hookrunner"
)

// stopReason 停止/超时标记（watcher 设置）。
const (
	stopNone    = ""
	stopByUser  = "stop"
	stopByTimer = "timeout"
)

// setStopReason watcher 写入停止原因。
func (h *runHandle) setStopReason(reason string) {
	r := reason
	h.stopReason.Store(&r)
}

func (h *runHandle) getStopReason() string {
	if v, ok := h.stopReason.Load().(*string); ok && v != nil {
		return *v
	}
	return stopNone
}

// turnOutcome turn 收集结果。
type turnOutcome struct {
	status   string // done | failed | timeout | stopped
	exitCode *int64
	errMsg   string
	duration time.Duration
}

func int64Ptr(v int64) *int64 { return &v }

// defaultTurnTimeoutSecs 调用方与配置均未给出正超时时的 24h 兜底，与 CLI/ACP 默认一致。
const defaultTurnTimeoutSecs = 86400

// effectiveTimeout 解析单次 turn 的实际超时：优先 job.Timeout，其次 cfg.CLITimeoutSeconds，
// 最终 24h 兜底（绝不回退旧 600s）。
func (m *Manager) effectiveTimeout(jobTimeout time.Duration) time.Duration {
	if jobTimeout > 0 {
		return jobTimeout
	}
	secs := 0
	if m != nil && m.cfg != nil {
		secs = m.cfg.CLITimeoutSeconds
	}
	if secs <= 0 {
		secs = defaultTurnTimeoutSecs
	}
	return time.Duration(secs) * time.Second
}

// execTurn 执行一个 turn（在独立 goroutine 中运行，Submit 调用）。
// 句柄 h 由 Submit 同步构造并注册，ctx 已可取消；此处只负责「下发 turn 之前再
// 确认一次未终止」，以及后续流式收集与收尾。
func (m *Manager) execTurn(h *runHandle) {
	defer m.unregisterRun(h)
	defer h.finish()
	job := h.job

	// 启动路径在发现已终止时中止且不发起 turn（stop 与 start 同时到达的兜底 A）。
	if h.ctx.Err() != nil {
		h.setStopReason(stopByUser)
		logf("run#%d 连接前已收到停止请求，跳过 turn 下发", job.RunID)
		return
	}

	started := time.Now()
	logFile, err := os.OpenFile(job.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		m.finalize(h, "failed", nil, "打开日志文件失败: "+err.Error(), 0)
		return
	}
	m.setRunLog(h, logFile)
	defer logFile.Close()

	ctx := h.ctx
	defer h.cancel()

	// 心跳 + 停止/超时监视（与 hook-runner 的心跳/超时语义对齐）
	// 超时统一以调度侧配置为准（CLI_TIMEOUT_SECONDS / settings.json，默认 24h）。
	// 调用方未带超时（<=0）时回读同一配置；配置异常（<=0）再用 24h 兜底，
	// 绝不回退到旧的 600s，避免绕开配置砍断长任务。
	// 回写 h.job.Timeout，确保超时收尾文案（turn.go:251/403）打印真实生效时长而非 0s。
	timeout := m.effectiveTimeout(job.Timeout)
	h.job.Timeout = timeout
	deadline := started.Add(timeout)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				touchHeartbeat(job.MetaPath)
				if stopRequested(job.MetaPath) {
					h.setStopReason(stopByUser)
					logf("run#%d 检测到 stop.json，中断 turn", job.RunID)
					h.cancel()
					return
				}
				if time.Now().After(deadline) {
					h.setStopReason(stopByTimer)
					logf("run#%d turn 超时（%s），中断", job.RunID, timeout)
					h.cancel()
					return
				}
			}
		}
	}()

	c, err := m.getConn()
	if err != nil {
		m.finalize(h, "failed", nil, "app-server 连接失败: "+err.Error(), time.Since(started))
		return
	}

	// 1) thread 解析：resume（外部 rollout uuid）或 start（新建）
	threadID := job.CLISessionID
	h.requestedThreadID = threadID
	if threadID != "" {
		logf("run#%d thread/resume %s（cwd=%s，transport=%s）", job.RunID, threadID,
			job.Cwd, m.transportDesc())
		var rr struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		rerr := c.call(ctx, "thread/resume", m.threadParams(job, threadID), &rr)
		if rerr != nil {
			h.resumeFallback = fmt.Sprintf("thread/resume %s 失败: %v", threadID, rerr)
			fmt.Fprintf(logFile, "[codex-appserver] thread/resume %s 失败: %v，回退新建 thread\n",
				threadID, rerr)
			logf("run#%d thread/resume %s 失败: %v，回退新建", job.RunID, threadID, rerr)
			threadID = ""
		} else if rr.Thread.ID != "" {
			threadID = rr.Thread.ID
		}
	}
	if threadID == "" {
		var sr struct {
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if serr := c.call(ctx, "thread/start", m.threadParams(job, ""), &sr); serr != nil {
			if ctx.Err() != nil {
				<-watchDone
				m.finalizeStop(h)
				return
			}
			m.finalize(h, "failed", nil, "thread/start 失败: "+serr.Error(), time.Since(started))
			return
		}
		threadID = sr.Thread.ID
	}
	m.setRunThread(h, threadID)
	h.job.CLISessionID = threadID // 源头回填实际 thread id：完成事件/exit.json 均携带
	fmt.Fprintf(logFile, "[codex-appserver] thread=%s cwd=%s transport=%s mode=appserver\n",
		threadID, job.Cwd, m.transportDesc())
	fmt.Fprintf(logFile, "session_id=%s\n", threadID)
	logf("run#%d thread=%s（resume=%v）transport=%s", job.RunID, threadID,
		job.CLISessionID != "", m.transportDesc())

	// 2) turn/start
	var tur struct {
		Turn struct {
			ID string `json:"id"`
		} `json:"turn"`
	}
	terr := c.call(ctx, "turn/start", map[string]any{
		"threadId": threadID,
		"input":    []map[string]any{{"type": "text", "text": job.Prompt}},
	}, &tur)
	if terr != nil {
		if ctx.Err() != nil {
			<-watchDone
			m.finalizeStop(h)
			return
		}
		m.finalize(h, "failed", nil, "turn/start 失败: "+terr.Error(), time.Since(started))
		return
	}
	turnID := tur.Turn.ID

	// 3) 流式收集直到 turn/completed / 停止 / 超时 / 连接中断
	outcome := m.collectTurn(ctx, c, h, threadID, turnID, logFile, started)
	h.cancel() // 正常完成也要让 watcher 退出（否则要等到超时 deadline）
	<-watchDone
	switch outcome.status {
	case "stopped":
		// 用户停止：不写退出标记、不回报（停止链路自己收尾），与 hook-runner 语义一致
		logf("run#%d turn 已被用户停止，交由停止链路收尾", job.RunID)
		return
	default:
		m.finalize(h, outcome.status, outcome.exitCode, outcome.errMsg, outcome.duration)
	}
}

// threadParams thread/start 与 thread/resume 的公共参数。
func (m *Manager) threadParams(job Job, threadID string) map[string]any {
	params := map[string]any{
		"cwd":            job.Cwd,
		"approvalPolicy": m.cfg.CodexAskForApproval,
		"sandbox":        m.cfg.CodexSandbox,
	}
	if threadID != "" {
		params["threadId"] = threadID
	}
	return params
}

// collectTurn 通知收集主循环。
// 所有通知共用同一 FIFO 队列 h.notif（保持流式增量先于 turn/completed 的顺序）；
// 关键通知由 routeNotification 在队列满时背压保证不丢，故此处按到达顺序处理即可。
func (m *Manager) collectTurn(ctx context.Context, c *conn, h *runHandle,
	threadID, turnID string, logFile *os.File, started time.Time) turnOutcome {
	var text strings.Builder
	interruptSent := false
	sendInterrupt := func() {
		if interruptSent || turnID == "" {
			return
		}
		interruptSent = true
		ictx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.call(ictx, "turn/interrupt", map[string]any{
			"threadId": threadID, "turnId": turnID}, nil)
	}

	for {
		select {
		case <-ctx.Done():
			sendInterrupt()
			// 等待短暂的 turn/completed（被中断的 turn 也会推完成通知）
			drain := time.After(5 * time.Second)
			for wait := true; wait; {
				select {
				case msg := <-h.notif:
					if msg.Method == "turn/completed" {
						wait = false
					}
				case <-drain:
					wait = false
				}
			}
			if h.getStopReason() == stopByTimer {
				return turnOutcome{status: "timeout", exitCode: int64Ptr(124),
					errMsg:   fmt.Sprintf("执行超过 %s，已中断", h.job.Timeout),
					duration: time.Since(started)}
			}
			return turnOutcome{status: "stopped", duration: time.Since(started)}

		case <-c.closed():
			if h.getStopReason() == stopByUser {
				return turnOutcome{status: "stopped", duration: time.Since(started)}
			}
			return turnOutcome{status: "failed", exitCode: int64Ptr(-1),
				errMsg:   "app-server 连接中断: " + fmt.Sprint(c.deathErr()),
				duration: time.Since(started)}

		case msg := <-h.notif:
			if out, done := m.handleTurnMessage(msg, h, &text, logFile, threadID, turnID, started); done {
				return out
			}
		}
	}
}

// handleTurnMessage 处理一条流式通知；返回 (结果, 是否终止收集)。
// bool=true 表示收到 turn 终态，调用方应据此结束收集。
func (m *Manager) handleTurnMessage(msg *Message, h *runHandle, text *strings.Builder,
	logFile *os.File, threadID, turnID string, started time.Time) (turnOutcome, bool) {
	ntThread, ntTurn := idsFromParams(msg.Params)
	if ntThread != "" && ntThread != threadID {
		return turnOutcome{}, false // 其他 thread 的通知
	}
	if ntTurn != "" && turnID != "" && ntTurn != turnID {
		return turnOutcome{}, false // 其他 turn 的通知
	}
	switch msg.Method {
	case "turn/completed":
		var p struct {
			Turn struct {
				ID     string `json:"id"`
				Status string `json:"status"`
				Error  *struct {
					Message string `json:"message"`
				} `json:"error"`
				DurationMs *int64 `json:"durationMs"`
			} `json:"turn"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Turn.ID != "" && turnID != "" && p.Turn.ID != turnID {
			return turnOutcome{}, false
		}
		duration := time.Since(started)
		if p.Turn.DurationMs != nil && *p.Turn.DurationMs > 0 {
			duration = time.Duration(*p.Turn.DurationMs) * time.Millisecond
		}
		switch p.Turn.Status {
		case "completed":
			fmt.Fprintf(logFile, "\n[turn] completed（%s）\n", duration)
			return turnOutcome{status: "done", exitCode: int64Ptr(0), duration: duration}, true
		case "failed":
			errMsg := "turn 失败"
			if p.Turn.Error != nil && p.Turn.Error.Message != "" {
				errMsg = p.Turn.Error.Message
			}
			fmt.Fprintf(logFile, "\n[turn] failed: %s\n", errMsg)
			return turnOutcome{status: "failed", exitCode: int64Ptr(-1),
				errMsg: errMsg, duration: duration}, true
		default:
			// interrupted / canceled 等：按中断处理
			fmt.Fprintf(logFile, "\n[turn] %s\n", p.Turn.Status)
			if h.getStopReason() != stopNone {
				return turnOutcome{status: "stopped", duration: duration}, true
			}
			return turnOutcome{status: "failed", exitCode: int64Ptr(-1),
				errMsg: "turn 状态: " + p.Turn.Status, duration: duration}, true
		}

	case "item/agentMessage/delta":
		var p struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Delta != "" {
			text.WriteString(p.Delta)
			fmt.Fprint(logFile, p.Delta)
		}

	case "item/commandExecution/outputDelta", "item/fileChange/outputDelta":
		var p struct {
			Delta string `json:"delta"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Delta != "" {
			fmt.Fprint(logFile, p.Delta)
		}

	case "item/plan/delta", "turn/plan/updated":
		fmt.Fprintf(logFile, "\n[plan] %.600s\n", string(msg.Params))

	case "item/started":
		var p struct {
			Item struct {
				Type string `json:"type"`
				ID   string `json:"id"`
			} `json:"item"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		fmt.Fprintf(logFile, "\n[item:%s started]\n", p.Item.Type)

	case "item/completed":
		var p struct {
			Item struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Text string `json:"text"`
			} `json:"item"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		if p.Item.Type == "agentMessage" && p.Item.Text != "" && text.Len() == 0 {
			// 增量缺失时兜底取完整文本
			text.WriteString(p.Item.Text)
			fmt.Fprint(logFile, p.Item.Text)
		}
		fmt.Fprintf(logFile, "\n[item:%s completed]\n", p.Item.Type)

	case "error":
		var p struct {
			Message string `json:"message"`
			Error   *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(msg.Params, &p)
		errMsg := p.Message
		if errMsg == "" && p.Error != nil {
			errMsg = p.Error.Message
		}
		fmt.Fprintf(logFile, "\n[error] %s\n", errMsg)
		logf("run#%d 收到 error 通知: %s", h.job.RunID, errMsg)

	case "turn/started", "thread/started", "item/reasoning/textDelta",
		"item/reasoning/summaryTextDelta", "item/reasoning/summaryPartAdded",
		"thread/tokenUsage/updated", "turn/diff/updated", "turn/moderationMetadata":
		// 忽略：高频/非关键通知

	default:
		fmt.Fprintf(logFile, "\n[notify:%s] %.200s\n", msg.Method, string(msg.Params))
	}
	return turnOutcome{}, false
}

// finalizeStop 停止/超时触发且 turn 尚未开始时的收尾。
func (m *Manager) finalizeStop(h *runHandle) {
	if h.getStopReason() == stopByTimer {
		m.finalize(h, "timeout", int64Ptr(124),
			fmt.Sprintf("执行超过 %s，已中断", h.job.Timeout), 0)
		return
	}
	// 用户停止：交由停止链路收尾
}

// finalize 写 exit.json + 回报 agent_completed 事件（载荷与 hook-runner 完全一致）。
func (m *Manager) finalize(h *runHandle, status string, exitCode *int64,
	errMsg string, duration time.Duration) {
	job := h.job
	if job.ExitPath != "" {
		info := map[string]any{
			"run_id": job.RunID, "status": status, "exit_code": exitCode,
			"error": nilIfEmpty(errMsg), "duration_ms": duration.Milliseconds(),
			"finished_at": float64(time.Now().UnixMilli()) / 1000,
		}
		if job.CLISessionID != "" {
			info["cli_session_id"] = job.CLISessionID
		}
		if h.resumeFallback != "" {
			// thread/resume 失败回退新建：诊断字段随 exit.json 留档（完整原因），
			// 输出尾部另有显著告警（不含原始错误文本，避免命中会话失效重试特征）。
			info["resume_fallback"] = true
			info["requested_cli_session_id"] = h.requestedThreadID
			info["resume_fallback_reason"] = h.resumeFallback
		}
		if b, err := json.Marshal(info); err == nil {
			_ = os.WriteFile(job.ExitPath, b, 0o644)
		}
	}
	tail := readLogTail(job.LogPath, 4000)
	if h.resumeFallback != "" {
		// 显著告警追加到日志与输出尾部：调用方一眼可见"续接未生效、本次是新会话"，
		// 台账也据 payload.resume_fallback 轮换到实际 thread id。
		notice := fmt.Sprintf("\n[codex-appserver] ⚠️ session 续接未生效：session_id=%s 无法按该会话续接"+
			"（thread/resume 被拒绝，详见 exit.json 的 resume_fallback 字段）；"+
			"本次已回退新建 thread %s，原会话上下文未延续。需要延续时请传完整 thread id 重试。\n",
			h.requestedThreadID, job.CLISessionID)
		if f, err := os.OpenFile(job.LogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
			_, _ = fmt.Fprint(f, notice)
			_ = f.Close()
		}
		tail = strings.TrimSpace(tail + "\n" + strings.TrimSpace(notice))
		if job.Payload != nil {
			job.Payload["resume_fallback"] = true
			job.Payload["requested_cli_session_id"] = h.requestedThreadID
			job.Payload["resume_fallback_reason"] = h.resumeFallback
		}
	}
	meta := &hookrunner.Meta{
		RunID: job.RunID, SessionID: job.SessionID, CLISessionID: job.CLISessionID,
		LogPath:  job.LogPath,
		ExitPath: job.ExitPath, HookURL: job.HookURL,
		RetryTimes: job.RetryTimes, RetryIntv: job.RetryInterval,
		Payload: job.Payload, MetaPath: job.MetaPath,
	}
	ec := int64(0)
	if exitCode != nil {
		ec = *exitCode
	}
	body := hookrunner.BuildEventBody(meta, status, ec, errMsg, duration.Milliseconds(), tail)
	retries := job.RetryTimes
	if retries <= 0 {
		retries = 6
	}
	intv := job.RetryInterval
	if intv <= 0 {
		intv = 3
	}
	ok, perr := hookrunner.PostEvent(job.HookURL, body, retries, intv,
		func() { touchHeartbeat(job.MetaPath) })
	_ = os.WriteFile(cliprocArtifact(job.MetaPath, "hook.json"), mustJSON(map[string]any{
		"run_id": job.RunID, "delivered": ok, "error": perr,
		"finished_at": float64(time.Now().UnixMilli()) / 1000,
	}), 0o644)
	if ok {
		logf("run#%d turn 收尾完成（status=%s，事件已回报）", job.RunID, status)
	} else {
		logf("run#%d turn 收尾完成（status=%s），事件回报失败（降级标记文件对账）: %s",
			job.RunID, status, perr)
	}
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte("{}")
	}
	return b
}

// readLogTail 读日志尾部（与 hook-runner.readLogTail 同规则）。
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
