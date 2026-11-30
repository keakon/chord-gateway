# Gateway control-plane event visibility

`chord-gateway` reads JSONL events from `chord headless`. Required control-plane events are always subscribed and routed. `background_result` is subscribed by default and can be disabled; the remaining optional events are opt-in through `event_visibility`.

- Chinese version: [event-visibility_CN.md](./event-visibility_CN.md)

## Default events

The gateway subscribes to these events by default:

- `activity`
- `assistant_message`
- `confirm_request`
- `confirm_resolved`
- `tool_ask_policy_denied`
- `question_request`
- `question_updated`
- `question_resolved`
- `handoff_request`
- `handoff_cancelled`
- `idle`
- `error`
- `notification`
- `done_completion`
- `local_shell_result`
- `role_change`
- `agent_done`
- `compaction_status`
- `session_switched`
- `mcp_status_changed`
- `workdir_changed`
- `workflow_run_changed`
- `input_queue_changed`
- `session_transfer_preparing`
- `session_transfer_status`
- `session_transfer_saved`
- `session_transfer_released`
- `background_result`
- `image_result`

`workflow_run_changed` updates the run status and completed node count in `/status`. It sends no chat message. Switching sessions clears the previous session's runs. The gateway retains at most 32 workflow summaries per session, preferring active and recent runs. A complete `status` snapshot gives an exact omitted count; event-driven evictions use an unknown-count notice until the next snapshot. Workflow lines use only the message budget left after session, phase and error fields.

`progress_notice` is intentionally absent from this list. It is a durable copy of the runtime hint sent to the *model* during a long tool-call chain, not a user-facing progress update; forwarding it to a chat would expose model instructions as messages. The agent's actual progress report arrives through `assistant_message`. This event is also not one of the `event_visibility` opt-in switches; a headless integration that needs the raw reminder can subscribe to it directly from Chord.

These events cover the minimum behavior for IM control, except that `background_result` can be turned off:

- final assistant responses
- permission confirmations
- automatic permission refusals that require no answer
- user questions
- question close events, labeled by question ID and showing accepted selections
- handoff requests and responses
- handoff cancellation notices
- busy/idle state aggregation
- error reporting
- canonical user-facing notifications
- non-loop Done completion reports
- local shell command results
- active-role tracking for `/status`
- SubAgent completion reports
- last context-checkpoint outcome for `/status`
- in-band session switches, so a pinned binding follows the session the runtime actually runs
- session-transfer preparation, save, and release, so a transferred binding stays blocked across restarts
- finished background job results, which have no other delivery channel
- generated-image forwarding through bounded artifact chunks

`session_switched` is state-only: the command that caused the switch already answers the user, so no extra chat message is sent. It re-points the binding's session pin at the newly active session, so later spawns resume the session the runtime actually runs.

