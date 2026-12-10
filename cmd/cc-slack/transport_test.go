package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

func transportFixture(t *testing.T, subscriber bool) *fixture {
	t.Helper()
	f := newFixture(t)
	f.app.transport = openTestTransport(t)
	f.poller.transport = f.app.transport
	f.id.Config.Transport.Subscriber = subscriber
	if err := saveIdentity(f.ctx, f.plane.st.DB(), f.id); err != nil {
		t.Fatal(err)
	}
	return f
}

func pushFixture(t *testing.T, f *fixture, name string) {
	t.Helper()
	frame := strings.ReplaceAll(string(protocolFixture(t, name)), "U0123ABCDE", testUser)
	if err := f.app.socket.onFrame(f.ctx, f.id, []byte(frame)); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

type transportClient struct {
	conn net.Conn
	in   *bufio.Reader
}

func dialTransport(t *testing.T, f *fixture, req transportRequest) *transportClient {
	t.Helper()
	client, server := net.Pipe()
	go f.app.transportConn(f.ctx, server)
	t.Cleanup(func() { _ = client.Close() })
	line, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.Write(append(line, '\n')); err != nil {
		t.Fatal(err)
	}
	return &transportClient{conn: client, in: bufio.NewReader(client)}
}

func (c *transportClient) read(t *testing.T, into any) {
	t.Helper()
	line, err := c.in.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(line, into); err != nil {
		t.Fatalf("%s: %v", line, err)
	}
}

func (c *transportClient) ack(t *testing.T, id string) {
	t.Helper()
	if _, err := c.conn.Write([]byte(`{"ack":"` + id + `"}` + "\n")); err != nil {
		t.Fatal(err)
	}
}

func waitUnacked(t *testing.T, f *fixture, n int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		rows, _, err := f.app.transport.unacked(f.ctx, 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d events unacked, want %d", len(rows), n)
		}
		runtime.Gosched()
	}
}

func subscribed(t *testing.T, f *fixture) *transportClient {
	t.Helper()
	c := dialTransport(t, f, transportRequest{Op: "subscribe"})
	var hello transportReply
	c.read(t, &hello)
	if !hello.OK {
		t.Fatalf("subscribe answered %+v", hello)
	}
	return c
}

func TestTransportHandsEveryTapEditDeleteAndReactionOfTheOperatorsToTheSubscriberUntilAcked(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	for _, name := range []string{"tap.json", "tap_wrote.json", "message_changed_own.json", "message_deleted_own.json", "reaction.json"} {
		pushFixture(t, f, name)
	}
	want := []transportEvent{
		{ID: "tap:C0123ABCDE/1800000002.123456/lane:answer:dec-7:1", Kind: "tap", User: testUser, Channel: "C0123ABCDE", TS: "1800000000.000300", ThreadTS: "1800000000.000100", ActionID: "lane:answer:dec-7:1", Value: "Merge", ActionTS: "1800000002.123456"},
		{ID: "tap:C0123ABCDE/1800000002.123000/lane:wrote:dec-7", Kind: "tap", User: testUser, Channel: "C0123ABCDE", TS: "1800000000.000300", ThreadTS: "1800000000.000100", ActionID: "lane:wrote:dec-7", Value: `{"id":"dec-7","label":"Merge after the freeze","q":"Merge #41 now?","o":["Hold","Merge"]}`, ActionTS: "1800000002.123000"},
		{ID: "edit:C0123ABCDE/1800000000.000200/1800000004.000100", Kind: "edit", User: testUser, Channel: "C0123ABCDE", TS: "1800000000.000200", ThreadTS: "1800000000.000100", Text: "ship it today", Previous: "ship it"},
		{ID: "delete:C0123ABCDE/1800000000.000200", Kind: "delete", User: testUser, Channel: "C0123ABCDE", TS: "1800000000.000200", ThreadTS: "1800000000.000100", Previous: "ship it"},
		{ID: "reaction:C0123ABCDE/1800000000.000200/thumbsup/+/1800000003.000100", Kind: "reaction", User: testUser, Channel: "C0123ABCDE", TS: "1800000000.000200", Reaction: "thumbsup", Added: true},
	}
	first := subscribed(t, f)
	for i, w := range want {
		var got transportEvent
		first.read(t, &got)
		w.Link = f.id.permalink(w.Channel, w.TS, w.ThreadTS)
		if got != w {
			t.Fatalf("event %d = %+v, want %+v", i, got, w)
		}
		if i < 2 {
			first.ack(t, got.ID)
		}
	}
	waitUnacked(t, f, 3)
	second := subscribed(t, f)
	var resent transportEvent
	second.read(t, &resent)
	if resent.ID != want[2].ID {
		t.Fatalf("a new subscriber got %s first, want the first unacked event %s", resent.ID, want[2].ID)
	}
	if _, err := first.in.ReadBytes('\n'); err == nil {
		t.Fatal("the replaced subscriber's connection stayed open")
	}
	pushFixture(t, f, "tap.json")
	rows, _, err := f.app.transport.unacked(f.ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatalf("after a replayed tap that was already acked, %d events wait, want 3", len(rows))
	}
}

func TestATransportTapIsKeptButPutsNoReactionOnItsCardAndNorDoesItsUndo(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	pushFixture(t, f, "tap.json")
	f.app.poller.taps.busy.Wait()
	if got := f.slack.reactedTo("1800000000.000300"); len(got) != 0 {
		t.Fatalf("reactions on the tapped card = %q, want none: the subscriber reacts with the react op", got)
	}
	undo := `{"event_type":"cc_slack_tap","event_payload":{"user":"` + testUser + `","channel":"C0123ABCDE","message_ts":"1800000000.000300","thread_ts":"1800000000.000100","action_id":"lane:dec-7:undo","value":"Undo","action_ts":"1800000003.000000","seq":"001800000003000-b1c2d4"}}`
	if err := f.app.socket.onFrame(f.ctx, f.id, []byte(undo)); err != nil {
		t.Fatal(err)
	}
	f.app.poller.taps.busy.Wait()
	if got := f.slack.reactedTo("1800000000.000300"); len(got) != 0 {
		t.Fatalf("reactions after the undo = %q, want none", got)
	}
	if _, bodies, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(bodies) != 2 || !strings.Contains(bodies[0], `"kind":"tap"`) || !strings.Contains(bodies[1], "lane:dec-7:undo") {
		t.Fatalf("kept %v (%v), want the tap and its undo handed to the subscriber", bodies, err)
	}
}

