package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/yasyf/cc-interact/agent"
	"github.com/yasyf/cc-interact/consume"
	"github.com/yasyf/cc-interact/event"
)

func fakePresent(t *testing.T) string {
	t.Helper()
	bin := t.TempDir()
	calls := filepath.Join(bin, "calls")
	body := "#!/bin/sh\n{ echo \"$CLAUDE_CODE_SESSION_ID $*\"; cat; echo; } >> '" + calls + "'\n"
	if err := os.WriteFile(filepath.Join(bin, presentBinary), []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return calls
}

func presentCalls(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func mergeCard() statusCard {
	return statusCard{Status: "needs_you", Title: "Merge #41 now?", Body: "CI is green.", Options: []string{"Merge", "Hold"}, Recommended: "Hold", Waits: "step-3:merge"}
}

type postedCard struct {
	id     identity
	thread string
	ts     string
}

func postWaiting(t *testing.T, l *liveDaemon, card statusCard) postedCard {
	t.Helper()
	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": card}).Body, &res); err != nil {
		t.Fatal(err)
	}
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	if res["ts"] == "" || res["permalink"] != id.permalink(id.DMChannelID, res["ts"], res["thread_ts"]) {
		t.Fatalf("dm-status result %v, want the card's ts and permalink", res)
	}
	return postedCard{id: id, thread: res["thread_ts"], ts: res["ts"]}
}

func (c postedCard) url() string { return c.id.permalink(c.id.DMChannelID, c.ts, c.thread) }

func postThread(t *testing.T, l *liveDaemon, text string) string {
	t.Helper()
	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"text": text}).Body, &res); err != nil {
		t.Fatal(err)
	}
	return res["thread_ts"]
}

func postDriveCardDrawnInTextThreadBeforeRootPlacement(t *testing.T, l *liveDaemon, card statusCard) postedCard {
	t.Helper()
	thread := postThread(t, l, "About the merge.")
	drive := card.Drive
	card.Drive = ""
	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": card, "thread_ts": thread}).Body, &res); err != nil {
		t.Fatal(err)
	}
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	if res["thread_ts"] != thread || res["ts"] == thread {
		t.Fatalf("dm-status result %v, want the card posted under text thread %s", res, thread)
	}
	l.app.cards.mu.Lock()
	l.app.cards.threads[threadKey(id.DMChannelID, thread)].Waiting[card.Waits].Card.Drive = drive
	l.app.cards.mu.Unlock()
	return postedCard{id: id, thread: thread, ts: res["ts"]}
}

func (c postedCard) bareLink() string { return c.id.permalink(c.id.DMChannelID, c.ts, "") }

func answerOnBoard(t *testing.T, l *liveDaemon, c postedCard, label string) cardAnswerResult {
	t.Helper()
	var res cardAnswerResult
	body := map[string]any{"waits": "step-3:merge", "url": c.url(), "label": label, "via": "http://127.0.0.1:7000/p/asks--ab12"}
	if err := json.Unmarshal(l.do(opCardAnswer, body).Body, &res); err != nil {
		t.Fatal(err)
	}
	return res
}

func TestBoardAnswerFiresTheOneCaptureAndLaterAnswersLose(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())

	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opCardAnswer, mustJSON(map[string]any{
		"waits": "step-3:merge", "url": c.url(), "label": "Ship", "via": "http://127.0.0.1:7000/p/asks--ab12",
	})); err == nil || !strings.Contains(err.Error(), "not one of waiting card") {
		t.Fatalf("a board answer outside the options: %v", err)
	}
	if res := answerOnBoard(t, l, c, "Hold"); !res.Answered || res.Label != "Hold" {
		t.Fatalf("first board answer = %+v, want it to win", res)
	}
	payloads := strings.Join(l.channelPayloads(), "\n")
	for _, part := range []string{`"waits":true`, `"label":"Hold"`, `"via":"http://127.0.0.1:7000/p/asks--ab12"`, `which answers Slack card `} {
		if !strings.Contains(payloads, part) {
			t.Fatalf("channel payloads %s lack %s", payloads, part)
		}
	}
	got := l.inject(agent.TopLevel)
	if !strings.Contains(got, "Board answer from") || !strings.Contains(got, `answered the waiting ask "step-3:merge" with "Hold"`) ||
		!strings.Contains(got, "on the cc-present board http://127.0.0.1:7000/p/asks--ab12, which answers Slack card ") {
		t.Fatalf("directive = %q, want the board answer and its capture", got)
	}
	if !strings.Contains(payloads, `"capture":"yasyf answered \"Merge #41 now?\" with \"Hold\" at `) {
		t.Fatalf("channel payloads %s lack the capture, which a proven channel's tag alone carries", payloads)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *Hold* · answered on ") ||
		!strings.Contains(edits[len(edits)-1], "http://127.0.0.1:7000/p/asks--ab12|the board") || strings.Contains(edits[len(edits)-1], cardWaitAction) {
		t.Fatalf("card edits %v, want the board's answer linked in place of the buttons", edits)
	}

	push := cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "1:step-3:merge", Value: string(mustJSON(askTap{ID: "step-3:merge", Label: "Merge", Question: "Merge #41 now?"})),
		ActionTS: fmt.Sprintf("%d.000100", time.Now().Unix()), Seq: "001800000100000-abcd0200"}
	l.tap(c.id, push)
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a Slack tap after the board answered steered %q", got)
	}
	if res := answerOnBoard(t, l, c, "Merge"); res.Answered || !res.Already || res.Label != "Hold" {
		t.Fatalf("a second board answer = %+v, want a refusal naming the winner", res)
	}
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a losing board answer steered %q", got)
	}
}

func TestACardThatSupersedesAPickClosesTheOldPostWithItsOutcome(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	var text map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"text": "Merge #41 now? Reply A to merge or B to hold."}).Body, &text); err != nil {
		t.Fatal(err)
	}
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	pick := id.permalink(id.DMChannelID, text["ts"], "")
	elsewhere := mergeCard()
	elsewhere.Supersedes = []string{"https://example.slack.com/archives/C0OTHER123/p1800000000000100"}
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, mustJSON(map[string]any{"card": elsewhere})); err == nil || !strings.Contains(err.Error(), "only the bot's earlier posts in your DM") {
		t.Fatalf("a card superseding a post outside the DM: %v", err)
	}
	card := mergeCard()
	card.Supersedes = []string{pick}
	c := postWaiting(t, l, card)
	pickEdits := func() []string {
		var out []string
		for _, e := range l.slack.edited() {
			if e.ts == text["ts"] {
				out = append(out, e.text)
			}
		}
		return out
	}
	if got := pickEdits(); len(got) != 1 || !strings.Contains(got[0], "is asked again as a card with buttons") || !strings.Contains(got[0], c.url()) {
		t.Fatalf("pick edits after the card posted = %q, want one pointing to the card", got)
	}

	reply := id.permalink(id.DMChannelID, "1800000009.000100", "")
	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": reply}).Body, &res); err != nil || !res.Answered {
		t.Fatalf("relayed answer = %+v, %v; want it answered", res, err)
	}
	if got := l.inject(agent.TopLevel); !strings.Contains(got, "Answer relayed from") || !strings.Contains(got, "on Slack message "+reply) {
		t.Fatalf("directive = %q, want the relayed answer named with its Slack message", got)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], reply+"|Slack") {
		t.Fatalf("card edits %v, want the answer linked to the Slack message it came from", edits)
	}
	if got := pickEdits(); len(got) != 2 || !strings.Contains(got[1], "answered *Hold*") || !strings.Contains(got[1], c.url()) {
		t.Fatalf("pick edits after the answer = %q, want the outcome linked to the card", got)
	}
}

func TestARelayedAnswerSettlesACardWhoseSessionHasEnded(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	if _, err := l.srv.DB().ExecContext(l.ctx, `UPDATE watches SET status = 'stopped' WHERE kind = 'dm'`); err != nil {
		t.Fatal(err)
	}
	reply := c.id.permalink(c.id.DMChannelID, "1800000009.000100", "")

	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"url": c.url(), "label": "hold it until the stack lands", "other": true, "via": reply}).Body, &res); err != nil || !res.Answered {
		t.Fatalf("answer on an ended session's card = %+v, %v; want it settled", res, err)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], reply+"|hold it until the stack lands") || strings.Contains(edits[len(edits)-1], cardWaitAction) {
		t.Fatalf("card edits %v, want the answer drawn in place of the buttons", edits)
	}
	if got := l.inject(agent.TopLevel); strings.Contains(got, "hold it until the stack lands") {
		t.Fatalf("directive = %q, want no session told of an answer whose asker ended", got)
	}
}

func TestAReplyACardRecordedAsItsAnswerIsNotOwed(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	if _, _, err := insertWatch(l.ctx, l.srv.DB(), l.subID, agent.TopLevel, kindChannel, c.id.DMChannelID, "", "1900000000.000000", time.Now()); err != nil {
		t.Fatal(err)
	}
	before, after := formatTS(tsTime(c.ts).Add(time.Second/2)), formatTS(tsTime(c.ts).Add(time.Hour))
	for _, ts := range []string{before, after} {
		if err := l.app.owed.owe(l.ctx, owedReply{ThreadTS: c.thread, TS: ts, Text: "1+2", Permalink: c.id.permalink(c.id.DMChannelID, ts, c.thread)}); err != nil {
			t.Fatal(err)
		}
	}

	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"url": c.url(), "label": "1+2: merge it", "other": true, "via": c.id.permalink(c.id.DMChannelID, before, c.thread)}).Body, &res); err != nil || !res.Answered {
		t.Fatalf("answer = %+v, %v; want the card answered", res, err)
	}

	var owed dmOwedResult
	if err := json.Unmarshal(l.do(opDMOwed, nil).Body, &owed); err != nil {
		t.Fatal(err)
	}
	if len(owed.Replies) != 1 || owed.Replies[0].TS != after {
		t.Fatalf("owed %+v, want only the reply after the card's answer", owed.Replies)
	}
	stored, err := l.app.owed.list(l.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 1 {
		t.Fatalf("stored owed %+v, want the answered reply gone for good", stored)
	}
}

