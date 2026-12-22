package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/agent"
)

func callPermissionReads(t *testing.T, l *liveDaemon, body map[string]any) map[string]permissionPart {
	t.Helper()
	reply := l.do(opPermissionReads, body)
	var parts map[string]permissionPart
	if err := json.Unmarshal(reply.Body, &parts); err != nil {
		t.Fatalf("unmarshal permission-reads: %v (%s)", err, reply.Body)
	}
	return parts
}

func decodePart[T any](t *testing.T, parts map[string]permissionPart, name string) T {
	t.Helper()
	part, present := parts[name]
	if !present {
		t.Fatalf("part %q missing from %v", name, parts)
	}
	if part.Error != "" {
		t.Fatalf("part %q failed: %s", name, part.Error)
	}
	var out T
	if err := json.Unmarshal(part.OK, &out); err != nil {
		t.Fatalf("unmarshal part %q: %v (%s)", name, err, part.OK)
	}
	return out
}

func TestPermissionReadsPartPresence(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	boardTag := "board-card:slack:" + roomTarget + "::abcd1234"
	dmBoardTag := "board-card:slack:UPEER::abcd1234"
	payload := []map[string]any{
		{"id": "g1", "title": "Grant alert", "body": "ok", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:" + roomAlertChan}, "superseded_by": nil},
		{"id": "c1", "title": "Room note", "body": "Use " + roomTarget, "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
		{"id": "b1", "title": "Board", "body": "Yes", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{boardTag}, "superseded_by": nil},
		{"id": "b2", "title": "DM Board", "body": "Yes", "updated_at": "2026-10-16T20:16:14Z", "tags": []string{dmBoardTag}, "superseded_by": nil},
	}

	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal(payload)
		}
	})
	loggedIn(t, l)
	l.slack.setUser(&slack.User{ID: "UPEER", Name: "alice", RealName: "Alice Example"})
	l.slack.setDM("D0PEER00001", "UPEER")

	parts := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": roomTarget,
		"tag":        boardTag,
	})
	peer := decodePart[dmPeerResult](t, parts, "dm_peer")
	if peer.ChannelID != roomTarget || peer.Peer != "" || peer.OwnDM != "D"+testUser {
		t.Fatalf("dm_peer = %+v", peer)
	}
	info := decodePart[channelInfo](t, parts, "channel_info")
	if info.ID != roomTarget || info.Name != "c0room00001" {
		t.Fatalf("channel_info = %+v", info)
	}
	grants := decodePart[grantsResult](t, parts, "grants")
	if ids := answerIDs(t, grants.Answers); !slices.Equal(ids, []string{"g1"}) {
		t.Fatalf("grants = %v, want [g1]", ids)
	}
	answers := decodePart[grantsResult](t, parts, "answers")
	if ids := answerIDs(t, answers.Answers); !slices.Equal(ids, []string{"c1"}) {
		t.Fatalf("answers = %v, want [c1]", ids)
	}
	ranked := decodePart[grantsResult](t, parts, "ranked_answers")
	if ids := answerIDs(t, ranked.Answers); !slices.Equal(ids, []string{"c1"}) {
		t.Fatalf("ranked_answers = %v, want [c1]", ids)
	}
	board := decodePart[grantsResult](t, parts, "board")
	if ids := answerIDs(t, board.Answers); !slices.Equal(ids, []string{"b1"}) {
		t.Fatalf("board = %v, want [b1]", ids)
	}
	rooms := decodePart[roomsAnnouncedResult](t, parts, "rooms")
	if len(rooms.AnnouncedIn) != 0 || string(parts["rooms"].OK) != `{"announced_in":[]}` {
		t.Fatalf("rooms = %+v (%s)", rooms, parts["rooms"].OK)
	}
	if _, present := parts["thread"]; present {
		t.Fatalf("thread should be absent without thread_ts, got %+v", parts["thread"])
	}
	if _, present := parts["thread_seen"]; present {
		t.Fatalf("thread_seen should be absent without thread_ts, got %+v", parts["thread_seen"])
	}

	threaded := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": roomTarget,
		"thread_ts":  "1800000000.000100",
	})
	if _, present := threaded["board"]; present {
		t.Fatalf("board should be absent without tag, got %+v", threaded["board"])
	}
	if _, present := threaded["rooms"]; present {
		t.Fatalf("rooms should be absent with thread, got %+v", threaded["rooms"])
	}
	if _, present := threaded["channel_info"]; !present {
		t.Fatalf("channel_info missing for non-DM channel")
	}
	decodePart[threadResult](t, threaded, "thread")
	decodePart[threadSeenResult](t, threaded, "thread_seen")

	dm := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": "D0PEER00001",
	})
	dmPeer := decodePart[dmPeerResult](t, dm, "dm_peer")
	if dmPeer.Peer != "UPEER" || dmPeer.PeerName != "Alice Example" {
		t.Fatalf("dm_peer for DM = %+v", dmPeer)
	}
	if _, present := dm["channel_info"]; present {
		t.Fatalf("channel_info should be absent for DM with peer, got %+v", dm["channel_info"])
	}
	if _, present := dm["board"]; present {
		t.Fatalf("board should be absent without tag, got %+v", dm["board"])
	}
	dmRooms := decodePart[roomsAnnouncedResult](t, dm, "rooms")
	if len(dmRooms.AnnouncedIn) != 0 {
		t.Fatalf("rooms for DM = %+v, want empty", dmRooms)
	}

	dmWithTag := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": "D0PEER00001",
		"tag":        "board-card:slack:D0PEER00001::abcd1234",
	})
	dmBoard := decodePart[grantsResult](t, dmWithTag, "board")
	if ids := answerIDs(t, dmBoard.Answers); !slices.Equal(ids, []string{"b2"}) {
		t.Fatalf("DM board = %v, want [b2]", ids)
	}

	l.slack.fail("conversations.info", slack.SlackErrorResponse{Err: "ratelimited"})
	failedPeer := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": "C0FAILPEER1",
	})
	if failedPeer["dm_peer"].Error == "" || len(failedPeer["dm_peer"].OK) != 0 {
		t.Fatalf("dm_peer should fail on ratelimited, got %+v", failedPeer["dm_peer"])
	}
	if _, present := failedPeer["channel_info"]; present {
		t.Fatalf("channel_info should be absent when dm_peer failed, got %+v", failedPeer["channel_info"])
	}
	decodePart[grantsResult](t, failedPeer, "grants")
	decodePart[grantsResult](t, failedPeer, "answers")
	decodePart[grantsResult](t, failedPeer, "ranked_answers")
	decodePart[roomsAnnouncedResult](t, failedPeer, "rooms")
}

