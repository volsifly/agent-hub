package dingtalk

import (
	"path/filepath"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

func TestQuoteFollowsAgentReference(t *testing.T) {
	database, err := db.Open(filepath.Join(t.TempDir(), "quote.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatal(err)
	}
	insert := func(session, role, content string) int64 {
		t.Helper()
		id, err := database.InsertMessage(session, role, nil, content, "dingtalk")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	original := insert("shared", "user", "原任务")
	insert("shared", "user", "另一项刚到的任务")
	foreign := insert("other", "user", "另一会话的任务")
	assistant := insert("shared", "assistant", "既有助手消息")
	channel := &Channel{database: database, cfg: &config.Config{
		DingtalkQuoteReply: true, DingtalkQuoteMaxChars: 80,
	}}
	cases := []struct {
		target int64
		want   string
	}{
		{target: original, want: "原任务"},
		{target: 0},
		{target: foreign},
		{target: assistant},
		{target: 9999},
	}
	for _, tc := range cases {
		id, err := database.InsertReply("shared", "dispatcher", "播报正文", "codex", tc.target)
		if err != nil {
			t.Fatal(err)
		}
		reply, err := database.GetMessage(id)
		if err != nil || reply == nil {
			t.Fatalf("load reply: %v", err)
		}
		if got := channel.quoteForReply(*reply); got != tc.want {
			t.Errorf("target %d: quote = %q, want %q", tc.target, got, tc.want)
		}
	}
}
