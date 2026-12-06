package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestALineThatWaitsOnYouLinksItsCardOrIsRefused(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	posts := len(l.slack.sent())

	_, err := invoke(l.ctx, l.deps, testSession, "/any", opDMStatus, mustJSON(map[string]any{"text": "The Hima fix waits on your pick."}))
	if err == nil || !strings.Contains(err.Error(), `"The Hima fix waits on your pick"`) || !strings.Contains(err.Error(), "cc-slack drive-cards") {
		t.Fatalf("a line that waits on him with no card: %v, want it refused naming the sentence and the card to add", err)
	}
	if len(l.slack.sent()) != posts {
		t.Fatalf("a refused line posted %d messages", len(l.slack.sent())-posts)
	}

	l.refused(opDMStatus, map[string]any{"text": "The Hima fix waits on your pick: " + c.url()}, cardLinkNamed)
	l.refused(opDMStatus, map[string]any{"text": "The Hima fix waits on your pick: <" + c.url() + "|" + c.url() + ">"}, cardLinkNamed)
	l.do(opDMStatus, map[string]any{"text": "The Hima fix waits on your pick: <" + c.url() + "|the card>"})
	sent := l.slack.sent()[posts:]
	if len(sent) != 1 || sent[0].unfurlLinks != "true" || sent[0].blocks != "" {
		t.Fatalf("posts = %+v, want the line alone, unfurling the card it links", sent)
	}

	l.do(opDMStatus, map[string]any{"text": "The release is live, and every chat opens again."})
	if len(l.slack.sent()) != posts+2 {
		t.Fatalf("an ordinary line posted %d messages, want one", len(l.slack.sent())-posts-1)
	}
}

func TestADrivesSayPostLeavesItsWaitsLineToTheDrivesJudge(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	ack := "You answered both SandSQL design questions and asked what else the drive needs from you; a handler is reading what the design job still waits on and will post it here."
	l.refused(opDMStatus, map[string]any{"text": ack}, "links no open card")
	posts := len(l.slack.sent())
	l.do(opDMStatus, map[string]any{"text": ack, "drive": "demo"})
	if sent := l.slack.sent()[posts:]; len(sent) != 1 || !strings.Contains(sent[0].text, ack) {
		t.Fatalf("posts = %+v, want the drive's ack posted as written", sent)
	}
	if _, found := waitsWithoutCard("The SandSQL design waits on your pick.", dmCard, false); !found {
		t.Fatal("check-post passes a line waiting on his pick with no card, so the drive's say has no finding to judge")
	}
}

