package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/yasyf/cc-interact/agent"
)

func prRow(number int) cardRow {
	return cardRow{ID: fmt.Sprintf("pg:%d:abc1234", number), Text: fmt.Sprintf("*app PR %d* Fix login", number), Buttons: []string{"Approve", "Hold"}}
}

func prRows(n int) []cardRow {
	rows := make([]cardRow, 0, n)
	for i := range n {
		rows = append(rows, prRow(41+i))
	}
	return rows
}

func groupCard(rows ...cardRow) statusCard {
	return statusCard{Status: "needs_you", Title: "Login", Body: "People can sign in again.", Group: "pg:login", Rows: rows}
}

func failingPresent(t *testing.T, reason string) {
	t.Helper()
	bin := t.TempDir()
	message := filepath.Join(bin, "reason")
	if err := os.WriteFile(message, []byte(reason), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\ncat > /dev/null\ncat '" + message + "' >&2\nexit 1\n"
	if err := os.WriteFile(filepath.Join(bin, presentBinary), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func rowTap(c postedCard, row cardRow, button, n int) cardActionPush {
	return cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: fmt.Sprintf("%s%d:%s", cardRowAction, button, row.ID), Value: string(mustJSON(askTap{ID: row.ID, Label: row.Buttons[button]})),
		ActionTS: fmt.Sprintf("%d.%06d", time.Now().Unix(), n), Seq: fmt.Sprintf("001800000100000-abcd%04d", n)}
}

func TestGroupCardRowsCarryTheirOwnButtonsAndShowTheirAnswer(t *testing.T) {
	card := groupCard(prRow(41), prRow(42))
	if err := card.check(time.Now(), false, ""); err != nil {
		t.Fatalf("a well-formed group card: %v", err)
	}
	at := time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC)
	blocks := card.replyBlocks(cardView{at: at, now: at, answers: map[string]askAnswer{"pg:42:abc1234": {At: at, Label: "Hold"}}})
	buttons := cardButtons(t, blocks)
	got := make([]string, 0, len(buttons))
	for _, b := range buttons {
		got = append(got, b.ActionID+"="+b.Text.Text)
		if k, ok := (cardActionPush{ActionID: b.ActionID, Value: b.Value}).tap(); !ok || !k.Row || k.ID != "pg:41:abc1234" || k.Label != b.Text.Text {
			t.Fatalf("tap on %s = %+v, %v; want a row tap naming the row and its button", b.ActionID, k, ok)
		}
	}
	if want := []string{cardRowAction + "0:pg:41:abc1234=Approve", cardRowAction + "1:pg:41:abc1234=Hold"}; !slices.Equal(got, want) {
		t.Fatalf("buttons = %q, want the open row's own buttons and none on the answered row or for Ack and Pause", got)
	}
	if raw := blocksJSON(t, blocks); !strings.Contains(raw, "*app PR 42* Fix login\\n✓ *Hold* · answered") {
		t.Fatalf("blocks %s, want the answered row to keep its text and show its answer", raw)
	}
	if merged := card.merged(card); merged.Group != "" || merged.Rows != nil {
		t.Fatal("the root card kept the group's rows")
	}
}

func TestGroupCardEditsInPlaceAndAnEmptyGroupIsNeverPosted(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	var skipped map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": groupCard()}).Body, &skipped); err != nil {
		t.Fatal(err)
	}
	if len(l.slack.sent()) != 0 || skipped["ts"] != "" {
		t.Fatalf("an empty group never posted was posted: %+v, result %v", l.slack.sent(), skipped)
	}
	c := postWaiting(t, l, groupCard(prRow(41), prRow(42)))
	posts := len(l.slack.sent())
	again := postWaiting(t, l, groupCard(prRow(42)))
	if again.ts != c.ts || len(l.slack.sent()) != posts {
		t.Fatalf("a re-push posted %d messages at %s, want the group's card at %s edited", len(l.slack.sent())-posts, again.ts, c.ts)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || strings.Contains(edits[len(edits)-1], "PR 41") {
		t.Fatalf("card edits %v, want the answered row gone", edits)
	}
	done := groupCard()
	done.Status, done.Body = "done", "Every pull request here has your answer."
	if emptied := postWaiting(t, l, done); emptied.ts != c.ts {
		t.Fatalf("an emptied group posted at %s, want its card at %s edited", emptied.ts, c.ts)
	}
}

func TestAKeyedCardRedrawsTheCardWithItsKeyInPlace(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	card := statusCard{Status: "info", Title: "The relay fix", Body: "Checks are running.", Key: "r1"}
	c := postWaiting(t, l, card)
	posts := len(l.slack.sent())
	card.Status, card.Body = "done", "Checks passed."
	if again := postWaiting(t, l, card); again.ts != c.ts || len(l.slack.sent()) != posts {
		t.Fatalf("a re-post posted %d messages at %s, want the card at %s edited", len(l.slack.sent())-posts, again.ts, c.ts)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "Checks passed.") {
		t.Fatalf("card edits %v, want the new body drawn over the old card", edits)
	}
	card.Key = "r2"
	if other := postWaiting(t, l, card); other.ts == c.ts || len(l.slack.sent()) != posts+1 {
		t.Fatalf("another key posted at %s with %d new messages, want one card of its own", other.ts, len(l.slack.sent())-posts)
	}
}

func TestAGroupCardThatGainsARowPostsAtTheBottomAndDeletesItsEarlierCard(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, groupCard(prRow(41)))
	posts := len(l.slack.sent())
	fresh := postWaiting(t, l, groupCard(prRow(41), prRow(42)))
	if fresh.ts == c.ts || len(l.slack.sent()) != posts+1 {
		t.Fatalf("a group gaining a row posted %d messages at %s, want one new message below the card at %s", len(l.slack.sent())-posts, fresh.ts, c.ts)
	}
	if !slices.ContainsFunc(l.slack.deleted(), func(d fakeEdit) bool { return d.ts == c.ts }) {
		t.Fatalf("deletes %+v, want the superseded card at %s gone", l.slack.deleted(), c.ts)
	}
	if again := postWaiting(t, l, groupCard(prRow(42))); again.ts != fresh.ts {
		t.Fatalf("a re-push with no new row posted at %s, want the card at %s edited", again.ts, fresh.ts)
	}
}

