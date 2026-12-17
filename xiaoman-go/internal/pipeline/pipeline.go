// Package pipeline 事件处理管线（对应 app/pipeline.py）。
//
// 用户消息事件：存 DB → 路由（@前缀直连后台提交 / LLM 事件调度 / 无 LLM 提示）→ 回执落库。
// 任务完成钩子等其余事件：由 HandleEvent 处理——调度员判断要不要回复用户，
// 需要回复则产出输出事件（assistant 消息），[静默] 开头则不打扰。
package pipeline

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strings"
	"time"

	"xiaoman/internal/breaker"
	"xiaoman/internal/cliagent"
	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/dispatcher"
	"xiaoman/internal/events"
	"xiaoman/internal/iolayers"
	"xiaoman/internal/outputclean"
	"xiaoman/internal/taskqueue"
	"xiaoman/internal/vision"
)

// @前缀直连路由：@opcnode（= opencode，经 ACP 接入）/ @opencode 别名同义 /
// @omp（OMP，经 ACP 接入）/ @antigravity（Google Antigravity CLI，经 ACP 接入）/
// @pi（pi CLI，直接命令行接入）/ @acp（按 ACP_DEFAULT_AGENT 解析到默认 ACP agent）。
var prefixRe = regexp.MustCompile(`(?is)^@(opcnode|opencode|omp|acp|codex|claude|codebuddy|mock|pi|antigravity)\b\s*(.*)`)

// scheduledHeaderRe 定时任务注入消息的包装头（scheduler.execJob 拼接在 payload 之前）：
// [定时任务「名称」触发 | 来源: scheduled | job_id=N]\n。只认出现在消息开头的头行。
var scheduledHeaderRe = regexp.MustCompile(`^\[[^\]\n]*来源[:：]\s*scheduled[^\]\n]*\][ \t]*\r?\n`)

var prefixAlias = map[string]string{"opencode": "opcnode"}

// dispatchPrefixMatch 路由用 @前缀匹配：消息开头命中 @agent 直接返回；定时任务
// 注入消息（scheduled 包装头 + payload）则对头行之后的 payload 再匹配一次，使
// scheduled 任务里的 @agent 与手动 @agent 一样走确定性直连派发。否则这类消息会
// 全部落入调度员 LLM 判断：LLM 偶发漏调 run_* 工具时，会出现「回执声称已派发、
// 实际从未创建 run」的静默丢任务（无完成回报、台账无执行记录可查）。
func dispatchPrefixMatch(content string) []string {
	trimmed := strings.TrimSpace(content)
	if m := prefixRe.FindStringSubmatch(trimmed); m != nil {
		return m
	}
	if loc := scheduledHeaderRe.FindStringIndex(trimmed); loc != nil {
		if m := prefixRe.FindStringSubmatch(strings.TrimSpace(trimmed[loc[1]:])); m != nil {
			return m
		}
	}
	return nil
}

// resolvePrefixAgent 把 @ 前缀解析为内部 agent 名；@acp 跟随配置里的默认 ACP agent。
func (p *Pipeline) resolvePrefixAgent(name string) string {
	if name == "acp" {
		return p.cfg.DefaultACPAgentName()
	}
	if alias, ok := prefixAlias[name]; ok {
		return alias
	}
	return name
}

const silentMark = "[静默]"

// Pipeline 事件处理管线。
type Pipeline struct {
	cfg      *config.Config
	database *db.DB
	disp     *dispatcher.Dispatcher
	engine   *cliagent.Engine
	queue    *taskqueue.Queue

	// dispatchHandle 测试注入钩子；为空时调用 p.disp.Handle。
	dispatchHandle func(context.Context, dispatcher.HandleRequest) (dispatcher.Reply, error)
}

func (p *Pipeline) callDispatcher(ctx context.Context, req dispatcher.HandleRequest) (dispatcher.Reply, error) {
	if p.dispatchHandle != nil {
		return p.dispatchHandle(ctx, req)
	}
	return p.disp.Handle(ctx, req)
}

// New 构造管线。
func New(cfg *config.Config, database *db.DB, disp *dispatcher.Dispatcher,
	engine *cliagent.Engine, queue *taskqueue.Queue) *Pipeline {
	return &Pipeline{cfg: cfg, database: database, disp: disp, engine: engine, queue: queue}
}

func logf(format string, args ...any) {
	log.Printf("[pipeline] "+format, args...)
}

