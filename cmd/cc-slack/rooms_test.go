package main

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/slack-go/slack"
)

const (
	roomAlertChan  = "C0APPFOLLOW"
	roomSecondChan = "C0PETS00001"
	roomTarget     = "C0ROOM00001"
	roomOther      = "C0ROOM00002"
)

func alertRoot(ts string) slack.Message {
	return slack.Message{Msg: slack.Msg{
		Timestamp: ts, ThreadTimestamp: ts, BotID: "BWADSWORTH", Username: "Wadsworth", Text: "Run queue backlog not draining", ReplyCount: 2,
	}}
}

func agentReply(id identity, threadTS, ts string) slack.Message {
	return slack.Message{Msg: slack.Msg{
		Timestamp: ts, ThreadTimestamp: threadTS, BotID: id.BotID, Username: "Yasyf (agent)", Text: "Investigating this alert",
	}}
}

func incidentOpened(threadTS, ts, room string) slack.Message {
	return slack.Message{Msg: slack.Msg{
		Timestamp: ts, ThreadTimestamp: threadTS, BotID: "BWADSWORTH", Username: "Wadsworth",
		Text: fmt.Sprintf(":mega: *Incident opened: <#%s>*\nThe chart and updates are there", room),
	}}
}

func pushNudgeFrame(t *testing.T, f *fixture, payload map[string]any) {
	t.Helper()
	frame, err := json.Marshal(map[string]any{"event_type": nudgeEventType, "event_payload": payload})
	if err != nil {
		t.Fatal(err)
	}
	if err := socketFrames(f.app.shortcuts, f.app.poller, f.app.replay)(f.ctx, f.id, frame); err != nil {
		t.Fatal(err)
	}
}

func TestRoomIndexFillsOnceAndServesLiveFromMemory(t *testing.T) {
	f := newFixture(t)
	f.cache.live = func() bool { return true }
	rootTS := "1800000000.000100"
	f.slack.add(roomAlertChan, alertRoot(rootTS))
	f.slack.add(roomAlertChan, agentReply(f.id, rootTS, "1800000000.000200"))
	f.slack.add(roomAlertChan, incidentOpened(rootTS, "1800000000.000300", roomTarget))

	res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget)
	if err != nil {
		t.Fatal(err)
	}
	if res.ChannelID != roomAlertChan || res.ThreadTS != rootTS {
		t.Fatalf("first announced = %+v, want %s/%s", res, roomAlertChan, rootTS)
	}
	histCalls := f.slack.callCount(methodHistory)
	replyCalls := f.slack.callCount(methodReplies)
	if histCalls != 1 || replyCalls != 1 {
		t.Fatalf("first fill calls = history:%d replies:%d, want 1 and 1", histCalls, replyCalls)
	}

	res2, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget)
	if err != nil {
		t.Fatal(err)
	}
	if res2.ChannelID != roomAlertChan {
		t.Fatalf("warm announced = %+v, want %s", res2, roomAlertChan)
	}
	if f.slack.callCount(methodHistory) != 1 || f.slack.callCount(methodReplies) != 1 {
		t.Fatalf("warm query called Slack: history:%d replies:%d", f.slack.callCount(methodHistory), f.slack.callCount(methodReplies))
	}
}

func TestRoomIndexAnnouncementEventAddsRoomAndDeleteRemovesIt(t *testing.T) {
	f := newFixture(t)
	f.cache.live = func() bool { return true }
	rootTS := "1800000000.000100"
	agentTS := "1800000000.000200"
	openTS := "1800000000.000300"
	f.slack.add(roomAlertChan, alertRoot(rootTS))
	f.slack.add(roomAlertChan, agentReply(f.id, rootTS, agentTS))

	res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget)
	if err != nil {
		t.Fatal(err)
	}
	if res.ChannelID != "" {
		t.Fatalf("before announcement = %+v, want empty", res)
	}

	f.slack.add(roomAlertChan, incidentOpened(rootTS, openTS, roomTarget))
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": openTS, "thread_ts": rootTS, "seq": seqAt(f.now, "01"),
	})
	res, err = f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget)
	if err != nil {
		t.Fatal(err)
	}
	if res.ChannelID != roomAlertChan {
		t.Fatalf("after announcement event = %+v, want %s", res, roomAlertChan)
	}
	if f.slack.callCount(methodHistory) != 1 {
		t.Fatalf("reply event re-fetched history (%d calls, want 1)", f.slack.callCount(methodHistory))
	}

	f.slack.setText(openTS, fmt.Sprintf(":mega: *Incident opened: <#%s>*", roomOther))
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": "1800000000.000400", "subtype": editedSubtype, "edited_ts": openTS, "seq": seqAt(f.now, "02"),
	})
	if res, err = f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil {
		t.Fatal(err)
	} else if res.ChannelID != "" {
		t.Fatalf("after edit away from %s = %+v, want empty", roomTarget, res)
	}
	if res, err = f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomOther); err != nil {
		t.Fatal(err)
	} else if res.ChannelID != roomAlertChan {
		t.Fatalf("after edit to %s = %+v, want %s", roomOther, res, roomAlertChan)
	}

	f.slack.remove(roomAlertChan, openTS)
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": "1800000000.000500", "subtype": deletedSubtype, "deleted_ts": openTS, "seq": seqAt(f.now, "03"),
	})
	if res, err = f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomOther); err != nil {
		t.Fatal(err)
	} else if res.ChannelID != "" {
		t.Fatalf("after deleting announcement = %+v, want empty", res)
	}
}

