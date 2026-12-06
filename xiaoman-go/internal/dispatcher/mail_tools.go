// mail_tools.go 调度员的邮件工具：mail_fetch / mail_list（拉最近 N 封）、
// mail_read（按 UID 读单封正文）、mail_send（SMTP 发信）、mail_search（搜索）。
//
// 2026-11-21 起邮件能力统一由外部 CLI 工具 go-mail-tool（mailtool）提供，
// 本文件只做命令行封装，不再自建 IMAP/SMTP 栈：
//   - 账户与凭据统一在 ~/.go-mail-tool/config.json（含 Gmail OAuth2 与
//     每账户 SOCKS5 代理），小满不再维护 data/mail.json；
//   - 定时收取由 mailtool serve 负责，新邮件经 POST /api/events 推回小满；
//   - 工具失败时返回友好提示文本，不中断调度。
package dispatcher

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// mailtoolBin 外部邮件 CLI 的路径（env MAILTOOL_BIN 可覆盖，测试用）。
func mailtoolBin() string {
	if v := strings.TrimSpace(os.Getenv("MAILTOOL_BIN")); v != "" {
		return v
	}
	return "/home/volsifly/work/go-mail-tool/mailtool"
}

// runMailtool 执行 mailtool 子命令，返回 stdout。失败时 err 携带合并输出。
func (d *Dispatcher) runMailtool(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	c, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(c, mailtoolBin(), args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		out := strings.TrimSpace(buf.String())
		if out == "" {
			out = err.Error()
		}
		return "", fmt.Errorf("mailtool %s: %s", strings.Join(args, " "), out)
	}
	return buf.String(), nil
}

// mailtoolFriendly 把执行失败转成调度员可读的提示（不中断事件处理）。
func mailtoolFriendly(err error) string {
	return "邮件工具调用失败（外部 mailtool CLI）：" + err.Error()
}

// mailAccount 统一配置里的一个账户（account list 表格的一行）。
type mailAccount struct {
	Name  string
	Email string
}

// mailAccountRows 解析 mailtool account list 输出（NAME EMAIL AUTH IMAP SMTP）。
func (d *Dispatcher) mailAccountRows(ctx context.Context) ([]mailAccount, error) {
	out, err := d.runMailtool(ctx, 30*time.Second, "account", "list")
	if err != nil {
		return nil, err
	}
	var rows []mailAccount
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || strings.EqualFold(f[0], "NAME") {
			continue // 表头或空行
		}
		rows = append(rows, mailAccount{Name: f[0], Email: strings.ToLower(f[1])})
	}
	return rows, nil
}

// mailAccounts 列出统一配置里的账户名。
func (d *Dispatcher) mailAccounts(ctx context.Context) ([]string, error) {
	rows, err := d.mailAccountRows(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	return names, nil
}

// resolveMailAccount 把「账户名或邮箱地址」归一成账户名；空串返回默认账户。
func (d *Dispatcher) resolveMailAccount(ctx context.Context, account string) (string, error) {
	account = strings.TrimSpace(account)
	rows, err := d.mailAccountRows(ctx)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("统一邮件配置里还没有账户（用 mailtool account add 添加）")
	}
	if account == "" {
		return rows[0].Name, nil
	}
	low := strings.ToLower(account)
	for _, r := range rows {
		if r.Name == account || r.Email == low {
			return r.Name, nil
		}
	}
	return account, nil // 交给 mailtool 自己报「账户不存在」
}

// mailListArgs mail_fetch / mail_list 参数。
type mailListArgs struct {
	Account string `json:"account" jsonschema:"可选：按账户名或邮箱地址过滤；不传=所有账户（结果按账户分组）"`
	Limit   int    `json:"limit" jsonschema:"拉取最近多少封，默认 10，最大 50"`
}

// mailErrText 兼容旧命名的友好错误包装。
func mailErrText(err error) string {
	return mailtoolFriendly(err)
}

// mailFetch 拉取最近 N 封邮件。
func (d *Dispatcher) mailFetch(ctx context.Context, args mailListArgs) (string, error) {
	return d.mailListImpl(ctx, args.Account, args.Limit)
}

// mailList mail_fetch 的别名（同一能力的两个名字）。
func (d *Dispatcher) mailList(ctx context.Context, args mailListArgs) (string, error) {
	return d.mailListImpl(ctx, args.Account, args.Limit)
}

// mailListImpl 拉取实现（多账户结果按账户分组并标注来源账户）。
func (d *Dispatcher) mailListImpl(ctx context.Context, account string, limit int) (string, error) {
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	targets := []string{account}
	if strings.TrimSpace(account) == "" {
		names, err := d.mailAccounts(ctx)
		if err != nil {
			return mailtoolFriendly(err), nil
		}
		targets = names
	}
	var b strings.Builder
	for i, acc := range targets {
		out, err := d.runMailtool(ctx, 60*time.Second, "list", "--account", acc, "--limit", fmt.Sprint(limit))
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "== 账户 %s ==\n", acc)
		if err != nil {
			fmt.Fprintf(&b, "%s", mailtoolFriendly(err))
			continue
		}
		b.WriteString(strings.TrimRight(out, "\n"))
	}
	return b.String(), nil
}