// pushExcerpt 推送用输出节选：先清洗协议噪音（[acp][tool] 状态行、
// [item:]/[notify:] 协议行、纯 JSON 协议行、空行等），再从末尾截取有意义的
// 正文与结论键值行。长度上限取配置值与 outputclean.DefaultMaxChars 中的
// 较小者（配置缺省 2500 → 实际 1500，符合“约 1000~1500 字符”的播报要求）。
// 完整原始日志不受影响（hook-runner 落盘、事件载荷均为原始 tail）。
func pushExcerpt(agent, output string, configured int) string {
	limit := configured
	if limit <= 0 || limit > outputclean.DefaultMaxChars {
		limit = outputclean.DefaultMaxChars
	}
	return outputclean.Clean(agent, output, limit)
}

// composeAcceptedReply 后台提交式派发的回执（输出事件）。
func composeAcceptedReply(label, task string) string {
	r := []rune(task)
	if len(r) > 300 {
		task = string(r[:300])
	}
	return (fmt.Sprintf("📨 已提交给 **%s** 后台执行（提交即返回，不阻塞对话）。\n\n"+
		"**任务**：%s\n\n完成后会通过任务完成钩子自动汇报结果，期间你可以继续聊别的。", label, task))
}

// composeCompletionReport 无 LLM 时的任务完成汇报模板。
func composeCompletionReport(cfg *config.Config, payload map[string]any, scheduled bool) string {
	status := strAny(payload, "status")
	if status == "" {
		status = "unknown"
	}
	icon := "❌"
	if status == "done" {
		icon = "✅"
	}
	label := strAny(payload, "label")
	if label == "" {
		label = strAny(payload, "agent")
	}
	var durationMs float64
	if v, ok := payload["duration_ms"].(float64); ok {
		durationMs = v
	}
	var exitCode any = payload["exit_code"]
	parts := []string{fmt.Sprintf("%s 后台任务执行结束：**%s**（状态 `%s`，退出码 `%v`，耗时 %.1fs）",
		icon, label, status, exitCode, durationMs/1000)}
	if e := strAny(payload, "error"); e != "" {
		parts = append(parts, "错误信息："+e)
	}
	output := strAny(payload, "output")
	if output == "" {
		output = strAny(payload, "output_tail")
	}
	excerpt := pushExcerpt(strAny(payload, "agent"), output, cfg.ReplyOutputTailChars)
	if scheduled && status == "done" && excerpt == "" && strAny(payload, "error") == "" {
		return ""
	}
	if excerpt != "" {
		parts = append(parts, fmt.Sprintf("**输出节选**：\n\n```\n%s\n```", excerpt))
	}
	if cwd := strAny(payload, "cwd"); cwd != "" {
		parts = append(parts, "工作目录：`"+cwd+"`")
	}
	if sid := strAny(payload, "cli_session_id"); sid != "" {
		reused := "新建"
		if v, ok := payload["session_reused"].(bool); ok && v {
			reused = "复用"
		}
		parts = append(parts, fmt.Sprintf("CLI session：`%s`（%s）", sid, reused))
	}
	return strings.Join(parts, "\n\n")
}

// noLLMHint 无 LLM 提示。
func noLLMHint() string {
	return ("当前未配置调度 LLM（`.env` 里的 `LLM_API_KEY` / `LLM_MODEL` 为空），" +
		"我还不能理解自然语言并自动选择 agent。\n\n请用 **@前缀** 直接指定执行者，例如：\n" +
		"- `@codex 写一个快速排序并用示例验证`\n" +
		"- `@codebuddy 在 workspace 里创建一个输出当前时间的脚本并运行`\n" +
		"- `@omp 交给 OMP` / `@pi 交给 pi` / `@acp 交给默认 ACP agent` / `@opcnode 交给 OpenCode`\n\n" +
		"配置好 LLM 后，直接说需求（不加前缀）即可由我自动调度。")
}