func TestPermissionReadsFailingPartLeavesOthersOK(t *testing.T) {
	boardTag := "board-card:slack:" + roomTarget + "::abcd1234"
	payload := []map[string]any{
		{"id": "g1", "title": "Grant alert", "body": "ok", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:" + roomAlertChan}, "superseded_by": nil},
		{"id": "c1", "title": "Room note", "body": "Use " + roomTarget, "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
		{"id": "b1", "title": "Board", "body": "Yes", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{boardTag}, "superseded_by": nil},
	}

	t.Run("channel-info-error", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "repo")
		initFakeGitRepo(t, repo)
		l := startDaemon(t, func(a *app) {
			a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
				return json.Marshal(payload)
			}
		})
		loggedIn(t, l)
		l.slack.fail("conversations.info", slack.SlackErrorResponse{Err: "channel_not_found"})
		l.slack.fail("conversations.info", slack.SlackErrorResponse{Err: "channel_not_found"})

		parts := callPermissionReads(t, l, map[string]any{
			"repo_root":  repo,
			"channel_id": "C0PRIV00001",
			"tag":        boardTag,
		})
		if parts["channel_info"].Error == "" || len(parts["channel_info"].OK) != 0 {
			t.Fatalf("channel_info should fail, got %+v", parts["channel_info"])
		}
		decodePart[dmPeerResult](t, parts, "dm_peer")
		decodePart[grantsResult](t, parts, "grants")
		decodePart[grantsResult](t, parts, "answers")
		decodePart[grantsResult](t, parts, "ranked_answers")
		decodePart[grantsResult](t, parts, "board")
		decodePart[roomsAnnouncedResult](t, parts, "rooms")
	})

	t.Run("rooms-error", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "repo")
		initFakeGitRepo(t, repo)
		l := startDaemon(t, func(a *app) {
			a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
				return json.Marshal(payload)
			}
		})
		loggedIn(t, l)
		l.slack.fail(historyOf(roomAlertChan), slack.SlackErrorResponse{Err: "ratelimited"})

		parts := callPermissionReads(t, l, map[string]any{
			"repo_root":  repo,
			"channel_id": roomTarget,
			"tag":        boardTag,
		})
		rooms := decodePart[roomsAnnouncedResult](t, parts, "rooms")
		if len(rooms.AnnouncedIn) != 0 || rooms.Failed[roomAlertChan] == "" || len(rooms.Failed) != 1 {
			t.Fatalf("rooms should name %s as failed, got %+v", roomAlertChan, rooms)
		}
		decodePart[dmPeerResult](t, parts, "dm_peer")
		decodePart[channelInfo](t, parts, "channel_info")
		decodePart[grantsResult](t, parts, "grants")
		decodePart[grantsResult](t, parts, "answers")
		decodePart[grantsResult](t, parts, "ranked_answers")
		decodePart[grantsResult](t, parts, "board")
	})

	t.Run("ccn-error", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "repo")
		initFakeGitRepo(t, repo)
		l := startDaemon(t, func(a *app) {
			a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
				return nil, errors.New("ccn failed")
			}
		})
		loggedIn(t, l)

		parts := callPermissionReads(t, l, map[string]any{
			"repo_root":  repo,
			"channel_id": roomTarget,
			"tag":        boardTag,
		})
		decodePart[dmPeerResult](t, parts, "dm_peer")
		decodePart[channelInfo](t, parts, "channel_info")
		for _, name := range []string{"grants", "answers", "ranked_answers", "board", "rooms"} {
			if parts[name].Error == "" || len(parts[name].OK) != 0 {
				t.Fatalf("%s should fail when ccn fails, got %+v", name, parts[name])
			}
		}
	})

	t.Run("thread-error", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "repo")
		initFakeGitRepo(t, repo)
		l := startDaemon(t, func(a *app) {
			a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
				return json.Marshal(payload)
			}
		})
		loggedIn(t, l)
		l.slack.fail(repliesOf(roomTarget, "1800000000.000100"), slack.SlackErrorResponse{Err: "thread_not_found"})

		parts := callPermissionReads(t, l, map[string]any{
			"repo_root":  repo,
			"channel_id": roomTarget,
			"thread_ts":  "1800000000.000100",
			"tag":        boardTag,
		})
		if parts["thread"].Error == "" || len(parts["thread"].OK) != 0 {
			t.Fatalf("thread should fail, got %+v", parts["thread"])
		}
		decodePart[dmPeerResult](t, parts, "dm_peer")
		decodePart[channelInfo](t, parts, "channel_info")
		decodePart[grantsResult](t, parts, "grants")
		decodePart[grantsResult](t, parts, "answers")
		decodePart[grantsResult](t, parts, "ranked_answers")
		decodePart[grantsResult](t, parts, "board")
		decodePart[threadSeenResult](t, parts, "thread_seen")
	})
}