func TestCardAnswerFindsTheCardAtItsPermalinkWhateverIDTheCallerKnowsItBy(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	boardCard := mergeCard()
	boardCard.Waits = "card-rmw8sh2p2"
	c := postWaiting(t, l, boardCard)
	via := "http://127.0.0.1:7000/p/asks--ab12"

	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"waits": "rmw8sh2p2", "url": c.url(), "label": "Hold", "via": via}).Body, &res); err != nil || !res.Answered {
		t.Fatalf("answer under the board's id = %+v, %v; want the card at the permalink answered", res, err)
	}
	if got := l.inject(agent.TopLevel); !strings.Contains(got, `answered the waiting ask "card-rmw8sh2p2" with "Hold"`) {
		t.Fatalf("directive = %q, want the answer under the card's own waits id", got)
	}

	unnamed := statusCard{Status: "needs_you", Title: "Release now?", Body: "The build is green.", Options: []string{"Release", "Wait"}, Recommended: "Wait", Waits: "step-5:release"}
	c2 := postWaiting(t, l, unnamed)
	res = cardAnswerResult{}
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"url": c2.url(), "label": "Wait", "via": via}).Body, &res); err != nil || !res.Answered {
		t.Fatalf("answer with no waits id = %+v, %v; want the card at the permalink answered", res, err)
	}

	nowhere := c.id.permalink(c.id.DMChannelID, "1800000099.000100", "")
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opCardAnswer, mustJSON(map[string]any{"url": nowhere, "label": "Hold", "via": via})); err == nil || !strings.Contains(err.Error(), "no waiting card") {
		t.Fatalf("an answer at a permalink with no waiting card: %v", err)
	}
}

func TestAWithdrawnCardKeepsItsWholeReason(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	reason := strings.Repeat("Nothing is owed from you, since the judge decides once. ", 10) + "Last words."
	l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": reason, "withdrawn": true, "via": "http://127.0.0.1:7000/p/asks--ab12"})
	edits := editsOf(l.slack.edited(), c.ts)
	if len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "Last words.") {
		t.Fatalf("card edits %v, want the reason whole", edits)
	}
}

func TestAWithdrawnCardShowsItsReasonInPlaceOfTheButtonsOnce(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	withdraw := map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "superseded by step 4", "withdrawn": true, "via": "http://127.0.0.1:7000/p/asks--ab12"}

	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opCardAnswer, mustJSON(map[string]any{
		"waits": "step-3:merge", "url": c.url(), "label": "superseded", "withdrawn": true, "settled": true, "via": "http://127.0.0.1:7000/p/asks--ab12",
	})); err == nil || !strings.Contains(err.Error(), "withdrawn takes the reason as its label") {
		t.Fatalf("a withdrawal that also settles: %v", err)
	}
	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, withdraw).Body, &res); err != nil || !res.Answered {
		t.Fatalf("withdraw = %+v, %v; want it answered", res, err)
	}
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a withdrawn card steered the session: %q", got)
	}
	edits := editsOf(l.slack.edited(), c.ts)
	if len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "*Withdrawn:* ") || !strings.Contains(edits[len(edits)-1], "http://127.0.0.1:7000/p/asks--ab12|superseded by step 4") ||
		!strings.Contains(edits[len(edits)-1], "Merge #41 now?") || strings.Contains(edits[len(edits)-1], cardWaitAction) {
		t.Fatalf("card edits %v, want the title kept and the reason in place of the buttons", edits)
	}
	if got := l.slack.reactedTo(c.ts); !slices.Equal(got, []string{cardWithdrawnReaction}) {
		t.Fatalf("reactions on the card = %q, want the withdrawn one", got)
	}
	if res := answerOnBoard(t, l, c, "Merge"); res.Answered {
		t.Fatalf("an answer after the card was withdrawn = %+v, want it refused", res)
	}
	if err := json.Unmarshal(l.do(opCardAnswer, withdraw).Body, &res); err != nil || res.Answered {
		t.Fatalf("a second withdrawal = %+v, %v; want it refused", res, err)
	}
	if got, n := l.slack.reactedTo(c.ts), len(editsOf(l.slack.edited(), c.ts)); len(got) != 1 || n != len(edits) {
		t.Fatalf("after a repeat, reactions %q and %d edits, want the card left as it was", got, n)
	}
}

func TestAnAnsweredCardGetsTheAnsweredReaction(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	if res := answerOnBoard(t, l, c, "Merge"); !res.Answered {
		t.Fatalf("board answer = %+v, want it answered", res)
	}
	if got := l.slack.reactedTo(c.ts); !slices.Equal(got, []string{cardAnsweredReaction}) {
		t.Fatalf("reactions on the card = %q, want the answered one", got)
	}
}

func TestASettledCardShowsItsOutcomeAndTellsNoSession(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	settle := map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Landed on dev as 5480445", "other": true, "settled": true, "via": "https://github.com/acme/app/pull/41"}

	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opCardAnswer, mustJSON(map[string]any{
		"waits": "step-3:merge", "url": c.url(), "label": "Merge", "settled": true, "via": "https://github.com/acme/app/pull/41",
	})); err == nil || !strings.Contains(err.Error(), "settled takes a written-in outcome") {
		t.Fatalf("a settled answer naming an option: %v", err)
	}
	var res cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, settle).Body, &res); err != nil || !res.Answered {
		t.Fatalf("settle = %+v, %v; want it answered", res, err)
	}
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a settled card steered the session: %q", got)
	}
	if payloads := strings.Join(l.channelPayloads(), "\n"); strings.Contains(payloads, "Landed on dev") {
		t.Fatalf("a settled card reached the channel: %s", payloads)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "https://github.com/acme/app/pull/41|Landed on dev as 5480445") ||
		strings.Contains(edits[len(edits)-1], cardWaitAction) {
		t.Fatalf("card edits %v, want the outcome linked in place of the buttons", edits)
	}
	if res := answerOnBoard(t, l, c, "Merge"); res.Answered || !res.Already || res.Label != "Landed on dev as 5480445" {
		t.Fatalf("an answer after the card settled = %+v, want it refused naming the settled outcome", res)
	}
}

func TestWrittenInAnswerFromTheOtherModalAnswersTheCardOnce(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	push := func(actionID string, k askTap, seq string) cardActionPush {
		return cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: actionID, Value: string(mustJSON(k)), ActionTS: fmt.Sprintf("%d.000%s", time.Now().Unix(), seq[len(seq)-3:]), Seq: seq}
	}

	l.tap(c.id, push(cardOtherAction+"step-3:merge", askTap{ID: "step-3:merge", Label: cardOtherLabel, Question: "Merge #41 now?"}, "001800000100000-abcd0301"))
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a bare Other tap steered %q; only the modal's written answer answers", got)
	}
	l.tap(c.id, push(cardWroteAction+"step-3:merge", askTap{ID: "step-3:merge", Label: "  ", Question: "Merge #41 now?"}, "001800000100000-abcd0302"))
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("an empty written answer steered %q", got)
	}
	written := askTap{ID: "step-3:merge", Label: "Merge after the 5pm freeze", Question: "Merge #41 now?", Options: []string{"Hold", "Merge"}}
	l.tap(c.id, push(cardWroteAction+"step-3:merge", written, "001800000100000-abcd0303"))
	if !strings.Contains(strings.Join(l.channelPayloads(), "\n"), `"other":true`) {
		t.Fatal("the written answer's slack.action does not say it is an Other")
	}
	got := l.inject(agent.TopLevel)
	if !strings.Contains(got, "Slack answer written in from") || !strings.Contains(got, `with "Merge after the 5pm freeze"`) || !strings.Contains(got, "record the capture") {
		t.Fatalf("directive = %q, want the written answer handed to the lane with its capture", got)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *Other:* Merge after the 5pm freeze") {
		t.Fatalf("card edits %v, want the written answer on the card", edits)
	}
	l.tap(c.id, push(cardWaitAction+"0:step-3:merge", askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?"}, "001800000100000-abcd0304"))
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("a tap after the written answer steered %q", got)
	}
}

func newCardLinked(blocks string, c postedCard) bool {
	return strings.Contains(blocks, cardRewordedLine) && strings.Contains(blocks, "/p"+strings.ReplaceAll(c.ts, ".", ""))
}

func TestAReusedOpenWaitsIDWithNewWordsEditsTheCardInPlaceWithItsButtonsAndPostsNothing(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	posts := len(l.slack.sent())
	if same := postWaiting(t, l, mergeCard()); same.ts != c.ts || len(l.slack.sent()) != posts {
		t.Fatalf("asking the same card again posted %d new messages, want none", len(l.slack.sent())-posts)
	}

	redrawn := mergeCard()
	redrawn.Title = "Merge #41 before the freeze?"
	c2 := postWaiting(t, l, redrawn)
	if c2.ts != c.ts {
		t.Fatalf("new words landed at %s, want the card at %s edited in place", c2.ts, c.ts)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "Merge #41 before the freeze?") || !strings.Contains(edits[len(edits)-1], cardWaitAction) || strings.Contains(edits[len(edits)-1], cardRewordedLine) {
		t.Fatalf("card edits %v, want the new question drawn over the card with its buttons", edits)
	}
	if sent := l.slack.sent()[posts:]; len(sent) != 0 {
		t.Fatalf("posts after the new words = %+v, want none: the card is edited in place", sent)
	}
	answerOnBoard(t, l, c2, "Merge")
	raw := mustJSON(map[string]any{"card": redrawn})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, raw); err == nil || !strings.Contains(err.Error(), `was answered with "Merge"`) {
		t.Fatalf("re-asking an answered card: %v", err)
	}
}

func TestNewWordsWithdrawTheCardsCopies(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	copied := legacyCopy(t, l, c.url(), postThread(t, l, "About the merge."))

	redrawn := mergeCard()
	redrawn.Title = "Merge #41 before the freeze?"
	posts := len(l.slack.sent())
	postWaiting(t, l, redrawn)
	redrawn.Title = "Merge #41 after the freeze?"
	postWaiting(t, l, redrawn)

	if len(l.slack.sent()) != posts {
		t.Fatalf("two rewords posted %d messages, want none", len(l.slack.sent())-posts)
	}
	if edits := editsOf(l.slack.edited(), copied.TS); len(edits) != 1 || !strings.Contains(edits[0], cardRedrawnLine) || strings.Contains(edits[0], cardCopyAction) {
		t.Fatalf("copy edits = %v, want the copy withdrawn once to a line linking the card, with no buttons", edits)
	}
}

func TestACardDrawnAgainWithItsWordsRedrawsItsCopiesFromIt(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	copied := legacyCopy(t, l, c.url(), postThread(t, l, "About the merge."))
	posts := len(l.slack.sent())

	postWaiting(t, l, mergeCard())

	if len(l.slack.sent()) != posts {
		t.Fatalf("drawing the card again posted %d messages, want none", len(l.slack.sent())-posts)
	}
	if edits := editsOf(l.slack.edited(), copied.TS); len(edits) != 1 || !strings.Contains(edits[0], cardOtherAction+"step-3:merge") || !strings.Contains(edits[0], cardCopyAction) {
		t.Fatalf("copy edits = %v, want the copy redrawn once from the card, with its answers and Other", edits)
	}
}

func TestATextEditOfACardIsRefusedForARedraw(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	edits := len(l.slack.edited())

	for _, channel := range []string{c.id.DMChannelID, testUser} {
		l.refused(opEdit, l.hooked(opEdit, map[string]any{"channel_id": channel, "ts": c.ts, "text": "Merge #41 before the freeze?"}), "this message draws the card "+c.url()+", and an edit with no blocks replaces its layout and buttons with plain text: redraw it with dm-status")
	}

	if len(l.slack.edited()) != edits {
		t.Fatal("a refused text edit of a card still edited it")
	}
}

