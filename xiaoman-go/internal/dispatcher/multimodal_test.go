package dispatcher

import (
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// 纯文本输入：不带图片时退回普通 user 消息（历史行为不变）。
func TestUserMessageTextOnly(t *testing.T) {
	m := userMessage("你好", nil)
	if m.Role != schema.User || m.Content != "你好" {
		t.Fatalf("期望纯文本 user 消息，得到 role=%s content=%q", m.Role, m.Content)
	}
	if len(m.UserInputMultiContent) != 0 {
		t.Fatalf("不应产生多模态 content: %+v", m.UserInputMultiContent)
	}
}

// 多模态输入：[{type:text},{type:image_url,image_url:{url:data:...}}]，符合 OpenAI 兼容协议。
func TestUserMessageWithImages(t *testing.T) {
	urls := []string{
		"data:image/png;base64,iVBORw0KGgo=",
		"data:image/jpeg;base64,/9j/4AAQ=",
	}
	m := userMessage("看看这两张图", urls)
	if m.Role != schema.User {
		t.Fatalf("role 应为 user，实际 %s", m.Role)
	}
	if m.Content != "" {
		t.Fatalf("多模态消息不应再填 Content，实际 %q", m.Content)
	}
	parts := m.UserInputMultiContent
	if len(parts) != 3 {
		t.Fatalf("期望 1 文本 + 2 图片共 3 个 part，实际 %d", len(parts))
	}
	if parts[0].Type != schema.ChatMessagePartTypeText || parts[0].Text != "看看这两张图" {
		t.Fatalf("第 1 个 part 应为文本: %+v", parts[0])
	}
	for i, want := range urls {
		p := parts[i+1]
		if p.Type != schema.ChatMessagePartTypeImageURL || p.Image == nil || p.Image.URL == nil {
			t.Fatalf("第 %d 个 part 应为 image_url: %+v", i+1, p)
		}
		if *p.Image.URL != want {
			t.Fatalf("图片 data URL 不一致: got %q want %q", *p.Image.URL, want)
		}
	}
}

// 空串/空白 URL 被忽略；全部无效时退回纯文本。
func TestUserMessageIgnoresBlankURLs(t *testing.T) {
	m := userMessage("只有无效图片", []string{"", "   "})
	if len(m.UserInputMultiContent) != 0 || m.Content != "只有无效图片" {
		t.Fatalf("空白 URL 应被忽略并退回纯文本: content=%q parts=%d",
			m.Content, len(m.UserInputMultiContent))
	}
	if !strings.Contains(m.Content, "只有无效图片") {
		t.Fatalf("文本内容丢失: %q", m.Content)
	}
}