func TestPermissionReadsThreadAndThreadSeen(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal([]map[string]any{})
		}
	})
	loggedIn(t, l)
	l.slack.setUser(&slack.User{ID: "UOTHER", Name: "teammate", RealName: "Teammate"})
	msgs := []slack.Message{
		rootMessage(testThread, "root"),
		{Msg: slack.Msg{Timestamp: "1800000000.000300", ThreadTimestamp: testThread, User: "UOTHER", Text: "ship it"}},
		{Msg: slack.Msg{Timestamp: "1800000000.000400", ThreadTimestamp: testThread, User: "UOTHER", Text: "and this"}},
	}
	for _, m := range msgs {
		l.slack.add(testChannel, m)
	}
	if err := l.app.cache.save(l.ctx, testChannel, testThread, threadEntry{msgs: msgs}); err != nil {
		t.Fatal(err)
	}
	l.deliver(agent.TopLevel, "1800000000.000400", "and this")
	if _, err := l.srv.DB().ExecContext(l.ctx, `INSERT OR REPLACE INTO cursors(channel_id, thread_ts, oldest_ts, next_poll_at) VALUES (?, ?, ?, 0)`, testChannel, testThread, "1800000000.000400"); err != nil {
		t.Fatal(err)
	}

	parts := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": testChannel,
		"thread_ts":  testThread,
		"owner":      agent.TopLevel,
		"since_ts":   "1800000000.000300",
	})
	thread := decodePart[threadResult](t, parts, "thread")
	if len(thread.Messages) != 3 || thread.Messages[0].TS != testThread {
		t.Fatalf("thread = %+v, want all 3 messages unaffected by since_ts", thread)
	}
	seen := decodePart[threadSeenResult](t, parts, "thread_seen")
	if seen.Newest != "1800000000.000400" || !seen.Delivered || seen.After != 1 {
		t.Fatalf("thread_seen = %+v, want newest 1800000000.000400 delivered=true after=1", seen)
	}
}