func TestTransportKeepsATeammatesMessageButNoneOfTheirTapsOrReactionsAndNothingWithTheSwitchOff(t *testing.T) {
	t.Parallel()
	on := transportFixture(t, true)
	if err := on.app.transport.keep(on.ctx, on.id, reactionEvent(on.id, reactionPush{User: "UOTHER", Reaction: "eyes", Channel: "C1", TS: "1.0", Added: true})); err != nil {
		t.Fatal(err)
	}
	teammate := heardEvent(on.id, "C1", "", slack.Message{Msg: slack.Msg{User: "UOTHER", Timestamp: "2.0", Text: "is it back?"}})
	if err := on.app.transport.keep(on.ctx, on.id, teammate); err != nil {
		t.Fatal(err)
	}
	if rows, bodies, err := on.app.transport.unacked(on.ctx, 0); err != nil || len(rows) != 1 || !strings.Contains(bodies[0], `"user":"UOTHER"`) {
		t.Fatalf("a teammate's message kept as %v (%v), want it alone", bodies, err)
	}
	if err := on.app.transport.ack(on.ctx, teammate.ID); err != nil {
		t.Fatal(err)
	}
	off := transportFixture(t, false)
	pushFixture(t, off, "tap.json")
	for _, f := range []*fixture{on, off} {
		if rows, _, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(rows) != 0 {
			t.Fatalf("kept %d events (%v), want none", len(rows), err)
		}
	}
	var refused transportReply
	dialTransport(t, off, transportRequest{Op: "subscribe"}).read(t, &refused)
	if refused.OK || !strings.Contains(refused.Error, "subscriber is off") {
		t.Fatalf("subscribe with the switch off answered %+v", refused)
	}
}

func TestTransportHearsNoChannelItPostedInWithAKeyUntilHearNamesIt(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	path := filepath.Join(t.TempDir(), "transport.db")
	reopen := func() {
		if err := f.app.transport.Close(); err != nil {
			t.Fatal(err)
		}
		tr, err := openTransport(f.ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		f.app.transport, f.poller.transport = tr, tr
	}
	reopen()
	var sent transportReply
	dialTransport(t, f, transportRequest{Op: "send", Channel: "C0LANE", Text: "Prior art is read", Key: "post-1"}).read(t, &sent)
	if !sent.OK {
		t.Fatalf("send answered %+v", sent)
	}
	reopen()

	reply := "Is there newer prior art?"
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{BotID: "B0BOT", Timestamp: "1800000010.000100", Text: "Prior art is read"}})
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000010.000200", ThreadTimestamp: "1800000010.000100", Text: reply}})
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000011.000100", Text: "what about consensus?"}})
	f.slack.fail(methodReplies, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	for _, name := range []string{"message_own_channel_reply.json", "message_channel.json", "message_own_other_channel.json"} {
		pushFixture(t, f, name)
	}
	f.tick()
	if got := f.app.transport.heard(f.id); len(got) != 0 {
		t.Fatalf("after a keyed send and a restart the transport hears %v, want none: only hear names channels", got)
	}
	if rows, bodies, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(rows) != 0 {
		t.Fatalf("kept %v (%v), want nothing from a channel the transport only posted in", bodies, err)
	}
	var named transportReply
	dialTransport(t, f, transportRequest{Op: "hear", Owner: os.Getpid(), Channels: []string{"C0LANE"}}).read(t, &named)
	if !named.OK {
		t.Fatalf("hear answered %+v", named)
	}
	reopen()
	for _, name := range []string{"message_own_channel_reply.json", "message_channel.json", "message_own_other_channel.json"} {
		pushFixture(t, f, name)
	}
	f.tick()

	want := []transportEvent{
		{ID: "message:C0LANE/1800000010.000200", Kind: "message", User: testUser, Channel: "C0LANE", TS: "1800000010.000200", ThreadTS: "1800000010.000100", Text: reply},
		{ID: "message:C0LANE/1800000011.000100", Kind: "message", User: testUser, Channel: "C0LANE", TS: "1800000011.000100", Text: "what about consensus?"},
	}
	c := subscribed(t, f)
	if err := c.conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	for i, w := range want {
		var got transportEvent
		c.read(t, &got)
		w.Link = f.id.permalink(w.Channel, w.TS, w.ThreadTS)
		if got != w {
			t.Fatalf("event %d = %+v, want %+v", i, got, w)
		}
	}
	if rows, bodies, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(rows) != len(want) {
		t.Fatalf("kept %v (%v), want only the operator's two messages in the channel hear named", bodies, err)
	}
	if owed, err := f.app.owed.list(f.ctx); err != nil || len(owed) != 0 {
		t.Fatalf("owed replies %+v (%v), want none: the subscriber answers in its own channels", owed, err)
	}
}

const transportButtons = `{"type":"actions","block_id":"dec-7","elements":[{"type":"button","action_id":"lane:answer:dec-7:1","text":{"type":"plain_text","text":"Merge"},"value":"Merge"}]}`

func TestTransportDryRunReturnsTheFinalBlocksSenderAndTargetAndPostsNothing(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	req := transportRequest{Op: "reply", Channel: "C0LANE", ThreadTS: "1800000000.000100", Text: "Merge #41?", Blocks: []json.RawMessage{json.RawMessage(transportButtons)}, Sender: "claude · durable-agents", DryRun: true}
	var got transportReply
	dialTransport(t, f, req).read(t, &got)
	if !got.OK || !got.DryRun || got.Channel != "C0LANE" || got.ThreadTS != req.ThreadTS || got.Sender != req.Sender || got.Text != req.Text {
		t.Fatalf("dry run answered %+v", got)
	}
	if !strings.Contains(string(got.Blocks), `"action_id":"lane:answer:dec-7:1"`) {
		t.Fatalf("dry run blocks %s lost the caller's action id", got.Blocks)
	}
	if len(f.slack.posts) != 0 || len(f.slack.edits) != 0 {
		t.Fatalf("a dry run wrote to Slack: %d posts, %d edits", len(f.slack.posts), len(f.slack.edits))
	}
}

func TestTransportSendPostsUnderItsSenderLabelOncePerKey(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	req := transportRequest{Op: "send", Channel: "C0LANE", Text: "Merge #41?", Blocks: []json.RawMessage{json.RawMessage(transportButtons)}, Sender: "claude · durable-agents", Key: "post-12"}
	var first, again transportReply
	dialTransport(t, f, req).read(t, &first)
	dialTransport(t, f, req).read(t, &again)
	if !first.OK || first.Replayed || !again.OK || !again.Replayed || again.TS != first.TS || again.Channel != first.Channel {
		t.Fatalf("first send %+v, resend %+v; want one post and its ts again", first, again)
	}
	if len(f.slack.posts) != 1 {
		t.Fatalf("%d posts, want 1", len(f.slack.posts))
	}
	if p := f.slack.posts[0]; p.username != req.Sender || !strings.Contains(p.blocks, "lane:answer:dec-7:1") {
		t.Fatalf("posted as %q with blocks %s", p.username, p.blocks)
	}
}

