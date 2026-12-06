// mail_tools_test.go 邮件工具（外部 mailtool CLI 封装）测试：
//   - 工具注册表中应能看到 mail_fetch / mail_list / mail_read / mail_send / mail_search；
//   - 正常路径：账户解析（名字/邮箱/默认账户）、列表、读取、发送、搜索过滤；
//   - 降级路径：mailtool 不存在或执行失败时返回友好提示而不是报错中断。
package dispatcher

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"xiaoman/internal/config"
	"xiaoman/internal/db"
)

// newMailTestDispatcher 构造最小调度员（临时库 + 临时 data 目录）。
func newMailTestDispatcher(t *testing.T) *Dispatcher {
	t.Helper()
	database, err := db.Open(filepath.Join(t.TempDir(), "mail.sqlite3"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { database.Close() })
	if err := database.InitSchema(); err != nil {
		t.Fatalf("init schema: %v", err)
	}
	cfg := &config.Config{DataDir: t.TempDir(), BaseDir: t.TempDir()}
	return &Dispatcher{cfg: cfg, database: database}
}

// fakeMailtool 写一个假 mailtool 脚本并指给 MAILTOOL_BIN。
// mode: ok = 正常输出；broken = 退出码 1；missing 不写脚本（路径不存在）。
func fakeMailtool(t *testing.T, mode string) {
	t.Helper()
	if mode == "missing" {
		t.Setenv("MAILTOOL_BIN", filepath.Join(t.TempDir(), "no-such-mailtool"))
		return
	}
	var script string
	if mode == "broken" {
		script = "#!/bin/sh\necho 'boom: connection refused' >&2\nexit 1\n"
	} else {
		script = `#!/bin/sh
case "$1" in
  account)
    echo "NAME   EMAIL                  AUTH      IMAP                 SMTP"
    echo "gmail  volsifly@gmail.com     oauth2    imap.gmail.com:993   smtp.gmail.com:587"
    echo "qq     volsifly@qq.com        password  imap.qq.com:993      smtp.qq.com:465"
    ;;
  list)
    echo "UID    DATE              FROM                       SUBJECT"
    echo "71088  2026-11-21 07:12  boss@corp.com              月度报告"
    echo "71089  2026-11-21 08:00  ci@corp.com                build ok"
    ;;
  read)
    echo "UID: $4 (account $3)"
    echo "Subject: 月度报告"
    echo ""
    echo "正文内容"
    ;;
  send)
    echo "sent to alice@example.com (account $3 via smtp)"
    ;;
esac
`
	}
	bin := filepath.Join(t.TempDir(), "mailtool-fake")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake mailtool: %v", err)
	}
	t.Setenv("MAILTOOL_BIN", bin)
}

// TestMailToolsRegistered 邮件工具在 buildTools 产物中可见。
func TestMailToolsRegistered(t *testing.T) {
	d := newMailTestDispatcher(t)
	tools, names := d.buildTools(HandleRequest{SessionID: "default"})
	want := []string{"mail_fetch", "mail_list", "mail_read", "mail_send", "mail_search"}
	for _, name := range want {
		if !slices.Contains(names, name) {
			t.Fatalf("tool %q not registered; have %v", name, names)
		}
	}
	if len(tools) != len(names) {
		t.Fatalf("tools/names length mismatch: %d vs %d", len(tools), len(names))
	}
}

// TestMailListAllAccounts 不指定账户时按账户分组列出全部。
func TestMailListAllAccounts(t *testing.T) {
	fakeMailtool(t, "ok")
	d := newMailTestDispatcher(t)
	out, err := d.mailListImpl(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("mailListImpl: %v", err)
	}
	for _, want := range []string{"== 账户 gmail ==", "== 账户 qq ==", "月度报告", "build ok"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output missing %q:\n%s", want, out)
		}
	}
}

// TestMailListByEmailAddress 支持用邮箱地址指代账户。
func TestMailListByEmailAddress(t *testing.T) {
	fakeMailtool(t, "ok")
	d := newMailTestDispatcher(t)
	out, err := d.mailListImpl(context.Background(), "volsifly@gmail.com", 5)
	if err != nil {
		t.Fatalf("mailListImpl: %v", err)
	}
	if !strings.Contains(out, "月度报告") {
		t.Fatalf("unexpected output:\n%s", out)
	}
}

// TestMailReadResolvesDefaultAccount 不传账户时读默认（第一个）账户。
func TestMailReadResolvesDefaultAccount(t *testing.T) {
	fakeMailtool(t, "ok")
	d := newMailTestDispatcher(t)
	out, err := d.mailRead(context.Background(), mailReadArgs{UID: 71088})
	if err != nil {
		t.Fatalf("mailRead: %v", err)
	}
	if !strings.Contains(out, "（账户 gmail）") || !strings.Contains(out, "正文内容") {
		t.Fatalf("unexpected read output:\n%s", out)
	}
}

// TestMailSendUsesDefaultAccount 发信默认走第一个账户。
func TestMailSendUsesDefaultAccount(t *testing.T) {
	fakeMailtool(t, "ok")
	d := newMailTestDispatcher(t)
	out, err := d.mailSend(context.Background(), mailSendArgs{
		To: []string{"alice@example.com"}, Subject: "Hi", Body: "hello",
	})
	if err != nil {
		t.Fatalf("mailSend: %v", err)
	}
	if !strings.Contains(out, "✅ 邮件已发送（账户 gmail）") || !strings.Contains(out, "sent to alice@example.com") {
		t.Fatalf("unexpected send output:\n%s", out)
	}
}

// TestMailSearchFiltersBySenderAndKeyword 搜索在最近邮件表上过滤。
func TestMailSearchFiltersBySenderAndKeyword(t *testing.T) {
	fakeMailtool(t, "ok")
	d := newMailTestDispatcher(t)

	out, err := d.mailSearch(context.Background(), mailSearchArgs{Query: "boss@corp.com"})
	if err != nil || !strings.Contains(out, "月度报告") || strings.Contains(out, "build ok") {
		t.Fatalf("sender search out=%q err=%v", out, err)
	}
	out, err = d.mailSearch(context.Background(), mailSearchArgs{Query: "月度"})
	if err != nil || !strings.Contains(out, "71088") {
		t.Fatalf("keyword search out=%q err=%v", out, err)
	}
	out, err = d.mailSearch(context.Background(), mailSearchArgs{Query: "不存在的词xyz"})
	if err != nil || !strings.Contains(out, "没有匹配") {
		t.Fatalf("no-hit search out=%q err=%v", out, err)
	}
}

// TestMailtoolBrokenDegrades mailtool 执行失败 → 友好提示，不返回 error。
func TestMailtoolBrokenDegrades(t *testing.T) {
	fakeMailtool(t, "broken")
	d := newMailTestDispatcher(t)
	out, err := d.mailListImpl(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("must degrade to text, got error: %v", err)
	}
	if !strings.Contains(out, "邮件工具调用失败") || !strings.Contains(out, "boom") {
		t.Fatalf("unexpected degraded output:\n%s", out)
	}
}

// TestMailtoolMissingDegrades mailtool 二进制不存在 → 友好提示。
func TestMailtoolMissingDegrades(t *testing.T) {
	fakeMailtool(t, "missing")
	d := newMailTestDispatcher(t)
	out, err := d.mailListImpl(context.Background(), "", 10)
	if err != nil {
		t.Fatalf("must degrade to text, got error: %v", err)
	}
	if !strings.Contains(out, "邮件工具调用失败") {
		t.Fatalf("unexpected degraded output:\n%s", out)
	}
}
