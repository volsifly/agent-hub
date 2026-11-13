// channel.go 微信通道（结构对齐 DingTalkChannel；对应 app/wechat.py 主体）。
package wechat

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
	"xiaoman/internal/iolayers"
	"xiaoman/internal/taskqueue"
)

// SessionID 微信统一用共享会话（所有渠道共享同一会话）。
var SessionID = "default"

// Channel 微信通道。
type Channel struct {
	cfg      *config.Config
	database *db.DB
	queue    *taskqueue.Queue

	mu            sync.Mutex
	transport     Transport
	bindings      map[string]map[string]any // session -> {to, from, ...}
	seenIDs       []string
	seenSet       map[string]bool
	lastMessageID map[string]int64
	stopCh        chan struct{}
	stopOnce      sync.Once
	wg            sync.WaitGroup
	enabled       bool
	connected     bool
	lastError     string
	started       bool
	retryAt       time.Time
	retryCount    int
	// ret=-2（context_token 配额耗尽）退避状态与计数（持久化，跨重启观测用）
	quotaPausedUntil  time.Time
	quotaBackoffLevel int
	quotaLastAt       string
	stats             map[string]any
	pendingImmediate  int
	pauseLogAt        time.Time
	http              *httpClient
}

// NewChannel 构造微信通道（默认禁用不影响任何现有链路）。
func NewChannel(cfg *config.Config, database *db.DB) *Channel {
	return &Channel{
		cfg: cfg, database: database,
		bindings: map[string]map[string]any{}, seenSet: map[string]bool{},
		lastMessageID: map[string]int64{},
		stopCh:        make(chan struct{}),
		enabled:       cfg.WechatChannelEnabled(),
		stats:         defaultStats(),
		http:          newHTTPClient(15 * time.Second),
	}
}

// SetQueue 注入任务队列。
func (c *Channel) SetQueue(q *taskqueue.Queue) {
	c.mu.Lock()
	c.queue = q
	c.mu.Unlock()
}

// ResetEnabled 配置变更后重置启用态。
func (c *Channel) ResetEnabled() {
	c.enabled = c.cfg.WechatChannelEnabled()
}

func defaultStats() map[string]any {
	return map[string]any{
		"suppressed_total": 0, "dropped_stale_total": 0,
		"merged_flushes": 0, "merged_messages_total": 0,
		"sent_total": 0, "quota_backoffs_total": 0, "updated_at": "",
	}
}

func (c *Channel) policyStatePath() string {
	return filepath.Join(c.cfg.WechatILinkStateDir, "outbound-policy.json")
}

func (c *Channel) loadOutboundPolicyState() {
	b, err := os.ReadFile(c.policyStatePath())
	if err == nil {
		var m map[string]any
		if json.Unmarshal(b, &m) == nil && m != nil {
			c.stats = m
			return
		}
	}
	c.stats = defaultStats()
}

func (c *Channel) saveOutboundPolicyState() {
	path := c.policyStatePath()
	_ = os.MkdirAll(filepath.Dir(path), 0o700)
	c.stats["updated_at"] = db.Now()
	b, _ := json.MarshalIndent(c.stats, "", "  ")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		logfGlobal("出站策略状态写入失败（忽略）: %v", err)
	}
}

// quotaPausedRemaining ret=-2 退避暂停剩余秒数（0 = 未暂停）。
func (c *Channel) quotaPausedRemaining() float64 {
	if c.quotaPausedUntil.IsZero() {
		return 0
	}
	rem := time.Until(c.quotaPausedUntil).Seconds()
	if rem < 0 {
		return 0
	}
	return rem
}

// enterQuotaBackoff sendmessage ret=-2：按指数退避暂停出站（1m→5m→15m→1h 封顶）。
func (c *Channel) enterQuotaBackoff(messageID int64, exc error) {
	schedule := c.cfg.WechatSendBackoffScheduleS
	if len(schedule) == 0 {
		schedule = []int{3600}
	}
	level := minInt(c.quotaBackoffLevel, len(schedule)-1)
	delay := schedule[level]
	if delay < 1 {
		delay = 1
	}
	c.quotaBackoffLevel = minInt(c.quotaBackoffLevel+1, len(schedule))
	c.quotaPausedUntil = time.Now().Add(time.Duration(delay) * time.Second)
	c.quotaLastAt = db.Now()
	if n, ok := c.stats["quota_backoffs_total"].(float64); ok {
		c.stats["quota_backoffs_total"] = n + 1
	} else {
		c.stats["quota_backoffs_total"] = 1
	}
	c.saveOutboundPolicyState()
	c.lastError = fmt.Sprintf("微信出站配额不可用（ret=-2）：已暂停出站 %ds（退避第 %d/%d 级）；"+
		"收到新的微信入站消息后自动恢复，无需重连", delay, level+1, len(schedule))
	logfGlobal("channel=wechat 出站配额不可用（%v）id=%d：暂停出站 %ds（退避第 %d 级），"+
		"不再按轮询间隔重试；待发即时回复 %d 条，等待新的微信入站消息恢复",
		exc, messageID, delay, level+1, c.pendingImmediate)
}

