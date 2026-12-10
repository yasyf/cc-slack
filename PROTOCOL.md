# cc-slack backend protocol

Version 1.

The cc-slack daemon reads Slack only when a backend tells it something changed.
The backend is a service you run beside your Slack app: it receives the app's
Events API and interactivity requests, and pushes small frames to every
connected daemon over a WebSocket. This page is the contract between the two.
Any backend that speaks it works; cc-slack ships none.

The fixtures under `cmd/cc-slack/testdata/protocol/` are the normative
examples, and `cmd/cc-slack/protocol_test.go` decodes each one with the
daemon's own types. A backend that keeps a copy of the fixtures and tests its
encoder against them stays compatible.

## Connection

The daemon dials the `socket_url` it read at `cc-slack login` and sends two
headers on the upgrade request:

| Header | Value |
|---|---|
| `Authorization` | `Bearer <bot token>`, the same token the daemon posts with |
| `x-cc-slack-user` | The logged-in engineer's Slack user ID, such as `U0123ABCDE` |

The backend authenticates the bearer token and routes frames for a user to
every connection that named that user. Frames are UTF-8 text messages.

Because every connection for a user gets every tap, only the machine that
runs the engineer's sessions should connect. `cc-slack login --post-only`, the
default on every host but macOS, saves no socket URL, so that daemon posts and
reads but never dials.

The daemon sends the text frame `ping` every 60 seconds; the backend answers
`pong` or nothing. A dropped connection reconnects with jittered backoff from
1 s to 60 s.

## Sequence numbers

Every pushed event carries a `seq`, a string that sorts by arrival:

```
<receive time in Unix milliseconds, zero-padded to 15 digits>-<random tiebreak>
```

For example, `001800000001000-a1b2c3`. The backend logs each event frame under
its `seq` for at least two hours before it pushes the frame, so a reconnecting
daemon can replay what it missed.

## Daemon to backend

### `hello`

The daemon's first frame on every connection.

```json
{"type":"hello","since":"001800000000000-7f3a9c"}
```

`since` is the newest `seq` the daemon has fully processed. The daemon omits
it when it has none, or when the saved `seq` is older than 1 h 45 min, the
log's retention less a 15-minute margin; it then rereads every watch instead
of replaying (`hello.json`).

On a hello with `since`, the backend pushes every logged event frame from five
minutes before `since` onward, one at a time in log order, then answers
`caught_up`. On a hello without `since` it answers `caught_up` at once.

## Backend to daemon

### `caught_up`

```json
{"type":"caught_up","seq":"001800000005000-0b12de"}
```

Ends the replay a `hello` started. `seq` is the later of the backend's current
time as a `seq` and the newest `seq` the replay pushed, so the daemon's cursor
advances even when nothing was logged. Any frame with a non-empty `type` ends the replay the same way, so a
backend may add typed frames in a later version without stalling older
daemons.

### Event frames

Every other frame is an event push:

```json
{"event_type":"<type>","event_payload":{...}}
```

The daemon ignores an `event_type` it does not know.

#### `cc_slack_message`

A new message in a channel, private channel, or DM the bot belongs to. The
backend sends coordinates, never the message text; the daemon reads the
message itself through `conversations.replies` or `conversations.history`,
and only for a thread or channel a live watch covers.

One exception: a message whose author has a connection of their own also
goes to that author's connections with `message`, the Slack message event
whole. Every other connection, and the nudge log a reconnect replays, gets
coordinates only. A daemon routes its own engineer's words from `message`
with no read, so they reach the session within seconds even while Slack
limits `conversations.replies`, which every thread read on the workspace
shares. No one else's words travel in a frame. A daemon ignores a
`message` its engineer did not write, and still reads the thread or channel
later, skipping the message it already routed. A backend that never sends
`message` keeps working as before.

| Field | Required | Meaning |
|---|---|---|
| `channel` | yes | Conversation ID |
| `ts` | yes | The message's timestamp |
| `thread_ts` | no | The thread's root timestamp, for a reply |
| `subtype` | no | Slack's message subtype; the daemon routes `""`, `bot_message`, `thread_broadcast`, `file_share`, and `me_message` |
| `seq` | yes | The frame's sequence number |
| `message` | no | The Slack message event whole, sent only to the connections of the user who wrote it |

For an edit (`subtype` `message_changed`) the author is the edited message's
`user`, and the frame adds `edited_ts`, the edited message's own timestamp. For a
delete (`message_deleted`) the author is the deleted message's `user`, and the
frame adds `deleted_ts`. Either goes whole to the author's own connections as
`message`, and as coordinates to the rest and to the log.

Fixtures: `message.json`, and `message_own.json` for a frame to the author's own connections; `message_changed_own.json` and `message_deleted_own.json`.

#### `cc_slack_action`

The engineer tapped a button on a status card the daemon posted in their DM
with the app. The backend acknowledges Slack's interactivity request itself
and forwards the tap.