func nudgedEvent(t *testing.T, name string) transportEvent {
	t.Helper()
	var push socketPush
	var n messageNudge
	if err := json.Unmarshal(protocolFixture(t, name), &push); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(push.EventPayload, &n); err != nil {
		t.Fatal(err)
	}
	e, ok := nudgeEvent(identity{TeamURL: "https://acme.slack.com/"}, n)
	if !ok {
		t.Fatalf("%s made no event", name)
	}
	return e
}

func TestTransportEventsEncodeAsTheSubscriberReadsThem(t *testing.T) {
	t.Parallel()
	const user, dm, channel = "U0123ABCDE", "D0123ABCDE", "C0123ABCDE"
	id := identity{TeamURL: "https://acme.slack.com/"}
	events := []transportEvent{
		heardEvent(id, dm, "1800000000.000100", slack.Message{Msg: slack.Msg{User: user, Timestamp: "1800000000.000200", Text: "ship it"}}),
		heardEvent(id, dm, "", slack.Message{Msg: slack.Msg{User: user, Timestamp: "1800000001.000100", SubType: "file_share"}}),
		tapEvent(id, cardActionPush{User: user, Channel: channel, MessageTS: "1800000000.000300", ThreadTS: "1800000000.000100", ActionID: "ccu:dec-7:1", Value: "Merge", ActionTS: "1800000002.123456"}),
		tapEvent(id, cardActionPush{User: user, Channel: channel, MessageTS: "1800000000.000300", ThreadTS: "1800000000.000300", ActionID: "ccu:dec-7:undo", ActionTS: "1800000002.200000"}),
		tapEvent(id, cardActionPush{User: user, Channel: channel, MessageTS: "1800000000.000300", ActionID: "ccu:wrote:dec-7", Value: `{"id":"dec-7","label":"Merge after the freeze"}`, ActionTS: "1800000002.300000"}),
		nudgedEvent(t, "message_changed_own.json"),
		nudgedEvent(t, "message_deleted_own.json"),
		reactionEvent(id, reactionPush{User: user, Reaction: "thumbsup", Channel: channel, TS: "1800000000.000200", Added: true, EventTS: "1800000003.000100"}),
		reactionEvent(id, reactionPush{User: user, Reaction: "thumbsup", Channel: channel, TS: "1800000000.000200", EventTS: "1800000003.000200"}),
	}
	want, err := os.ReadFile(filepath.Join("testdata", "transport", "events.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatal(err)
		}
		got = append(append(got, line...), '\n')
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("the subscriber's fixture is\n%s\nthe daemon writes\n%s", want, got)
	}
}

func TestTransportAddressesAMessageByItsPermalinkAndKeepsALocalPictureInADryRun(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	url := f.id.permalink("C0LANE", "1800000000.000300", "1800000000.000100")
	for _, req := range []transportRequest{{Op: "react", URL: url, Reaction: "eyes"}, {Op: "delete", URL: url}} {
		var got transportReply
		dialTransport(t, f, req).read(t, &got)
		if !got.OK || got.Channel != "C0LANE" || got.TS != "1800000000.000300" || got.ThreadTS != "1800000000.000100" {
			t.Fatalf("%s by url answered %+v", req.Op, got)
		}
	}
	if len(f.slack.reactions) != 1 || len(f.slack.deletes) != 1 {
		t.Fatalf("%d reactions and %d deletes, want one each", len(f.slack.reactions), len(f.slack.deletes))
	}
	picture := json.RawMessage(`{"type":"image","image_url":"/pictures/5f2c.png","alt_text":"Where a claim goes"}`)
	var got transportReply
	dialTransport(t, f, transportRequest{Op: "reply", URL: url, Text: "How a claim flows.", Blocks: []json.RawMessage{picture}, DryRun: true}).read(t, &got)
	if !got.OK || !strings.Contains(string(got.Blocks), `"image_url":"/pictures/5f2c.png"`) || got.ThreadTS != "1800000000.000100" {
		t.Fatalf("a dry run with a local picture answered %+v", got)
	}
}

func TestTransportReplyBroadcastsToChannelWhenRequestedAndRefusesWithoutAThread(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	url := f.id.permalink("C0LANE", "1800000000.000300", "1800000000.000100")
	var got transportReply
	dialTransport(t, f, transportRequest{Op: "reply", URL: url, Text: "Still waiting", Broadcast: true}).read(t, &got)
	if !got.OK || !got.Broadcast || got.ThreadTS != "1800000000.000100" {
		t.Fatalf("broadcast reply answered %+v", got)
	}
	var plain transportReply
	dialTransport(t, f, transportRequest{Op: "reply", URL: url, Text: "Quiet follow-up"}).read(t, &plain)
	if !plain.OK || plain.Broadcast {
		t.Fatalf("plain reply answered %+v", plain)
	}
	if posts := f.slack.sent(); len(posts) != 2 || !posts[0].broadcast || posts[0].threadTS != "1800000000.000100" || posts[1].broadcast {
		t.Fatalf("posts = %+v, want only the first reply broadcast in the thread", posts)
	}
	var dry transportReply
	dialTransport(t, f, transportRequest{Op: "reply", URL: url, Text: "Dry broadcast", Broadcast: true, DryRun: true}).read(t, &dry)
	if !dry.OK || !dry.DryRun || !dry.Broadcast || len(f.slack.sent()) != 2 {
		t.Fatalf("dry broadcast answered %+v with %d posts", dry, len(f.slack.sent()))
	}
	var refused transportReply
	dialTransport(t, f, transportRequest{Op: "send", Channel: "C0LANE", Text: "Top level", Broadcast: true}).read(t, &refused)
	if refused.OK || !strings.Contains(refused.Error, "broadcast needs thread_ts") {
		t.Fatalf("broadcast without thread answered %+v", refused)
	}
	if replyCmd, _, err := transportCmd().Find([]string{"reply"}); err != nil || replyCmd.Flags().Lookup("broadcast") == nil {
		t.Fatalf("transport reply missing --broadcast flag: err=%v", err)
	}
}

func TestTransportChannelCreateCreatesInvitesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	other1 := slack.Channel{}
	other1.ID, other1.Name = "C0OTHER1", "general"
	other2 := slack.Channel{}
	other2.ID, other2.Name = "C0OTHER2", "random"
	f.slack.list(other1, other2)

	var first transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-alerts", Users: []string{"U0FIRST", "U0SECOND"}}).read(t, &first)
	if !first.OK || first.Private || first.Channel != "CNEW1" || first.Name != "ccu-alerts" || first.Permalink != "https://acme.slack.com/archives/CNEW1" {
		t.Fatalf("first channel-create answered %+v", first)
	}
	created, _, invites, _ := f.slack.channelChanges()
	if !slices.Equal(created, []string{"ccu-alerts"}) || len(f.slack.createdPrivate()) != 0 || !slices.Equal(invites["CNEW1"], []string{"U0FIRST", "U0SECOND"}) {
		t.Fatalf("created=%v private=%v invites=%v, want public ccu-alerts with both users invited", created, f.slack.createdPrivate(), invites)
	}

	f.slack.fail("conversations.invite", slack.SlackErrorResponse{Err: "already_in_channel"})
	var again transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-alerts", Users: []string{"U0FIRST", "U0THIRD"}}).read(t, &again)
	if !again.OK || again.Private || again.Channel != first.Channel || again.Name != "ccu-alerts" || again.Permalink != first.Permalink {
		t.Fatalf("idempotent channel-create answered %+v, want existing %+v", again, first)
	}
	created, _, invites, _ = f.slack.channelChanges()
	if !slices.Equal(created, []string{"ccu-alerts"}) || !slices.Equal(invites["CNEW1"], []string{"U0FIRST", "U0SECOND", "U0THIRD"}) {
		t.Fatalf("after idempotent create, created=%v invites=%v", created, invites)
	}

	var dry transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-dry", Users: []string{"U0FIRST"}, DryRun: true}).read(t, &dry)
	if !dry.OK || !dry.DryRun || dry.Name != "ccu-dry" || dry.Channel != "" {
		t.Fatalf("dry channel-create answered %+v", dry)
	}
	if created, _, _, _ = f.slack.channelChanges(); len(created) != 1 {
		t.Fatalf("dry run created %v, want still 1 channel", created)
	}

	var refused transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Users: []string{"U0FIRST"}}).read(t, &refused)
	if refused.OK || !strings.Contains(refused.Error, "channel-create needs name") {
		t.Fatalf("channel-create without name answered %+v", refused)
	}

	createCmd, _, err := transportCmd().Find([]string{"channel-create"})
	if err != nil {
		t.Fatalf("transport missing channel-create: %v", err)
	}
	if err := createCmd.ParseFlags([]string{"--name", "ccu-alerts", "--private", "--user", "U0FIRST", "--user", "U0SECOND"}); err != nil {
		t.Fatalf("parse channel-create flags: %v", err)
	}
}

func TestTransportChannelCreatePrivateCreatesInvitesAndIsIdempotent(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	other1 := slack.Channel{}
	other1.ID, other1.Name = "C0OTHER1", "general"
	other2 := slack.Channel{}
	other2.ID, other2.Name = "C0OTHER2", "random"
	existing := slack.Channel{}
	existing.ID, existing.Name, existing.IsPrivate = "G0PRIV1", "ccu-existing-private", true
	f.slack.list(other1, other2, existing)

	var first transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-private", Private: true, Users: []string{"U0FIRST", "U0SECOND"}}).read(t, &first)
	if !first.OK || !first.Private || first.Channel != "CNEW1" || first.Name != "ccu-private" || first.Permalink != "https://acme.slack.com/archives/CNEW1" {
		t.Fatalf("first private channel-create answered %+v", first)
	}
	created, _, invites, _ := f.slack.channelChanges()
	if !slices.Equal(created, []string{"ccu-private"}) || !slices.Equal(f.slack.createdPrivate(), []string{"ccu-private"}) || !slices.Equal(invites["CNEW1"], []string{"U0FIRST", "U0SECOND"}) {
		t.Fatalf("created=%v private=%v invites=%v, want private ccu-private with both users invited", created, f.slack.createdPrivate(), invites)
	}

	f.slack.fail("conversations.invite", slack.SlackErrorResponse{Err: "already_in_channel"})
	var again transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-private", Private: true, Users: []string{"U0FIRST", "U0THIRD"}}).read(t, &again)
	if !again.OK || !again.Private || again.Channel != first.Channel || again.Name != "ccu-private" || again.Permalink != first.Permalink {
		t.Fatalf("idempotent private channel-create answered %+v, want existing %+v", again, first)
	}
	created, _, invites, _ = f.slack.channelChanges()
	if !slices.Equal(created, []string{"ccu-private"}) || !slices.Equal(f.slack.createdPrivate(), []string{"ccu-private"}) || !slices.Equal(invites["CNEW1"], []string{"U0FIRST", "U0SECOND", "U0THIRD"}) {
		t.Fatalf("after idempotent private create, created=%v private=%v invites=%v", created, f.slack.createdPrivate(), invites)
	}

	var preExisting transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-existing-private", Private: true, Users: []string{"U0FIRST"}}).read(t, &preExisting)
	if !preExisting.OK || !preExisting.Private || preExisting.Channel != "G0PRIV1" || preExisting.Name != "ccu-existing-private" || preExisting.Permalink != "https://acme.slack.com/archives/G0PRIV1" {
		t.Fatalf("existing private channel-create answered %+v, want G0PRIV1", preExisting)
	}
	created, _, invites, _ = f.slack.channelChanges()
	if !slices.Equal(created, []string{"ccu-private"}) || !slices.Equal(invites["G0PRIV1"], []string{"U0FIRST"}) {
		t.Fatalf("after existing private create, created=%v invites=%v", created, invites)
	}

	var dry transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-dry-private", Private: true, Users: []string{"U0FIRST"}, DryRun: true}).read(t, &dry)
	if !dry.OK || !dry.DryRun || !dry.Private || dry.Name != "ccu-dry-private" || dry.Channel != "" {
		t.Fatalf("dry private channel-create answered %+v", dry)
	}
	if created, _, _, _ = f.slack.channelChanges(); len(created) != 1 {
		t.Fatalf("dry run created %v, want still 1 channel", created)
	}

	var publicAsPrivate transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "general", Private: true, Users: []string{"U0FOURTH"}}).read(t, &publicAsPrivate)
	if publicAsPrivate.OK || publicAsPrivate.Error != "channel general exists and is public" || publicAsPrivate.Channel != "" {
		t.Fatalf("private create on existing public channel answered %+v", publicAsPrivate)
	}

	var privateAsPublic transportReply
	dialTransport(t, f, transportRequest{Op: "channel-create", Name: "ccu-existing-private", Users: []string{"U0FOURTH"}}).read(t, &privateAsPublic)
	if privateAsPublic.OK || privateAsPublic.Error != "channel ccu-existing-private exists and is private" || privateAsPublic.Channel != "" {
		t.Fatalf("public create on existing private channel answered %+v", privateAsPublic)
	}
	_, _, invites, _ = f.slack.channelChanges()
	if len(invites["C0OTHER1"]) != 0 || !slices.Equal(invites["G0PRIV1"], []string{"U0FIRST"}) {
		t.Fatalf("privacy mismatch invited users: invites=%v", invites)
	}
}

func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	return pid
}