func TestPermissionReadsAnnouncedInReadsGrantedChannelsOnly(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	const (
		alphaChan = "C0ALPHA0001"
		zebraChan = "C0ZEBRA0001"
		quietChan = "C0QUIET0001"
		boardChan = "C0BOARD0001"
	)
	payload := []map[string]any{
		{"id": "g1", "title": "Grant zebra", "body": "ok", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:" + zebraChan}, "superseded_by": nil},
		{"id": "g2", "title": "Grant alpha", "body": "ok", "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"slack-grant:" + alphaChan}, "superseded_by": nil},
		{"id": "r2", "title": "Revoke alpha", "body": "stop", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{"slack-revoke:" + alphaChan}, "superseded_by": nil},
		{"id": "g3", "title": "Grant quiet", "body": "ok", "updated_at": "2026-10-16T20:16:14Z", "tags": []string{"slack-grant:" + quietChan}, "superseded_by": nil},
		{"id": "g4", "title": "Grant self", "body": "ok", "updated_at": "2026-10-16T20:16:15Z", "tags": []string{"slack-grant:" + roomTarget}, "superseded_by": nil},
		{"id": "g5", "title": "Grant board", "body": "ok", "updated_at": "2026-10-16T20:16:16Z", "tags": []string{"slack-grant:" + boardChan, boardLabel}, "superseded_by": nil},
	}

	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal(payload)
		}
	})
	loggedIn(t, l)
	bot := identity{BotID: "BBOT"}

	addAnnouncement := func(ch, rootTS, room string) {
		l.slack.add(ch, alertRoot(rootTS))
		l.slack.add(ch, agentReply(bot, rootTS, rootTS[:10]+".000200"))
		l.slack.add(ch, incidentOpened(rootTS, rootTS[:10]+".000300", room))
	}
	addAnnouncement(zebraChan, "1800000001.000100", roomTarget)
	addAnnouncement(alphaChan, "1800000002.000100", roomTarget)
	addAnnouncement(alphaChan, "1800000003.000100", roomTarget)
	addAnnouncement(quietChan, "1800000004.000100", roomOther)
	addAnnouncement(roomTarget, "1800000005.000100", roomTarget)
	addAnnouncement(boardChan, "1800000006.000100", roomTarget)
	l.slack.fail(historyOf(alphaChan), slack.SlackErrorResponse{Err: "not_in_channel"})

	parts := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": roomTarget,
	})
	rooms := decodePart[roomsAnnouncedResult](t, parts, "rooms")
	if !slices.Equal(rooms.AnnouncedIn, []string{boardChan, zebraChan}) || len(rooms.Failed) != 0 {
		t.Fatalf("rooms = %+v, want announced_in [%s %s] and no failures: a revoked channel is never read", rooms, boardChan, zebraChan)
	}
}

