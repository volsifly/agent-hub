# 钉钉机器人通道接入说明

小满（Xiaoman）支持通过钉钉机器人收发消息：钉钉侧发消息 → 调度员调度 CLI agent 执行 →
回复自动推回钉钉。本地网页聊天与任务钩子链路完全不受影响。

## 实现方案

参考本机钉钉项目的接入方式实现（Stream 模式）：

- `/home/volsifly/work/hongling/dingtalk-file-sync-robot`：内置 Stream 协议客户端
  （`src/client.ts`）——gettoken → `POST /v1.0/gateway/connections/open` 订阅 →
  WebSocket 长连接，机器人消息回调 topic 为 `/v1.0/im/bot/messages/get`，
  出站用 `/v1.0/robot/groupMessages/send` 与 `/v1.0/robot/oToMessages/send`。
- `/home/volsifly/work/hongling/dingtalk-stream-sdk-nodejs`：同一协议的独立 SDK。
- `/home/volsifly/AI-WORK-SPACE/dingtalk-notify`：出站 `sampleMarkdown` 消息体构造。

本项目用 Python（`websockets` + `httpx`，均为现有依赖，无新增第三方包）复刻该协议，
适配层代码在 `app/dingtalk.py`。

## 消息链路

- **入站**：钉钉机器人消息（Stream 回调）→ 解析文本（自动去掉 @机器人 前缀）→
  归入**共享会话** `config.SHARED_SESSION_ID`（小满的设计：所有渠道/所有对话
  共享同一上下文，不按渠道或用户隔离）→ 调
  `task_queue.create_task(..., channel="dingtalk")` 进现有异步任务队列，
  **完全复用既有调度链路**。每条 user/assistant 消息都带
  `messages.channel='dingtalk'` 标识来源。
- **出站**：出站推送器按 session 增量轮询 `messages` 表（与前端轮询同思路），
  推送**共享会话里的全部 assistant 回复**（小满的设计：所有渠道完全共享，
  web/微信/系统事件/任务完成汇报都推，不按 channel 过滤）：markdown 内容发
  `sampleMarkdown`，纯文本发 `sampleText`；群聊可 @ 触发人（文本消息用官方
  `atUerIds` 字段，markdown 用 @昵称前缀）。引用回复取共享会话里最近一条用户消息，
  同样不按渠道过滤。每条消息自带 `channel` 标识供区分来源；以 `[静默]` 开头的
  回复照旧不推送（调度管线本就不落库，适配层再兜一道）。
- 重启后只推送新回复，不会重放历史消息；Stream 服务端 60s 重推按 msgId 去重。

## 配置

在项目根目录 `.env` 中追加（任一核心凭据缺失时通道自动禁用，不影响原有功能）：

```ini
# 核心凭据（企业内部应用机器人，齐全即启用通道）
DINGTALK_APP_KEY=dingxxxxxxxxxxxxxxxx
DINGTALK_APP_SECRET=xxxxxxxxxxxxxxxxxxxxxxxx
DINGTALK_ROBOT_CODE=dingxxxxxxxxxxxxxxxx

# 可选
DINGTALK_REPLY_TITLE=小满          # markdown 回复默认标题
DINGTALK_POLL_INTERVAL=1.0              # 出站推送轮询间隔（秒）
DINGTALK_AT_SENDER=1                    # 群聊回复 @ 触发人
DINGTALK_ALLOWED_SENDERS=123,456        # 仅允许这些 staffId 触发调度（留空不限）

# 可选：HTTP 回调模式（Stream 与回调可二选一或并存）
DINGTALK_CALLBACK_TOKEN=xxxx
DINGTALK_CALLBACK_AES_KEY=xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx   # 43 位 base64
```

aesKey 加解密使用 `cryptography`（当前 venv 已安装）；未安装时 HTTP 回调模式不可用，
Stream 模式不受影响。

## 启动

默认与主服务同进程（`run.py` 的 lifespan 自动拉起/停止，无需额外操作）：

```bash
.venv/bin/python run.py
```

也可以独立进程运行（与主服务共用 SQLite，任务由先取到的进程执行）：

```bash
.venv/bin/python scripts/run_dingtalk.py
```

## 状态与调试

- `GET /api/dingtalk/status`：通道状态（enabled / connected / 已绑定会话 / 最近错误）。
- `POST /api/dingtalk/callback`：HTTP 回调模式入口（未配置时返回 400）。
- 日志前缀 `[dingtalk]`，与既有 `[task-queue]` / `[events]` 日志并存。

## 钉钉开放平台侧配置

1. 创建企业内部应用，开通"机器人"能力，取 AppKey/AppSecret/RobotCode 填入 `.env`。
2. 消息接收模式选 **Stream 模式**（无需公网回调地址）；若用 HTTP 模式则填回调 URL
   `http://<host>:8058/api/dingtalk/callback`，消息类型勾选"文本"。
3. 单聊回复无需额外权限；群聊推送到未发消息的群需要该群先 @ 过机器人（官方限制，
   群会话建立后 openConversationId 才会随消息带来并被适配层记住）。

## 渠道配置与兼容

管理页「渠道」中的钉钉卡片可进入配置；也可在「设置」页编辑。可编辑字段为 `enabled`、`app_key`、`app_secret`、`robot_code`。保存时同时写入 `data/settings.json` 的 `channels.dingtalk` 和兼容用的旧 `dingtalk` 段；敏感字段留空保留原值，读取接口不返回 `app_secret` 明文。旧格式仍可读取，两个段同名字段冲突时 `channels.dingtalk` 优先。

生效优先级为已保存设置 > 进程环境变量 > `.env` > 代码默认值；其中仅上述四项支持设置文件，其他 `DINGTALK_*` 参数仍由环境变量或默认值提供。配置保存后既有逻辑会重连钉钉渠道。环境变量和设置文件不会因升级自动迁移或修改；首次保存钉钉配置后才写入新段。