| Field | Required | Meaning |
|---|---|---|
| `user` | yes | Who tapped |
| `channel` | yes | The DM the card is in |
| `message_ts` | yes | The card's timestamp |
| `thread_ts` | yes | The thread root of the card's message; the card's own timestamp when it sits at the DM root |
| `action_id` | yes | `cc-slack-card:ack`, `cc-slack-card:pause`, `cc-slack-card:opt:<n>`, `cc-slack-card:ask:<id>`, `cc-slack-card:wait:<n>:<id>`, `cc-slack-card:voice:<n>` (a lane question the voice sender posted in one of the operator's channels, its value the option's label), `cc-slack-card:wrote:<id>`, `cc-slack-card:explain:<id>`, or `cc-slack-card:row:<n>:<id>` |
| `value` | for options, asks, waiting cards, and rows | The option's label; for a group card's row the JSON `{"id", "label"}`, `id` being the row's id and `label` the button tapped; for an ask the JSON `{"id", "label", "exp"}` the daemon put on the button, `exp` being the ask's expiry in Unix seconds or absent; for a waiting card's answer the JSON `{"id", "label", "q", "o"}`, `q` being the card's title, the question verbatim, and `o` every answer the card offers, the recommended one first; for an answer written in the Other modal the same JSON with the typed text as `label`; for its Explain more button the same JSON without `o` |
| `action_ts` | yes | Slack's action timestamp, used to deduplicate taps |
| `seq` | yes | The frame's sequence number |

The daemon drops a tap by anyone but the logged-in engineer, or outside their
DM with the app, and a tap on an ask whose `exp` is not after `action_ts`.
A second tap on a waiting card whose question is already answered is dropped.
A waiting-card tap on Slack delivers one `slack.action` to each watching session
and forwards the answer to cc-present; when cc-present instead records a board
pick via `cc-slack card-answer --board-session <session>`, the daemon draws the
card answered and delivers `slack.action` only to watching sessions other than
that board session, since the board already delivered the pick to its own
session.
A waiting card's Other button, `cc-slack-card:other:<id>`, is the backend's
to handle: it opens a modal with one text box, using the button's `{"id", "label",
"q", "o"}` value for the question, and pushes nothing for the tap itself. The
modal's submission is pushed as `cc-slack-card:wrote:<id>`, with the typed text
as the value's `label`, on the channel, `message_ts`, and `thread_ts` of the
message whose Other was tapped: the card, or a copy of it, which carries the
card's Other unchanged and whose `message_ts` the daemon maps to its card. The
daemon drops an empty written answer.
Fixtures: `action.json`, `action_ask.json`, `action_wait.json`, `action_wrote.json`, `action_explain.json`.

#### `cc_slack_tap`

The engineer tapped a button whose `action_id` is not one of the daemon's
(`cc-slack-card:`) nor a link button, such as a button another program posted
through the daemon. The payload is `cc_slack_action`'s. The backend acks the
tap, logs the frame, and pushes it to the tapper's connections. A button
`<ns>:other:<id>` for any namespace opens the same Other modal as
`cc-slack-card:other:<id>`, and its submission is pushed as `<ns>:wrote:<id>`;
for a namespace other than `cc-slack-card` that frame is a `cc_slack_tap`.
Fixtures: `tap.json`, `tap_wrote.json`.

#### `cc_slack_reaction`

The engineer added or removed a reaction on a message. The backend logs the
frame and pushes it to the reacting user's connections.

| Field | Required | Meaning |
|---|---|---|
| `user` | yes | Who reacted |
| `reaction` | yes | The emoji name, without colons |
| `channel` | yes | The message's conversation |
| `ts` | yes | The message's timestamp |
| `item_user` | no | Who wrote the message |
| `added` | yes | `true` for `reaction_added`, `false` for `reaction_removed` |
| `event_ts` | yes | Slack's event timestamp |
| `seq` | yes | The frame's sequence number |

Fixture: `reaction.json`.

#### `cc_slack_shortcut`

The engineer ran the app's message shortcut ("Open in Claude"). The backend
posts a DM to the engineer that carries the payload as message metadata with
`event_type` `cc_slack_shortcut` (`shortcut_metadata.json`), then pushes the
same payload with the DM's timestamp added as `dm_ts` (`shortcut.json`).
The daemon reads the app's DM on reconnect, so a shortcut whose push it
missed still opens.

| Field | Required | Meaning |
|---|---|---|
| `user` | yes | Who ran the shortcut |
| `channel` | yes | The source message's conversation |
| `channel_name` | no | Its name, used to name the workspace |
| `ts` | yes | The source message's timestamp |
| `thread_ts` | no | Its thread's root timestamp |
| `response_url` | yes | Slack's `https://hooks.slack.com/...` response URL |
| `dm_ts` | in the push | The DM's timestamp; the daemon takes it from the DM itself when it reads the metadata |

The backend may send more fields, such as `permalink` and `invoked_at`; the
daemon ignores them. It refuses an invocation older than one hour by `dm_ts`.

## Message metadata the daemon writes

Posts the daemon makes carry Slack message metadata with `event_type`
`cc_slack_post` and `event_payload` `{"user_id": "<engineer>"}`, so a backend
or another tool can tie a bot post to the engineer whose agent wrote it.
Posts with doc cards carry Work Object metadata instead.

## Versioning

This document describes version 1. A change that an older daemon or backend
would misread gets a new version number and a section on what changed;
additive changes, such as a new typed frame or a new optional field, do not.
