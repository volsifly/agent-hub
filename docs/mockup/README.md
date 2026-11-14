# 小满浅色界面效果图

设计输入为 `../xiaoman-web-feature-spec.md`。静态原型无外部字体、图片、脚本或服务依赖，不连接线上 API。示例任务、时间、状态和台账均为设计用数据。

主图 `xiaoman-light.png` 为 1440 像素宽；`xiaoman-light@2x.png` 保留浏览器 1440 CSS 像素、deviceScaleFactor=2 的原始截图（2880 像素宽）。主图从 2x 原图经 Lanczos 重采样，以同时保留 2x 渲染和指定的交付宽度。完整页面截图避免内容裁切。

## 复现

```bash
cd /home/volsifly/AI-WORK-SPACE/agent-hub
node docs/mockup/render.cjs
ls -l docs/mockup/xiaoman-light.png
file docs/mockup/xiaoman-light.png
```

使用本机已有 `/usr/bin/google-chrome-stable` 与 Pillow；不安装依赖、不联网下载。Playwright 已探测存在，但脚本启动浏览器受沙箱限制，因此实际采用下面的 Chrome CLI 命令。`render.cjs` 将同一套测量、截图、裁掉额外底部留白及重采样步骤封装为可复现脚本，在允许启动 Chrome 的普通终端中运行。尺寸、导航数量和文件大小记录见 `render-report.json`。

实测成功的截图命令（先测量页面自然高度 2261px，再加 88px 安全留白，裁掉额外留白并生成交付图）：

```bash
/usr/bin/google-chrome-stable --headless --no-sandbox --disable-dev-shm-usage --disable-background-networking --hide-scrollbars --force-device-scale-factor=2 --window-size=1440,2349 --screenshot=/home/volsifly/AI-WORK-SPACE/agent-hub/docs/mockup/xiaoman-light@2x.png file:///home/volsifly/AI-WORK-SPACE/agent-hub/docs/mockup/xiaoman-light.html
python3 -c 'from PIL import Image; p="docs/mockup/xiaoman-light@2x.png"; im=Image.open(p).crop((0,0,2880,4522)); im.save(p,optimize=True); im.resize((1440,2261),Image.Resampling.LANCZOS).save("docs/mockup/xiaoman-light.png",optimize=True)'
```

## 设计范围

- 第一屏为问答首页，包含问答/管理切换、Agent 状态、LLM、真实事件说明路径 `/event-api.html`、网页/钉钉渠道标识、消息气泡、执行卡片、输入框和附件入口。
- 第二屏为 `/admin` 工作区标签，展示全部十个管理标签、工作区列表、分页、查看/编辑/删除、新增工作区和 `task_desc` 详情。
- 「更新摘要」按用户要求绘制，显式标注「设计新增」；输入文档描述的现有页面尚无这个手动入口。字段预览只是弹窗字段的展示，不代表已实现新的编辑流程。
- 右侧「当前会话」及关联执行是对现有消息、渠道和 runs 信息的设计整理；没有增加会话切换或会话管理能力。
- 卡片采用 12–16px 圆角；状态统一使用浅底深字。窄屏表格允许横向滚动。

## 色彩变量对照

暗色参考取自说明文档，未提供的暗色 token 不推测。浅色为本稿实际使用值。

| CSS 变量 / 语义 | 现有暗色参考 | 本稿浅色 |
|---|---|---|
| `--bg` 页面 | `#0F1420` / `#0F1117` | `#F5F7FB` |
| `--card` 卡片 | 文档未给出 | `#FFFFFF` |
| `--line` 描边 | 文档未给出 | `#E2E8F0` |
| `--fg` 文字 | 文档未给出 | `#1E293B` |
| `--dim` 次级文字 | 文档未给出 | `#64748B` |
| `--acc` 品牌主色 | `#4F8CFF` / `#5B8CFF` | `#3B82F6` |
| 主色深 / 浅变体 | 文档未给出 | `#2563EB` / `#EFF6FF` |
| `--violet` 克制点缀 | `#7C6BFF` | `#7C6CEF` |
| `--ok` 成功 | `#3FBF6F` | `#16A34A`，浅底 `#DCFCE7` |
| `--err` 失败 | `#E06456` | `#DC2626`，浅底 `#FEE2E2` |
| `--warn` 警告 | `#E0A83F` | `#D97706`，浅底 `#FEF3C7` |
| 运行 / 排队 | 主色语义 | `#2563EB`，浅底 `#DBEAFE` |
| 取消 / 禁用 | 中性灰语义 | `#64748B`，浅底 `#F1F5F9` |
