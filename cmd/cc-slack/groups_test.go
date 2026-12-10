package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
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

func TestAGroupCardThatGainsARowPostsAtTheBottomAndFoldsItsEarlierCard(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, groupCard(prRow(41)))
	posts := len(l.slack.sent())
	fresh := postWaiting(t, l, groupCard(prRow(41), prRow(42)))
	if fresh.ts == c.ts || len(l.slack.sent()) != posts+1 {
		t.Fatalf("a group gaining a row posted %d messages at %s, want one new message below the card at %s", len(l.slack.sent())-posts, fresh.ts, c.ts)
	}
	if dels := l.slack.deleted(); len(dels) != 0 {
		t.Fatalf("deletes = %+v, want no deletion of the superseded card", dels)
	}
	msg, ok := slackMessage(l, c.id.DMChannelID, c.ts)
	if !ok {
		t.Fatalf("superseded card %s was removed from Slack", c.ts)
	}
	if len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
		t.Fatalf("superseded card blocks = %s, want one %s block", blocksJSON(t, msg.Blocks.BlockSet), cardFoldedBlock)
	}
	if buttons := cardButtons(t, msg.Blocks.BlockSet); len(buttons) != 0 {
		t.Fatalf("superseded card kept %d buttons, want 0", len(buttons))
	}
	drawn := strings.Join(blockTexts(msg.Blocks), "\n")
	if !strings.Contains(drawn, "*Login*") || !strings.Contains(drawn, "*Replaced:* updated with new rows") || !strings.Contains(drawn, fresh.url()) {
		t.Fatalf("superseded folded line = %q, want title, replaced reason, and link to %s", drawn, fresh.url())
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

type cardFoldResult struct {
	Folded int `json:"folded"`
}

func foldCardResult(t *testing.T, l *liveDaemon, waits, link string) cardFoldResult {
	t.Helper()
	var res cardFoldResult
	body := map[string]any{"url": link}
	if waits != "" {
		body["waits"] = waits
	}
	if err := json.Unmarshal(l.do(opCardFold, body).Body, &res); err != nil {
		t.Fatalf("card-fold %s: %v", link, err)
	}
	return res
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

func TestCardFoldRedrawsStoredCardUnderUndoRulesAndKeepsItStored(t *testing.T) {
	clock := &testClock{}
	clock.at.Store(time.Unix(1_800_000_100, 0).UnixNano())
	l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())

	l.tap(c.id, cardActionPush{
		User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "0:step-3:merge",
		Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?"})),
		ActionTS: fmt.Sprintf("%d.000100", clock.now().Unix()), Seq: "001800000100000-abcf2001",
	})

	l.app.cards.forgetDrawn(c.id.DMChannelID, c.ts)
	l.slack.mu.Lock()
	if i := slices.IndexFunc(l.slack.channels[c.id.DMChannelID], func(m slack.Message) bool { return m.Timestamp == c.ts }); i >= 0 {
		l.slack.channels[c.id.DMChannelID][i].Blocks.BlockSet = []slack.Block{
			header("Merge #41 now?"),
			mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Hold* · answered 12:00pm"),
		}
	}
	l.slack.mu.Unlock()

	if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardFold, mustJSON(map[string]any{
		"waits": "wrong-id", "url": c.url(),
	})); err == nil || !strings.Contains(err.Error(), "waits under") {
		t.Fatalf("mismatched waits err = %v, want waits under", err)
	}

	updatesBefore := l.slack.callCount("chat.update")
	got := foldCardResult(t, l, "", c.url())
	if got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("card-fold inside window = %+v, want {Folded:1}", got)
	}
	if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 1 {
		t.Fatalf("chat.update calls = %d, want 1", updates)
	}
	if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
		t.Fatalf("chat.delete calls = %d, want 0", deletes)
	}
	msg, ok := slackMessage(l, c.id.DMChannelID, c.ts)
	if !ok || len(msg.Blocks.BlockSet) != 2 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock || msg.Blocks.BlockSet[1].ID() != cardUndoBlock {
		t.Fatalf("stored card inside Undo window = %s, want folded block plus Undo", blocksJSON(t, msg.Blocks.BlockSet))
	}
	l.app.cards.mu.Lock()
	_, kept := l.app.cards.liveMessage(c.id.DMChannelID, c.ts)
	l.app.cards.mu.Unlock()
	if kept == nil {
		t.Fatal("card-fold forgot a stored card")
	}

	clock.advance(cardUndoWindow + time.Second)
	updatesBefore = l.slack.callCount("chat.update")
	if got := foldCardResult(t, l, "step-3:merge", c.url()); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("card-fold after window = %+v, want {Folded:1}", got)
	}
	if updates := l.slack.callCount("chat.update") - updatesBefore; updates != 1 {
		t.Fatalf("chat.update calls after window = %d, want 1", updates)
	}
	msg, ok = slackMessage(l, c.id.DMChannelID, c.ts)
	if !ok || len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock || len(cardButtons(t, msg.Blocks.BlockSet)) != 0 {
		t.Fatalf("stored card after Undo window = %s, want one folded block with no buttons", blocksJSON(t, msg.Blocks.BlockSet))
	}

	updatesAfter := l.slack.callCount("chat.update")
	if again := foldCardResult(t, l, "", c.url()); again != (cardFoldResult{Folded: 1}) {
		t.Fatalf("second card-fold = %+v, want {Folded:1}", again)
	}
	if got := l.slack.callCount("chat.update"); got != updatesAfter {
		t.Fatalf("second card-fold called chat.update %d times, want 0", got-updatesAfter)
	}
	if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
		t.Fatalf("chat.delete calls = %d, want 0", deletes)
	}
}