// resetQuotaBackoff 收到新的微信入站消息（新 context_token）→ 立即恢复。
func (c *Channel) resetQuotaBackoff(reason string) {
	if c.quotaPausedRemaining() <= 0 && c.quotaBackoffLevel <= 0 {
		return
	}
	logfGlobal("channel=wechat 出站退避复位（%s），恢复投递尝试", reason)
	c.quotaBackoffLevel = 0
	c.quotaPausedUntil = time.Time{}
}

// replyAgeS 待发回复的年龄（秒）；created_at 无法解析按新鲜处理（返回 0）。
func replyAgeS(row *db.Message) float64 {
	created, err := time.ParseInLocation("2006-01-02T15:04:05", row.CreatedAt, time.Local)
	if err != nil {
		if row.CreatedAt != "" {
			logfGlobal("created_at 无法解析（按新鲜处理继续投递）id=%d created_at=%q",
				row.ID, row.CreatedAt)
		}
		return 0
	}
	age := time.Since(created).Seconds()
	if age < 0 {
		return 0
	}
	return age
}

// saveReplyBinding 仅保存 ilink 最近入站的接收方和上下文（0600）。
func (c *Channel) saveReplyBinding(binding map[string]any) {
	if c.cfg.WechatTransport != "ilink" {
		return
	}
	to, _ := binding["to"].(string)
	ctxToken, _ := binding["context_token"].(string)
	if to == "" || ctxToken == "" {
		return
	}
	c.mu.Lock()
	lastID := c.lastMessageID[SessionID]
	c.mu.Unlock()
	base := c.cfg.WechatILinkStateDir
	_ = os.MkdirAll(base, 0o700)
	b, _ := json.Marshal(map[string]any{
		"to": to, "context_token": ctxToken, "last_message_id": lastID,
	})
	tmp := filepath.Join(base, ".reply-binding-tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		logfGlobal("回复目标保存失败：%v", err)
		return
	}
	if err := os.Rename(tmp, filepath.Join(base, "reply-binding.json")); err != nil {
		_ = os.Remove(tmp)
		logfGlobal("回复目标保存失败：%v", err)
	}
}

// restoreReplyBinding 服务重启后恢复 ilink 回复目标与发送水位。
func (c *Channel) restoreReplyBinding() {
	if c.cfg.WechatTransport != "ilink" || c.transport == nil {
		return
	}
	b, err := os.ReadFile(filepath.Join(c.cfg.WechatILinkStateDir, "reply-binding.json"))
	if err != nil {
		logfGlobal("尚无微信回复目标；请从微信发送一条消息建立绑定")
		return
	}
	var data map[string]any
	if json.Unmarshal(b, &data) != nil || data == nil {
		logfGlobal("微信回复目标恢复失败；请从微信重新发消息")
		return
	}
	to, _ := data["to"].(string)
	ctxToken, _ := data["context_token"].(string)
	if to == "" || ctxToken == "" {
		logfGlobal("微信回复目标恢复失败；请从微信重新发消息")
		return
	}
	c.mu.Lock()
	c.bindings[SessionID] = data
	if savedID, ok := data["last_message_id"].(float64); ok && savedID >= 0 {
		c.lastMessageID[SessionID] = int64(savedID)
	} else {
		if maxID, err := c.database.GetMaxMessageID(SessionID); err == nil {
			c.lastMessageID[SessionID] = maxID
		}
		logfGlobal("旧绑定缺少发送水位，以当前消息为起点；历史消息无法安全补发")
	}
	c.mu.Unlock()
	c.transport.OnInbound(map[string]any{"from": to, "context_token": ctxToken})
	logfGlobal("channel=wechat 已恢复回复目标和发送水位")
}