func TestAWithdrawnWaitsIDAskedAgainRevivesTheCardInPlace(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "acme/app#41 is closed", "withdrawn": true, "via": c.url()})
	posts, unreacted := len(l.slack.sent()), l.slack.callCount("reactions.remove")

	again := postWaiting(t, l, mergeCard())

	if again.ts != c.ts || again.thread != c.thread || len(l.slack.sent()) != posts {
		t.Fatalf("asking again posted %d new messages at %s, want the card at %s revived in place and nothing posted", len(l.slack.sent())-posts, again.ts, c.ts)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || strings.Contains(edits[len(edits)-1], "Withdrawn") || !strings.Contains(edits[len(edits)-1], "Merge #41 now?") {
		t.Fatalf("card edits %v, want the question and its buttons back with the withdrawn line gone", edits)
	}
	if l.slack.callCount("reactions.remove") == unreacted {
		t.Fatal("the revived card kept its withdrawn mark")
	}
	if res := answerOnBoard(t, l, again, "Merge"); !res.Answered {
		t.Fatalf("a tap on the revived card was not taken: %+v", res)
	}
	raw := mustJSON(map[string]any{"card": mergeCard()})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, raw); err == nil || !strings.Contains(err.Error(), `was answered with "Merge"`) {
		t.Fatalf("re-asking a card he answered: %v", err)
	}
}

func TestWaitingCardsTellTheBoardOnPostAndOnASlackAnswer(t *testing.T) {
	calls := fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	l.do(opDMStatus, map[string]any{"card": mergeCard(), "mirrored": true})
	if got := presentCalls(t, calls); got != "" {
		t.Fatalf("a card already on the board told it again: %q", got)
	}
	l.do(opDMStatus, map[string]any{"card": statusCard{Status: "info", Title: "Landed"}})
	if got := presentCalls(t, calls); got != "" {
		t.Fatalf("a card that waits on nothing told the board: %q", got)
	}
	card := mergeCard()
	card.Waits = "step-4:deploy"
	card.Refs = []cardLink{{URL: "https://github.com/acme/app/pull/41"}, {URL: "https://buildkite.com/acme/app/builds/7"}}
	c := postWaiting(t, l, card)
	got := presentCalls(t, calls)
	for _, part := range []string{
		testSession + " slack-sync posted --session " + testSession, `"waits":"step-4:deploy"`, `"options":["Hold","Merge"]`,
		`"prs":[{"repo":"acme/app","number":41}]`,
		`"recommended":"Hold"`, `"permalink":` + string(mustJSON(c.id.permalink(c.id.DMChannelID, c.ts, c.thread))),
	} {
		if !strings.Contains(got, part) {
			t.Fatalf("cc-present calls %q lack %s", got, part)
		}
	}

	push := cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "0:step-4:deploy", Value: string(mustJSON(askTap{ID: "step-4:deploy", Label: "Hold", Question: card.Title})),
		ActionTS: fmt.Sprintf("%d.000100", time.Now().Unix()), Seq: "001800000100000-abcd0400"}
	l.tap(c.id, push)
	got = strings.TrimPrefix(presentCalls(t, calls), got)
	if !strings.Contains(got, testSession+" slack-sync answered --session "+testSession) || !strings.Contains(got, `"waits":"step-4:deploy"`) || !strings.Contains(got, `"label":"Hold"`) {
		t.Fatalf("cc-present calls after the tap %q, want the answer sent to the board", got)
	}
	card.Waits, card.Refs = "step-5:release", nil
	c5 := postWaiting(t, l, card)
	before := presentCalls(t, calls)
	l.do(opCardAnswer, map[string]any{"waits": "step-5:release", "url": c5.url(), "label": "Merge", "via": "http://127.0.0.1:7000/p/asks--ab12"})
	if after := presentCalls(t, calls); after != before {
		t.Fatalf("a board answer echoed back to the board: %q", strings.TrimPrefix(after, before))
	}
}

func mirroredCard(t *testing.T, l *liveDaemon, body map[string]any) postedCard {
	t.Helper()
	body["mirrored"] = true
	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, body).Body, &res); err != nil {
		t.Fatal(err)
	}
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	return postedCard{id: id, thread: res["thread_ts"], ts: res["ts"]}
}

func (l *liveDaemon) postedAt(t *testing.T, ts string) fakePost {
	t.Helper()
	sent := l.slack.sent()
	i := slices.IndexFunc(sent, func(p fakePost) bool { return p.ts == ts })
	if i < 0 {
		t.Fatalf("no post at %s in %+v", ts, sent)
	}
	return sent[i]
}

func TestABoardCardReachesSlackWithItsImageAndButtonsAndATapAnswersTheBoard(t *testing.T) {
	calls := fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	bucket := withBucket(t, l)
	card := mergeCard()
	c := mirroredCard(t, l, map[string]any{"card": card, "files": []string{writeFile(t, "Feed first.png", pngBytes)}})

	post := l.postedAt(t, c.ts)
	if urls := imageURLs(t, post.blocks); len(urls) != 1 || bucket.body(t, urls[0]) != pngBytes {
		t.Fatalf("image urls %v, want the card's one picture drawn in its first post", urls)
	}
	if shares := slices.DeleteFunc(l.slack.sent(), func(p fakePost) bool { return p.blocks != "" }); len(shares) != 0 {
		t.Fatalf("shares %+v, want no message but the card", shares)
	}
	if !strings.Contains(post.blocks, "Feed first.png") {
		t.Fatalf("blocks %s lack the image's title", post.blocks)
	}
	for _, button := range []string{"Hold (Recommended)", "Merge", cardOtherLabel, cardExplainLabel} {
		if !strings.Contains(post.blocks, button) {
			t.Fatalf("blocks %s lack the %s button", post.blocks, button)
		}
	}
	if got := presentCalls(t, calls); got != "" {
		t.Fatalf("a card from the board told the board it was posted: %q", got)
	}

	l.tap(c.id, cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWaitAction + "0:" + card.Waits, Value: string(mustJSON(askTap{ID: card.Waits, Label: "Hold", Question: card.Title})),
		ActionTS: fmt.Sprintf("%d.000100", time.Now().Unix()), Seq: "001800000100000-abcd0500"})
	got := presentCalls(t, calls)
	if !strings.Contains(got, "slack-sync answered") || !strings.Contains(got, `"label":"Hold"`) || !strings.Contains(got, `"waits":"`+card.Waits+`"`) {
		t.Fatalf("cc-present calls after the tap %q, want the answer sent to the board", got)
	}
	edits := slices.DeleteFunc(l.slack.edited(), func(e fakeEdit) bool { return e.ts != c.ts })
	if len(edits) == 0 || len(imageURLs(t, edits[len(edits)-1].blocks)) != 0 {
		t.Fatalf("edits %+v, want the tapped card to collapse past its image", edits)
	}
}

func TestAResentCardKeepsItsPicturesAndOnlyNewOnesUpload(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	bucket := withBucket(t, l)
	card := mergeCard()
	png := writeFile(t, "Feed first.png", pngBytes)
	c := mirroredCard(t, l, map[string]any{"card": card, "files": []string{png}})

	l.do(opDMStatus, map[string]any{"card": card, "mirrored": true, "files": []string{png}})
	if n := bucket.put(); n != 1 {
		t.Fatalf("%d uploads after the same picture came again, want the one", n)
	}
	edits := slices.DeleteFunc(l.slack.edited(), func(e fakeEdit) bool { return e.ts != c.ts })
	urls := imageURLs(t, edits[len(edits)-1].blocks)
	if len(urls) != 1 || bucket.body(t, urls[0]) != pngBytes {
		t.Fatalf("image urls %v after the same picture came again, want it still shown", urls)
	}

	l.do(opDMStatus, map[string]any{"card": card, "mirrored": true, "files": []string{writeFile(t, "Feed first.png", gifBytes)}})
	if n := bucket.put(); n != 2 {
		t.Fatalf("%d uploads after a new picture came, want a second", n)
	}
	edits = slices.DeleteFunc(l.slack.edited(), func(e fakeEdit) bool { return e.ts != c.ts })
	if urls := imageURLs(t, edits[len(edits)-1].blocks); len(urls) != 1 || bucket.body(t, urls[0]) != gifBytes {
		t.Fatalf("image urls %v, want the new picture in place of the old one", urls)
	}
}

func TestOnlyAWaitingCardCarriesImages(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	png := writeFile(t, "a.png", pngBytes)
	card := mergeCard()
	for name, body := range map[string]map[string]any{
		"a status card":           {"card": statusCard{Status: "info", Title: "Landed"}, "mirrored": true, "files": []string{png}},
		"a file that is no image": {"card": card, "mirrored": true, "files": []string{writeFile(t, "a.txt", "plain words")}},
	} {
		if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, mustJSON(body)); err == nil {
			t.Errorf("%s: dm-status took it", name)
		}
	}
}

func TestABoardQuestionPostsWithNoRecommendationOrNoPresetAnswers(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	unrecommended := mirroredCard(t, l, map[string]any{"card": statusCard{Status: "needs_you", Title: "Which one?", Waits: "pick", Options: []string{"This", "That"}}})
	blocks := l.postedAt(t, unrecommended.ts).blocks
	if strings.Contains(blocks, cardRecommended) || !strings.Contains(blocks, "This") || !strings.Contains(blocks, "That") {
		t.Fatalf("blocks %s, want both answers and neither marked recommended", blocks)
	}
	var answer cardAnswerResult
	if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"waits": "pick", "url": unrecommended.url(), "label": "That", "via": "http://127.0.0.1:7000/p/asks--ab12"}).Body, &answer); err != nil {
		t.Fatal(err)
	}
	if !answer.Answered {
		t.Fatalf("board answer = %+v, want it to win", answer)
	}

	written := mirroredCard(t, l, map[string]any{"card": statusCard{Status: "needs_you", Title: "What should the title say?", Waits: "title"}})
	blocks = l.postedAt(t, written.ts).blocks
	if !strings.Contains(blocks, cardAnswerLabel) || !strings.Contains(blocks, cardWriteTap) || strings.Contains(blocks, `"text":"`+cardOtherLabel+`"`) {
		t.Fatalf("blocks %s, want one Answer button and its hint", blocks)
	}

	handPosted := statusCard{Status: "needs_you", Title: "Which one?", Waits: "pick-2", Options: []string{"This", "That"}}
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, mustJSON(map[string]any{"card": handPosted})); err == nil {
		t.Fatal("a hand-posted question with no recommendation was taken")
	}
}

