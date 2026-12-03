# Set up the session and fall back

## Set up the session

Invoke the binary as `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack"`. That launcher
runs the release this plugin version pins, downloading it on first use;
`SessionStart` registers this session through the same launcher. A build
older than the running daemon hands each command to the daemon's own
executable, so it never needs a reconnect. A send, reply, watch, or
`dm-status` from a window that `SessionStart` never registered registers it
on the spot.

Install the plugin at user scope (`claude plugin install cc-slack@cc-slack
--scope user`) so lanes mount the bot tools at startup.

On first use, run `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" login`, then
`"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" whoami`. The `login` command reads the
cc-slack config (`--config`, then `$CC_SLACK_CONFIG`, then the checkout's
`.cursor/cc-slack.toml` over `.claude/cc-slack.toml`, then
`~/.config/cc-slack/config.toml`), takes the
shared bot token and socket URL from the config's AWS Systems Manager (SSM)
parameters, signed in as the AWS profile `[ssm] profile` names or else the
shell's, or from `CC_SLACK_BOT_TOKEN` and `CC_SLACK_SOCKET_URL`, and
resolves the user's Slack identity by git email. Check the returned
identity before sending. `capt-hook` must be on PATH; `login` records its
absolute path for the daemon. After a config change, run
`"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" reload`: it hands the daemon the new
config and keeps the token and socket URL the last `login` read, so it needs
no AWS access. Rerun `login` only when `[ssm]` names a new parameter. When the store schema changes, every command asks for `login`,
which archives the old `state.db`; re-run `login` and re-arm watches.

For the "Open in Claude" shortcut, run `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" login`
from the main checkout registered in `orca repo list --json`, or pass
`--repo <checkout>` with that exact `path`. Do not use a Claude or orca
worktree. Set the workspace base once so shortcuts branch from a fresh
default branch:

```bash
orca repo set-base-ref --repo path:<checkout> --ref origin/main
```

Run `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" setup-channels` to check the
first-run offer. It consults the setup marker file and managed settings.
When `offer` is true, use `AskUserQuestion` to offer channel approval. Explain
that it requires an admin prompt and adds `cc-slack@cc-slack` to the
machine-wide allowlist.

On acceptance, run
`"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" setup-channels --apply`; on decline,
run `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" setup-channels --decline`. These
commands record the decision in the marker file. When `offer` is false,
skip the question. Setup arms no Monitor; a session arms one only when
it subscribes.

## When Slack refuses the bot

When Slack refuses the bot a post, reply, or reaction, cc-slack sends it
again as the user, under the same ticket, through the Slack user token its
own app grants once they tap Allow on cc-slack's consent card. Each such post
opens with `_(<Firstname>'s Claude)_`, and the result reads `as_user`.
Until the tap, the refusal links the card. The same token lets
`slack_thread` and `slack_history` read a DM or private channel the bot is
not in; a public channel they join and read as the bot.
A post with files or one too long for one message is never sent as the
user. A write in the
user's 1:1 DM with someone else, which the bot cannot join, goes to the
group DM of that person, the user and the app: post it as usual with
`channel_id` set to that person's user id, which the refusal names, and
cc-slack opens that group DM with `conversations.open`. A private-channel
write the bot cannot invite itself to waits for the user's invite and is
never sent as the user. If the user declines, leave the write unsent.

| Failure | Next step |
|---|---|
| Refused with a consent card | Ask the user to tap Allow on the card the refusal links, on the Mac running cc-slack, then retry the same call |
| Refused as the bot and as the user | Report both causes the refusal names; retry the same write once one is fixed |
| Private channel excludes the bot and the self-invite failed | Report the cause the refusal names, then retry the same write once it is fixed; never ask the user to `/invite` the app |
| Personal 1:1 DM excludes the bot | Post as usual to the person's user id, which the refusal names |
| No identity | Run `"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" login` and `whoami` |
| The daemon runs a newer build and its executable is unreadable | Run `/mcp` and reconnect cc-slack, or start a new session |

## Cursor setup

Install the Cursor plugin (`.cursor-plugin/plugin.json`), which wires `mcp.cursor.json` (`cc-slack mcp-stdio`) and `hooks/cursor-hooks.json` (`sessionStart` and `preCompact`) against the shared `plugin/bin/cc-slack` launcher and `plugin/skills/`.

- **Agent badge:** `cc-slack` auto-detects Cursor from Cursor environment markers (`CURSOR_*`), `/run/cursor/api.sock`, and the MCP `initialize` `clientInfo.name`, so posts render as `<display name> (cursor)` without forcing `CC_SLACK_AGENT_LABEL` in `mcp.cursor.json`. Override via `CC_SLACK_AGENT_LABEL` or an explicit `agent` / `--agent` argument.
- **Session binding:** `cc-slack mcp-stdio` connects to the shared local daemon over its Unix socket without `headersHelper` or `~/.claude/sessions` PID lookup. `sessionStart` records a per-workspace lease for the active Cursor `conversation_id`, and `mcp-stdio` / `watch` resolve the session from `--session`, env (`CC_SLACK_SESSION_ID`, `CURSOR_CONVERSATION_ID`, `CURSOR_SESSION_ID`), that hook lease, `CURSOR_AGENT_SOCKET` (`bcId`), or a workspace-scoped fallback.
- **Cloud Agents steering:** Set `CURSOR_API_KEY` (or `[cursor] api_key_env` and optional `api_base` in config) so DM card taps and DM replies steer the running Cloud Agent via `POST /v1/agents/{bcId}/runs` with `delivery: "steer"`. For thread and channel subscriptions on Cloud Agents, use `cursor-subscriptions` (`subscribe_slack_thread` / `subscribe_slack_channel`).
- **Cloud Agents split-plane auth:** Provision the shared app's `CC_SLACK_BOT_TOKEN` (plus `CC_SLACK_SOCKET_URL` when passing `--post-only=false` for Cloud DM steering callbacks) as environment secrets and run `cc-slack login` (which binds to the user's `git config user.email`, prefers `CC_SLACK_BOT_TOKEN` over `[ssm]` without AWS access, allows `--post-only` without `CC_SLACK_SOCKET_URL`, and does not require `capt-hook` on `PATH` when `[permissions] enabled = false`). For private channel/DM reads, search, and thread subscriptions on Cloud Agents, use Cursor's native user-authenticated Slack MCP and `cursor-subscriptions` rather than copying or rotating a Mac `user-token.json` inside ephemeral Cloud VMs.