func TestRowTapDecidesOnTheBoardInsteadOfSteeringTheSession(t *testing.T) {
	calls := fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	row := prRow(41)
	c := postWaiting(t, l, groupCard(row, prRow(42)))
	l.tap(c.id, rowTap(c, row, 0, 500))
	got := presentCalls(t, calls)
	for _, part := range []string{testSession + " slack-sync decided --session " + testSession, `"row":"pg:41:abc1234"`, `"label":"Approve"`,
		`"permalink":` + string(mustJSON(c.url()))} {
		if !strings.Contains(got, part) {
			t.Fatalf("cc-present calls %q lack %s", got, part)
		}
	}
	if steer := l.inject(agent.TopLevel); steer != "" {
		t.Fatalf("a row tap steered the session %q; the board reports it", steer)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *Approve* · answered") ||
		!strings.Contains(edits[len(edits)-1], cardRowAction+"0:pg:42:abc1234") {
		t.Fatalf("card edits %v, want the tapped row answered and the other row still asking", edits)
	}
	l.tap(c.id, rowTap(c, row, 1, 501))
	if again := strings.TrimPrefix(presentCalls(t, calls), got); again != "" {
		t.Fatalf("a second tap on an answered row reached the board: %q", again)
	}
}

func noBoardRetries(a *app) { a.poller.boardRetries = nil }

func TestRowTapTheBoardRefusesShowsWhyAndLeavesTheRowOpen(t *testing.T) {
	failingPresent(t, `verdict head "abc1234" is not the row's head "def5678"`)
	l := startDaemon(t, noBoardRetries)
	loggedIn(t, l)
	row := prRow(41)
	c := postWaiting(t, l, groupCard(row))
	l.tap(c.id, rowTap(c, row, 0, 510))
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "did not reach the board") ||
		!strings.Contains(edits[len(edits)-1], "is not the row's head") || !strings.Contains(edits[len(edits)-1], cardRowAction+"0:"+row.ID) {
		t.Fatalf("card edits %v, want the refusal shown above the row's buttons, still tappable", edits)
	}
	if _, done := l.app.cards.answer(c.id.DMChannelID, c.thread, row.ID); done {
		t.Fatal("a row the board refused reads as answered")
	}
}