func TestAReplyAboutAWaitingCardLandsInThatCardsThread(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	l.do(opDMStatus, map[string]any{"text": "Merging lands #41 before the freeze; holding waits for Monday.", "about": "step-3:merge"})
	posts := l.slack.sent()
	if got := posts[len(posts)-1]; got.threadTS != c.ts || !strings.HasPrefix(got.text, "Merging lands #41") {
		t.Fatalf("reply = %+v, want it in the card's thread %s", got, c.ts)
	}
	raw := mustJSON(map[string]any{"text": "and one more thing", "about": "step-9:nothing"})
	if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, raw); err == nil || !strings.Contains(err.Error(), `no waiting card "step-9:nothing"`) {
		t.Fatalf("a reply about an unknown card: %v", err)
	}
}

func TestAMirroredCardLandsAtTheDMRootAndNewWordsEditItAndPostNothing(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	if post := l.postedAt(t, c.ts); post.threadTS != "" || c.thread != c.ts {
		t.Fatalf("mirrored card = %+v at thread %s, want it at the DM root with its own thread", post, c.thread)
	}
	redrawn := mergeCard()
	redrawn.Title = "Merge #41 before the freeze?"
	again := mirroredCard(t, l, map[string]any{"card": redrawn, "thread_ts": c.thread})
	sent := l.slack.sent()
	if again.ts != c.ts || again.thread != c.thread || len(sent) != 1 || len(editsOf(l.slack.edited(), c.ts)) != 1 {
		t.Fatalf("new words gave %+v over %+v with posts %+v: want the same message edited and nothing posted", again, c, sent)
	}
}

func portCard(answered postedCard) statusCard {
	card := mergeCard()
	card.Title = "Port, old tree to new: dev #41: Merge it now?"
	card.Body = "CI is green on dev."
	card.Replaces = answered.url()
	return card
}

func TestNewWordsOnAnAnsweredBoardCardRedrawItInPlaceAndAskNothing(t *testing.T) {
	calls := fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	answerOnBoard(t, l, c, "Hold")
	l.inject(agent.TopLevel)
	posts, edits, told := len(l.slack.sent()), len(editsOf(l.slack.edited(), c.ts)), presentCalls(t, calls)

	again := mirroredCard(t, l, map[string]any{"card": portCard(c)})

	if again.ts != c.ts || again.thread != c.thread || len(l.slack.sent()) != posts {
		t.Fatalf("new words on an answered card gave %+v and %d new posts, want the card at %s and no post", again, len(l.slack.sent())-posts, c.ts)
	}
	drawn := editsOf(l.slack.edited(), c.ts)
	if len(drawn) != edits+1 {
		t.Fatalf("card edits %v, want one more after the new words", drawn)
	}
	last := drawn[len(drawn)-1]
	if !strings.Contains(last, "Port, old tree to new: dev #41: Merge it now?") || !strings.Contains(last, "✓ *Hold* · answered") || strings.Contains(last, cardWaitAction) {
		t.Fatalf("card redrawn as %s, want the new title over his answer and no buttons", last)
	}
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("new words on an answered card steered %q", got)
	}
	if got := presentCalls(t, calls); got != told {
		t.Fatalf("new words on an answered card told the board %q", strings.TrimPrefix(got, told))
	}
	if ans, done := l.app.cards.answer(c.id.DMChannelID, c.thread, "step-3:merge"); !done || ans.Label != "Hold" {
		t.Fatalf("answer after new words = %+v, %v; want his Hold kept", ans, done)
	}

	redrawCard(t, l, c)
	if redrawn := editsOf(l.slack.edited(), c.ts); len(redrawn) != edits+1 || !strings.Contains(redrawn[len(redrawn)-1], "Port, old tree to new: dev #41: Merge it now?") ||
		strings.Contains(redrawn[len(redrawn)-1], "Merge #41 now?") || !strings.Contains(redrawn[len(redrawn)-1], "✓ *Hold* · answered") {
		t.Fatalf("card edits %v, want the next redraw, drawing the same blocks, skipped and the new title kept over his answer", redrawn)
	}
}

func TestNewWordsOnAWithdrawnBoardCardKeepItWithdrawn(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "the port card asks it now", "withdrawn": true, "via": c.id.permalink(c.id.DMChannelID, "1800000009.000100", "")})
	posts, edits, unreacted := len(l.slack.sent()), len(editsOf(l.slack.edited(), c.ts)), l.slack.callCount("reactions.remove")

	again := mirroredCard(t, l, map[string]any{"card": portCard(c)})

	drawn := editsOf(l.slack.edited(), c.ts)
	if again.ts != c.ts || len(l.slack.sent()) != posts || len(drawn) != edits+1 {
		t.Fatalf("new words on a withdrawn card gave %+v, %d new posts and edits %v, want one edit in place and no post", again, len(l.slack.sent())-posts, drawn)
	}
	if last := drawn[len(drawn)-1]; !strings.Contains(last, "Port, old tree to new: dev #41: Merge it now?") || !strings.Contains(last, "*Replaced:*") || strings.Contains(last, cardWaitAction) {
		t.Fatalf("card redrawn as %s, want the new title over its replaced line and no buttons", last)
	}
	if ans, done := l.app.cards.answer(c.id.DMChannelID, c.thread, "step-3:merge"); !done || !ans.Withdrawn || l.slack.callCount("reactions.remove") != unreacted {
		t.Fatalf("answer after new words = %+v, %v; want the card still withdrawn with its mark", ans, done)
	}
}

func redrawCard(t *testing.T, l *liveDaemon, c postedCard) {
	t.Helper()
	if _, err := l.app.cards.redraw(l.ctx, l.app.newAPI(c.id.Token), c.id.DMChannelID, c.thread, c.ts, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func handEdit(t *testing.T, l *liveDaemon, c postedCard, blocks ...map[string]any) {
	t.Helper()
	title := map[string]any{"type": "header", "text": map[string]any{"type": "plain_text", "text": "Port, old tree to new: dev #41: Merge it now?"}}
	l.post(opEdit, map[string]any{"channel_id": testUser, "ts": c.ts, "text": "Port, old tree to new: dev #41: Merge it now?", "blocks": append([]map[string]any{title}, blocks...)})
}

func TestAHandEditedCardPostKeepsItsWordsWhenItsCardRedraws(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	l.do(opCardAnswer, map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "the port card asks it now", "withdrawn": true, "via": c.id.permalink(c.id.DMChannelID, "1800000009.000100", "")})
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "*Replaced:*") {
		t.Fatalf("card edits %v, want the replaced line drawn", edits)
	}
	handEdit(t, l, c, map[string]any{"type": "section", "text": map[string]any{"type": "mrkdwn", "text": "Landed on dev."}})
	edits := len(editsOf(l.slack.edited(), c.ts))

	redrawCard(t, l, c)

	if got := editsOf(l.slack.edited(), c.ts); len(got) != edits || strings.Contains(got[len(got)-1], "Replaced:") || !strings.Contains(got[len(got)-1], "Landed on dev.") {
		t.Fatalf("card edits %v after a redraw, want the hand edit left as it is", got)
	}
}

func TestATapOnAHandEditedCardPostDrawsOnTheEditedPost(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	handEdit(t, l, c, map[string]any{"type": "section", "block_id": cardWaitBlock, "text": map[string]any{"type": "mrkdwn", "text": "Waiting on you."}})

	l.tap(c.id, cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardExplainAction + "step-3:merge", Value: string(mustJSON(askTap{ID: "step-3:merge", Label: cardExplainLabel, Question: "Merge #41 now?"})),
		ActionTS: fmt.Sprintf("%d.000700", time.Now().Unix()), Seq: "001800000100000-abcd0700"})

	edits := editsOf(l.slack.edited(), c.ts)
	if last := edits[len(edits)-1]; !strings.Contains(last, "Port, old tree to new: dev #41: Merge it now?") || !strings.Contains(last, "You asked for more") || strings.Contains(last, "Merge #41 now?") {
		t.Fatalf("card after Explain more = %s, want the hint drawn on the hand-edited post", last)
	}
}

func TestAResendOfABoardCardCCSlackNoLongerHoldsRefusesAClosedPost(t *testing.T) {
	for name, forget := range map[string]func(*liveDaemon, postedCard){
		"its live cards were pruned": forgetCard,
		"its session let go of its thread": func(l *liveDaemon, c postedCard) {
			l.do(opUnfollow, map[string]string{"channel_id": c.id.DMChannelID, "thread_ts": c.thread})
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
			answerOnBoard(t, l, c, "Hold")
			forget(l, c)
			posts, edits := len(l.slack.sent()), len(l.slack.edited())

			raw := mustJSON(map[string]any{"card": portCard(c), "mirrored": true})
			if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, raw); err == nil || !strings.Contains(err.Error(), "no answer left to tap") || !strings.Contains(err.Error(), errAskedAgain.Error()) {
				t.Fatalf("a resend over his answered post: %v, want it refused", err)
			}
			if len(l.slack.sent()) != posts || len(l.slack.edited()) != edits {
				t.Fatal("a refused resend wrote to Slack")
			}
		})
	}
}

func TestAResendOfAnOpenBoardCardCCSlackForgotStillRedrawsIt(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})
	forgetCard(l, c)

	again := mirroredCard(t, l, map[string]any{"card": portCard(c)})

	if edits := editsOf(l.slack.edited(), c.ts); again.ts != c.ts || len(edits) != 1 || !strings.Contains(edits[0], "Port, old tree to new: dev #41: Merge it now?") || !strings.Contains(edits[0], cardWaitAction) {
		t.Fatalf("resend of an open card gave %+v with edits %v, want it redrawn in place with its buttons", again, edits)
	}
}

func TestAnAnsweredBoardCardRefusesNewAnswers(t *testing.T) {
	for name, change := range map[string]func(*statusCard){
		"a relabeled option":  func(c *statusCard) { c.Options = []string{"Merge now", "Hold"} },
		"reordered options":   func(c *statusCard) { c.Options = []string{"Hold", "Merge"} },
		"another recommended": func(c *statusCard) { c.Recommended = "Merge" },
		"an added option":     func(c *statusCard) { c.Options = append(c.Options, "Ship") },
		"another PR head":     func(c *statusCard) { c.PRs = []cardPR{{URL: "https://github.com/acme/app/pull/41", Head: "c0ffee1"}} },
	} {
		t.Run(name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			first := mergeCard()
			first.PRs = []cardPR{{URL: "https://github.com/acme/app/pull/41", Head: "5480445"}}
			c := mirroredCard(t, l, map[string]any{"card": first})
			answerOnBoard(t, l, c, "Hold")
			posts, edits := len(l.slack.sent()), len(editsOf(l.slack.edited(), c.ts))

			card := portCard(c)
			card.PRs = first.PRs
			change(&card)
			raw := mustJSON(map[string]any{"card": card, "mirrored": true})
			if _, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, raw); err == nil || !strings.Contains(err.Error(), `was answered with "Hold"`) || !strings.Contains(err.Error(), errAskedAgain.Error()) {
				t.Fatalf("%s on an answered card: %v, want it refused", name, err)
			}
			if len(l.slack.sent()) != posts || len(editsOf(l.slack.edited(), c.ts)) != edits {
				t.Fatalf("%s on an answered card wrote to Slack", name)
			}
		})
	}
}

