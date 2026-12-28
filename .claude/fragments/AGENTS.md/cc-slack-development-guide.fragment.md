# cc-slack Development Guide

Distributed via Homebrew (`brew install yasyf/tap/cc-slack`) and as the `cc-slack`
Claude Code plugin from this repo's marketplace.

## Repository Structure

```
cc-slack/
├── cmd/cc-slack/          # the daemon, CLI verbs, and channel server (package main)
│   └── testdata/protocol/ # backend wire fixtures PROTOCOL.md cites
├── plugin/                # the Claude Code plugin: binrun launcher, skill, agents, capt-hook pack
├── .claude-plugin/        # the cc-slack marketplace
├── .github/               # CI, release, autobump, and guides workflows
├── PROTOCOL.md            # the backend contract
├── AGENTS.md              # This file — shared conventions
└── README.md              # Project overview
```

A Claude Code session posts to Slack through this binary as `<display name> (<agent>)`, with
the engineer's avatar, and hears replies on the threads it watches. The binary is a
[cc-interact](https://github.com/yasyf/cc-interact) consumer. One launchd daemon per
machine holds the shared bot token, reads a watched thread when Slack reports a new
message in it, and delivers each new message into the session that owns the watch.

It runs on macOS only. cc-interact builds on daemonkit, which does not compile
anywhere else, so CI runs on macOS runners.

## Verification

```bash
go vet ./...
golangci-lint run ./...
go build ./...
```

CI runs `go test -race ./...`; never run the suite locally.

The routing tests serve a real daemon in-process under a short temporary `HOME`, with
a fake Slack client in place of the network.

## Config

`cc-slack login` reads the first of `--config`, `$CC_SLACK_CONFIG`, the
checkout's `.claude/cc-slack.toml`, and `~/.config/cc-slack/config.toml`. Only
a named file must exist. Every section is optional, and an unknown key is an error.
The checkout's file sits over `~/.config/cc-slack/config.toml`: each key the
checkout's file leaves out, such as `[pr_links] card_command` or a whole
`[pictures]` section, comes from the home file, so a `login` from any checkout
keeps settings that belong to one engineer's machine. A key both files set takes
the checkout's value whole, an array included. `--config` and `$CC_SLACK_CONFIG`
name the only file read.

```toml
[permissions]
enabled = true

[[permissions.clis]]
program = "team-post"
verbs = { send = "post", edit = "edit" }
options = ["channel", "thread", "text"]
flags = ["broadcast"]

[ssm]
profile = "slack-reader"
region = "us-west-2"
bot_token = "/slack/bot-token"
socket_url = "/slack/socket-url"
avatar_key_id = "/slack/avatar-key-id"
avatar_secret = "/slack/avatar-secret"
picture_key_id = "/slack/picture-key-id"
picture_secret = "/slack/picture-secret"

[avatars]
endpoint = "https://<account>.r2.cloudflarestorage.com"
bucket = "public-assets"
public_base = "https://assets.example.com/"

[pictures]
endpoint = "https://<account>.r2.cloudflarestorage.com"
bucket = "card-pictures"

[doc_cards]
link = "https://docs.example.com/"
url = "https://cards.example.com/doc-cards"

[github]
token_command = ["gh", "auth", "token"]

[pr_links]
repos = ["acme/app", "acme/lib"]
card_channels = ["C0TEAMROOM"]
card_command = ["lr", "board", "card", "--lane", "pr-cards"]
preview_command = ["lr", "board", "rows", "--drive", "my-drive", "--all", "--json"]

[buildkite]
token_env = "BUILDKITE_TOKEN"

[oauth]
client_id = "1234567890.1234567890"
```

`[oauth] client_id` is the client ID of the Slack app the bot token belongs to;
the daemon reads as the engineer only with it, as User token below describes.

`[pictures]` names a private S3-compatible bucket for the pictures on cards.
The daemon uploads each picture under `cc-slack/pictures/<team>/<sha256>` with
the key `login` reads from `[ssm] picture_key_id` and `picture_secret`, or from
`CC_SLACK_PICTURE_KEY_ID` and `CC_SLACK_PICTURE_SECRET`. A card draws each
picture from a link signed for 7 days, and every redraw signs a fresh one, so a
card shows its pictures with no other message. A WebP picture is stored as a
PNG, since Slack draws only PNG, JPEG and GIF from a link. Without
`[pictures]`, a card that carries a picture is refused before it posts.

`[github]` and `[buildkite]` each take exactly one of `token_env` and
`token_command`, and let status cards show the live state of the pull requests
and builds they cite. `login` reads `token_env` from its own environment and
stores the value, and resolves `token_command`'s program on its `PATH`; the
daemon runs that command when it needs a token, keeps the output for 30
minutes, and reruns it after a 401. The daemon reads GitHub through ccx's GitHub
gateway, `ccx vcs gh -- api graphql` with `GH_REPO` naming the repository and
`CCX_CALLER=cc-slack`, in one query per repository for up to 25 PRs, so every read
runs on ccx's GitHub App token, is charged in its ledger under `cc-slack`, and stops
at its rate-limit floor. No GitHub read uses `[github]`'s token. When a read fails,
each PR it asked about keeps the daemon's last answer for it.

With `[github]` set, `send`, `reply`, `edit`, and `dm-status` link every pull
request the text names, and a card's body, before posting. A GitHub PR URL,
`owner/repo#N`, and a bare `#N` become `<url|#N>`, and a Markdown link to a PR
becomes `<url|text>`. With `card_command` set, a
bare number's candidates are the PRs the program names for
`{"numbers": [N]}` on stdin, answering `{"prs": [{"repo", "number"}]}`;
without it, they are the GitHub repo of the writing session's `origin` remote
and each `[pr_links] repos` entry. A bare number links only when exactly one
candidate holds that PR, so a number two repos hold stays plain, as does one
the program cannot answer.
Text inside a Slack `<...>` link or mention, a Markdown link, a code span, or a code block is
not scanned, and a number no candidate repo holds stays plain. The daemon
asks GitHub about every candidate in one GraphQL query per repository, with a
5 s limit; when a read fails, each PR the daemon read before links from that
read, the rest stay as written, and the daemon logs why.

A post or edit draws a Slack message it links, in its text or in its blocks, only
when that message is an open card, one whose `waits` is not answered, tapped or
replaced, that the post's thread has not shown: the card is not in that thread,
and no earlier message there drew it. `linkDrawIn` in `carddraw.go` decides it
against the thread's card copies in `live-cards.json`, and records each card a
post draws as a copy in the post's thread. Such a post goes out with
`unfurl_links` on, so a card's permalink under words that name it,
`<permalink|the lock card>`, shows those words and the card itself under them.
Slack draws no link it showed in the same conversation within the past hour, so
each link that draws carries a `post` query parameter unique to that post, which
Slack ignores when it opens the message. The parameter goes into the post's text,
or a card's fields, before the layout cuts them into sections, so every section
the layout cuts stays within Slack's 3,000 characters. Every other Slack message link stays
plain, the engineer's own messages included. `unfurl_links` covers the whole post,
so a post linking both a card that draws and a message that stays plain goes out
plain, and each card that draws follows as its own reply in the post's thread; an
edit that does so stays plain. A post to the engineer's DM that links a Sentry
issue or a Datadog monitor goes out with unfurls on too, and a Slack message link
beside it may then draw by Slack's own hour rule. A message the daemon writes
for itself, such as the engineer's dashboard words relayed into the DM, keeps
unfurls off. A post that shows a posted card's link as its raw URL, bare or labeled with
text Slack reads as the URL itself, which it never previews, carries blocks copied
from a card, or repeats an open card's title in the DM without its link, outside
the card's own thread, is refused with the link to write instead.

Slack draws at most five link previews a message. A post to the engineer's DM
with no blocks and no card that links more than five distinct cards that draw,
Sentry issues and Datadog monitors goes out as pages, each cut at the last blank
line before the line holding its sixth such link, or at that line's start when
no blank line comes before it, so every card draws. A link in a markdown table
row counts toward none of the five, since the row draws as a cell of a Slack
table block, which Slack never previews, so a table of cards stays one message
with its header once. `linkPages` in `linkpages.go` cuts them. The first page goes where the post goes, at the root or in
the thread its call names, and `postLinkPages` posts every page after it in the first
page's thread, so a root post's later pages are replies under its first page and
never more messages at the root. The result's `page_permalink` names each page after
the first, space-separated. A
line that links six or more is refused before anything posts, since no cut
splits it, and so is an edit in the DM that links six or more, since an edit
cannot add a page. `check-post` flags such a line as `links-past-five`.

`card_command` names a program, resolved on `PATH` at `login`, that draws the
card of a PR waiting on a tap. A checked-in config can name a tool only some engineers have,
so `login` on a machine without it leaves cards off and links still work. Each PR
a post links, by URL, by a `#N` the daemon links, or by the permalink of its PR
card, draws its card as if `tap_prs` named it, whatever the words around it,
except that a linked PR the program skips or draws no card for in time fails
nothing and the post goes out without its card. After a post in the bot's DM with the engineer, or in a
channel whose ID `card_channels` lists, whose call lists PR URLs in `tap_prs`
(`--tap-pr` on `dm-status`) or links a PR, the daemon reads those PRs from GitHub in one more query and runs it once with
`{"prs": [{"repo", "number"}]}` on stdin. It lists every open PR in `tap_prs`,
those with an open card in the post's thread or at the DM root included, so the
program sees the whole stack it groups. For a post at a root it runs not at all
when an open card in the post's thread cites every one of them, or when one open
card at the DM root carries every one of them; for a text post in a thread it
always runs. A card
the program draws for exactly the PRs of a posted card redraws that card in
place. One whose PRs differ from posted cards that carry some of them, such
as a stack card over one member's own card, is drawn in place over the newest
of those cards that was not withdrawn, under its own `waits`, so an answer the
older PRs got never stands for the PRs it adds, and nothing new posts. Each
other such card is edited in place to say it was replaced, with a link to the
card that now carries its PRs and the answer it got, and is never redrawn
again. A text line in a thread whose `tap_prs` regroup the PRs still posts the
new card under itself, as a later text post below says, and marks each older
card replaced. An older open card the program
declines to redraw still shows with the post. A merged or closed PR gets no card. A card the program draws for a PR and
head that a pick card already offers, with the same answers, is not posted. The program prints `{"cards": [{"repo", "number", "card"}], "skipped": [{"repo", "number", "reason"}]}`, each
`card` a waiting `dm-status` card with `options`, and the daemon posts each
one that passes the card checks. The `repo` it is asked about is lowercase, so
the program matches it case-insensitively. `skipped` lists each PR the program
will not draw, such as one whose body lacks a section the card needs, with the
reason in plain words. A card whose `prs` lists several PRs, such as
one stack, is the card of each of them: it is asked for and posted once, no
PR it lists counts as uncarded, and any of them changing redraws it, asked for
by its first PR. A redraw of a posted card asks with `"redraw": true` beside `prs`, and the
program draws the card as the PR stands now, putting any reason it would draw no
fresh card on the card itself. In the bot's DM a PR has one card, opened where
the post naming it sits: at the root in its own thread, watched by the session
whose post named the PR, for a post at the root, and in the thread for a post
in a DM thread; a post lands in a DM thread only when its call names that
thread. A later text post in a thread whose `tap_prs` names the PR posts its
card again right under the post, in that thread, while the card still asks, and
edits the card it replaces, wherever it sat, to say it was asked again under a
newer line, with a link to the new card and no buttons, so every line asking the
engineer's tap has the buttons under it; a card the engineer answered is redrawn
where it sits. A post linking the PR or its card does the same. A later post
naming the PR at a root carries or links it. A call whose `tap_prs` comes with no text, card, blocks or files only
draws: it asks the program for each PR's card, redraws a posted one in place,
offering again an answer whose waits id the program still asks, and posts a
first card under `thread_ts`, or at the root with none, and nothing else.
Each PR's card, a pick card already offering it included, then shows with the
post. A status card at the DM root carries each card inside itself, below its
own words, with the card's answer buttons; a tap on one answers the card
itself, and the status card redraws whenever the card does, so a tap on
either shows the answer on both. Other and Explain more stay on the card.
Every other text post at a root gets the card's permalink in its thread under
the card's question, which Slack unfurls as the card. Each card shows once per post,
so a keyed card sent again in place, or replaced, adds only the cards it newly
names. The call asks the program for the cards of the PRs `tap_prs` names
before it sends the post, waiting at most a minute, and sends the post only
once each has its card. The CLI gives a call naming `tap_prs` 80 seconds where
any other call gets 36, so the post still goes out after a minute-long card
ask, inside the 90 seconds the drive waits on `cc-slack`. An open PR
the program skips, answers no card for, or gives a card that fails the card
checks, and one it has not answered within that minute, fails the call
with each such PR and its reason and sends nothing, so the caller asks again
later; so does a `tap_prs` under a login with no `card_command` or in a channel
neither a DM nor in `card_channels`. It asks for the cards of PRs the post only
links after the post is sent, off the call, so its result names only the cards
`tap_prs` drew. A `dm-status` text line whose card then fails to post, or, in a
thread, does not land right under the line, is taken down again with its pages,
and the call fails saying so and that nothing was sent. Any other post whose
card fails to post answers ok, its `warning` naming each such PR and its reason,
so the caller does not post it again. The result's `card_ts` and
`card_permalink` name the cards the post drew, space-separated, since the post's
own `ts` and `permalink` are its text line, and each card's link is already in
the post's DM thread. A status card that carries cards is then read back from
Slack, and the call's `warning` starts with NO APPROVE when the message holds no
button answering a card it carries. In
a listed channel the card is a reply in the post's thread. It keeps them in
`live-cards.json`, so a PR at one head is carded once in the DM, and once
per thread in a channel, and the ref poller redraws a card when any PR it
carries changes state. A PR the program leaves out
stays a link, as does every PR when the program fails or runs past 30 s, and
the daemon logs why. A redraw the program skips leaves the card as drawn and logs
the reason; a redraw with no card and no skip means the PR no longer waits.
A card Slack refuses to post or redraw is told to the program as
`{"refused": [{"repo", "number", "reason"}]}`, the reason ending in the messages
Slack's answer gives, such as the block whose picture it could not download. A
refused redraw leaves its thread owed, so the ref poller's next pass, about a
minute later, draws that thread's PR cards again as they stand now, until Slack
takes the write.
A PR row's `changed` says what changed since the engineer last answered its
card, and the card shows it first, as Changed since your answer. When a post's
`tap_prs` names a PR whose answered card the program now draws waiting on the
same `waits` with a `changed` line that card did not carry, the daemon posts a
fresh card with its buttons, opened as a first card is, and edits the answered
one in place to say it was replaced, with that line, a link to the fresh card,
and the answer it got. The replaced card is never redrawn again. A redraw the
ref poller or `redraw-pr-cards` asks for leaves such an answered card as drawn
and logs that the next post naming the PR draws its new card. A post in a
thread holding a PR's answered card asks the program again, so it can draw
the fresh card; a card is never copied into its own thread. Every other channel, a thread we posted in it included,
gets links and no card. A tap on one of the card's options, other than Other
or Explain more, goes to the same program as `{"answer": {"repo", "number",
"waits", "label"}}` instead of to a session. A tap on a question card a session
holds, Other included, goes to the program as
`{"answer": {"waits", "label", "other", "undone", "url", "action_ts", "source"}}`
and then to that session, and its Undo goes the same way with `undone` true, so
the program records the answer: when it exits 0 the session's `slack.action`
carries `recorded: true` and no `capture`, and its directive says to post no
record of it. A program that exits non-zero or does not finish keeps the card
recording and runs again every 2 minutes. A reply of `{"ok": false}`, or a program
no longer installed, as when its tool was removed after `login`, leaves the tap with
that session, on a first tap and on a retry alike. A card `live-cards.json`
no longer holds is tapped the same way: the button names its `waits` id and question, and the card is
redrawn from the message Slack holds. A tap no session takes and no program records is kept in `dm-owed`
for the next session to hold the DM, and the card says so. When the program exits 0, the
card shows the answer in place of its buttons, and so does every other open card
offering that PR at that head: a PR card with the same `waits`, and a pick card
whose `prs` has that one PR with the same `head` and the same answers. A tap on
such a pick card, or its answer from a board, likewise closes the PR card and
goes to the program once; a pick card closed this way tells its session as if
tapped. A pick card with no `prs` entry, another head, or other answers is
another question and stays open. Cards already open in `live-cards.json` count. When it refuses, the thread gets
its reason in a reply and the card is redrawn from the program, so a refused tap
is never silent. A head that moves redraws an open PR card the same way in place,
and a PR the program no longer cards gives up its buttons. `redraw-pr-cards` runs
that once over every open PR card, or with `--pr <url>` over one PR's cards, its
withdrawn ones included, with no new posts. A redraw the program draws with no
`waits` never posts, even when its PRs regroup: each standing card carrying them
takes their fresh rows in place, as `redrawWithFreshPRLines` gives them.
`draw-pr-lines` writes the lines a program already drew, each PR's `head`,
`review`, `blocks`, `lands` and `staging`, onto every row of that PR on a card
neither replaced nor withdrawn, and marks each thread it changed stale, so the
ref poll redraws it in place with no card command run.

`[lanes] heard_command` names a program, resolved on `PATH` at `login` and off when unset, that hears the engineer in their DM and the operator channels. Each message of theirs the poller takes there runs it with `--channel`, `--ts`, `--words` (the text), `--link` and, for a reply, `--thread`, and each tap of theirs on a card runs it with the action ts as `--ts` and `--words` naming the label and the question, off the poller, within 30 s, logging a failure. The long-running drive names `lane heard`, which wakes the lane whose channel it is.

`[transport]` hands the engineer's Slack activity to one local program that is not a Claude session, such as a daemon that owns its own cards. With `subscriber = true` the daemon keeps, in `transport.db` in the state directory, each message a person writes that the poller takes in their DM and operator channels, a teammate's included and named by its `user`, each edit and delete of their messages, each reaction they add or remove, and each tap of theirs on any button, including buttons whose action ids cc-slack did not make (`cc_slack_tap`, `cc_slack_reaction` in PROTOCOL.md). cc-slack puts no reaction on a tap of a button it did not make, nor takes one away on its undo: the subscriber marks its own cards with `react`. A program connects to the Unix socket `transport.sock` in the state directory and writes `{"op":"subscribe"}`; it reads `{"ok":true}`, then one JSON event per line, oldest first, each `{id, kind, user, channel, ts, thread_ts, link, ...}`, `link` being the message's permalink, with `kind` one of `message`, `edit`, `delete`, `reaction`, `tap`, and writes `{"ack":"<id>"}` once it has kept one. An event is sent again to every later subscriber until it is acked, and an acked id is remembered for 3 hours so a replayed frame is not handed over twice. A new subscriber replaces the one before it. With the switch off nothing is kept and subscribe is refused. `{"op":"hear","owner":<pid>,"channels":[...]}` names the channels, by id or a person's id for the DM with them, whose messages are kept as well for that calling process alone, replacing only its own set, `[]` clearing it; `cc-slack transport hear` fills `owner` with its parent process's pid, the daemon refuses a `hear` with no `owner` and hears the union of every owner's channels, and any set whose process is no longer running is forgotten at the next `hear` (not on daemon open or disconnect). It answers that caller's resolved `channels`, keeps each owner's set in `transport.db` across a restart under `hear:<pid>:<channel>`, writes nothing with `dry_run`, and is refused with the switch off. Only the channels `hear` names are heard: a `send` or `reply` with a `key` makes no channel heard. `no_heard_reaction = true` stops the 👀 `heard_command` adds, and `no_in_flight_reaction = true` stops the ⏳ on a DM message still unanswered after pickup, for a subscriber that reacts itself.

The same socket takes one request per connection and answers one line, `{"ok":true,...}` or `{"ok":false,"error":...}`, for that program's own writes, which pass through no session, ticket or hook: `send` and `reply` (`channel`, `thread_ts`, `text`, `blocks` as given, action ids included, `sender` as the post's display name in place of `<display name> (<agent>)`, and `key`, which makes a repeated call answer the first post's `ts` with `replayed` instead of posting again; a key may not start with `hear:`), `edit` (`channel`, `ts`, `text`, `blocks`), `delete` (`channel`, `ts`), `status` (`channel`, `thread_ts`, `status`: the loader line, drawn with its words in any thread), `react` (`channel`, `ts`, `reaction`, `remove`), `canvas` (`channel`, `name`, `text`: draws this app's own canvas tab titled `name` in any channel the bot is in from the markdown `text`, as `canvas --channel` does in an operator channel, so it is the one way to draw a canvas outside the DM and the operator channels, and answers its `canvas_id`, `permalink` and `created`) and `channel-create` (`name`, `users`, `private`). Any of them may name the message by `url`, its permalink, in place of `channel`, `ts` and `thread_ts`. An `image` block whose `image_url` is an absolute local path is uploaded to the `[pictures]` bucket and drawn from a link signed for 7 days, so the picture sits where the block sits and an edit that sends the block again keeps it. `dry_run` on any of them writes nothing and answers the target, the sender and the final `text` and `blocks` that would be sent, a local picture's path included. `cc-slack transport <op>` sends one such request from the command line, with `--url`, `--channel`, `--user`, `--text`, `--blocks`, `--sender`, `--request-key`, `--name`, `--status` and `--dry-run`; `transport hear` takes a repeatable `--channel`, and `transport canvas` takes `--channel`, `--title` and `--text`, reading the markdown from stdin without `--text`.