func TestRowTapRetriesTheBoardUntilItTakesTheVerdict(t *testing.T) {
	bin := t.TempDir()
	calls, failed := filepath.Join(bin, "calls"), filepath.Join(bin, "failed")
	body := "#!/bin/sh\nif [ ! -e '" + failed + "' ]; then touch '" + failed + "'; cat > /dev/null; echo 'no cc-present artifact for session' >&2; exit 1; fi\n{ echo \"$*\"; cat; echo; } >> '" + calls + "'\n"
	if err := os.WriteFile(filepath.Join(bin, presentBinary), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	l := startDaemon(t, func(a *app) { a.poller.boardRetries = []time.Duration{time.Millisecond} })
	loggedIn(t, l)
	row := prRow(41)
	c := postWaiting(t, l, groupCard(row))
	l.tap(c.id, rowTap(c, row, 0, 530))
	if got := presentCalls(t, calls); !strings.Contains(got, "slack-sync decided") || !strings.Contains(got, `"row":"pg:41:abc1234"`) {
		t.Fatalf("cc-present calls %q, want the retry to carry the tap to the board", got)
	}
	if _, done := l.app.cards.answer(c.id.DMChannelID, c.thread, row.ID); !done {
		t.Fatal("a tap the board took on its retry reads as unanswered")
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || strings.Contains(edits[len(edits)-1], "did not reach the board") || !strings.Contains(edits[len(edits)-1], "✓ *Approve* · answered") {
		t.Fatalf("card edits %v, want the row answered with no warning", edits)
	}
}

func prCardRow() cardRow {
	return cardRow{ID: testWaits, Buttons: []string{"Approve", "Hold"}, PRCard: true, PR: &cardPR{URL: tapPR41[0], Surprise: "Chats load faster.", Plan: "Checked."}}
}

func TestAPRCardRowTapAppliesThroughTheCardCommandNotTheBoard(t *testing.T) {
	calls := fakePresent(t)
	cmd := fakeCardCommand(t, []string{"acme/app#41"}, mergeRowCard())
	l, _ := cardingDaemon(t, cmd.argv, "acme/app#41")
	row := prCardRow()
	c := postWaiting(t, l, groupCard(row, prRow(42)))
	l.tap(c.id, rowTap(c, row, 0, 500))
	if got := cmd.requests(t); !slices.ContainsFunc(got, func(ask string) bool {
		return strings.Contains(ask, `"answer"`) && strings.Contains(ask, `"waits":"`+testWaits+`"`) && strings.Contains(ask, `"label":"Approve"`) && strings.Contains(ask, `"repo":"acme/app"`)
	}) {
		t.Fatalf("card command asked %v, want his Approve on the PR", got)
	}
	if onBoard := presentCalls(t, calls); onBoard != "" {
		t.Fatalf("a PR card row reached the board: %q", onBoard)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *Approve* · answered") ||
		!strings.Contains(edits[len(edits)-1], cardRowAction+"0:pg:42:abc1234") {
		t.Fatalf("card edits %v, want the tapped row answered and the other row still asking", edits)
	}
}

func TestARefusedPRCardRowAsksAgainWithNoLine(t *testing.T) {
	cmd, _ := refusingCardCommand(t, "#41 moved to 09b10f1 since the card asked "+testWaits, mergeRowCard())
	l, _ := cardingDaemon(t, cmd.argv, "acme/app#41")
	row := prCardRow()
	c := postWaiting(t, l, groupCard(row))
	l.tap(c.id, rowTap(c, row, 0, 500))
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || strings.Contains(edits[len(edits)-1], "did not count") || !strings.Contains(edits[len(edits)-1], cardRowAction+"0:") {
		t.Fatalf("card edits %v, want the row asking again with no line", edits)
	}
	asked := len(answersOf(cmd.requests(t)))
	l.tap(c.id, rowTap(c, row, 0, 501))
	if got := len(answersOf(cmd.requests(t))); got != asked+1 {
		t.Fatalf("a second tap after a refusal asked %d times, want %d", got, asked+1)
	}
}

func TestAGroupCardCarriesMorePRRowsOnlyWhileTheirWordsAndBlocksFit(t *testing.T) {
	short := make([]cardRow, 0, 15)
	long := make([]cardRow, 0, 15)
	for number := range 15 {
		row := prCardRow()
		row.ID = fmt.Sprintf("merge:%d:e718a74", number)
		pr := *row.PR
		pr.Surprise = strings.Repeat("words ", 30)
		row.PR = &pr
		short = append(short, row)
		wide := pr
		wide.Surprise = strings.Repeat("words ", 200)
		row.PR = &wide
		long = append(long, row)
	}
	card := groupCard(short...)
	if err := card.check(time.Now(), false, ""); err != nil {
		t.Fatalf("15 short PR rows: %v", err)
	}
	at := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	if blocks := card.replyBlocks(cardView{at: at, now: at}); len(blocks) > cardMaxBlocks {
		t.Fatalf("15 short PR rows draw %d blocks, past Slack's %d", len(blocks), cardMaxBlocks)
	}
	if err := groupCard(long...).check(time.Now(), false, ""); err == nil {
		t.Fatal("15 PR rows past the visible limit were accepted")
	}
	if err := groupCard(long[:cardMaxPRRows]...).check(time.Now(), false, ""); err != nil {
		t.Fatalf("%d PR rows of any length up to the block limit: %v", cardMaxPRRows, err)
	}
}

func TestAPRCardRowNeedsAPR(t *testing.T) {
	row := prRow(41)
	row.PRCard = true
	if err := groupCard(row).check(time.Now(), false, ""); err == nil {
		t.Fatal("a row answering as a PR card with no PR was accepted")
	}
}

type cardDeleteResult struct {
	Deleted int `json:"deleted"`
	Folded  int `json:"folded"`
}

func cardDeleted(t *testing.T, l *liveDaemon, waits string, first postedCard, want ...postedCard) {
	t.Helper()
	var res cardDeleteResult
	if err := json.Unmarshal(l.do(opCardDelete, map[string]any{"waits": waits, "url": first.url()}).Body, &res); err != nil || res.Deleted != len(want) || res.Folded != 0 {
		t.Fatalf("card-delete = %+v, %v; want its %d pages deleted and 0 folded", res, err, len(want))
	}
	gone := make([]string, 0, len(want))
	for _, d := range l.slack.deleted() {
		gone = append(gone, d.ts)
	}
	wanted := make([]string, 0, len(want))
	for _, w := range want {
		wanted = append(wanted, w.ts)
	}
	if !slices.Equal(slices.Sorted(slices.Values(gone)), slices.Sorted(slices.Values(wanted))) {
		t.Fatalf("deleted %q, want only the card's pages %q", gone, wanted)
	}
	l.app.cards.mu.Lock()
	_, kept := l.app.cards.liveMessage(first.id.DMChannelID, first.ts)
	l.app.cards.mu.Unlock()
	if kept != nil {
		t.Fatal("cc-slack kept the card after deleting it")
	}
	deletesBefore := l.slack.callCount("chat.delete")
	if got := deleteCardCount(t, l, waits, first.url()); got != 1 {
		t.Fatalf("second card-delete deleted %d, want 1 for the already-gone card", got)
	}
	if got := l.slack.callCount("chat.delete"); got != deletesBefore {
		t.Fatalf("second card-delete called chat.delete %d times, want 0 when already gone", got-deletesBefore)
	}
}

func deleteCardResult(t *testing.T, l *liveDaemon, waits, link string) cardDeleteResult {
	t.Helper()
	var res cardDeleteResult
	if err := json.Unmarshal(l.do(opCardDelete, map[string]any{"waits": waits, "url": link}).Body, &res); err != nil {
		t.Fatalf("card-delete %s: %v", link, err)
	}
	return res
}

func deleteCardCount(t *testing.T, l *liveDaemon, waits, link string) int {
	t.Helper()
	res := deleteCardResult(t, l, waits, link)
	if res.Folded != 0 {
		t.Fatalf("card-delete %s folded %d, want 0", link, res.Folded)
	}
	return res.Deleted
}

func slackMessage(l *liveDaemon, channel, ts string) (slack.Message, bool) {
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	at := slices.IndexFunc(l.slack.channels[channel], func(m slack.Message) bool { return m.Timestamp == ts })
	if at < 0 {
		return slack.Message{}, false
	}
	return l.slack.channels[channel][at], true
}

func forgetAllCards(l *liveDaemon) {
	l.app.cards.mu.Lock()
	clear(l.app.cards.threads)
	l.app.cards.mu.Unlock()
}

func TestCardDeleteFallbackDeletesForgottenCardsOfEveryShape(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)

	settledTS := "1793000001.000100"
	settledBlocks := mergeCard().replyBlocks(cardView{at: at, now: at.Add(time.Hour), tapped: "✓ *Hold* · answered 12:00pm"})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: settledTS, User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
		Blocks: slack.Blocks{BlockSet: settledBlocks},
	}})

	groupTS := "1793000002.000100"
	row := prRow(41)
	groupBlocks := groupCard(row).replyBlocks(cardView{at: at, now: at, answers: map[string]askAnswer{row.ID: {At: at, Label: "Approve"}}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: groupTS, User: id.BotUserID, BotID: id.BotID, Text: "Login",
		Blocks: slack.Blocks{BlockSet: groupBlocks},
	}})

	parentTS := "1793000003.000100"
	replyTS := "1793000003.000200"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Thread parent"}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: replyTS, ThreadTimestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
		Blocks: slack.Blocks{BlockSet: settledBlocks},
	}})

	open := postWaiting(t, l, mergeCard())

	forgetAllCards(l)

	cases := []struct {
		name, waits, link, ts string
	}{
		{"open waiting card", "step-3:merge", open.url(), open.ts},
		{"settled waiting card", "step-3:merge", id.permalink(id.DMChannelID, settledTS, ""), settledTS},
		{"answered group card", "pg:login", id.permalink(id.DMChannelID, groupTS, ""), groupTS},
		{"thread reply card", "step-3:merge", id.permalink(id.DMChannelID, replyTS, parentTS), replyTS},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := len(l.slack.deleted())
			if got := deleteCardCount(t, l, tc.waits, tc.link); got != 1 {
				t.Fatalf("deleted %d, want 1", got)
			}
			deleted := l.slack.deleted()[before:]
			if len(deleted) != 1 || deleted[0].channelID != id.DMChannelID || deleted[0].ts != tc.ts {
				t.Fatalf("Slack deletes = %+v, want %s/%s", deleted, id.DMChannelID, tc.ts)
			}
		})
	}
}

