// Package iolayers 输入/输出层统一抽象（对应 app/io_layers.py）：
// 上传附件清洗落盘、任务说明附件注入、出站附件登记与暂存。
package iolayers

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"mime"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// Attachment 附件元数据（输入与输出共用；vision_description 仅运行时注入上下文，不入库）。
type Attachment struct {
	Token             string
	OrigName          string
	Mime              string
	Size              int64
	LocalPath         string
	Channel           string // web | dingtalk | wechat | api
	Direction         string // inbound | outbound
	MessageID         *int64
	VisionDescription string
}

// ToAPI 出参视图。
func (a *Attachment) ToAPI() map[string]any {
	return map[string]any{
		"token": a.Token, "filename": a.OrigName, "mime": a.Mime,
		"size": a.Size, "url": "/files/" + a.Token,
		"channel": a.Channel, "direction": a.Direction,
	}
}

var unsafeCharsRe = regexp.MustCompile(`[^\w.\-()\[\] ]+`)

// SanitizeFilename 清洗文件名：取 basename、去危险字符、防隐藏文件与目录穿越。
func SanitizeFilename(name string) string {
	name = strings.TrimSpace(name)
	name = strings.ReplaceAll(name, `\`, "/")
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	name = unsafeCharsRe.ReplaceAllString(strings.TrimSpace(name), "_")
	name = strings.TrimLeft(name, ".")
	if name == "" {
		return "file"
	}
	r := []rune(name)
	if len(r) > 120 {
		name = string(r[:120])
	}
	return name
}

func extensionAllowed(filename string) bool {
	allowed := config.Load().UploadAllowedExts
	if len(allowed) == 0 {
		return true
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filename)), ".")
	_, ok := allowed[ext]
	return ok
}

func randToken() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

// SaveUpload 上传字节清洗、校验后落盘，登记 attachments 表并返回元数据。
// directory 指定落盘目录（如渠道图片放 data/media/）；缺省 data/uploads/。
// 校验失败返回 error（超大小上限 / 类型不在白名单）。
func SaveUpload(database *db.DB, data []byte, filename, channel string, mimeHint string, directory string) (*Attachment, error) {
	cfg := config.Load()
	maxBytes := int64(cfg.MaxUploadMB * 1024 * 1024)
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("附件超过大小上限 %gMB", cfg.MaxUploadMB)
	}
	safeName := SanitizeFilename(filename)
	if !extensionAllowed(safeName) {
		return nil, fmt.Errorf("附件类型不允许：.%s", strings.TrimPrefix(filepath.Ext(safeName), "."))
	}
	base := directory
	if base == "" {
		base = cfg.UploadDir
	}
	if err := os.MkdirAll(base, 0o755); err != nil {
		return nil, err
	}
	token := randToken()
	localPath := filepath.Join(base, token+"_"+safeName)
	if err := os.WriteFile(localPath, data, 0o644); err != nil {
		return nil, err
	}
	m := mimeHint
	if m == "" {
		m = mime.TypeByExtension(strings.ToLower(filepath.Ext(safeName)))
	}
	if m == "" {
		m = "application/octet-stream"
	}
	if _, err := database.InsertAttachment(token, safeName, m, int64(len(data)),
		localPath, channel, "inbound", nil, nil); err != nil {
		return nil, err
	}
	return &Attachment{
		Token: token, OrigName: safeName, Mime: m, Size: int64(len(data)),
		LocalPath: localPath, Channel: channel, Direction: "inbound",
	}, nil
}

// AttachmentSection 生成写进 CLI 任务说明的附件段落（绝对路径 + 识图描述）。
func AttachmentSection(atts []*Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	lines := []string{"", "附件文件（可直接读取）："}
	for _, a := range atts {
		lines = append(lines, fmt.Sprintf("- %s（%s，%s，%d 字节）", a.LocalPath, a.OrigName, a.Mime, a.Size))
		if a.VisionDescription != "" {
			lines = append(lines, "  图片识别（自动）："+a.VisionDescription)
		}
	}
	return strings.Join(lines, "\n")
}

// EnrichTaskWithAttachments 把附件段落追加进任务正文。
func EnrichTaskWithAttachments(task string, atts []*Attachment) string {
	if len(atts) == 0 {
		return task
	}
	return strings.TrimRight(task, " \t\n") + "\n\n" + strings.TrimLeft(AttachmentSection(atts), "\n")
}

// ResolveOutgoingPath 查找原路径，或在常见附件目录按文件名安全回退。
func ResolveOutgoingPath(path string) (string, error) {
	raw := strings.TrimSpace(path)
	if raw == "" {
		return "", fmt.Errorf("未提供文件路径")
	}
	cfg := config.Load()
	p := raw
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	p, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if st, err := os.Stat(p); err == nil && !st.IsDir() {
		return p, nil
	}
	name := filepath.Base(raw)
	roots := []string{cfg.UploadDir, cfg.OutboxDir, filepath.Join(cfg.DataDir, "files"), filepath.Join(cfg.DataDir, "media")}
	var matches []string
	for _, root := range roots {
		absRoot, err := filepath.Abs(root)
		if err != nil {
			continue
		}
		if st, err := os.Stat(absRoot); err != nil || !st.IsDir() {
			continue
		}
		_ = filepath.WalkDir(absRoot, func(cur string, d os.DirEntry, err error) error {
			if err != nil || d == nil || d.IsDir() {
				return nil
			}
			if d.Name() == name || strings.HasSuffix(d.Name(), "_"+name) {
				matches = append(matches, cur)
			}
			return nil
		})
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
		return "", fmt.Errorf("文件不存在：%s；已查找附件目录：%s", raw, strings.Join(roots, "、"))
	default:
		return "", fmt.Errorf("文件不存在：%s；找到多个同名候选，请指定完整路径：%s",
			raw, strings.Join(matches, "；"))
	}
}

// RegisterOutgoingFile 把一个本地产出文件登记为出站附件（不复制文件）。
func RegisterOutgoingFile(database *db.DB, path string, channel string, taskID string) (*Attachment, error) {
	p := path
	if strings.HasPrefix(p, "~") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, p[1:])
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return nil, err
	}
	st, err := os.Stat(abs)
	if err != nil || st.IsDir() {
		return nil, fmt.Errorf("出站附件不存在：%s", abs)
	}
	var taskPtr *string
	if taskID != "" {
		taskPtr = &taskID
	}
	mimeType := mime.TypeByExtension(strings.ToLower(filepath.Ext(abs)))
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if channel == "" {
		channel = "web"
	}
	token := randToken()
	origName := SanitizeFilename(filepath.Base(abs))
	if _, err := database.InsertAttachment(token, origName, mimeType, st.Size(), abs,
		channel, "outbound", taskPtr, nil); err != nil {
		return nil, err
	}
	row, err := database.GetAttachmentByToken(token)
	if err != nil || row == nil {
		return nil, fmt.Errorf("附件登记后查询失败")
	}
	return &Attachment{
		Token: row.Token, OrigName: row.OrigName, Mime: row.Mime, Size: row.Size,
		LocalPath: row.LocalPath, Channel: row.Channel, Direction: row.Direction,
		MessageID: row.MessageID,
	}, nil
}

// ---------- 输出侧：回复附件暂存（无 task_id 事件的兜底归属） ----------

var pendingOutbound = map[string][]*Attachment{}

// StagePendingOutbound 暂存调度员 attach_file 产生的出站附件。
func StagePendingOutbound(sessionID string, atts []*Attachment) {
	if len(atts) == 0 {
		return
	}
	pendingOutbound[sessionID] = append(pendingOutbound[sessionID], atts...)
}

// PopPendingOutbound 回复落库后取出暂存附件。
func PopPendingOutbound(sessionID string) []*Attachment {
	atts := pendingOutbound[sessionID]
	delete(pendingOutbound, sessionID)
	return atts
}