func TestTransportHearKeepsTheOperatorsMessagesInTheChannelsItNamesInPlaceOfTheOnesBeforeAcrossARestart(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	path := filepath.Join(t.TempDir(), "transport.db")
	reopen := func() {
		if err := f.app.transport.Close(); err != nil {
			t.Fatal(err)
		}
		tr, err := openTransport(f.ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		f.app.transport, f.poller.transport = tr, tr
	}
	reopen()
	owner := os.Getpid()
	hear := func(channels []string, dryRun bool) transportReply {
		t.Helper()
		var got transportReply
		dialTransport(t, f, transportRequest{Op: "hear", Owner: owner, Channels: channels, DryRun: dryRun}).read(t, &got)
		if !got.OK || got.DryRun != dryRun {
			t.Fatalf("hear %v answered %+v", channels, got)
		}
		return got
	}
	if dry := hear([]string{"C0LANE", "UOTHER", "C0LANE"}, true); !slices.Equal(dry.Channels, []string{"C0LANE", "GUOTHER" + testUser}) || len(f.app.transport.heard(f.id)) != 0 {
		t.Fatalf("dry hear answered %v and hears %v, want both channels resolved and none heard", dry.Channels, f.app.transport.heard(f.id))
	}
	hear([]string{"C0LANE", "C0ELSE"}, false)
	if got := hear([]string{"C0LANE"}, false); !slices.Equal(got.Channels, []string{"C0LANE"}) {
		t.Fatalf("hear answered %v, want C0LANE", got.Channels)
	}
	reopen()
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0LANE"}) {
		t.Fatalf("after a restart the transport hears %v, want the owner's last named C0LANE alone", got)
	}

	reply := "Is there newer prior art?"
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{BotID: "B0BOT", Timestamp: "1800000010.000100", Text: "Prior art is read"}})
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000010.000200", ThreadTimestamp: "1800000010.000100", Text: reply}})
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000011.000100", Text: "what about consensus?"}})
	f.slack.fail(methodReplies, &slack.RateLimitedError{RetryAfter: 30 * time.Second})
	for _, name := range []string{"message_own_channel_reply.json", "message_channel.json", "message_own_other_channel.json"} {
		pushFixture(t, f, name)
	}
	f.tick()
	if _, bodies, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(bodies) != 2 || !strings.Contains(bodies[0], reply) || !strings.Contains(bodies[1], "what about consensus?") {
		t.Fatalf("kept %v (%v), want the operator's two messages in the named channel the transport never posted in", bodies, err)
	}
	if len(f.slack.posts) != 0 {
		t.Fatalf("%d posts, want none", len(f.slack.posts))
	}

	if got := hear([]string{}, false); len(got.Channels) != 0 || len(f.app.transport.heard(f.id)) != 0 {
		t.Fatalf("an empty hear answered %v and hears %v, want none", got.Channels, f.app.transport.heard(f.id))
	}
	var refused transportReply
	dialTransport(t, f, transportRequest{Op: "send", Channel: "C0LANE", Text: "Prior art is read", Key: "hear:C0LANE"}).read(t, &refused)
	if refused.OK || len(f.slack.posts) != 0 {
		t.Fatalf("a send keyed like a named channel answered %+v", refused)
	}
	hearCmd, _, err := transportCmd().Find([]string{"hear"})
	if err != nil {
		t.Fatalf("transport missing hear: %v", err)
	}
	if err := hearCmd.ParseFlags([]string{"--channel", "C1", "--channel", "C2", "--dry-run"}); err != nil {
		t.Fatalf("parse hear flags: %v", err)
	}
}

func TestTransportHearIsRefusedWithTheSubscriberOff(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, false)
	var refused transportReply
	dialTransport(t, f, transportRequest{Op: "hear", Owner: os.Getpid(), Channels: []string{"C0LANE"}}).read(t, &refused)
	if refused.OK || !strings.Contains(refused.Error, "subscriber is off") {
		t.Fatalf("hear with the switch off answered %+v", refused)
	}
	if rows, _, err := f.app.transport.unacked(f.ctx, 0); err != nil || len(rows) != 0 || f.app.transport.hears(f.id, "C0LANE") {
		t.Fatalf("hear with the switch off kept %d events (%v) or hears C0LANE", len(rows), err)
	}
}

func TestTransportSecondSubscribersHearLeavesFirstSubscribersSetUntouched(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	ownerA, ownerB := os.Getpid(), os.Getppid()
	hear := func(owner int, channels []string) transportReply {
		t.Helper()
		var got transportReply
		dialTransport(t, f, transportRequest{Op: "hear", Owner: owner, Channels: channels}).read(t, &got)
		if !got.OK {
			t.Fatalf("hear(%d, %v) answered %+v", owner, channels, got)
		}
		return got
	}

	if got := hear(ownerA, []string{"C0LANE", "C0ELSE"}); !slices.Equal(got.Channels, []string{"C0ELSE", "C0LANE"}) {
		t.Fatalf("owner A hear answered %v, want [C0ELSE C0LANE]", got.Channels)
	}
	if got := hear(ownerB, []string{"C0FAKE"}); !slices.Equal(got.Channels, []string{"C0FAKE"}) {
		t.Fatalf("owner B hear answered %v, want [C0FAKE] alone", got.Channels)
	}
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0ELSE", "C0FAKE", "C0LANE"}) {
		t.Fatalf("heard union = %v, want [C0ELSE C0FAKE C0LANE]", got)
	}
	rows, err := loadHearRows(f.ctx, f.app.transport.st.DB())
	if err != nil {
		t.Fatal(err)
	}
	gotKeys := make([]string, 0, len(rows))
	for _, r := range rows {
		gotKeys = append(gotKeys, r.key)
	}
	slices.Sort(gotKeys)
	wantKeys := []string{hearRowKey(ownerA, "C0ELSE"), hearRowKey(ownerA, "C0LANE"), hearRowKey(ownerB, "C0FAKE")}
	slices.Sort(wantKeys)
	if !slices.Equal(gotKeys, wantKeys) {
		t.Fatalf("stored hear keys = %v, want %v", gotKeys, wantKeys)
	}

	if got := hear(ownerB, []string{}); len(got.Channels) != 0 {
		t.Fatalf("owner B empty hear answered %v, want none", got.Channels)
	}
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0ELSE", "C0LANE"}) {
		t.Fatalf("after owner B cleared its set, heard = %v, want owner A's [C0ELSE C0LANE]", got)
	}
}