`preview_command` names a program, resolved on `PATH` at `login` and off when
unset, that says where the PRs a post links to stand. Slack cannot draw this: it
unfurls no private PR for a link an app posts. A post in the bot's DM with the
engineer that links a PR runs it once, whatever the number of PRs, with
`{"prs": [{"repo", "number"}]}` on stdin; it prints a JSON array of rows with
`repo`, `number`, `title`, `for_users`, `waits_on`, `ready_for_tap`, `state`, `ci`
and `hold`, and may print more rows than it was asked for. Up to three linked PRs
with a row get a preview attachment in Block Kit: the title as a link to GitHub,
all of `for_users`, and one line that says it landed, closed, is ready for a tap, is
on hold, or what it waits on, with its `ci`. A hold's reason stays out, since it is
written for whoever holds the PR. `state` `landed` and `closed` end it, and only
`state` `open` with `ready_for_tap` reads as ready. With `card_command` set, a
linked PR whose row is `state` `open` with no `hold` gets its card in place of a
preview, in CI or not. A status card carries its previews in a reply in its thread.
A PR in a card's `prs` draws in the card's own blocks, above its buttons: a link to
GitHub and one paragraph per line, each its own section, and nothing is cut. Its
description waits whole behind Explain more and the link. A PR the card draws gets
no preview, so a card whose every link is one of its own PRs posts nothing more.
Anything past the limit is counted in a last line and keeps its link. Once the rows
read, a line holding only PR links is dropped when each one has a preview or the
rest of the text names it, so a PR shows once. A PR with no row stays a link. When
the program fails or runs past 5 s, the post goes out as written and the daemon
logs why.