// Start 启动通道（幂等；未启用时保持关闭）。
func (c *Channel) Start() error {
	c.mu.Lock()
	if c.started || !c.enabled {
		c.mu.Unlock()
		if !c.enabled {
			logfGlobal("未启用（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none），通道保持关闭")
		}
		return nil
	}
	// 注意：这里不能先把 started 置为 true。ensureConnected 用 started 判断
	// 是否需要调用 transport.Start（加载 bot_token、注册入站回调、拉起长轮询）；
	// 提前置 true 会让接入层永远不启动，表现为“状态显示在线但收不到任何消息”。
	c.stopCh = make(chan struct{})
	if c.transport == nil {
		t, err := BuildTransport(c.cfg)
		if err != nil {
			c.lastError = err.Error()
			c.started = false
			c.mu.Unlock()
			logfGlobal("接入层构建失败，保持禁用: %v", err)
			return nil
		}
		c.transport = t
	}
	queue := c.queue
	c.mu.Unlock()
	if queue != nil {
		_ = queue.Start() // 幂等
	}
	c.loadOutboundPolicyState()
	c.restoreReplyBinding()
	c.wg.Add(1)
	go c.outboundLoop()
	c.ensureConnected()
	return nil
}

// ensureConnected 启动失败时退避重试；ilink 的长轮询由接入层自行重连。
func (c *Channel) ensureConnected() bool {
	c.mu.Lock()
	transport := c.transport
	now := time.Now()
	retryAt := c.retryAt
	started := c.started
	c.mu.Unlock()
	if transport == nil {
		return false
	}
	if now.Before(retryAt) {
		return false
	}
	if !started {
		if ok, reason := transport.Available(); !ok {
			c.mu.Lock()
			c.lastError = reason
			c.mu.Unlock()
			return false
		}
		logfGlobal("channel=wechat 连接/重连尝试")
		if err := transport.Start(func(payload map[string]any) { c.IngestMessage(payload, "transport") }); err != nil {
			msg := fmt.Sprintf("连接失败: %v", err)
			c.mu.Lock()
			c.connected = false
			c.lastError = msg
			delays := []int{1, 2, 5, 10, 30, 60}
			delay := delays[minInt(c.retryCount, len(delays)-1)]
			c.retryCount++
			c.retryAt = time.Now().Add(time.Duration(delay) * time.Second)
			c.mu.Unlock()
			logfGlobal("channel=wechat %s，%ds 后重试", msg, delay)
			return false
		}
		c.mu.Lock()
		c.started = true
		c.retryCount = 0
		c.mu.Unlock()
		logfGlobal("channel=wechat 接入层已启动")
	}
	connected := transport.EnsureConnected()
	c.mu.Lock()
	c.connected = connected
	c.mu.Unlock()
	return connected
}

// Stop 停止通道。
func (c *Channel) Stop() {
	c.stopOnce.Do(func() { close(c.stopCh) })
	c.wg.Wait()
	c.mu.Lock()
	if c.transport != nil {
		c.transport.Stop()
	}
	c.connected = false
	c.started = false
	c.mu.Unlock()
	logfGlobal("channel=wechat 通道已停止")
}

// Status 通道状态（含出站投递策略状态）。
func (c *Channel) Status() map[string]any {
	c.mu.Lock()
	transport := c.transport
	enabled := c.enabled
	connected := c.connected
	lastError := c.lastError
	bindingCount := len(c.bindings)
	pendingImmediate := c.pendingImmediate
	backoffLevel := c.quotaBackoffLevel
	quotaLastAt := c.quotaLastAt
	stats := copyMap(c.stats)
	c.mu.Unlock()
	var avail bool
	var note string
	if transport != nil {
		avail, note = transport.Available()
	} else {
		avail = enabled && (c.cfg.WechatTransport == "webhook" ||
			c.cfg.WechatTransport == "openclaw" || c.cfg.WechatTransport == "ilink")
		if enabled {
			note = "接入层待启动（服务启动时自动拉起）"
		} else {
			note = "通道已关闭"
		}
	}
	var lastErr any
	if lastError != "" {
		lastErr = lastError
	}
	out := map[string]any{
		"enabled": enabled, "transport": c.cfg.WechatTransport,
		"transport_available": avail, "transport_note": nilOr(note),
		"connected":  connected,
		"sessions":   bindingCount,
		"last_error": lastErr,
	}
	paused := 0.0
	c.mu.Lock()
	paused = c.quotaPausedRemaining()
	c.mu.Unlock()
	mode := "all_channels"
	if c.cfg.WechatImmediateReplyOnly {
		mode = "immediate_reply_only"
	}
	quotaBackoff := map[string]any{
		"paused":          paused > 0,
		"resume_in_s":     int(paused),
		"level":           backoffLevel,
		"schedule_s":      c.cfg.WechatSendBackoffScheduleS,
		"trigger_count":   stats["quota_backoffs_total"],
		"last_trigger_at": nilOr(quotaLastAt),
	}
	if paused > 0 {
		quotaBackoff["note"] = "出站暂停中（ret=-2 配额耗尽）：等你在微信里再说一句话，收到新消息后自动恢复"
	} else {
		quotaBackoff["note"] = nil
	}
	out["outbound_policy"] = map[string]any{
		"mode":                      mode,
		"reply_max_age_s":           c.cfg.WechatReplyMaxAgeS,
		"backlog_merge_threshold":   c.cfg.WechatBacklogMergeThreshold,
		"quota_backoff":             quotaBackoff,
		"pending_immediate_replies": pendingImmediate,
		"counters":                  stats,
	}
	if transport != nil {
		for k, v := range transport.ExtraStatus() {
			out[k] = v
			// 扫码后 transport.connected 会变 True；每次 status() 以接入层真实登录态为准
			if k == "ilink_connected" {
				if b, ok := v.(bool); ok {
					out["connected"] = b
				}
			}
		}
	}
	return out
}