func TestCardFoldFoldsForgottenCardsOfEveryShapeWithoutDeleting(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	row := prRow(41)

	cases := []struct {
		name, ts, waits, text, want string
		blocks                      []slack.Block
		wantUpdates                 int
	}{
		{
			name: "legacy 2-block settled waiting card without waits flag", ts: "1796000001.000100",
			waits: "", text: "Merge #41 now?", want: "*Merge #41 now?* · ✓ *Hold* · answered 12:00pm", wantUpdates: 1,
			blocks: []slack.Block{header("Merge #41 now?"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Hold* · answered 12:00pm")},
		},
		{
			name: "folded waiting card with stale undo button", ts: "1796000002.000100",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?* · ✓ *Hold* · answered 12:00pm", wantUpdates: 1,
			blocks: mergeCard().replyBlocks(cardView{
				at: at, now: at.Add(time.Minute), tapped: "✓ *Hold* · answered 12:00pm",
				answers: map[string]askAnswer{"step-3:merge": {At: at, Label: "Hold", UndoUntil: at.Add(cardUndoWindow)}},
			}),
		},
		{
			name: "legacy withdrawn waiting card", ts: "1796000003.000100",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?* · *Withdrawn:* superseded · 12:00pm", wantUpdates: 1,
			blocks: []slack.Block{header("Merge #41 now?"), mrkdwn(cardTappedBlock+cardActionsBlock, "*Withdrawn:* superseded · 12:00pm")},
		},
		{
			name: "legacy replaced waiting card", ts: "1796000004.000100",
			waits: "", text: "Merge #41 now?", wantUpdates: 1,
			want:   "*Merge #41 now?* · *Replaced:* asked anew · 12:00pm · <https://acme.slack.com/archives/D1/p1|what replaced it>",
			blocks: []slack.Block{header("Merge #41 now?"), mrkdwn(cardTappedBlock+cardActionsBlock, "*Replaced:* asked anew · 12:00pm · <https://acme.slack.com/archives/D1/p1|what replaced it>")},
		},
		{
			name: "open waiting card", ts: "1796000005.000100",
			waits: "step-3:merge", text: "Merge #41 now?", want: "*Merge #41 now?*", wantUpdates: 1,
			blocks: mergeCard().replyBlocks(cardView{at: at, now: at}),
		},
		{
			name: "answered group card", ts: "1796000006.000100",
			waits: "pg:login", text: "Login", want: "*Login* · ✓ *Approve* · answered ", wantUpdates: 1,
			blocks: groupCard(row).replyBlocks(cardView{at: at, now: at, answers: map[string]askAnswer{row.ID: {At: at, Label: "Approve"}}}),
		},
		{
			name: "already folded card is a no-op", ts: "1796000007.000100",
			waits: "", text: "Merge #41 now?", want: "*Merge #41 now?* · ✓ *Hold* · answered 12:00pm", wantUpdates: 0,
			blocks: mergeCard().replyBlocks(cardView{at: at, now: at.Add(time.Hour), tapped: "✓ *Hold* · answered 12:00pm"}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
				Timestamp: tc.ts, User: id.BotUserID, BotID: id.BotID, Text: tc.text,
				Blocks: slack.Blocks{BlockSet: tc.blocks},
			}})
			updatesBefore := l.slack.callCount("chat.update")
			got := foldCardResult(t, l, tc.waits, id.permalink(id.DMChannelID, tc.ts, ""))
			if got != (cardFoldResult{Folded: 1}) {
				t.Fatalf("card-fold = %+v, want {Folded:1}", got)
			}
			if updates := l.slack.callCount("chat.update") - updatesBefore; updates != tc.wantUpdates {
				t.Fatalf("chat.update calls = %d, want %d", updates, tc.wantUpdates)
			}
			if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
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
		})
	}

	parentTS := "1796000008.000100"
	replyWithThreadTS := "1796000008.000200"
	replyBareTS := "1796000008.000300"
	legacy := []slack.Block{header("Approve release?"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Approve* · answered 1:00pm")}
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Thread parent"}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: replyWithThreadTS, ThreadTimestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Approve release?", Blocks: slack.Blocks{BlockSet: legacy}}})
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: replyBareTS, ThreadTimestamp: parentTS, User: id.BotUserID, BotID: id.BotID, Text: "Approve release?", Blocks: slack.Blocks{BlockSet: legacy}}})

	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, replyWithThreadTS, parentTS)); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("thread reply fold = %+v, want {Folded:1}", got)
	}
	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, replyBareTS, "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("bare thread reply fold = %+v, want {Folded:1}", got)
	}
	for _, ts := range []string{replyWithThreadTS, replyBareTS} {
		msg, ok := slackMessage(l, id.DMChannelID, ts)
		if !ok || len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
			t.Fatalf("reply %s blocks = %s, want folded", ts, blocksJSON(t, msg.Blocks.BlockSet))
		}
	}
	if _, ok := slackMessage(l, id.DMChannelID, parentTS); !ok {
		t.Fatal("thread parent was removed")
	}

	otherChannel := "C0OPS"
	otherTS := "1796000009.000100"
	l.slack.add(otherChannel, slack.Message{Msg: slack.Msg{Timestamp: otherTS, User: id.BotUserID, BotID: id.BotID, Text: "Approve release?", Blocks: slack.Blocks{BlockSet: legacy}}})
	if got := foldCardResult(t, l, "rel-1", id.permalink(otherChannel, otherTS, "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("other channel fold = %+v, want {Folded:1}", got)
	}
	if msg, ok := slackMessage(l, otherChannel, otherTS); !ok || len(msg.Blocks.BlockSet) != 1 || msg.Blocks.BlockSet[0].ID() != cardFoldedBlock {
		t.Fatalf("other channel card = %s, want folded", blocksJSON(t, msg.Blocks.BlockSet))
	}
	if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
		t.Fatalf("chat.delete calls = %d, want 0", deletes)
	}
}