func TestCardDeleteFallbackCountsGoneCardsAsDeleted(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	earlierTS := "1793000000.000100"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: earlierTS, User: testUser, Text: "Earlier human line"}})

	missingTS := "1793000000.000500"
	if got := deleteCardCount(t, l, "old-card", id.permalink(id.DMChannelID, missingTS, "")); got != 1 {
		t.Fatalf("missing card deleted %d, want 1", got)
	}
	if got := l.slack.callCount("chat.delete"); got != 0 {
		t.Fatalf("missing card called chat.delete %d times, want 0", got)
	}

	tombstoneTS := "1793000001.000100"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: tombstoneTS, SubType: "tombstone", Text: "This message was deleted."}})
	if got := deleteCardCount(t, l, "old-card", id.permalink(id.DMChannelID, tombstoneTS, "")); got != 1 {
		t.Fatalf("tombstone deleted %d, want 1", got)
	}
	if got := l.slack.callCount("chat.delete"); got != 0 {
		t.Fatalf("tombstone called chat.delete %d times, want 0", got)
	}

	l.slack.fail(repliesOf("C0GONE", "1793000002.000100"), slack.SlackErrorResponse{Err: "channel_not_found"})
	if got := deleteCardCount(t, l, "old-card", id.permalink("C0GONE", "1793000002.000100", "")); got != 1 {
		t.Fatalf("channel_not_found deleted %d, want 1", got)
	}

	l.slack.fail(repliesOf(id.DMChannelID, "1793000003.000100"), slack.SlackErrorResponse{Err: "thread_not_found"})
	if got := deleteCardCount(t, l, "old-card", id.permalink(id.DMChannelID, "1793000003.000200", "1793000003.000100")); got != 1 {
		t.Fatalf("thread_not_found deleted %d, want 1", got)
	}

	l.slack.fail(repliesOf(id.DMChannelID, "1793000003.000300"), slack.SlackErrorResponse{Err: "thread_not_found"})
	if got := deleteCardCount(t, l, "old-card", id.permalink(id.DMChannelID, "1793000003.000300", "")); got != 1 {
		t.Fatalf("thread_not_found without thread param deleted %d, want 1", got)
	}

	racedTS := "1793000004.000100"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: racedTS, User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
		Blocks: slack.Blocks{BlockSet: []slack.Block{header("Merge #41 now?"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Hold* · answered 12:00pm")}},
	}})
	l.slack.fail("chat.delete", slack.SlackErrorResponse{Err: "message_not_found"})
	if got := deleteCardCount(t, l, "old-card", id.permalink(id.DMChannelID, racedTS, "")); got != 1 {
		t.Fatalf("message_not_found on delete returned %d, want 1", got)
	}

	l.slack.fail(repliesOf("C0LOCKED", "1793000005.000100"), slack.SlackErrorResponse{Err: "not_in_channel"})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardDelete, mustJSON(map[string]any{
		"waits": "old-card", "url": id.permalink("C0LOCKED", "1793000005.000100", ""),
	})); err == nil || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("not_in_channel err = %v, want non-gone error", err)
	}
}

func TestCardDeleteFallbackDeletesThreadReplyWithoutThreadInPermalink(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	earlierTS := "1793000003.000050"
	parentTS := "1793000003.000100"
	replyTS := "1793000003.000200"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: earlierTS, User: testUser, Text: "Earlier top-level message"}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Thread parent"}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: replyTS, ThreadTimestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
		Blocks: slack.Blocks{BlockSet: mergeCard().replyBlocks(cardView{at: at, now: at.Add(time.Hour), tapped: "✓ *Hold* · answered 12:00pm"})},
	}})

	if got := deleteCardCount(t, l, "step-3:merge", id.permalink(id.DMChannelID, replyTS, "")); got != 1 {
		t.Fatalf("deleted %d, want 1", got)
	}
	deleted := l.slack.deleted()
	if len(deleted) != 1 || deleted[0].channelID != id.DMChannelID || deleted[0].ts != replyTS {
		t.Fatalf("Slack deletes = %+v, want only %s/%s", deleted, id.DMChannelID, replyTS)
	}
	if got := l.slack.callCount("chat.delete"); got != 1 {
		t.Fatalf("chat.delete calls = %d, want 1", got)
	}
	l.slack.mu.Lock()
	msgs := slices.Clone(l.slack.channels[id.DMChannelID])
	l.slack.mu.Unlock()
	if !slices.ContainsFunc(msgs, func(m slack.Message) bool { return m.Timestamp == earlierTS }) {
		t.Fatalf("earlier top-level message %s was removed; remaining = %+v", earlierTS, msgs)
	}
	if !slices.ContainsFunc(msgs, func(m slack.Message) bool { return m.Timestamp == parentTS }) {
		t.Fatalf("thread parent %s was removed; remaining = %+v", parentTS, msgs)
	}
}