func TestWaitsOnYouReadsPlainVariantsAndLeavesOtherLines(t *testing.T) {
	cases := map[string]bool{
		"The Hima fix waits on your pick.":           true,
		"Still waiting on you to pick a route.":      true,
		"This one needs your tap before it lands.":   true,
		"Blocked on your approval.":                  true,
		"I need your answer on the cache key.":       true,
		"Your pick is needed on the import fix.":     true,
		"It's your call: fingerprint or path.":       true,
		"The rollout is up to you.":                  true,
		"Ready for your review whenever you are.":    true,
		"It needs a tap from you.":                   true,
		"You need to approve the release first.":     true,
		"This waits on your answer.":                 true,
		"What I need is your pick on the cache key.": true,
		"The cutover plan's step 7b, a design-lane recommendation you have not picked yet, deletes the session target.": true,
		"You haven't answered either card.":                                                                         true,
		"You still have not chosen a route.":                                                                        true,
		"The SandSQL view fix is waiting on your card.":                                                             true,
		"It waits only on your card about handing SandSQL's primaries over, which has not drawn yet.":               true,
		"The import fix waits on your question about the cache key.":                                                true,
		"Checking now: a list of what's still waiting on you, biggest first, with links, coming in a minute or two": false,
		"Looking at what still needs your tap, back shortly.":                                                       false,
		"Pulling up what you need to approve.":                                                                      false,
		"Nothing waits on you tonight.":                                                                             false,
		"The fix no longer needs your tap.":                                                                         false,
		"Still waiting on CI, and you hear next at 7:10pm.":                                                         false,
		"Your PR is waiting on CI.":                                                                                 false,
		"Thank you for waiting.":                                                                                    false,
		"It is blocked on the migration you asked for.":                                                             false,
		"The release is live, and every chat opens again.":                                                          false,
		"<@U0123ABCD>, this waits on your review.":                                                                  false,
		"Your approval landed it at 6:40pm.":                                                                        false,
		"`waits on your pick` is the line that was refused.":                                                        false,
		"Everything waiting on you is in the list below.":                                                           false,
		"Here is all that still needs your tap.":                                                                    false,
		"A list of whichever needs your approval.":                                                                  false,
		"Reading what that still waits on you now.":                                                                 false,
		"You have not missed anything since the release.":                                                           false,
		"You never ruled on the cache key, so the old default holds.":                                               false,
		"Your card on the cache key is answered.":                                                                   false,
	}
	for text, want := range cases {
		if got := len(waitsOnReader(text)) > 0; got != want {
			t.Errorf("waitsOnReader(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestAPRsTapCardCarriesOnlyALineWaitingOnHisTapAndAPickLineNeedsItsQuestionCard(t *testing.T) {
	cmd := fakeCardCommand(t, []string{"acme/app#41"}, mergeRowCard())
	l, _ := cardingDaemon(t, cmd.argv, "acme/app#41")
	question := postWaiting(t, l, mergeCard())
	linked := "<" + tapPR41[0] + "|#41>"
	for _, body := range []map[string]any{
		{"text": "#41 waits on your pick of the cache key.", "tap_prs": tapPR41},
		{"text": linked + " waits on your pick of the cache key."},
		{"text": linked + " is a design-lane recommendation you have not picked yet."},
		{"text": linked + " waits on your tap.\nThe cache key is your call."},
	} {
		l.refused(opDMStatus, body, "no PR's tap card stands in for")
	}
	l.do(opDMStatus, map[string]any{"text": "#41 waits on your tap.", "tap_prs": tapPR41})
	l.do(opDMStatus, map[string]any{"text": "#41 still waits on you.", "tap_prs": tapPR41})
	l.do(opDMStatus, map[string]any{"text": linked + " waits on your approval."})
	l.do(opDMStatus, map[string]any{"text": linked + " waits on your pick: <" + question.url() + "|the merge card>", "tap_prs": tapPR41})
}

func TestWaitsAtGateMatchesEachGatePhraseAndAllowsClearedOrCardedLines(t *testing.T) {
	cases := []struct {
		name string
		text string
		prs  bool
		want bool
	}{
		{"build waits at approval gate", "Its build waits at the eng approval gate: <build 22900>", false, true},
		{"waits on CI without PR exemption", "#63091 waits on CI (build 151546, about 20 min)", false, false},
		{"passed clears gate", "The eng approval gate passed for build 22900", false, false},
		{"unblocked clears gate", "The approval step is unblocked for build 22900.", false, false},
		{"done clears gate", "Security sign-off is done.", false, false},
		{"open card allows gate line", "Its build waits at the eng approval gate: <https://acme.slack.com/archives/D0C4HQWPLCC/p1794277125284779|the deploy card>", false, false},
		{"PR URL alone does not exempt gate", "Its build waits at the eng approval gate: <https://github.com/acme/app/pull/41|#41>", true, true},
		{"phrase waits at", "The deploy waits at prod.", false, true},
		{"phrase blocked at", "The deploy is blocked at staging.", false, true},
		{"phrase stuck at", "The release is stuck at prod.", false, true},
		{"phrase approval gate", "Build 22900 hit the eng approval gate.", false, true},
		{"phrase approval step", "The deploy stopped on the approval step.", false, true},
		{"phrase sign-off", "Security sign-off is still open.", false, true},
		{"phrase cannot approve", "I cannot approve this deploy.", false, true},
		{"phrase can't approve", "I can't approve this build.", false, true},
		{"phrase curly can’t approve", "I can’t approve this build.", false, true},
		{"phrase I do not approve", "I do not approve production deploys.", false, true},
		{"case insensitive", "Blocked At the prod step.", false, true},
		{"word boundary awaits at", "The job awaits at the queue.", false, false},
		{"code span ignored", "`approval gate` is a phrase.", false, false},
		{"done on earlier line does not clear later gate", "Tests are done.\nThe deploy is blocked at staging.", false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			said, got := waitsWithoutCard(tc.text, dmCard, tc.prs)
			if got != tc.want {
				t.Fatalf("waitsWithoutCard(%q, prs=%v) = (%+v, %v), want %v", tc.text, tc.prs, said, got, tc.want)
			}
			if tc.want && (!said.gate || !strings.Contains(said.String(), "cc-slack drive-cards") || !strings.Contains(said.String(), "done, passed or unblocked")) {
				t.Fatalf("gate finding = %+v (%q), want gate finding naming drive-cards and done, passed or unblocked", said, said.String())
			}
		})
	}
}

func TestAGateLineLinksAnOpenCardAndNotAPRsTapCard(t *testing.T) {
	cmd := fakeCardCommand(t, []string{"acme/app#41"}, mergeRowCard())
	l, _ := cardingDaemon(t, cmd.argv, "acme/app#41")
	question := postWaiting(t, l, mergeCard())
	linked := "<" + tapPR41[0] + "|#41>"
	for _, body := range []map[string]any{
		{"text": "Its build waits at the eng approval gate: <build 22900>"},
		{"text": "Its build waits at the eng approval gate: " + linked},
		{"text": "Its build waits at the eng approval gate.", "tap_prs": tapPR41},
	} {
		l.refused(opDMStatus, body, "names a gate as the wait")
	}
	l.do(opDMStatus, map[string]any{"text": "Its build waits at the eng approval gate: <" + question.url() + "|the merge card>"})
	l.do(opDMStatus, map[string]any{"text": "The eng approval gate passed for build 22900"})
	l.do(opDMStatus, map[string]any{"text": "The approval step is unblocked."})
	l.do(opDMStatus, map[string]any{"text": "#63091 waits on CI (build 151546, about 20 min)"})
}

func TestAListOfStatesEndingInWaitingOnYouWaitsOnNothing(t *testing.T) {
	cases := map[string]bool{
		"I'm gathering where each order stands, merged, open or waiting on you, and the list goes in this thread.": false,
		"Every PR is merged, in review or waiting on you.":                                                         false,
		"Merged, open or waiting on you to pick a route.":                                                          true,
		"The fix is open or waiting on you.":                                                                       true,
		"Tests passed, release is open or waiting on you.":                                                         true,
	}
	for text, want := range cases {
		if got := len(waitsOnReader(text)) > 0; got != want {
			t.Errorf("waitsOnReader(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestAPostThatCopiesACardIsRefusedAndItsLinkIsNot(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	c := postWaiting(t, l, mergeCard())
	posts := len(l.slack.sent())
	copied := map[string]any{"type": "section", "block_id": cardCopyBlock + "-" + c.ts, "text": map[string]string{"type": "mrkdwn", "text": "Merge #41 now?"}}
	l.refused(opSend, map[string]any{"channel_id": testChannel, "text": "Merge #41 now?", "blocks": []any{copied}}, "these blocks copy a card")
	l.refused(opDMStatus, map[string]any{"text": "Merge #41 now? still waits, the release goes out after it."}, "repeats the open card \"Merge #41 now?\" without its link: link it as "+slackLink(c.url(), "Merge #41 now?"))
	if len(l.slack.sent()) != posts {
		t.Fatalf("refused posts sent %+v", l.slack.sent()[posts:])
	}
	l.do(opDMStatus, map[string]any{"text": "Merge #41 now? still waits: <" + c.url() + "|the merge card>"})
	l.do(opDMStatus, map[string]any{"thread_ts": c.thread, "text": "Merge #41 now? is the card above."})
	if len(l.slack.sent()) != posts+2 {
		t.Fatalf("posts = %+v, want the line that links the card and the reply in its own thread", l.slack.sent()[posts:])
	}
}

func TestAnEditDrawsAnOpenCardItsThreadHasNotShown(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	card := postWaiting(t, l, mergeCard())
	link := "<" + card.url() + "|the merge card>"
	l.do(opDMStatus, map[string]any{"text": "first: " + link})
	first := lastPost(l)
	l.do(opDMStatus, map[string]any{"text": "plain words"})
	plain := lastPost(l)
	l.do(opDMStatus, map[string]any{"thread_ts": first.ts, "text": "a reply"})
	reply := lastPost(l)
	l.post(opEdit, map[string]string{"channel_id": testDM, "ts": first.ts, "text": "now see " + link})
	l.post(opEdit, map[string]string{"channel_id": testDM, "ts": first.ts, "text": "now see " + link + ", still"})
	l.post(opEdit, map[string]string{"channel_id": testDM, "ts": plain.ts, "text": "see https://example.slack.com/archives/C1/p1793818357021259"})
	l.post(opEdit, map[string]string{"channel_id": testDM, "ts": reply.ts, "thread_ts": first.ts, "text": "edited: " + link})
	edits := l.slack.edited()
	if len(edits) != 4 || edits[0].unfurlLinks != "true" || edits[1].unfurlLinks != "true" || edits[2].unfurlLinks == "true" || edits[3].unfurlLinks == "true" {
		t.Fatalf("edits = %+v, want the card drawn by the message that links it each time it is edited, and plain in a thread that shows it and under a link to another message", edits)
	}
}

func TestAnEditThatDropsACardLinkDeletesTheCardItsPostDrew(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	card := postWaiting(t, l, mergeCard())
	link := "<" + card.url() + "|the merge card>"
	other := "https://example.slack.com/archives/C1/p1793818357021259"
	var first postResult
	if err := json.Unmarshal(l.post(opSend, map[string]string{"channel_id": testChannel, "text": "see " + link + " and " + other}).Body, &first); err != nil {
		t.Fatal(err)
	}
	sent := l.slack.sent()
	drawn := sent[len(sent)-1]
	if drawn.threadTS != first.TS || drawn.text != cardCopyLead {
		t.Fatalf("last post %+v, want the merge card copied under %s", drawn, first.TS)
	}
	l.post(opEdit, map[string]string{"channel_id": testChannel, "ts": first.TS, "text": "see " + link + " and " + other + ", still"})
	if deleted := l.slack.deleted(); len(deleted) != 0 {
		t.Fatalf("an edit keeping the card's link deleted %+v, want nothing deleted", deleted)
	}
	l.post(opEdit, map[string]string{"channel_id": testChannel, "ts": first.TS, "text": "see " + other})
	if deleted := l.slack.deleted(); len(deleted) != 1 || deleted[0].ts != drawn.ts {
		t.Fatalf("an edit dropping the card's link deleted %+v, want the card it drew at %s deleted", deleted, drawn.ts)
	}
}
