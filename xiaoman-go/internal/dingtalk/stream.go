// stream.go Stream 长连接 + 消息入站 + 出站推送（对应 dingtalk.py 主体）。
package dingtalk

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	stream "github.com/open-dingtalk/dingtalk-stream-sdk-go/client"
	"github.com/open-dingtalk/dingtalk-stream-sdk-go/payload"

	"xiaoman/internal/db"
	"xiaoman/internal/iolayers"
)

// streamLoop Stream 长连接（官方 SDK：gettoken → gateway 订阅 → WebSocket，自带协议实现）。
func (c *Channel) streamLoop() {
	defer c.wg.Done()
	backoff := time.Second
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}
		cfg := c.cfg
		client := stream.NewStreamClient(
			stream.WithAppCredential(stream.NewAppCredentialConfig(cfg.DingtalkAppKey, cfg.DingtalkAppSecret)),
			stream.WithSubscription("CALLBACK", TopicRobot, c.onFrame),
			stream.WithUserAgent(&stream.UserAgentConfig{UserAgent: "xiaoman-go"}),
		)
		ctx, cancel := context.WithCancel(context.Background())
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-c.stopCh:
				cancel()
			case <-stopWatch:
			}
		}()
		// ⚠️ SDK 的 Start 只负责建连并在内部起 processLoop，随后立即返回 nil；
		// 它并不阻塞等待连接结束。早期实现把 Start 返回当成“连接断开”并立刻
		// Close，导致连接只存活 1~2 秒、每 2/4/8/16s 重连一次、收不到任何消息。
		err := client.Start(ctx)
		if err == nil {
			c.mu.Lock()
			c.Connected = true
			c.LastError = ""
			c.mu.Unlock()
			logf("Stream 连接已建立，等待机器人消息…")
			// SDK 内置 AutoReconnect（断线后自行重连），这里只需等到停机。
			<-ctx.Done()
			// 停机：先清空凭据，让 SDK 内部可能正在进行的重连无法再建连，
			// 避免 Stop 之后残留一条僵尸长连接导致重复收消息；再关闭当前连接。
			client.AppCredential = &stream.AppCredentialConfig{}
			close(stopWatch)
			cancel()
			client.Close()
			c.mu.Lock()
			c.Connected = false
			c.mu.Unlock()
			return
		}
		close(stopWatch)
		cancel()
		client.Close()
		c.mu.Lock()
		c.Connected = false
		c.LastError = err.Error()
		c.mu.Unlock()
		if !c.sleep(backoff) {
			return
		}
		backoff *= 2
		if backoff > 60*time.Second {
			backoff = 60 * time.Second
		}
		logf("连接失败，%s 后重连：%v", backoff, err)
	}
}

// onFrame Stream 回调帧处理（拿原始 data JSON，保留图片/文件等全部字段）。
func (c *Channel) onFrame(ctx context.Context, df *payload.DataFrame) (*payload.DataFrameResponse, error) {
	if df != nil && df.Type == "SYSTEM" {
		// SDK 自行处理 ping/keepalive；系统帧不进消息链路
		resp := payload.NewSuccessDataFrameResponse()
		resp.SetData(`{"status":"SUCCESS"}`)
		return resp, nil
	}
	var dataStr string
	if df != nil {
		dataStr = df.Data
	}
	c.onRobotMessage(df.Headers, dataStr)
	resp := payload.NewSuccessDataFrameResponse()
	resp.SetData(`{"status":"SUCCESS"}`)
	return resp, nil
}

// onRobotMessage 入站机器人消息（Stream 回调，data 为 JSON 字符串）。
func (c *Channel) onRobotMessage(headers payload.DataFrameHeader, data string) {
	var msg map[string]any
	if err := json.Unmarshal([]byte(data), &msg); err != nil {
		logf("回调 data 非 JSON，丢弃：%.120s", data)
		return
	}
	msgID := ""
	if s, ok := msg["msgId"].(string); ok {
		msgID = s
	} else if s, ok := msg["MsgId"].(string); ok {
		msgID = s
	} else if headers != nil && headers.Get("messageId") != "" {
		msgID = headers.Get("messageId")
	}
	if msgID != "" {
		c.mu.Lock()
		if c.seenMsgIDSet[msgID] {
			c.mu.Unlock()
			return // 服务端重推去重
		}
		c.seenMsgIDSet[msgID] = true
		c.seenMsgIDs = append(c.seenMsgIDs, msgID)
		if len(c.seenMsgIDs) > 500 {
			for _, old := range c.seenMsgIDs[:100] {
				delete(c.seenMsgIDSet, old)
			}
			c.seenMsgIDs = c.seenMsgIDs[100:]
		}
		c.mu.Unlock()
	}
	c.IngestMessage(msg, "stream")
}