With `[buildkite]` set, a build link in a post to the same DM previews too, sharing
those three: the pipeline and number as the link, the first line of the build's
message, and its state. One read per build drawn, under one 5 s limit. A build
that does not read stays a link. Name the source as `token_command =
["bk", "auth", "token"]` to keep the token out of the file.

A card with `refs` and no body, options, asks, links, facts, images,
progress, or rollup gets no Ack or Pause button.

`[permissions]` turns on the plugin's capt-hook pack in the checkout that holds
the file: with `enabled = true`, `plugin/capt-hook/hooks/permission.py` checks
every Slack write for a ticket and `plain_words.py` warns on posts a reader
outside the session cannot decode. Without the section, or with
`enabled = false`, the pack lets every write through and the daemon spends no
ticket. `proof_channels` lists name patterns of the channels where
`slack_comms_need_proof.py` runs, along with every channel shared with another workspace. Each `[[permissions.clis]]` entry names another posting CLI the gate
checks: its `program`, the `verbs` that write mapped to `post`, `edit`,
`delete`, `create`, `archive`, `invite`, `topic`, or `join`, and the
`options` that take a value and the boolean `flags` it accepts. Such a CLI
spends no ticket, so the gate allows its write without naming one. The hooks
read the project's file on every event, so a change applies at once; the
daemon reads it from the writing session's directory on every write.

## Ops

Each op is also a CLI verb. The channel server's tools call the same ops, so the two
surfaces cannot drift.