// bindReplyAttachments 回复落库后，把调度员 attach_file 挂上的出站附件回填到该回复。
// best-effort：任何异常只记日志，不影响回复链路。
func (p *Pipeline) bindReplyAttachments(sessionID string, taskID string, replyID int64) {
	defer func() {
		if r := recover(); r != nil {
			logf("回复附件绑定失败（忽略）: %v", r)
		}
	}()
	var taskPtr *string
	if taskID != "" {
		taskPtr = &taskID
		if err := p.database.BindAttachmentsToMessage(taskPtr, replyID, nil); err != nil {
			logf("回复附件绑定失败（忽略）: %v", err)
		}
	}
	staged := iolayers.PopPendingOutbound(sessionID)
	if len(staged) > 0 {
		tokens := make([]string, 0, len(staged))
		for _, a := range staged {
			tokens = append(tokens, a.Token)
		}
		if err := p.database.BindAttachmentsToMessage(nil, replyID, tokens); err != nil {
			logf("回复附件绑定失败（忽略）: %v", err)
		} else if taskID != "" {
			var names []string
			for _, a := range staged {
				names = append(names, a.OrigName)
			}
			logf("回复 #%d 额外挂载暂存附件 %v", replyID, names)
		}
	}
}

// HandleUserMessage 处理"用户消息"输入事件，返回 (用户消息 id, 回执消息 id)。
// 即 taskqueue.ExecuteFunc 注入点（对应 pipeline.handle_user_message）。
func (p *Pipeline) HandleUserMessage(ctx context.Context, sessionID, content, taskID,
	channel string, attachmentTokens []string, emit taskqueue.EmitFunc) (int64, int64, error) {
	if emit == nil {
		emit = func(string, map[string]any) {}
	}
	// 0. 停止指令：不经 LLM，直接中断本会话全部在途任务与自动重试链
	if _, ok := p.cfg.StopCommands[strings.ToLower(strings.TrimSpace(content))]; ok {
		channel = strings.TrimSpace(channel)
		if channel == "" {
			channel = db.ChannelOfSession(sessionID)
		}
		messageID, err := p.database.InsertMessage(sessionID, "user", nil, content, channel)
		if err != nil {
			return 0, 0, err
		}
		// 对应 Python 版 stop_session_tasks(session_id)：不带 task_id，全量清场
		summary := p.queue.StopSessionTasks(sessionID, "")
		stoppedTasks, _ := summary["stopped_tasks"].([]string)
		stoppedRuns, _ := summary["stopped_runs"].([]int64)
		pending, _ := summary["stopping_runs"].([]int64)
		var replyText string
		if len(stoppedTasks) > 0 || len(stoppedRuns) > 0 || len(pending) > 0 {
			replyText = fmt.Sprintf("🛑 已取消任务 %d 个，已停止 CLI 执行 %d 个。",
				len(stoppedTasks), len(stoppedRuns))
			if len(pending) > 0 {
				replyText += fmt.Sprintf("尚未确认退出的执行：%v。", pending)
			}
		} else {
			replyText = "当前没有在途任务，无需停止。"
		}
		replyID, err := p.database.InsertMessage(sessionID, "assistant", "dispatcher",
			replyText, channel)
		if err != nil {
			return messageID, 0, err
		}
		logf("停止指令已执行 session=%s: %v", sessionID, summary)
		return messageID, replyID, nil
	}

	// 1. 用户消息先落库（带渠道标识）；附件绑定到该消息
	channel = strings.TrimSpace(channel)
	if channel == "" {
		channel = db.ChannelOfSession(sessionID)
	}
	messageID, err := p.database.InsertMessage(sessionID, "user", nil, content, channel)
	if err != nil {
		return 0, 0, err
	}
	if len(attachmentTokens) > 0 || taskID != "" {
		var taskPtr *string
		if taskID != "" {
			taskPtr = &taskID
		}
		_ = p.database.BindAttachmentsToMessage(taskPtr, messageID, attachmentTokens)
	}
	emit("message_saved", map[string]any{"message_id": messageID,
		"attachments": attachmentTokens})

	// 输入层：附件绝对路径写进任务说明，CLI agent 可直接读取
	var atts []*iolayers.Attachment
	if rows, err := p.database.AttachmentsForMessage(messageID); err == nil {
		for _, r := range rows {
			atts = append(atts, &iolayers.Attachment{
				Token: r.Token, OrigName: r.OrigName, Mime: r.Mime, Size: r.Size,
				LocalPath: r.LocalPath, Channel: r.Channel, Direction: r.Direction,
				MessageID: r.MessageID,
			})
		}
	}
	// 图片理解（两条路径，绝不阻塞）：
	//   1) 配置了独立视觉模型（VISION_*，可选覆盖）→ 先转结构化中文描述注入任务说明；
	//   2) 默认（VISION_* 未配置）→ 把图片以 data URL 内联进本轮 user 消息 content 数组，
	//      交给主模型（LLM_MODEL，deepseek-flash 本身支持视觉）直接识别。
	var inlineImageURLs []string
	if len(atts) > 0 {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logf("图片识别预处理异常（忽略，继续处理事件）: %v", r)
				}
			}()
			vision.DescribeAttachments(p.cfg, atts, channel)
			if !p.cfg.VisionConfigured() && p.cfg.ChatVisionEnabled {
				for _, im := range vision.InlineImages(p.cfg, atts, channel) {
					inlineImageURLs = append(inlineImageURLs, im.DataURL)
				}
				if len(inlineImageURLs) > 0 {
					logf("%d 张图片已内联进主模型消息（chat_vision）", len(inlineImageURLs))
				}
			}
		}()
		content = iolayers.EnrichTaskWithAttachments(content, atts)
		attViews := make([]map[string]any, 0, len(atts))
		for _, a := range atts {
			attViews = append(attViews, a.ToAPI())
		}
		emit("attachments_attached", map[string]any{
			"message_id": messageID, "attachments": attViews,
		})
	}

	// 2. 路由：@前缀直连后台提交 → LLM 事件调度 → 无 LLM 提示
	var replyText, producer string
	var replyTo int64
	if m := dispatchPrefixMatch(content); m != nil {
		agentName := p.resolvePrefixAgent(strings.ToLower(m[1]))
		task := strings.TrimSpace(m[2])
		if task == "" {
			task = strings.TrimSpace(content)
		}
		if _, exists := p.cfg.AgentSpecs()[agentName]; !exists {
			replyText = fmt.Sprintf("未知 agent：%s（可选 codex / claude / codebuddy / opcnode / omp / pi / antigravity / acp）", agentName)
		} else if !p.cfg.AgentEnabled(agentName) {
			replyText = fmt.Sprintf("agent %s 已停用", agentName)
		} else if allowed, reason := p.engine.CheckQuotaDispatch(agentName); !allowed {
			// 额度预检（quota_guard）：codex 7 天窗口耗尽/接近耗尽 → 拒绝派发
			replyText = "⛔ 未派发：" + reason
		} else {
			_, derr := p.engine.ScheduleCLIAgent(agentName, task, sessionID, &messageID,
				taskID, "", "", "", "queue", "")
			if derr != nil {
				replyText = "派发失败：" + derr.Error()
			} else if channel != "scheduled" {
				replyText = composeAcceptedReply(p.cfg.AgentSpecs()[agentName].Label, task)
			}
		}
		producer = "dispatcher"
	} else if p.cfg.LLMConfigured() {
		eventText := fmt.Sprintf("[输入事件: 用户消息 | 渠道: %s]\n用户说：%s",
			channel, strings.TrimSpace(content))
		reply, rerr := p.disp.Handle(ctx, dispatcher.HandleRequest{
			SessionID: sessionID, UserText: eventText,
			MessageID: &messageID, TaskID: taskID, Channel: channel,
			AllowScheduleChanges: channel != "scheduled",
			ImageURLs:            inlineImageURLs, Scheduled: channel == "scheduled",
			Emit: func(event string, payload map[string]any) { emit(event, payload) },
		})
		if rerr != nil {
			return messageID, 0, rerr
		}
		replyText, replyTo = reply.Text, reply.ReplyToMessageID
		producer = "dispatcher"
	} else {
		replyText = noLLMHint()
		producer = "dispatcher"
	}

	if strings.TrimSpace(replyText) == "" || strings.HasPrefix(strings.TrimSpace(replyText), silentMark) {
		return messageID, 0, nil
	}

	// 3. 回复（输出事件）落库：与用户消息同渠道，供出站按渠道精确投递
	replyID, err := p.database.InsertReply(sessionID, producer, replyText, channel, replyTo)
	if err != nil {
		return messageID, 0, err
	}
	p.bindReplyAttachments(sessionID, taskID, replyID)
	emit("final", map[string]any{
		"message_id": replyID, "producer": producer, "content": replyText,
	})
	return messageID, replyID, nil
}