func TestNewWordsOnAnOpenBoardCardStillAskItAgain(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := mirroredCard(t, l, map[string]any{"card": mergeCard()})

	again := mirroredCard(t, l, map[string]any{"card": portCard(c)})

	sent, edits := l.slack.sent(), editsOf(l.slack.edited(), c.ts)
	if again.ts != c.ts || len(sent) != 1 || len(edits) != 1 {
		t.Fatalf("new words on an open card gave %+v with posts %+v and edits %v, want it edited in place and nothing posted", again, sent, edits)
	}
	if !strings.Contains(edits[0], "Port, old tree to new: dev #41: Merge it now?") || !strings.Contains(edits[0], cardWaitAction) {
		t.Fatalf("open card redrawn as %s, want the new title and its buttons", edits[0])
	}
}

func TestAnOldThreadTakesNoNewPostAndACardThereStaysPut(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	const root, nested = "1800000000.000100", "1800000000.000200"
	l.do(opDMStatus, map[string]any{"text": "the old status thread", "thread_ts": root})
	card := mergeCard()
	waiting := &liveMessage{TS: nested, Card: card}
	l.app.cards.mu.Lock()
	l.app.cards.threads[threadKey(id.DMChannelID, root)] = &liveThread{
		Channel: id.DMChannelID, Thread: root, Root: &liveMessage{TS: root}, Reply: waiting,
		Waiting: map[string]*liveMessage{card.Waits: waiting}, Answers: map[string]askAnswer{"earlier": {Label: "Go"}}, Updated: time.Now(),
	}
	l.app.cards.mu.Unlock()
	before := len(l.slack.sent())

	c := postWaiting(t, l, card)
	l.do(opDMStatus, map[string]string{"text": "an update"})
	l.do(opDMStatus, cardBody("Landed"))
	for _, post := range l.slack.sent()[before:] {
		if post.threadTS != "" {
			t.Fatalf("post %+v, want every message at the DM root", post)
		}
	}
	if c.thread != root || c.ts != nested || len(l.slack.deleted()) != 0 {
		t.Fatalf("a redrawn card landed at %+v and deleted %v, want it edited where it is", c, l.slack.deleted())
	}
	if _, done := l.app.cards.answer(id.DMChannelID, c.thread, "earlier"); !done {
		t.Fatal("the card lost the answers its thread held")
	}
	if edits := editsOf(l.slack.edited(), nested); len(edits) != 1 {
		t.Fatalf("edits = %+v, want the one card edited in its thread", edits)
	}
}

func TestAnAnswerDrawnForAnEarlierQuestionDoesNotAnswerTheRewordedCard(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	redrawn := mergeCard()
	redrawn.Title = "Merge #41 before the freeze?"
	postWaiting(t, l, redrawn)
	stale := askTap{ID: "step-3:merge", Label: "Merge after lunch", Question: "Merge #41 now?"}
	l.tap(c.id, cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWroteAction + "step-3:merge", Value: string(mustJSON(stale)), ActionTS: fmt.Sprintf("%d.000500", time.Now().Unix()), Seq: "001800000100000-abcd0500"})
	if got := l.inject(agent.TopLevel); got != "" {
		t.Fatalf("an answer to the old question steered %q", got)
	}
	if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "this card now asks something else") {
		t.Fatalf("card edits %v, want the card to say the answer reached no one", edits)
	}
	if res := answerOnBoard(t, l, c, "Hold"); !res.Answered {
		t.Fatalf("the redrawn card's board answer = %+v, want it to win", res)
	}
}

func TestAGroupCardThatGainsARowInAnotherCardsThreadKeepsThatCardsAnswer(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	postWaiting(t, l, groupCard(prRow(41)))
	held := mergeCard()
	held.Title, held.Waits = "Release #42 today?", "step-4:release"
	b := postWaiting(t, l, held)
	answer := func(label string) cardAnswerResult {
		var res cardAnswerResult
		if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{"waits": held.Waits, "url": b.url(), "label": label, "via": "http://127.0.0.1:7000/p/asks--ab12"}).Body, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := answer("Hold"); !res.Answered {
		t.Fatalf("the first answer to %q = %+v, want it to win", held.Title, res)
	}

	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": groupCard(prRow(41), prRow(42)), "thread_ts": b.thread}).Body, &res); err != nil {
		t.Fatal(err)
	}
	if res["thread_ts"] != b.thread || res["ts"] == b.ts {
		t.Fatalf("the card asked again gave %v, want a new card in thread %s", res, b.thread)
	}
	if res := answer("Merge"); res.Answered || !res.Already || res.Label != "Hold" {
		t.Fatalf("a second answer to %q = %+v, want it refused as already answered with Hold", held.Title, res)
	}
}

func TestALosingBoardAnswerLearnsTheWinnerWasWrittenIn(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	written := askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?"}
	l.tap(c.id, cardActionPush{User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
		ActionID: cardWroteAction + "step-3:merge", Value: string(mustJSON(written)), ActionTS: fmt.Sprintf("%d.000600", time.Now().Unix()), Seq: "001800000100000-abcd0600"})
	if res := answerOnBoard(t, l, c, "Merge"); res.Answered || res.Label != "Hold" || !res.Other {
		t.Fatalf("losing board answer = %+v, want the written-in Hold that won", res)
	}
}

func TestOneDMStatusCallPostsACardGivenTextBesideIt(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	before := len(l.slack.sent())
	l.do(opDMStatus, map[string]any{"text": "Merge #41 now?", "card": map[string]any{"waits": "step-3:merge", "options": []string{"Merge (Recommended)", "Hold"}}})
	posts := l.slack.sent()[before:]
	if len(posts) == 0 || !strings.Contains(posts[len(posts)-1].text, "Merge #41 now?") {
		t.Fatalf("posts = %+v, want the card titled by its text", posts)
	}
}