func TestCardDeleteFallbackRefusesNonCardMessages(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	postMeta := slack.SlackMetadata{EventType: postEventType, EventPayload: map[string]any{"user_id": id.UserID}}

	cases := []struct {
		name, waits, wantErr string
		msg                  slack.Message
	}{
		{
			name: "human message", waits: "w1", wantErr: "not cc-slack",
			msg: slack.Message{Msg: slack.Msg{Timestamp: "1794000001.000100", User: testUser, Text: "Please remove it"}},
		},
		{
			name: "other bot message with card blocks", waits: "w1", wantErr: "not cc-slack",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000002.000100", User: "UOTHER", BotID: "BOTHER", Text: "Card",
				Blocks: slack.Blocks{BlockSet: []slack.Block{header("Card"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Yes*")}},
			}},
		},
		{
			name: "plain bot reply with post metadata", waits: "w1", wantErr: "not a cc-slack card",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000003.000100", User: id.BotUserID, BotID: id.BotID, Text: "All checks green.",
				Metadata: postMeta,
				Blocks:   slack.Blocks{BlockSet: []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, "All checks green.", false, false), nil, nil)}},
			}},
		},
		{
			name: "ccu post signed claude lane", waits: "w1", wantErr: "not a cc-slack card",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000004.000100", User: id.BotUserID, BotID: id.BotID, Username: "yasyf (claude · durable-agents)", Text: "Merge #41?",
				Metadata: postMeta,
				Blocks: slack.Blocks{BlockSet: []slack.Block{
					slack.NewActionBlock("dec-7", slack.NewButtonBlockElement("lane:answer:dec-7:1", "Merge", slack.NewTextBlockObject(slack.PlainTextType, "Merge", false, false))),
				}},
			}},
		},
		{
			name: "card copy in another thread", waits: "w1", wantErr: "card copy",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000005.000100", User: id.BotUserID, BotID: id.BotID, Text: "Answer it here:",
				Blocks: slack.Blocks{BlockSet: []slack.Block{
					header("Merge #41 now?"),
					mrkdwn(cardTagBlock, "12:00pm"),
					slack.NewActionBlock(cardCopyBlock+"-1794000000.000100", button(cardCopyAction+"1794000000.000100:"+cardWaitAction+"0:w1", "Hold")),
				}},
			}},
		},
		{
			name: "open card under a different waits id", waits: "w1", wantErr: "waits under",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000006.000100", User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
				Blocks: slack.Blocks{BlockSet: mergeCard().replyBlocks(cardView{at: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC), now: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)})},
			}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l.slack.add(id.DMChannelID, tc.msg)
			deletesBefore := l.slack.callCount("chat.delete")
			_, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardDelete, mustJSON(map[string]any{
				"waits": tc.waits, "url": id.permalink(id.DMChannelID, tc.msg.Timestamp, ""),
			}))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("card-delete err = %v, want %q", err, tc.wantErr)
			}
			if got := l.slack.callCount("chat.delete"); got != deletesBefore {
				t.Fatalf("refused message called chat.delete %d times, want 0", got-deletesBefore)
			}
		})
	}
}