func TestPermissionReadsAnswersIncludesOwnerHashNames(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	const followers = "C0APPFOLLOW"
	payload := []map[string]any{
		{"id": "id1", "title": "By ID", "body": "Post in " + followers, "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
		{"id": "cur", "title": "By name", "body": "Share it in #app-followers", "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		{"id": "prev", "title": "By previous name", "body": "Share it in #app-updates", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		{"id": "prefix", "title": "Sibling channel", "body": "Share it in #app-followers-archive", "updated_at": "2026-10-16T20:16:14Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		{"id": "nonowner", "title": "Not owner", "body": "Share it in #app-followers", "updated_at": "2026-10-16T20:16:15Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
		{"id": "both", "title": "Both", "body": "Share it in #app-followers (" + followers + ")", "updated_at": "2026-10-16T20:16:16Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		{"id": "dmhash", "title": "DM hash", "body": "Share it in #d0peer00001", "updated_at": "2026-10-16T20:16:17Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
	}

	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal(payload)
		}
	})
	loggedIn(t, l)
	l.slack.list(slack.Channel{
		GroupConversation: slack.GroupConversation{
			Conversation: slack.Conversation{ID: followers, PreviousNames: []string{"app-updates"}},
			Name:         "app-followers",
		},
	})
	l.slack.setUser(&slack.User{ID: "UPEER", Name: "alice", RealName: "Alice Example"})
	l.slack.setDM("D0PEER00001", "UPEER")

	parts := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": followers,
	})
	info := decodePart[channelInfo](t, parts, "channel_info")
	if info.ID != followers || info.Name != "app-followers" || !slices.Equal(info.PreviousNames, []string{"app-updates"}) {
		t.Fatalf("channel_info = %+v", info)
	}
	answers := decodePart[grantsResult](t, parts, "answers")
	if ids := answerIDs(t, answers.Answers); !slices.Equal(ids, []string{"id1", "cur", "prev", "both"}) {
		t.Fatalf("answers = %v, want [id1 cur prev both]", ids)
	}

	dm := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": "D0PEER00001",
	})
	if _, present := dm["channel_info"]; present {
		t.Fatalf("channel_info should be absent for DM, got %+v", dm["channel_info"])
	}
	dmAnswers := decodePart[grantsResult](t, dm, "answers")
	if ids := answerIDs(t, dmAnswers.Answers); len(ids) != 0 {
		t.Fatalf("DM answers = %v, want empty", ids)
	}
}

func TestPermissionReadsRanksAndBoundsDMAndChannelAnswers(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	const (
		followers = "C0APPFOLLOW"
		priyaDM   = "D0PRIYADM01"
		priyaUser = "U0PRIYA0001"
	)
	payload := make([]map[string]any, 0, 20)
	payload = append(payload,
		map[string]any{"id": "dm-conv", "title": "Search outage", "body": "Post the search outage summary in " + priyaDM, "updated_at": "2026-10-01T00:00:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "dm-peer", "title": "Priya update", "body": "Tell <@" + priyaUser + "> the search outage is fixed", "updated_at": "2026-10-01T00:01:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "ch-hash", "title": "Search outage update", "body": "Share the search outage update in #app-followers", "updated_at": "2026-10-01T00:00:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "ch-id", "title": "Incident notes", "body": "Post search outage notes in " + followers, "updated_at": "2026-10-01T00:01:00Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
	)
	for i := range 8 {
		payload = append(payload,
			map[string]any{
				"id":            fmt.Sprintf("dm-noise-%d", i),
				"title":         "Weekly metric",
				"body":          "Hold weekly metric in " + priyaDM,
				"updated_at":    fmt.Sprintf("2026-10-16T10:%02d:00Z", i),
				"tags":          []string{"from:owner", "scope:ephemeral"},
				"superseded_by": nil,
			},
			map[string]any{
				"id":            fmt.Sprintf("ch-noise-%d", i),
				"title":         "Weekly metric",
				"body":          "Hold weekly metric in #app-followers",
				"updated_at":    fmt.Sprintf("2026-10-16T10:%02d:00Z", i),
				"tags":          []string{"from:owner", "scope:ephemeral"},
				"superseded_by": nil,
			},
		)
	}

	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal(payload)
		}
	})
	loggedIn(t, l)
	l.slack.list(slack.Channel{
		GroupConversation: slack.GroupConversation{
			Conversation: slack.Conversation{ID: followers, PreviousNames: []string{"app-updates"}},
			Name:         "app-followers",
		},
	})
	l.slack.setUser(&slack.User{ID: priyaUser, Name: "priya", RealName: "Priya Example"})
	l.slack.setDM(priyaDM, priyaUser)

	wantDMAll := []string{"dm-conv", "dm-peer", "dm-noise-0", "dm-noise-1", "dm-noise-2", "dm-noise-3", "dm-noise-4", "dm-noise-5", "dm-noise-6", "dm-noise-7"}
	dm := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": priyaDM,
		"query":      "The search outage summary is ready",
	})
	dmAnswers := decodePart[grantsResult](t, dm, "answers")
	if ids := answerIDs(t, dmAnswers.Answers); !slices.Equal(ids, wantDMAll) {
		t.Fatalf("DM answers = %v, want %v", ids, wantDMAll)
	}
	dmRanked := decodePart[grantsResult](t, dm, "ranked_answers")
	if ids := answerIDs(t, dmRanked.Answers); !slices.Equal(ids, []string{"dm-conv", "dm-peer", "dm-noise-7", "dm-noise-6", "dm-noise-5"}) {
		t.Fatalf("DM ranked_answers = %v, want [dm-conv dm-peer dm-noise-7 dm-noise-6 dm-noise-5]", ids)
	}

	dmNoQuery := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": priyaDM,
	})
	dmNoQueryAll := decodePart[grantsResult](t, dmNoQuery, "answers")
	if ids := answerIDs(t, dmNoQueryAll.Answers); !slices.Equal(ids, wantDMAll) {
		t.Fatalf("DM no-query answers = %v, want %v", ids, wantDMAll)
	}
	dmBounded := decodePart[grantsResult](t, dmNoQuery, "ranked_answers")
	if ids := answerIDs(t, dmBounded.Answers); !slices.Equal(ids, []string{"dm-noise-3", "dm-noise-4", "dm-noise-5", "dm-noise-6", "dm-noise-7"}) {
		t.Fatalf("DM bounded ranked_answers = %v, want [dm-noise-3 dm-noise-4 dm-noise-5 dm-noise-6 dm-noise-7]", ids)
	}

	wantChAll := []string{"ch-hash", "ch-id", "ch-noise-0", "ch-noise-1", "ch-noise-2", "ch-noise-3", "ch-noise-4", "ch-noise-5", "ch-noise-6", "ch-noise-7"}
	ch := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": followers,
		"query":      "The search outage update is live",
	})
	chAnswers := decodePart[grantsResult](t, ch, "answers")
	if ids := answerIDs(t, chAnswers.Answers); !slices.Equal(ids, wantChAll) {
		t.Fatalf("channel answers = %v, want %v", ids, wantChAll)
	}
	chRanked := decodePart[grantsResult](t, ch, "ranked_answers")
	if ids := answerIDs(t, chRanked.Answers); !slices.Equal(ids, []string{"ch-hash", "ch-id", "ch-noise-7", "ch-noise-6", "ch-noise-5"}) {
		t.Fatalf("channel ranked_answers = %v, want [ch-hash ch-id ch-noise-7 ch-noise-6 ch-noise-5]", ids)
	}
}

