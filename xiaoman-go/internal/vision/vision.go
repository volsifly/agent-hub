// Package vision 图片理解（对应 app/vision.py）：
// 微信/钉钉入站图片 → 结构化中文描述 → 注入调度员上下文。
//
// 两条路径：
//   - 默认（主模型直读，InlineImages）：图片读盘后 base64 编码为
//     data:image/...;base64,... 形式，内联进本轮 user 消息的 content 数组
//     （[{type:text},{type:image_url,image_url:{url:data:...}}]），交由主模型
//     （LLM_MODEL，如 deepseek-flash，本身支持视觉）直接识别；不依赖任何 VISION_* 配置。
//   - 可选覆盖（DescribeAttachments）：VISION_BASE_URL / VISION_API_KEY / VISION_MODEL
//     三项齐全时，仍可走独立视觉模型生成描述；未配置时不再注入「识别失败」占位。
//
// 约束：
//   - 单图超过大小上限、格式不支持、识别超时或任何失败 → 逐张降级（跳过内联或占位文本），
//     绝不抛异常、绝不阻塞事件流。
//   - 只处理已落盘的本地图片路径。
package vision

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"xiaoman/internal/config"
	"xiaoman/internal/iolayers"
)

// 仅处理这两个渠道进来的图片（不改 web 等其它渠道的既有行为）
var targetChannels = map[string]bool{"wechat": true, "dingtalk": true}

// 支持的图片格式；其它 image/* 视为不支持并降级
var supportedMimes = map[string]bool{
	"image/png": true, "image/jpeg": true, "image/jpg": true, "image/gif": true,
	"image/webp": true, "image/bmp": true,
}

// VisionPrompt 识图提示词（与 Python 版逐字一致）。
const VisionPrompt = "请用中文对这张图片做一段结构化描述，分四节输出，每节一行：\n" +
	"画面内容：<主体、场景、布局；截图请列出关键 UI 元素（按钮/输入框/菜单/标签等）>\n" +
	"可见文字：<OCR 出全部文字；报错信息请完整给出错误码与提示原文；" +
	"表格/数据请按行给出要点与关键数值；没有则写\"无\">\n" +
	"风格配色：<风格、色调、主要颜色>\n" +
	"用途猜测：<这张图可能的用途/上下文>\n" +
	"只输出这四行，不要额外解释。"

func logf(format string, args ...any) {
	log.Printf("[vision] "+format, args...)
}

func isTargetChannel(ch, fallback string) bool {
	c := strings.ToLower(strings.TrimSpace(ch))
	if c == "" {
		c = strings.ToLower(strings.TrimSpace(fallback))
	}
	return targetChannels[c]
}

// sniffImageMime 按文件头识别常见图片格式；无法识别返回空串。
func sniffImageMime(head []byte) string {
	if bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")) {
		return "image/png"
	}
	if bytes.HasPrefix(head, []byte("\xff\xd8\xff")) {
		return "image/jpeg"
	}
	if len(head) >= 6 && (bytes.Equal(head[:6], []byte("GIF87a")) || bytes.Equal(head[:6], []byte("GIF89a"))) {
		return "image/gif"
	}
	if len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	if bytes.HasPrefix(head, []byte("BM")) {
		return "image/bmp"
	}
	return ""
}

func guessMimeByName(name string) string {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	}
	return ""
}

// imageMime 判定附件是否为图片并返回规范化 image/* MIME；非图片返回空串。
func imageMime(att *iolayers.Attachment) string {
	raw := strings.ToLower(att.Mime)
	if strings.HasPrefix(raw, "image/") {
		return raw
	}
	for _, name := range []string{att.OrigName, att.LocalPath} {
		if g := guessMimeByName(name); g != "" {
			return g
		}
	}
	if raw == "" || raw == "application/octet-stream" || raw == "binary/octet-stream" {
		if att.LocalPath != "" {
			f, err := os.Open(att.LocalPath)
			if err != nil {
				return ""
			}
			defer f.Close()
			head := make([]byte, 16)
			n, _ := f.Read(head)
			return sniffImageMime(head[:n])
		}
	}
	return ""
}