func nilOr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func copyMap(m map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// isDup msgId 环形去重。
func (c *Channel) isDup(msgID string) bool {
	if msgID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenSet[msgID] {
		return true
	}
	c.seenSet[msgID] = true
	c.seenIDs = append(c.seenIDs, msgID)
	if len(c.seenIDs) > 500 {
		for _, old := range c.seenIDs[:100] {
			delete(c.seenSet, old)
		}
		c.seenIDs = c.seenIDs[100:]
	}
	return false
}

// ParseWechatPayload 归一化外部桥接 POST 的消息 → (文本, 媒体列表)。
func ParseWechatPayload(payload map[string]any) (string, []map[string]any) {
	text := ""
	switch content := payload["content"].(type) {
	case string:
		text = content
	case map[string]any:
		if t, _ := content["text"].(string); t != "" {
			text = t
		} else if t, _ := content["content"].(string); t != "" {
			text = t
		}
	}
	if text == "" {
		switch t := payload["text"].(type) {
		case string:
			text = t
		case map[string]any:
			if s, _ := t["content"].(string); s != "" {
				text = s
			}
		}
	}
	var media []map[string]any
	for _, key := range []string{"image_url", "pic_url", "imageUrl", "media_url", "url"} {
		if v, ok := payload[key].(string); ok && (strings.HasPrefix(v, "http://") || strings.HasPrefix(v, "https://")) {
			name, _ := payload["image_name"].(string)
			if name == "" {
				name = "wechat_image"
			}
			media = append(media, map[string]any{"url": v, "name": name, "type": "image"})
			break
		}
	}
	arr, _ := payload["media"].([]any)
	if arr == nil {
		arr, _ = payload["images"].([]any)
	}
	for _, m := range arr {
		switch mv := m.(type) {
		case map[string]any:
			// ilink 接入层已在协议侧完成 CDN 下载 + AES 解密并落盘
			if lp, _ := mv["local_path"].(string); lp != "" {
				name, _ := mv["name"].(string)
				if name == "" {
					name = "wechat_media"
				}
				mtype, _ := mv["type"].(string)
				if mtype == "" {
					mtype = "image"
				}
				mimeType, _ := mv["mime"].(string)
				media = append(media, map[string]any{
					"local_path": lp, "name": name, "type": mtype, "mime": mimeType})
				continue
			}
			var u string
			for _, uk := range []string{"url", "image_url", "picUrl"} {
				if s, _ := mv[uk].(string); strings.HasPrefix(s, "http") {
					u = s
					break
				}
			}
			if u != "" {
				name, _ := mv["name"].(string)
				if name == "" {
					name, _ = mv["fileName"].(string)
				}
				if name == "" {
					name = "wechat_media"
				}
				mtype, _ := mv["type"].(string)
				if mtype == "" {
					mtype = "image"
				}
				media = append(media, map[string]any{"url": u, "name": name, "type": mtype})
			}
		case string:
			if strings.HasPrefix(mv, "http://") || strings.HasPrefix(mv, "https://") {
				media = append(media, map[string]any{"url": mv, "name": "wechat_media", "type": "image"})
			}
		}
	}
	return strings.TrimSpace(text), media
}

func receivedNote(received []map[string]any) string {
	lines := []string{"[收到微信图片/附件]（已下载到本地，可直接读取下列路径）"}
	for _, r := range received {
		lines = append(lines,
			"- 本地路径："+strAny(r, "local_path"),
			fmt.Sprintf("- 文件名：%s（%s，%v 字节）", strAny(r, "name"), strAny(r, "mime"), r["size"]))
		if u := strAny(r, "url"); u != "" {
			lines = append(lines, "- 来源URL："+u)
		}
	}
	return strings.Join(lines, "\n")
}

func strAny(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// downloadMedia 下载入站图片到 data/media/wechat/，返回 (tokens, 失败原因, 明细)。
func (c *Channel) downloadMedia(media []map[string]any) ([]string, []string, []map[string]any) {
	var tokens []string
	var failures []string
	var received []map[string]any
	for _, m := range media {
		name, _ := m["name"].(string)
		if name == "" {
			name = "wechat_media"
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					failures = append(failures, fmt.Sprintf("%s: %v", name, r))
				}
			}()
			var data []byte
			var mimeType string
			var err error
			if lp, _ := m["local_path"].(string); lp != "" {
				// 接入层（ilink）已完成下载/解密，只需登记进统一附件表
				if st, serr := os.Stat(lp); serr != nil || st.IsDir() {
					err = fmt.Errorf("接入层落盘文件不存在：%s", lp)
				} else {
					data, err = os.ReadFile(lp)
					if err == nil {
						mimeType, _ = m["mime"].(string)
						if mimeType == "" {
							mimeType = "application/octet-stream"
						}
					}
				}
			} else {
				u, _ := m["url"].(string)
				if u == "" {
					err = fmt.Errorf("媒体缺少 url")
				} else {
					data, mimeType, err = c.http.DownloadTo(u)
					if err == nil && !strings.Contains(name, ".") {
						ext := ".bin"
						name = name + ext
					}
				}
			}
			if err != nil {
				failures = append(failures, fmt.Sprintf("%s: %.200v", name, err))
				logfGlobal("入站图片下载失败 name=%s 原因: %v", name, err)
				return
			}
			finalName := name
			if !strings.Contains(finalName, ".") {
				finalName += ".bin"
			}
			att, serr := iolayers.SaveUpload(c.database, data, finalName, "wechat",
				mimeType, c.cfg.WechatMediaDir)
			if serr != nil {
				failures = append(failures, fmt.Sprintf("%s: %v", name, serr))
				return
			}
			tokens = append(tokens, att.Token)
			received = append(received, map[string]any{
				"name": att.OrigName, "local_path": att.LocalPath,
				"url": strAny(m, "url"), "mime": mimeType, "size": att.Size,
			})
			logfGlobal("入站图片已落盘 %s（%d 字节）", att.LocalPath, att.Size)
		}()
	}
	return tokens, failures, received
}