func TestCardFoldCountsGoneCardsAsDoneAndPropagatesOtherErrors(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}

	missingTS := "1793000000.000500"
	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, missingTS, "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("missing card = %+v, want {Folded:1}", got)
	}

	tombstoneTS := "1793000001.000100"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: tombstoneTS, SubType: "tombstone", Text: "This message was deleted."}})
	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, tombstoneTS, "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("tombstone = %+v, want {Folded:1}", got)
	}

	l.slack.fail(repliesOf("C0GONE", "1793000002.000100"), slack.SlackErrorResponse{Err: "channel_not_found"})
	if got := foldCardResult(t, l, "", id.permalink("C0GONE", "1793000002.000100", "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("channel_not_found = %+v, want {Folded:1}", got)
	}

	l.slack.fail(repliesOf(id.DMChannelID, "1793000003.000100"), slack.SlackErrorResponse{Err: "thread_not_found"})
	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, "1793000003.000200", "1793000003.000100")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("thread_not_found = %+v, want {Folded:1}", got)
	}

	racedTS := "1793000004.000100"
	l.slack.add(id.DMChannelID, slack.Message{Msg: slack.Msg{
		Timestamp: racedTS, User: id.BotUserID, BotID: id.BotID, Text: "Merge #41 now?",
		Blocks: slack.Blocks{BlockSet: []slack.Block{header("Merge #41 now?"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Hold* · answered 12:00pm")}},
	}})
	l.slack.fail("chat.update", slack.SlackErrorResponse{Err: "cant_update_message"})
	if got := foldCardResult(t, l, "", id.permalink(id.DMChannelID, racedTS, "")); got != (cardFoldResult{Folded: 1}) {
		t.Fatalf("gone update = %+v, want {Folded:1}", got)
	}

	l.slack.fail(repliesOf("C0LOCKED", "1793000005.000100"), slack.SlackErrorResponse{Err: "not_in_channel"})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardFold, mustJSON(map[string]any{
		"url": id.permalink("C0LOCKED", "1793000005.000100", ""),
	})); err == nil || !strings.Contains(err.Error(), "not_in_channel") {
		t.Fatalf("not_in_channel err = %v, want non-gone error", err)
	}

	posted := postWaiting(t, l, mergeCard())
	l.app.cards.forgetDrawn(posted.id.DMChannelID, posted.ts)
	l.slack.fail("chat.update", slack.SlackErrorResponse{Err: "ratelimited"})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardFold, mustJSON(map[string]any{
		"url": posted.url(),
	})); err == nil || !strings.Contains(err.Error(), "ratelimited") {
		t.Fatalf("ratelimited update err = %v, want ratelimited", err)
	}
	l.app.cards.mu.Lock()
	_, keptFailed := l.app.cards.liveMessage(posted.id.DMChannelID, posted.ts)
	l.app.cards.mu.Unlock()
	if keptFailed == nil {
		t.Fatal("cc-slack forgot card whose fold edit failed")
	}
	if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
		t.Fatalf("chat.delete calls = %d, want 0", deletes)
	}
}