// extractText 提取消息文本（Stream content.text / richText；HTTP 回调 text / content）。
func extractText(msg map[string]any) string {
	content := asContentDict(msg["content"])
	if content == nil {
		if s, ok := msg["content"].(string); ok {
			if strings.HasPrefix(strings.TrimLeft(s, " "), "{") {
				content = asContentDict(s)
			} else {
				return s
			}
		}
	}
	if content != nil {
		if inner, ok := content["text"].(map[string]any); ok {
			if s, _ := inner["content"].(string); s != "" {
				return s
			}
		}
		if s, ok := content["content"].(string); ok && s != "" {
			return s
		}
		if rt, ok := content["richText"].([]any); ok {
			var parts []string
			for _, i := range rt {
				if im, ok := i.(map[string]any); ok {
					if s, _ := im["text"].(string); s != "" && !hasAnyKey(im, downloadCodeKeys) {
						parts = append(parts, s)
					}
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, "")
			}
		}
	}
	if text, ok := msg["text"].(map[string]any); ok {
		if s, _ := text["content"].(string); s != "" {
			return s
		}
	}
	if s, ok := msg["text"].(string); ok {
		return s
	}
	return ""
}

func hasAnyKey(m map[string]any, keys []string) bool {
	for _, k := range keys {
		if _, ok := m[k]; ok {
			return true
		}
	}
	return false
}

// extractFiles 提取消息中的文件/媒体附件描述（downloadCode 或直链 URL + 文件名）。
func extractFiles(msg map[string]any) []map[string]string {
	content := asContentDict(msg["content"])
	var candidates []any
	if content != nil {
		if inner, ok := content["content"].([]any); ok {
			candidates = append(candidates, inner...)
		} else if inner, ok := content["content"].(map[string]any); ok {
			candidates = append(candidates, inner)
		} else if s, ok := content["content"].(string); ok {
			if obj := asContentDict(s); obj != nil {
				candidates = append(candidates, obj)
			}
		}
		if rt, ok := content["richText"].([]any); ok {
			candidates = append(candidates, rt...)
		} else if rt, ok := content["richText"].(string); ok {
			var parsed []any
			if json.Unmarshal([]byte(rt), &parsed) == nil {
				candidates = append(candidates, parsed...)
			}
		}
		candidates = append(candidates, content)
	}
	for _, key := range []string{"media", "richText"} {
		if v, ok := msg[key].([]any); ok {
			candidates = append(candidates, v...)
		}
	}
	var files []map[string]string
	seenCodes := map[string]bool{}
	for _, cand := range candidates {
		c, ok := cand.(map[string]any)
		if !ok {
			continue
		}
		mtype := strings.ToLower(strAny(c, "type"))
		code := ""
		for _, dk := range downloadCodeKeys {
			if val, _ := c[dk].(string); strings.TrimSpace(val) != "" {
				code = strings.TrimSpace(val)
				break
			}
		}
		name, _ := c["fileName"].(string)
		if name == "" {
			name, _ = c["name"].(string)
		}
		if name == "" {
			name, _ = c["filename"].(string)
		}
		var dlURL string
		for _, key := range urlKeys {
			if val, _ := c[key].(string); strings.HasPrefix(val, "http://") || strings.HasPrefix(val, "https://") {
				dlURL = val
				break
			}
		}
		if code != "" {
			if seenCodes[code] {
				continue
			}
			seenCodes[code] = true
			display := mtype
			if display == "" {
				display = "image"
			}
			fn := name
			if fn == "" {
				fn = "dingtalk_" + display
			}
			files = append(files, map[string]string{
				"download_code": code, "filename": fn, "type": display,
			})
		} else if dlURL != "" {
			ext := firstN(strings.SplitN(lastSegment(dlURL, "."), "?", 2)[0], 8)
			fn := name
			if fn == "" {
				if ext == "" {
					ext = "bin"
				}
				fn = "dingtalk_media." + ext
			}
			files = append(files, map[string]string{
				"url": dlURL, "filename": fn,
				"type": orDefault(mtype, "image"),
			})
		}
	}
	return files
}