func TestTransportHearForgetsGoneOwnersOnNextHearAndNotOnOpen(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	path := filepath.Join(t.TempDir(), "transport.db")
	reopen := func() {
		if err := f.app.transport.Close(); err != nil {
			t.Fatal(err)
		}
		tr, err := openTransport(f.ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		f.app.transport, f.poller.transport = tr, tr
	}
	reopen()
	runningA, runningB, gone := os.Getpid(), os.Getppid(), deadPID(t)
	for _, tc := range []struct {
		owner    int
		channels []string
	}{
		{runningA, []string{"C0ALIVE"}},
		{gone, []string{"C0GONE"}},
	} {
		var got transportReply
		dialTransport(t, f, transportRequest{Op: "hear", Owner: tc.owner, Channels: tc.channels}).read(t, &got)
		if !got.OK {
			t.Fatalf("hear(%d, %v) answered %+v", tc.owner, tc.channels, got)
		}
	}
	reopen()
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0ALIVE", "C0GONE"}) {
		t.Fatalf("after reopen before next hear, heard = %v, want [C0ALIVE C0GONE]", got)
	}

	var next transportReply
	dialTransport(t, f, transportRequest{Op: "hear", Owner: runningB, Channels: []string{"C0NEXT"}}).read(t, &next)
	if !next.OK || !slices.Equal(next.Channels, []string{"C0NEXT"}) {
		t.Fatalf("runningB hear answered %+v, want [C0NEXT]", next)
	}
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0ALIVE", "C0NEXT"}) {
		t.Fatalf("after next hear, heard = %v, want [C0ALIVE C0NEXT] with gone owner forgotten", got)
	}
	reopen()
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0ALIVE", "C0NEXT"}) {
		t.Fatalf("after second reopen, heard = %v, want [C0ALIVE C0NEXT]", got)
	}
}

func TestTransportPreUpgradeHearRowsAreHeardAfterOpenAndForgottenAtFirstHear(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	path := filepath.Join(t.TempDir(), "transport.db")
	reopen := func() {
		if err := f.app.transport.Close(); err != nil {
			t.Fatal(err)
		}
		tr, err := openTransport(f.ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = tr.Close() })
		f.app.transport, f.poller.transport = tr, tr
	}
	reopen()
	if _, err := f.app.transport.st.DB().ExecContext(f.ctx, `INSERT INTO transport_keys(key, channel_id, ts, thread_ts) VALUES ('hear:C0LEGACY', 'C0LEGACY', '', '')`); err != nil {
		t.Fatal(err)
	}
	reopen()
	if got := f.app.transport.heard(f.id); !slices.Equal(got, []string{"C0LEGACY"}) || !f.app.transport.hears(f.id, "C0LEGACY") {
		t.Fatalf("after open with pre-upgrade row, heard = %v, want [C0LEGACY]", got)
	}

	var got transportReply
	dialTransport(t, f, transportRequest{Op: "hear", Owner: os.Getpid(), Channels: []string{"C0NEW"}}).read(t, &got)
	if !got.OK || !slices.Equal(got.Channels, []string{"C0NEW"}) {
		t.Fatalf("first hear answered %+v, want [C0NEW]", got)
	}
	if heard := f.app.transport.heard(f.id); !slices.Equal(heard, []string{"C0NEW"}) || f.app.transport.hears(f.id, "C0LEGACY") {
		t.Fatalf("after first hear, heard = %v, want [C0NEW] with pre-upgrade row forgotten", heard)
	}
	reopen()
	if heard := f.app.transport.heard(f.id); !slices.Equal(heard, []string{"C0NEW"}) {
		t.Fatalf("after reopen, heard = %v, want [C0NEW]", heard)
	}
}

func TestTransportHearWithoutOwnerIsRefused(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	for _, req := range []transportRequest{
		{Op: "hear", Channels: []string{"C0LANE"}},
		{Op: "hear", Owner: -1, Channels: []string{"C0LANE"}},
		{Op: "hear", Channels: []string{"C0LANE"}, DryRun: true},
	} {
		var refused transportReply
		dialTransport(t, f, req).read(t, &refused)
		if refused.OK || !strings.Contains(refused.Error, "owner") {
			t.Fatalf("hear(%+v) answered %+v, want refusal naming missing owner", req, refused)
		}
	}
	if got := f.app.transport.heard(f.id); len(got) != 0 {
		t.Fatalf("refused hears left heard = %v, want none", got)
	}
}

func TestTakeAllPushedWarnsWhenOperatorMessageOutsideDMHasNoSubscriberOrWatch(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	var logs bytes.Buffer
	f.poller.log.SetOutput(&logs)

	var named transportReply
	dialTransport(t, f, transportRequest{Op: "hear", Owner: os.Getpid(), Channels: []string{"C0LANE"}}).read(t, &named)
	if !named.OK {
		t.Fatalf("hear answered %+v", named)
	}

	pushFixture(t, f, "message_own_other_channel.json")
	f.tick()
	if got := logs.String(); !strings.Contains(got, "warn:") || !strings.Contains(got, "C0ELSE") || !strings.Contains(got, "1800000012.000100") || !strings.Contains(got, "no subscriber hears") {
		t.Fatalf("logs for unheard channel = %q, want warn naming C0ELSE, ts 1800000012.000100, and that no subscriber hears it", got)
	}

	logs.Reset()
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{BotID: "B0BOT", Timestamp: "1800000010.000100", Text: "Prior art is read"}})
	f.slack.add("C0LANE", slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000010.000200", ThreadTimestamp: "1800000010.000100", Text: "Is there newer prior art?"}})
	pushFixture(t, f, "message_own_channel_reply.json")
	f.tick()
	if got := logs.String(); strings.Contains(got, "warn:") {
		t.Fatalf("logs for heard channel = %q, want no warn", got)
	}

	logs.Reset()
	if _, _, err := insertWatch(f.ctx, f.db(), testSubject, "", kindChannel, "C0WATCHED", "", "0", f.now); err != nil {
		t.Fatal(err)
	}
	watched := slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000013.000100", Text: "check this"}}
	f.slack.add("C0WATCHED", watched)
	f.poller.nudged(messageNudge{Channel: "C0WATCHED", TS: watched.Timestamp, Message: &watched})
	f.tick()
	if got := logs.String(); strings.Contains(got, "warn:") {
		t.Fatalf("logs for watched channel = %q, want no warn", got)
	}

	logs.Reset()
	other := slack.Message{Msg: slack.Msg{User: "UOTHER", Timestamp: "1800000014.000100", Text: "hey"}}
	f.poller.nudged(messageNudge{Channel: "C0ELSE", TS: other.Timestamp, Message: &other})
	f.tick()
	if got := logs.String(); strings.Contains(got, "warn:") {
		t.Fatalf("logs for non-operator message = %q, want no warn", got)
	}

	logs.Reset()
	dm := slack.Message{Msg: slack.Msg{User: testUser, Timestamp: "1800000015.000100", Text: "in dm"}}
	f.slack.add(f.id.DMChannelID, dm)
	f.poller.nudged(messageNudge{Channel: f.id.DMChannelID, TS: dm.Timestamp, Message: &dm})
	f.tick()
	if got := logs.String(); strings.Contains(got, "warn:") {
		t.Fatalf("logs for DM message = %q, want no warn", got)
	}
}