func TestCardDeleteDeletesCardInAnotherChannelViaPermalinkChannel(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	otherChannel := "C0OPS"
	topTS := "1795000001.000100"
	replyTS := "1795000001.000200"
	settled := []slack.Block{header("Approve release?"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Approve* · answered 1:00pm")}
	l.slack.add(otherChannel, slack.Message{Msg: slack.Msg{
		Timestamp: topTS, User: id.BotUserID, BotID: id.BotID, Text: "Approve release?",
		Blocks: slack.Blocks{BlockSet: settled},
	}})
	l.slack.add(otherChannel, slack.Message{Msg: slack.Msg{
		Timestamp: replyTS, ThreadTimestamp: topTS, User: id.BotUserID, BotID: id.BotID, Text: "Approve release?",
		Blocks: slack.Blocks{BlockSet: settled},
	}})

	if got := deleteCardCount(t, l, "rel-1", id.permalink(otherChannel, replyTS, topTS)); got != 1 {
		t.Fatalf("thread card in %s deleted %d, want 1", otherChannel, got)
	}
	if got := deleteCardCount(t, l, "rel-2", id.permalink(otherChannel, topTS, "")); got != 1 {
		t.Fatalf("top card in %s deleted %d, want 1", otherChannel, got)
	}
	deleted := l.slack.deleted()
	if len(deleted) != 2 || deleted[0].channelID != otherChannel || deleted[0].ts != replyTS || deleted[1].channelID != otherChannel || deleted[1].ts != topTS {
		t.Fatalf("Slack deletes = %+v, want %s/%s then %s/%s", deleted, otherChannel, replyTS, otherChannel, topTS)
	}
}

func TestCardDeleteTakesThePagesRecordedForTheCardAndNoCardWhoseIDLooksLikeOne(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	page := func(group, parent string) postedCard {
		card := groupCard(prRow(41))
		card.Group, card.Parent = group, parent
		return postWaiting(t, l, card)
	}
	first, second, third := page("triage", "triage"), page("triage:2", "triage"), page("triage:3", "triage")
	page("triage:4", "triage:4")
	page("triage:4:2", "triage:4")
	page("triage-b", "triage-b")
	cardDeleted(t, l, "triage", first, first, second, third)
}

func TestCardDeleteTakesPagesPostedWithNoParentByTheirIDOnlyWhenNoneWasRecorded(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	page := func(group, parent string) postedCard {
		card := groupCard(prRow(41))
		card.Group, card.Parent = group, parent
		return postWaiting(t, l, card)
	}
	first, second, third := page("triage", ""), page("triage:2", ""), page("triage:3", "")
	page("triage:4", "triage:4")
	page("triage-b", "")
	cardDeleted(t, l, "triage", first, first, second, third)
}

func TestCardDeleteRetryAfterPartialMultiPageDeleteRemovesSurvivingPages(t *testing.T) {
	for _, tc := range []struct {
		name, parent string
	}{
		{"recorded parent", "triage"},
		{"parentless group", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			page := func(group, parent string) postedCard {
				card := groupCard(prRow(41))
				card.Group, card.Parent = group, parent
				return postWaiting(t, l, card)
			}
			first, second := page("triage", tc.parent), page("triage:2", tc.parent)
			other := page("triage:4", "triage:4")

			l.slack.fail("chat.delete", nil)
			l.slack.fail("chat.delete", slack.SlackErrorResponse{Err: "ratelimited"})
			if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardDelete, mustJSON(map[string]any{
				"waits": "triage", "url": first.url(),
			})); err == nil || !strings.Contains(err.Error(), "ratelimited") {
				t.Fatalf("first card-delete err = %v, want ratelimited", err)
			}
			deleted := l.slack.deleted()
			if len(deleted) != 1 || deleted[0].ts != first.ts {
				t.Fatalf("first card-delete deleted %+v, want only page 1 (%s)", deleted, first.ts)
			}

			if got := deleteCardCount(t, l, "triage", first.url()); got != 2 {
				t.Fatalf("retry card-delete deleted %d, want 2", got)
			}
			deleted = l.slack.deleted()
			if len(deleted) != 2 || deleted[1].ts != second.ts {
				t.Fatalf("after retry Slack deletes = %+v, want page 1 (%s) then page 2 (%s)", deleted, first.ts, second.ts)
			}
			l.app.cards.mu.Lock()
			_, keptFirst := l.app.cards.liveMessage(first.id.DMChannelID, first.ts)
			_, keptSecond := l.app.cards.liveMessage(second.id.DMChannelID, second.ts)
			_, keptOther := l.app.cards.liveMessage(other.id.DMChannelID, other.ts)
			l.app.cards.mu.Unlock()
			if keptFirst != nil || keptSecond != nil {
				t.Fatal("cc-slack still kept a deleted page after retry")
			}
			if keptOther == nil {
				t.Fatal("retry deleted an unrelated card")
			}

			deletesBefore := l.slack.callCount("chat.delete")
			if got := deleteCardCount(t, l, "triage", first.url()); got != 1 {
				t.Fatalf("third card-delete deleted %d, want 1 for the already-gone card", got)
			}
			if got := l.slack.callCount("chat.delete"); got != deletesBefore {
				t.Fatalf("third card-delete called chat.delete %d times, want 0 when already gone", got-deletesBefore)
			}
		})
	}
}

func TestAParentRidesOnlyAGroupCard(t *testing.T) {
	card := statusCard{Status: "done", Title: "Login", Parent: "triage"}
	if err := card.check(time.Now(), false, ""); err == nil {
		t.Fatal("a parent on a card with no group was accepted")
	}
	card.Group = "triage:2"
	if err := card.check(time.Now(), false, ""); err != nil {
		t.Fatalf("a group page naming its card: %v", err)
	}
	card.Parent = "triage/2"
	if err := card.check(time.Now(), false, ""); err == nil {
		t.Fatal("a parent id with a slash was accepted")
	}
}

func TestCardDeleteFoldsCardWithHumanReply(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": "http://127.0.0.1:7000/p/asks--ab12"})
	replyTS := "1800000099.000100"
	l.slack.add(c.id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: replyTS, ThreadTimestamp: c.ts, User: testUser, Text: "Wait on staging first",
	}})

	updatesBefore := l.slack.callCount("chat.update")
	deletesBefore := l.slack.callCount("chat.delete")
	got := deleteCardResult(t, l, "step-3:merge", c.url())
	if got != (cardDeleteResult{Deleted: 0, Folded: 1}) {
		t.Fatalf("card-delete = %+v, want {Deleted:0 Folded:1}", got)
	}
	if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 1 {
		t.Fatalf("chat.update calls = %d, want 1", updates)
	}
	if deletes := l.slack.callCount("chat.delete") - deletesBefore; deletes != 0 {
		t.Fatalf("chat.delete calls = %d, want 0", deletes)
	}

	msg, ok := slackMessage(l, c.id.DMChannelID, c.ts)
	if !ok {
		t.Fatal("folded card message was removed from Slack")
	}
	if len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
		t.Fatalf("folded blocks = %s, want one %s block", blocksJSON(t, msg.Blocks.BlockSet), cardFoldedBlock)
	}
	if buttons := cardButtons(t, msg.Blocks.BlockSet); len(buttons) != 0 {
		t.Fatalf("folded card kept %d buttons, want 0", len(buttons))
	}
	drawn := strings.Join(blockTexts(msg.Blocks), "\n")
	if strings.Contains(drawn, "\n") || !strings.Contains(drawn, "*Merge #41 now?*") || !strings.Contains(drawn, "✓ *Hold* · answered") {
		t.Fatalf("folded line = %q, want one line with title and answered pick", drawn)
	}
	reply, ok := slackMessage(l, c.id.DMChannelID, replyTS)
	if !ok || reply.ThreadTimestamp != c.ts || reply.Text != "Wait on staging first" {
		t.Fatalf("thread reply = %+v (found=%v), want it preserved under %s", reply, ok, c.ts)
	}

	l.app.cards.mu.Lock()
	_, kept := l.app.cards.liveMessage(c.id.DMChannelID, c.ts)
	l.app.cards.mu.Unlock()
	if kept != nil {
		t.Fatal("cc-slack kept the folded card in live-cards store")
	}

	updatesAfter := l.slack.callCount("chat.update")
	again := deleteCardResult(t, l, "step-3:merge", c.url())
	if again != (cardDeleteResult{Deleted: 0, Folded: 1}) {
		t.Fatalf("second card-delete = %+v, want {Deleted:0 Folded:1}", again)
	}
	if got := l.slack.callCount("chat.update"); got != updatesAfter {
		t.Fatalf("second card-delete called chat.update %d times, want 0", got-updatesAfter)
	}
}

