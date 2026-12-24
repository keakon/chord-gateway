# 使用指南

本文档说明如何在 IM 聊天中日常使用 `chord-gateway`。

Discord 服务器频道和 thread 中，下列命令需在开头带真实 Bot mention，例如 `@Bot /status`、`@Bot /allow`、`@Bot /answer @<id> <answer>`；DM 中直接发送。原生 slash command 与按钮延期，每个 thread 需独立绑定，详见 [Discord 指南](./discord_CN.md)。

## 第一条消息检查清单

网关启动后：

1. 从已连接的 IM 聊天发送 `/status`。
2. 确认显示的是预期工作区和 IM 绑定。
3. 如果当前绑定已有固定会话，决定继续使用，或发送 `/new` 开始新会话。
4. 发送普通文本请求给 Chord。

钉钉需先完成私聊身份验证与主动绑定探测；只有配对 owner 可发命令，群输入需 @机器人。权限确认用 `/allow`/`/deny`，Question 用 `/answer`，回复与后台结果仅支持文本，详见[钉钉指南](./dingtalk_CN.md)。

## 路由模型

聊天通过 `chat_bindings` 选择工作区。Gateway 按工作区、IM 平台和聊天隔离运行会话；自动恢复 pin 使用同样的键，更换平台账号也会延续原会话。键以编码形式保存，不应手工拼接。即使使用同一工作区，不同聊天仍保留各自的会话上下文。

## Session pin 机制

gateway 不使用 `chord headless --continue`，而是为每个绑定保存一个 pinned Chord session ID。

- 如果当前绑定已有 pinned session ID，gateway 会用 `--resume <sid>` 启动 Chord。
- 飞书的 pinned session 恢复失败时，已接纳输入会隔离供核查，并保留原目标，不自动换新 session 重试。先查看 `/status` 和原会话，再显式使用 `/new` 或 `/resume`。
- 如果没有 pinned session ID，且没有要求恢复指定会话的已激活移交，gateway 会启动一个新 session。
- 接管确认后，自动重启要求 pin 与已接管的 session 一致。pin 缺失、不可读或指向其他 session 时，gateway 会拒绝启动替代会话并保留 transfer 记录。先确认绑定应保留哪个 session，再显式使用 `/resume <sid>` 或 `/new`。
- `/new` 会启动新 session；运行中的绑定会保留原 pin，直到 Chord 确认会话已切换。
- `/resume <sid>` 会把指定 session ID pin 到当前绑定。
- 进程内会话切换（`session_switched`）会把 pin 指向新的活动会话，之后重新拉起进程会 resume 运行时实际使用的会话。

Session pin 默认持久化到 `<state_dir>/session-pins.json`，也可通过 `session_pins_file` 配置。pin 按工作区和路由记录，因此在同一路由上更换平台账号时会延续原会话。本机 `pairing reset` 会连同 owner 和绑定一起清除该平台的自动 pin，重置后的路由从新会话开始。