// eventChannel 事件/钩子产出的 assistant 消息的渠道标识。
func eventChannel(e events.Event) string {
	ch := strings.TrimSpace(strAny(e.Payload, "channel"))
	if ch != "" {
		return ch
	}
	switch e.Type {
	case events.TypeTaskCompleted:
		return "agent_hook"
	case events.TypeEmail:
		return "email"
	}
	return "api"
}

// fallbackAnnounceExternalEvent 降级/兜底播报：不经 LLM，直接生成一条简洁纯文本通知。
func (p *Pipeline) fallbackAnnounceExternalEvent(e events.Event) bool {
	defer func() {
		if r := recover(); r != nil {
			logf("事件降级播报失败（忽略） name=%s: %v", strAny(e.Payload, "event_name"), r)
		}
	}()
	summary := strings.Join(strings.Fields(strAny(e.Payload, "content")), " ")
	if r := []rune(summary); len(r) > p.cfg.ExternalEventSummaryChars {
		summary = string(r[:p.cfg.ExternalEventSummaryChars]) + "…"
	}
	source := strings.TrimSpace(strAny(e.Payload, "source"))
	text := fmt.Sprintf("【事件】%s · %s · %s", strAny(e.Payload, "event_name"),
		strAny(e.Payload, "channel"), summary)
	if source != "" {
		text += " · " + source
	}
	// 源头会话 id 随播报带出：外部 codex hook 等事件的归属一眼可查
	if sid := strAny(e.Payload, "cli_session_id"); sid != "" {
		text += fmt.Sprintf("\n会话：%s", sid)
	}
	if _, err := p.database.InsertMessage(e.SessionID, "assistant", "event", text,
		eventChannel(e)); err != nil {
		logf("事件降级播报落库失败（忽略）: %v", err)
		return false
	}
	logf("事件降级播报已生成 session=%s name=%s channel=%s（%d 字符，待出站通道推送）",
		e.SessionID, strAny(e.Payload, "event_name"), strAny(e.Payload, "channel"),
		len([]rune(text)))
	return true
}