func TestCardFoldRefusesNonCardMessages(t *testing.T) {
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
			name: "human message", waits: "", wantErr: "not cc-slack",
			msg: slack.Message{Msg: slack.Msg{Timestamp: "1794000001.000100", User: testUser, Text: "Please remove it"}},
		},
		{
			name: "other bot message with card blocks", waits: "", wantErr: "not cc-slack",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000002.000100", User: "UOTHER", BotID: "BOTHER", Text: "Card",
				Blocks: slack.Blocks{BlockSet: []slack.Block{header("Card"), mrkdwn(cardTappedBlock+cardActionsBlock, "✓ *Yes*")}},
			}},
		},
		{
			name: "plain bot reply with post metadata", waits: "", wantErr: "not a cc-slack card",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000003.000100", User: id.BotUserID, BotID: id.BotID, Text: "All checks green.",
				Metadata: postMeta,
				Blocks:   slack.Blocks{BlockSet: []slack.Block{slack.NewSectionBlock(slack.NewTextBlockObject(slack.MarkdownType, "All checks green.", false, false), nil, nil)}},
			}},
		},
		{
			name: "ccu post signed claude lane", waits: "", wantErr: "not a cc-slack card",
			msg: slack.Message{Msg: slack.Msg{
				Timestamp: "1794000004.000100", User: id.BotUserID, BotID: id.BotID, Username: "yasyf (claude · durable-agents)", Text: "Merge #41?",
				Metadata: postMeta,
				Blocks: slack.Blocks{BlockSet: []slack.Block{
					slack.NewActionBlock("dec-7", slack.NewButtonBlockElement("lane:answer:dec-7:1", "Merge", slack.NewTextBlockObject(slack.PlainTextType, "Merge", false, false))),
				}},
			}},
		},
		{
			name: "card copy in another thread", waits: "", wantErr: "card copy",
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
			updatesBefore := l.slack.callCount("chat.update")
			deletesBefore := l.slack.callCount("chat.delete")
			body := map[string]any{"url": id.permalink(id.DMChannelID, tc.msg.Timestamp, "")}
			if tc.waits != "" {
				body["waits"] = tc.waits
			}
			_, err := invoke(l.ctx, l.deps, testSession, "/any/cwd", opCardFold, mustJSON(body))
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("card-fold err = %v, want %q", err, tc.wantErr)
			}
			if got := l.slack.callCount("chat.update"); got != updatesBefore {
				t.Fatalf("refused message called chat.update %d times, want 0", got-updatesBefore)
			}
			if got := l.slack.callCount("chat.delete"); got != deletesBefore {
				t.Fatalf("refused message called chat.delete %d times, want 0", got-deletesBefore)
			}
		})
	}
}

