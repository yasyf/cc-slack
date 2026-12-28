package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/daemon"
)

func TestWritesGoOutWithNoTicket(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	replies := map[daemon.Op]daemon.Reply{opSend: l.do(opSend, map[string]any{"channel_id": testChannel, "text": "PR is up"})}
	var sent, edited, deleted postResult
	if err := json.Unmarshal(replies[opSend].Body, &sent); err != nil {
		t.Fatal(err)
	}
	replies[opEdit] = l.do(opEdit, map[string]any{"channel_id": testChannel, "ts": sent.TS, "text": "PR is up and green"})
	replies[opDelete] = l.do(opDelete, map[string]any{"channel_id": testChannel, "ts": sent.TS})
	replies[opChannelTopic] = l.do(opChannelTopic, map[string]any{"channel_id": testChannel, "topic": "deploys"})
	if err := errors.Join(json.Unmarshal(replies[opEdit].Body, &edited), json.Unmarshal(replies[opDelete].Body, &deleted)); err != nil {
		t.Fatal(err)
	}
	if !sent.Posted || !sent.Watched || !edited.Posted || edited.TS != sent.TS || deleted.TS != sent.TS {
		t.Fatalf("send = %+v, edit = %+v, delete = %+v, want each made with no ticket", sent, edited, deleted)
	}
	if edits, deletes := l.slack.edited(), l.slack.deleted(); len(edits) != 1 || len(deletes) != 1 {
		t.Fatalf("edits = %+v, deletes = %+v, want one of each", edits, deletes)
	}
	for op, reply := range replies {
		if strings.Contains(string(reply.Body), "ticket") {
			t.Fatalf("%s answered %s, want no ticket in it", op, reply.Body)
		}
	}

	l.refused(daemon.Op("revoke"), map[string]any{}, "unknown op: revoke")
}

func TestARefusedWriteSaysNothingWasSentOnlyWhenSlackCannotHaveActed(t *testing.T) {
	for name, tc := range map[string]struct {
		method  string
		err     error
		op      daemon.Op
		body    map[string]any
		nothing bool
	}{
		"edit refused":    {"chat.update", slack.SlackErrorResponse{Err: "cant_update_message"}, opEdit, map[string]any{"channel_id": testChannel, "ts": testThread, "text": "edited"}, true},
		"create refused":  {"conversations.create", slack.SlackErrorResponse{Err: "name_taken"}, opChannelCreate, map[string]any{"name": "deploys"}, true},
		"post fatal":      {"chat.postMessage", slack.SlackErrorResponse{Err: "fatal_error"}, opSend, map[string]any{"channel_id": testChannel, "text": "deploy is out"}, false},
		"post connection": {"chat.postMessage", errors.New("read tcp: connection reset by peer"), opSend, map[string]any{"channel_id": testChannel, "text": "deploy is out"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			l.slack.fail(tc.method, tc.err)
			raw, _ := json.Marshal(tc.body)
			_, err := invoke(l.ctx, l.deps, testSession, "/any", tc.op, raw)
			if err == nil || strings.Contains(err.Error(), "nothing was sent") != tc.nothing || strings.Contains(err.Error(), "ticket") {
				t.Fatalf("%s = %v, want a failure that says nothing was sent: %t, and names no ticket", tc.op, err, tc.nothing)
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
	l.slack.add(testChannel, slack.Message{Msg: slack.Msg{Timestamp: "1800000009.000000", ThreadTimestamp: sent.TS, User: "UBOT", BotID: "BBOT", Username: "alice", Text: "on it"}})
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