func TestRoomIndexDeleteAgentReplyAndRootRemovesRoom(t *testing.T) {
	f := newFixture(t)
	f.cache.live = func() bool { return true }
	rootTS := "1800000000.000100"
	agentTS := "1800000000.000200"
	openTS := "1800000000.000300"
	f.slack.add(roomAlertChan, alertRoot(rootTS))
	f.slack.add(roomAlertChan, agentReply(f.id, rootTS, agentTS))
	f.slack.add(roomAlertChan, incidentOpened(rootTS, openTS, roomTarget))

	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != roomAlertChan {
		t.Fatalf("seeded announced = %+v, err=%v", res, err)
	}

	f.slack.remove(roomAlertChan, agentTS)
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": "1800000000.000400", "subtype": deletedSubtype, "deleted_ts": agentTS, "seq": seqAt(f.now, "01"),
	})
	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != "" {
		t.Fatalf("after deleting agent reply = %+v, err=%v; want empty", res, err)
	}

	f.slack.add(roomAlertChan, agentReply(f.id, rootTS, "1800000000.000500"))
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": "1800000000.000500", "thread_ts": rootTS, "seq": seqAt(f.now, "02"),
	})
	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != roomAlertChan {
		t.Fatalf("after re-answering = %+v, err=%v; want %s", res, err, roomAlertChan)
	}

	f.slack.remove(roomAlertChan, rootTS)
	pushNudgeFrame(t, f, map[string]any{
		"channel": roomAlertChan, "ts": "1800000000.000600", "subtype": deletedSubtype, "deleted_ts": rootTS, "seq": seqAt(f.now, "03"),
	})
	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != "" {
		t.Fatalf("after deleting root = %+v, err=%v; want empty", res, err)
	}
}

func TestRoomIndexMatchesAnnouncementRulesAndWindow(t *testing.T) {
	f := newFixture(t)
	f.cache.live = func() bool { return true }

	t1 := "1800000000.000100"
	f.slack.add(roomAlertChan, alertRoot(t1))
	f.slack.add(roomAlertChan, incidentOpened(t1, "1800000000.000110", roomTarget))

	t2 := "1800000000.000200"
	f.slack.add(roomAlertChan, alertRoot(t2))
	f.slack.add(roomAlertChan, agentReply(f.id, t2, "1800000000.000210"))
	f.slack.add(roomAlertChan, slack.Message{Msg: slack.Msg{
		Timestamp: "1800000000.000220", ThreadTimestamp: t2, User: "UOTHER",
		Text: fmt.Sprintf("Incident opened: <#%s>", roomTarget),
	}})

	t3 := "1800000000.000300"
	f.slack.add(roomAlertChan, alertRoot(t3))
	f.slack.add(roomAlertChan, agentReply(f.id, t3, "1800000000.000310"))
	f.slack.add(roomAlertChan, slack.Message{Msg: slack.Msg{
		Timestamp: "1800000000.000320", ThreadTimestamp: t3, BotID: f.id.BotID, Username: "Alex (claude)",
		Text: fmt.Sprintf("Incident opened: <#%s>", roomTarget),
	}})

	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != "" {
		t.Fatalf("invalid announcements matched = %+v, err=%v; want empty", res, err)
	}

	t4 := "1800000000.000400"
	f.slack.add(roomSecondChan, alertRoot(t4))
	f.slack.add(roomSecondChan, agentReply(f.id, t4, "1800000000.000410"))
	f.slack.add(roomSecondChan, incidentOpened(t4, "1800000000.000420", roomTarget))
	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan, roomSecondChan}, roomTarget); err != nil || res.ChannelID != roomSecondChan {
		t.Fatalf("second channel match = %+v, err=%v; want %s", res, err, roomSecondChan)
	}

	for i := 1; i <= roomPages; i++ {
		ts := fmt.Sprintf("18000000%02d.000000", i)
		pushNudgeFrame(t, f, map[string]any{"channel": roomSecondChan, "ts": ts, "seq": seqAt(f.now, fmt.Sprintf("w%02d", i))})
	}
	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomSecondChan}, roomTarget); err != nil || res.ChannelID != "" {
		t.Fatalf("evicted thread past top %d still matched = %+v, err=%v", roomPages, res, err)
	}
}

func TestRoomIndexMissedNudgesRefreshesOnNextQuery(t *testing.T) {
	f := newFixture(t)
	f.cache.live = func() bool { return true }
	rootTS := "1800000000.000100"
	f.slack.add(roomAlertChan, alertRoot(rootTS))
	f.slack.add(roomAlertChan, agentReply(f.id, rootTS, "1800000000.000200"))

	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != "" {
		t.Fatalf("initial = %+v, err=%v", res, err)
	}

	f.slack.add(roomAlertChan, incidentOpened(rootTS, "1800000000.000300", roomTarget))
	f.cache.missedNudges(f.ctx)
	f.app.rooms.missedNudges()

	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomTarget); err != nil || res.ChannelID != roomAlertChan || res.ThreadTS != rootTS {
		t.Fatalf("after missedNudges on existing thread = %+v, err=%v; want %s/%s", res, err, roomAlertChan, rootTS)
	}

	newRoot := "1800000001.000100"
	f.slack.add(roomAlertChan, alertRoot(newRoot))
	f.slack.add(roomAlertChan, agentReply(f.id, newRoot, "1800000001.000200"))
	f.slack.add(roomAlertChan, incidentOpened(newRoot, "1800000001.000300", roomOther))
	f.cache.missedNudges(f.ctx)
	f.app.rooms.missedNudges()

	if res, err := f.app.rooms.announced(f.ctx, f.id, []string{roomAlertChan}, roomOther); err != nil || res.ChannelID != roomAlertChan || res.ThreadTS != newRoot {
		t.Fatalf("after missedNudges on new thread = %+v, err=%v; want %s/%s", res, err, roomAlertChan, newRoot)
	}
}
