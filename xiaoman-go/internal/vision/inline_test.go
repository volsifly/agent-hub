package vision

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/iolayers"
)

// 1x1 透明 PNG（公开测试向量）
const tinyPNGB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

func testConfig(maxImages int, maxMB float64) *config.Config {
	return &config.Config{
		ChatVisionEnabled:    true,
		ChatVisionMaxImages:  maxImages,
		ChatVisionMaxImageMB: maxMB,
	}
}

func writeTempImage(t *testing.T, dir, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("写测试图片失败: %v", err)
	}
	return path
}

func pngAttachment(path string) *iolayers.Attachment {
	return &iolayers.Attachment{
		Token: "tok-" + filepath.Base(path), OrigName: filepath.Base(path),
		Mime: "image/png", Size: int64(len(tinyPNGB64)), LocalPath: path,
		Channel: "dingtalk", Direction: "inbound",
	}
}

// 主路径：目标渠道图片 → data URL，且 base64 解码后与原文件一致。
func TestInlineImagesBuildsDataURL(t *testing.T) {
	dir := t.TempDir()
	raw, _ := base64.StdEncoding.DecodeString(tinyPNGB64)
	path := writeTempImage(t, dir, "a.png", raw)
	att := pngAttachment(path)

	got := InlineImages(testConfig(4, 20), []*iolayers.Attachment{att}, "dingtalk")
	if len(got) != 1 {
		t.Fatalf("期望内联 1 张，实际 %d", len(got))
	}
	if !strings.HasPrefix(got[0].DataURL, "data:image/png;base64,") {
		t.Fatalf("data URL 前缀不对: %q", got[0].DataURL[:40])
	}
	b64 := strings.TrimPrefix(got[0].DataURL, "data:image/png;base64,")
	dec, err := base64.StdEncoding.DecodeString(b64)
	if err != nil || string(dec) != string(raw) {
		t.Fatalf("base64 往返不一致: err=%v", err)
	}
}

// 渠道过滤：web 渠道不内联；att.Channel 为空时回退用入参 channel 判断。
func TestInlineImagesChannelFilter(t *testing.T) {
	dir := t.TempDir()
	raw, _ := base64.StdEncoding.DecodeString(tinyPNGB64)
	web := pngAttachment(writeTempImage(t, dir, "web.png", raw))
	web.Channel = "web"
	empty := pngAttachment(writeTempImage(t, dir, "empty.png", raw))
	empty.Channel = ""

	got := InlineImages(testConfig(4, 20), []*iolayers.Attachment{web, empty}, "wechat")
	if len(got) != 1 || got[0].OrigName != "empty.png" {
		t.Fatalf("期望仅 empty.png（wechat 回退）内联，实际: %+v", got)
	}
}

// 数量上限：chat_vision.max_images。
func TestInlineImagesMaxCount(t *testing.T) {
	dir := t.TempDir()
	raw, _ := base64.StdEncoding.DecodeString(tinyPNGB64)
	atts := []*iolayers.Attachment{
		pngAttachment(writeTempImage(t, dir, "1.png", raw)),
		pngAttachment(writeTempImage(t, dir, "2.png", raw)),
	}
	got := InlineImages(testConfig(1, 20), atts, "dingtalk")
	if len(got) != 1 {
		t.Fatalf("期望受 max_images=1 限制只内联 1 张，实际 %d", len(got))
	}
}

// 大小上限：超过 chat_vision.max_image_mb 的图跳过（不内联，路径仍在任务说明）。
func TestInlineImagesSizeCap(t *testing.T) {
	dir := t.TempDir()
	big := make([]byte, 4096)
	big[0] = 0x89
	big[1] = 'P'
	att := pngAttachment(writeTempImage(t, dir, "big.png", big))

	got := InlineImages(testConfig(4, 0.001), []*iolayers.Attachment{att}, "dingtalk")
	if len(got) != 0 {
		t.Fatalf("期望超限图片被跳过，实际内联 %d 张", len(got))
	}
}

// 非图片 / 缺路径 / 空文件 → 跳过。
func TestInlineImagesSkipsInvalid(t *testing.T) {
	dir := t.TempDir()
	pdf := pngAttachment(writeTempImage(t, dir, "doc.pdf", []byte("%PDF-1.4 fake")))
	pdf.Mime = "application/pdf"
	noPath := pngAttachment("")
	noPath.LocalPath = ""
	empty := pngAttachment(writeTempImage(t, dir, "empty.png", nil))

	got := InlineImages(testConfig(4, 20), []*iolayers.Attachment{pdf, noPath, empty}, "dingtalk")
	if len(got) != 0 {
		t.Fatalf("期望全部跳过，实际内联 %d 张", len(got))
	}
}

// VISION_* 未配置时 DescribeAttachments 不再写「识别失败」占位（交主模型内联识别）。
func TestDescribeAttachmentsNoPlaceholderWhenUnconfigured(t *testing.T) {
	dir := t.TempDir()
	raw, _ := base64.StdEncoding.DecodeString(tinyPNGB64)
	att := pngAttachment(writeTempImage(t, dir, "a.png", raw))
	cfg := testConfig(4, 20) // 未设置任何 VISION_* 字段 → VisionConfigured()=false

	DescribeAttachments(cfg, []*iolayers.Attachment{att}, "dingtalk")
	if att.VisionDescription != "" {
		t.Fatalf("未配置 VISION_* 时不应写占位描述，实际: %q", att.VisionDescription)
	}
}
