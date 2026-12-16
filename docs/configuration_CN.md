# 配置说明

本文档提供 `chord-gateway` 的字段级配置说明。

## 顶层字段

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|---|---|---|---|---|
| `ims` | object | 是 | - | IM 适配器映射。已实现的 adapter 为 `wechat`、`feishu`、`telegram`、`wecom`、`dingtalk`、`discord` 和 `slack`。 |
| `workspaces` | object | 否 | - | 以 workspace ID 为 key 的工作区映射。value 只定义工作区路径。 |
| `chord_path` | string | 否 | `chord` | chord 可执行文件路径，支持 `~` 展开。 |
| `chord_state_dir` | string | 否 | Chord 默认状态目录 | managed headless 与 takeover CLI 共用的 Chord 状态目录；TUI 使用自定义 `--state-dir` 时设置相同路径。支持 `~` 展开。 |
| `idle_timeout` | string | 否 | `30m` | 空闲超时（Go duration 格式）。 |
| `event_visibility` | object | 否 | 除 `background_result`（`true`）外全部 `false` | 控制面事件可见性。 |
| `session_pins_file` | string | 否 | `<state_dir>/session-pins.json` | 自定义会话 pin 文件路径。 |
| `proxy_url` | string | 否 | - | 可选的全局出站代理，作用于所有 IM 流量。为空表示直连。见[代理](#代理)。 |

推荐配置结构：

```yaml
ims:
  wechat:
    base_url: https://ilinkai.weixin.qq.com
    owner: {account_id: bot_example, user_id: user_example}
    chat_bindings:
      user_example: default
  feishu:
    app_id: cli_xxx
    app_secret: your-app-secret
    owner: {account_id: cli_xxx, user_id: ou_owner_xxx}
    chat_bindings:
      oc_project_a: project-a
      oc_project_b: project-b
workspaces:
  default:
    path: ~/project
  project-a:
    path: ~/work/project-a
  project-b:
    path: ~/work/project-b
```

配置文件中的 `ims` 和 `workspaces` 现在都必须使用上面的 map 结构；旧的 list / sequence 形式已不再支持，`/bind` 也只会读写这种 map 结构。

## `ims`

支持的适配器 key：

- `wechat`
- `feishu`
- `telegram`
- `wecom`
- `dingtalk`
- `discord`
- `slack`

每种适配器最多允许一个配置。

### 微信配置（`ims.wechat`）

任务型指南：[微信 iLink 接入指南](./wechat_CN.md)

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|---|---|---|---|---|
| `base_url` | string | 否 | `https://ilinkai.weixin.qq.com` | 微信 iLink API 地址 |
| `owner` | object | 配对后 | - | `account_id`, `user_id` |
| `chat_bindings` | object | 绑定后 | - | chat ID → workspace ID |
| `token_path` | string | 否 | `<state_dir>/wechat/token.json` | 自定义微信扫码登录 session token 的持久化路径。支持 `~` 展开。 |
| `proxy_url` | string | 否 | - | 该适配器的单独代理覆盖。见[代理](#代理)。 |

说明：

- `base_url` 和登录返回的地址都必须使用 HTTPS。即使是回环地址，也会拒绝 HTTP，因为机器人 token 会作为 bearer token 发送。地址中不能包含用户凭据、查询参数或片段。微信 HTTP client 不会跟随任何 API 重定向，包括 HTTPS 到 HTTPS 的重定向；会将重定向响应返回给调用方。
- 未设置 `base_url` 时，登录返回的地址和 token 文件中保存的地址都必须使用 HTTPS。如果保存的地址未通过校验，请重新扫码登录。
- 二维码登录接口要求 `bot_type=3`。
- gateway 已将这个固定协议常量硬编码，不再暴露为配置项。
- 每个微信聊天通过显式绑定选择工作区。
- 微信扫码 token 属于运行时状态，不是静态配置。默认以 JSON 保存到 `<state_dir>/wechat/token.json`；只有在需要自定义密钥存储位置时才设置 `token_path`。

### 飞书配置（`ims.feishu`）

任务型指南：[飞书接入指南](./feishu_CN.md)

| 字段 | 类型 | 必填 | 默认值 | 说明 |
|---|---|---|---|---|
| `app_id` | string | 是 | - | 飞书应用 ID |
| `app_secret` | string | 是 | - | 飞书应用密钥 |
| `owner` | object | 配对后 | - | `account_id`, `user_id` |
| `chat_bindings` | object | 绑定后 | - | 从飞书 chat ID 到 workspace ID 的映射。每个聊天使用前都需绑定，单工作区也不例外。 |
| `proxy_url` | string | 否 | - | 该适配器的单独代理覆盖。见[代理](#代理)。 |

飞书使用长连接模式接收事件：

- 不需要配置公网回调地址。
- 不需要配置 `verification_token`、`encrypt_key`、`listen` 或 `webhook_path`。
- 在飞书开放平台的“事件与回调”中，应选择“使用长连接接收事件”。
- 在事件订阅中订阅 `im.message.receive_v1`。
- 如果希望使用飞书交互卡片处理确认/提问流程，还需要在回调配置中添加 `card.action.trigger`。

### Telegram 配置（`ims.telegram`）

任务型指南：[Telegram 接入指南](./telegram_CN.md)

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `bot_token` | string | 是 | BotFather 签发的 Bot token；配置中不支持自定义 API endpoint |
| `owner` | object | 配对后 | `account_id` 为数字 Bot ID，`user_id` 为 owner 的数字 user ID，均保存为字符串 |
| `chat_bindings` | object | 绑定后 | 数字 chat ID 字符串 → workspace ID；群 ID 保留负号 |
| `proxy_url` | string | 否 | 该适配器的单独代理覆盖。见[代理](#代理)。 |

使用 Bot API 长轮询；已有 webhook 会阻止启动，Gateway 不会自动删除。首次只需 `bot_token`，通过前台 `--pair` 和私聊 `/bind` 写回授权。

### 企业微信配置（`ims.wecom`）

接入操作见[企业微信指南](./wecom_CN.md)。只支持智能机器人 API 长连接模式，连接地址固定为 `wss://openws.work.weixin.qq.com`。YAML 中的 `endpoint` 为未知字段，会被忽略并提示警告，不会覆盖连接地址。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `bot_id` | string | 是 | 智能机器人 bot ID |
| `secret` | string | 是 | 智能机器人 secret |
| `owner` | object | 配对后 | `account_id` 和 `user_id`，由配对写入 |
| `chat_bindings` | object | 绑定后 | 编码后的聊天 ID → workspace ID，由 `/bind` 写入 |
| `proxy_url` | string | 否 | 该适配器的单独代理覆盖。见[代理](#代理)。 |

首次配对和后续绑定均先发送固定探测消息，成功 ACK 后才保存。bot ID 不变时轮换 secret 保留原 owner。换 bot ID 需停服，在本机控制终端执行 `chord-gateway -f config.yaml pairing reset --platform wecom`，输入 `wecom` 确认后重新配对。

### 钉钉配置（`ims.dingtalk`）

部署指南：[钉钉](./dingtalk_CN.md)。四项身份与凭据必填，不自动推导机器人编码。

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `client_id` | string | 是 | 企业内部应用 AppKey |
| `client_secret` | string | 是 | 企业内部应用 AppSecret |
| `robot_code` | string | 是 | 控制台配置的机器人编码 |
| `corp_id` | string | 是 | 企业 ID |
| `owner` | object | 配对后 | `account_id`、`user_id` |
| `chat_bindings` | object | 绑定后 | Gateway 编码目标 ID → 工作区 ID，由 `/bind` 保存 |
| `proxy_url` | string | 否 | 该适配器的单独代理覆盖。见[代理](#代理)。 |

首次 Stream 连接后需员工私聊 `hello` 验证身份，钉钉绑定才可被授权；保存绑定前会主动探测候选目标。无可配置 webhook、API host 或 Stream endpoint。Access token 只保存在内存。

### Discord 配置（`ims.discord`）

任务型指南：[Discord 机器人接入](./discord_CN.md)

| 字段 | 类型 | 必填 | 默认值 | 说明 |
| --- | --- | --- | --- | --- |
| `bot_token` | string | 是 | - | Discord bot token，按敏感凭据保护 |
| `application_id` | string | 是 | - | 与认证 Bot 关联的应用 ID |
| `owner` | object | 配对后 | - | `account_id` 为认证后的 Bot user ID，`user_id` 为配对 owner |
| `chat_bindings` | object | 绑定后 | - | DM、文字频道或 thread ID → 工作区 ID |
| `proxy_url` | string | 否 | - | 该适配器的单独代理覆盖。见[代理](#代理)。 |

Discord 接收 Bot DM 和服务器频道/thread 中显式 @Bot 的消息，不提供 `message_content` 开关，也不申请 privileged intent。每个 thread 都需独立绑定并具备访问权限，不使用父频道路由。安装权限为 View Channel、Send Messages、Send Messages in Threads。

### Slack 配置（`ims.slack`）

操作指南：[Slack 接入指南](./slack_CN.md)

| 字段 | 类型 | 必填 | 说明 |
| --- | --- | --- | --- |
| `app_token` | string | 是 | 授予 `connections:write` 的 app-level token |
| `bot_token` | string | 是 | Bot 安装 token |
| `app_id` | string | 是 | 与 Bot 和 Socket Mode hello 核验的 App ID |
| `team_id` | string | 是 | 通过 `auth.test` 核验的 workspace/team ID |
| `owner` | object | 配对后 | 核验后的账号身份与 owner 用户 ID |
| `chat_bindings` | object | 绑定后 | 根频道 ID 或编码的 thread 目标 → workspace ID |
| `proxy_url` | string | 否 | 该适配器的单独代理覆盖。见[代理](#代理)。 |

根聊天使用 `/chord bind ...`，thread 内使用 `@Bot /bind ...`；各根目标与 thread 需独立绑定。四项凭据均必填，API 地址固定，不支持 YAML 覆盖。权限、安装和目标范围见 Slack 指南。

### 授权与绑定

所有平台都只接受配对 owner 的输入。首次运行 `chord-gateway --pair`，微信/飞书/Telegram/企业微信/钉钉/Discord 私聊使用 `/bind "<directory>" <pairing_code>`，Slack App 私聊使用 `/chord bind "<directory>" <pairing_code>`。后续绑定省略配对码；Slack 根目标使用 `/chord bind ...`，thread 内使用 `@Bot /bind ...`。所有聊天都必须显式绑定，单工作区也不例外。

命令会注册已存在的目录，并在持久保存 YAML 后启用聊天绑定。目录按真实文件系统身份复用，不会创建或克隆目录；切换目录前必须处理完待执行输入、后台任务和交互。路径和恢复规则见[配对指南](./pairing_CN.md)。手工修改配置需先停服务，再修改并重启。

## 代理

可选的 IM API 与长连接出站代理：

```yaml
proxy_url: "http://127.0.0.1:8080"
ims:
  telegram:
    bot_token: your-bot-token
    proxy_url: "socks5h://127.0.0.1:1080"
```

- 顶层 `proxy_url` 作用于所有 IM；`ims.<platform>.proxy_url` 覆盖该平台。
- 优先级：各 IM > 全局。为空表示直连；环境代理变量会被忽略。
- 支持 `http`、`https`、`socks5`、`socks5h`（Go 内 `socks5` 与 `socks5h` 行为一致）。
- WebSocket 长连接（Discord Gateway、Slack/飞书/企业微信/钉钉 socket）**不支持 `https` 代理**。某平台的有效代理在设置单独 `proxy_url` 时取该值，否则取全局值；当 WebSocket 平台解析到 `https` 有效代理时会在启动时被拒绝。这些平台如需代理请使用 `http`、`socks5` 或 `socks5h`。
- WebSocket 长连接会自动把 `socks5h` 降级为 `socks5`，两种写法都可直接使用。
- 必须写明 scheme；URL 中的账号口令不会记入日志。

## `workspaces`

`workspaces` 是一个以 workspace ID 为 key 的映射：

```yaml
workspaces:
  project-a:
    path: ~/work/project-a
  project-b:
    path: ~/work/project-b
```

每个 workspace value 支持：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `path` | string | 是 | 项目目录（绝对路径或 `~`） |

校验规则：

- workspace ID 必须非空且唯一。
- workspace 路径会在使用前展开 `~`。
- 路由规则统一配置在各自 IM 适配器下，不放在 workspace 条目里。

## 路由模型

gateway 使用“IM 自带路由”模型：

- 微信、飞书、Telegram、企业微信、钉钉、Discord 和 Slack 都通过 `chat_bindings` 指定聊天到工作区的映射。
- workspace 不包含任何 IM 特定路由字段。

这样 workspace 定义保持稳定，而每个 IM 自己声明“收到消息时该进入哪个 workspace”。

## `event_visibility`

控制面事件开关：

- `agent_started`
- `agent_notify`
- `background_result`
- `context_notice`
- `info`
- `toast`
- `todos`

核心事件始终订阅，无法关闭。其中包括 `agent_done`，因此只有工具调用、没有 assistant 文本的 SubAgent 完成轮次也一定会展示摘要。

大部分开关默认关闭。`background_result` 是例外：后台任务完成结果默认推送到聊天，设置 `background_result: false` 可关闭推送；结果仍保留在 Chord 会话中。

`agent_started` 与 `agent_notify` 为避免编排更新刷屏而默认关闭。`done_completion` 始终订阅，用于非 loop Done 完成报告。`todos` 仅在启用后订阅、计数和转发。`activity` 始终订阅，用于跟踪实际工作状态，但长时间提醒不会直接暴露低层 phase。`context_notice` 默认关闭，因为把持久化的上下文压力提示推到聊天里属于产品取舍、而不是正确性要求；推送量与「撤回不生效」的说明见 [event-visibility_CN.md](./event-visibility_CN.md)。

## 配置与状态目录解析

配置文件优先级：

1. `--config` / `-f`
2. `CHORD_GATEWAY_CONFIG`
3. `$XDG_CONFIG_HOME/chord-gateway/config.yaml`
4. `~/.config/chord-gateway/config.yaml`

状态目录优先级：

1. `CHORD_GATEWAY_STATE_DIR`
2. `$XDG_STATE_HOME/chord-gateway`
3. `~/.local/state/chord-gateway`

额外路径行为：

- `CHORD_GATEWAY_LOG_FILE` 可以覆盖默认日志文件位置。
- 默认日志文件为 `<state_dir>/gateway.log`；达到 10 MiB 后轮转，保留 3 个备份，轮转后的日志不会 gzip 压缩。
- `session_pins_file`、`ims.wechat.token_path`、`chord_path`、`chord_state_dir` 和 `workspaces.<id>.path` 支持 `~` 展开。
- gateway 不会监听外部配置文件变更；配置只在启动时加载。
- 如果同组用户或其他用户有权读取或写入配置文件，网关会拒绝启动。在 Unix 上，文件必须由当前运行账号或 root 所有；如有需要，先将文件所有者设为运行 gateway 的账号，再用 `chmod 600 config.yaml` 限制访问，请将文件名替换为实际配置路径。macOS 还会拒绝扩展 ACL，可用 `chmod -N config.yaml` 移除，请将文件名替换为实际配置路径；exFAT 等不支持 ACL 的卷只检查所有者和权限位，配置写回时会移除新文件从目录继承的 ACL。在 Windows 上，文件必须由当前运行账号、SYSTEM 或 Administrators 拥有，DACL 也只能向这些主体授予访问权限。
- 配置中不支持或已移除的 YAML 字段（包括通过锚点和合并继承的字段）会带源字段行号记录到 gateway 日志并被忽略；文件其余部分仍会正常加载。
- `/bind` 在 YAML 持久写回后更新对应平台的 owner 和 `chat_bindings`，本机 `pairing reset --platform <platform>` 则清除该平台身份和绑定；其他配置变更仍需要重启。`/bind` 要求路径是已存在的目录，并可能在保留常见注释的同时规范化 YAML 格式。

状态目录包含：

- 日志
- 微信 token 文件（默认 `<state_dir>/wechat/token.json`）
- 会话 pin（默认 `<state_dir>/session-pins.json`）
- 会话移交阻断（`<state_dir>/session-transfers.json`）

`chord_state_dir` 指向 Chord 自己的状态目录，与上面的 gateway 状态目录不同。不设置时沿用 Chord 默认值；如果源 TUI 使用自定义目录，应填写相同路径，让接管查询与目标恢复访问同一份会话和运行时记录。它不会改变 IM 或工作区授权。

## Session pin 行为

gateway 会按绑定存储一个 pin 的 Chord session ID，绑定键为：

```text
platform + account + owner + workspace + chat (encoded)
```

这意味着即使指向同一个 workspace，不同群聊和不同 IM 也会保留各自独立的 pinned session。

如果未设置 `session_pins_file`，默认路径为 `<state_dir>/session-pins.json`。

移交阻断优先于 pin，网关重启后仍会保留。阻断期间，普通输入和自动重启不能拉回原会话，也不会改用新会话。接管到当前聊天时，网关先保存 pin，再向 Chord 确认激活。恢复命令见[会话接管](./usage_CN.md#会话接管)。

## 飞书绑定流程

绑定聊天和切换目录的步骤见[飞书指南 — 多工作区路由](./feishu_CN.md#多工作区路由与-bind)。`chat_bindings` 字段的含义与约束见上文。

## 示例：飞书多工作区

当你希望不同飞书群聊进入不同 workspace 时，可使用：

```yaml
ims:
  feishu:
    app_id: cli_xxx
    app_secret: your-app-secret
    owner: {account_id: cli_xxx, user_id: ou_owner_xxx}
    chat_bindings:
      oc_project_a: project-a
      oc_project_b: project-b
workspaces:
  project-a:
    path: ~/work/project-a
  project-b:
    path: ~/work/project-b
chord_path: chord
idle_timeout: 30m
event_visibility:
  background_result: true
  agent_started: false
  agent_notify: false
  context_notice: false
  info: false
  toast: false
  todos: false
```

## 示例：微信 + 飞书多工作区

当你希望微信固定一个 workspace，而飞书不同群绑定到不同 workspace 时，可使用：

```yaml
ims:
  wechat:
    base_url: https://ilinkai.weixin.qq.com
    owner: {account_id: bot_example, user_id: user_example}
    chat_bindings:
      user_example: project-a
  feishu:
    app_id: cli_xxx
    app_secret: your-app-secret
    owner: {account_id: cli_xxx, user_id: ou_owner_xxx}
    chat_bindings:
      oc_project_a: project-a
      oc_project_b: project-b
workspaces:
  project-a:
    path: ~/work/project-a
  project-b:
    path: ~/work/project-b
chord_path: chord
idle_timeout: 30m
event_visibility:
  background_result: true
  agent_started: false
  agent_notify: false
  context_notice: false
  info: false
  toast: false
  todos: true
```

在这个示例中：

- 已绑定的微信消息都进入 `project-a`
- 飞书群 `oc_project_a` 进入 `project-a`
- 飞书群 `oc_project_b` 进入 `project-b`

运行时状态与重启行为见[运维说明](./operations_CN.md#消息投递与重启)。

账号锁基于已验证的稳定账号，覆盖同一 OS 用户的本机实例；跨主机部署仍须保证单活。