// isCodeBuddyStopCompletion 判断是否为 CodeBuddy Stop 钩子推来的「任务完成」通知。
//
// 该钩子（~/.codebuddy/settings.json 的 Stop → agent-hub-notify/codebuddy-event-hook.mjs
// completed）从会话记录尾部读出 CLI 最终输出，作为普通 system 事件 POST /api/events，
// channel=codebuddy、source=codebuddy-hook。若照常播报，会和 agent_hook 完成钩子
// 的调度员汇报构成「同一件事播两遍」。这里只识别这一条完成通知：权限请求、
// 会话中断等其他 CodeBuddy 事件，以及 type=task_completed 的 agent_hook 汇报
// 都不命中（后者 type 不同、source=task_hook_runner）。
func isCodeBuddyStopCompletion(e events.Event) bool {
	if e.Type != events.TypeSystem || e.Name != "CodeBuddy 任务完成" {
		return false
	}
	source := strings.TrimSpace(e.Source)
	if source == "" {
		source = strAny(e.Payload, "source")
	}
	return source == "codebuddy-hook"
}

// HandleExternalEvent 统一外部事件处理器（system/api/ci/deploy 及用户自定义 hook 事件）。
func (p *Pipeline) HandleExternalEvent(ctx context.Context, e events.Event) {
	name := strAny(e.Payload, "event_name")
	defer func() {
		if r := recover(); r != nil {
			logf("外部事件处理异常（忽略，继续消费） name=%s: %v", name, r)
		}
	}()
	// 双重播报根治：CodeBuddy 的最终输出摘要不再作为面向用户的消息发出，
	// 一次 CLI 任务完成只走 agent_hook → 调度员核实 → 汇报一次的路径。
	// 事件本身已在 server.pushEvent 落 event_logs，审计不受影响。
	if isCodeBuddyStopCompletion(e) {
		logf("跳过 CodeBuddy Stop 完成通知的重复播报（仅保留 agent_hook 汇报）session=%s", e.SessionID)
		return
	}
	// agent 消息通知（外部 codex-hook / antigravity-stop-hook / zcode-hook / codebuddy-hook /
	// claude-code 等）：保留小满调度员完整的内部读取、整理、判断与台账/记事本更新，
	// 但对外推送给用户看的正文直接取 agent 原始消息内容，不再输出小满二次总结。
	if isAgentNotificationExternalEvent(p.cfg, e) {
		var replyTo int64
		if p.cfg.ExternalEventAgentMode && p.cfg.LLMConfigured() {
			logf("外部 agent 通知交调度员内部处理 name=%s channel=%s", name, strAny(e.Payload, "channel"))
			reply, err := p.callDispatcher(ctx, dispatcher.HandleRequest{
				SessionID: e.SessionID, UserText: e.Describe(),
			})
			if err != nil {
				logf("调度员处理外部 agent 通知失败 name=%s: %v（仍直出 agent 原始消息）", name, err)
			} else {
				if strings.HasPrefix(strings.TrimSpace(reply.Text), silentMark) {
					logf("调度员判定外部 agent 通知 %s 静默，不推送", name)
					return
				}
				replyTo = reply.ReplyToMessageID
			}
		}
		rawText, producer := composeRawExternalAgentNotification(e)
		if strings.TrimSpace(rawText) == "" {
			return
		}
		replyID, ierr := p.database.InsertReply(e.SessionID, producer, rawText, eventChannel(e), replyTo)
		if ierr != nil {
			logf("外部 agent 通知原文落库失败（忽略）: %v", ierr)
			return
		}
		p.bindReplyAttachments(e.SessionID, strAny(e.Payload, "task_id"), replyID)
		logf("外部 agent 通知原文已落库 session=%s name=%s channel=%s（%d 字符）",
			e.SessionID, name, eventChannel(e), len([]rune(rawText)))
		return
	}
	if p.cfg.ExternalEventAgentMode && p.cfg.LLMConfigured() {
		logf("外部事件交调度员处理 name=%s channel=%s", name, strAny(e.Payload, "channel"))
		reply, err := p.callDispatcher(ctx, dispatcher.HandleRequest{
			SessionID: e.SessionID, UserText: e.Describe(),
		})
		if err != nil {
			// LLM 失败/超时 → 降级播报，不静默丢弃
			logf("调度员处理外部事件失败 name=%s: %v（降级为纯文本播报）", name, err)
			reply = dispatcher.Reply{}
		}
		if reply.Text != "" {
			if strings.HasPrefix(strings.TrimSpace(reply.Text), silentMark) {
				logf("调度员判定外部事件 %s 静默，不推送", name)
				return
			}
			replyID, ierr := p.database.InsertReply(e.SessionID, "dispatcher", reply.Text, eventChannel(e), reply.ReplyToMessageID)
			if ierr == nil {
				taskID := strAny(e.Payload, "task_id")
				p.bindReplyAttachments(e.SessionID, taskID, replyID)
				logf("外部事件 %s 的调度员回复已落库 session=%s", name, e.SessionID)
				return
			}
		}
	} else {
		logf("外部事件 %s 走兜底播报（agent 开关=%v，LLM 配置=%v）",
			name, p.cfg.ExternalEventAgentMode, p.cfg.LLMConfigured())
	}
	// 兜底：agent 开关关闭 / LLM 未配置 / 调用失败 → 一律播报，不静默（程序层不做过滤）
	p.fallbackAnnounceExternalEvent(e)
}