func TestCardDeleteDeletesCardWithOnlyBotRepliesOrNoThread(t *testing.T) {
	cases := []struct {
		name    string
		replies func(id identity, cardTS string) []slack.Message
	}{
		{
			name: "only bot replies",
			replies: func(id identity, cardTS string) []slack.Message {
				return []slack.Message{
					{Msg: slack.Msg{Timestamp: "1800000099.000100", ThreadTimestamp: cardTS, User: id.BotUserID, BotID: id.BotID, Text: "Explanation from cc-slack"}},
					{Msg: slack.Msg{Timestamp: "1800000099.000200", ThreadTimestamp: cardTS, BotID: "B0OTHER", SubType: "bot_message", Text: "Bot status update"}},
				}
			},
		},
		{
			name:    "no thread",
			replies: func(identity, string) []slack.Message { return nil },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			c := postWaiting(t, l, mergeCard())
			for _, r := range tc.replies(c.id, c.ts) {
				l.slack.add(c.id.DMChannelID, r)
			}
			updatesBefore := l.slack.callCount("chat.update")
			got := deleteCardResult(t, l, "step-3:merge", c.url())
			if got != (cardDeleteResult{Deleted: 1, Folded: 0}) {
				t.Fatalf("card-delete = %+v, want {Deleted:1 Folded:0}", got)
			}
			if deletes := l.slack.callCount("chat.delete"); deletes != 1 {
				t.Fatalf("chat.delete calls = %d, want 1", deletes)
			}
			if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 0 {
				t.Fatalf("chat.update calls = %d, want 0", updates)
			}
			if _, ok := slackMessage(l, c.id.DMChannelID, c.ts); ok {
				t.Fatal("deleted card still present in Slack")
			}
			l.app.cards.mu.Lock()
			_, kept := l.app.cards.liveMessage(c.id.DMChannelID, c.ts)
			l.app.cards.mu.Unlock()
			if kept != nil {
				t.Fatal("cc-slack kept the deleted card")
			}
		})
	}
}

func TestCardDeleteFallbackFoldsForgottenCardWithHumanReply(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	row := prRow(41)

	cases := []struct {
		name, ts, replyTS, waits, text, want string
		blocks                               []slack.Block
	}{
		{
			name: "settled waiting card with undo button", ts: "1796000001.000100", replyTS: "1796000001.000200",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?* · ✓ *Hold* · answered 12:00pm",
			blocks: mergeCard().replyBlocks(cardView{
				at: at, now: at.Add(time.Minute), tapped: "✓ *Hold* · answered 12:00pm",
				answers: map[string]askAnswer{"step-3:merge": {At: at, Label: "Hold", UndoUntil: at.Add(cardUndoWindow)}},
			}),
		},
		{
			name: "withdrawn waiting card", ts: "1796000002.000100", replyTS: "1796000002.000200",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?* · *Withdrawn:* superseded · 12:00pm",
			blocks: mergeCard().replyBlocks(cardView{at: at, now: at, tapped: "*Withdrawn:* superseded · 12:00pm"}),
		},
		{
			name: "replaced waiting card", ts: "1796000003.000100", replyTS: "1796000003.000200",
			waits: "step-3:merge", text: "Merge #41 now?",
			want:   "*Merge #41 now?* · *Replaced:* asked anew · 12:00pm · <https://acme.slack.com/archives/D1/p1|what replaced it>",
			blocks: mergeCard().replyBlocks(cardView{at: at, now: at, tapped: "*Replaced:* asked anew · 12:00pm · <https://acme.slack.com/archives/D1/p1|what replaced it>"}),
		},
		{
			name: "open waiting card", ts: "1796000004.000100", replyTS: "1796000004.000200",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?*",
			blocks: mergeCard().replyBlocks(cardView{at: at, now: at}),
		},
		{
			name: "answered group card", ts: "1796000005.000100", replyTS: "1796000005.000200",
			waits: "pg:login", text: "Login", want: "*Login* · ✓ *Approve* · answered ",
			blocks: groupCard(row).replyBlocks(cardView{at: at, now: at, answers: map[string]askAnswer{row.ID: {At: at, Label: "Approve"}}}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
				Timestamp: tc.ts, User: id.BotUserID, BotID: id.BotID, Text: tc.text,
				Blocks: slack.Blocks{BlockSet: tc.blocks},
			}})
			l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
				Timestamp: tc.replyTS, ThreadTimestamp: tc.ts, User: testUser, Text: "Keeping context here",
			}})
			updatesBefore := l.slack.callCount("chat.update")
			deletesBefore := l.slack.callCount("chat.delete")

			got := deleteCardResult(t, l, tc.waits, id.permalink(id.DMChannelID, tc.ts, ""))
			if got != (cardDeleteResult{Deleted: 0, Folded: 1}) {
				t.Fatalf("card-delete = %+v, want {Deleted:0 Folded:1}", got)
			}
			if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 1 {
				t.Fatalf("chat.update calls = %d, want 1", updates)
			}
			if deletes := l.slack.callCount("chat.delete") - deletesBefore; deletes != 0 {
				t.Fatalf("chat.delete calls = %d, want 0", deletes)
			}
			msg, ok := slackMessage(l, id.DMChannelID, tc.ts)
			if !ok {
				t.Fatal("folded card was removed")
			}
			if len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
				t.Fatalf("folded blocks = %s, want one %s block", blocksJSON(t, msg.Blocks.BlockSet), cardFoldedBlock)
			}
			if buttons := cardButtons(t, msg.Blocks.BlockSet); len(buttons) != 0 {
				t.Fatalf("folded card kept %d buttons, want 0", len(buttons))
			}
			drawn := strings.Join(blockTexts(msg.Blocks), "\n")
			if strings.Contains(drawn, "\n") || !strings.Contains(drawn, tc.want) {
				t.Fatalf("folded line = %q, want one line containing %q", drawn, tc.want)
			}
			if _, ok := slackMessage(l, id.DMChannelID, tc.replyTS); !ok {
				t.Fatal("human reply was removed")
			}
		})
	}
}

