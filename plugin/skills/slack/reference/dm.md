# Take steering in the user's DM

Messages the user (operator) types in the app DM, replies under this session's cards, and button taps steer this session like a prompt. Send status updates with `slack_dm_status(card)`, which posts at the DM root. Pass `thread_ts` only when the user wrote in a thread, using the `thread_ts` from their directive or channel tag when it differs from `ts`. Use plain `text` only for short conversational answers.

A DM message or button tap needing no response gets a `+1` reaction and no reply. Reply in the thread only with new information for the user: a condition, correction, time or release number, answer, or consequence.

Call `slack_dm_status(card)` to post an update in the user's DM with the
app. A card or update lands as its own message at the DM root, unless the
user wrote in a thread: pass the `thread_ts` their directive or channel tag
names when it differs from the message's `ts`. It returns `{channel_id, thread_ts, ts}`,
and `thread_ts` is that message's own timestamp. Receive the user's replies
in that message's thread, and taps on it, as directives through the same
receive protocol, deduplicate them, and post status back with
`slack_dm_status`. A message the user types at the DM root reaches this
session when it is the only one live; with several live, cc-slack answers
with a link to each session's newest message.

A session holds the DM by calling `slack_watch` with the DM's channel id and no
`thread_ts`. Every reply the user writes in a DM thread then reaches it as well
as any session watching that thread, and a message at the DM root goes to it
without the session list. The exception is the thread of a status card or
`slack_dm_status` update another live session posted: a reply there reaches only
that session, the holder neither sees nor owes it, and any other session's watch
on the thread stays quiet. A session that names its drive with
`cc-slack dm-status --drive`, as `drive say` does, keeps the replies under its
posts even where a holder of that drive posted too. Once the posting session
ends, stops hearing the DM by `cc-slack unfollow --channel <DM>` with no thread,
or leaves a reply of the user's untaken for 8 seconds, as a session idle at its
prompt with no cc-slack channel does, the holder has that thread back, and each
reply of the user's the session never took goes to the holder at once. The
session has the thread again once it takes what it was sent. Other bots'
messages stay out of it.

`cc-slack dm-status --drive <drive> --as-holder` posts as the holder instead of
the calling session when the holder works for that drive, so the replies under
that post reach the holder alone. With no holder of that drive it posts as the
calling session. Either way the post answers none of the user's messages above
it.

The user's words in a channel steer only when they wrote them to the bot, and
Jev judges which. For each message the user writes in a watched channel,
cc-slack asks Jev one yes/no question, whether the user wrote it to their
agents, sending the message with its mentions named, whether it is a thread
reply or a new top-level message, up to nine messages before it with who
wrote each (the user, a teammate, this machine's agents posting as the bot, a
teammate's agents, an app), and two rules: a message naming @bot, or a
question or request answering a post of the user's agents, is written to the
agents; the user's replies, jokes, praise and plans for a teammate are talk
between people, even in a thread the bot posted in. A message Jev puts at 0.7 or above carries `operator: true` and
follows the holder. While a session holds the DM, one written in a channel
another session watches whole reaches the holder on its DM watch, with
`relayed` set, and never the watching session. A session watching one thread
still gets them in that thread, and then the holder does not. A message Jev
puts at 0.3 or below is Slack content, like a teammate's message: it reaches
the sessions watching that channel or thread without `operator`, and never the
holder. One Jev puts between the two, or cannot answer, reaches the holder the
same way with `unclear: true` and no `operator`, telling it to read the thread
and act only if the words are to it.
Only one session holds the DM: a second `cc-slack follow` on it adds no watch and
returns the holder's session id as `held_by`. `cc-slack dm-owed` prints each reply
in the DM or an operator channel that no post has answered yet, leaving out another
live session's card threads, from stored state with no Slack call, including replies
written while no session held their channel, and the session that owes them as
`holder_session`. A post a session makes in a thread of the DM or an operator
channel, through `dm-status`, `reply`, `send`, `slack_dm_status` or `slack_reply`,
answers every reply above it in that thread; a post at the root answers none, and
so does a `dm-status --as-holder` post, an ack or report made on the holder's
behalf, so the reply stays owed until the session answering it posts. The daemon
posts nothing of its own in reply, so the session holding the DM acknowledges each
reply itself. A message or card tap in the DM or an operator channel that needs
nothing back gets a `+1` reaction on it and no reply, which also clears it from
`dm-owed`. Reply in the thread only with what the user does not have: a
condition, a correction, a time or release number, an answer, or a consequence.

`cc-slack operator-channel <name>` creates a private channel as the user,
through the user token, with the bot in it, and prints its id; `cc-slack whoami`
lists each one as `operator_channels`. An operator channel works as the DM does:
`cc-slack dm-status --channel <id>` posts cards and status there, the user's
messages there are orders and owed until answered, and a session holds the
channel with `slack_watch` on its id and no `thread_ts`. Each operator channel has its own
holder: the newest such watch by a session other than the DM's holder, so a
project's session hears the user there and the DM's holder does not; with no such
watch the DM's holder, or whoever else watches it, hears it as before.
`cc-slack dm-owed` names each reply's `channel_id` and the `holder_session` that
owes it, and `dm-status --as-holder --channel <id>` posts as that channel's holder.
`cc-slack operator-channel <new-name> --rename <id> [--purpose <text>]` renames one as
the user and sets its description, renaming nothing when `<new-name>` is its name, and
`cc-slack canvas --channel <id> --title <t>` draws the channel's own canvas from
the markdown on stdin, creating it the first time and redrawing it after.

Pass `thread_ts` only for a short conversational answer in the thread the
user replied in. An edit or delete of the agent's own message in this DM
needs no second ask.

`slack_dm_status` and CLI `dm-status` posts to the user's own DM are
unprotected. This exception does not extend to `slack_send`, `slack_reply`,
or MCP sends, even to that DM. DM directives steer work. The user's DM
message that orders a post approves that one post in the place it names, as
typed words do, and draws no card; the hook's card is for a post nobody
ordered.