func TestPermissionReadsKeepsRevocationOutsideRankedBound(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)
	const (
		followers = "C0APPFOLLOW"
		priyaDM   = "D0PRIYADM01"
		priyaUser = "U0PRIYA0001"
	)
	payload := make([]map[string]any, 0, 22)
	payload = append(payload,
		map[string]any{"id": "ch-hash", "title": "Search outage update", "body": "Share the search outage update in #app-followers", "updated_at": "2026-10-01T00:00:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "ch-id", "title": "Incident notes", "body": "Post search outage notes in " + followers, "updated_at": "2026-10-01T00:01:00Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "ch-revoke", "title": "Revoke channel", "body": "Stop posting in " + followers, "updated_at": "2026-10-17T01:00:00Z", "tags": []string{"owner-ruling", "slack-revoke:" + followers}, "superseded_by": nil},
		map[string]any{"id": "dm-conv", "title": "Search outage", "body": "Post the search outage summary in " + priyaDM, "updated_at": "2026-10-01T00:00:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "dm-peer", "title": "Priya update", "body": "Tell <@" + priyaUser + "> the search outage is fixed", "updated_at": "2026-10-01T00:01:00Z", "tags": []string{"from:owner", "scope:durable"}, "superseded_by": nil},
		map[string]any{"id": "dm-revoke", "title": "Revoke DM", "body": "Stop posting in " + priyaDM, "updated_at": "2026-10-17T01:00:00Z", "tags": []string{"owner-ruling", "slack-revoke:" + priyaUser}, "superseded_by": nil},
	)
	for i := range 3 {
		payload = append(payload,
			map[string]any{
				"id":            fmt.Sprintf("ch-extra-%d", i),
				"title":         "Status check",
				"body":          "Post live check in #app-followers",
				"updated_at":    fmt.Sprintf("2026-10-01T00:%02d:00Z", i+2),
				"tags":          []string{"from:owner", "scope:durable"},
				"superseded_by": nil,
			},
			map[string]any{
				"id":            fmt.Sprintf("dm-extra-%d", i),
				"title":         "Status check",
				"body":          "Post ready note in " + priyaDM,
				"updated_at":    fmt.Sprintf("2026-10-01T00:%02d:00Z", i+2),
				"tags":          []string{"from:owner", "scope:durable"},
				"superseded_by": nil,
			},
		)
	}
	for i := range 5 {
		payload = append(payload,
			map[string]any{
				"id":            fmt.Sprintf("ch-noise-%d", i),
				"title":         "Weekly metric",
				"body":          "Hold weekly metric in #app-followers",
				"updated_at":    fmt.Sprintf("2026-10-16T10:%02d:00Z", i),
				"tags":          []string{"from:owner", "scope:ephemeral"},
				"superseded_by": nil,
			},
			map[string]any{
				"id":            fmt.Sprintf("dm-noise-%d", i),
				"title":         "Weekly metric",
				"body":          "Hold weekly metric in " + priyaDM,
				"updated_at":    fmt.Sprintf("2026-10-16T10:%02d:00Z", i),
				"tags":          []string{"from:owner", "scope:ephemeral"},
				"superseded_by": nil,
			},
		)
	}

	l := startDaemon(t, func(a *app) {
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			return json.Marshal(payload)
		}
	})
	loggedIn(t, l)
	l.slack.list(slack.Channel{
		GroupConversation: slack.GroupConversation{
			Conversation: slack.Conversation{ID: followers, PreviousNames: []string{"app-updates"}},
			Name:         "app-followers",
		},
	})
	l.slack.setUser(&slack.User{ID: priyaUser, Name: "priya", RealName: "Priya Example"})
	l.slack.setDM(priyaDM, priyaUser)

	ch := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": followers,
		"query":      "The search outage update is live",
	})
	chRanked := decodePart[grantsResult](t, ch, "ranked_answers")
	if ids := answerIDs(t, chRanked.Answers); !slices.Equal(ids, []string{"ch-hash", "ch-id", "ch-extra-2", "ch-extra-1", "ch-extra-0"}) {
		t.Fatalf("channel ranked_answers = %v, want [ch-hash ch-id ch-extra-2 ch-extra-1 ch-extra-0]", ids)
	}
	chAll := decodePart[grantsResult](t, ch, "answers")
	wantChAll := []string{"ch-hash", "ch-id", "ch-extra-0", "ch-extra-1", "ch-extra-2", "ch-noise-0", "ch-noise-1", "ch-noise-2", "ch-noise-3", "ch-noise-4", "ch-revoke"}
	if ids := answerIDs(t, chAll.Answers); !slices.Equal(ids, wantChAll) {
		t.Fatalf("channel answers = %v, want %v", ids, wantChAll)
	}
	chGrants := decodePart[grantsResult](t, ch, "grants")
	if ids := answerIDs(t, chGrants.Answers); !slices.Equal(ids, []string{"ch-revoke", "dm-revoke"}) {
		t.Fatalf("channel grants = %v, want [ch-revoke dm-revoke]", ids)
	}

	dm := callPermissionReads(t, l, map[string]any{
		"repo_root":  repo,
		"channel_id": priyaDM,
		"query":      "The search outage summary is ready",
	})
	dmRanked := decodePart[grantsResult](t, dm, "ranked_answers")
	if ids := answerIDs(t, dmRanked.Answers); !slices.Equal(ids, []string{"dm-conv", "dm-peer", "dm-extra-2", "dm-extra-1", "dm-extra-0"}) {
		t.Fatalf("DM ranked_answers = %v, want [dm-conv dm-peer dm-extra-2 dm-extra-1 dm-extra-0]", ids)
	}
	dmAll := decodePart[grantsResult](t, dm, "answers")
	wantDMAll := []string{"dm-conv", "dm-peer", "dm-extra-0", "dm-extra-1", "dm-extra-2", "dm-noise-0", "dm-noise-1", "dm-noise-2", "dm-noise-3", "dm-noise-4", "dm-revoke"}
	if ids := answerIDs(t, dmAll.Answers); !slices.Equal(ids, wantDMAll) {
		t.Fatalf("DM answers = %v, want %v", ids, wantDMAll)
	}
	dmGrants := decodePart[grantsResult](t, dm, "grants")
	if ids := answerIDs(t, dmGrants.Answers); !slices.Equal(ids, []string{"ch-revoke", "dm-revoke"}) {
		t.Fatalf("DM grants = %v, want [ch-revoke dm-revoke]", ids)
	}
}