func TestTransportCanvasDrawsTheAppsOwnTabInAChannelOnceAndRedrawsItAfter(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	canvas := func(req transportRequest) transportReply {
		t.Helper()
		req.Op, req.Channel, req.Name = "canvas", "C0LANE", "ccu"
		var got transportReply
		dialTransport(t, f, req).read(t, &got)
		return got
	}
	dry := canvas(transportRequest{Text: "# Plan", DryRun: true})
	if !dry.OK || !dry.DryRun || dry.Channel != "C0LANE" || dry.Name != "ccu" || dry.CanvasID != "" || len(f.slack.canvasPages()) != 0 {
		t.Fatalf("dry canvas answered %+v and drew %v", dry, f.slack.canvasPages())
	}
	made := canvas(transportRequest{Text: "# Plan"})
	if page := f.slack.canvasPages()[made.CanvasID]; !made.OK || !made.Created || made.Permalink != canvasURL(f.id, made.CanvasID) || page.tab != "C0LANE" || page.title != "ccu" || page.page != "# Plan" {
		t.Fatalf("canvas answered %+v drawing %+v, want a new ccu tab in C0LANE", made, page)
	}
	again := canvas(transportRequest{Text: "# Plan again"})
	if pages := f.slack.canvasPages(); !again.OK || again.Created || again.CanvasID != made.CanvasID || len(pages) != 1 || pages[made.CanvasID].page != "# Plan again" {
		t.Fatalf("canvas again answered %+v drawing %v, want the same tab redrawn", again, pages)
	}
	if refused := canvas(transportRequest{}); refused.OK || !strings.Contains(refused.Error, "canvas needs name") {
		t.Fatalf("canvas without text answered %+v", refused)
	}
	canvasCmd, _, err := transportCmd().Find([]string{"canvas"})
	if err != nil {
		t.Fatalf("transport missing canvas: %v", err)
	}
	if err := canvasCmd.ParseFlags([]string{"--channel", "C0LANE", "--title", "ccu", "--text", "# Plan", "--dry-run"}); err != nil {
		t.Fatalf("parse canvas flags: %v", err)
	}
}

func TestTransportStatusShowsItsOneLineAndNothingElseForSlackToRotateAndClearsWithNone(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	var shown, cleared transportReply
	dialTransport(t, f, transportRequest{Op: "status", Channel: "C0LANE", ThreadTS: "1.1", Status: "Reading the hold design, then the spike"}).read(t, &shown)
	dialTransport(t, f, transportRequest{Op: "status", Channel: "C0LANE", ThreadTS: "1.1"}).read(t, &cleared)
	if !shown.OK || !cleared.OK {
		t.Fatalf("status replies %+v, %+v", shown, cleared)
	}
	f.slack.mu.Lock()
	defer f.slack.mu.Unlock()
	if got := f.slack.statuses[0].LoadingMessages; !slices.Equal(got, []string{"Reading the hold design‚ then the spike"}) {
		t.Fatalf("loading messages = %q, want the line alone, so Slack shows it instead of its own rotating defaults", got)
	}
	if got := f.slack.statuses[1]; got.Status != "" || len(got.LoadingMessages) != 0 {
		t.Fatalf("cleared line = %+v, want no status and no loading messages", got)
	}
}

func TestTransportStatusFitsLongAndUnicodeLinesWithinSlacksLimitAndStillClears(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	cases := []struct {
		name        string
		in          string
		wantLoading []string
	}{
		{
			name:        "50 rune boundary kept verbatim",
			in:          strings.Repeat("w", workingLineMaxRunes),
			wantLoading: []string{strings.Repeat("w", workingLineMaxRunes)},
		},
		{
			name:        "51 rune boundary truncated to 50",
			in:          strings.Repeat("w", workingLineMaxRunes+1),
			wantLoading: []string{strings.Repeat("w", workingLineMaxRunes-1) + "…"},
		},
		{
			name:        "56 rune reported example",
			in:          "Stop the benchmark run and read a ruling record template",
			wantLoading: []string{"Stop the benchmark run and read a ruling record…"},
		},
		{
			name:        "57 rune line",
			in:          "Inspect the failed status calls and check the Slack limit",
			wantLoading: []string{"Inspect the failed status calls and check the…"},
		},
		{
			name:        "77 rune line with commas",
			in:          "Comparing the three rejected updates, checking Slack API docs, and adding fix",
			wantLoading: []string{"Comparing the three rejected updates‚ checking…"},
		},
		{
			name:        "Unicode with comma past 50 runes",
			in:          "Checking café metrics, reviewing résumé diffs, and verifying 🚀 deploys",
			wantLoading: []string{"Checking café metrics‚ reviewing résumé diffs…"},
		},
		{
			name:        "whitespace preserved in status and collapsed in loading",
			in:          "  Stop the benchmark run\n  and\tread a ruling record template  ",
			wantLoading: []string{"Stop the benchmark run and read a ruling record…"},
		},
		{
			name:        "whitespace-only status preserved with no loading messages",
			in:          "  \n\t ",
			wantLoading: nil,
		},
		{
			name:        "empty clear",
			in:          "",
			wantLoading: nil,
		},
	}

	for _, tc := range cases {
		var reply transportReply
		dialTransport(t, f, transportRequest{Op: "status", Channel: "C0LANE", ThreadTS: "1.1", Status: tc.in}).read(t, &reply)
		if !reply.OK {
			t.Fatalf("%s: status reply = %+v, want OK", tc.name, reply)
		}
	}

	f.slack.mu.Lock()
	defer f.slack.mu.Unlock()
	if len(f.slack.statuses) != len(cases) {
		t.Fatalf("statuses = %d, want %d", len(f.slack.statuses), len(cases))
	}
	for i, tc := range cases {
		got := f.slack.statuses[i]
		if got.Status != tc.in || !slices.Equal(got.LoadingMessages, tc.wantLoading) {
			t.Fatalf("%s: got status=%q loading=%q, want status=%q loading=%q", tc.name, got.Status, got.LoadingMessages, tc.in, tc.wantLoading)
		}
		for _, line := range got.LoadingMessages {
			if !utf8.ValidString(line) || line == "" || runes(line) > workingLineMaxRunes || strings.Contains(line, ",") {
				t.Fatalf("%s: invalid loading message %q (%d runes)", tc.name, line, runes(line))
			}
		}
	}
}