func TestCardFoldTakesMultiPageGroupCardsByParentAndNeverDeletes(t *testing.T) {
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
			first, second, third := page("triage", tc.parent), page("triage:2", tc.parent), page("triage:3", tc.parent)
			page("triage:4", "triage:4")
			page("triage-b", "")

			if got := foldCardResult(t, l, "", first.url()); got != (cardFoldResult{Folded: 1}) {
				t.Fatalf("card-fold without waits = %+v, want {Folded:1}", got)
			}
			if got := foldCardResult(t, l, "triage", first.url()); got != (cardFoldResult{Folded: 3}) {
				t.Fatalf("card-fold with waits = %+v, want {Folded:3}", got)
			}
			if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
				t.Fatalf("chat.delete calls = %d, want 0", deletes)
			}
			for _, p := range []postedCard{first, second, third} {
				l.app.cards.mu.Lock()
				_, kept := l.app.cards.liveMessage(p.id.DMChannelID, p.ts)
				l.app.cards.mu.Unlock()
				if kept == nil {
					t.Fatalf("page %s was forgotten after card-fold", p.ts)
				}
			}
		})
	}
}

func TestNoCodePathDeletesACard(t *testing.T) {
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	allowed := map[string]bool{
		"cache.go:expiringAPI.DeleteMessageContext": true,
		"ops.go:app.handleDelete":                   true,
		"ops.go:app.takeDown":                       true,
		"apply.go:app.changeMessage":                true,
		"transport.go:app.transportOp":              true,
		"carddraw.go:liveCards.unlinkDropped":       true,
		"livecards.go:liveCards.continueCarried":    true,
	}
	forbidden := map[string]bool{
		"opCardDelete":        true,
		"deleteCard":          true,
		"deleteForgottenCard": true,
		"deletePosts":         true,
		"deleteOrFoldPost":    true,
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok && forbidden[id.Name] {
				t.Errorf("%s references removed symbol %s", name, id.Name)
			}
			return true
		})
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			fnName := fn.Name.Name
			if fn.Recv != nil && len(fn.Recv.List) > 0 {
				recv := fn.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if ident, ok := recv.(*ast.Ident); ok {
					fnName = ident.Name + "." + fnName
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "DeleteMessageContext" {
					return true
				}
				key := name + ":" + fnName
				if !allowed[key] {
					t.Errorf("%s calls DeleteMessageContext", key)
				}
				return true
			})
		}
	}

	clock := &testClock{}
	clock.at.Store(time.Unix(1_800_000_100, 0).UnixNano())
	l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
	loggedIn(t, l)

	c := postWaiting(t, l, mergeCard())
	l.tap(c.id, cardActionPush{
		User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "0:step-3:merge",
		Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?"})),
		ActionTS: fmt.Sprintf("%d.000100", clock.now().Unix()), Seq: "001800000100000-abcf3001",
	})
	clock.advance(time.Minute)
	l.tap(c.id, cardActionPush{
		User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardUndoAction + "step-3:merge",
		Value:    "step-3:merge",
		ActionTS: fmt.Sprintf("%d.000200", clock.now().Unix()), Seq: "001800000100000-abcf3002",
	})
	clock.advance(time.Minute)
	l.tap(c.id, cardActionPush{
		User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "1:step-3:merge",
		Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Merge", Question: "Merge #41 now?"})),
		ActionTS: fmt.Sprintf("%d.000300", clock.now().Unix()), Seq: "001800000100000-abcf3003",
	})
	clock.advance(cardUndoWindow + time.Second)
	l.app.cards.tick(l.ctx)
	foldCardResult(t, l, "", c.url())
	forgetAllCards(l)
	foldCardResult(t, l, "", c.url())
	postWaiting(t, l, groupCard(prRow(41)))
	postWaiting(t, l, groupCard(prRow(41), prRow(42)))

	if deletes := l.slack.callCount("chat.delete"); deletes != 0 {
		t.Fatalf("card flows called chat.delete %d times, want 0", deletes)
	}
}