// IngestMessage 把一条归一化微信消息转成调度器任务，投进现有任务队列。
func (c *Channel) IngestMessage(payload map[string]any, source string) {
	msgID, _ := payload["msg_id"].(string)
	if c.isDup(msgID) {
		return
	}
	text, media := ParseWechatPayload(payload)
	tokens, failures, received := c.downloadMedia(media)
	if len(received) > 0 {
		text = strings.TrimRight(text, " \n\t") + "\n\n" + receivedNote(received)
	}
	if len(failures) > 0 {
		note := fmt.Sprintf("（提示：有 %d 个图片/附件未能接收：%s）", len(failures), strings.Join(failures, "；"))
		text = strings.TrimRight(text, " \n\t") + "\n\n" + note
	}
	if strings.TrimSpace(text) == "" && len(tokens) == 0 {
		msgType := strings.ToLower(strAny(payload, "msg_type"))
		if len(media) > 0 || contains([]string{"image", "picture", "file", "video", "voice"}, msgType) {
			text = "（提示：收到一条微信图片/媒体消息，但未能下载到本地——" +
				"可能是图片链接已过期或桥接服务未落盘。请重新发送，或改用文字描述内容）"
		} else {
			logfGlobal("空消息且非媒体类型，忽略")
			return
		}
	}
	// 所有渠道共享同一会话，忽略外部传入的 session_id。
	sessionID := SessionID
	from := strAny(payload, "from")
	binding := map[string]any{
		"to":            orDefaultStr(from, strAny(payload, "to")),
		"from":          from,
		"msg_type":      strAny(payload, "msg_type"),
		"context_token": strAny(payload, "context_token"),
	}
	c.mu.Lock()
	c.bindings[sessionID] = binding
	if _, ok := c.lastMessageID[sessionID]; !ok {
		if maxID, err := c.database.GetMaxMessageID(sessionID); err == nil {
			c.lastMessageID[sessionID] = maxID
		}
	}
	queue := c.queue
	transport := c.transport
	c.mu.Unlock()
	c.saveReplyBinding(binding)
	// 新的微信入站消息 = 平台签发了新 context_token：立即复位 ret=-2 退避。
	c.mu.Lock()
	c.resetQuotaBackoff("收到新的微信入站消息（新 context_token）")
	c.mu.Unlock()
	if transport != nil {
		transport.OnInbound(payload)
	}
	logfGlobal("入站消息 source=%s session=%s to=%s: %.120s", source, sessionID,
		strAny(binding, "to"), text)
	if queue == nil {
		logfGlobal("任务队列未就绪，消息丢弃")
		return
	}
	if _, err := queue.CreateTask(sessionID, text, "", tokens, "wechat"); err != nil {
		logfGlobal("任务创建失败（忽略）: %v", err)
	}
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// ---------- 出站：增量轮询 assistant 回复 → transport 发回微信 ----------

func (c *Channel) outboundLoop() {
	defer c.wg.Done()
	for {
		if !sleepChan(c.stopCh, time.Duration(c.cfg.WechatPollInterval*float64(time.Second))) {
			return
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.lastError = fmt.Sprintf("推送失败: %v", r)
					logfGlobal("%s", c.lastError)
				}
			}()
			// 连接健康才进入出站；ret=-2 的退避暂停在 pushPendingReplies 内部处理
			if c.ensureConnected() {
				c.pushPendingReplies()
			}
		}()
	}
}