// HandleEvent 事件总线的消费者：处理任务完成钩子 / 邮件 / 系统事件。
func (p *Pipeline) HandleEvent(ctx context.Context, e events.Event) {
	logf("handle_event 进入: %s", e.Type)
	var replyText, producer string
	var replyTo int64
	switch e.Type {
	case events.TypeTaskCompleted:
		// 完成回调落账（hook 驱动）：更新 agent_runs 台账 + 拉起同 session 排队中的下一个。
		var result map[string]any
		if p.engine != nil {
			func() {
				defer func() {
					if r := recover(); r != nil {
						logf("完成事件落账失败（忽略）: %v", r)
						result = nil
					}
				}()
				result = p.engine.FinalizeRunFromEvent(e.Payload)
			}()
		}
		// 只跳过"用户已停止"的汇报（落账幂等，不会重复记账）；
		// already_finalized（迟到/重复钩子）仍要汇报，避免完成汇报被吞
		if result != nil {
			if stopped, _ := result["stopped"].(bool); stopped {
				return
			}
		}
		taskID := strAny(e.Payload, "task_id")
		// 用户已停止的任务 → hook 只收账，不再有汇报输出
		if breaker.IsStopped(taskID) {
			logf("task=%.8s 已被用户停止，跳过汇报与自动改派", taskID)
			return
		}
		// 熔断触发（连续 0 秒失败 ≥ 阈值）：不再交调度员自动改派（防止无限轮转），
		// 直接程序化向用户汇报熔断与退避
		if blocked := breaker.BlockedReason(taskID); blocked != "" &&
			(strAny(e.Payload, "status") == "failed" || strAny(e.Payload, "status") == "timeout") {
			notice := fmt.Sprintf("🛑 已熔断，原因：CLI 层启动失败。%s。\n\n"+
				"已停止自动改派（不再无人值守地换 agent 轮转）。"+
				"请检查 CLI 环境（session/thread 锁、账号、网络）后重新下发任务；"+
				"期间你也可以说\"停\"随时中断。", blocked)
			_, _ = p.database.InsertMessage(e.SessionID, "assistant", "dispatcher", notice,
				eventChannel(e))
			logf("task=%.8s 触发熔断，已程序化汇报（不经调度员，避免自动改派）", taskID)
			return
		}
		var scheduled, allowScheduleChanges bool
		eventText := e.Describe()
		if taskID != "" {
			task, err := p.database.GetTask(taskID)
			if err == nil && task.SessionID == e.SessionID {
				scheduled = task.Channel == "scheduled"
				allowScheduleChanges = !scheduled && task.MessageID != nil
				if allowScheduleChanges {
					eventText += fmt.Sprintf("\n原任务用户消息 ID：%d", *task.MessageID)
				}
			}
		}
		// agent 完成通知：调度员仍照常读取、核实、整理、判断是否闭环并更新台账/记事本，
		// 但对外推送的正文改为直接输出 agent 原始消息内容，不再由小满二次总结播报。
		silent := false
		if p.cfg.LLMConfigured() {
			reply, err := p.callDispatcher(ctx, dispatcher.HandleRequest{
				SessionID: e.SessionID, UserText: eventText, TaskID: taskID, Scheduled: scheduled,
				AllowScheduleChanges: allowScheduleChanges,
			})
			if err != nil {
				logf("调度员处理任务完成事件失败（仍直出 agent 原始消息）: %v", err)
			} else {
				replyTo = reply.ReplyToMessageID
				trimmed := strings.TrimSpace(reply.Text)
				if trimmed == "" || strings.HasPrefix(trimmed, silentMark) {
					silent = true
				}
				logf("调度员完成内部处理（产出 %d 字符，silent=%v；对外直出 agent 原始消息）",
					len([]rune(reply.Text)), silent)
			}
		}
		if silent {
			logf("调度员判定静默，不落库")
			return
		}
		replyText, producer = composeRawCompletionNotification(e, scheduled)
	case events.TypeEmail:
		if !p.cfg.LLMConfigured() {
			return // 无 LLM 处理不了邮件事件，静默跳过
		}
		reply, err := p.callDispatcher(ctx, dispatcher.HandleRequest{
			SessionID: e.SessionID, UserText: e.Describe(),
		})
		if err != nil {
			logf("调度员处理邮件事件失败（忽略）: %v", err)
			return
		}
		replyText, replyTo = reply.Text, reply.ReplyToMessageID
		producer = "dispatcher"
	case events.TypeSystem:
		// 外部推送的事件（POST /api/events 等）：接收已落 event_logs 表。
		// 统一交调度员判断是否播报；失败/关闭走纯文本兜底（HandleExternalEvent）。
		p.HandleExternalEvent(ctx, e)
		return
	default:
		return
	}

	if strings.TrimSpace(replyText) == "" || strings.HasPrefix(strings.TrimSpace(replyText), silentMark) {
		logf("调度员判定静默，不落库")
		return // 调度员判断无需回复用户
	}
	replyID, err := p.database.InsertReply(e.SessionID, producer, replyText, eventChannel(e), replyTo)
	if err != nil {
		logf("汇报消息落库失败: %v", err)
		return
	}
	taskID := strAny(e.Payload, "task_id")
	p.bindReplyAttachments(e.SessionID, taskID, replyID)
	logf("汇报消息已落库 session=%s channel=%s", e.SessionID, eventChannel(e))
}

// Executor 把 HandleUserMessage 包装成 taskqueue.ExecuteFunc。
func (p *Pipeline) Executor() taskqueue.ExecuteFunc {
	return func(ctx context.Context, sessionID, content, taskID, channel string,
		attachmentTokens []string, emit taskqueue.EmitFunc) (int64, int64, error) {
		return p.HandleUserMessage(ctx, sessionID, content, taskID, channel, attachmentTokens, emit)
	}
}

func strAny(p map[string]any, key string) string {
	if p == nil {
		return ""
	}
	switch v := p[key].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

var _ = time.Now