func TestAHandPostedQuestionCardIsPostedWithAWarningNamingTheBoard(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	post := func(body map[string]any) map[string]string {
		t.Helper()
		var res map[string]string
		if err := json.Unmarshal(l.do(opDMStatus, body).Body, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := post(map[string]any{"card": mergeCard()})
	if res["ts"] == "" || !strings.Contains(res["warning"], "cc-present update-block") {
		t.Fatalf("a hand-posted question card got %v, want it posted with a warning naming cc-present update-block", res)
	}
	mirrored := mergeCard()
	mirrored.Waits = "step-4:deploy"
	if res := post(map[string]any{"card": mirrored, "mirrored": true}); res["warning"] != "" {
		t.Fatalf("a card cc-present sent got the warning %q", res["warning"])
	}
	if res := post(map[string]any{"card": statusCard{Status: "info", Title: "Landed"}}); res["warning"] != "" {
		t.Fatalf("a status card that asks nothing got the warning %q", res["warning"])
	}
}

func TestADriveQuestionCardPostsWithNoBoardWarning(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	post := func(card statusCard) map[string]string {
		t.Helper()
		var res map[string]string
		if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": card}).Body, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	driven := mergeCard()
	driven.Drive = "checkout-rewrite"
	if res := post(driven); res["ts"] == "" || res["warning"] != "" {
		t.Fatalf("a drive's question card got %v, want it posted with no warning", res)
	}
	undriven := mergeCard()
	undriven.Waits = "step-4:deploy"
	if res := post(undriven); res["ts"] == "" || !strings.Contains(res["warning"], "cc-present update-block") {
		t.Fatalf("a question card naming no drive got %v, want it posted with the board warning", res)
	}
}

func TestADriveQuestionCardAskedAgainWithANewBodyOptionsAndHintsRedrawsWhereItSitsWithItsButtons(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	thread := postThread(t, l, "About the merge.")
	ask := func(card statusCard) map[string]string {
		t.Helper()
		var res map[string]string
		if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": card, "thread_ts": thread}).Body, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	card := mergeCard()
	card.Drive = "checkout-rewrite"
	posts := len(l.slack.sent())
	first := ask(card)
	if sent := l.slack.sent()[posts:]; first["thread_ts"] != thread || len(sent) != 1 || sent[0].threadTS != thread {
		t.Fatalf("a drive's question card naming thread %s got %v with posts %+v, want the card posted once in that thread", thread, first, sent)
	}
	card.Body = "CI is green, and the freeze starts at 5pm."
	card.Options, card.Recommended = []string{"Merge before the freeze", "Hold until after it"}, "Merge before the freeze"
	card.Hints = map[string]string{"Merge before the freeze": "Trunk queues #41 now.", "Hold until after it": "Nothing lands until Monday."}
	posts = len(l.slack.sent())
	again := ask(card)
	if sent := l.slack.sent()[posts:]; again["ts"] != first["ts"] || again["thread_ts"] != first["thread_ts"] || len(sent) != 0 {
		t.Fatalf("new words got %v with posts %+v, want card %s edited in place and nothing posted", again, sent, first["ts"])
	}
	edits := editsOf(l.slack.edited(), first["ts"])
	if len(edits) == 0 {
		t.Fatal("the card was left as it was")
	}
	if drawn := edits[len(edits)-1]; !strings.Contains(drawn, "the freeze starts at 5pm") || !strings.Contains(drawn, "Hold until after it") || !strings.Contains(drawn, "Nothing lands until Monday.") || !strings.Contains(drawn, cardWaitAction) || strings.Contains(drawn, cardRewordedLine) {
		t.Fatalf("card redrawn as %s, want its new body, options and hints with its buttons", drawn)
	}
}

func handlerSession(t *testing.T, l *liveDaemon, n int) (string, func(statusCard, string) map[string]string) {
	t.Helper()
	d := l.deps
	d.ClaudePID = func() int { return testPID + n }
	session := fmt.Sprintf("handler-%d", n)
	started, err := invoke(l.ctx, d, session, "/any/cwd", opSessionStart, mustJSON(nil))
	if err != nil {
		t.Fatal(err)
	}
	if started.SubjectID == "" || started.SubjectID == l.subID {
		t.Fatalf("handler %s started as subject %q, want a subject of its own beside %q", session, started.SubjectID, l.subID)
	}
	return started.SubjectID, func(card statusCard, thread string) map[string]string {
		t.Helper()
		reply, err := invoke(l.ctx, d, session, "/any/cwd", opDMStatus, mustJSON(map[string]any{"card": card, "thread_ts": thread}))
		if err != nil {
			t.Fatal(err)
		}
		var res map[string]string
		if err := json.Unmarshal(reply.Body, &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
}

func TestADriveQuestionCardRedrawnFromAnotherSessionReplacesTheCardItsWaitsIDHolds(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	thread := postThread(t, l, "About the restate loop.")
	card := mergeCard()
	card.Drive, card.Waits = "durable-agents", "durable-agents:j1500-669535"
	_, ask := handlerSession(t, l, 1)
	first := ask(card, thread)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	c := postedCard{id, first["thread_ts"], first["ts"]}
	redrawer, redraw := handlerSession(t, l, 2)
	if threads, err := l.app.poller.threads.sessionThreads(l.ctx, id.DMChannelID, redrawer); err != nil || slices.Contains(threads, c.thread) {
		t.Fatalf("the redrawing handler's threads = %v (%v), want none holding card %s", threads, err, c.ts)
	}
	posts, edits := len(l.slack.sent()), len(editsOf(l.slack.edited(), c.ts))
	if same := redraw(card, thread); same["ts"] != c.ts || len(l.slack.sent()) != posts || len(editsOf(l.slack.edited(), c.ts)) == edits {
		t.Fatalf("the same card from another handler got %v with %d new posts, want card %s edited in place and nothing posted", same, len(l.slack.sent())-posts, c.ts)
	}
	card.Title = "Merge #41 once CI is green?"
	if drawn := redraw(card, thread); drawn["ts"] != c.ts || len(l.slack.sent()) != posts {
		t.Fatalf("new words from another handler got %v with %d new posts, want card %s edited in place and nothing posted", drawn, len(l.slack.sent())-posts, c.ts)
	}
	if edited := editsOf(l.slack.edited(), c.ts); !strings.Contains(edited[len(edited)-1], card.Title) || !strings.Contains(edited[len(edited)-1], cardWaitAction) {
		t.Fatalf("new words from another handler drew card %s as %s, want its new words and its buttons", c.ts, edited[len(edited)-1])
	}
}

func TestTwoOpenCopiesUnderOneWaitsIDLeaveOneAskingCardAfterARedraw(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	thread := postThread(t, l, "About the restate loop.")
	const waits = "durable-agents:j1500-669535"
	card := mergeCard()
	card.Drive, card.Waits = "durable-agents", waits
	_, ask := handlerSession(t, l, 1)
	first := ask(card, thread)
	card.Title, card.Waits = "Merge #41 before the freeze?", waits+"0"
	_, askAgain := handlerSession(t, l, 2)
	second := askAgain(card, postThread(t, l, "About the freeze."))
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	c, c2 := postedCard{id, first["thread_ts"], first["ts"]}, postedCard{id, second["thread_ts"], second["ts"]}
	l.app.cards.mu.Lock()
	held := l.app.cards.threads[threadKey(id.DMChannelID, c2.thread)]
	m := held.Waiting[card.Waits]
	delete(held.Waiting, card.Waits)
	card.Waits, m.Card.Waits, held.Reply.Card.Waits = waits, waits, waits
	held.Waiting[waits] = m
	l.app.cards.mu.Unlock()
	asking := func() []string {
		open := l.app.cards.askingCards(id.DMChannelID)
		ts := make([]string, 0, len(open))
		for _, c := range open {
			ts = append(ts, c.ref.ts)
		}
		return slices.Compact(slices.Sorted(slices.Values(ts)))
	}
	if open := asking(); !slices.Equal(open, []string{c.ts, c2.ts}) {
		t.Fatalf("seeded asking cards = %v, want both copies %s and %s open under %s", open, c.ts, c2.ts, waits)
	}
	posts := len(l.slack.sent())
	_, redraw := handlerSession(t, l, 3)
	if drawn := redraw(card, thread); drawn["ts"] != c2.ts || len(l.slack.sent()) != posts {
		t.Fatalf("redraw got %v with %d new posts, want the newest copy %s edited in place and nothing posted", drawn, len(l.slack.sent())-posts, c2.ts)
	}
	if open := asking(); !slices.Equal(open, []string{c2.ts}) {
		t.Fatalf("asking cards after the redraw = %v, want only %s", open, c2.ts)
	}
	if edited := editsOf(l.slack.edited(), c.ts); len(edited) == 0 || strings.Contains(edited[len(edited)-1], cardWaitAction) || !strings.Contains(edited[len(edited)-1], card.Title) || !newCardLinked(edited[len(edited)-1], c2) {
		t.Fatalf("older copy %s edits = %v, want it drawn with the kept card's words, no buttons, and a line linking %s", c.ts, edited, c2.ts)
	}
}

func TestAReplyAboutADriveQuestionFromAnotherSessionLandsInItsThreadAnsweredOrNot(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	card := mergeCard()
	card.Drive, card.Waits = "demo", "demo:j1-7"
	_, ask := handlerSession(t, l, 1)
	asked := ask(card, postThread(t, l, "About the bucket copy."))
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	c := postedCard{id, asked["thread_ts"], asked["ts"]}
	for _, reply := range []struct {
		n        int
		text     string
		answered bool
	}{{2, "It copies on the new tree only.", false}, {3, "Done: it copies on the new tree only.", true}} {
		n, text := reply.n, reply.text
		if reply.answered {
			l.do(opCardAnswer, map[string]any{"waits": card.Waits, "url": c.url(), "label": "Hold", "via": "http://127.0.0.1:7000/p/asks--ab12"})
		}
		handlerSession(t, l, n)
		d := l.deps
		d.ClaudePID = func() int { return testPID + n }
		raw := mustJSON(map[string]any{"text": text, "about": card.Waits})
		if _, err := invoke(l.ctx, d, fmt.Sprintf("handler-%d", n), "/any/cwd", opDMStatus, raw); err != nil {
			t.Fatalf("handler %d's reply about %s: %v", n, card.Waits, err)
		}
		if sent := l.slack.sent(); sent[len(sent)-1].threadTS != c.thread || !strings.HasPrefix(sent[len(sent)-1].text, text) {
			t.Fatalf("handler %d's reply = %+v, want it in card %s's thread %s", n, sent[len(sent)-1], c.ts, c.thread)
		}
	}
}

func TestADriveQuestionCardNamingAThreadOfTheDMPostsOnceInThatThread(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	const thread = "1794365473.701939"
	card := mergeCard()
	card.Drive, card.Waits = "durable-agents", "durable-agents:j633-660964"
	posts := len(l.slack.sent())
	var res map[string]string
	if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"card": card, "thread_ts": thread}).Body, &res); err != nil {
		t.Fatal(err)
	}
	if sent := l.slack.sent()[posts:]; len(sent) != 1 || sent[0].threadTS != thread || sent[0].ts != res["ts"] {
		t.Fatalf("a drive question naming thread %s got %v with posts %+v, want the card posted once in that thread and nothing at the DM root", thread, res, sent)
	}
}

func TestADriveQuestionOrLineNamingAThreadOutsideTheDMIsRefusedAndSendsNothing(t *testing.T) {
	fakePresent(t)
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}
	const elsewhere = "1794365473.701939"
	l.slack.threadElsewhere(id.DMChannelID, elsewhere)
	card := mergeCard()
	card.Drive, card.Waits = "durable-agents", "durable-agents:j633-660964"
	posts := len(l.slack.sent())
	l.refused(opDMStatus, map[string]any{"card": card, "thread_ts": elsewhere}, "no thread in your DM")
	l.refused(opDMStatus, map[string]any{"text": "The question is up.", "thread_ts": elsewhere}, "no thread in your DM")
	if sent := l.slack.sent()[posts:]; len(sent) != 0 {
		t.Fatalf("a card and a line naming thread %s outside the DM posted %+v, want nothing sent", elsewhere, sent)
	}
}

func TestPermissionCardTapNamesItsGrantOrRevokeLabel(t *testing.T) {
	options := []string{"Yes", "No"}
	for _, c := range []struct {
		tap  askTap
		want string
	}{
		{askTap{ID: "slack:C0APPFOLLOW:1791859635.513139:0a1b2c3d4e5f", Label: "Yes", Options: options}, "slack-grant:C0APPFOLLOW/1791859635.513139"},
		{askTap{ID: "slack:U0PRIYA0001::0a1b2c3d4e5f", Label: "Yes", Options: options}, "slack-grant:U0PRIYA0001"},
		{askTap{ID: "slack:C0APPFOLLOW:1791859635.513139:0a1b2c3d4e5f", Label: "No", Options: options}, "slack-revoke:C0APPFOLLOW/1791859635.513139"},
		{askTap{ID: "slack:C0APPFOLLOW:1791859635.513139:0a1b2c3d4e5f", Label: "No", Options: []string{"No", "Yes"}}, "slack-revoke:C0APPFOLLOW/1791859635.513139"},
		{askTap{ID: "slack:C0APPFOLLOW:1791859635.513139:0a1b2c3d4e5f", Label: "Post it", Options: []string{"Post it", "Hold"}}, ""},
		{askTap{ID: "slack:C0APPFOLLOW:1791859635.513139:0a1b2c3d4e5f", Label: "only after I review it", Options: options, Other: true}, ""},
		{askTap{ID: "step-3:merge", Label: "Merge", Options: []string{"Merge", "Hold"}}, ""},
	} {
		if got := slackLabel(c.tap); got != c.want {
			t.Errorf("slackLabel(%+v) = %q, want %q", c.tap, got, c.want)
		}
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (b *syncBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Reset()
}

func TestUndoInsideWindowRedrawsCardOpenAndTellsTheBoard(t *testing.T) {
	newClock := func() *testClock {
		c := &testClock{}
		c.at.Store(time.Unix(1_800_000_100, 0).UnixNano())
		return c
	}

	t.Run("live session", func(t *testing.T) {
		calls := fakePresent(t)
		clock := newClock()
		l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
		loggedIn(t, l)

		card := mergeCard()
		card.Waits = "step-undo:merge"
		c := mirroredCard(t, l, map[string]any{"card": card})

		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardWaitAction + "0:" + card.Waits,
			Value:    string(mustJSON(askTap{ID: card.Waits, Label: "Hold", Question: card.Title})),
			ActionTS: fmt.Sprintf("%d.000100", clock.now().Unix()), Seq: "001800000100000-abcf1001",
		})
		editsAfterTap := editsOf(l.slack.edited(), c.ts)
		if len(editsAfterTap) == 0 || !strings.Contains(editsAfterTap[len(editsAfterTap)-1], cardUndoAction+card.Waits) {
			t.Fatalf("card edits after tap = %v, want collapsed card with Undo", editsAfterTap)
		}
		beforeUndo := presentCalls(t, calls)
		if !strings.Contains(beforeUndo, testSession+" slack-sync answered --session "+testSession) {
			t.Fatalf("cc-present calls after tap = %q, want answered", beforeUndo)
		}

		clock.advance(time.Minute)
		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardUndoAction + card.Waits,
			Value:    card.Waits,
			ActionTS: fmt.Sprintf("%d.000200", clock.now().Unix()), Seq: "001800000100000-abcf1002",
		})
		editsAfterUndo := editsOf(l.slack.edited(), c.ts)
		if len(editsAfterUndo) <= len(editsAfterTap) {
			t.Fatalf("Undo did not redraw the card: %d edits", len(editsAfterUndo))
		}
		reopened := editsAfterUndo[len(editsAfterUndo)-1]
		for _, want := range []string{"CI is green.", cardWaitAction + "0:" + card.Waits, cardWaitAction + "1:" + card.Waits} {
			if !strings.Contains(reopened, want) {
				t.Fatalf("reopened card = %s, want %q", reopened, want)
			}
		}
		if strings.Contains(reopened, cardUndoAction) || strings.Contains(reopened, cardFoldedBlock) {
			t.Fatalf("reopened card = %s, still shows Undo or folded block", reopened)
		}
		got := strings.TrimPrefix(presentCalls(t, calls), beforeUndo)
		for _, part := range []string{
			testSession + " slack-sync undone --session " + testSession,
			`"waits":"` + card.Waits + `"`,
			`"label":"Hold"`,
			`"permalink":` + string(mustJSON(c.url())),
		} {
			if !strings.Contains(got, part) {
				t.Fatalf("cc-present calls after Undo = %q, want %s", got, part)
			}
		}
	})

	t.Run("ended session", func(t *testing.T) {
		calls := fakePresent(t)
		clock := newClock()
		l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
		loggedIn(t, l)

		card := mergeCard()
		card.Waits = "step-undo:ended"
		c := mirroredCard(t, l, map[string]any{"card": card})
		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardWaitAction + "0:" + card.Waits,
			Value:    string(mustJSON(askTap{ID: card.Waits, Label: "Hold", Question: card.Title})),
			ActionTS: fmt.Sprintf("%d.000300", clock.now().Unix()), Seq: "001800000100000-abcf1003",
		})
		if _, err := l.srv.DB().ExecContext(l.ctx, `UPDATE watches SET status = 'stopped' WHERE kind = 'dm'`); err != nil {
			t.Fatal(err)
		}
		beforeUndo := presentCalls(t, calls)
		clock.advance(time.Minute)
		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardUndoAction + card.Waits,
			Value:    card.Waits,
			ActionTS: fmt.Sprintf("%d.000400", clock.now().Unix()), Seq: "001800000100000-abcf1004",
		})
		if after := strings.TrimPrefix(presentCalls(t, calls), beforeUndo); !strings.Contains(after, testSession+" slack-sync undone --session "+testSession) || !strings.Contains(after, `"waits":"`+card.Waits+`"`) {
			t.Fatalf("ended-session Undo calls = %q, want undone sent to posting session", after)
		}
	})

	t.Run("thread reply answer does not echo to board", func(t *testing.T) {
		calls := fakePresent(t)
		clock := newClock()
		l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
		loggedIn(t, l)

		card := mergeCard()
		card.Waits = "step-undo:reply"
		c := mirroredCard(t, l, map[string]any{"card": card})
		replyTS := fmt.Sprintf("%d.000100", slackTime(c.ts).Unix()+1)
		l.slack.add(c.id.DMChannelID, slack.Message{Msg: slack.Msg{Timestamp: replyTS, ThreadTimestamp: c.thread, User: testUser, Text: "hold it for now"}})
		replyURL := c.id.permalink(c.id.DMChannelID, replyTS, c.thread)
		l.do(opCardAnswer, map[string]any{"url": c.url(), "label": "hold it for now", "other": true, "via": replyURL})
		before := presentCalls(t, calls)
		l.do(opCardReopen, map[string]any{"url": c.url(), "via": replyURL})
		if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], cardWaitAction) {
			t.Fatalf("card edits = %v, want reopened open card", edits)
		}
		if after := presentCalls(t, calls); after != before {
			t.Fatalf("non-Slack-tap reopen echoed to board: %q", strings.TrimPrefix(after, before))
		}
	})

	t.Run("failure logged", func(t *testing.T) {
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, presentBinary), []byte("#!/bin/sh\necho board-down >&2\nexit 1\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		clock := newClock()
		var logs syncBuffer
		l := startDaemon(t, func(a *app) {
			a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now
			a.poller.log = log.New(&logs, "", 0)
		})
		loggedIn(t, l)

		card := mergeCard()
		card.Waits = "step-undo:fail"
		c := mirroredCard(t, l, map[string]any{"card": card})
		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardWaitAction + "0:" + card.Waits,
			Value:    string(mustJSON(askTap{ID: card.Waits, Label: "Hold", Question: card.Title})),
			ActionTS: fmt.Sprintf("%d.000500", clock.now().Unix()), Seq: "001800000100000-abcf1005",
		})
		logs.Reset()
		clock.advance(time.Minute)
		l.tap(c.id, cardActionPush{
			User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
			ActionID: cardUndoAction + card.Waits,
			Value:    card.Waits,
			ActionTS: fmt.Sprintf("%d.000600", clock.now().Unix()), Seq: "001800000100000-abcf1006",
		})
		if got := logs.String(); !strings.Contains(got, "waiting ask "+card.Waits+": the board was not told") || !strings.Contains(got, "board-down") {
			t.Fatalf("logs = %q, want failed undone sync logged like answered", got)
		}
	})
}