// mergeGroups 待发即时回复分组：达到合并阈值时并为一组（省 context_token 配额）。
func (c *Channel) mergeGroups(candidates []*db.Message) [][]*db.Message {
	threshold := c.cfg.WechatBacklogMergeThreshold
	if threshold >= 2 && len(candidates) >= threshold {
		return [][]*db.Message{candidates}
	}
	groups := make([][]*db.Message, 0, len(candidates))
	for _, row := range candidates {
		groups = append(groups, []*db.Message{row})
	}
	return groups
}

// mergeText 多条待发回复合并为一条：完整保留原文，仅加序号/时间/分隔线。
func mergeText(group []*db.Message) string {
	var parts []string
	for i, row := range group {
		hhmm := ""
		if len(row.CreatedAt) >= 16 {
			hhmm = row.CreatedAt[11:16]
		}
		head := fmt.Sprintf("〔%d〕%s", i+1, hhmm)
		parts = append(parts, fmt.Sprintf("%s\n%s", head, strings.TrimSpace(row.Content)))
	}
	header := fmt.Sprintf("（微信通道积压 %d 条回复，已合并为一条）", len(group))
	return header + "\n\n" + strings.Join(parts, "\n\n――――――――――\n\n")
}

// sendGroup 发送一组待发回复：先正文后附件，正文发送成功即算送达并推进水位。
func (c *Channel) sendGroup(sessionID string, binding map[string]any, group []*db.Message) error {
	c.mu.Lock()
	transport := c.transport
	c.mu.Unlock()
	if transport == nil {
		return fmt.Errorf("接入层未就绪")
	}
	to, _ := binding["to"].(string)
	text := strings.TrimSpace(group[0].Content)
	if len(group) > 1 {
		text = mergeText(group)
	}
	if err := transport.SendText(to, text); err != nil {
		return err
	}
	ids := make([]int64, 0, len(group))
	for _, r := range group {
		ids = append(ids, r.ID)
	}
	mergedNote := ""
	if len(group) > 1 {
		mergedNote = fmt.Sprintf("（%d 条合并为 1 条，省 %d 条配额）", len(group), len(group)-1)
	}
	logfGlobal("channel=wechat 文本发送请求成功 session=%s ids=%v%s", sessionID, ids, mergedNote)
	// 出站附件：仅 direction=outbound 的挂载附件随回复下发
	var atts []*db.Attachment
	for _, row := range group {
		if rows, err := c.database.AttachmentsForMessage(row.ID); err == nil {
			for i := range rows {
				if rows[i].Direction == "outbound" {
					atts = append(atts, &rows[i])
				}
			}
		}
	}
	for _, att := range atts {
		if err := transport.SendFile(to, att.LocalPath, att.OrigName, att.Mime); err != nil {
			logfGlobal("附件下发失败 session=%s %s: %v", sessionID, att.OrigName, err)
			notice := fmt.Sprintf("附件 %s 发送失败，请在 Web 页面下载。", att.OrigName)
			if nerr := transport.SendText(to, notice); nerr != nil {
				logfGlobal("附件失败提示发送失败 session=%s: %v", sessionID, nerr)
			}
		}
	}
	// 正文已送达：推进水位、累计计数，并复位 ret=-2 退避。
	c.mu.Lock()
	if group[len(group)-1].ID > c.lastMessageID[sessionID] {
		c.lastMessageID[sessionID] = group[len(group)-1].ID
	}
	if n, ok := c.stats["sent_total"].(float64); ok {
		c.stats["sent_total"] = n + float64(len(group))
	} else {
		c.stats["sent_total"] = len(group)
	}
	if len(group) > 1 {
		if n, ok := c.stats["merged_flushes"].(float64); ok {
			c.stats["merged_flushes"] = n + 1
		} else {
			c.stats["merged_flushes"] = 1
		}
		if n, ok := c.stats["merged_messages_total"].(float64); ok {
			c.stats["merged_messages_total"] = n + float64(len(group))
		} else {
			c.stats["merged_messages_total"] = len(group)
		}
	}
	c.saveOutboundPolicyState()
	if c.quotaPausedRemaining() > 0 || c.quotaBackoffLevel > 0 {
		logfGlobal("channel=wechat 发送恢复成功，ret=-2 退避已复位")
	}
	c.quotaBackoffLevel = 0
	c.quotaPausedUntil = time.Time{}
	c.mu.Unlock()
	c.saveReplyBinding(binding)
	return nil
}

