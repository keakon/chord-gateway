# 兼容策略

Chord Gateway 仍处于 1.0 之前版本。本文档记录当前**刻意保留**的少量兼容路径，以及后续移除这些兼容路径时应遵守的规则。

## 所需的 `chord headless` 协议能力

请使用 Chord v0.9.0 或更高版本；会话接管、`/status` 工作流进度和权限自动拒绝通知依赖更早版本缺少的协议。使用的 Chord 构建必须支持以下全部能力：

- 带单调递增 `seq` 的状态事件，以及 `input_result` 输入消费回执。
- `confirm_resolved` 事件，包含 `request_id`、`tool_name`、`agent_id`，以及值为 `approved`、`denied`、`timeout` 或 `cancelled` 的 `outcome`。没有此事件时，gateway 中过期的确认操作可能仍可点击。
- `confirm_rule_intent_result` 回执，包含 `request_id` 和逐条规则的 `tool`、`pattern` 及可选 `error`。带作用域的 `/allow` 会等待此回执，再报告 Chord 是否记住了所提供的规则。
- `status_response.questions` 持久化问题集合、稳定的 `option_ids`，以及 `question_request`、`question_updated`、`question_resolved` 事件。
- 带 `action` / `operation_id` 的问题命令、关联的 `question_receipt` 回执，以及带 `version`、`binding_id`、`supports_interaction` 的展示确认命令。
- `models` 命令携带唯一 `request_id`，每条 `models_response` 都回显该值；gateway 会忽略未关联或迟到的模型回执。
- `idle` 和 `status_response` 中的后台任务数量。
- 输入队列投影提供完整 target 身份、`view_version`、`view_version_cas: true` 和 `queue_revision`。gateway 修改队列时会携带 `expected_view_version`；视图过期时返回 `input_queue_result: conflict`。不支持视图比较时，gateway 仍可列出队列，但不会执行修改。`works` 中每个 work 的 `outcome`、每条输入的 `wait_work_id` 以及 `restored_held` 是 `/queue` 解释某条输入为何尚未开始所依赖的字段；缺少这些字段的版本仍可列出和编辑队列，但挂起的条目会看起来像普通排队输入。
- 带 SHA-256 校验信息的 `image_result` 已保存图片摘要、带字节偏移和末块标记的有序 `image_artifact` 分块，以及读取图片 artifact 失败时回传的 `request_id`；全部生成图片分块输出后才发送整体 `idle` 事件。

