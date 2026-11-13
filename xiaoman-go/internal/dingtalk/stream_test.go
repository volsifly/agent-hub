package dingtalk

import (
	"encoding/json"
	"testing"
)

// 回归：batchSend/groupMessages 成功时返回的是空数组（invalidStaffIdList 等），
// 早期用 `!= nil` 判断导致「发送成功」被判为失败，水位不推进，于是每秒重推同一条消息。
func TestSendResponseBad(t *testing.T) {
	parse := func(raw string) map[string]any {
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("解析测试 JSON 失败: %v", err)
		}
		return m
	}
	cases := []struct {
		name   string
		status int
		raw    string
		bad    bool
	}{
		{
			name:   "成功：空成员列表（真实返回体）",
			status: 200,
			raw:    `{"flowControlledStaffIdList":[],"invalidStaffIdList":[],"filteredStaffIdList":[],"processQueryKey":"pVq6UCLI4J3+Ze/APGRGAMiI56XRoS8hSIIRkEZDC+8="}`,
			bad:    false,
		},
		{
			name:   "成功：只有 processQueryKey",
			status: 200,
			raw:    `{"processQueryKey":"abc"}`,
			bad:    false,
		},
		{
			name:   "失败：HTTP 400",
			status: 400,
			raw:    `{"code":"InvalidAction.NotFound"}`,
			bad:    true,
		},
		{
			name:   "失败：errcode 非 0",
			status: 200,
			raw:    `{"errcode":40035,"errmsg":"bad"}`,
			bad:    true,
		},
		{
			name:   "失败：有无效成员",
			status: 200,
			raw:    `{"invalidStaffIdList":["u1"],"filteredStaffIdList":[]}`,
			bad:    true,
		},
		{
			name:   "失败：code 非成功值",
			status: 200,
			raw:    `{"code":"Forbidden.AccessDenied"}`,
			bad:    true,
		},
	}
	for _, c := range cases {
		if got := sendResponseBad(c.status, parse(c.raw)); got != c.bad {
			t.Errorf("%s: sendResponseBad=%v, want %v", c.name, got, c.bad)
		}
	}
}

func TestHasItems(t *testing.T) {
	cases := []struct {
		v    any
		want bool
	}{
		{nil, false},
		{[]any{}, false},
		{[]any{"x"}, true},
		{"[]", false},
		{"", false},
		{"x", true},
	}
	for _, c := range cases {
		if got := hasItems(c.v); got != c.want {
			t.Errorf("hasItems(%#v)=%v, want %v", c.v, got, c.want)
		}
	}
}