func lastSegment(s, sep string) string {
	if idx := strings.LastIndex(s, sep); idx >= 0 {
		return s[idx+1:]
	}
	return s
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func looksLikeMedia(msg map[string]any) bool {
	msgtype := strings.ToLower(strAny(msg, "msgtype"))
	if msgtype == "" {
		msgtype = strings.ToLower(strAny(msg, "type"))
	}
	switch msgtype {
	case "picture", "image", "file", "audio", "video", "media", "richtext", "photo":
		return true
	}
	content := asContentDict(msg["content"])
	if content != nil {
		ctype := strings.ToLower(strAny(content, "type"))
		switch ctype {
		case "picture", "image", "file", "audio", "video", "media", "pic", "richtext":
			return true
		}
		if hasAnyKey(content, append(append([]string{}, urlKeys...), downloadCodeKeys...)) {
			return true
		}
		if _, ok := content["richText"]; ok {
			return true
		}
	}
	if _, ok := msg["media"].([]any); ok {
		return true
	}
	if _, ok := msg["richText"].([]any); ok {
		return true
	}
	return len(extractFiles(msg)) > 0
}

// payloadShape 脱敏的 payload 结构串（媒体字段优先，值截断并去 URL/token）。
func payloadShape(msg map[string]any) string {
	mediaKeys := append([]string{"msgtype", "content", "text", "media", "richText",
		"picture", "picPath"}, downloadCodeKeys...)
	var shape func(v any, depth int) string
	shape = func(v any, depth int) string {
		if depth > 4 {
			return "…"
		}
		switch t := v.(type) {
		case map[string]any:
			keys := make([]string, 0, len(t))
			for k := range t {
				keys = append(keys, k)
			}
			for i := 1; i < len(keys); i++ { // 媒体字段排前
				for j := i; j > 0; j-- {
					a := !contains(mediaKeys, keys[j-1])
					b := !contains(mediaKeys, keys[j])
					if a && !b {
						keys[j-1], keys[j] = keys[j], keys[j-1]
					} else {
						break
					}
				}
			}
			if len(keys) > 30 {
				keys = keys[:30]
			}
			parts := make([]string, 0, len(keys))
			for _, k := range keys {
				parts = append(parts, k+":"+shape(t[k], depth+1))
			}
			return "{" + strings.Join(parts, ",") + "}"
		case []any:
			if len(t) == 0 {
				return "list[0]"
			}
			return fmt.Sprintf("list[%d][%s]", len(t), shape(t[0], depth+1))
		case string:
			return fmt.Sprintf("str(%d)=%.60q", len(t), SanitizeMediaError(fmt.Errorf("%s", t)))
		case float64:
			return "float"
		case bool:
			return "bool"
		case nil:
			return "null"
		default:
			return fmt.Sprintf("%T", v)
		}
	}
	return firstN(shape(msg, 0), 1200)
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func strAny(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// downloadRobotFile 下载机器人收到的文件：先换下载链接，再拉取字节。
func (c *Channel) downloadRobotFile(downloadCode string) ([]byte, string, error) {
	if c.cfg.DingtalkRobotCode == "" {
		return nil, "", fmt.Errorf("DINGTALK_ROBOT_CODE 未配置，无法下载入站附件")
	}
	token, err := c.accessToken(false)
	if err != nil {
		return nil, "", err
	}
	body, _ := json.Marshal(map[string]string{
		"downloadCode": downloadCode, "robotCode": c.cfg.DingtalkRobotCode,
	})
	req, _ := http.NewRequest("POST", c.cfg.DingtalkAPIBase+"/v1.0/robot/messageFiles/download",
		bytes.NewReader(body))
	req.Header.Set("x-acs-dingtalk-access-token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("messageFiles/download HTTP %d: %.200s", resp.StatusCode, raw)
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return nil, "", fmt.Errorf("messageFiles/download 返回非 JSON: %.200s", raw)
	}
	dlURL, _ := data["downloadUrl"].(string)
	if ec := data["errcode"]; ec != nil && ec != float64(0) && ec != "0" || dlURL == "" {
		return nil, "", fmt.Errorf("messageFiles/download 未返回 downloadUrl: %.200s", raw)
	}
	fileResp, err := c.http.Get(dlURL)
	if err != nil {
		return nil, "", err
	}
	defer fileResp.Body.Close()
	if fileResp.StatusCode >= 400 {
		return nil, "", fmt.Errorf("附件下载 HTTP %d", fileResp.StatusCode)
	}
	content, _ := io.ReadAll(fileResp.Body)
	ctype := strings.SplitN(fileResp.Header.Get("Content-Type"), ";", 2)[0]
	if ctype == "" {
		ctype = "application/octet-stream"
	}
	return content, ctype, nil
}

// downloadInboundFiles 把消息里的钉钉附件逐个下载落盘到 data/media/（best-effort）。
func (c *Channel) downloadInboundFiles(msg map[string]any) (
	[]*iolayers.Attachment, []string, []map[string]any) {
	var out []*iolayers.Attachment
	var failures []string
	var received []map[string]any
	for _, f := range extractFiles(msg) {
		name := f["filename"]
		if name == "" {
			name = "未命名附件"
		}
		code := f["download_code"]
		func() {
			defer func() {
				if r := recover(); r != nil {
					failures = append(failures, fmt.Sprintf("%s: %v", name, r))
				}
			}()
			var data []byte
			var mimeType string
			var err error
			if code != "" {
				data, mimeType, err = c.downloadRobotFile(code)
			} else {
				resp, gerr := c.http.Get(f["url"])
				if gerr != nil {
					err = gerr
				} else {
					defer resp.Body.Close()
					if resp.StatusCode >= 400 {
						err = fmt.Errorf("直链下载 HTTP %d", resp.StatusCode)
					} else {
						data, _ = io.ReadAll(resp.Body)
						mimeType = strings.SplitN(resp.Header.Get("Content-Type"), ";", 2)[0]
						if mimeType == "" {
							mimeType = "application/octet-stream"
						}
					}
				}
			}
			if err != nil {
				reason := SanitizeMediaError(err)
				failures = append(failures, name+": "+reason)
				logf("入站附件下载失败 name=%s code=%.16s… 原因: %s", name, code, reason)
				return
			}
			finalName := ensureExt(name, mimeType)
			att, serr := iolayers.SaveUpload(c.database, data, finalName, "dingtalk",
				mimeType, c.cfg.MediaDir)
			if serr != nil {
				failures = append(failures, name+": "+SanitizeMediaError(serr))
				return
			}
			out = append(out, att)
			received = append(received, map[string]any{
				"name": att.OrigName, "local_path": att.LocalPath,
				"download_code": code, "mime": mimeType, "size": att.Size,
			})
			logf("入站附件已落盘 %s（%d 字节）", att.LocalPath, att.Size)
		}()
	}
	return out, failures, received
}

func receivedMediaNote(received []map[string]any) string {
	lines := []string{"[收到图片/附件]（已下载到本地，可直接读取下列路径）"}
	for _, r := range received {
		lines = append(lines,
			"- 本地路径："+strAny(r, "local_path"),
			fmt.Sprintf("- 文件名：%s（%s，%v 字节）", strAny(r, "name"), strAny(r, "mime"), r["size"]))
		if code := strAny(r, "download_code"); code != "" {
			lines = append(lines, "- downloadCode："+code)
		}
	}
	return strings.Join(lines, "\n")
}

// IngestMessage 把一条钉钉机器人消息转成调度器用户消息，投进现有任务队列。
func (c *Channel) IngestMessage(msg map[string]any, source string) {
	text := extractText(msg)
	atts, failures, received := c.downloadInboundFiles(msg)
	var tokens []string
	for _, a := range atts {
		tokens = append(tokens, a.Token)
	}
	if len(received) > 0 {
		text = strings.TrimRight(text, " \n\t") + "\n\n" + receivedMediaNote(received)
	}
	if len(failures) > 0 {
		note := fmt.Sprintf("（提示：有 %d 个图片/附件未能接收：%s）", len(failures), strings.Join(failures, "；"))
		text = strings.TrimRight(text, " \n\t") + "\n\n" + note
	}
	if strings.TrimSpace(text) == "" && len(tokens) == 0 {
		// 绝不整条静默。媒体类消息降级为提示文本继续入队；真正的空消息才忽略。
		if looksLikeMedia(msg) {
			logf("媒体消息但未提取到文字/附件，降级为提示文本继续处理。payload结构: %s", payloadShape(msg))
			text = "（提示：收到一条图片/媒体消息，但未能下载到本地——可能是下载码已过期、" +
				"robotCode 未配置或文件下载接口报错。请重新发送图片，或改用文字描述内容）"
		} else {
			logf("无可处理内容的消息，忽略（非媒体类型）。payload结构: %s", payloadShape(msg))
			return
		}
	}
	sessionID := c.cfg.SharedSessionID
	sender := strAny(msg, "senderStaffId")
	if sender == "" {
		sender = strAny(msg, "SenderStaffId")
	}
	if sender == "" {
		sender = strAny(msg, "senderId")
	}
	if sender == "" {
		sender = strAny(msg, "SenderId")
	}
	nick := strAny(msg, "senderNick")
	if nick == "" {
		nick = strAny(msg, "SenderNick")
	}
	if len(c.cfg.DingtalkAllowedSenders) > 0 && !contains(c.cfg.DingtalkAllowedSenders, sender) {
		logf("发送者不在白名单，忽略 sender=%s", sender)
		return
	}
	c.bindSession(sessionID, msg)
	c.mu.Lock()
	if _, ok := c.lastMessageID[sessionID]; !ok {
		if maxID, err := c.database.GetMaxMessageID(sessionID); err == nil {
			c.lastMessageID[sessionID] = maxID
		}
	}
	queue := c.queue
	c.mu.Unlock()
	// 钉钉群里 @机器人 的文本形如 "@机器人 帮我…"，去掉 @ 前缀
	taskContent := StripAtPrefix(text)
	logf("入站消息 source=%s session=%s from=%s: %.120s", source, sessionID,
		orDefault(nick, sender), taskContent)
	if queue == nil {
		logf("任务队列未就绪，消息丢弃")
		return
	}
	if _, err := queue.CreateTask(sessionID, taskContent, "", tokens, "dingtalk"); err != nil {
		logf("任务创建失败（忽略）: %v", err)
	}
}

// bindSession 记录会话绑定（conversation_type / staff_id / webhook 等）。
func (c *Channel) bindSession(sessionID string, msg map[string]any) {
	convType := strAny(msg, "conversationType")
	if convType == "" {
		convType = strAny(msg, "ConversationType")
	}
	staffID := strAny(msg, "senderStaffId")
	if staffID == "" {
		staffID = strAny(msg, "SenderStaffId")
	}
	if staffID == "" {
		staffID = strAny(msg, "senderId")
	}
	if staffID == "" {
		staffID = strAny(msg, "SenderId")
	}
	openConvID := strAny(msg, "openConversationId")
	if openConvID == "" {
		openConvID = strAny(msg, "OpenConversationId")
	}
	if openConvID == "" {
		openConvID = strAny(msg, "conversationId")
	}
	if openConvID == "" {
		openConvID = strAny(msg, "ConversationId")
	}
	webhook := strAny(msg, "sessionWebhook")
	if webhook == "" {
		webhook = strAny(msg, "SessionWebhook")
	}
	c.mu.Lock()
	c.bindings[sessionID] = map[string]any{
		"conversation_type": convType, "staff_id": staffID,
		"sender_nick":          strAny(msg, "senderNick"), // 覆盖前先取 SenderNick
		"open_conversation_id": openConvID, "session_webhook": webhook,
	}
	if v := strAny(msg, "SenderNick"); v != "" {
		c.bindings[sessionID]["sender_nick"] = v
	}
	data := c.bindings
	c.mu.Unlock()
	saveBindings(c.cfg, data)
}

// ---------- 出站：增量轮询 assistant 回复 → 推回钉钉 ----------

func (c *Channel) outboundLoop() {
	defer c.wg.Done()
	for {
		if !c.sleep(time.Duration(c.cfg.DingtalkPollInterval * float64(time.Second))) {
			return
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					c.mu.Lock()
					c.LastError = fmt.Sprintf("推送失败: %v", r)
					c.mu.Unlock()
					logf("推送失败: %v", r)
				}
			}()
			c.pushPendingReplies()
		}()
	}
}

func (c *Channel) pushPendingReplies() {
	c.mu.Lock()
	sessionIDs := make([]string, 0, len(c.bindings))
	for sid := range c.bindings {
		sessionIDs = append(sessionIDs, sid)
	}
	watermarks := map[string]int64{}
	for sid, wm := range c.lastMessageID {
		watermarks[sid] = wm
	}
	cooldowns := map[string]time.Time{}
	for sid, until := range c.pushCooldown {
		cooldowns[sid] = until
	}
	c.mu.Unlock()
	now := time.Now()
	for _, sessionID := range sessionIDs {
		// 推送失败后短暂冷却，避免同一条消息在失败状态下被每秒重推（刷屏）。
		if until, ok := cooldowns[sessionID]; ok && now.Before(until) {
			continue
		}
		watermark := watermarks[sessionID]
		rows, err := c.database.GetMessagesAfter(watermark, sessionID, 50)
		if err != nil {
			continue
		}
		type pendingItem struct {
			id    int64
			text  string
			atts  []db.Attachment
			quote string
		}
		var pending []pendingItem
		for _, row := range rows {
			if row.Role != "assistant" {
				continue
			}
			if IsSilent(row.Content) {
				continue
			}
			atts, _ := c.database.AttachmentsForMessage(row.ID)
			quote := c.quoteForReply(row)
			pending = append(pending, pendingItem{row.ID, row.Content, atts, quote})
		}
		sentID := watermark
		failed := false
		for _, item := range pending {
			if err := c.pushReply(sessionID, item.text, item.atts, item.quote); err != nil {
				logf("推送失败 session=%s（30s 内不再重试）: %v", sessionID, err)
				failed = true
				break // 失败项及其后内容下轮重试，不丢回复
			}
			if item.id > sentID {
				sentID = item.id
			}
		}
		c.mu.Lock()
		if failed {
			c.pushCooldown[sessionID] = time.Now().Add(30 * time.Second)
		} else {
			delete(c.pushCooldown, sessionID)
		}
		if sentID > watermark {
			c.lastMessageID[sessionID] = sentID
		}
		c.mu.Unlock()
	}
}

// quoteForReply 钉钉引用回复：取被回复的用户消息原文，返回引用块内容。
func (c *Channel) quoteForReply(reply db.Message) string {
	if !c.cfg.DingtalkQuoteReply || reply.ReplyToMessageID == nil || *reply.ReplyToMessageID >= reply.ID {
		return ""
	}
	prev, err := c.database.GetMessage(*reply.ReplyToMessageID)
	if err != nil || prev == nil || prev.SessionID != reply.SessionID || prev.Role != "user" {
		return ""
	}
	content := strings.TrimSpace(prev.Content)
	if content == "" {
		return ""
	}
	flat := strings.Join(strings.Fields(content), " ")
	limit := c.cfg.DingtalkQuoteMaxChars
	if limit < 10 {
		limit = 10
	}
	r := []rune(flat)
	if len(r) > limit {
		flat = string(r[:limit]) + "…"
	}
	return flat
}

// pushReply 推送一条回复（先发附件，再发文本；sessionWebhook → 单聊 → 群聊降级）。
func (c *Channel) pushReply(sessionID, text string, atts []db.Attachment, quote string) error {
	c.mu.Lock()
	binding := c.bindings[sessionID]
	c.mu.Unlock()
	convType := strAny(binding, "conversation_type")
	if quote != "" {
		text = fmt.Sprintf("> 回复：%s\n\n%s", quote, text)
	}
	if len(atts) > 0 {
		var okNames []string
		for i := range atts {
			att := atts[i]
			if err := c.sendFileToBinding(sessionID, binding, &att); err != nil {
				reason := SanitizeMediaError(err)
				logf("附件下发失败: %s: %v", att.OrigName, reason)
				text = strings.TrimRight(text, " \n\t") +
					fmt.Sprintf("\n\n（附件 %s 发送失败：%s；请在 Web 页面下载）", att.OrigName, reason)
			} else {
				okNames = append(okNames, att.OrigName)
			}
		}
		if len(okNames) > 0 {
			text = strings.TrimRight(text, " \n\t") +
				fmt.Sprintf("\n\n📎 文件发送请求已受理：%s", strings.Join(okNames, ", "))
		}
	}
	webhook := strAny(binding, "session_webhook")
	if webhook != "" {
		// 最可靠路径：直接回复入站事件自带的 sessionWebhook；失效时降级发送接口
		if _, werr := c.sendViaWebhook(webhook, text); werr == nil {
			logf("回复已推送(sessionWebhook) session=%s %d 字符", sessionID, len([]rune(text)))
			return nil
		} else {
			logf("sessionWebhook 推送失败，降级走发送接口: %v", werr)
		}
	}
	switch convType {
	case "1": // 单聊
		if _, err := c.SendToUser(strAny(binding, "staff_id"), text); err != nil {
			return err
		}
	case "2": // 群聊
		var at []string
		if c.cfg.DingtalkAtSender && strAny(binding, "staff_id") != "" {
			at = []string{strAny(binding, "staff_id")}
		}
		if _, err := c.SendToGroup(strAny(binding, "open_conversation_id"), text,
			at, strAny(binding, "sender_nick")); err != nil {
			return err
		}
	default:
		return nil
	}
	logf("回复已推送 session=%s %d 字符", sessionID, len([]rune(text)))
	return nil
}

// robotSend 机器人发送 API（oToMessages/groupMessages）。
func (c *Channel) robotSend(path string, body map[string]any) (map[string]any, error) {
	token, err := c.accessToken(false)
	if err != nil {
		return nil, err
	}
	payloadBytes, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", c.cfg.DingtalkAPIBase+path, bytes.NewReader(payloadBytes))
	req.Header.Set("x-acs-dingtalk-access-token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	logf("send %s -> HTTP %d body=%.200q", path, resp.StatusCode, raw)
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return nil, fmt.Errorf("send %s 返回非 JSON（HTTP %d）: %.300s", path, resp.StatusCode, raw)
	}
	// 注意：成功响应里 invalidStaffIdList / filteredStaffIdList 是空数组（非 nil），
	// 早期用 `!= nil` 判断会把「发送成功」误判为失败 → 水位不推进 → 每秒重推同一条消息。
	if sendResponseBad(resp.StatusCode, data) {
		return nil, fmt.Errorf("send %s 失败 HTTP %d: %.300s", path, resp.StatusCode, raw)
	}
	return data, nil
}

// sendResponseBad 判定机器人发送接口是否失败（对齐 app/dingtalk.py 的 _robot_send）。
func sendResponseBad(status int, data map[string]any) bool {
	ec := data["errcode"]
	return status >= 400 ||
		(ec != nil && ec != float64(0) && ec != "0") ||
		(data["code"] != nil && !contains(okCodes, strAny(data, "code"))) ||
		hasItems(data["invalidStaffIdList"]) || hasItems(data["filteredStaffIdList"])
}

// hasItems 判断 JSON 数组是否非空（nil/空数组都视为“没有问题成员”）。
func hasItems(v any) bool {
	if v == nil {
		return false
	}
	if arr, ok := v.([]any); ok {
		return len(arr) > 0
	}
	if s, ok := v.(string); ok {
		return s != "" && s != "[]"
	}
	return true
}

var okCodes = []string{"", "0", "ok", "OK"}

// UploadMedia 上传本地文件为钉钉媒体（/media/upload，type=file），返回 mediaId。
func (c *Channel) UploadMedia(path, mimeType string) (string, error) {
	token, err := c.accessToken(false)
	if err != nil {
		return "", err
	}
	f, err := openFile(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	form := newMultipart(f, filepath.Base(path), mimeType)
	req, _ := http.NewRequest("POST",
		c.cfg.DingtalkOAPIBase+"/media/upload?access_token="+url.QueryEscape(token)+"&type=file",
		form)
	req.Header.Set("Content-Type", formContentType)
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("media/upload HTTP %d: %.200s", resp.StatusCode, raw)
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil {
		return "", fmt.Errorf("media/upload 返回非 JSON: %.200s", raw)
	}
	mediaID, _ := data["media_id"].(string)
	if ec := data["errcode"]; (ec != nil && ec != float64(0) && ec != "0") || mediaID == "" {
		return "", fmt.Errorf("media/upload 失败: %.200s", raw)
	}
	return mediaID, nil
}

// sendFileToBinding 按会话类型给用户发文件（mediaId → sampleFile）。
func (c *Channel) sendFileToBinding(sessionID string, binding map[string]any, att *db.Attachment) error {
	mediaID, err := c.UploadMedia(att.LocalPath, att.Mime)
	if err != nil {
		return err
	}
	convType := strAny(binding, "conversation_type")
	name := att.OrigName
	suffix := strings.TrimPrefix(strings.ToLower(filepath.Ext(name)), ".")
	if suffix == "" {
		suffix = "file"
	}
	param, _ := json.Marshal(map[string]string{
		"mediaId": mediaID, "fileName": name, "fileType": suffix,
	})
	switch convType {
	case "1":
		_, err = c.robotSend("/v1.0/robot/oToMessages/batchSend", map[string]any{
			"robotCode": c.cfg.DingtalkRobotCode,
			"userIds":   []string{strAny(binding, "staff_id")},
			"msgKey":    "sampleFile", "msgParam": string(param),
		})
	case "2":
		_, err = c.robotSend("/v1.0/robot/groupMessages/send", map[string]any{
			"robotCode":          c.cfg.DingtalkRobotCode,
			"openConversationId": strAny(binding, "open_conversation_id"),
			"msgKey":             "sampleFile", "msgParam": string(param),
		})
	default:
		err = fmt.Errorf("未知会话类型 %s，无法发文件", convType)
	}
	if err != nil {
		return err
	}
	logf("附件发送请求已受理 session=%s %s", sessionID, name)
	return nil
}

// SendFile 调度员工具入口：把本机文件作为附件发给该会话的钉钉用户。
func (c *Channel) SendFile(sessionID, path, filename string) (map[string]any, error) {
	cfg := c.cfg
	if !cfg.DingtalkConfigured() {
		return nil, fmt.Errorf("钉钉未配置：需要在 .env / 设置页配置 DINGTALK_APP_KEY、" +
			"DINGTALK_APP_SECRET、DINGTALK_ROBOT_CODE 后才能发文件")
	}
	if !cfg.DingtalkChannelEnabled() {
		return nil, fmt.Errorf("钉钉通道已关闭（dingtalk.enabled=false），无法发送文件")
	}
	p := path
	if strings.HasPrefix(p, "~") {
		if home, err := osUserHome(); err == nil {
			p = joinPath(home, p[1:])
		}
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, fmt.Errorf("文件不存在：%s", p)
	}
	if st.Size() <= 0 {
		return nil, fmt.Errorf("文件为空，钉钉拒绝发送：%s", p)
	}
	if st.Size() > 20*1024*1024 {
		return nil, fmt.Errorf("文件超过钉钉媒体上传上限 20MB（%d 字节）：%s", st.Size(), p)
	}
	c.mu.Lock()
	binding := c.bindings[sessionID]
	c.mu.Unlock()
	if binding == nil {
		return nil, fmt.Errorf("会话 %s 没有钉钉绑定信息（用户可能来自 Web 页面或"+
			"该会话从未在钉钉发过消息），无法确定发送目标；请告知用户文件路径：%s", sessionID, p)
	}
	att := &db.Attachment{
		LocalPath: p,
		OrigName:  orDefault(filename, baseName(p)),
		Mime:      mime.TypeByExtension(strings.ToLower(filepath.Ext(p))),
	}
	if att.Mime == "" {
		att.Mime = "application/octet-stream"
	}
	if err := c.sendFileToBinding(sessionID, binding, att); err != nil {
		logf("文件发送失败 session=%s %s: %s", sessionID, att.OrigName, SanitizeMediaError(err))
		return nil, err
	}
	logf("文件发送请求已受理 session=%s %s（%d 字节）", sessionID, att.OrigName, st.Size())
	return map[string]any{"filename": att.OrigName, "size": st.Size(), "path": p}, nil
}

// SendFileToSession 模块级入口（调度员 send_file 工具用）。
func (c *Channel) SendFileToSession(sessionID, path, filename string) (map[string]any, error) {
	return c.SendFile(sessionID, path, filename)
}

// sendViaWebhook 通过入站事件携带的 sessionWebhook 直接回复（4 种 payload 逐个降级）。
func (c *Channel) sendViaWebhook(webhook, text string) (map[string]any, error) {
	masked := strings.SplitN(webhook, "?", 2)[0] + "?***"
	title := TitleOf(c.cfg, text)
	mdParam, _ := json.Marshal(map[string]string{"title": title, "text": text})
	textParam, _ := json.Marshal(map[string]string{"content": text})
	type payloadT = map[string]any
	payloads := []payloadT{
		{"msgKey": "sampleMarkdown", "msgParam": string(mdParam)},
		{"msgKey": "sampleText", "msgParam": string(textParam)},
		{"msgtype": "markdown", "markdown": map[string]string{"title": title, "text": text}},
		{"msgtype": "text", "text": map[string]string{"content": text}},
	}
	last := ""
	for _, p := range payloads {
		body, _ := json.Marshal(p)
		resp, err := c.http.Post(webhook, "application/json", bytes.NewReader(body))
		if err != nil {
			last = err.Error()
			continue
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		logf("webhook -> HTTP %d body=%.160q url=%s", resp.StatusCode, raw, masked)
		if resp.StatusCode < 400 {
			var data map[string]any
			_ = json.Unmarshal(raw, &data)
			if ec, has := data["errcode"]; !has || ec == nil || ec == float64(0) || ec == "0" {
				return data, nil
			}
			// 300001 = session 不存在（机器人会话已过期）：webhook 永久失效，
			// 清掉绑定，后续直接走 oToMessages/groupMessages，避免每次重试 4 遍。
			if code, _ := data["errcode"].(float64); code == 300001 {
				c.clearSessionWebhook(webhook)
				return nil, fmt.Errorf("sessionWebhook 已失效（300001 session 不存在），已清除该绑定")
			}
		}
		last = fmt.Sprintf("HTTP %d: %.200s", resp.StatusCode, raw)
	}
	return nil, fmt.Errorf("sessionWebhook 回复失败: %s", last)
}

// clearSessionWebhook 清除已失效的 sessionWebhook 绑定（后续直接走发送接口）。
func (c *Channel) clearSessionWebhook(webhook string) {
	c.mu.Lock()
	changed := false
	for sid, b := range c.bindings {
		if strAny(b, "session_webhook") == webhook {
			delete(b, "session_webhook")
			changed = true
			logf("已清除失效 sessionWebhook session=%s", sid)
		}
	}
	data := c.bindings
	c.mu.Unlock()
	if changed {
		saveBindings(c.cfg, data)
	}
}

// SendToUser 单聊推文本/markdown（oToMessages/batchSend）。
func (c *Channel) SendToUser(staffID, text string) (map[string]any, error) {
	if staffID == "" {
		return nil, fmt.Errorf("缺少 staffId，无法单聊推送")
	}
	msgKey, msgParam := "sampleText", mustJSON(map[string]string{"content": text})
	if looksLikeMarkdown(text) {
		msgKey = "sampleMarkdown"
		msgParam = mustJSON(map[string]string{"title": TitleOf(c.cfg, text), "text": text})
	}
	// 注意：单聊批量发送接口是 oToMessages/batchSend（oToMessages/send 不存在）
	return c.robotSend("/v1.0/robot/oToMessages/batchSend", map[string]any{
		"robotCode": c.cfg.DingtalkRobotCode,
		"userIds":   []string{staffID},
		"msgKey":    msgKey, "msgParam": msgParam,
	})
}

// SendToGroup 群聊推文本/markdown（groupMessages），可选 @ 用户。
func (c *Channel) SendToGroup(openConversationID, text string, atUserIDs []string, senderNick string) (map[string]any, error) {
	if openConversationID == "" {
		return nil, fmt.Errorf("缺少 openConversationId，无法群聊推送")
	}
	var msgKey, msgParam string
	if looksLikeMarkdown(text) {
		body := text
		if len(atUserIDs) > 0 && senderNick != "" {
			body = fmt.Sprintf("@%s %s", senderNick, text) // markdown 消息以 @昵称前缀提示归属
		}
		msgKey = "sampleMarkdown"
		msgParam = mustJSON(map[string]string{"title": TitleOf(c.cfg, text), "text": body})
	} else if len(atUserIDs) > 0 {
		msgKey = "sampleText"
		param := map[string]any{"content": text, "atUerIds": atUserIDs, "atDingtalkIds": atUserIDs}
		msgParam = mustJSON(param)
	} else {
		msgKey = "sampleText"
		msgParam = mustJSON(map[string]string{"content": text})
	}
	return c.robotSend("/v1.0/robot/groupMessages/send", map[string]any{
		"robotCode":          c.cfg.DingtalkRobotCode,
		"openConversationId": openConversationID,
		"msgKey":             msgKey, "msgParam": msgParam,
	})
}

// HandleHTTPCallback 处理 /api/dingtalk/callback 的加密回调；返回待加密应答。
func (c *Channel) HandleHTTPCallback(body map[string]any) map[string]any {
	cfg := c.cfg
	if cfg.DingtalkCallbackToken == "" || cfg.DingtalkCallbackAESKey == "" {
		return map[string]any{"error": "钉钉 HTTP 回调模式未配置（DINGTALK_CALLBACK_TOKEN/AES_KEY）"}
	}
	encrypt, _ := body["encrypt"].(string)
	signature, _ := body["msg_signature"].(string)
	timestamp := fmt.Sprintf("%v", body["timeStamp"])
	expect := CallbackSignature(timestamp, cfg.DingtalkCallbackToken)
	if signature != expect {
		return map[string]any{"error": "签名校验失败"}
	}
	if encrypt == "" {
		return map[string]any{"error": "缺少 encrypt 字段"}
	}
	plain, err := CallbackDecrypt(cfg, encrypt)
	if err != nil {
		return map[string]any{"error": fmt.Sprintf("解密失败: %v", err)}
	}
	var msg map[string]any
	if json.Unmarshal([]byte(plain), &msg) != nil {
		return map[string]any{"error": "解密后的消息不是 JSON"}
	}
	// 检测注册校验回包（钉钉会先发注册消息验证加解密）
	if eventType, _ := msg["EventType"].(string); eventType == "check_url" {
		out, eerr := CallbackEncrypt(cfg, "success")
		if eerr != nil {
			return map[string]any{"error": eerr.Error()}
		}
		return map[string]any{"encrypt": out}
	}
	c.IngestMessage(msg, "http-callback")
	out, eerr := CallbackEncrypt(cfg, "success")
	if eerr != nil {
		return map[string]any{"error": eerr.Error()}
	}
	return map[string]any{"encrypt": out}
}

// ---------- multipart 上传辅助（免引外部依赖） ----------

var formContentType string

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func baseName(p string) string { return lastSegment(p, "/") }

func joinPath(a, b string) string {
	return strings.TrimRight(a, "/") + "/" + strings.TrimLeft(b, "/")
}

func osUserHome() (string, error) { return os.UserHomeDir() }

func openFile(p string) (*os.File, error) { return os.Open(p) }

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// partWriter 极简 multipart writer（只用于 media/upload 单文件表单）。
type partWriter struct {
	buf      *bytes.Buffer
	boundary string
	err      error
}

func newPartWriter(buf *bytes.Buffer, boundary string) *partWriter {
	w := &partWriter{buf: buf, boundary: boundary}
	fmt.Fprintf(buf, "--%s\r\n", boundary)
	return w
}

func (w *partWriter) addField(field, filename, mimeType string, f *os.File) {
	if w.err != nil {
		return
	}
	fmt.Fprintf(w.buf, "Content-Disposition: form-data; name=\"%s\"; filename=\"%s\"\r\n"+
		"Content-Type: %s\r\n\r\n", field, filename, mimeType)
	if _, err := io.Copy(w.buf, f); err != nil {
		w.err = err
	}
	fmt.Fprintf(w.buf, "\r\n--%s--\r\n", w.boundary)
}

func (w *partWriter) close() {}

func newMultipart(f *os.File, filename, mimeType string) *bytes.Buffer {
	var buf bytes.Buffer
	boundary := "xiaomanFormBoundary" + randHex(16)
	w := newPartWriter(&buf, boundary)
	w.addField("media", filename, mimeType, f)
	formContentType = "multipart/form-data; boundary=" + boundary
	return &buf
}