func TestTransportUploadsPicturesAtTopLevelAndInsideContainerChildBlocks(t *testing.T) {
	t.Parallel()
	f := transportFixture(t, true)
	bucket, srv := serveBucket(t)
	f.id.Config.Pictures = pictureConfig{Endpoint: srv.URL, Bucket: testBucket, KeyID: "pictures-key", Secret: "pictures-secret"}
	if err := saveIdentity(f.ctx, f.plane.st.DB(), f.id); err != nil {
		t.Fatal(err)
	}

	topBody := pngBytes + "top"
	nestedBody := pngBytes + "nested"
	deepBody := pngBytes + "deep"
	topPath := writeFile(t, "top.png", topBody)
	nestedPath := writeFile(t, "nested.png", nestedBody)
	deepPath := writeFile(t, "deep.png", deepBody)
	const remoteURL = "https://example.com/keep.png"

	blocks := []json.RawMessage{
		mustJSON(map[string]any{"type": "image", "image_url": topPath, "alt_text": "Top diagram"}),
		mustJSON(map[string]any{
			"type":              "container",
			"title":             map[string]any{"type": "plain_text", "text": "Earlier update"},
			"subtitle":          map[string]any{"type": "plain_text", "text": "Folded post"},
			"is_collapsible":    true,
			"default_collapsed": true,
			"child_blocks":      []any{
				map[string]any{"type": "markdown", "text": "See the diagram below."},
				map[string]any{"type": "image", "image_url": nestedPath, "alt_text": "Nested diagram"},
				map[string]any{"type": "image", "image_url": remoteURL, "alt_text": "Remote diagram"},
				map[string]any{
					"type":         "container",
					"title":        map[string]any{"type": "plain_text", "text": "Inner fold"},
					"child_blocks": []any{
						map[string]any{"type": "image", "image_url": deepPath, "alt_text": "Deep diagram"},
					},
				},
			},
		}),
	}

	var dry transportReply
	dialTransport(t, f, transportRequest{Op: "send", Channel: "C0LANE", Text: "Folded post with pictures", Blocks: blocks, DryRun: true}).read(t, &dry)
	if !dry.OK || !strings.Contains(string(dry.Blocks), nestedPath) || bucket.put() != 0 {
		t.Fatalf("dry run = %+v with %d puts, want local nested path kept and no uploads", dry, bucket.put())
	}

	var sent transportReply
	dialTransport(t, f, transportRequest{Op: "send", Channel: "C0LANE", Text: "Folded post with pictures", Blocks: blocks}).read(t, &sent)
	if !sent.OK {
		t.Fatalf("send answered %+v", sent)
	}
	if got := bucket.put(); got != 3 {
		t.Fatalf("bucket puts = %d, want 3 (top, nested, deep)", got)
	}
	posts := f.slack.sent()
	if len(posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(posts))
	}
	var gotBlocks slack.Blocks
	if err := json.Unmarshal([]byte(posts[0].blocks), &gotBlocks); err != nil {
		t.Fatalf("unmarshal sent blocks %s: %v", posts[0].blocks, err)
	}
	if len(gotBlocks.BlockSet) != 2 {
		t.Fatalf("sent blocks = %d, want 2", len(gotBlocks.BlockSet))
	}
	topImg, ok := gotBlocks.BlockSet[0].(*slack.ImageBlock)
	if !ok || !strings.HasPrefix(topImg.ImageURL, srv.URL+"/cc-slack-pictures/") || bucket.body(t, topImg.ImageURL) != topBody {
		t.Fatalf("top image block = %#v, want signed URL serving top picture", gotBlocks.BlockSet[0])
	}
	outer, ok := gotBlocks.BlockSet[1].(*slack.ContainerBlock)
	if !ok || outer.Title == nil || outer.Title.Text != "Earlier update" || outer.Subtitle == nil || outer.Subtitle.Text != "Folded post" || !outer.IsCollapsible || !outer.DefaultCollapsed {
		t.Fatalf("outer container = %#v, want container fields preserved", gotBlocks.BlockSet[1])
	}
	if len(outer.ChildBlocks.BlockSet) != 4 {
		t.Fatalf("outer child_blocks = %d, want 4", len(outer.ChildBlocks.BlockSet))
	}
	md, ok := outer.ChildBlocks.BlockSet[0].(*slack.MarkdownBlock)
	if !ok || md.Text != "See the diagram below." {
		t.Fatalf("child 0 = %#v, want markdown block preserved", outer.ChildBlocks.BlockSet[0])
	}
	nestedImg, ok := outer.ChildBlocks.BlockSet[1].(*slack.ImageBlock)
	if !ok || !strings.HasPrefix(nestedImg.ImageURL, srv.URL+"/cc-slack-pictures/") || bucket.body(t, nestedImg.ImageURL) != nestedBody {
		t.Fatalf("child 1 = %#v, want signed URL serving nested picture", outer.ChildBlocks.BlockSet[1])
	}
	remoteImg, ok := outer.ChildBlocks.BlockSet[2].(*slack.ImageBlock)
	if !ok || remoteImg.ImageURL != remoteURL {
		t.Fatalf("child 2 = %#v, want remote URL %q unchanged", outer.ChildBlocks.BlockSet[2], remoteURL)
	}
	inner, ok := outer.ChildBlocks.BlockSet[3].(*slack.ContainerBlock)
	if !ok || len(inner.ChildBlocks.BlockSet) != 1 {
		t.Fatalf("child 3 = %#v, want inner container with 1 child", outer.ChildBlocks.BlockSet[3])
	}
	deepImg, ok := inner.ChildBlocks.BlockSet[0].(*slack.ImageBlock)
	if !ok || !strings.HasPrefix(deepImg.ImageURL, srv.URL+"/cc-slack-pictures/") || bucket.body(t, deepImg.ImageURL) != deepBody {
		t.Fatalf("deep image = %#v, want signed URL serving deep picture", inner.ChildBlocks.BlockSet[0])
	}

	var edited transportReply
	dialTransport(t, f, transportRequest{Op: "edit", Channel: "C0LANE", TS: sent.TS, Text: "Folded post with pictures", Blocks: blocks[1:]}).read(t, &edited)
	if !edited.OK {
		t.Fatalf("edit answered %+v", edited)
	}
	edits := f.slack.edited()
	if len(edits) != 1 || strings.Contains(edits[0].blocks, nestedPath) || strings.Contains(edits[0].blocks, deepPath) {
		t.Fatalf("edits = %+v, want one edit with no local image paths left", edits)
	}
	var editBlocks slack.Blocks
	if err := json.Unmarshal([]byte(edits[0].blocks), &editBlocks); err != nil {
		t.Fatalf("unmarshal edited blocks %s: %v", edits[0].blocks, err)
	}
	if len(editBlocks.BlockSet) != 1 {
		t.Fatalf("edited blocks = %d, want 1", len(editBlocks.BlockSet))
	}
	editContainer, ok := editBlocks.BlockSet[0].(*slack.ContainerBlock)
	if !ok || len(editContainer.ChildBlocks.BlockSet) != 4 {
		t.Fatalf("edited container = %#v, want container with 4 children", editBlocks.BlockSet[0])
	}
	editNested, ok := editContainer.ChildBlocks.BlockSet[1].(*slack.ImageBlock)
	if !ok || !strings.HasPrefix(editNested.ImageURL, srv.URL+"/cc-slack-pictures/") || bucket.body(t, editNested.ImageURL) != nestedBody {
		t.Fatalf("edited nested image = %#v, want signed URL serving nested picture", editContainer.ChildBlocks.BlockSet[1])
	}
}
