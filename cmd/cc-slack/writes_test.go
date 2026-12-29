package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/daemon"
)

func TestWritesGoOutWithNoTicket(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	var sent, edited, deleted postResult
	if err := json.Unmarshal(l.do(opSend, map[string]any{"channel_id": testChannel, "text": "PR is up"}).Body, &sent); err != nil {
		t.Fatal(err)
	}
	edit := l.do(opEdit, map[string]any{"channel_id": testChannel, "ts": sent.TS, "text": "PR is up and green"})
	del := l.do(opDelete, map[string]any{"channel_id": testChannel, "ts": sent.TS})
	if err := errors.Join(json.Unmarshal(edit.Body, &edited), json.Unmarshal(del.Body, &deleted)); err != nil {
		t.Fatal(err)
	}
	if !sent.Posted || !sent.Watched || !edited.Posted || edited.TS != sent.TS || deleted.TS != sent.TS {
		t.Fatalf("send = %+v, edit = %+v, delete = %+v, want each made with no ticket", sent, edited, deleted)
	}
	if edits, deletes := l.slack.edited(), l.slack.deleted(); len(edits) != 1 || len(deletes) != 1 {
		t.Fatalf("edits = %+v, deletes = %+v, want one of each", edits, deletes)
	}
}

func TestAPostWhoseWatchFailsSaysItPosted(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	if _, err := l.srv.DB().ExecContext(l.ctx, `ALTER TABLE watches RENAME TO watches_offline`); err != nil {
		t.Fatal(err)
	}
	var res postResult
	if err := json.Unmarshal(l.do(opSend, map[string]any{"channel_id": testChannel, "text": "deploy is out"}).Body, &res); err != nil {
		t.Fatal(err)
	}
	if !res.Posted || res.Watched || res.WatchError == "" || res.WatchID != 0 {
		t.Fatalf("send = %+v, want posted with the watch failure reported", res)
	}
}

func TestARefusedWriteSaysNothingWasSentOnlyWhenSlackCannotHaveActed(t *testing.T) {
	notIn := slack.SlackErrorResponse{Err: "not_in_channel"}
	post := map[string]any{"channel_id": testChannel, "text": "deploy is out"}
	for name, tc := range map[string]struct {
		fails   map[string]error
		op      daemon.Op
		body    map[string]any
		nothing bool
	}{
		"edit refused":      {map[string]error{"chat.update": slack.SlackErrorResponse{Err: "cant_update_message"}}, opEdit, map[string]any{"channel_id": testChannel, "ts": testThread, "text": "edited"}, true},
		"create refused":    {map[string]error{"conversations.create": slack.SlackErrorResponse{Err: "name_taken"}}, opChannelCreate, map[string]any{"name": "deploys"}, true},
		"post rate limited": {map[string]error{"chat.postMessage": &slack.RateLimitedError{RetryAfter: time.Second}}, opSend, post, true},
		"post private":      {map[string]error{"chat.postMessage": notIn, "conversations.join": slack.SlackErrorResponse{Err: "channel_not_found"}}, opSend, post, true},
		"post fatal":        {map[string]error{"chat.postMessage": slack.SlackErrorResponse{Err: "fatal_error"}}, opSend, post, false},
		"post connection":   {map[string]error{"chat.postMessage": errors.New("read tcp: connection reset by peer")}, opSend, post, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			for method, err := range tc.fails {
				l.slack.fail(method, err)
			}
			raw, _ := json.Marshal(tc.body)
			_, err := invoke(l.ctx, l.deps, testSession, "/any", tc.op, raw)
			if err == nil || strings.Contains(err.Error(), "nothing was sent") != tc.nothing {
				t.Fatalf("%s = %v, want a failure that says nothing was sent: %t", tc.op, err, tc.nothing)
			}
		})
	}
}

func TestAReplyToAnotherAgentGoesOutWithoutReadingTheThread(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	var sent postResult
	if err := json.Unmarshal(l.do(opSend, map[string]any{"channel_id": testChannel, "text": "PR is up", "no_watch": true}).Body, &sent); err != nil {
		t.Fatal(err)
	}
	l.slack.add(testChannel, slack.Message{Msg: slack.Msg{Timestamp: "1800000009.000000", ThreadTimestamp: sent.TS, User: "UBOT", Text: "on it"}})
	reads := l.slack.callCount(methodReplies)
	l.do(opReply, map[string]any{"channel_id": testChannel, "thread_ts": sent.TS, "text": "answering alice", "no_watch": true})
	if posts := l.slack.sent(); len(posts) != 2 || posts[1].threadTS != sent.TS {
		t.Fatalf("posts = %+v, want the reply to another agent in its thread", posts)
	}
	if n := l.slack.callCount(methodReplies); n != reads {
		t.Fatalf("conversations.replies calls = %d, want %d: only an owed update reads the thread first", n, reads)
	}
}

func TestADetachedDriveVerbRunsUnderNoClaudeSession(t *testing.T) {
	t.Setenv("LONG_RUNNING_DETACHED", "report-post")
	if pid := claudePID(); pid != 0 {
		t.Fatalf("claudePID() = %d under LONG_RUNNING_DETACHED, want 0", pid)
	}
}