// mailReadArgs mail_read 参数。
type mailReadArgs struct {
	Account string `json:"account" jsonschema:"可选：按账户名或邮箱地址过滤（UID 在各账户间独立，跨账户读时建议指定）"`
	UID     uint32 `json:"uid" jsonschema:"邮件 UID（从 mail_fetch / mail_list / mail_search 结果获得）"`
}

// mailRead 按 UID 读取单封邮件（mailtool read 输出：头部 + 纯文本正文 + 附件清单）。
func (d *Dispatcher) mailRead(ctx context.Context, args mailReadArgs) (string, error) {
	acc, err := d.resolveMailAccount(ctx, args.Account)
	if err != nil {
		return mailtoolFriendly(err), nil
	}
	out, err := d.runMailtool(ctx, 60*time.Second, "read", "--account", acc, "--uid", fmt.Sprint(args.UID))
	if err != nil {
		return mailtoolFriendly(err), nil
	}
	return fmt.Sprintf("（账户 %s）\n%s", acc, strings.TrimRight(out, "\n")), nil
}

// mailSendArgs mail_send 参数。
type mailSendArgs struct {
	FromAccount string   `json:"from_account" jsonschema:"可选：发件账户名或邮箱地址；不传=默认账户（第一个）"`
	To          []string `json:"to" jsonschema:"收件人邮箱（数组，至少一个）"`
	CC          []string `json:"cc" jsonschema:"抄送邮箱（数组，可选）"`
	Subject     string   `json:"subject" jsonschema:"邮件主题（必填）"`
	Body        string   `json:"body" jsonschema:"正文；纯文本（html=true 时为 HTML 片段）"`
	HTML        bool     `json:"html" jsonschema:"正文是否为 HTML（默认 false 纯文本）"`
	Attachments []string `json:"attachments" jsonschema:"本地附件绝对路径数组（可选，多个）"`
}

// mailSend SMTP 发信（经 mailtool send）。
func (d *Dispatcher) mailSend(ctx context.Context, args mailSendArgs) (string, error) {
	acc, err := d.resolveMailAccount(ctx, args.FromAccount)
	if err != nil {
		return mailtoolFriendly(err), nil
	}
	cmdArgs := []string{"send", "--account", acc, "--subject", args.Subject, "--body", args.Body}
	if len(args.To) > 0 {
		cmdArgs = append(cmdArgs, "--to", strings.Join(args.To, ","))
	}
	if len(args.CC) > 0 {
		cmdArgs = append(cmdArgs, "--cc", strings.Join(args.CC, ","))
	}
	if args.HTML {
		cmdArgs = append(cmdArgs, "--html")
	}
	if len(args.Attachments) > 0 {
		cmdArgs = append(cmdArgs, "--attach", strings.Join(args.Attachments, ","))
	}
	out, err := d.runMailtool(ctx, 120*time.Second, cmdArgs...)
	if err != nil {
		return "邮件发送失败：" + err.Error(), nil
	}
	return "✅ 邮件已发送（账户 " + acc + "）\n" + strings.TrimSpace(out), nil
}

// mailSearchArgs mail_search 参数。
type mailSearchArgs struct {
	Account string `json:"account" jsonschema:"可选：按账户名或邮箱地址过滤；不传=所有账户（结果按账户分组）"`
	Query   string `json:"query" jsonschema:"搜索词：包含 @ 时按发件人过滤，否则按关键词过滤主题/发件人（在最近 50 封内）"`
	Limit   int    `json:"limit" jsonschema:"最多返回多少封，默认 10，最大 50"`
}

// mailSearch 在最近邮件里过滤（mailtool 暂无服务端搜索，这里取最近 50 封的
// 摘要表，按查询词对「发件人/主题」行做不区分大小写的子串匹配）。
func (d *Dispatcher) mailSearch(ctx context.Context, args mailSearchArgs) (string, error) {
	limit := args.Limit
	if limit <= 0 {
		limit = 10
	}
	if limit > 50 {
		limit = 50
	}
	q := strings.ToLower(strings.TrimSpace(args.Query))
	if q == "" {
		return "搜索词为空：请给出发件人（含 @）或关键词。", nil
	}
	targets := []string{args.Account}
	if strings.TrimSpace(args.Account) == "" {
		names, err := d.mailAccounts(ctx)
		if err != nil {
			return mailtoolFriendly(err), nil
		}
		targets = names
	}
	var b strings.Builder
	total := 0
	for i, acc := range targets {
		out, err := d.runMailtool(ctx, 60*time.Second, "list", "--account", acc, "--limit", "50")
		if err != nil {
			continue
		}
		var hits []string
		lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
		for _, line := range lines {
			low := strings.ToLower(line)
			if strings.Contains(low, q) {
				hits = append(hits, line)
				if len(hits) >= limit {
					break
				}
			}
		}
		if len(hits) == 0 {
			continue
		}
		if i > 0 && b.Len() > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "== 账户 %s ==\n%s", acc, strings.Join(hits, "\n"))
		total += len(hits)
	}
	if total == 0 {
		return fmt.Sprintf("搜索 %q：最近 50 封内没有匹配的发件人/主题。", args.Query), nil
	}
	return fmt.Sprintf("搜索 %q 命中 %d 封（新→旧，UID 可用于 mail_read）：\n\n%s",
		args.Query, total, b.String()), nil
}