func (l *liveDaemon) subjectActionPayloads(subID string) []actionPayload {
	l.t.Helper()
	if _, err := l.srv.Append(l.ctx, &event.Event{
		SubjectID: subID, Origin: event.OriginSystem, Type: sentinelType, Payload: json.RawMessage(`{"type":"` + sentinelType + `"}`),
	}); err != nil {
		l.t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	var actions []actionPayload
	err := consume.ConsumeEvents(ctx, consume.StreamSource{
		Port: l.port, SubjectID: subID, Consumer: channelConsumer, ExcludeOrigin: event.OriginAgent, Paths: appPaths(),
	}, func(_ int64, data string) (bool, error) {
		if strings.Contains(data, sentinelType) {
			return true, nil
		}
		var msg actionPayload
		if err := json.Unmarshal([]byte(data), &msg); err != nil {
			l.t.Fatal(err)
		}
		if msg.Type == eventAction {
			actions = append(actions, msg)
		}
		return false, nil
	})
	if err != nil {
		l.t.Fatal(err)
	}
	return actions
}

func attachOtherWatcher(t *testing.T, l *liveDaemon, thread string) string {
	t.Helper()
	d := l.deps
	d.ClaudePID = func() int { return testPID + 1 }
	started, err := invoke(l.ctx, d, "other-session", "/any/cwd", opSessionStart, mustJSON(nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(l.ctx, d, "other-session", "/any/cwd", opDMStatus, mustJSON(map[string]any{"text": "following", "thread_ts": thread})); err != nil {
		t.Fatal(err)
	}
	return started.SubjectID
}

func TestCardAnswerDeliveryBySurface(t *testing.T) {
	const boardURL = "http://127.0.0.1:7000/p/asks--ab12"
	const dashboardURL = "http://studio:41330/"

	cases := []struct {
		name         string
		card         func() statusCard
		withOther    bool
		act          func(t *testing.T, l *liveDaemon, clock *testClock, c postedCard)
		wantBoard    int
		wantOther    int
		wantUndo     bool
		wantDrawn    string
		wantNoWait   bool
		wantPresent  string
		wantReacted  bool
		checkSettled bool
	}{
		{
			name:      "pick on Slack",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, clock *testClock, c postedCard) {
				l.tap(c.id, cardActionPush{
					User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
					ActionID: cardWaitAction + "0:step-3:merge",
					Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?", Options: []string{"Hold", "Merge"}})),
					ActionTS: fmt.Sprintf("%d.000100", clock.now().Unix()), Seq: "001800000100000-abde0001",
				})
			},
			wantBoard:   1,
			wantOther:   1,
			wantDrawn:   "✓ *Hold* · answered",
			wantNoWait:  true,
			wantPresent: "slack-sync answered",
			wantReacted: true,
		},
		{
			name:      "undo on Slack",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, clock *testClock, c postedCard) {
				l.tap(c.id, cardActionPush{
					User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
					ActionID: cardWaitAction + "0:step-3:merge",
					Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Hold", Question: "Merge #41 now?", Options: []string{"Hold", "Merge"}})),
					ActionTS: fmt.Sprintf("%d.000100", clock.now().Unix()), Seq: "001800000100000-abde0002",
				})
				clock.advance(time.Minute)
				l.tap(c.id, cardActionPush{
					User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
					ActionID: cardUndoAction + "step-3:merge",
					Value:    "step-3:merge",
					ActionTS: fmt.Sprintf("%d.000200", clock.now().Unix()), Seq: "001800000100000-abde0003",
				})
			},
			wantBoard:   2,
			wantOther:   2,
			wantUndo:    true,
			wantDrawn:   cardWaitAction,
			wantPresent: "slack-sync undone",
		},
		{
			name:      "pick on cc-present board with only board session watching",
			card:      mergeCard,
			withOther: false,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": boardURL, "board_session": testSession,
				}).Body, &res); err != nil || !res.Answered || res.Label != "Hold" {
					t.Fatalf("board answer = %+v, %v; want answered Hold", res, err)
				}
			},
			wantBoard:    0,
			wantDrawn:    "✓ *Hold* · answered on \\u003c" + boardURL + "|the board\\u003e",
			wantNoWait:   true,
			wantReacted:  true,
			checkSettled: true,
		},
		{
			name:      "pick on cc-present board with another watcher",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": boardURL, "board_session": testSession,
				}).Body, &res); err != nil || !res.Answered || res.Label != "Hold" {
					t.Fatalf("board answer = %+v, %v; want answered Hold", res, err)
				}
			},
			wantBoard:   0,
			wantOther:   1,
			wantDrawn:   "✓ *Hold* · answered on \\u003c" + boardURL + "|the board\\u003e",
			wantNoWait:  true,
			wantReacted: true,
		},
		{
			name:      "answer from drive dashboard",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": dashboardURL, "surface": surfaceDashboard,
				}).Body, &res); err != nil || !res.Answered || res.Label != "Hold" {
					t.Fatalf("dashboard answer = %+v, %v; want answered Hold", res, err)
				}
			},
			wantBoard:   1,
			wantOther:   1,
			wantDrawn:   "✓ *Hold* · answered on \\u003c" + dashboardURL + "|the dashboard\\u003e",
			wantNoWait:  true,
			wantReacted: true,
		},
		{
			name:      "answer relayed from Slack message",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				reply := c.id.permalink(c.id.DMChannelID, "1800000009.000100", c.thread)
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": reply,
				}).Body, &res); err != nil || !res.Answered || res.Label != "Hold" {
					t.Fatalf("relayed answer = %+v, %v; want answered Hold", res, err)
				}
			},
			wantBoard:   1,
			wantOther:   1,
			wantDrawn:   "|Slack",
			wantNoWait:  true,
			wantReacted: true,
		},
		{
			name:      "row tap on Slack",
			card:      func() statusCard { return groupCard(prRow(41), prRow(42)) },
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				l.tap(c.id, rowTap(c, prRow(41), 0, 500))
			},
			wantBoard:   0,
			wantOther:   0,
			wantDrawn:   "✓ *Approve* · answered",
			wantPresent: "slack-sync decided",
		},
		{
			name:      "withdrawn from board",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "PR closed", "withdrawn": true, "via": boardURL,
				}).Body, &res); err != nil || !res.Answered {
					t.Fatalf("withdraw = %+v, %v; want withdrawn", res, err)
				}
			},
			wantBoard:  0,
			wantOther:  0,
			wantDrawn:  "*Withdrawn:*",
			wantNoWait: true,
		},
		{
			name:      "settled from Slack",
			card:      mergeCard,
			withOther: true,
			act: func(t *testing.T, l *liveDaemon, _ *testClock, c postedCard) {
				reply := c.id.permalink(c.id.DMChannelID, "1800000009.000200", c.thread)
				var res cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Merged already", "other": true, "settled": true, "via": reply,
				}).Body, &res); err != nil || !res.Answered {
					t.Fatalf("settle = %+v, %v; want settled", res, err)
				}
			},
			wantBoard:   0,
			wantOther:   0,
			wantDrawn:   "|Merged already",
			wantNoWait:  true,
			wantReacted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := fakePresent(t)
			clock := &testClock{}
			clock.at.Store(time.Unix(1_800_000_100, 0).UnixNano())
			l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
			loggedIn(t, l)

			var supersededTS string
			card := tc.card()
			if tc.checkSettled {
				var prior map[string]string
				if err := json.Unmarshal(l.do(opDMStatus, map[string]any{"text": "Merge #41 now? Reply A or B."}).Body, &prior); err != nil {
					t.Fatal(err)
				}
				id, err := loadIdentity(l.ctx, l.srv.DB())
				if err != nil {
					t.Fatal(err)
				}
				supersededTS = prior["ts"]
				card.Supersedes = []string{id.permalink(id.DMChannelID, supersededTS, "")}
			}

			c := postWaiting(t, l, card)
			var otherSub string
			if tc.withOther {
				otherSub = attachOtherWatcher(t, l, c.thread)
			}

			tc.act(t, l, clock, c)

			boardActions := l.subjectActionPayloads(l.subID)
			if len(boardActions) != tc.wantBoard {
				t.Fatalf("board session got %d slack.action events (%+v), want %d", len(boardActions), boardActions, tc.wantBoard)
			}
			if tc.wantBoard == 0 {
				if got := l.inject(agent.TopLevel); got != "" {
					t.Fatalf("board session directive = %q, want empty", got)
				}
			}
			if tc.wantUndo && (len(boardActions) == 0 || !boardActions[len(boardActions)-1].Undo) {
				t.Fatalf("board actions = %+v, want final undo=true", boardActions)
			}
			if tc.withOther {
				otherActions := l.subjectActionPayloads(otherSub)
				if len(otherActions) != tc.wantOther {
					t.Fatalf("other watcher got %d slack.action events (%+v), want %d", len(otherActions), otherActions, tc.wantOther)
				}
				if tc.wantUndo && (len(otherActions) == 0 || !otherActions[len(otherActions)-1].Undo) {
					t.Fatalf("other watcher actions = %+v, want final undo=true", otherActions)
				}
			}

			edits := editsOf(l.slack.edited(), c.ts)
			if len(edits) == 0 {
				t.Fatal("card was never redrawn")
			}
			last := edits[len(edits)-1]
			if !strings.Contains(last, tc.wantDrawn) {
				t.Fatalf("last card edit = %s, want %q", last, tc.wantDrawn)
			}
			if tc.wantNoWait && strings.Contains(last, cardWaitAction) {
				t.Fatalf("last card edit = %s, want buttons removed", last)
			}
			if tc.wantReacted {
				if got := l.slack.reactedTo(c.ts); !slices.Equal(got, []string{cardAnsweredReaction}) {
					t.Fatalf("reactions on card = %v, want [%s]", got, cardAnsweredReaction)
				}
			}
			if tc.wantPresent != "" {
				if got := presentCalls(t, calls); !strings.Contains(got, tc.wantPresent) {
					t.Fatalf("cc-present calls = %q, want %q", got, tc.wantPresent)
				}
			}
			if tc.checkSettled {
				l.tap(c.id, cardActionPush{
					User: testUser, Channel: c.id.DMChannelID, MessageTS: c.ts, ThreadTS: c.thread,
					ActionID: cardWaitAction + "1:step-3:merge",
					Value:    string(mustJSON(askTap{ID: "step-3:merge", Label: "Merge", Question: "Merge #41 now?"})),
					ActionTS: fmt.Sprintf("%d.000500", clock.now().Unix()), Seq: "001800000100000-abde0009",
				})
				if got := l.inject(agent.TopLevel); got != "" {
					t.Fatalf("late Slack tap after board answer steered %q", got)
				}
				var again cardAnswerResult
				if err := json.Unmarshal(l.do(opCardAnswer, map[string]any{
					"waits": "step-3:merge", "url": c.url(), "label": "Merge", "via": boardURL, "board_session": testSession,
				}).Body, &again); err != nil || again.Answered || !again.Already || again.Label != "Hold" {
					t.Fatalf("second board answer = %+v, %v; want already Hold", again, err)
				}
				var supersededEdits []string
				for _, e := range l.slack.edited() {
					if e.ts == supersededTS {
						supersededEdits = append(supersededEdits, e.text)
					}
				}
				if len(supersededEdits) == 0 || !strings.Contains(supersededEdits[len(supersededEdits)-1], "answered *Hold*") {
					t.Fatalf("superseded edits = %q, want answered Hold", supersededEdits)
				}
			}
		})
	}
}