旧的单问题协议及不支持输入回执的构建不受支持，网关不会转换这些旧协议。部署时固定已经验证的 Chord 构建，升级时对照 [Chord headless 文档](https://github.com/keakon/chord/blob/main/docs/headless_CN.md)。能够忽略未知订阅项，并不代表协议兼容。

升级网关后，发送 `/status` 刷新问题集合和答题入口，使用新的入口作答，不再使用旧网关发出的选项按钮。

## 会话接管能力

会话接管需要 `chord takeover preflight/start/status/retry-save --json`、受管 headless 参数（`--gateway-managed`、`--gateway-instance`、`--gateway-transfer-id` 和 `--gateway-checkpoint-id`）及 [headless 移交协议](https://github.com/keakon/chord/blob/main/docs/headless_CN.md#网关管理的会话接管)。受管源端成功移交后以退出码 `20` 退出。源端与目标端必须位于同一 macOS 或 Linux 主机、同一 OS 用户及同一规范化工作区，并使用相同的 Chord 状态目录。

`ready_paused`（或 `state: ready_paused` 的 `ready`）及 `status_response` 必须包含 `paused_inputs` 摘要：

```json
{
  "paused": true,
  "pending_input_count": 1,
  "inputs": [
    {
      "input_id": "input-1",
      "owner_task_id": "task-1",
      "preview": "Review the draft",
      "attachment_count": 1
    }
  ]
}
```

摘要单独报告待处理输入总数，条目数须等于 `min(pending_input_count, 8)`，数量字段不得为负数。input 与 owner ID 须非空、最多 128 字节、不含空白或控制字符，input ID 不得重复。gateway 最多展示八项，每项包含所属任务、最多 160 个 Unicode 字符的单行预览及附件数，展示的 ID 也有长度限制。完整输入正文、附件数据及路径保留在 Chord 会话中，不进入 takeover CLI 状态或 gateway 的移交存储。普通状态回执缺少摘要时，gateway 保留同一会话最后确认的摘要及其目录切换保护。只有明确的空摘要或会话切换才能清除此前已知的待处理输入。

目标必须提供匹配的会话、移交、绑定及检查点 ID，以及 `paused: true` 的有效摘要。网关保存 session pin 后发送 `session_transfer_confirm`，收到匹配且不含错误的 `session_transfer_confirmed` 才开放输入。回执丢失时保持阻断，沿用原移交重试。

网关在接管前检查 Chord 二进制的参数。不支持接管确认的构建，只要符合普通 headless 协议，仍可运行聊天绑定；`/takeover` 会报告缺少能力。详见[会话接管](./usage_CN.md#会话接管)。

接管的工作区身份由 Chord 的 `takeover preflight` 回执确认，执行目录通过 `-d` 单独传入；Gateway 不推导 Git 根目录。`ready`、`ready_paused`、`status_response` 与 `session_switched` 提供 `workspace` 字段，用于校验源端和恢复目标的规范化工作区。CLI 的 `preflight` 状态证明接管请求未被接纳；`prepare_failed` 状态证明该移交尚未冻结源端，只有源实例身份仍然一致且进程存活时，Gateway 才解除准备阶段的路由阻断。

## 当前保留的兼容路径

- 自动恢复 pin 按工作区和路由记录，因此在同一路由上更换平台账号时会延续原会话。本机 `pairing reset` 会连同 owner 和绑定一起清除该平台的自动 pin，重置后的路由从新会话开始。按配对身份隔离 pin 的版本所写入的条目，以及当前解析器不再寻址的 `v2:` 前管道符旧布局条目，在加载时被丢弃，不会改写到其他身份，详见[升级说明](../CHANGELOG_CN.md)。换 owner 重新配对会按单用户部署设计继承原会话；如需隔离请用 `/new` 或删除 pin。
- YAML 中未知字段会被忽略，但会在 gateway 日志中带行号报告，便于发现拼写错误或已移除的字段。已移除的 `event_visibility.activity` 字段不再生效，活动状态跟踪始终启用。
- 重复的 YAML key 保留首次出现的值：后续重复项以 `duplicate key ignored` 告警带行号报告，不再阻止启动；下一次配置变更时会将文件重写为去重后的内容。该次重写还会把 YAML 格式规范化为两空格缩进，因此即使没有重复项，首次变更也可能重排文件。
- 仍接受 Chord headless 对外发出的 `todos` 事件。虽然 Chord 内部也存在名为 `todos_updated` 的协议事件，但当前 headless 对外协议仍暴露 `todos`，gateway 会继续按该外部事件名处理。

## 已移除的兼容路径

以下兼容路径曾在更早版本中存在，但现在已经移除：

- `HandleMessage(imType, chatID, text)` —— 已移除。请使用带结构化 `IncomingMessage` 的 `HandleIncomingMessage`。
- YAML `ims` 和 `workspaces` 的 sequence / list 形式 —— 已移除。请使用以适配器类型 / workspace ID 为 key 的 mapping 形式；`/bind` 也只支持这种 mapping 结构。
- Chord headless `todos` 的裸数组 payload（`[...]`）—— 已移除。当前 Chord 发出的是包装对象 payload（`{"todos":[...]}`），gateway 也只接受这种形式。
- 问题 `decline` 操作与 `declined` 结果 —— 已移除，与 Chord 一致，问题只能回答或取消。请用 `/question-withdraw <id>` 取消问题。
- 基于文件的 intake 去重与 polling 游标 —— 已移除，不做迁移。Intake、去重与游标均为内存态，旧文件不再导入。
- WebSocket 长连接（Discord、Slack、Feishu、WeCom、DingTalk）的 `https` 代理 —— 启动时拒绝。请用 `http`、`socks5` 或 `socks5h`。
- `input_queue` 的 `gate` 模式与 `restored_next_inputs_blocked` —— 已移除。当前 Chord 不再有可暂停的队列闸门，改为报告 `restored_held` 和每条输入的 `wait_work_id`。`/queue pause`、`/queue resume` 随闸门一起删除；`/queue` 改为逐条说明挂起原因。

## 清理规则

只有在受支持的外部配置 / 协议版本发生变更，并且在同一改动中同步更新测试与文档时，才应移除仍保留的兼容路径。

## 会话列表

会话列表需要 `chord sessions list --json --limit 10`，返回版本为 1 的结构、规范化 workspace 和包含 ID、RFC 3339 最近活动时间及锁定状态的 sessions 数组。不支持此命令时会明确提示查询失败，不会改为扫描旧目录。

## 聊天绑定

所有已支持平台统一要求 owner 配对与显式聊天绑定，单工作区也不例外。旧授权字段（`owner_open_id`、`allowed_open_ids`、`workspace_id`、`access_mode`）会被忽略并给出启动告警，不再阻止启动；详见[升级说明](../CHANGELOG_CN.md)。`chat_bindings` 在无 owner 时保持休眠直至配对完成（`--pair`），无 `--pair` 启动则给出配对指引后退出。

## 跨仓库契约测试

完整测试会运行真实 Chord CLI；TUI 接管还需要包含 `TestTakeoverProcessRoundTrip` 的 Chord 测试二进制，两者必须来自兼容的 Chord 版本。CI 克隆 Chord 远端 `main`，因此应先把所需的协议和测试 fixture 改动推送到该分支，再运行 Gateway CI。本地提交不会更新 CI 使用的源码。缺少能力应当导致契约测试失败，不应跳过测试或模拟兼容。

本地测试指定源码目录：

```bash
CHORD_GATEWAY_CONTRACT_CHORD_REPO=../chord go test ./...
```

显式 `CHORD_GATEWAY_CONTRACT_CHORD_BIN` 优先级最高，其次是显式 `CHORD_GATEWAY_CONTRACT_CHORD_REPO`。两者都未设置时，优先使用 PATH 中的 `chord`，没有已安装二进制才构建相邻仓库。可通过 `CHORD_GATEWAY_CONTRACT_CHORD_HELPER_BIN` 指定预编译的 TUI fixture，否则从选定的源码目录构建；CLI 与 fixture 应保持版本一致。`go test -short ./...` 不运行这些跨仓库测试，不能证明协议兼容。
