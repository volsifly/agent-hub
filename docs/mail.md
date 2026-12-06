# 邮件能力（外部工具 go-mail-tool / mailtool）

> 2026-11-21 起邮件能力统一由独立 CLI 工具 **go-mail-tool**（`mailtool`）提供，
> 小满不再自建 IMAP/SMTP 栈。旧的自建实现（`internal/mail`、`cmd/mailpoll`、
> `data/mail.json` 配置）已删除/退役。

## 架构

- **工具与代码**：`/home/volsifly/work/go-mail-tool`（独立 Go 项目，与小满代码零依赖）。
  - IMAP 收信 / SMTP 发信，支持账户密码与 Gmail OAuth2（XOAUTH2）；
  - 每账户可配独立出站代理（`socks5://` / `socks5h://`，Gmail 走本机
    `socks5h://127.0.0.1:10808`）；
  - Gmail OAuth2 默认使用内置共享客户端（Thunderbird 公开凭据），无需自建
    Google Cloud 项目；token 自动刷新并持久化。
- **统一配置**：`~/.go-mail-tool/config.json`（0600），当前账户：
  - `gmail` = volsifly@gmail.com（OAuth2，SOCKS5 代理）；
  - `qq` = volsifly@qq.com（密码授权码，直连）。
- **调度员工具**：`mail_fetch` / `mail_list` / `mail_read` / `mail_send` /
  `mail_search` 由 `internal/dispatcher/mail_tools.go` 封装，实际执行
  `mailtool list|read|send|account list`（可用环境变量 `MAILTOOL_BIN` 覆盖
  二进制路径）。
- **自动收取**：`mailtool serve` 常驻轮询所有账户（默认每 5 分钟，UID 水位线
  去重、状态存 `~/.go-mail-tool/state.json`），把一轮全部新邮件聚合成一条
  `new_mail_batch` 批次事件，POST 回小满事件接口（见下）。

## 事件回调（与旧 mailpoll 相同的契约）

`POST http://127.0.0.1:8058/api/events`：

```json
{"type":"email","event_name":"new_mail_batch","channel":"email",
 "source":"imap_poll","content":"<批次文本>","session_id":"default",
 "payload":{"batch":true,"count":N,"accounts":[...],"uids":[...],"source":"imap_poll"}}
```

调度员按 `data/AGENTS.md` 的「邮件处理」规则只播报重要邮件。

## 常用命令

```bash
cd /home/volsifly/work/go-mail-tool
./mailtool account list                     # 统一配置里的账户
./mailtool folders --account gmail          # 列 IMAP 文件夹（走 SOCKS5）
./mailtool list    --account qq --limit 10  # 最近邮件
./mailtool read    --account gmail --uid 42 # 读单封
./mailtool send    --account qq --to a@b.com --subject Hi --body '...'
./mailtool gmail token --name gmail         # 查看/刷新 OAuth2 token
./mailtool serve                            # 常驻自动收取 + 通知小满
./mailtool serve --once                     # 单轮收取（cron/排查用）
```

## 运维注意

- `serve` 由 **PM2** 常驻托管（应用名 `mailtool`，id=17）：
  `pm2 start /home/volsifly/work/go-mail-tool/mailtool --name mailtool --interpreter none -- serve`；
  日志在 `~/.pm2/logs/mailtool-out.log`；SIGINT/SIGTERM 优雅退出，崩溃自动重启。
- 2026-11-21 退役切换当天发现：小满本身就是 PM2 应用 `agent-hub-go`（id=8）。
  直接 kill 进程会触发 PM2 每 2 秒重启旧实例、与手工拉起的进程抢 8058 端口
  （日志刷 `HTTP 监听失败 ... address already in use`）。重启小满的正确姿势：
  重建 `bin/xiaoman` 后执行 `pm2 restart agent-hub-go`。
- 旧的定时任务「邮件收取（独立mailpoll·3小时）」（scheduled_jobs id=86）已于
  2026-11-21 停用（enabled=0），避免与 `mailtool serve` 双路重复推送。
- `data/mail.json` 已废弃（不再读取）；其中的凭据已迁移进
  `~/.go-mail-tool/config.json`，旧文件可按需删除。
- 2026-11-21 之前遗留的一批邮件排障探针定时任务（id 100–121 中的 tmp/probe
  任务）已清理。