The `session_transfer_*` events are required and cannot be disabled by `event_visibility`. Preparation closes new input admission and records a persistent guard before acknowledging the source. Status events report draining, blocker changes, saving, and save failures without clearing the source pin. Save/release update transfer status and conditionally clear the source pin. Existing accepted input remains part of the source session; new messages and reminders stay blocked. Old card callbacks cannot target a replacement binding instance. Use `/takeover status`, or `/status` while blocked, to inspect progress and blockers. Missing final events do not permit automatic restart; see [operations.md](./operations.md#session-transfer-recovery).

A transfer reports itself to the chat as a progression, not as one message per event. Chord republishes a status whenever its blocking set changes, so the gateway reports three things: that the transfer started, how long it has been waiting and on what, and that the session was saved. Unfinished progress is rate limited to one message per minute, and an unchanged report is dropped. Failures always arrive in full, because recovery depends on the error code and the next action. The wait is observed elapsed time, never a completion estimate — Chord publishes none.

Paused readiness and status snapshots carry the restored queue summary. `/status` shows the pause state and total pending count, then up to eight entries with owner task, a short single-line preview, and attachment count; remaining entries are counted separately. The full content and attachments remain in Chord. Missing queue data is not reported as zero. Paused readiness does not start work or open the binding. After saving the pin, the gateway waits for `session_transfer_confirmed` before opening input. See [compatibility.md](./compatibility.md#session-takeover-capability) for the headless contract.

`background_result` is pushed to IM as a chat message, because Chord has no other channel for it: a background job usually finishes after the turn went idle, so no later `assistant_message` summarizes it. Set `event_visibility.background_result: false` to stop these pushes in a noisy chat; the durable result stays in the Chord session.

## Optional visible events

Optional events are disabled by default and enabled through `event_visibility`. `background_result` is the exception: it is enabled by default, and only an explicit `false` turns it off.

```yaml
event_visibility:
  background_result: true
  agent_started: false
  agent_notify: false
  context_notice: false
  info: false
  toast: false
  todos: false
```

| Field | Event type | Typical use |
|---|---|---|
| `agent_started` | `agent_started` | SubAgent delegation start notifications |
| `agent_notify` | `agent_notify` | Non-blocking owner or targeted delegated-workstream updates |
| `background_result` | `background_result` | Finished background job results. Enabled by default; set `false` to disable the chat pushes. |
| `context_notice` | `context_notice` | Durable context-pressure warnings, pushed as chat messages. `level` is one of `pressure`, `imminent` or `warning`. A notice emitted by a SubAgent carries `target_agent_id` and is pushed with that attribution, so it is clear whose context is filling; main-session notices name `main` and carry no attribution. |
| `info` | `info` | Informational messages |
| `toast` | `toast` | Short transient messages |
| `todos` | `todos` | Full todo list updates; every event is forwarded without deduplication and counts as an internal event for long-running reminders |

`context_notice` is opt-in because its chat delivery is a product decision rather than a correctness requirement. A pressure cycle keeps at most one durable notice at a time: `level` is the level at which that row was written, and later escalations in the same cycle are not pushed to the chat; they stay inside Chord, injected into the model's request context and recorded in its diagnostics. The notice is fire-and-forget: when Chord retracts one (for example after a model switch moved the effective threshold), nothing is pushed to withdraw the message already sent, so a chat that keeps the warnings enabled can hold a stale one until it scrolls away; a later re-crossing can then push a fresh notice.

The gateway preserves `session_id` and `message_index` from `background_result` and `context_notice` alongside their content. They identify the source session and durable transcript row; the active session still follows `ready` and `session_switched`.

Status queries include IDs of questions whose outcomes the gateway has not observed, so Core returns those decisions even when they fall outside the bounded history page. Complete historical browsing uses Core's question cursor; an omitted historical record does not imply a terminal outcome.

A session switch rebuilds the question collection. Historical replies belong to their original session and task. Disconnects retain known questions with an unknown outcome rather than marking them as finished; resynchronize against Core snapshots and receipts.

## Long-running reminders

While a turn remains busy, the gateway sends a reminder every 5 minutes. Any user-visible output resets the next 5-minute reminder window. The reminder reports how long the current turn has been running, the tool calls and model retries observed since it started, and the tracked internal events since the previous visible output or reminder. It also names a coarse stage when the current activity is meaningful (`preparing`, `receiving reply`, `running tools`, `checkpointing context`, `retrying`, or `cooling down`); transport-level phases such as `connecting` stay hidden:

```text
⏳ Still working (12m03s · running tools · 7 tools · 1 retry · 4 internal events)
```

A retry counts every retry decision Chord announced during the turn, including fallback switches, so it is a pressure signal rather than an exact failure count. The summary covers the work observed since it started until global idle. Within the same session, confirmations, handoffs, and cancellation requests preserve that start time and the accumulated counts. An idle cancellation request does not start work or reminders. Queued messages start counting when Chord reports active work; time spent idle between work cycles is excluded.

Local shell commands are tracked separately: their results do not reset an active agent turn, and they remain busy until all requested shell commands have returned. When only shell work remains, reminders show its elapsed time and the `running local shell` stage.

Internal-event counts are currently based on gateway-tracked progress events such as `todos` and reset after each user-visible output or reminder. When `event_visibility.todos` is enabled, each `todos` event is pushed as the full current todo list without deduplication, even if it is unchanged or empty.

## Completion notifications

`assistant_message` is the primary final response sent to IM and replaces cached assistant text. The gateway does not display streaming previews or subscribe to `assistant_rollback`; a final response does not depend on receiving a rollback event first.

SubAgent `assistant_message` events are labeled with their agent type (falling back to agent ID) and task ID. `agent_done` is always subscribed and sends the authoritative completion report from `message`, including checks, remaining limitations and file-attribution details when supplied. The gateway removes the outer runtime reminder and mailbox routing header from the displayed report, keeps the report body and result details, and falls back to `summary` when the report is empty. This also covers tool-only completion turns that have no assistant text. Completion notifications remain limited to 1,000 characters; longer reports are truncated with `...`, and the full report remains in the Chord session.

`notification` is the canonical event for user alerts, including blocked errors, fully stopped completion, and the requests that have no prompt of their own (loop-exit decisions and notify-protocol corrections, all reported with Chord's `user_input_required` reason). Only a recognized companion `user_input_required` alert for a matching confirmation or handoff is dropped after its prompt has been delivered successfully. Other alerts remain visible even if the pending cache still contains an earlier request. Durable questions have no companion alert, so open questions never suppress these notifications.

`idle` and `status_response` carry `running_jobs`, the number of active background jobs whose completion will notify the current session. Idle notifications and `/status` show a nonzero count; the gateway keeps such processes out of idle-timeout cleanup. Completion wakes an agent, and its next `idle` updates the count. Services and watchers may run indefinitely. A job stopped without a completion notification leaves the count when the stop is requested: tool-driven stops are reflected in the active work's next `idle`, while `session_switched` clears the gateway's count for the previous session. When the gateway tracked a turn before this `idle`, `✅ Chord: Ready for input` (or the background-jobs variant) appends a compact summary of it: duration, tool calls reported across the main agent and SubAgents, and retry decisions. A turn with nothing measurable keeps the plain confirmation.

If local shell commands are still pending when agents become idle, the completion notification also reports `local shell commands still running: N`; shell reminders continue.

`idle` represents agent idle: the main agent and all SubAgents have stopped active work. Per-agent idle transitions are not exposed as protocol `idle` events, so the gateway keeps the process busy and does not stop reminders or send idle notifications while any agent is still working.

`idle` and `idle_timeout` do not close questions. Questions settle through durable ID-based outcomes; historical revisions use an explicit ID and retain the original outcome. `question_updated` pushes timer, interaction, requirement, and revision changes instead of silently updating a cache. A status snapshot can also restore missing answer entries or close a known open question; caching a snapshot does not consume a later revision notification.

Chord pushes `confirm_resolved` when a delivered confirmation settles. `timeout` (the deadline auto-denied with no answer) and `cancelled` (the wait ended early) grey out the Feishu confirmation card with an expiry notice — or send the notice as text on other IM platforms — and mark the request expired. Stale IM confirmation actions are rejected and direct users to check `/status`; console replies to an expired confirmation are sent as follow-up messages, not applied as approvals or denials. `approved` and `denied` echo the gateway's own answer and stay silent; a resolution may arrive late or for an older request, and only clears the pending confirmation it targets.

With Chord's `confirm_ask_policy: deny`, eligible tool calls that require permission approval are refused immediately. `tool_ask_policy_denied` produces a notice naming the tool and agent. It offers no approval action and leaves any other pending confirmation unchanged.

Chord may also cancel a pending handoff without a decision, for example when a new request or session switch supersedes it. The gateway consumes the `handoff_cancelled` event, drops the stale pending handoff, and sends a cancellation notice. A later `/handoff` or `/handoff-deny` then falls back to the usual no-pending warning instead of routing the reply to the cancelled request. A `handoff_cancelled` event may arrive late or without a matching request ID; the gateway only clears the pending handoff it targets and leaves a newer pending request untouched.

Gateway JSONL parsing and stream failures produce a separate chat notice. Malformed lines are skipped; a failed stream stops the process before notification delivery, and the notice includes any inputs with no consumption receipt. These gateway-side failures do not wait for a Chord `notification` event.

## Logs

For observability, gateway logs include routing stages such as:

- `gateway event`
- `gateway routing event`
- `gateway sending notification`

See [operations.md](./operations.md) for log details.

## Input receipts

Normal messages and late replies carry correlation IDs. Writing to the process does not mean work started. Gateway follows `input_result` receipts and always-subscribed `activity` to update busy state and reminders. `handled` means a local command was consumed, `queued` means input was queued, `started` means a turn was created, and `rejected` means input was rejected. Receipts other than `started` never clear existing active work. Disconnects report unconfirmed inputs; check the session before resending requests with side effects. Requires Chord headless with input receipts.

WeChat shared ingress `received` state, missing reply context (`reply_context_missing`) and isolation counts appear in `/status`; they do not mean Chord started a task. A fresh authorized `/status` can establish context and wake input waiting in the current process, without a model task. Restart clears that intake queue. `consumed` only confirms a consumption receipt; `unknown` requires inspection on the host and is never automatically resent. Lost context can prevent output from a consumed task from arriving. Gateway has no durable result resend queue; inspect the original Chord session.

## DingTalk text delivery

DingTalk renders commands, confirmations, Questions, and background results as text; cards and images are outside the first version. Stream acknowledgment reflects in-memory acceptance or rejection, not Chord execution. Robot callbacks do not promise redelivery after a 500 or missing acknowledgment. Unknown outbound results are not automatically resent. See [DingTalk](./dingtalk.md#state-sending-and-recovery).

## Generated images

The gateway subscribes to `image_result` and receives bounded `image_artifact` chunks. Images go to the source chat in order: WeChat uploads encrypted media; Feishu uploads message images with a tenant access token. WeChat and Feishu forward all returned images. WeCom and Discord do not support media delivery in this release; view images in the original Chord session. Feishu images at or above 10 MB use a reduced PNG preview preserving transparency; originals remain in the Chord session.

This is outbound image delivery. The gateway accepts text input from IM; it does not upload incoming images or files to Chord. Attachments already accepted through TUI remain part of the transferred session and are restored by Chord.

When Chord finishes processing, remaining incomplete transfers are discarded and reported. Session switches and process shutdown also discard partial transfers. Corrupt or incomplete data is never uploaded. Each failed transfer is reported once; its remaining chunks are discarded without repeated notices.

Image processing is serialized across chats to limit transient memory, and queued originals stay on disk. Waiting for image-processing capacity is limited to 40 seconds; a timeout is reported as a delivery failure while the original remains in Chord. Previews preserve transparency and use a faster resize that may soften fine detail; originals are unchanged. Concurrent agents can deliver images independently.

WeChat CDN uploads retry network errors, 5xx responses and missing upload receipts up to three attempts total, using the same upload URL and ciphertext; 4xx and redirects are not retried. Feishu uploads do not retry transient failures; only an explicit expired-token response (HTTP 200 or an ordinary 4xx, excluding 408/429) triggers one refresh and retry. Feishu image processing, token waits, upload and final sending share a two-minute budget that ends when the adapter disconnects. Preview processing checks cancellation between decoding, resizing and encoding; a codec call already running finishes before cancellation is observed.

An exhausted upload, a platform rejection or an unconfirmed send is reported without replaying the send or regenerating the image. Check the chat first when delivery is unconfirmed, or view the saved original in Chord. A confirmed image or delivery notice resets the long-running reminder window. The gateway does not import local paths from Chord or expose original image bytes in `/status`.

### MCP status

`mcp_status_changed` is subscribed by default. It updates the complete MCP view and notifies changes to the visible status, separate from agent replies. Repeated identical notifications and intermediate operations are suppressed; stable problems on other servers remain visible. `/status` reads the same cached view. Login URLs and credentials are not part of these events; browser authorization happens in the session's working directory on the Chord host. A changed view replaces the previous visibility scope, and delayed snapshots cannot restore older MCP state.

The all-servers-available summary only confirms a recovery after the process reported an MCP problem. A fresh process's first view is not pushed, so starting a session with every server available stays silent while `/status` still shows the summary.

Authentication and connection are reported separately. A connected server can still require sign-in. Automatic credential refresh is shown as an operation; it does not by itself require a host login.

## Persistent input queues

Gateway subscribes to `input_queue_changed` and publishes accepted queue changes through its state-event callback. Queue views are bound to runtime/session/epoch and ordered by `view_version`; a storage block can change without a durable revision change. A missing projection is unknown, while an empty input list replaces a previously known queue. `input_result: unknown` ends the send-receipt wait, warns the chat, and remains counted as unconfirmed in `/status` and disconnect notices. It neither marks the agent busy nor retries the input. Pending inputs, a blocked queue, and unconfirmed outcomes prevent directory switching, idle-timeout retirement, and process replacement. `/status` shows the main queue count and storage blocks. `/queue` marks an after-completion input whose last task failed, was cancelled, or ended with an unknown outcome; it runs after the next task you send completes. It also marks every entry a restored session still holds (`restored_held`), which no message has released yet. A disconnected guarded process is not automatically replaced. Inspect the original session on the host before resending; after resolving an uncertain outcome, restart the gateway to clear its conservative guard. Platform message sends remain ordinary next-request inputs; queue editing and control remain in the local Chord TUI.

Before `/new`, `/resume`, a directory switch or idle retirement, an idle process with a previously nonempty restored input summary is queried again. The all-owner summary must confirm completion; an empty main queue alone is insufficient. A missing, stale or failed status response preserves the guard, as do uncertain receipts. Incoming takeover also checks disconnected target processes and preserves their unresolved input evidence.

The gateway's inbox is separate from Chord's persistent input queue and is not restored after restart. See [delivery semantics](./operations.md#message-delivery-and-restarts).

Feishu card “received” or “processing” notices report intake, not execution success. `input_result` receipts and typed result events settle consumption and card outcomes. Retryable intake means the operation was not accepted; an uncertain commit or send requires inspection before resubmitting. A failed card update does not roll back consumption or justify sending the same answer again. `/status` includes shared waiting and isolation information, including when no Chord process is running.

## Slack output scope

Slack returns text events, confirmation and Question prompts to the original root chat or thread. Interact through `/chord` or thread Bot-mention commands. Image/file forwarding, buttons and modals are deferred; `image_result` does not upload a file through Slack. See the [Slack guide](./slack.md).
