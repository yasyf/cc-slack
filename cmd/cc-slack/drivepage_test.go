package main

import (
	"cmp"
	"context"
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/slack-go/slack"
)

func driveCards(t *testing.T, l *liveDaemon, drive string) driveCardsResult {
	t.Helper()
	var res driveCardsResult
	if err := json.Unmarshal(l.do(opDriveCards, map[string]any{"name": drive}).Body, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func drawCanvas(t *testing.T, l *liveDaemon, body map[string]any) canvasResult {
	t.Helper()
	var res canvasResult
	if err := json.Unmarshal(l.do(opCanvas, body).Body, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestDriveCardsListTheDrivesOpenQuestionsUntilHeAnswers(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	asked := mergeCard()
	asked.Drive = "brook"
	c := postWaiting(t, l, asked)
	elsewhere := mergeCard()
	elsewhere.Drive, elsewhere.Waits = "other", "other:merge"
	postWaiting(t, l, elsewhere)

	all := driveCards(t, l, "brook")
	listed := all.Questions
	if all.TeamURL != "https://acme.slack.com/" || len(listed) != 1 || listed[0].Question != asked.Title || listed[0].Recommended != "Hold" || listed[0].URL != c.url() || len(listed[0].Options) != 2 || listed[0].Card.Title != asked.Title {
		t.Fatalf("questions = %+v, want only brook's open card with its options and link", listed)
	}
	answerOnBoard(t, l, c, "Hold")
	if listed := driveCards(t, l, "brook").Questions; len(listed) != 0 {
		t.Fatalf("questions after his answer = %+v, want none", listed)
	}
}

func TestATapThatNamesItsCardAsTheThreadSettlesTheCardInTheThreadThatHoldsIt(t *testing.T) {
	command := cardOwnerCommand(t, `echo '{"ok":true}'`)
	l, _ := prLinksDaemon(t, map[string]any{"card_command": []string{command}})
	asked := mergeCard()
	asked.Drive = "brook"
	c := postDriveCardDrawnInTextThreadBeforeRootPlacement(t, l, asked)
	endWatches(t, l, c.thread)

	tap := mergeTap(c, 2)
	tap.ThreadTS = c.ts
	l.tap(c.id, tap)

	if ans, done := l.app.cards.answer(c.id.DMChannelID, c.thread, "step-3:merge"); !done || ans.Label != "Merge" {
		t.Fatalf("answer = %+v, %v, want his pick on record in the card's own thread", ans, done)
	}
	if listed := driveCards(t, l, "brook").Questions; len(listed) != 0 {
		t.Fatalf("questions after his tap = %+v, want none", listed)
	}
}

func TestACardAskedAgainUnderANewIDTakesTheOneItSupersedesOffTheOpenList(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	first := mergeCard()
	first.Drive = "brook"
	c := postWaiting(t, l, first)
	again := mergeCard()
	again.Drive, again.Waits, again.Title, again.Supersedes = "brook", "step-3:merge-again", "Merge #41 before the freeze?", []string{c.url()}
	fresh := postWaiting(t, l, again)

	if listed := driveCards(t, l, "brook").Questions; len(listed) != 1 || listed[0].URL != fresh.url() {
		t.Fatalf("questions = %+v, want only the card that asks again", listed)
	}
}

func TestDriveCardsKeepEveryClosedCardWithWhatClosedIt(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	answered := mergeCard()
	answered.Drive = "brook"
	a := postWaiting(t, l, answered)
	answerOnBoard(t, l, a, "Hold")
	withdrawn := mergeCard()
	withdrawn.Drive, withdrawn.Waits, withdrawn.Title = "brook", "step-4:cache", "Grow the cache disk?"
	w := postWaiting(t, l, withdrawn)
	l.do(opCardAnswer, map[string]any{"waits": withdrawn.Waits, "url": w.url(), "label": "his order replaced it", "withdrawn": true, "via": w.url()})
	replaced := mergeCard()
	replaced.Drive, replaced.Waits, replaced.Title = "brook", "step-5:deploy", "Deploy before the freeze?"
	r := postWaiting(t, l, replaced)
	again := mergeCard()
	again.Drive, again.Waits, again.Title, again.Supersedes = "brook", "step-5:deploy-again", "Deploy #41 before the freeze?", []string{r.url()}
	fresh := postWaiting(t, l, again)

	listed := driveCards(t, l, "brook")
	byWaits := map[string]driveClosedCard{}
	for _, c := range listed.Closed {
		byWaits[c.Waits] = c
	}
	if c := byWaits[answered.Waits]; c.URL != a.url() || c.Answer == nil || c.Answer.Label != "Hold" || c.Answer.Withdrawn || c.ReplacedBy != "" {
		t.Fatalf("answered card = %+v, want his Hold on it", c)
	}
	if c := byWaits[withdrawn.Waits]; c.URL != w.url() || c.Answer == nil || !c.Answer.Withdrawn || c.Answer.Label != "his order replaced it" || c.Title != withdrawn.Title {
		t.Fatalf("withdrawn card = %+v, want it withdrawn with its reason", c)
	}
	if c := byWaits[replaced.Waits]; c.URL != r.url() || c.ReplacedBy != fresh.url() || c.Answer != nil {
		t.Fatalf("replaced card = %+v, want it pointing at %s", c, fresh.url())
	}
	if len(listed.Closed) != 3 || len(listed.Questions) != 1 || listed.Questions[0].URL != fresh.url() {
		t.Fatalf("closed = %+v, questions = %+v, want three closed cards and the one asking again open", listed.Closed, listed.Questions)
	}
}

func TestAThreadReadCarriesHisAnswerOnACard(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	answered := mergeCard()
	answered.Drive = "brook"
	a := postWaiting(t, l, answered)
	answerOnBoard(t, l, a, "Hold")
	withdrawn := mergeCard()
	withdrawn.Drive, withdrawn.Waits, withdrawn.Title = "brook", "step-4:cache", "Grow the cache disk?"
	w := postWaiting(t, l, withdrawn)
	l.do(opCardAnswer, map[string]any{"waits": withdrawn.Waits, "url": w.url(), "label": "his order replaced it", "withdrawn": true, "via": w.url()})
	open := mergeCard()
	open.Drive, open.Waits, open.Title = "brook", "step-5:deploy", "Deploy before the freeze?"
	o := postWaiting(t, l, open)

	for _, c := range []struct {
		card postedCard
		want string
	}{{a, "Hold"}, {w, ""}, {o, ""}} {
		var read threadResult
		if err := json.Unmarshal(l.do(opThread, map[string]any{"url": c.card.url()}).Body, &read); err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(read.Messages, func(m readMessage) bool { return m.TS == c.card.ts })
		if at < 0 || read.Messages[at].Answer != c.want {
			t.Fatalf("thread at %s = %+v, want the card with answer %q", c.card.url(), read.Messages, c.want)
		}
	}
}

func TestAFollowUpAskedUnderTheOpenCardsIDLeavesOneCardOpen(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	first := mergeCard()
	first.Drive = "brook"
	c := postWaiting(t, l, first)
	followUp := mergeCard()
	followUp.Drive, followUp.Title = "brook", "Merge #41 before the freeze, or after it?"
	postWaiting(t, l, followUp)

	if listed := driveCards(t, l, "brook").Questions; len(listed) != 1 || listed[0].URL != c.url() || listed[0].Question != followUp.Title {
		t.Fatalf("questions = %+v, want the one card, now asking the follow-up", listed)
	}
}

func TestCanvasTabsAPageInHisDMRedrawsItAndRecreatesOneHeDeleted(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	made := drawCanvas(t, l, map[string]any{"name": "brook", "text": "# Your queue"})
	if page := l.slack.canvasPages()[made.CanvasID]; !made.Created || page != (fakeCanvas{"D" + testUser, "brook", "# Your queue"}) || made.URL != "https://acme.slack.com/docs/T1/"+made.CanvasID {
		t.Fatalf("made %+v drawing %+v, want a canvas tabbed in his DM", made, page)
	}
	redrawn := drawCanvas(t, l, map[string]any{"name": "brook", "file_id": made.CanvasID, "text": "# Status"})
	if page := l.slack.canvasPages()[made.CanvasID].page; redrawn.Created || redrawn.CanvasID != made.CanvasID || page != "# Status" {
		t.Fatalf("redrawn %+v page %q, want the same canvas redrawn in place", redrawn, page)
	}

	l.slack.fail("canvases.edit", slack.SlackErrorResponse{Err: "canvas_deleted"})
	again := drawCanvas(t, l, map[string]any{"name": "brook", "file_id": made.CanvasID, "text": "# Again"})
	if !again.Created || again.CanvasID == made.CanvasID || l.slack.canvasPages()[again.CanvasID].page != "# Again" {
		t.Fatalf("after he deleted it: %+v, want a new canvas in his DM", again)
	}
}

func TestCanvasSlackCallsFullIsDeletedAndDrawnOnAFreshTabOnlyWhenItIsThisAppsTabOfThatTitle(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	made := drawCanvas(t, l, map[string]any{"name": "brook", "text": "# Your queue"})
	other := drawCanvas(t, l, map[string]any{"name": "pier", "text": "# Pier"})

	l.slack.fail("canvases.edit", slack.SlackErrorResponse{Err: "canvas_too_large"})
	l.refused(opCanvas, map[string]any{"name": "brook", "file_id": other.CanvasID, "text": "# Status"}, `titled "pier"`)
	if deleted, pages := l.slack.deletedCanvases(), l.slack.canvasPages(); len(deleted) != 0 || len(pages) != 2 {
		t.Fatalf("deleted %v pages %v, want both canvases kept", deleted, pages)
	}

	l.slack.fail("canvases.edit", slack.SlackErrorResponse{Err: "canvas_too_large"})
	fresh := drawCanvas(t, l, map[string]any{"name": "brook", "file_id": made.CanvasID, "text": "# Status"})
	if !fresh.Created || fresh.Replaced != made.CanvasID || l.slack.canvasPages()[fresh.CanvasID] != (fakeCanvas{"D" + testUser, "brook", "# Status"}) {
		t.Fatalf("fresh %+v, want a new brook tab in his DM drawing the page", fresh)
	}
	if deleted := l.slack.deletedCanvases(); !slices.Equal(deleted, []string{made.CanvasID}) {
		t.Fatalf("deleted %v, want only the full brook canvas", deleted)
	}
}

func TestDriveCardsListAPRCardPostedAsAWaitingStatusCard(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	stack := mergeCard()
	stack.PRs = []cardPR{
		{URL: "https://github.com/acme/app/pull/41", Title: "one cache key", Head: "e718a74", Surprise: "Chats load faster", Refresher: "One key for every chat"},
		{URL: "https://github.com/acme/app/pull/42", Title: "drop the old key", Head: "5c1d2e3", Surprise: "Nothing you see", Refresher: "The old key goes away"},
	}
	c := postWaiting(t, l, stack)

	listed := driveCards(t, l, "pier")
	if len(listed.Questions) != 0 || len(listed.PRCards) != 1 || listed.PRCards[0].URL != c.url() || len(listed.PRCards[0].PRs) != 2 || listed.PRCards[0].PRs[1] != stack.PRs[1].URL || listed.PRCards[0].Card.PRs[0].Surprise != stack.PRs[0].Surprise {
		t.Fatalf("drive cards = %+v, want the stack card as one PR card listing both PRs", listed)
	}
	answerOnBoard(t, l, c, "Hold")
	listed = driveCards(t, l, "pier")
	if len(listed.PRCards) != 0 {
		t.Fatalf("PR cards after his answer = %+v, want none", listed.PRCards)
	}
	if len(listed.Closed) != 1 || listed.Closed[0].Card == nil || len(listed.Closed[0].Card.PRs) != 2 || listed.Closed[0].Card.PRs[1].Head != stack.PRs[1].Head {
		t.Fatalf("closed = %+v, want the answered stack card with both rows as last drawn", listed.Closed)
	}
}

func TestDriveCardsDropACardAnsweredOnACopyLinkedWithoutItsThreadThatNoSessionHolds(t *testing.T) {
	command := cardOwnerCommand(t, `echo '{"ok":true}'`)
	l, _ := prLinksDaemon(t, map[string]any{"card_command": []string{command}})
	asked := mergeCard()
	asked.Drive = "brook"
	c := postDriveCardDrawnInTextThreadBeforeRootPlacement(t, l, asked)
	copied, merge := copyCard(t, l, c.bareLink(), postThread(t, l, "Elsewhere."))
	endWatches(t, l, c.thread)

	tapCopy(l, c, copied, merge)

	if ans, done := l.app.cards.answer(c.id.DMChannelID, c.thread, "step-3:merge"); !done || ans.Label != "Merge" {
		t.Fatalf("answer = %+v, %v, want Merge on record for the card in thread %s", ans, done, c.thread)
	}
	if listed := driveCards(t, l, "brook").Questions; len(listed) != 0 {
		t.Fatalf("questions after his tap = %+v, want none", listed)
	}
}

func TestDriveCardsListOneCardWhereACardLinkedWithoutItsThreadIsReplacedInPlace(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	asked := mergeCard()
	asked.Drive = "brook"
	c := postDriveCardDrawnInTextThreadBeforeRootPlacement(t, l, asked)
	again := mergeCard()
	again.Drive, again.Waits, again.Title, again.Replaces = "brook", "step-4:merge", "Merge #41 and #42 now?", c.bareLink()
	l.do(opDMStatus, map[string]any{"card": again})

	if listed := driveCards(t, l, "brook").Questions; len(listed) != 1 || listed[0].URL != c.url() || listed[0].Question != again.Title {
		t.Fatalf("questions = %+v, want the one card at %s, now asking %q", listed, c.url(), again.Title)
	}
}

func TestDriveCardsPrintALinePerCardAndOneCardWholeByItsWaitsIDOrPermalink(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	open := mergeCard()
	open.Drive = "brook"
	o := postWaiting(t, l, open)
	settled := mergeCard()
	settled.Drive, settled.Waits, settled.Title = "brook", "step-4:cache", "Grow the cache disk?"
	s := postWaiting(t, l, settled)
	reply := s.id.permalink(s.id.DMChannelID, "1800000009.000100", "")
	l.do(opCardAnswer, map[string]any{"waits": settled.Waits, "url": s.url(), "label": "hold it\nuntil the stack lands", "other": true, "settled": true, "via": reply})
	if edits := editsOf(l.slack.edited(), s.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], reply+"|hold it until the stack lands") {
		t.Errorf("card edits %v, want his words linked on one line", edits)
	}
	raw := l.do(opDriveCards, map[string]any{"name": "brook"}).Body
	for closed, want := range map[bool][]string{false: {open.Waits, o.url(), open.Title}, true: {settled.Waits, s.url(), settled.Title + ": answered hold it until the stack lands"}} {
		out, err := linesOf(raw, func(w io.Writer, res driveCardsResult) { renderDriveCards(w, res, closed) })
		if err != nil || strings.Count(out, "\n") != 1 || !strings.HasPrefix(out, want[0]+" ") || !strings.Contains(out, want[1]) || !strings.HasSuffix(out, "  "+want[2]+"\n") {
			t.Errorf("closed=%v lines = %q, %v, want one line holding %q", closed, out, err, want)
		}
	}
	for _, name := range []string{settled.Waits, s.url() + "?thread_ts=" + s.thread} {
		card, err := driveCard(raw, name)
		var c driveClosedCard
		if err != nil || json.Unmarshal(card, &c) != nil || c.Waits != settled.Waits || c.Answer == nil {
			t.Errorf("--waits %s = %s, %v, want the answered card whole", name, card, err)
		}
	}
	if card, err := driveCard(raw, "step-9:gone"); err == nil {
		t.Errorf("--waits step-9:gone = %s, want it refused", card)
	}
}

func TestDriveCardsListAPRCardWhosePRsAllEndedAsClosedByItsOutcome(t *testing.T) {
	card := statusCard{
		Status: "needs_you", Title: "Fix: approve the chat list?", Options: []string{"Approve", "Hold"}, Recommended: "Approve", Waits: testWaits,
		PRs: []cardPR{{URL: "https://github.com/acme/app/pull/41"}, {URL: "https://github.com/acme/app/pull/42"}},
	}
	status := card
	status.Waits = "step-3:merge"
	l := &liveCards{
		threads: map[string]*liveThread{"D1/1800000000.000100": {
			Channel: "D1", Thread: "1800000000.000100",
			PRCards: []*liveMessage{{TS: "1800000000.000300", Card: card}},
			Waiting: map[string]*liveMessage{status.Waits: {TS: "1800000000.000400", Card: status}},
		}},
		refs: map[string]refState{"pr:acme/app#41": {State: "merged"}, "pr:acme/app#42": {State: "open"}},
	}
	link := func(channel, ts, thread string) string { return channel + "/" + ts }

	if listed := l.listDriveCards("pier", link); len(listed.PRCards) != 2 || len(listed.Closed) != 0 {
		t.Fatalf("drive cards while one PR is open = %+v, want both cards waiting on his tap", listed)
	}
	l.refs["pr:acme/app#42"] = refState{State: "closed"}
	listed := l.listDriveCards("pier", link)
	if len(listed.PRCards) != 0 || len(listed.Closed) != 2 {
		t.Fatalf("drive cards once every PR ended = %+v, want both cards closed, since each draws collapsed with no buttons", listed)
	}
	var lines strings.Builder
	renderDriveCards(&lines, listed, true)
	for _, c := range listed.Closed {
		if c.Ended != "🟣 1 merged, ⚪ 1 closed without merging" || c.Answer != nil || c.Card == nil || !strings.Contains(lines.String(), c.URL+"\t"+card.Title+": "+c.Ended) {
			t.Fatalf("closed card %+v in\n%s\nwant it closed by its ended PRs, with the card as last drawn", c, lines.String())
		}
	}
}

func TestAMovedCardAsksInItsOperatorChannelAndItsDMCardLinksThere(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	recordPlatformChannel(t)
	asked := mergeCard()
	asked.Drive = "brook"
	c := postWaiting(t, l, asked)

	var res map[string]string
	if err := json.Unmarshal(l.do(opMoveCard, map[string]any{"url": c.url(), "channel_id": platformChannel}).Body, &res); err != nil {
		t.Fatal(err)
	}
	ref, err := parsePermalink(res["permalink"])
	if err != nil || ref.channelID != platformChannel {
		t.Fatalf("moved to %q, %v; want a card in G0PLATFORM", res["permalink"], err)
	}
	listed := driveCards(t, l, "brook")
	if len(listed.Questions) != 1 || listed.Questions[0].URL != res["permalink"] || len(listed.Closed) != 1 || listed.Closed[0].ReplacedBy != res["permalink"] {
		t.Fatalf("drive cards = %+v, want the moved card open and the DM card closed, replaced by it", listed)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "Moved to* ") || !strings.Contains(edits[len(edits)-1], "#"+platformChannel) || strings.Contains(edits[len(edits)-1], cardWaitAction) {
		t.Fatalf("DM card edits = %v, want its buttons replaced by Moved to and the channel", edits)
	}
	moved := postedCard{id: c.id.at(platformChannel), thread: cmp.Or(ref.threadTS, ref.ts), ts: ref.ts}
	if bound, err := l.app.poller.threads.bound(l.ctx, platformChannel, []string{moved.thread}); err != nil || !slices.Contains(bound[moved.thread], l.subID) {
		t.Fatalf("sessions on the moved card = %v, %v; want the session that held the DM card", bound, err)
	}
	l.tap(moved.id, mergeTap(moved, 1))
	if ans, done := l.app.cards.answer(platformChannel, moved.thread, "step-3:merge"); !done || ans.Label != "Merge" {
		t.Fatalf("answer = %+v, %v, want his tap on the moved card on record", ans, done)
	}
	l.refused(opMoveCard, map[string]any{"url": c.url(), "channel_id": platformChannel}, "no open card")
}

func TestCanvasDrawsAnOperatorChannelsOwnCanvasOnceAndRedrawsItAfterAndRefusesAnyOtherChannel(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	recordPlatformChannel(t)

	made := drawCanvas(t, l, map[string]any{"name": "platform", "text": "# Platform", "channel_id": platformChannel})
	if page := l.slack.canvasPages()[made.CanvasID]; !made.Created || page.tab != platformChannel || page.title != "platform" || page.page != "# Platform" {
		t.Fatalf("made %+v drawing %+v, want a canvas tab in the operator channel", made, page)
	}
	again := drawCanvas(t, l, map[string]any{"name": "platform", "text": "# Again", "channel_id": platformChannel})
	if again.Created || again.CanvasID != made.CanvasID || l.slack.canvasPages()[made.CanvasID].page != "# Again" {
		t.Fatalf("drawn again %+v, want the channel's canvas found and redrawn in place", again)
	}
	redrawn := drawCanvas(t, l, map[string]any{"name": "platform", "file_id": made.CanvasID, "text": "# Status", "channel_id": platformChannel})
	if redrawn.Created || redrawn.CanvasID != made.CanvasID || l.slack.canvasPages()[made.CanvasID].page != "# Status" {
		t.Fatalf("redrawn %+v, want the same canvas redrawn by its id", redrawn)
	}
	twin, _ := l.slack.TabCanvasContext(context.Background(), platformChannel, "platform", slack.DocumentContent{Markdown: "# Twin"})
	other, _ := l.slack.TabCanvasContext(context.Background(), platformChannel, "notes", slack.DocumentContent{Markdown: "# Notes"})
	kept := drawCanvas(t, l, map[string]any{"name": "platform", "text": "# Platform again", "channel_id": platformChannel})
	pages := l.slack.canvasPages()
	if _, twinLeft := pages[twin]; kept.Created || kept.CanvasID != made.CanvasID || pages[made.CanvasID].page != "# Platform again" || twinLeft || pages[other].page != "# Notes" {
		t.Fatalf("drawn %+v over %+v, want the first same-titled tab redrawn, its twin deleted, and another title's tab kept", kept, pages)
	}
	l.refused(opCanvas, map[string]any{"name": "team", "text": "# Team", "channel_id": testChannel}, "cc-slack transport canvas draws this app's tab in any other channel")
	for canvasID, page := range l.slack.canvasPages() {
		if page.tab == testChannel {
			t.Fatalf("a refused canvas drew %s %+v in %s", canvasID, page, testChannel)
		}
	}
}