func TestCardAnswerBoardSessionValidation(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	reply := c.id.permalink(c.id.DMChannelID, "1800000009.000300", c.thread)

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "dashboard surface",
			body: map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": "http://studio:41330/", "surface": surfaceDashboard, "board_session": testSession},
		},
		{
			name: "Slack permalink relay",
			body: map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Hold", "via": reply, "board_session": testSession},
		},
		{
			name: "settled",
			body: map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Done", "other": true, "settled": true, "via": "http://127.0.0.1:7000/p/asks--ab12", "board_session": testSession},
		},
		{
			name: "withdrawn",
			body: map[string]any{"waits": "step-3:merge", "url": c.url(), "label": "Gone", "withdrawn": true, "via": "http://127.0.0.1:7000/p/asks--ab12", "board_session": testSession},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l.refused(opCardAnswer, tc.body, "board_session applies only to a cc-present board answer")
		})
	}
}

func TestBoardAnswerWithCardCommandSkipsBoardSession(t *testing.T) {
	const boardURL = "http://127.0.0.1:7000/p/asks--ab12"

	t.Run("immediate record", func(t *testing.T) {
		cmd := fakeCardCommand(t, nil)
		l, _ := prLinksDaemon(t, map[string]any{"card_command": cmd.argv})
		t.Cleanup(l.settleTaps)

		card := statusCard{Status: "needs_you", Title: "Which store keeps the tally?", Waits: "demo:j3-661441", Options: []string{"Ring", "Table"}, Recommended: "Ring"}
		c := postWaiting(t, l, card)
		otherSub := attachOtherWatcher(t, l, c.thread)

		l.do(opCardAnswer, map[string]any{
			"waits": card.Waits, "url": c.url(), "label": "Ring", "via": boardURL, "board_session": testSession,
		})
		l.settleTaps()

		if got := answersOf(cmd.requests(t)); len(got) != 1 || !strings.Contains(got[0], `"label":"Ring"`) {
			t.Fatalf("card command requests = %v, want one Ring answer", got)
		}
		if got := l.subjectActionPayloads(l.subID); len(got) != 0 {
			t.Fatalf("board session got %+v, want 0 slack.action events", got)
		}
		otherActions := l.subjectActionPayloads(otherSub)
		if len(otherActions) != 1 || otherActions[0].Label != "Ring" || !otherActions[0].Recorded {
			t.Fatalf("other watcher actions = %+v, want one recorded Ring action", otherActions)
		}
		if edits := editsOf(l.slack.edited(), c.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *Ring* · answered on \\u003c"+boardURL+"|the board\\u003e") {
			t.Fatalf("card edits = %v, want answered on the board", edits)
		}
	})

	t.Run("retried record", func(t *testing.T) {
		dir := t.TempDir()
		failed, asked := filepath.Join(dir, "failed"), filepath.Join(dir, "asked")
		script := filepath.Join(dir, "card")
		body := fmt.Sprintf("#!/bin/sh\nin=$(cat)\necho \"$in\" >> '%s'\nif [ ! -e '%s' ]; then touch '%s'; echo busy >&2; exit 1; fi\necho '{\"ok\":true}'\n", asked, failed, failed)
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		clock := &testClock{}
		clock.at.Store(time.Unix(1_800_000_100, 0).UnixNano())
		l := startDaemon(t, func(a *app) { a.now, a.poller.now, a.cards.now = clock.now, clock.now, clock.now })
		t.Cleanup(l.settleTaps)
		l.slack.setUser(&slack.User{ID: testUser, Name: "ym", RealName: "Yasyf Mohamedali", Profile: slack.UserProfile{
			Email: "ym@example.com", Image512: "https://avatars/ym.png", DisplayName: "yasyf",
		}})
		l.do(opLogin, map[string]any{
			"token": "xoxb-test", "email": "ym@example.com", "socket_url": "ws://127.0.0.1:1/live", "repo_root": "/repo", "capt_hook_path": testCaptHook,
			"avatar_key_id": "r2-key", "avatar_secret": "r2-secret",
			"config": map[string]any{"pr_links": map[string]any{"card_command": []string{script}}},
		})

		card := statusCard{Status: "needs_you", Title: "Which store keeps the tally?", Waits: "demo:j3-661442", Options: []string{"Ring", "Table"}, Recommended: "Ring"}
		c := postWaiting(t, l, card)
		otherSub := attachOtherWatcher(t, l, c.thread)

		l.do(opCardAnswer, map[string]any{
			"waits": card.Waits, "url": c.url(), "label": "Ring", "via": boardURL, "board_session": testSession,
		})
		l.settleTaps()
		clock.advance(prCardPatience + time.Second)
		l.app.poller.retryTaps(l.ctx, c.id)
		l.settleTaps()

		if got := l.subjectActionPayloads(l.subID); len(got) != 0 {
			t.Fatalf("board session got %+v after retry, want 0 slack.action events", got)
		}
		otherActions := l.subjectActionPayloads(otherSub)
		if len(otherActions) != 1 || otherActions[0].Label != "Ring" || !otherActions[0].Recorded || otherActions[0].Via != boardURL {
			t.Fatalf("other watcher actions after retry = %+v, want one recorded Ring action with board via", otherActions)
		}
	})
}