func TestCardDeleteFoldEditErrors(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	goneCard := postWaiting(t, l, mergeCard())
	l.slack.add(goneCard.id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: "1800000099.000100", ThreadTimestamp: goneCard.ts, User: testUser, Text: "Reply",
	}})
	l.slack.fail("chat.update", slack.SlackErrorResponse{Err: "cant_update_message"})
	got := deleteCardResult(t, l, "step-3:merge", goneCard.url())
	if got != (cardDeleteResult{Deleted: 1, Folded: 0}) {
		t.Fatalf("gone fold edit = %+v, want {Deleted:1 Folded:0}", got)
	}
	l.app.cards.mu.Lock()
	_, keptGone := l.app.cards.liveMessage(goneCard.id.DMChannelID, goneCard.ts)
	l.app.cards.mu.Unlock()
	if keptGone != nil {
		t.Fatal("cc-slack kept card after gone fold edit")
	}

	failCard := mergeCard()
	failCard.Waits = "step-4:merge"
	posted := postWaiting(t, l, failCard)
	l.slack.add(posted.id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: "1800000099.000200", ThreadTimestamp: posted.ts, User: testUser, Text: "Reply",
	}})
	l.slack.fail("chat.update", slack.SlackErrorResponse{Err: "ratelimited"})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardDelete, mustJSON(map[string]any{
		"waits": "step-4:merge", "url": posted.url(),
	})); err == nil || !strings.Contains(err.Error(), "ratelimited") {
		t.Fatalf("non-gone fold edit err = %v, want ratelimited", err)
	}
	l.app.cards.mu.Lock()
	_, keptFailed := l.app.cards.liveMessage(posted.id.DMChannelID, posted.ts)
	l.app.cards.mu.Unlock()
	if keptFailed == nil {
		t.Fatal("cc-slack forgot card whose fold edit failed")
	}
}

func TestCardDeleteMultiPageDeletesUnrepliedAndFoldsRepliedPage(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	row1 := prRow(41)
	row2 := prRow(42)
	page := func(group string, row cardRow) postedCard {
		card := groupCard(row)
		card.Group, card.Parent = group, "triage"
		return postWaiting(t, l, card)
	}
	first := page("triage", row1)
	second := page("triage:2", row2)

	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	l.app.cards.mu.Lock()
	l.app.cards.threads[threadKey(second.id.DMChannelID, second.thread)].Answers = map[string]askAnswer{
		row2.ID: {At: at, Label: "Approve"},
	}
	l.app.cards.mu.Unlock()

	replyTS := "1800000099.000100"
	l.slack.add(second.id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: replyTS, ThreadTimestamp: second.ts, User: testUser, Text: "Hold PR 42 until Monday",
	}})

	updatesBefore := l.slack.callCount("chat.update")
	deletesBefore := l.slack.callCount("chat.delete")
	got := deleteCardResult(t, l, "triage", first.url())
	if got != (cardDeleteResult{Deleted: 1, Folded: 1}) {
		t.Fatalf("card-delete = %+v, want {Deleted:1 Folded:1}", got)
	}
	if deletes := l.slack.callCount("chat.delete") - deletesBefore; deletes != 1 {
		t.Fatalf("chat.delete calls = %d, want 1", deletes)
	}
	if deleted := l.slack.deleted(); len(deleted) != 1 || deleted[0].ts != first.ts {
		t.Fatalf("Slack deletes = %+v, want only page 1 (%s)", deleted, first.ts)
	}
	if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 1 {
		t.Fatalf("chat.update calls = %d, want 1", updates)
	}
	if edits := editsOf(l.slack.edited(), second.ts); len(edits) != 1 {
		t.Fatalf("edits of page 2 = %d, want 1", len(edits))
	}

	if _, ok := slackMessage(l, first.id.DMChannelID, first.ts); ok {
		t.Fatal("page 1 was not deleted from Slack")
	}
	msg, ok := slackMessage(l, second.id.DMChannelID, second.ts)
	if !ok {
		t.Fatal("page 2 was deleted instead of folded")
	}
	if len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
		t.Fatalf("page 2 blocks = %s, want one %s block", blocksJSON(t, msg.Blocks.BlockSet), cardFoldedBlock)
	}
	if buttons := cardButtons(t, msg.Blocks.BlockSet); len(buttons) != 0 {
		t.Fatalf("page 2 kept %d buttons, want 0", len(buttons))
	}
	drawn := strings.Join(blockTexts(msg.Blocks), "\n")
	if strings.Contains(drawn, "\n") || !strings.Contains(drawn, "*Login*") || !strings.Contains(drawn, "✓ *Approve* · answered") {
		t.Fatalf("page 2 folded line = %q, want one line with title and answered pick", drawn)
	}
	reply, ok := slackMessage(l, second.id.DMChannelID, replyTS)
	if !ok || reply.ThreadTimestamp != second.ts {
		t.Fatalf("page 2 human reply = %+v (found=%v), want it preserved", reply, ok)
	}

	l.app.cards.mu.Lock()
	_, keptFirst := l.app.cards.liveMessage(first.id.DMChannelID, first.ts)
	_, keptSecond := l.app.cards.liveMessage(second.id.DMChannelID, second.ts)
	l.app.cards.mu.Unlock()
	if keptFirst != nil || keptSecond != nil {
		t.Fatal("cc-slack kept a page in live-cards store after card-delete")
	}
}