// pushPendingReplies 微信出站投递：分诊（抑制推送类 / 丢弃超龄）→ 合并 → 逐组发送。
func (c *Channel) pushPendingReplies() {
	c.mu.Lock()
	transport := c.transport
	if transport == nil || len(c.bindings) == 0 {
		c.mu.Unlock()
		return
	}
	bindings := map[string]map[string]any{}
	for sid, b := range c.bindings {
		bindings[sid] = b
	}
	watermarks := map[string]int64{}
	for sid, wm := range c.lastMessageID {
		watermarks[sid] = wm
	}
	c.mu.Unlock()
	c.mu.Lock()
	c.pendingImmediate = 0
	c.mu.Unlock()
	for sessionID, binding := range bindings {
		watermark := watermarks[sessionID]
		rows, err := c.database.GetMessagesAfter(watermark, sessionID, 200)
		if err != nil || len(rows) == 0 {
			continue
		}
		sent := watermark
		var candidates []*db.Message
		var suppressed, dropped []*db.Message
		for i := range rows {
			row := &rows[i]
			if row.Role != "assistant" {
				if row.ID > sent {
					sent = row.ID
				}
				continue
			}
			text := strings.TrimSpace(row.Content)
			if text == "" || strings.HasPrefix(text, SilentMark) {
				if row.ID > sent { // 静默回复不推送，但推进水位
					sent = row.ID
				}
				continue
			}
			if c.cfg.WechatImmediateReplyOnly && strings.TrimSpace(row.Channel) != ImmediateReplyChannel {
				// 推送类事件：不再推微信（钉钉/Web 全渠道推送不受影响）。
				suppressed = append(suppressed, row)
				if row.ID > sent {
					sent = row.ID
				}
				continue
			}
			if replyAgeS(row) > float64(c.cfg.WechatReplyMaxAgeS) {
				// 超过保鲜期的积压回复：放弃，避免几小时前的旧回复突兀送达。
				dropped = append(dropped, row)
				if row.ID > sent {
					sent = row.ID
				}
				continue
			}
			candidates = append(candidates, row)
		}
		if len(suppressed) > 0 {
			c.mu.Lock()
			if n, ok := c.stats["suppressed_total"].(float64); ok {
				c.stats["suppressed_total"] = n + float64(len(suppressed))
			} else {
				c.stats["suppressed_total"] = len(suppressed)
			}
			c.saveOutboundPolicyState()
			c.mu.Unlock()
			channels := map[string]bool{}
			for _, r := range suppressed {
				channels[r.Channel] = true
			}
			logfGlobal("channel=wechat 抑制推送类消息 %d 条 session=%s（渠道: %v；钉钉/Web 不受影响）",
				len(suppressed), sessionID, keysOf(channels))
		}
		if len(dropped) > 0 {
			c.mu.Lock()
			if n, ok := c.stats["dropped_stale_total"].(float64); ok {
				c.stats["dropped_stale_total"] = n + float64(len(dropped))
			} else {
				c.stats["dropped_stale_total"] = len(dropped)
			}
			c.saveOutboundPolicyState()
			c.mu.Unlock()
			for _, r := range dropped {
				logfGlobal("channel=wechat 放弃过期即时回复 session=%s id=%d 渠道=%s 年龄=%.0fs"+
					"（超过保鲜期 %ds；内容仍可在 Web/钉钉 查看）",
					sessionID, r.ID, r.Channel, replyAgeS(r), c.cfg.WechatReplyMaxAgeS)
			}
		}
		if sent > watermark {
			c.mu.Lock()
			c.lastMessageID[sessionID] = sent
			c.mu.Unlock()
			c.saveReplyBinding(binding)
		}
		c.mu.Lock()
		c.pendingImmediate += len(candidates)
		c.mu.Unlock()
		if len(candidates) == 0 {
			continue
		}
		if remaining := c.quotaPausedRemaining(); remaining > 0 {
			// ret=-2 退避暂停中：不发送、不做无效重试；候选保留在队列。
			if time.Since(c.pauseLogAt) >= 60*time.Second {
				c.pauseLogAt = time.Now()
				logfGlobal("channel=wechat 出站退避暂停中（剩余 %.0fs），暂缓 %d 条待发即时回复 session=%s",
					remaining, len(candidates), sessionID)
			}
			continue
		}
		// 单次 flush 最多 10 组（与单 token ~10 条配额对齐），其余留队列。
		groups := c.mergeGroups(candidates)
		if len(groups) > 10 {
			groups = groups[:10]
		}
		flushed := 0
		for idx, group := range groups {
			if idx > 0 {
				time.Sleep(300 * time.Millisecond) // 组间限速，避免连发触发风控
			}
			if err := c.sendGroup(sessionID, binding, group); err != nil {
				if QuotaExhausted(err) {
					// ret=-2：平台配额耗尽 —— 退避暂停，不标记断开。
					c.enterQuotaBackoff(group[len(group)-1].ID, err)
				} else {
					// 其他错误保持既有行为：记录 + 标记断开，下一轮重试。
					c.lastError = fmt.Sprintf("回复推送失败: %v", err)
					logfGlobal("channel=wechat 回复推送失败 session=%s id=%d: %v",
						sessionID, group[len(group)-1].ID, err)
					transport.MarkDisconnected()
				}
				break
			}
			flushed += len(group)
		}
		if flushed > 0 {
			logfGlobal("channel=wechat 队列 flush 成功 %d 条 session=%s", flushed, sessionID)
		}
	}
}