// callVisionAPI OpenAI 兼容 /chat/completions 多模态调用，返回模型文本。
func callVisionAPI(cfg *config.Config, mimeType, b64 string) (string, error) {
	base := strings.TrimRight(cfg.VisionBaseURL, "/")
	url := base
	if !strings.HasSuffix(base, "/chat/completions") {
		url = base + "/chat/completions"
	}
	payload := map[string]any{
		"model": cfg.VisionModel,
		"messages": []map[string]any{{
			"role": "user",
			"content": []map[string]any{
				{"type": "image_url",
					"image_url": map[string]string{"url": "data:" + mimeType + ";base64," + b64}},
				{"type": "text", "text": VisionPrompt},
			},
		}},
		"max_tokens": 800,
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequest("POST", url, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.VisionAPIKey)
	req.Header.Set("Content-Type", "application/json")
	client, err := cfg.NewLLMHTTPClient(time.Duration(cfg.VisionTimeoutSeconds * float64(time.Second)))
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "", fmt.Errorf("HTTP %d: %.200s", resp.StatusCode, string(raw))
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	if len(out.Choices) == 0 {
		return "", fmt.Errorf("视觉模型响应无 choices: %.200s", string(raw))
	}
	var text string
	switch c := out.Choices[0].Message.Content.(type) {
	case string:
		text = c
	case []any:
		var parts []string
		for _, p := range c {
			if m, ok := p.(map[string]any); ok {
				if t, _ := m["text"].(string); t != "" {
					parts = append(parts, t)
				}
			}
		}
		text = strings.Join(parts, "\n")
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return "", fmt.Errorf("视觉模型返回空内容")
	}
	return text, nil
}

// describeOne 单张图片识别：成功返回结构化中文描述；任何失败返回「识别失败: 原因」。
func describeOne(cfg *config.Config, att *iolayers.Attachment, mimeType string) string {
	name := att.OrigName
	if name == "" {
		name = "（未命名图片）"
	}
	path := att.LocalPath
	fail := func(reason string) string {
		logf("识别失败 %s（降级占位，继续处理事件）: %s", name, reason)
		return "识别失败: " + reason
	}
	if path == "" {
		return fail("runtime error: 附件缺少本地图片路径")
	}
	st, err := os.Stat(path)
	if err != nil {
		return fail(fmt.Sprintf("OSError: %v", err))
	}
	if st.IsDir() {
		return fail("runtime error: 目标不是普通文件")
	}
	if st.Size() <= 0 {
		return fail("runtime error: 图片为空文件（0 字节）")
	}
	capBytes := int64(maxFloat(0.001, cfg.VisionMaxImageMB) * 1024 * 1024)
	if st.Size() > capBytes {
		return fail(fmt.Sprintf("runtime error: 图片大小 %.2fMB 超过单图上限 %gMB",
			float64(st.Size())/1048576, cfg.VisionMaxImageMB))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fail(fmt.Sprintf("OSError: %v", err))
	}
	b64 := base64.StdEncoding.EncodeToString(data)
	done := make(chan struct{})
	var result string
	var callErr error
	go func() {
		result, callErr = callVisionAPI(cfg, mimeType, b64)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Duration(maxFloat(0.001, cfg.VisionTimeoutSeconds) * float64(time.Second))):
		return fail(fmt.Sprintf("TimeoutError: 识别超时（>%gs）", cfg.VisionTimeoutSeconds))
	}
	if callErr != nil {
		return fail(callErr.Error())
	}
	return result
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

// DescribeAttachments 主入口：按附件原顺序逐张识别图片，把中文描述/降级占位写回附件。
// 仅处理 wechat / dingtalk 渠道的图片附件；绝不阻塞事件流。
func DescribeAttachments(cfg *config.Config, atts []*iolayers.Attachment, channel string) {
	var images []*iolayers.Attachment
	var mimes []string
	for _, att := range atts {
		if !isTargetChannel(att.Channel, channel) {
			continue
		}
		if m := imageMime(att); m != "" {
			images = append(images, att)
			mimes = append(mimes, m)
		}
	}
	if len(images) == 0 {
		return
	}
	t0 := time.Now()
	if !cfg.VisionConfigured() {
		// VISION_* 未配置：不再注入「识别失败」占位。图片改由 pipeline 以 data URL
		// 内联进主模型 user 消息（见 InlineImages），由主模型（deepseek-flash 等）直接识别。
		logf("未配置独立视觉模型（VISION_BASE_URL / VISION_API_KEY / VISION_MODEL），"+
			"%d 张图片将内联进主模型消息由主模型识别（不阻塞）", len(images))
		return
	}
	for i, att := range images {
		mimeType := mimes[i]
		name := att.OrigName
		if name == "" {
			name = "（未命名图片）"
		}
		var desc string
		if !supportedMimes[mimeType] {
			logf("格式不支持 %s: %s（降级占位）", name, mimeType)
			desc = "识别失败: 不支持的图片格式 " + mimeType
		} else {
			desc = describeOne(cfg, att, mimeType)
		}
		att.VisionDescription = desc
	}
	ok := 0
	for _, att := range images {
		if !strings.HasPrefix(att.VisionDescription, "识别失败") {
			ok++
		}
	}
	logf("识别完成 %d/%d 成功，耗时 %dms，model=%s", ok, len(images),
		time.Since(t0).Milliseconds(), orDefault(cfg.VisionModel, "(未配置)"))
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// InlineImage 可内联进主模型用户消息的图片（data URL 已就绪）。
type InlineImage struct {
	Token    string
	OrigName string
	DataURL  string // data:<mime>;base64,<...>
}

// InlineImages 主模型直读路径：挑出目标渠道（wechat/dingtalk）的图片附件，读盘后
// base64 编码为 data:image/...;base64,... 形式，供 pipeline 塞进同一条 user 消息的
// content 数组，交给主模型（LLM_MODEL，deepseek-flash 本身支持视觉）直接识别。
// 不依赖任何 VISION_* 配置。
//
// 约束：
//   - 受 chat_vision.max_images（默认 4）/ chat_vision.max_image_mb（默认 20MB）限制；
//   - 单图超限 / 格式不支持 / 读取失败 → 跳过该张并记日志（附件绝对路径仍会写进任务
//     说明，CLI agent 可自行读取），绝不阻塞事件流。
//   - 未实现自动压缩：超上限的图片不内联（当前上限与上传上限一致，正常渠道图片均在内）。
func InlineImages(cfg *config.Config, atts []*iolayers.Attachment, channel string) []*InlineImage {
	capBytes := int64(maxFloat(0.001, cfg.ChatVisionMaxImageMB) * 1024 * 1024)
	var out []*InlineImage
	for _, att := range atts {
		if len(out) >= cfg.ChatVisionMaxImages {
			logf("内联图片数已达 chat_vision.max_images=%d，其余图片不内联（路径仍在任务说明中）",
				cfg.ChatVisionMaxImages)
			break
		}
		if !isTargetChannel(att.Channel, channel) {
			continue
		}
		name := att.OrigName
		if name == "" {
			name = "（未命名图片）"
		}
		mimeType := imageMime(att)
		if mimeType == "" || !supportedMimes[mimeType] {
			logf("跳过内联 %s: 非图片或格式不支持（mime=%q）", name, mimeType)
			continue
		}
		if att.LocalPath == "" {
			logf("跳过内联 %s: 附件缺少本地路径", name)
			continue
		}
		st, err := os.Stat(att.LocalPath)
		if err != nil {
			logf("跳过内联 %s: 读取失败 %v", name, err)
			continue
		}
		if st.Size() <= 0 {
			logf("跳过内联 %s: 图片为空文件（0 字节）", name)
			continue
		}
		if st.Size() > capBytes {
			logf("跳过内联 %s: 图片大小 %.2fMB 超过单图上限 %gMB（chat_vision.max_image_mb）",
				name, float64(st.Size())/1048576, cfg.ChatVisionMaxImageMB)
			continue
		}
		data, err := os.ReadFile(att.LocalPath)
		if err != nil {
			logf("跳过内联 %s: 读取失败 %v", name, err)
			continue
		}
		out = append(out, &InlineImage{
			Token:    att.Token,
			OrigName: att.OrigName,
			DataURL:  "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(data),
		})
	}
	return out
}
