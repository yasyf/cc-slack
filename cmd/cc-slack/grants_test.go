package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
)

func initFakeGitRepo(t *testing.T, dir string) string {
	t.Helper()
	gitDir := filepath.Join(dir, ".git")
	for _, sub := range []string{"objects", filepath.Join("refs", "cc-notes", "answers"), "cc-notes-managed"} {
		if err := os.MkdirAll(filepath.Join(gitDir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "cc-notes-managed", "authority-v3.db"), []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	return gitDir
}

func initFakeWorktree(t *testing.T, mainGitDir, wtDir string) {
	t.Helper()
	wtGitDir := filepath.Join(mainGitDir, "worktrees", "lane")
	if err := os.MkdirAll(wtGitDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wtDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtGitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wtDir, ".git"), []byte("gitdir: "+wtGitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func answerIDs(t *testing.T, raws []json.RawMessage) []string {
	t.Helper()
	ids := make([]string, 0, len(raws))
	for _, raw := range raws {
		var meta answerMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, meta.ID)
	}
	return ids
}

func TestAnswerCacheServesGrantsTagsAndChannelsAndInvalidatesOnChange(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	mainRepo := filepath.Join(root, "repo")
	wtRepo := filepath.Join(root, "wt")
	gitDir := initFakeGitRepo(t, mainRepo)
	initFakeWorktree(t, gitDir, wtRepo)
	answerRef := filepath.Join(gitDir, "refs", "cc-notes", "answers", "a1")
	if err := os.WriteFile(answerRef, []byte("1111111111111111111111111111111111111111\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	c := newAnswerCache()
	c.run = func(_ context.Context, _ string) ([]byte, error) {
		calls.Add(1)
		return json.Marshal([]map[string]any{
			{"id": "a1", "title": "Grant followers", "body": "Keep posting", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"slack-grant:C0APPFOLLOW"}, "superseded_by": nil},
			{"id": "a2", "title": "Old grant", "body": "C0APPFOLLOW", "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"slack-grant:C0APPFOLLOW"}, "superseded_by": "a3"},
			{"id": "a4", "title": "Where do updates go?", "body": "Post in <#C0APPFOLLOW|app-followers> and new-room.", "updated_at": "2026-10-16T20:16:13Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
			{"id": "a5", "title": "Substring only", "body": "prefix_C0APPFOLLOW and C0APPFOLLOW2 and new-roommate", "updated_at": "2026-10-16T20:16:14Z", "tags": []string{"scope:durable"}, "superseded_by": nil},
			{"id": "b1", "title": "Board card", "body": "Yes", "updated_at": "2026-10-16T20:17:00Z", "tags": []string{"board-card:slack:C0APPFOLLOW::abcd1234", "board-session:sess-1"}, "superseded_by": nil},
			{"id": "b2", "title": "Board card newer", "body": "Yes", "updated_at": "2026-10-16T20:18:00Z", "tags": []string{"board-card:slack:C0APPFOLLOW::abcd1234", "board-session:sess-2"}, "superseded_by": nil},
			{"id": "r1", "title": "Revoke", "body": "Stop", "updated_at": "2026-10-17T01:00:00Z", "tags": []string{"slack-revoke:C0REVOKED01"}, "superseded_by": nil},
		})
	}

	gotGrants, err := c.grants(t.Context(), mainRepo)
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("ccn calls = %d, want 1", calls.Load())
	}
	if got := answerIDs(t, gotGrants); !slices.Equal(got, []string{"a1", "r1"}) {
		t.Fatalf("grants ids = %v, want [a1 r1]", got)
	}

	gotChan, err := c.forChannel(t.Context(), wtRepo, "C0APPFOLLOW")
	if err != nil {
		t.Fatal(err)
	}
	if got := answerIDs(t, gotChan); !slices.Equal(got, []string{"a1", "a4"}) {
		t.Fatalf("forChannel(C0APPFOLLOW) = %v, want [a1 a4]", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("worktree channel query ran ccn again (calls = %d, want 1)", calls.Load())
	}

	gotNamed, err := c.forChannel(t.Context(), wtRepo, "new-room")
	if err != nil {
		t.Fatal(err)
	}
	if got := answerIDs(t, gotNamed); !slices.Equal(got, []string{"a4"}) {
		t.Fatalf("forChannel(new-room) = %v, want [a4]", got)
	}

	gotTag, err := c.forTag(t.Context(), wtRepo, "board-card:slack:C0APPFOLLOW::abcd1234")
	if err != nil {
		t.Fatal(err)
	}
	if got := answerIDs(t, gotTag); !slices.Equal(got, []string{"b1", "b2"}) {
		t.Fatalf("forTag(board-card) = %v, want [b1 b2]", got)
	}
	if calls.Load() != 1 {
		t.Fatalf("tag query ran ccn again (calls = %d, want 1)", calls.Load())
	}

	if err := os.WriteFile(answerRef, []byte("2222222222222222222222222222222222222222\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "cc-notes-managed", "authority-v3.db"), []byte("v2-larger"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.grants(t.Context(), wtRepo); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 {
		t.Fatalf("non-answer mutation invalidated cache (calls = %d, want 1)", calls.Load())
	}

	stampPath := filepath.Join(gitDir, "cc-notes-managed", "answers.stamp")
	if err := os.WriteFile(stampPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.grants(t.Context(), wtRepo); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("creating answers.stamp did not invalidate cache (calls = %d, want 2)", calls.Load())
	}

	info, err := os.Stat(stampPath)
	if err != nil {
		t.Fatal(err)
	}
	next := info.ModTime().Add(time.Nanosecond)
	if err := os.Chtimes(stampPath, next, next); err != nil {
		t.Fatal(err)
	}
	if _, err := c.forChannel(t.Context(), mainRepo, "C0APPFOLLOW"); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("touching answers.stamp did not invalidate cache (calls = %d, want 3)", calls.Load())
	}

	nonGit := t.TempDir()
	empty, err := c.forChannel(t.Context(), nonGit, "C0APPFOLLOW")
	if err != nil {
		t.Fatal(err)
	}
	if len(empty) != 0 || calls.Load() != 3 {
		t.Fatalf("non-git dir got %d answers with %d calls, want 0 and 3", len(empty), calls.Load())
	}
}

func TestAnswerCacheWatchRefreshesChangedStoreInBackground(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "repo")
	gitDir := initFakeGitRepo(t, repo)

	var version atomic.Int32
	version.Store(1)
	var calls atomic.Int32
	c := newAnswerCache()
	c.period = 15 * time.Millisecond
	c.run = func(_ context.Context, _ string) ([]byte, error) {
		calls.Add(1)
		if version.Load() == 1 {
			return json.Marshal([]map[string]any{
				{"id": "a1", "title": "v1", "body": "C0CQ9RV3JKV", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"from:owner"}},
			})
		}
		return json.Marshal([]map[string]any{
			{"id": "a1", "title": "v1", "body": "C0CQ9RV3JKV", "updated_at": "2026-10-16T20:16:11Z", "tags": []string{"from:owner"}},
			{"id": "a2", "title": "v2", "body": "C0CQ9RV3JKV", "updated_at": "2026-10-16T20:16:12Z", "tags": []string{"from:owner"}},
		})
	}

	if got, err := c.forChannel(t.Context(), repo, "C0CQ9RV3JKV"); err != nil || len(got) != 1 {
		t.Fatalf("initial forChannel = %d, err=%v; want 1", len(got), err)
	}

	watchCtx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.watch(watchCtx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	version.Store(2)
	if err := os.WriteFile(filepath.Join(gitDir, "cc-notes-managed", "answers.stamp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for calls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 2 {
		t.Fatalf("watcher did not refresh changed store (calls = %d)", calls.Load())
	}
	before := calls.Load()
	got, err := c.forChannel(t.Context(), repo, "C0CQ9RV3JKV")
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, got); !slices.Equal(ids, []string{"a1", "a2"}) {
		t.Fatalf("after background refresh ids = %v, want [a1 a2]", ids)
	}
	if calls.Load() != before {
		t.Fatalf("query after background refresh ran ccn again (%d vs %d)", calls.Load(), before)
	}
}

func TestDaemonPrefillsPermissionCachesAtStartAndServesAnswersOp(t *testing.T) {
	shortHome(t)
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)

	t.Run("seed-identity", func(t *testing.T) {
		l := launchDaemon(t, func(a *app) {
			a.answers.run = func(_ context.Context, _ string) ([]byte, error) { return []byte("[]"), nil }
		})
		l.slack.setUser(&slack.User{ID: testUser, Name: "ym", RealName: "Yasyf Mohamedali", Profile: slack.UserProfile{
			Email: "ym@example.com", Image512: "https://avatars/ym.png", DisplayName: "yasyf",
		}})
		l.do(opLogin, map[string]string{
			"token": "xoxb-test", "email": "ym@example.com", "repo_root": repo, "capt_hook_path": testCaptHook,
			"avatar_key_id": "r2-key", "avatar_secret": "r2-secret",
		})
	})

	fs := newFakeSlack()
	rootTS := "1800000000.000100"
	fs.add(roomAlertChan, alertRoot(rootTS))
	fs.add(roomAlertChan, slack.Message{Msg: slack.Msg{
		Timestamp: "1800000000.000200", ThreadTimestamp: rootTS, BotID: "BBOT", Username: "Yasyf (agent)", Text: "Investigating this alert",
	}})
	fs.add(roomAlertChan, incidentOpened(rootTS, "1800000000.000300", roomTarget))

	var ccnCalls atomic.Int32
	var failCCN atomic.Bool
	l := launchDaemon(t, func(a *app) {
		a.newAPI = a.cache.expiring(func(string) slackAPI { return fs })
		a.answers.run = func(_ context.Context, _ string) ([]byte, error) {
			ccnCalls.Add(1)
			if failCCN.Load() {
				return nil, errors.New("ccn should not run after boot prefill")
			}
			return json.Marshal([]map[string]any{
				{"id": "g1", "title": "Alerts grant", "body": "Allow alert channel", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:" + roomAlertChan}},
				{"id": "c1", "title": "Room words", "body": "Post status in " + roomTarget, "updated_at": "2026-10-16T10:01:00Z", "tags": []string{"from:owner"}},
				{"id": "b1", "title": "Tapped card", "body": "Yes", "updated_at": "2026-10-16T10:02:00Z", "tags": []string{"board-card:slack:" + roomTarget + "::deadbeef", "board-session:s1"}},
			})
		}
	})

	if ccnCalls.Load() != 1 {
		t.Fatalf("boot prefill ccn calls = %d, want 1 before first request", ccnCalls.Load())
	}
	if fs.callCount(methodHistory) != 1 || fs.callCount(methodReplies) != 1 || fs.callCount("conversations.info") != 1 {
		t.Fatalf("boot prefill slack calls = history:%d replies:%d info:%d, want 1, 1, 1",
			fs.callCount(methodHistory), fs.callCount(methodReplies), fs.callCount("conversations.info"))
	}

	failCCN.Store(true)
	fs.fail(methodHistory, slack.SlackErrorResponse{Err: "ratelimited"})
	fs.fail(methodReplies, slack.SlackErrorResponse{Err: "ratelimited"})
	fs.fail("conversations.info", slack.SlackErrorResponse{Err: "ratelimited"})

	var grants grantsResult
	if err := json.Unmarshal(l.do(opGrants, map[string]any{"repo_root": repo}).Body, &grants); err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, grants.Answers); !slices.Equal(ids, []string{"g1"}) {
		t.Fatalf("first opGrants = %v, want [g1]", ids)
	}

	var byTag grantsResult
	if err := json.Unmarshal(l.do(opAnswers, map[string]any{"repo_root": repo, "tag": "board-card:slack:" + roomTarget + "::deadbeef"}).Body, &byTag); err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, byTag.Answers); !slices.Equal(ids, []string{"b1"}) {
		t.Fatalf("first opAnswers(tag) = %v, want [b1]", ids)
	}

	var byChannel grantsResult
	if err := json.Unmarshal(l.do(opAnswers, map[string]any{"repo_root": repo, "channel_id": roomTarget}).Body, &byChannel); err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, byChannel.Answers); !slices.Equal(ids, []string{"c1"}) {
		t.Fatalf("first opAnswers(channel) = %v, want [c1]", ids)
	}

	var room roomsResult
	if err := json.Unmarshal(l.do(opRooms, map[string]any{"room": roomTarget, "channels": []string{roomAlertChan}}).Body, &room); err != nil {
		t.Fatal(err)
	}
	if room.ChannelID != roomAlertChan || room.ThreadTS != rootTS {
		t.Fatalf("first opRooms = %+v, want %s/%s", room, roomAlertChan, rootTS)
	}

	var chInfo channelInfo
	if err := json.Unmarshal(l.do(opChannelInfo, map[string]string{"channel_id": roomAlertChan}).Body, &chInfo); err != nil {
		t.Fatal(err)
	}
	if chInfo.ID != roomAlertChan {
		t.Fatalf("first opChannelInfo = %+v, want %s", chInfo, roomAlertChan)
	}

	var peer dmPeerResult
	if err := json.Unmarshal(l.do(opDMPeer, map[string]string{"channel_id": roomAlertChan}).Body, &peer); err != nil {
		t.Fatal(err)
	}
	if peer.Peer != "" || peer.OwnDM != "D"+testUser {
		t.Fatalf("first opDMPeer = %+v, want empty peer and own_dm D%s", peer, testUser)
	}

	l.refused(opAnswers, map[string]any{"repo_root": repo}, "exactly one of tag or channel_id")
	l.refused(opAnswers, map[string]any{"repo_root": repo, "tag": "t", "channel_id": roomTarget}, "exactly one of tag or channel_id")
}

func TestResolveStoreDirFollowsCCNotesStorageBinding(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	bound := filepath.Join(root, "storage")
	repoGit := initFakeGitRepo(t, repo)
	boundGit := initFakeGitRepo(t, bound)
	if err := os.WriteFile(filepath.Join(repoGit, "config"), []byte("[core]\n\tbare = false\n[cc-notes]\n\tstorage = "+bound+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, ok := resolveStoreDir(repo)
	if !ok {
		t.Fatal("resolveStoreDir returned false")
	}
	want, err := filepath.EvalSymlinks(boundGit)
	if err != nil {
		want = boundGit
	}
	if got != want {
		t.Fatalf("store dir = %q, want %q", got, want)
	}
}

func TestGrantingChannelsExcludesRevokedSubtaggedAndBoardAnswers(t *testing.T) {
	t.Parallel()
	rows := []map[string]any{
		{"id": "1", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0GRANTED01"}},
		{"id": "2", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0REVOKED01"}},
		{"id": "3", "updated_at": "2026-10-16T11:00:00Z", "tags": []string{"slack-revoke:C0REVOKED01"}},
		{"id": "4", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:C0SUBTAG001", "slack-grant:C0SUBTAG001/threads"}},
		{"id": "5", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"board-answer", "slack-grant:C0BOARD0001"}},
		{"id": "6", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-grant:solved"}},
		{"id": "7", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"slack-revoke:C0REVOKEONLY"}},
	}
	raws := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		raws = append(raws, b)
	}
	got := grantingChannels(raws)
	if !slices.Equal(got, []string{"C0GRANTED01"}) {
		t.Fatalf("grantingChannels = %v, want [C0GRANTED01]", got)
	}
}

func TestStoreStampIgnoresNonAnswerWrites(t *testing.T) {
	t.Parallel()
	gitDir := initFakeGitRepo(t, filepath.Join(t.TempDir(), "repo"))
	stampPath := filepath.Join(gitDir, "cc-notes-managed", "answers.stamp")
	if err := os.WriteFile(stampPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		filepath.Join(gitDir, "refs", "heads"),
		filepath.Join(gitDir, "refs", "cc-notes-source-v2"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	sourceLive := filepath.Join(gitDir, "refs", "heads", "cc-notes-source-live-v2")
	sourceHead := filepath.Join(gitDir, "refs", "cc-notes-source-v2", "head")
	packedRefs := filepath.Join(gitDir, "packed-refs")
	answerRef := filepath.Join(gitDir, "refs", "cc-notes", "answers", "a1")
	for path, body := range map[string]string{
		sourceLive: "1111111111111111111111111111111111111111\n",
		sourceHead: "1111111111111111111111111111111111111111\n",
		packedRefs: "1111111111111111111111111111111111111111 refs/cc-notes/notes/n1\n",
		answerRef:  "1111111111111111111111111111111111111111\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	before := storeStamp(gitDir)
	if before == "" {
		t.Fatal("storeStamp returned empty string")
	}

	authorityDB := filepath.Join(gitDir, "cc-notes-managed", "authority-v3.db")
	extraDB := filepath.Join(gitDir, "cc-notes-managed", "extra.db")
	for path, body := range map[string]string{
		authorityDB: "note-and-task-write-payload",
		extraDB:     "another-db",
		sourceLive:  "2222222222222222222222222222222222222222\n",
		sourceHead:  "3333333333333333333333333333333333333333\n",
		packedRefs:  "4444444444444444444444444444444444444444 refs/cc-notes/tasks/t1\n",
		answerRef:   "5555555555555555555555555555555555555555\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if after := storeStamp(gitDir); after != before {
		t.Fatalf("non-answer write changed stamp: %q -> %q", before, after)
	}
}

func TestStoreStampChangesOnNanosecondTouch(t *testing.T) {
	t.Parallel()
	gitDir := initFakeGitRepo(t, filepath.Join(t.TempDir(), "repo"))
	stampPath := filepath.Join(gitDir, "cc-notes-managed", "answers.stamp")
	if err := os.WriteFile(stampPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t0 := time.Unix(1700000000, 100000000)
	if err := os.Chtimes(stampPath, t0, t0); err != nil {
		t.Fatal(err)
	}
	before := storeStamp(gitDir)

	t1 := t0.Add(time.Nanosecond)
	if err := os.Chtimes(stampPath, t1, t1); err != nil {
		t.Fatal(err)
	}
	if after := storeStamp(gitDir); after == before {
		t.Fatalf("nanosecond touch left stamp unchanged: %q", before)
	}
}

func TestStoreStampMissingAnswersStampStableAndCreationChangesIt(t *testing.T) {
	t.Parallel()
	gitDir := initFakeGitRepo(t, filepath.Join(t.TempDir(), "repo"))
	first := storeStamp(gitDir)
	second := storeStamp(gitDir)
	if first == "" {
		t.Fatal("storeStamp returned empty string when answers.stamp is missing")
	}
	if first != second {
		t.Fatalf("missing answers.stamp was not stable: %q vs %q", first, second)
	}

	stampPath := filepath.Join(gitDir, "cc-notes-managed", "answers.stamp")
	if err := os.WriteFile(stampPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if created := storeStamp(gitDir); created == first {
		t.Fatalf("creating answers.stamp left stamp unchanged: %q", first)
	}
}

func TestStoreStampChangesWhenResolvedCCNBinarySwapsBehindSymlink(t *testing.T) {
	root := t.TempDir()
	gitDir := initFakeGitRepo(t, filepath.Join(root, "repo"))
	binDir := filepath.Join(root, "bin")
	v1Dir := filepath.Join(root, "v1")
	v2Dir := filepath.Join(root, "v2")
	for _, dir := range []string{binDir, v1Dir, v2Dir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	v1Bin := filepath.Join(v1Dir, "ccn")
	v2Bin := filepath.Join(v2Dir, "ccn")
	ts := time.Unix(1700000000, 0)
	for _, bin := range []string{v1Bin, v2Bin} {
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(bin, ts, ts); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(binDir, "ccn")
	if err := os.Symlink(v1Bin, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir)

	before := storeStamp(gitDir)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2Bin, link); err != nil {
		t.Fatal(err)
	}
	after := storeStamp(gitDir)
	if after == before {
		t.Fatalf("swapping ccn binary behind symlink left stamp unchanged: %q", before)
	}
	if again := storeStamp(gitDir); again != after {
		t.Fatalf("stamp after swap was not stable: %q vs %q", after, again)
	}
}

func TestAnswerCacheForChannelMatchesOwnerHashNames(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)

	c := newAnswerCache()
	c.run = func(_ context.Context, _ string) ([]byte, error) {
		return json.Marshal([]map[string]any{
			{"id": "id1", "title": "By ID", "body": "Post updates in C0APPFOLLOW", "updated_at": "2026-10-16T10:00:00Z", "tags": []string{"scope:durable"}},
			{"id": "cur", "title": "By name", "body": "Share it in #app-followers.", "updated_at": "2026-10-16T10:01:00Z", "tags": []string{"from:owner", "scope:durable"}},
			{"id": "mixed", "title": "Mixed case", "body": "Also post in #App-Followers!", "updated_at": "2026-10-16T10:02:00Z", "tags": []string{"from:owner", "scope:durable"}},
			{"id": "prev", "title": "Former name", "body": "Share it in #app-updates", "updated_at": "2026-10-16T10:03:00Z", "tags": []string{"from:owner", "scope:durable"}},
			{"id": "prefix", "title": "Hyphen sibling", "body": "Share it in #app-followers-archive", "updated_at": "2026-10-16T10:04:00Z", "tags": []string{"from:owner", "scope:durable"}},
			{"id": "anchor", "title": "URL fragment", "body": "See https://example.com/doc#app-followers", "updated_at": "2026-10-16T10:05:00Z", "tags": []string{"from:owner", "scope:durable"}},
			{"id": "nonowner", "title": "Not owner", "body": "Share it in #app-followers", "updated_at": "2026-10-16T10:06:00Z", "tags": []string{"scope:durable"}},
			{"id": "both", "title": "ID and name", "body": "Use C0APPFOLLOW (#app-followers)", "updated_at": "2026-10-16T10:07:00Z", "tags": []string{"from:owner", "scope:durable"}},
		})
	}

	got, err := c.forChannel(t.Context(), repo, "C0APPFOLLOW", "app-followers", "app-updates")
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, got); !slices.Equal(ids, []string{"id1", "cur", "mixed", "prev", "both"}) {
		t.Fatalf("forChannel with names = %v, want [id1 cur mixed prev both]", ids)
	}

	idOnly, err := c.forChannel(t.Context(), repo, "C0APPFOLLOW")
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, idOnly); !slices.Equal(ids, []string{"id1", "both"}) {
		t.Fatalf("forChannel without names = %v, want [id1 both]", ids)
	}

	byText, err := c.forChannel(t.Context(), repo, "#app-followers")
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, byText); !slices.Equal(ids, []string{"cur", "nonowner", "both"}) {
		t.Fatalf("forChannel(#app-followers) = %v, want [cur nonowner both]", ids)
	}
}

func TestAnswerCacheForPlaceRanksAndBounds(t *testing.T) {
	t.Parallel()
	repo := filepath.Join(t.TempDir(), "repo")
	initFakeGitRepo(t, repo)

	rows := make([]map[string]any, 0, 13)
	rows = append(rows,
		map[string]any{"id": "dm-match", "title": "Cache rollout?", "body": "Post the cache migration rollout summary in D0OWNDM0001", "updated_at": "2026-10-01T00:00:00Z", "tags": []string{"from:owner", "scope:durable"}},
		map[string]any{"id": "peer-match", "title": "Notify owner", "body": "Tell U0OWNER0001 when done", "retrieval_text": "cache migration", "updated_at": "2026-10-01T00:01:00Z", "tags": []string{"from:owner", "scope:durable"}},
		map[string]any{"id": "both-dm", "title": "DM note", "body": "D0OWNDM0001 for U0OWNER0001", "updated_at": "2026-10-16T10:08:00Z", "tags": []string{"from:owner"}},
		map[string]any{"id": "tag-peer", "title": "Peer grant", "body": "Allowed", "updated_at": "2026-10-16T10:09:00Z", "tags": []string{"slack-grant:U0OWNER0001"}},
		map[string]any{"id": "other-chan", "title": "Other", "body": "Post the cache migration rollout summary in C0OTHER0001", "updated_at": "2026-10-16T10:10:00Z", "tags": []string{"from:owner"}},
	)
	for i := range 8 {
		rows = append(rows, map[string]any{
			"id":         fmt.Sprintf("noise-%d", i),
			"title":      "Billing check",
			"body":       "Hold billing alert in D0OWNDM0001",
			"updated_at": fmt.Sprintf("2026-10-16T10:%02d:00Z", i),
			"tags":       []string{"from:owner", "scope:ephemeral"},
		})
	}

	c := newAnswerCache()
	c.run = func(_ context.Context, _ string) ([]byte, error) {
		return json.Marshal(rows)
	}

	all, ranked, err := c.forPlace(t.Context(), repo, []string{"D0OWNDM0001", "U0OWNER0001"}, nil, "cache migration rollout summary", 5)
	if err != nil {
		t.Fatal(err)
	}
	wantAll := []string{"dm-match", "peer-match", "noise-0", "noise-1", "noise-2", "noise-3", "noise-4", "noise-5", "noise-6", "noise-7", "both-dm", "tag-peer"}
	if ids := answerIDs(t, all); !slices.Equal(ids, wantAll) {
		t.Fatalf("all = %v, want %v", ids, wantAll)
	}
	if ids := answerIDs(t, ranked); !slices.Equal(ids, []string{"dm-match", "peer-match", "tag-peer", "both-dm", "noise-7"}) {
		t.Fatalf("ranked = %v, want [dm-match peer-match tag-peer both-dm noise-7]", ids)
	}

	allEmpty, emptyQuery, err := c.forPlace(t.Context(), repo, []string{"D0OWNDM0001", "U0OWNER0001"}, nil, "", 3)
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, allEmpty); !slices.Equal(ids, wantAll) {
		t.Fatalf("allEmpty = %v, want %v", ids, wantAll)
	}
	if ids := answerIDs(t, emptyQuery); !slices.Equal(ids, []string{"noise-7", "both-dm", "tag-peer"}) {
		t.Fatalf("emptyQuery = %v, want [noise-7 both-dm tag-peer]", ids)
	}

	allUnmatched, unmatched, err := c.forPlace(t.Context(), repo, []string{"D0OWNDM0001", "U0OWNER0001"}, nil, "unmatched", 5)
	if err != nil {
		t.Fatal(err)
	}
	if ids := answerIDs(t, allUnmatched); !slices.Equal(ids, wantAll) {
		t.Fatalf("allUnmatched = %v, want %v", ids, wantAll)
	}
	if ids := answerIDs(t, unmatched); !slices.Equal(ids, []string{"tag-peer", "both-dm", "noise-7", "noise-6", "noise-5"}) {
		t.Fatalf("unmatched = %v, want [tag-peer both-dm noise-7 noise-6 noise-5]", ids)
	}
}
