# Receive watched messages and wait for replies

## Receive watched messages

A session receives Slack messages only for its own subscriptions: its top-level `watch` / `slack_watch` calls and its `dm-status` / `slack_dm_status` thread. The daemon delivers each message to the session that subscribed and to no other. Shortcut hand-offs never reach a session; the daemon opens their workspaces itself. Arm no watcher at session start.

To stream subscribed events (`slack.message`, `slack.watch_error`, `slack.action`, `agent.relay`) as NDJSON from any host, run `cc-slack watch [--session <id>]` (or `--until-proven` on channel-enabled hosts, acknowledging `channel.probe` tags with `cc-slack channel-ack --session <id>` until `{"type":"channel.proven"}` exits it). Register or remove subscriptions from the CLI with `cc-slack follow --owner <agent_id>` and `cc-slack unfollow`, and stop any background watcher once `unwatch` returns `remaining: 0` (a `dm-status` thread stays subscribed for the session's life). `--lifecycle` adds agent lifecycle events for debugging.

Each `slack.message` event carries `{type, watch_id, kind, channel_id, thread_ts, ts, user, user_name, from_claude, text, permalink}`, plus `operator: true` when the user wrote it to the bot (in your DM, or in a channel when Jev reads it as written to the bot) and `unclear: true` when Jev cannot tell ([reference/dm.md](dm.md)). On a channel watch, a message an app posted, such as a Datadog alert, a Sentry error or a release line, carries only its first line, up to 160 characters, and a mark in `text`; on a thread watch, a bot reply repeating its parent carries only its first line. A person's message always arrives whole; read the whole message at its `permalink` or with `cc-slack thread` / `slack_thread`. Deduplicate all deliveries by `(channel_id, ts)` before acting.

`slack.message@<agent_id>` belongs only to that owner subagent and arrives through its mailbox, never to the parent. On `agent.relay`, wake the named agent with no directive content so it collects its pending directives; on `slack.owner_stopped`, either resume the stopped agent or unwatch its `watch_id` and re-arm under the new owner. On `slack.watch_error`, report the watch and error, then follow the named fallback. End a finished watch with `slack_unwatch(watch_id)`.

### Channel tag event rules

slack.message is a new message on this session's watch, and slack.message.acked
says cc-slack acked one for you: post no ack for it. One with thread_owner is
that session's to act on unless thread_owner.ended is set. slack.action is your
operator's tap on this session's card: act on it as the slack skill's
reference/cards.md says. Each event arrives once: a tag here, else a directive.
Post status with slack_dm_status, passing a dm message's thread_ts when it
differs from its ts. slack.watch_error names the fallback. On
slack.owner_stopped resume the subagent with SendMessage, or slack_unwatch its
watches and watch again for its successor. On agent.relay SendMessage the named
agent a wake that names you, with no directive content; repeats are safe.

To follow alerts, incidents or releases in a busy channel, run `cc-slack subscribe --channel <id> --kind <kinds>` instead of `slack_watch`. Each event then arrives as one `slack.feed` line. A flapping Datadog monitor reads as one open and one close, and a release as one line per state.

## Wait for a reply or triage a burst

Never call `await` from a top-level session; keep working or end the turn and let the inbound event wake it. When a background waiter must park on a thread, run a dedicated watcher agent owning the watch (polling `await(agent_id)` in 60-second windows, or with an explicit `timeout_seconds` up to a day) and return the first inbound batch. For a burst, triage each thread once (`reply`, `act`, or `none` with a reason); classification is not permission to send, so every write still needs the user's permission.

## Receiving messages in Cursor

- **Cursor Cloud Agents:** Prefer `cursor-subscriptions` (`subscribe_slack_thread` / `subscribe_slack_channel`) for watched Slack threads and channels, and Cursor's native user-authenticated Slack MCP for private channel/DM reads and search. DM steering cards (`slack_dm_status`) and DM replies deliver via Cursor's `delivery: "steer"` callback (`POST /v1/agents/{bcId}/runs`) when `CURSOR_AGENT_SOCKET`, `CC_SLACK_SOCKET_URL` (`--post-only=false`), and `CURSOR_API_KEY` are configured.
- **Cursor IDE and `cursor-agent`:** Stream NDJSON events with `cc-slack watch` (resolving the session from `--session`, env, hook lease, or workspace binding) or read threads with `cc-slack thread` / `slack_thread(since_ts=...)`.