func keysOf(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// HandleHTTPCallback 处理 /api/wechat/callback 的归一化消息。
func (c *Channel) HandleHTTPCallback(body map[string]any) map[string]any {
	c.mu.Lock()
	enabled := c.enabled
	callbackToken := c.cfg.WechatCallbackToken
	c.mu.Unlock()
	if !enabled {
		return map[string]any{"error": "微信通道未启用（WECHAT_ENABLED=0 或 WECHAT_TRANSPORT=none）"}
	}
	if callbackToken != "" && strAny(body, "token") != callbackToken {
		return map[string]any{"error": "token 校验失败"}
	}
	c.IngestMessage(body, "http-callback")
	return map[string]any{"ok": true, "status": "accepted"}
}

// QRCodeStatus 登录二维码 / 登录态（ilink 接入层用；其它接入层返回不适用）。
func (c *Channel) QRCodeStatus() map[string]any {
	st := c.Status()
	if c.cfg.WechatTransport != "ilink" {
		loginStatus, _ := st["login_status"].(string)
		if loginStatus == "" {
			loginStatus = "idle"
		}
		return map[string]any{
			"supported": false,
			"message":   "仅 WECHAT_TRANSPORT=ilink 时由后端生成登录二维码",
			"qr_url":    nil, "login_status": loginStatus,
		}
	}
	connected, _ := st["ilink_connected"].(bool)
	loginStatus, _ := st["login_status"].(string)
	if loginStatus == "" {
		loginStatus = "idle"
	}
	msg := "请用手机微信扫描二维码（或点开链接）完成授权"
	if connected {
		msg = "已扫码登录，长轮询收发中"
	}
	return map[string]any{
		"supported": true, "enabled": st["enabled"],
		"qr_url": st["qr_url"], "login_status": loginStatus,
		"ilink_connected": connected, "note": st["note"], "message": msg,
	}
}

// RefreshQRCode 手动刷新登录二维码。
func (c *Channel) RefreshQRCode() map[string]any {
	if c.cfg.WechatTransport != "ilink" {
		return map[string]any{"ok": false, "message": "仅 ilink 接入层支持二维码刷新"}
	}
	c.mu.Lock()
	transport := c.transport
	c.mu.Unlock()
	if transport == nil {
		return map[string]any{"ok": false, "message": "通道未启动：请先设置 WECHAT_ENABLED=1 并重启服务"}
	}
	result := transport.RefreshQR()
	st := c.Status()
	result["qr_url"] = st["qr_url"]
	result["login_status"] = st["login_status"]
	return result
}