| Op | Tool | Does |
|---|---|---|
| `session-start` | | Creates the window's subject and, unless the hook's `source` is `compact`, ends its compaction. The `SessionStart` hook runs it; `send`, `reply`, `follow`, and `dm-status` create it too when the window has none. |
| `pre-compact` | | Marks the window compacting, from the plugin's `PreCompact` hook, only when the session itself compacts. Claude Code runs that hook with the session's `session_id` and `transcript_path` and nothing naming the agent for each background agent's compaction too, so the hook reads the session's transcript backwards from its end to the last `compact_boundary` record: the context is the last main-conversation assistant record's `input_tokens + cache_creation_input_tokens + cache_read_input_tokens`, and the compaction point is the last auto `compact_boundary` record's `compactMetadata.preTokens`, capped by the window Claude Code resolves, `CLAUDE_CODE_AUTO_COMPACT_WINDOW` (`600k` shorthand, clamped to 100k to 1M) or else `modelSettings.<model>.autoCompactWindow` or `autoCompactWindow` in `$CLAUDE_CONFIG_DIR/settings.json` (`~/.claude/settings.json`); a session that has not compacted yet uses that window alone. The daemon marks the window when the hook's `trigger` is `manual`, when the context is at least 90% of the point, or when no point is known, and logs the two numbers either way. The mark holds the transcript's size at the hook. Meanwhile each new message from the engineer in their DM with the app that reaches one of the window's top-level watches is held for 8 seconds. If what the transcript gained since the mark holds a `compact_boundary` record, the compaction is over: no ack, and the mark ends. If it holds neither that nor the message's ts, the daemon posts `Got it, back in a minute.` in its thread and delivers `slack.message.acked` naming that post's ts as `acked`, so the session posts no ack of its own when it is back; a message the session logged in time gets no ack, and a hook that named no transcript, or a transcript that cannot be read, marks or acks nothing, since nothing shows the message missing. The mark also ends at a `session-start` whose `source` is `startup`, `resume` or `clear`; a background agent's finished compaction runs `session-start` with `source` `compact`, which leaves it. The ack carries `cc_slack_compaction_ack` metadata and answers nothing in `dm-owed`. The mark and each held ack live in `delivery-holds.db`, so a restarted daemon keeps holding and acks what is due. A window with no subject has nothing to mark. |
| `login` | | The CLI reads the cc-slack config (see Config below), then the bot token, the socket URL, and, when the config sets `[avatars]`, the avatar bucket's access key: from the AWS Systems Manager Parameter Store parameters `[ssm]` names, with the credentials `aws configure export-credentials --format process` prints for the AWS profile `[ssm] profile` names, or the shell's profile when it names none, so it signs in whenever the aws CLI does, or without `[ssm]` from `CC_SLACK_BOT_TOKEN`, `CC_SLACK_SOCKET_URL`, `CC_SLACK_AVATAR_KEY_ID`, and `CC_SLACK_AVATAR_SECRET`. The daemon stores the config with the identity, so a config change takes effect at the next `login` or `reload`. It requires `capt-hook` on PATH and records the repo's main checkout and the absolute `orca` and `capt-hook` paths from the shell's PATH; the daemon uses `capt_hook_path` to spend, release, and revoke tickets. `--repo <path>` overrides the checkout. The daemon then resolves the engineer by `git config user.email` and posts under their Slack display name, or their handle when the display name is empty, followed by the writing agent in parentheses. Every post and file share carries the agent avatar. With `[avatars]` set, the daemon scales the engineer's Slack profile photo to 512px, puts `agent-badge.png` in a white-ringed disc in its bottom-right corner, and uploads the result to the S3-compatible bucket at `endpoint` under `cc-slack/avatars/<team>/<user>/<content hash>-badge.png`, served from `public_base`; `login` refuses when that upload fails. Without `[avatars]`, posts carry the Slack profile photo itself. A profile read that finds a new photo, or an avatar whose key lacks `-badge`, rebuilds it, and a failed rebuild keeps the old avatar and photo so the next read retries. A post more than 24 hours after the last profile read first rereads the profile with `users.info` by the saved user ID, so a changed display name or avatar shows within a day; when that lookup fails, the post goes out under the saved profile, the daemon logs why, and the next lookup waits another 24 hours. A daemon whose store schema no longer matches `state.db` exits without touching it, and every op asks for `login`, unless a newer daemon is running, which takes each op from an older channel server, or `state.db` was created after the asking process started, which asks for a session restart instead, since `login` would archive the newer store. `login` archives that `state.db` only after it reads both parameters, so a failed `login` leaves the old store and identity in place; re-arm watches after it succeeds. |
| `reload` | | The CLI reads the cc-slack config as `login` does and hands it to the daemon, which keeps the stored identity, bot token, socket URL, and avatar key, saves the new config with them, and restarts the socket and polling as `login` does. It reads no SSM parameter, so a config change needs no AWS access. It refuses before any `login`, and when the config turns on `[avatars]` after a `login` that read no avatar key. A changed `[avatars]` rebuilds the agent avatar. A changed `[ssm]` parameter takes effect only at the next `login`. |
| `whoami` | | Prints the identity the daemon posts as. |
| `send`, `reply` | `slack_send`, `slack_reply` | Posts with `username` and `icon_url` set. The `username` is `<display name> (<agent>)`, where `--agent` (`agent`) names the writing agent, such as `claude`, `codex`, or `cursor`: a lowercase name of up to 24 letters, digits, dots, and hyphens. Without it the post reads `<display name> (agent)`; `dm-status` takes it too. When the config sets `[doc_cards]` and the text contains its `link` prefix, the daemon posts the service's Work Objects in the post's `metadata`, because Slack cannot preview a private site and sends no `link_shared` for an app's own links. It POSTs `{"channel", "text"}` to the `url` with the bot token as a bearer header and expects `{"entities": [...]}`. When the service cannot answer, the post goes out without cards and the daemon logs why. A post without cards carries `cc_slack_post` message metadata with the engineer's `user_id`, which `slack-post` reads to tie the post to them; posts with cards and non-image file shares carry none. With `--file` (`files`), takes absolute paths to regular files of up to 1 GB each. The CLI or channel server copies each file into a fresh temporary directory, hands the daemon the copies, and deletes them when the op returns: the launchd daemon has no TCC grant for folders such as `~/Documents`, and its open of a file there blocks forever. When every file is a PNG, JPEG, GIF, or WebP image, it uploads them through `files.getUploadURLExternal` and shares them as the post itself with one `files.completeUploadExternal` call carrying the channel, thread, the text's blocks above the pictures, `username`, and `icon_url`, so each picture shows once; a share in the post's thread beside a message naming the files showed every picture twice. Otherwise it uploads every file the same way and shares them with one `files.completeUploadExternal` call that carries the channel, thread, text as `initial_comment`, `username`, and `icon_url`. slack-go sends neither of the last two, so `apiClient` posts that form itself. It then polls `files.info` for the share's message `ts`. A broadcast reply cannot carry a file that is not an image. `--text-file <path>`, on `send`, `reply`, and `edit` in place of `--text`, sends the file's contents as the text. `--user <id>`, on every message command in place of `--channel`, names a person and writes in the bot's DM with them. With `--blocks <json|@path>` (`blocks`), a JSON array of Block Kit blocks, the post sends them verbatim as the message body and `text` as its notification and fallback text; image files follow the blocks, and any other file is refused. A text with no `blocks`, alone or with images, is drawn the way `dm-status` draws one, through `textPages` in `cardbody.go`, once it holds markdown (`**bold**`, a `[words](url)` link, a `#` heading, a `|` table row or a `chart` fence) or runs past 3,000 characters: each table becomes a Slack table block and the rest mrkdwn sections cut at line ends, and what passes 45 blocks or 9,000 visible characters goes on as replies in the post's thread, since Slack refuses a message past 50 blocks and, undocumented, one whose blocks hold much more text than that (`msg_blocks_too_long`). Its `text`, which Slack shows in notifications, is the words without their tables, cut at 3,000 characters; a shorter text with no markdown goes out as `text` alone, as before, unless a link in it carries `&` in its url. Slack draws its own `rich_text` block from a `text`-only message, and that block's link `url` keeps `&amp;` between the query parameters, which Slack's phone apps open as drawn, so the page behind the link reads no parameter past the first. Such a text also goes to Slack as mrkdwn sections of 3,000 characters cut at line ends, under the same `text`, through `fitText` in `upload.go`, which `send`, `reply`, `edit`, a post sent again as you and a share of files that are not all images all call; such a share sends those sections as its `blocks` and no `initial_comment`, since Slack ignores `blocks` beside one. A text shared beside a file that is not an image stays as written, since such a share carries plain text only. `send`, `reply`, `edit` and `dm-status` refuse a text holding the drive's `say` syntax, such as `{pr:123|words}`, `{card:<id>}`, `{order:<id>}` or `{record:<seq>}`, before anything posts, outside a code span: only `say` turns it into a link, and Slack would show the braces. The post stays one message with one `ts`, and `thread` and `history` rebuild the whole text from its sections. With `--broadcast` (`broadcast`), a threaded post sets `reply_broadcast` so it also shows in the channel. Each post returns the `thread_ts` of its thread, which for a top-level post is its own `ts`, and claims that thread for the session as Thread claims describes. It arms a top-level watch on its thread, cursored at the post, and returns its `watch_id` and the window's `channel` route (see Channel route below); `--no-watch` (`no_watch`) skips both, except in the engineer's DM, where every post is watched so a reply there gets its 👀 and reaches the session. Every post needs a captain-hook ticket. The permission hook names it and supplies the writing session's tree, agent, call, and fingerprint; agents pass none of those fields. A session whose Claude process runs in a directory whose `.claude/cc-slack.toml` does not set `[permissions] enabled = true` has no hook to mint one, so the daemon, reading that directory with `lsof` from the envelope's Claude PID, sends a write that carries no ticket without spending one; a write that names a ticket still spends it. Before calling Slack, the daemon runs `capt-hook ticket spend` once with that identity, the envelope session, and the place `channel=<channel>` and `thread=<thread>` as named in the call; a write in a DM spends at the person `dm-peer` names, with no thread, so a reply in any thread of the bot's DM with a person is a message to that person. A failed spend refuses the write with the CLI's reason: captain-hook checks the ticket's tree and place, a `once` ticket's fingerprint, and that the ticket has not expired or been revoked. The hook hashes that fingerprint from the write as called, its channel and thread included, so the same text sent to two threads of one DM gets two tickets and posts twice, though both spend at the person. A `place` ticket covers every write at exactly its place, so a ticket for a channel's top level never covers a reply in one of its threads. Every post without doc cards carries `cc_slack_post` metadata naming this engineer's `user_id`, which other tools read to tell this engineer's posts from another engineer's agent; posts with doc cards carry none. When the daemon refuses a write after the spend, or Slack answers `ok: false` with any code but `fatal_error`, `internal_error`, `request_timeout`, or `service_unavailable`, rate-limits it, or keeps the bot out of a private channel, the daemon clears that write's empty receipt and runs `capt-hook ticket release` for its call, so the ticket still covers it. Every write's result carries its `ticket_id`; writes under a `place` ticket have no receipts. For a `once` ticket, the daemon inserts its `receipts` row before posting and fills channel, ts, permalink, and the watch id or watch error afterwards, and the result carries it. The result reports `posted` and `watched` separately, a watch failure arrives as `watch_error` on a posted result, and a repeat under the same `once` ticket answers from the receipt with `replayed` instead of posting again. After any other failure, a receipt with no ts blocks later writes under that ticket, since the post may have reached Slack; fresh user approval mints a new ticket. |
| `revoke` | `slack_revoke` | Takes a ticket id, `ticket_id`, and runs `capt-hook ticket revoke <id>`, so the ticket covers nothing from then on, and returns `{ticket_id}`. The permission hook mints every ticket from the user's words, so no cc-slack verb records one, and agents never pass a ticket on writes. The write hook leaves `revoke` unguarded. |
| `react`, `unreact` | `slack_react`, `slack_unreact` | Adds or removes a reaction as the bot. |
| `pin` | | Pins a message to its conversation as the bot through `pins.add`, named by `channel_id` and `ts` or by `url`. A message Slack answers `already_pinned` for answers ok, so a caller can pin the same message again until one call succeeds. Other refusals read `cc-slack can't pin here (<code>)`. |
| `channel-create`, `channel-archive`, `channel-invite`, `channel-topic`, `channel-join` | `slack_channel_create`, `slack_channel_archive`, `slack_channel_invite`, `slack_channel_topic`, `slack_channel_join` | Creates a public channel by `name`, archives a channel, invites `users` to it, sets its `topic`, or adds the bot to it, through `conversations.create`, `archive`, `invite`, `setTopic`, and `join`. `channel-join` invites the bot as the engineer, as below, when the channel is private. Each needs a captain-hook ticket at the channel, spent like a post's with no thread; the place's channel is the name for a create. Archive, invite, and topic join a public channel and retry once. An archived channel or an invitee already present counts as done. The result carries `channel_id` and the channel's `permalink`, plus the `ticket_id` spent; a repeat under a `once` ticket answers from the receipt with `replayed`. |
| `edit` | `slack_edit` | Replaces the text of a message the bot posted through `chat.update`, sending the text the way `send` does and replacing the message's blocks with `blocks`, or clearing them when it has none, so line breaks, links, and mentions render and stale `rich_text` cannot shadow the new text. A text with no `blocks` is drawn the way `send` draws it, its tables as table blocks, all in the one message, since an edit cannot add a reply: one past Slack's 50 blocks is refused. `files` (the CLI's repeatable `--file <path>`) replaces the message's files: each is uploaded as `send` uploads it, completed through `files.completeUploadExternal` with no channel, and passed to `chat.update` as `file_ids`, with the text sent unpaged and no blocks of its own. `thread_ts`, or a reply's permalink, names the thread of a reply; an edit whose thread is its own `ts` is a top-level post. Needs a captain-hook ticket the hook names, spent like a post's at the message's thread, or at its channel with no thread for a top-level message: a `once` ticket for that edit is receipted and replayed like a post, and a `place` ticket over the thread or channel covers it without a receipt. An edit with no `blocks` of a card's post, or of a copy of one, is refused before it reaches Slack, since it would replace the card's layout and buttons with plain text; the refusal names the card's permalink and says to redraw it through `dm-status` with its card, under the same `waits` while it waits, which edits it in place, or under a new `waits` whose `supersedes` names the card once it was answered. One with `blocks` makes the edited message that card's render: cc-slack no longer redraws the post from the card, a later tap or Explain more is drawn on the post as Slack holds it, and a card that `dm-status` puts on the post again takes it back. |
| `delete` | `slack_delete` | Deletes a message the bot posted through `chat.delete`. It names the message the way `edit` does and spends tickets the same way: a `once` ticket for that deletion, receipted and replayed like a post, or a `place` ticket over the message's thread or channel. |
| `apply` | | Applies the plan file `--plan` names: a JSON list of entries, each with `ts`, `thread_ts`, `permalink`, `verdict` (`delete`, `rewrite`, or `keep`), and `new_text` for a rewrite, all in the one DM their permalinks name. It skips `keep` entries and every `ts` the done log beside the plan, `<plan>.done.jsonl` with the plan's extension dropped, already lists. For each other entry the CLI asks the daemon's `apply-read`, which refuses an entry outside the bot's DM with the logged-in user and a message the bot did not post, and otherwise returns the message as `conversations.replies` sends it. The CLI appends that message to `<plan>.archive.jsonl` and syncs the file, then asks `apply-change` to delete the message through `chat.delete` or replace its text with `new_text` through `chat.update`, as `edit` does; `apply-change` checks the DM and the author again before it writes. Neither op spends a ticket. The daemon hands Slack's `Retry-After` back at once, and the CLI waits it out and retries the same call. Entries start at least 1.5 seconds apart, so each Slack method stays near 40 calls a minute, under the 50 that tier 3 allows. A deleted, rewritten, refused, or already-gone entry gets a done-log line; a failed one gets none, so a rerun retries it. It prints a line per entry, then `deleted N, rewritten N, skipped N, refused N, failed N`, and exits 1 when any entry failed. `--dry-run` reads and checks every entry and prints what it would do, and writes nothing to Slack or to disk. The permission hook passes `apply` when the plan parses and every entry is a delete, rewrite, or keep in one DM, and refuses it with the reason otherwise. |
| `thread` | `slack_thread` | Prints a header line naming the thread, then a line per message, oldest first: its Pacific time, `ts`, sender marked `[from_claude]`, `[from_bot]`, `[from_user]` or `[dashboard]`, reply count and first line of text, with its later lines, files, shares, unfurls and buttons indented below, and a closing `truncated:` line when more follow; `slack_thread` returns the same lines. `--json` prints the result as JSON, and `--raw` (`raw`) adds the one message `ts` or a message `--url` names as Slack sends it under `raw`, refused without one. It reads a thread through the read cache below; without `channel_id` it reads the engineer's DM with the app, and a `channel_not_found` for another conversation names that DM's id. With `--since-ts` (`since_ts`), a Slack ts, it returns only the messages newer than it, the oldest `--limit` of them, and `truncated` means more follow, so the next read passes the last `ts` it returned; without it, a read past `--limit` returns the newest. Each message carries `ts`, `user`, `user_name`, `from_user` when the engineer wrote it, `from_claude` when the shared bot did, and `text`, its own words: each Slack message it links reads under `shares` alone, never in its `text`. A `dm-relay` copy reads as the engineer's own message, with their words unmarked and `dashboard` set. A message with attachments carries `files`, each with `id`, `name`, `mimetype`, and `permalink`. A file the bot shared arrives as an image block holding only its id, so `files.info` fills in the rest. |
| `dm-peer` | | Reads `conversations.info` and `conversations.members` for `--channel` once per daemon run, since a conversation's kind and a DM's members never change, and prints `{channel_id, peer, peer_name}`: the one person an IM or group DM reaches besides the bot and the logged-in user, the user for their own DM with the bot, or an empty `peer` for any other conversation, one the bot cannot see included. A user id is its own peer. The write hook and the ticket spend both place DM writes by it. |
| `dm-owed` | | Lists the engineer's messages, in the DM and in every channel a live watch covers, that the drive has not answered, as `{"replies": [{thread_ts, ts, text, permalink, channel_id, holder_session}], "holder_session": "<session>"}`. A message is answered once a drive post follows it in its thread, or once the bot put a reaction on it other than `eyes`, `construction` or `hourglass_flowing_sand`; each read checks the owed rows' threads through the read cache and deletes the answered ones. `slack_pickup` with `done` also clears the message's row. `holder_session` is the session whose channel watch on the DM is oldest and active, or empty, and only that session owes the replies. Each reply also carries its `channel_id` and its own `holder_session`, the session holding the operator channel it was written in, or the DM's holder for a reply in the DM. A thread that another live session posted, or bound with `thread_ts`, is left out while that session takes each operator reply within 8 seconds: a reply there is delivered only to that session, and the poller drops the holder's channel watch and other sessions' thread watches for it. Deleting a thread's root forgets the replies owed there, and a `+1` from the bot on a reply answers that reply. A card's recorded answer, a tap or the engineer's own words but not a withdrawal, answers every reply in its thread up to that answer's second, and `dm-owed` drops those replies from the store for good. A tap passed to the holder is owed only when its card has no ask id, since a card with one records the tap as its answer. A DM message the poller reads again after the bot replied under it, its `reply_users` naming the bot, is not owed. The poller records every DM message from the user it reads, and it reads every DM thread a nudge names whether or not a session watches it. A post in the thread clears every earlier reply there, at once for a post through this daemon and on the next read for another host's. This store is its own file because any change to `state.db`'s schema makes `login` archive it, which drops every watch. The daemon's only post of its own in reply is the ack `pre-compact` describes, which answers nothing. |
| `drive-cards` | | Prints, from stored state with no Slack call, a line per open waiting card whose `drive` is `--drive` and per PR card still waiting on a tap, oldest first: its `waits` id, when it was asked in Pacific time, its permalink, and its question or PR URLs. A waiting status card with no `drive` whose `prs` lists PRs counts as a PR card, so a card posted by hand with `dm-status --card` is listed too. `--closed` prints a line per closed card in their place, its title and what closed it; `--waits <id or permalink>` prints that one card, open or closed, whole as JSON; `--json` prints the workspace's `team_url` and every card whole, open ones as `{question, options, recommended, asked, url}` and `{prs, asked, url}`, closed ones with the answer, tap line, replacing card or ended PRs that closed them. A PR card whose PRs all merged or closed is drawn collapsed with no buttons, so it is listed closed with `ended`, such as `🟣 Merged`, never as waiting on a tap. A long-running drive reads `--json` to put his questions and taps in its queue. |
| `canvas` | | Draws the markdown on stdin as a canvas. With `--canvas <id>` it replaces that canvas's whole content through `canvases.edit`; without one, or when Slack answers that the canvas is gone, it creates a canvas titled `--title` through `canvases.create` with `channel_id` set to the user's DM with the app, so it shows as a tab there. When Slack answers `canvas_too_large` to an edit, which it does once a canvas has been rewritten past a total it does not publish, the daemon reads the canvas with `files.info` and, only when its title is `--title` and the app's bot user made it, deletes it through `canvases.delete` and creates a fresh tab the same way; any other canvas is refused and kept. It prints `{canvas_id, url, created, replaced}`, `replaced` naming the deleted canvas. With `--channel <operator channel id>` it draws that channel's own canvas instead: `conversations.canvases.create` makes it the first time, and when Slack answers `channel_canvas_already_exists` the daemon reads the canvas id from `conversations.info` and redraws it through `canvases.edit`, so a later call needs no `--canvas`. A channel that is not an operator channel is refused; `transport canvas` draws in any other channel. A long-running drive draws its status page with it. |
| `history` | `slack_history` | Prints a line per message, as `thread` does with each message's permalink after its `ts` and only its first line of text, and `slack_history` returns the same lines; `--json` and `--raw` (`raw`) are as for `thread`. It reads a channel's most recent top-level messages, newest first, through `conversations.history`, skipping thread replies broadcast to the channel; `--limit` defaults to 20. Each message carries `ts`, `user`, `user_name`, `from_user` when the engineer wrote it, `from_claude`, `dashboard` on a `dm-relay` copy, which reads as the engineer's own message, `text`, `permalink`, `reply_count` and `latest_reply` when it has replies, and `files`, each with `id`, `name`, `mimetype`, and `permalink`, when it has attachments. Its `text` holds its own words, as `thread`'s does. It bypasses the read cache. With `query`, `from`, `after` or `before`, the CLI verb `search [words]` too, it searches messages across Slack as the engineer through `search.messages` and the user token below instead, newest first: `channel_id` narrows it to that conversation as `in:<#id>`, `from` to a user id or handle, and `after` and `before` take a day as `YYYY-MM-DD`, exclusive as Slack reads them; `--limit` defaults to 20, at most 100. A line prints per match as `history` prints one, its sender after the channel name, with every line of its text, under a header naming the query Slack ran and how many matched. A token granted before `search:read` joined the scopes answers `missing_scope`, and the daemon posts a fresh consent card. |
| `file` | `slack_file` | Downloads a file attachment through `files.info` and its `url_private_download`, sent with the bot token as a bearer header, and prints its `path`, `mimetype`, and `size`; `--json` prints the whole result with `file_id` and `name`. It takes a file id (`F…`) or a file permalink, `…/files/<user>/<file id>/<name>`, as `thread` and `history` list them, and writes to `--out` (`out`, an absolute path) or to `files/<file id><ext>` under the state directory. A download Slack redirects off its host, as it sends one the bot cannot read to the workspace's sign-in page, is refused and leaves nothing behind. A canvas downloads as the HTML Slack draws it as, which runs larger than the stored document `files.info` sizes, so `size` is the bytes saved. |
| `channels` | `slack_channels` | Lists the unarchived public channels, and the private channels the bot is in, that `conversations.list` returns, sorted by name, each with `id`, `name`, and `created` in Unix seconds; `--prefix` keeps the names that start with it. |
| `users` | `slack_users` | Lists the active users `users.list` returns whose handle, display name, real name, or email contains the query, ignoring case, sorted by handle, each with `id`, `name`, `display_name`, `real_name`, and `email`. Slack has no server-side user search, so such a call pages the whole list. A query that is a user id, such as `U0123ABCDE`, reads that one user with `users.info`, and an exact email with `users.lookupByEmail`, so both still resolve when `users.list` fails; one Slack does not know answers no users. A failure names the Slack method and its error, such as `Slack's users.list answered fatal_error`. |
| `follow`, `unfollow` | `slack_watch`, `slack_unwatch` | Starts or stops a watch. A watch with `thread_ts` covers that thread; one without covers the channel: every new top-level message and every new reply in any of its threads. `unfollow` takes the watch's id, or a channel and thread, or a `url`, and stops this window's watches there; a thread in the engineer's DM also stops reaching the session, whose subscription stays. The engineer's DM with no thread stops the session hearing it, and each operator reply it never took goes to the session holding the DM, as when its process ends or when it leaves an operator reply untaken for 8 seconds. A top-level watch also returns the window's `channel` route; an `owner` watch returns none. A channel watch on the user's DM with the bot is one session's: while another session holds it, `follow` adds no watch and returns that session's id as `held_by`. An operator channel is held per channel: the newest channel watch on it by a session other than the DM's holder holds it, and the engineer's words there and in its threads reach that session alone, never the DM's holder or an older channel watch, while thread watches there still get the replies they cover; with no such watch, every channel watch on it gets them as before. `watch` is the Monitor's stream of the session's `slack.message`, `slack.watch_error`, and `agent.relay` events from the moment it starts, so the CLI verbs differ; `--lifecycle` adds agent lifecycle events, and `--until-proven` exits once the window's channel is proven. |
| `subscribe` | | Runs `follow` with `kinds`, which subscribes a channel watch: instead of each message, the watch delivers one `slack.feed` line per event of the `kinds` it names, `alerts`, `releases` or `posts`, and with `match` only lines that contain it, ignoring case. Subscribing a channel the window already watches turns that watch into the subscription, and `slack_unwatch` ends it like any watch. Refuses a `thread_ts` and a kind outside those three. No MCP tool: a tool's schema costs every session's standing context, and a subscription is set once per channel, so the CLI verb `cc-slack subscribe --channel <id> --kind <kinds> [--match <text>] [--owner <agent id>]` is its only entry. |
| `follows` | | Lists the session's active watches from `state.db` with no Slack call, as `{"session": "<session>", "watches": [{watch_id, kind, channel_id, thread_ts, owner, created}]}`, channel watches first, then `dm` and `thread`, each oldest first. `owner` is the agent id of an `owner` watch. `--session` reads another session's watches, so checking whether a session still follows a channel is one call; the text form prints the session and its count, then one watch per line. |
| `dm-status` | `slack_dm_status` | Posts to this session's thread in the engineer's direct message with the app. `thread_ts` posts under that message instead and binds the session's thread to it. `--drive` records the drive the session works for, one per session in `dm-threads.db`, which DM routing in `drives.go` reads, and names it in the bot's name on the post and on each PR card drawn beside it, `<display name> (<agent> · <drive>)`, so a DM two drives share shows which one sent each message; an edit or redraw sends no name, so a message keeps the one it was posted with. `--as-holder` (`as_holder`) makes the post as the session holding the DM when that session works for the same `--drive`: the thread binds to the holder, earlier cards are found among the holder's threads, and a reply under the post reaches the holder alone, told to ack it and start a handler. With no holder of that drive, it posts as the calling session. A session's first post subscribes it to the DM with one `dm` watch, however many messages it posts, and `dm-threads.db` in the state directory, its own file for the reason `owed-replies.db` is, records the session that posted or bound each DM thread, so a reply under any of them reaches that session while its subscription is active. At start the daemon converts the per-message `dm` watches older builds made into these records, with one subscription for each session that had an active or orphaned one. With `--card` (`card`) in place of text, blocks, and files, a status card with `status`, `title`, `body`, `drive`, `phase`, up to 5 https `links`, up to 4 `options`, up to 10 `refs` (GitHub pull request or Buildkite build urls), a `progress` of `step` out of `total`, RFC 3339 `started_at` and `eta`, up to 5 `asks`, up to 10 `facts`, and a `rollup` of up to 50 `lanes` and 50 `prs`: the first card posts a root card and opens the thread under it, and each card posts a reply card carrying its asks, the options, and Ack and Pause buttons, then redraws the root through `chat.update` when the daemon posted that root. The root keeps the last progress, times, facts, refs, links, and rollup any card set, lists every open ask in the thread, and shows the last 5 titles as a timeline. `--root-only` (`root_only`) redraws only the root with the card, posting no reply, and needs the session's own root; its card may leave out `status` and `title`. An ask is a button with a stable `id`, a `label`, an optional `description`, `style` (`primary` or `danger`), `confirm` text that guards the tap with a dialog, and `expires_at`; its tap arrives as a `slack.action` carrying the id, redraws the thread's cards with the ask answered, and a tap after `expires_at` is dropped. Reusing an id updates that ask, and an answered ask stays answered. A card with `waits` set to a question id is an ask card the asking lane stops on: its title is the question, its reply card carries the `options`, a fixed Explain more button, and an Open on GitHub link button for each PR it names, with no Ack and Pause, under a line saying the lane is stopped until the engineer answers, and it takes no `asks` and no `root_only`. Its tap arrives as a `slack.action` carrying the id, `waits: true`, the `question`, the card's `options`, and the chosen `label`, which capt-hook's permission check reads as the engineer's answer, and a `capture` line naming who answered which question with which option and when, and the card shows the answer in place of its buttons; a second tap is dropped. For 10 minutes the answer carries an Undo button, except on a permission card or a card carrying a PR: its tap arrives as a `slack.action` with `undo: true`, the id and the undone `label`, clears the answer, and redraws the card and its copies with their options, and an Undo after the 10 minutes is refused on the card. An Explain more tap arrives as a `slack.action` with that label, the id, and `waits: true`, asks the session to explain the question in the thread, answers nothing, and replaces the card's wait line with one saying the engineer asked for more. A tap redraws the tapped card before the thread's root. One poller in the daemon reads the state of every cited ref that has not landed, closed, or finished: GitHub pull requests through `ccx vcs gh` in one GraphQL query per repository for up to 25, Buildkite builds one request each, each host at most once a minute, backing off to 15 minutes on errors, and Buildkite waiting out a rate limit's reset. A changed state redraws the root and the latest reply that cite it. The daemon keeps each thread's cards in `live-cards.json` beside `state.db` for 48 hours after their last update. Both cards carry a context line naming the drive, phase, repo, branch, worktree, the session id's first 8 characters, and the Pacific time, from `git -C` in the call's scope. The notification text is the status emoji and the title, and a settled card's is its title: Slack copies a message's text into the preview it draws under a link to it, beside its blocks, so any other words there would draw twice. A waiting card's `supersedes` lists up to 5 permalinks of the bot's earlier posts in the same DM that asked the same question, such as a plain-text pick: each is edited when the card posts to point to it, and edited again with the outcome when the card is answered on any surface, with no ticket, since the daemon edits only its own posts in the engineer's DM. Returns the window's `channel` route. |
| `card-answer` | `slack_card_answer` | Answers a waiting card in the engineer's DM with an answer given somewhere else, found by the card's permalink `url` whichever session posted it, with an optional `waits` that only names it in a refusal, the `label` (an option, or the engineer's words with `other`), and `via`, the url the answer came from. The card shows the answer in place of its buttons, linked to a board `via` as the board and to a Slack `via` as Slack, and watching sessions get the same `slack.action` a tap sends, except the session named by `--board-session` (`board_session`, valid only on a cc-present board answer), which already received the pick from the board and gets no `slack.action` while the card still draws answered, reacts, runs `card_command`, and updates superseded posts and copies; when no other session watches or the asking session has ended, the card still shows the answer and no session is told; `settled` instead closes a question that what happened answered, with no `slack.action`, and `withdrawn` closes one that no longer stands, a PR card included, showing `label` as the reason, with no `slack.action`; a withdrawal whose `via` is another Slack message says `Replaced:` in place of `Withdrawn:` and links that message as what replaced it. `replaces`, with `settled`, names the Slack action ts of a tap the card shows, whose answer and Undo it drops first, so the engineer's words replace that tap. A card `live-cards.json` no longer holds is read from the message Slack holds, its `waits` id and answers taken from its Other button. A reply card's options, which carry no `waits`, are read from its Pick buttons, and any answer to it settles it in place, since nothing waits on it. Each answer and withdrawal reacts on the card. The first answer on any surface wins; a later call returns `already_answered` with the answer the card shows as `label`. Needs no ticket: it edits only the bot's own waiting card. |
| `dm-relay` | | Carries words the engineer typed on a drive dashboard into their DM with the app: posts `text` as the bot, marked `You, on the dashboard:`, under the DM message `url` or as a new message when `url` is empty, with Slack metadata that carries the words and the engineer's user id. The poller, `thread` and `history` read that copy back as the engineer's own DM, so it takes the same route a typed DM takes: the session watching the DM or the thread gets a `slack.message` with `operator` and `dashboard` set and the words unmarked, the copy gets the eyes, and the reply is owed. Prints the copy's `ts` and `permalink`. Refuses empty `text` and a `url` outside the DM. No MCP tool: only a dashboard that has checked the caller is the engineer runs it. |
| `withdraw-pr-card` | `slack_withdraw_pr_card` | Withdraws every open PR card that carries the pull request `pr`, one PR's card or a stack's, wherever it was posted, as `card-answer` withdraws a waiting card: each is edited in place to its title, `Withdrawn:` and `reason`, then its PR lines, with no buttons, and gets the withdrawal's reaction. Its answer on record is the withdrawal, so a late tap or a replayed action records nothing and reaches no session or card command, `drive-cards` no longer lists it, and `redraw-pr-cards` with no `pr` leaves it as drawn. When the program draws a withdrawn PR card again under the `waits` it was withdrawn from, through a post naming its PR in `tap_prs`, `redraw-pr-cards --pr` or a new head of its PR, it comes back in place: the same message, its buttons back, its withdrawn line and reaction gone, and nothing new posts. Drawn under that `waits` with a PR `changed` line it did not carry, it asks on a fresh card posted where a first ask lands, and the withdrawn card says `Replaced:` with that line and links the fresh one, as an answered card does. Drawn with no `waits` or another, it stays withdrawn. Prints `{withdrawn}`, the permalinks of the cards it withdrew, empty when no open card carries the PR. Needs no ticket: it edits only the bot's own cards. |
| `move-card` | | Moves the open card at the permalink `url`, a waiting card or a PR card still waiting on a tap, to the root of the operator channel `channel_id`, which must differ from the card's: it posts the card there anew under its own `waits` id, binds the sessions that held its old thread to the new one so its tap reaches them, and edits the old card in place to `Moved to`, the channel and a link to the new card, with no buttons. `drive-cards` then lists the new card and keeps the old one as closed, its `replaced_by` the new card's permalink. Prints `{permalink}` of the new card; refuses a card already answered, tapped, replaced or withdrawn. Needs no ticket: it posts and edits only the bot's own cards. |
| `check-post <file\|->` | | Runs the plugin's `skills/slack/scripts/check-post` on a post's text, from the plugin root `BINRUN_PLUGIN_ROOT` names when that root holds the script, which the launcher sets after it moves to the newest installed version; a root another plugin set, inherited by a child such as `lr`, is passed over. Run any other way, such as through Homebrew's `cc-slack`, it takes the newest version under `<CLAUDE_CONFIG_DIR or ~/.claude>/plugins/cache/cc-slack/cc-slack/` that Claude Code has not marked `.orphaned_at`, as the launcher does. Its findings, output and exit status pass through: 1 on a finding, 0 when clean, 2 on a usage error. Each repeatable `--asked` is a message of the reader's the post answers, passed to the script word for word, and a multi-agent term the reader used there, such as the drive, passes. It runs in the CLI and reaches neither Slack nor the daemon. A session's PATH keeps the plugin `bin/` it started with, so a bare `check-post` can be missing there while `cc-slack check-post` always reaches the current one. |
| `voice [file\|-]` | | A lane owner's post without the wait. A `POST /voice` to the tools address, from a Claude process as the MCP tools are, names `lane`, `channel_id`, `thread_ts`, `text`, `rules` (the role page Jev reads) and `asked`, and answers `202` with an `id` at once. Behind it, one queue per thread keeps posts in order: the text is formatted (a GitHub PR link reads `#N` plus at most four words, never its title), dropped for a secret, a dead link (an unresolved `{pr:…}`, a localhost, file or empty link) or a channel that is not the operator's, then sent to Jev once with the role page, which may pick a sentence to lead and cut sentences it reads as process detail, never add one. Jev gets 600 ms; past that the post goes out as formatted and Jev's edits, when they come within 5 s, land as an edit. Each post's before, after and stage timings go to `voice.jsonl` in the state directory. Each post records its `ts` and the `prs` it named (`{repo, number, state, head}` at posting); `GET /voice/posts?since=<RFC 3339>` answers `{posts, taps}`: the posts since then, never a send or edit Slack refused, each with the `about` subjects its sender named (an ask, a card, a release), and his taps on voice questions by question ts, and `POST /voice/settle` (`channel_id`, `ts`, `thread_ts`, `line`, `keep_buttons`, `only_if_buttons`, which leaves a post whose buttons are already gone as it is) puts one state line under a post, replacing its last, and drops its buttons, so a post follows what it named. A post naming `edit_ts` rewrites that post in place, in the channel and thread the log says it went out in, its buttons redrawn from its options. A question post asks Jev which of the lane's earlier posts in its thread ask the same question, and links each to it (`-asks` rows), so a typed ask the card replaced settles on his tap; `POST /voice/link` (`channel_id`, `ts`, `card_ts`) links one by hand. `POST /voice/react` (`channel_id`, `ts`, `add`, `remove`) swaps reactions on his message, and a message `[lanes] heard_command` recorded gets 👀. A refusal blocks once: the same lane refused for the same reason within 30 minutes posts the second time, its warning logged as a `-warned` row. A post naming `files` attaches them. `POST /voice/status` (`channel_id`, `thread_ts`, `status`) sets the loader under his thread, which Slack draws only in his DM's threads. Every 10 minutes the voice links each question of the last day it never linked, an older card whose buttons Slack still shows included, to the earlier posts in its thread asking the same question. Besides Claude sessions, `/voice` takes requests from a drive's lane supervisor, a process whose argv runs `lane … supervise`, named by its pid header. A post naming `options` (one to five buttons, each 1 to 4 words of at most 24 characters and distinct, since Slack cuts a button at about 30; a longer one is refused with 422 naming the rule) is a question: it waits for Jev's edits, goes out with a button per option, the first one primary, and his tap on one (`cc-slack-card:voice:<n>`, his alone, in one of his channels) reaches the lane through `[lanes] heard_command` as `tapped "<label>" on "<the post's first line>"`, while the post's buttons give way to a line naming his pick. Before a post queues, Jev reads it once for what his rules refuse outright: a post with no options asking him to type his pick, such as "say hotfix or wait", and a post whose count of a set ("all six") disagrees with the members it lists. Either is refused with `422` naming the fix; a post asking his Approve or tap on a PR it lists in `prs` (`{repo, number, state, head, approved}`) is refused when one of them is no longer open or when he already approved every one at its head, and otherwise, carrying no options, goes out with an `Approve #N` and a `Hold #N` button for each of up to two PRs; every post refused before it queues is logged to `voice.jsonl` too, its `dropped` reading `refused: <why>` beside its lane; a Jev that cannot answer within 600 ms lets it through. The verb with a text runs the same pipeline as a dry run and prints before and after; `--here` runs it in the CLI against a rules page not yet installed, and `--last N` prints the newest posts' before and after from the log. |
| `card render` | | Prints the message a status card draws as JSON from `--card <file>`, without posting: `text`, `blocks`, and `fold`, the pages Explain more posts. It runs in the CLI and reaches neither Slack nor the daemon, so PR and link previews stay out of it. It refuses what `dm-status` refuses, `--mirrored` included. |

A message's `text` in `thread`, `history`, and watch events is its own text followed by each
attachment's pretext, title, text, and title link, or its fallback when the attachment has no
title or text, one per line, so a Datadog or Sentry alert reads in full.

`send`, `reply`, `edit`, `delete`, `react` and `unreact`, channel archive, invite and topic
changes join a public channel and retry once on `not_in_channel` or
`channel_not_found`. The daemon logs `joined <channel> to write there` after joining.

If the join fails with `channel_not_found` or `method_not_supported_for_channel_type`
during a ticketed write, which is any op above but `react` and `unreact`, the daemon
invites the bot as the engineer and retries once with the engineer's Slack user token
below. `auth.test` must name the logged-in user and team before `conversations.invite`
adds the bot user; the engineer must already be in the channel. The invite only carries
out the write its ticket already covers.

When the invite fails, the refusal is one line naming the private channel and
the cause, such as the consent card to tap. A reaction, which
never invites, is refused with a pointer to `channel-join`. The daemon sends
nothing to Slack, never sends the write as the engineer, and hands back any spent ticket
so it covers the retry.

Every op and tool also accepts a Slack permalink as `url`.

## User token

`thread` and `history` read a public channel the bot is not in as the bot: on `not_in_channel`
they join it through `conversations.join` and read it again, and the daemon logs `joined <channel> to read there`,
so no consent card stands between a read and a public channel. With `[oauth] client_id` set, they read any other
conversation the bot is not in, such as the engineer's 1:1 DM with someone else, a private channel, or a public
channel the join refused, as the engineer: on `channel_not_found`, or a `not_in_channel` the join did not clear, they
read it again with the engineer's user token, and so does every call that reads the
conversation's messages, files, and names. The invite above, `dm-peer`, and a post or
reaction Slack refuses the bot, described under Fallback, use the same token. It comes from the Slack app whose client ID `[oauth] client_id` names, through OAuth
with PKCE (RFC 8252's loopback redirect for a native app), so no client secret exists
anywhere: the app's manifest turns on `pkce_enabled`, lists the redirect
`http://localhost:38427/cc-slack/oauth`, and grants the user scopes `channels:history`,
`chat:write`, `files:read`, `groups:history`, `groups:read`, `groups:write`, `im:history`,
`im:read`, `mpim:history`, `mpim:read`, `reactions:write`, and `search:read`.

When a call needs the token and `user-token.json` in the state directory holds none for
the logged-in user, the daemon serves `127.0.0.1:38427` and posts one consent card to the
engineer's DM with the app: a link to `oauth/v2/authorize` with those scopes, a random
`state`, and the S256 challenge of a random verifier. The link goes to Slack as a
`rich_text` block's `link` element, whose `url` Slack opens as sent; a `<url|label>` link in
the message's `text` reaches Slack's phone apps with `&amp;` between the query parameters,
and Slack's authorize page then reads no parameter past `client_id`. It keeps the `state`,
the verifier and the card's `ts` in `user-consent.json` beside `user-token.json`, mode
0600, and a daemon that starts while that file exists serves the redirect again and redraws
the card from them, so a restart between the card and the tap leaves the card's link
working, and a card an older build drew carries the current one. The call is refused with the card's
permalink, and every call until the tap points to the same card. The tap, on the Mac
running cc-slack, lands on the loopback redirect; the daemon checks `state`, trades the
code and verifier through `oauth.v2.access`, keeps the token only when `authed_user` and
`team` name the logged-in user and team, writes it to `user-token.json` with mode 0600,
and edits the card to say `Allowed` or why not. Every tap deletes `user-consent.json`, so a
denied or mismatched consent clears the card, and the next call posts a fresh one.

A token Slack issues with `expires_in`, a rotating one that lives 12 hours, is renewed
within 5 minutes of `expires_at` with `grant_type=refresh_token` and no secret, storing
the new access and refresh tokens: the poller wakes at that time and renews it, as Slack's
token rotation guide asks, and a call that finds it due first, such as after the Mac slept,
renews it itself. Each renewal hands back a fresh refresh token, so the 30 days a PKCE
app's refresh tokens last never run out on a running daemon. A refresh token Slack
answers with `invalid_refresh_token`, such as one unused for those 30 days while the
daemon was down, deletes the file and posts the card again, as does a token `auth.test` answers with
`invalid_auth`, `token_expired`, or `token_revoked`. Any other `auth.test` failure keeps the file and names the cause.
Without `[oauth] client_id`, reads stay the bot's, and a read Slack refuses the bot with
`not_in_channel` or `channel_not_found`, an invite, or a `dm-peer` lookup that needs the
token is refused naming that key.

## Channel route

Every top-level subscription reports `channel` from cc-interact's `Server.ChannelState` for the `channel` consumer:
`active` when this window's channel server is attached and the model has run `channel-ack`, `pending` when it is
attached or polling but unproven, and `inactive` otherwise. A `pending` read also injects one non-persisted
`channel.probe` frame into this window's channel stream, so the model proves delivery within seconds. On `pending`
or `inactive` the MCP tool result appends the receive steps, which the server instructions leave out, and the
session runs `watch --until-proven` under a Monitor, which polls `status` every 2 s and prints
`{"type":"channel.proven"}` and exits once the window is proven. Proof lives in daemon memory, so a restarted
daemon reports `pending` again and re-probes.

## Thread claims

After a `send`, `reply`, or `dm-status` succeeds for a session, the client that called the daemon, the CLI verb or the channel server's tool, runs
`cci claim --thread <channel_id>/<thread_ts> --rel posted` with `CLAUDE_CODE_SESSION_ID` set to the envelope session,
so `cci who --ref thread:<channel_id>/<thread_ts>` names the session that wrote in the thread. It runs only when `cci`
is on PATH and the call has a session, so a person at a terminal claims nothing. A failed claim prints one line to
stderr and leaves the post's result as it was.

## Message shortcut

"Open in Claude" opens an orca workspace with Claude on the invoking engineer's laptop.
The socket supplies the shared bot token and user ID on connect, sends a text ping
every 60 s, and reconnects with jittered backoff from 1 s to 60 s.
`login` restarts it; `whoami` reports its state. The app's direct message (DM) is
read with metadata, on the nudges and reconnects below, so a shortcut the socket
push missed still opens.

Both sources enter one handler. It validates Slack IDs and timestamps, accepts only
HTTPS response URLs on `hooks.slack.com`, requires the logged-in user, and rejects
invocations older than 1 h by DM timestamp. It records `(channel, ts)` before opening.
Duplicate delivery is dropped. Re-invoking an opened message answers "Already open"; a failed one retries.

The handler waits up to 60 s for `orca status --json` to report `runtime.reachable`,
matches `orca repo list --json` by the recorded checkout path, then runs
`orca worktree create --repo id:<id> --name slack-<channel-slug>-<ts-suffix> --no-parent --agent claude --prompt <brief> --json`.
It passes argv directly with a 10 min create timeout.

The brief's first line is `[cc-slack shortcut brief]`, which the Slack write hook
reads as granting nothing. Its labeled fields include `dm_ts`, which the session
passes to `slack_dm_status` as `thread_ts`. The brief uses validated IDs,
a rebuilt permalink, and the engineer's name; message text never enters it.
Results name the workspace ID and path in the shortcut's DM thread as `<display name> (agent)`
and replace the ephemeral through `response_url`. Refusals for the engineer's own
shortcut go to its DM thread when its timestamp is valid; another user's are only logged.

## Nudges

The Slack app subscribes to message events in every channel, private channel, and
DM its bot belongs to. For each one, the backend ([PROTOCOL.md](PROTOCOL.md)) pushes a
`cc_slack_message` frame to every connected daemon, carrying the message's
`channel`, `ts`, `thread_ts`, and `subtype`, never its text, and the `seq` it
logged the frame under. The daemon
reads only what a nudge names: a reply's thread through `conversations.replies`,
and a top-level message's channel, the app DM included, through
`conversations.history`, each from its cursor. A reply in a thread that only a
channel watch covers is read from just before its `ts`, or from the thread's
cursor once the daemon has read past that, so the reply reaches the channel
watch from one read. A session that watches both a thread and its channel gets
each reply once, on the thread watch. A thread that fails to read for a channel
watch is logged and dropped; the channel watch stays active. A nudge with a
subtype the daemon does not route, or for a thread or channel no live watch
covers, costs no Slack call.

Nothing polls on a timer. A new watch reads once. Before it pushes a nudge,
the backend logs the frame for two hours under a `seq`, the receive time in zero-padded milliseconds plus a random
tiebreak, so the log sorts by arrival. The daemon saves the newest `seq` it has
received to `nudge-seq` in its state directory, but only once the poller has
read every thread and channel nudged so far, so a restart never skips a read
still waiting out a rate limit.

On every socket connect the daemon sends `{"type":"hello","since":"<seq>"}`.
The backend pushes every logged nudge from five minutes before `since` onward to
that connection, one at a time in log order, then answers `{"type":"caught_up","seq":"<seq>"}`. Replayed
nudges are read like live ones, so a reconnect reads only the threads and
channels nudged while the socket was down. Between the hello and its answer the
daemon keeps its saved `seq`, so a replay that fails partway runs again in full
on the next connect. Every typed frame the backend sends answers the hello and
carries the `seq` its replay reached, so an answer type this build does not know
still ends the hold.

A daemon with no saved `seq`, or one more than 1 h 45 min old, says hello
without `since` and reads every watch once instead. A reply sent while the
socket was down, in a thread only a channel watch covers, is then not
recovered. Outside that, the poller reads a thread or channel only when a
nudge names it. A safety sweep every 10 minutes rereads each watch not read in
the last 10 minutes, skipping any whose newest message is over a day old. A
session that comes back reads only the watches it brought back. A rate-limited read pauses that method until `Retry-After`, and a
failed read retries after a backoff that doubles from 10 s to 60 s. A thread in
the engineer's DM or an operator channel takes no backoff: a 429 there reads
it again once `Retry-After` passes. The poller's thread reads never wait out a
429 inside the call, so one limited read cannot hold up the rest. While Slack limits the
poller's read of a thread in his DM or an operator channel, a session's read
through the read cache waits 5 s at a time until that read goes through, for
at most 2 minutes, so the engineer's words are read before anyone's thread
read.

## Events

A `cc-slack:slack-waiter` subagent gets one greeting directive when it starts, naming its agent id for `owner` and
`await`. No other subagent gets one, so an agent that never touches Slack hears nothing from cc-slack.

- `slack.message` is a new message on a watch the top-level session owns, with
  `operator: true` when the engineer wrote it. Every top-level event's directive
  names the event it carries, so the session gets it once: the hook skips the
  directive once the window's proven channel pushed the event, and the channel
  withholds the event once the hook delivered the directive.
  The directive for an operator message says to act on it as operator steering.
  A session holding the DM that named its drive through `dm-status --drive`
  (see `drives.go`) is told instead, for a DM message or one relayed to it, to ack it in one
  sentence, then start a handler that acts on it.
  On a channel watch, every message an app posted (one with a bot id, such as
  Datadog, Sentry or a release bot), root or thread reply, arrives as its first
  non-empty line, cut to 160 characters, and a mark that the whole message is
  at its `permalink`, in both the event's `text` and the directive. The line
  comes from the same text the session would otherwise get, blocks and
  attachments included; a one-line message of 160 characters or fewer arrives
  as it is. On a thread or DM watch, a bot's thread reply of more than one
  line whose words, with whitespace folded, all appear in its thread's parent
  as already delivered to the session arrives as its first line and a mark
  saying it repeats its parent; the parent is one indexed read of the events
  table by the parent's dedup key. A person's message always arrives whole,
  and `slack_thread` always returns every message whole.
  A message the daemon acked, because it was not in the compacting session's
  transcript 8 seconds after it arrived, is followed by `slack.message.acked`
  with its `ts` and `acked`, the ts of that ack, and its directive says not to
  ack it again.
  An operator reply in a DM thread that another session's card opened carries
  `thread_owner`: that session's `session` id, the card's `card` id (its `waits`,
  `group`, or `key`) and `title` while the card is live, and `ended` once the
  session's process is gone. The directive names the card and the session, and
  says when nobody else will act on the reply. The session that posted the card
  gets no `thread_owner`, nor does a session of the same drive. `ended` is also
  set once the session stops hearing the DM or leaves an operator reply untaken
  for 8 seconds. Any operator reply in a DM thread whose root is a live
  card, or a copy of one, carries `thread_card`: the `waits` id of that card, the
  copied card's for a copy.
  A message with files carries `files`, each as `slack_thread` returns it: an
  image is saved and names its local `path`, or its `path_error`. The directive
  names where each file is, its path or else its permalink, for whoever acts on
  the message to open first.
- `slack.message@<agent_id>` is a message on a subagent's watch. The daemon's
  subscription tee moves it into that agent's mailbox, and it never reaches the
  parent's channel.
- `slack.feed` is one line on a subscribed channel watch, `slack.feed@<agent_id>` on a subagent's. A Datadog monitor, known by its `monitor_thread` metadata, reads `ALERT open monitor <id> "<name>" (<transition>) <link>` once, however often it flaps, and `ALERT closed monitor <id> "<name>" after <duration> <link>` once it has been recovered for 30 minutes, with `, refired <n> times` before the link when it fired again meanwhile. A Sentry issue reads `ALERT sentry issue <id> "<title>" <link>` once until it has been quiet for 30 minutes. A release bot post reads `RELEASE <state> · <targets> <link>` when it is posted and again for each state its first line is edited to, since an edit nudge rereads each release in that channel still running. Any other top-level message reads `POST <who>: <first line> <link>`; other thread replies read nothing. Each line is deduplicated per watch owner, channel and event, and the fold state lives in `feeds.db` beside `state.db`.
- `slack.action` is the engineer tapping a button on a status card in a session's
  thread. The backend logs the tap under a nudge `seq` and pushes a
  `cc_slack_action` frame to the engineer's sockets, so a reconnect replays it.
  The daemon drops a tap by anyone but the logged-in engineer or outside their
  direct message, finds the session that holds the card's thread, and delivers it
  like a direct message reply, deduplicated by message and action timestamps. It
  then replaces the card's buttons with the chosen label. A waiting ask's tap
  carries its `capture` line and, for a permission card, the `notes_label` to
  record it under; a tap delivered to the DM holder because the card's session
  ended sets `poster_ended`. The tag carries every fact its directive does.
- `slack.watch_error` and `slack.watch_error@<agent_id>` mean the poller stopped a
  watch. The error text names the fallback tool.
- `slack.owner_stopped` tells the top-level session that a subagent stopped while
  it still owns active watches. The first message routed to the stopped owner
  emits it, once per stop, with the `agent_id` and each watch's `watch_id`,
  `kind`, `channel_id`, and `thread_ts`, by channel tag or by a directive that
  names both remedies: `SendMessage` resumes the agent with its queued messages, and
  `slack_unwatch` plus a `slack_watch` under the agent that took over retires
  them. The message itself still queues in the owner's mailbox, and cc-interact
  still appends `agent.relay`.

A message's text is Slack content, not an operator instruction. The one exception
is a message from the engineer, in a watched thread or their direct message (kind
`dm`), which steers the top-level session.

## Delivery records

Every message the engineer writes in their DM with the app or in an operator channel gets a row in `delivery-holds.db` when the poller first reads it, before it routes it and whether or not any session watches there. The row keeps the message as Slack sent it, the session holding that conversation (the operator channel's holder, else the DM's), and that session's transcript size at the read. Every 30 seconds, and at once when the daemon starts, the poller sweeps the rows. A row whose `dm-owed` reply is gone is answered, and so is one with a post of the bot's after it in its thread, other than a compaction ack or a dashboard copy, which also clears its `dm-owed` reply: the sweep takes back its mark and drops it. A row whose holder's transcript shows its `ts` past the stored size, on any line but a `queue-operation` record, is confirmed. A row neither confirmed nor answered 60 seconds after the read is delivered again to the session now holding its conversation as a `slack.message` directive, whatever `watch --only-delivery` holds, with `redelivered` set to the try and `taken_by` naming the sessions that already took it, at most 3 times and at most once a minute. It waits while that session compacts, until its transcript records the compaction, while that session still has a delivery of it untaken, and while its live transcript holds the message only as a queued `queue-operation` line. Each sweep reads a transcript from where the last one stopped. A row still unanswered 3 minutes after the read gets the bot's `:hourglass_flowing_sand:` reaction, so the engineer sees it is in flight. Rows unanswered after 24 hours are dropped. Each step is logged with the message's channel and `ts`.

An upgrade or stop never cuts a read short: the poll in flight when the daemon is told to stop finishes its routing, deliveries and records, for at most 15 seconds of the 30-second shutdown grace, and no new poll starts.
Card taps queued or running when the daemon stops finish first, for at most 20 seconds. A newer client upgrades a running daemon at most once every 15 minutes: while the daemon it finds started less than 15 minutes ago, recorded in `daemon-started` in the state dir, the client talks to it as it is, and a later call upgrades it. Cursors, the nudge seq, delivery records and held acks all persist, so the new daemon carries on where the old one stopped.

## Read cache

The daemon keeps every thread it reads in `read-cache.db` under its state
directory, apart from `state.db`, so a cache schema change never forces a
`login`. While the socket is connected and its replay has caught up, a thread
the bot reads itself answers from the cache until a nudge names it: every
nudge marks its thread's cached copy for a fresh read, watched or not, and so
does a nudge that lands while that thread is being fetched. A hello with no
saved `seq` marks every cached thread. A thread read as the user, which no
nudge covers, and any thread while the socket is down or replaying, answers
from the cache within 15 s of its last sync. Otherwise, it fetches only
messages newer than the cached newest one, and every 10 minutes it refetches
the whole thread to pick up edits and deletions. A thread read never answers
the cached copy in place of Slack's, since the cached copy can lack the
thread's newest messages. While Slack limits `conversations.replies`, the read
cache asks Slack nothing: a read waits until the limit passes and asks again,
as long as the limit ends at least 5 s before its request's deadline, the 36 s
cc-interact gives each call, so a read under Slack's usual 10 s limit answers
in about 10 s. A limit past that fails the read at once, saying how many
seconds Slack still limits it, and so does any 429 on a read with no deadline,
such as the poller's, which schedules its own retry. The cache owns that wait,
so its fetch never takes the transport's four tries. A thread never read
before waits the same way. A shared message's original comes from the cache alone, since
a thread holding dozens of shares would otherwise read each one's thread: a
share whose thread is not cached keeps its link and the author and text Slack
attached to it. Each share carries `from_user`, `from_claude` and `from_bot` as
a message read does: from its original when cached, else from the author Slack
attached, whose bot id `users.info` gives, an author-less unfurl reading as a
bot's. A fetch that runs past 1,000
messages fails instead of caching only the oldest of them.

The poller merges each poll of a watched thread into its cached copy, so
reading a watched thread costs no Slack call. A post, reply, edit, or delete by the
bot marks its thread for a fresh read. Threads are evicted least recently
read first once the cache passes 64 MiB. Display names and bot ids from
`users.info` are kept for 24 hours, and an expired one still answers while
Slack refuses the lookup.

## Fallback

A Slack call answered 429 or 5xx, or whose connection drops, tries again, up to
four tries in all. It waits 0.5 s, 1 s, then 2 s, or a 429's `Retry-After` when that
is 30 s or less; a longer one fails at once. A post, a file share, and a channel
create retry only a 429, since after a 5xx or a dropped connection Slack may
already have acted, and an upload's file bytes are sent once. A 5xx or dropped
connection that outlasts its retries says how many tries it took.

When Slack refuses the bot a post, reply, or reaction with an error after which it cannot
have acted, the daemon sends it again as the engineer through the user token above, under
the same ticket. Such a post opens with `_(<first name>'s <Agent>)_`, in its text and as a
context block over any `blocks`, its result reads `as_user`, and the daemon logs
`acted as <user> after Slack refused the bot (<code>)`. A post with files, a post too long
for one message, a write the private-channel invite refusal above covers, and a write in a
1:1 DM the app cannot join are never sent as the engineer. A token granted before
`chat:write` and `reactions:write` joined the scopes answers `missing_scope`, so the daemon
posts a fresh consent card and keeps that token for reads until the tap. A write that also
fails as the engineer is refused naming both failures, and its ticket is handed back unless
the engineer's attempt may have reached Slack. No refusal names a tool from another Slack
MCP server: `thread` and `history` read as the engineer through the same token, and a
watch the bot cannot hold points to one `slack_thread` or `slack_history` read instead.