未完成的移交及向外移交的记录优先于 pin。普通消息不能拉回原会话，也不会改用新会话。接管到当前聊天时，收到 Chord 的激活回执后才开放输入。已经把会话移交出去的绑定继续阻断，直到显式 `/new` 或 `/resume` 成功，或 `/takeover <session-id>` 覆盖已经结束（`released` 或 `saved`）的外向移交；失败时保留阻断。显式 `/new` 或 `/resume` 在任何移交状态下都优先于移交，见[会话接管](#会话接管)。

Chord 已接纳的输入（排队中的，或恢复后搁置的）保存在所属会话中。显式 `/new` 或 `/resume` 会把它们留在原会话，回复会给出原会话 ID，需要时恢复回去即可；回到原会话并发送消息前，它们不会执行。恢复后，Chord 可能把 `next_request` 输入显示为队列条目，也可能显示为历史消息。只有 Chord 从未确认结果的输入，或 Chord 报告阻塞的队列，才会保留原会话和 pin。旧进程断线后，`/takeover` 也不能绕过这项保护。自动重启和切换目录仍会保留全部恢复输入。

进程忙碌时 `/new` 与 `/resume` 会被拒绝；先发送 `/cancel`，等待当前 turn 结束。

## Slack 命令入口

下表展示 Gateway 命令语法。Slack 根聊天使用 `/chord status`、`/chord allow`、`/chord answer @<id> <text>`，其他命令同样加 `/chord` 包装；thread 内使用 `@Bot /status`、`@Bot /allow`、`@Bot /answer @<id> <text>`。slash 始终作用于频道根目标，各 thread 需独立绑定。频道/thread 任务必须显式 @Bot。详见 [Slack 指南](./slack_CN.md)。

## IM 命令

Telegram 使用下划线形式的 `/question_interact`、`/question_withdraw` 和 `/question_replace`。群里再添加 `@YourBotUsername`，按自动生成的提示操作即可，详见 [Telegram 指南](./telegram_CN.md#群聊与-privacy)。

| 命令 | 说明 |
|---|---|
| `/bind "<directory>" [pairing_code]` | 绑定已有目录；首次私聊配对需提供终端配对码 |
| `/status` | 查看当前 Chord 状态：busy/idle、session、当前角色、phase、最近一次上下文检查点结果、待处理交互及恢复的排队输入 |
| `/cancel` | 取消当前 turn |
| `/allow [once\|--session\|--project\|--user] [request-id]` | 批准待确认请求；带作用域参数时同时记录 Chord 提供的规则，同类操作不再重复询问 |
| `/deny [reason]` | 拒绝待确认请求；可选原因会转发给 Chord |
| `/answer @<id> <text>` | 按 ID 回答或修正问题；唯一待答题可省略 ID |
| `/role [编号\|角色名]` | 显示当前主角色与可切换角色；不带参数时展示菜单，带编号或角色名时切换到目标角色 |
| `!<command>` / `！<command>` | 通过绑定工作区向 Chord 发送 `local_shell` 命令，并回传 Chord 返回的 stdout/stderr 结果 |
| `/todos` | 查看当前 todo 列表 |
| `/new` | 优先交给当前 Chord 进程启动新 session；如果没有可用进程，则清除当前 session pin 并启动新的 Chord 进程 |
| `/resume <id>` | 恢复并 pin 指定 session；Chord 无法打开时，绑定保留原会话，回复会说明原因（不存在、已被其他 Chord 进程打开，或保存的环境被 Chord 拒绝） |
| `/takeover <id> [--timeout <duration>]` | 将运行中的 TUI 会话接管到当前聊天，接续正在执行的 agent |
| `/takeover status` | 查询当前绑定的移交状态，不发起新的接管 |
| `/models [模型池]` | 查看当前模型池，或切换到指定模型池 |
| `/queue` | 列出 Chord 为当前 session 排队的输入，并给出下续命令使用的序号 |
| `/queue show <n>` | 查看某条排队输入的完整文本（列表只显示截断后的预览） |
| `/queue edit <n> <text>` | 替换第 `n` 条排队输入的文本；带附件的输入只能在本地 Chord TUI 中编辑 |
| `/queue delete <n>` | 删除第 `n` 条排队输入 |
| `/queue clear` | 丢弃已排队的「完成后执行」输入（`clear` 保留普通的下一次请求输入，且不触碰正在运行的工作） |
| `/queue after <text>` | 排队一段文本，等当前工作全部结束后再执行，而不是作为下一次请求立即开始；不能用此方式排队 `/new` |
| `/image <reference>` | 按 artifact 引用重新拉取 Chord 仍保存的生成图片 |
| `/sessions` | 列出最近 session |
| `/login [platform]` | 查看支持登录续期的平台；指定平台时启动续期流程（例如 `/login wechat`） |
| 其他文本 | 发送新要求给 Chord，待答问题继续保留 |

未识别的斜杠命令会作为普通文本转发给 Chord，但有一类例外：Chord 会在自身侧执行 `/export`、`/tier`、`/rename`、`/yolo`、`/compact` 以及不带参数的 `/skill`，而它们造成的变化都不会通过 headless 协议回报。gateway 会直接拒绝这些命令并提示只能在本地 TUI 使用，而不是转发出去。其中 `/yolo` 影响最大：一旦转发，IM 侧可以在聊天里完全无感知地关闭权限确认。请在本地 Chord TUI 中管理这些命令。`/models`、`/role` 和 `/queue` 也在 Chord 的本地命令集内，但 gateway 通过协议命令自行应答，不会转发。

`/queue` 每次操作前都会先从 Chord 读取队列，因此条目序号对应刚刚展示的列表。每次操作都会携带该视图的版本。如果输入或其他可见状态在操作应用前发生变化，Chord 会拒绝过期操作并提示重新读取。存储阻塞等状态变化可能不会增加持久队列修订号。

Chord 始终未回复的 `/queue` 改动会提示为「未确认」而不是失败——它仍可能已经生效。重复操作前请先用 `/queue` 核对。

手动执行 `/resume` 或普通重启后，恢复的输入会保持挂起，直到你发送新消息。`/queue` 会在挂起的条目后标注 `(restored; send a message to run it)`，`/status` 也会显示挂起状态。[接管确认](#会话接管)后，原本正在执行的工作可以自动续跑。

`/image <reference>` 请求 Chord 返回已保存的原图，不会再次调用生图服务。如果 Chord 已无法读取该 artifact，请求会失败，也不会重新生成图片。

`/sessions` 在绑定目录中调用 `chord sessions list --json --limit 10`，并传递 `chord_state_dir`。自定义会话根目录和仓库 worktree 的共享会话由 Chord 解析。结果按最近活动时间排序，并标出使用中的会话；查询失败与空列表会分别提示。需要使用提供此命令的 Chord，gateway 不再扫描旧目录。

## 会话接管

接管支持同一台 macOS 或 Linux 主机、同一 OS 用户、同一规范化工作区下，TUI 与 gateway 管理的 headless 双向移交。Chord 和网关都须支持[接管确认协议](./compatibility_CN.md#会话接管能力)。普通 headless、ACP、其他工作区及 Windows 不在支持范围内。离线会话请使用 `/resume <id>`。

把运行中的 TUI 会话接管到 IM 聊天：

```text
/takeover <session-id> --timeout 30s
/takeover status
```

gateway 会先检查源端。如果 Chord 报告当前工作区没有该会话、没有运行中的进程持有它、它属于其他工作区，或它不是 TUI 会话，回复会说明原因且不做任何改变；未运行的会话请用 `/resume <id>`。检查通过后，接管会像 `/resume` 一样替换聊天当前空闲的进程，Chord 已接纳的输入留在原会话。进程忙碌时须先等待结束或用 `/cancel` 取消，结果未确认的输入仍会阻止接管。

如果目标会话已经在当前聊天运行，`/takeover <session-id>` 会提示无需移交；重复发送不会再次启动移交。

如果当前聊天已有会话移交，`/takeover <session-id>` 会根据该移交的状态自行判断，无需先查看状态。已完成、已失败，或因本地 Chord 进程退出而中断的移交会被替换：gateway 停止旧的本地进程，再开始新的接管。仍在进行的移交继续占用聊天，回复会说明进行到哪一步，完成后聊天会收到通知。保存失败但本地源端仍在运行时也继续占用聊天，因为该源端可以重试保存；如需不等它而在此继续，发送 `/new` 或 `/resume <id>`。如果本地源端已经保存会话，接管会等待几秒让它释放会话，而不是直接拒绝。对于尚未完成的接管到本聊天的移交，gateway 会先向源端查询当前状态再做判断。

从 gateway 移交到新 TUI 时，在 gateway 所在主机的同一工作区运行：

```sh
chord -d /path/to/workspace --takeover <session-id> --takeover-timeout 30s
```

工作区身份由 Chord 确认，因此 linked worktree 可以在所属主仓库内移交，同时保留会话保存的执行目录。预检拒绝不会阻断普通聊天；若准备在源端冻结前失败，状态查询只有确认仍是同一个存活源进程后才重新开放路由。结果不明时，绑定继续保持阻断。

源端停止发起新的模型请求。已经发出的请求继续接收响应；源端将响应落盘，执行其中有效的工具调用，保存工具结果后才释放会话。工具会执行到结束或各自超时。已有后台工作也可能阻塞移交，可查询状态查看具体原因。已经接纳的排队输入，包括通过 TUI 提交的附件，随会话保留。gateway 从 IM 接收文本；接管不增加入站图片或文件上传能力，生成图片仍可转发到微信或飞书，企业微信和 Discord 暂不支持媒体输出。

接管通知优先保留错误、超时和恢复操作提示，显示阻塞项总数和最多两条简短预览，并在省略时标明数量。完整详情请使用[宿主机状态查询命令](./operations_CN.md#会话移交恢复)。

`--timeout` 只限制命令等待多久后报告移交仍在进行。`0` 表示立即返回移交 ID 和当前状态。无论是否指定，gateway 都会持续跟进该移交，直到目标激活或 Chord 报告该移交需要人工恢复，并在聊天中报告结果；无法确认的检查会退避重试，网关重启后也会继续跟进。在此期间，源端继续自然收口并持有会话锁。需要时可用 `/takeover status` 查看当前状态；绑定被阻断时，`/status` 也会显示。该移交仍在进行时再次发起接管会返回 `transfer_busy`。没有撤销移交命令，但显式 `/new` 或 `/resume <id>` 在任何状态下都会在 gateway 一侧放弃移交：gateway 把自己这一侧当作已经退出，停止观察、停止本地的源端或目标进程，并在指定会话上开放绑定。会话仍保存在 Chord 中，之后可以再恢复。移交另一侧看到的结果与退出相同：接管到本聊天的源端会继续收口，直到保存并释放会话；从本聊天接管会话的 TUI 可能失败，也可能仍接走已完整保存的检查点。其他 Chord 进程仍持有该会话时，恢复同一会话会失败；释放后，`/resume <session-id>` 以暂停状态恢复：恢复的输入保持搁置，被中断的工作要等你发送消息后才继续。与本次移交无关的未确认输入仍会阻止切换。

目标端加载同一个会话，等待接管确认。确认后，仍在执行的 agent 会自动续跑，无需发新消息。等待决策或已经停止的 agent 保持原状态。用 `/status` 核对排队输入总数：最多展示八项，每项包含所属任务、单行预览及附件数。完整正文及附件留在 Chord 会话中。移交期间，普通消息、旧卡回调和提醒不能拉起替代进程，也不能把工作发给另一个绑定实例。

保存失败时，源端继续冻结并持有会话锁。目标加载失败或未收到确认回执时，gateway 会自行重试原移交并报告结果。网关重启后仍保持阻断，并继续跟进该移交，不会自行改用新会话；只有显式 `/new` 或 `/resume`，或在移交结束后再次执行 `/takeover`，才会替换移交。保存重试与手动恢复见[运维说明](./operations_CN.md#会话移交恢复)。

## 问答交互

问题按 ID 独立保留，可以暂不回答，继续发送普通聊天。`/status` 列出所有待答题；普通文字只作为新要求，不会自动当答案。

- `/answer @<id> 1` 选择选项；多选用 `1,3`，自定义答案用 `/answer @<id> <text>`。只有唯一 pending 题时可省略 ID。
- 飞书选项按钮或多选表单也可答题，卡片与题目 ID 关联。
- `/question-interact <id>` 对无需用户作答的问题停用计时；对必要作答的问题重新开始五分钟期限。
- `/question-withdraw <id>` 撤回要求，`/question-replace <old> <new>` 关联替代决策。`/new-task <text>` 开始独立任务，`/question cancel-task` 取消当前任务。

IM 无法可靠检测开始输入，因此 gateway 先向 Chord 报告题目已展示，收到可靠状态更新后才提供回答入口。无需用户作答的问题随后停用计时；需要用户作答的问题（`user_required`）从展示时开始固定计时五分钟，未作答则以 `no_response` 关闭，之后仍可用 `/answer @<id> <answer>` 补答。系统默认结果显示为系统采用，不表示用户同意。

指定的问题 ID 不在本地缓存时，网关会先向 Chord 同步，包括进程重启后恢复的历史问题。同步失败与当前会话不存在该 ID 会分别提示。

提交后 gateway 等待匹配的 `question_receipt`，只有明确接受才显示 `✅ Answer accepted`。失败保留题目；超时或断连提示结果未知，应先检查 `/status`，不能把入队成功当作回答成功。终态通知会标明题目 ID，已回答的飞书卡片保留所选答案。飞书卡片以 Chord 确认的最终状态更新，不会仅因连接断开而将问题标记为已结束。

答题入口的展示确认命令无法发送或被拒绝时，网关会提示原因；发送 `/status` 可重试展示。即使状态快照先于结果事件到达，卡片也会按已确认的结果收口。

答案结果未知时，先查看 `/status`，再由同一用户主动重试同一答案。网关运行期间会保留最多 128 个未确认的问题操作，保留期为 14 天。在原会话的运行实例未变化时，主动重试同一操作会复用原操作 ID 和参数。公共收件会核对运行实例、会话代次、请求及当前版本；运行实例或会话变化后，应先核查原问题再提交。飞书和微信均已使用这项公共目标校验。飞书的新点击可以再次提交，只有同一回调事件的重复投递会被去重。重启网关会清空这份重试缓存，之后再次提交前应先核对恢复后的会话。输入不会自动重放。

历史修订被接受，并不代表 Chord 已开始工作。异步问题保持开放时，不会阻断其他工作期间的提醒或无关告警。

历史补答始终指定 ID，例如 `/answer @q-1 revised text`。即使有新题 pending，也能修正旧题；修正追加独立结果并保留原终态、任务归属，不会默认修改当前无关任务。会话切换后使用所选会话的问题集合。

## 确认交互

当 Chord 请求权限确认时，飞书可以展示带 `Allow` / `Deny` 按钮的交互确认卡片。卡片会展示风险等级、工具名、参数摘要、request ID，以及可用时的 workspace/session 上下文。你也可以直接文字回复：

- `/allow` 批准
- `/deny [reason]` 拒绝；可选原因会转发给 Chord

单独发送 `/allow` 或 `/allow once` 只批准当前这次调用。添加 `--session`、`--project` 或 `--user`，可按指定作用域保存 Chord 为本次请求提供的权限规则；gateway 会报告每条规则的保存结果和失败项。规则保存失败不会撤销本次调用的批准。等待回执超时时，规则结果未知；依赖这些规则前，请先在 Chord 宿主机核查。只有 Chord 为当前请求提供了规则时，才能带作用域参数。

飞书批准或拒绝请求提交后，原卡片会显示请求已提交，尚未确认 Chord 接受；请通过 `/status` 核查。卡片更新失败不会回滚提交；平台明确拒绝更新时可改用文本提示，更新结果未知时不重复发送。

如果不确定是否有待确认请求，可以先发送 `/status`。

在 IM 平台上，针对已过期确认的命令和失效卡片操作会被拒绝，不会作为后续消息转发给 Chord。先查看 `/status`；原操作仍需确认时，请让 Chord 重新发起确认。在 console 中，对过期确认的文本回复会作为后续消息发送，不会被当作批准或拒绝。

## MCP 登录与可用状态

`/status` 和 `/mcp status` 展示不可用的 MCP 服务及宿主机登录命令。认证、连接和工具目录分别显示：凭证已保存不代表连接已成功。可见状态变化会以 MCP 通知推送一次，中间操作进度可通过 `/status` 查看。

在运行 Chord 的宿主机上，先进入该会话的工作目录，再执行 `chord mcp login <server>` 或 `chord mcp logout <server>`；角色私有服务加上 `--agent <definition>`。重连操作在本地 TUI 完成。IM 中的 `/mcp login`、`logout`、`reauth`、`reconnect` 和 `cancel` 只返回宿主机操作指引，不会发送给模型。原有 `/mcp enable` 和 `/mcp disable` 仍可使用。

## 角色切换

`/role` 将主 agent 切换到另一个已配置的主角色，不会新建 session，也不会丢弃当前会话上下文。

- `/role` 显示当前角色和 Chord 可切换的角色列表。飞书里用交互卡片呈现，每个角色一个按钮；文本平台显示为编号列表。
- `/role <编号>` 按编号选择角色（选择时会重新拉取最新列表，编号始终对应当前角色）。
- `/role <角色名>` 直接按名称切换。

```text
You: /role
Gateway: 🎭 Current role: builder
1. builder (current)
Reply /role <number> or /role <name> to switch.
```

只有 Chord 配置为 main-mode 的角色才会出现在列表里，SubAgent 不会是切换目标。切到当前角色会提示没有变化。如果 Chord 拒绝切换，gateway 会原样显示 Chord 的说明。

如果切换请求失败或等待响应超时，gateway 会提示结果尚未确认，并尝试更新已点击的飞书卡片，避免停留在 Processing。未收到响应不代表切换一定失败；重试前先发送 `/status` 确认当前角色。飞书卡片点击只在原卡片上更新结果，不再额外发一条聊天消息；文本平台仍会发消息。

需要支持 headless `role` 控制命令的 Chord 版本才能列出并切换角色；旧版 Chord 下该命令会提示无法加载角色列表。

## Chord local shell 快捷入口

以 `!` 或全角 `！` 开头的消息会作为 Chord `local_shell` headless 命令发送，而不是作为普通聊天文本：

```text
You: !pwd
Gateway: ✅ Local shell: pwd
/path/to/workspace
```

gateway 转发命令并展示 Chord 返回的结果；执行语义和可用性属于 Chord headless。本地 shell 与 agent turn 分别计时，agent 摘要只统计观察到的 agent 工作。Shell 请求从发出到结果返回期间保持 busy；长时间运行的 shell 命令会收到提醒，也不会因空闲超时而被回收。请把它视为绑定工作区中的本地命令执行能力：只在可信 IM 聊天中使用，避免在命令文本或输出中暴露敏感信息。

## Session 示例

列出最近 session：

```text
You: /sessions
Gateway: 📋 Recent sessions:
  • 2026-04-14-abc123 - "Analyze project structure" (2 hours ago)
  • 2026-04-14-def456 - "Help with Go code" (5 hours ago)
```

恢复 session：

```text
You: /resume 2026-04-14-abc123
Gateway: Session resumed: 2026-04-14-abc123

# 如果 session 不存在或被占用：
Gateway: ❌ Failed to resume session 2026-04-14-abc123. It may not exist or may be busy.
```

启动新 session：

```text
You: /new
Gateway: Session created: 20261015145318085
```

## 多 IM 登录

在多 IM 模式下，如果某个平台登录过期或连接失效，gateway 可以通过其他活跃 IM 发送通知。

示例：如果微信登录过期，可以在飞书中发送：

```text
/login wechat
```

gateway 会返回微信二维码登录链接。扫码后 token 会自动更新，无需重启 gateway。登录成功或失败结果也会通过其他 IM 通知。

注意：

- 不带平台参数的 `/login` 只会显示用法和支持登录续期的平台，不会启动任何登录流程。
- `/login` 只用于支持交互式登录续期的平台；当前文档化的续期流程是 `/login wechat`。
- 飞书不需要、也不支持在会话中通过 `/login feishu` 登录或续期。飞书 access token 会由 gateway 使用已配置的应用凭证自动获取和刷新。
- 如果收到飞书连接或配置失效通知，请在部署配置或飞书开放平台中检查应用凭证、权限、事件订阅和长连接设置；不要在 IM 会话中发送或修改 `app_id` / `app_secret`。
- 跨 IM 通知需要至少另一个 IM 仍然可用，并且 gateway 能找到该 IM 的聊天 ID。飞书建议配置 `chat_bindings`，或先在目标聊天中发送过消息。

## 通知

gateway 会向活跃 IM 推送重要控制面通知，包括：

- 需要确认
- 需要回答问题
- 任务开始
- 任务完成
- 后台任务结果：后台任务结束时推送，通常在 turn 已进入 idle 之后；可用 `event_visibility.background_result: false` 关闭
- 错误或 blocked 状态
- 工具失败
- 生成图片：Chord 产出后转发到来源微信或飞书会话
- 上下文压力提示：仅在启用 `event_visibility.context_notice` 时推送
- 任务长时间仍在处理时，每 5 分钟发送一次提醒

确认提示成功投递后，只有对应请求的已识别伴随 `notification` 提醒会被去重。即使网关缓存仍保留旧确认，无关告警也会照常送达；提示投递失败时，仍会发送伴随提醒。持久化问题没有伴随的重复提醒，也不会屏蔽通知。本身没有专用提示的提醒（例如 loop 需要用户决策）仍会照常送达。

长时间提醒不会直接暴露 `connecting` 这类低层 phase，但会显示已运行的 turn 时长、粗粒度阶段，以及 turn 开始以来观察到的工具与重试次数。只要有新的用户可见输出，下一次 5 分钟提醒窗口就会重新计时。例如：

```text
⏳ Still working (12m03s · running tools · 7 tools · 1 retry · 4 internal events)
```

重试数统计 Chord 在该 turn 内宣告的每次重试决策（包括回退切换），是压力信号而非精确的失败次数。内部事件数目前来自 gateway 已跟踪的进展事件，例如 `todos`；每次用户可见输出或提醒后会重置。启用 `event_visibility.todos` 后，每个 `todos` 事件都会以完整的当前 todo 列表推送，不做去重。

完成通知也会附带刚结束 turn 的紧凑摘要：时长、主 agent 与 SubAgent 报告的工具调用数、以及观察到的重试次数，例如 `✅ Chord: Ready for input (1m42s · 12 tools)`；`⏳ Chord: Ready for input; background jobs still running: N` 变体同样会附加该摘要。正常完成且最终回复、Done 报告或 SubAgent 报告已送达的 turn 不发送完成通知，因此也不显示摘要，详见 [event-visibility_CN.md](./event-visibility_CN.md)。同一会话内的确认和取消操作会保留当前工作周期内已经累计的进度。空闲时请求取消不会启动工作周期或提醒。本地 shell 的结果不会重置 agent 进度；若 agent 空闲时仍有 shell 命令未返回，完成通知会显示其数量，并继续 shell 提醒。

可选的低层事件由 `event_visibility` 控制。详见 [event-visibility_CN.md](./event-visibility_CN.md)。

公共收件与重启语义见[运维说明](./operations_CN.md#消息投递与重启)。公共链路对文本命令和已认证卡片操作使用同一授权与冻结目标校验。主动重试结果未知的 Question 操作时，仅在用户、运行实例、会话、请求和参数匹配，且当前目标版本通过校验时复用原操作 ID 和命令参数（包括原版本），不能因此放行无关命令；同一消息或回调的重投仍会去重。卡片更新未送达不撤销已提交操作。

所有平台共享内存收件；去重只在当前进程内有效，重启不重放旧队列。

微信在运行期缺少短期回复上下文时，当前内存队列中的任务保持 `received` 和原 FIFO，尚不交付给 Chord。已授权 owner 在原聊天发送新鲜的 `/status` 可建立上下文并唤醒交付，查询本身不会调用模型；普通新任务排在旧任务后。`/status` 显示等待原因 `reply_context_missing`、输入年龄及隔离数量。等待超过原 24 小时窗口会隔离，新消息不延长这个窗口。已消费任务不会因回复失败再次执行；结果未知时先在宿主机核对原会话。

在公共内存收件链路中，最多四个优先控制请求可以越过普通队列；随后按普通队列原顺序处理，包括排在任务前的 shell、模型和角色设置命令。`/cancel` 在接收时捕获 Gateway 当前观察到的进程、会话和活动工作，发送前若发现目标变化则拒绝。现有 Chord 协议取消的是它处理命令时的当前活动工作，无法原子地限定为 Gateway 先前观察到的 turn；“请求已提交”不表示取消已经完成，也不会删除尚未交付的收件。

## 企业微信命令与输出

企业微信私聊和群文本支持本页现有控制命令，以文本进行确认与问答；只有 owner 可执行。绑定需固定主动探测成功，群回复对所有成员可见。首版只发送最终文本和后台文本结果，卡片、媒体及流式回复尚未支持。失败时先查已接受段数与原会话；结果未知不会自动重发。见[企业微信指南](./wecom_CN.md)。
