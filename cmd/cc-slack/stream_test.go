package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/slack-go/slack"
)

const testStreamTS = "1791000000.000900"

func TestPickupShowsWorkInProgressAndTheWorkingLineTogetherAndNothingElse(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	l.do(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.2", "thread_ts": "1.1"})
	if got := l.slack.reactedTo("1.2"); !slices.Equal(got, []string{workingReaction}) {
		t.Fatalf("reactions on the picked-up message = %v, want %s", got, workingReaction)
	}
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if len(l.slack.statuses) != 1 || l.slack.statuses[0].ThreadTS != "1.1" || l.slack.statuses[0].Status != workingStatus {
		t.Fatalf("working line = %+v, want one %q under thread 1.1", l.slack.statuses, workingStatus)
	}
	for _, method := range []string{"chat.postMessage", "chat.startStream"} {
		if l.slack.calls[method] != 0 {
			t.Fatalf("a pickup called %s", method)
		}
	}
}

func TestAPickupWithAStateNamesItOnTheWorkingLine(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	l.do(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.2", "thread_ts": "1.1"})
	l.do(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.2", "thread_ts": "1.1", "state": "Waiting for a subagent…"})
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if got := l.slack.statuses[0].LoadingMessages; !slices.Equal(got, pickupLoading) {
		t.Fatalf("first working line = %v, want %v", got, pickupLoading)
	}
	if last := l.slack.statuses[len(l.slack.statuses)-1]; last.ThreadTS != "1.1" || !slices.Equal(last.LoadingMessages, []string{"Waiting for a subagent…"}) {
		t.Fatalf("working line after the state = %+v, want it to say Waiting for a subagent… under thread 1.1", last)
	}
}

func TestALookWithNoWorkMarksItDoneAndTakesTheLineAwayWithNoSteps(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	l.do(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.1"})
	l.do(opPickup, map[string]any{"channel_id": testChannel, "ts": "1.1", "done": true})
	if got := l.slack.reactedTo("1.1"); !slices.Equal(got, []string{doneReaction}) {
		t.Fatalf("reactions left = %v, want %s alone", got, doneReaction)
	}
	if n := l.slack.callCount("reactions.add"); n != 2 {
		t.Fatalf("reactions.add calls = %d, want %s then %s", n, workingReaction, doneReaction)
	}
	if n := l.slack.callCount("reactions.remove"); n != 4 {
		t.Fatalf("reactions.remove calls = %d, want eyes off at pickup, then eyes, %s and %s off when done", n, workingReaction, inFlightReaction)
	}
	if n := l.slack.callCount("chat.startStream"); n != 0 {
		t.Fatalf("a look with no work started %d streams", n)
	}
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if last := l.slack.statuses[len(l.slack.statuses)-1]; last.Status != "" || last.ThreadTS != "1.1" {
		t.Fatalf("last working line = %+v, want it cleared under thread 1.1", last)
	}
}

func TestWorkAddsSeparateStepsAndKeepsTheWorkingLineUp(t *testing.T) {
	l := startDaemon(t)
	dm := loginAs(t, l, "yasyf").DMChannelID
	checking := map[string]string{"id": "2", "status": taskInProgress, "title": "Checking the logs"}
	l.do(opStream, map[string]any{"channel_id": dm, "thread_ts": "1.1", "tasks": []any{checking}})
	l.do(opStream, map[string]any{"channel_id": dm, "thread_ts": "1.1", "ts": testStreamTS, "tasks": []any{checking}})
	l.do(opStream, map[string]any{"channel_id": dm, "thread_ts": "1.1", "ts": testStreamTS, "stop": true})
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if got := l.slack.streams[0].Get("task_display_mode"); got != timelineMode {
		t.Fatalf("task_display_mode = %q, want %q", got, timelineMode)
	}
	want := []string{"chat.startStream", "assistant.threads.setStatus", "chat.appendStream", "assistant.threads.setStatus", "chat.stopStream", "assistant.threads.setStatus"}
	got := slices.DeleteFunc(slices.Clone(l.slack.sequence), func(method string) bool { return !slices.Contains(want, method) })
	if !slices.Equal(got, want) {
		t.Fatalf("calls = %v, want the line set after each stream call, since Slack clears it on a post: %v", got, want)
	}
	if got := l.slack.statuses[0]; got.Status != workingStatus || got.ThreadTS != "1.1" || !slices.Equal(got.LoadingMessages, []string{"Checking the logs…"}) {
		t.Fatalf("working line during the steps = %+v", got)
	}
	if got := l.slack.statuses[2]; got.Status != "" {
		t.Fatalf("working line after stop = %+v, want it cleared", got)
	}
}

func TestStepsInAChannelNeedARecipientAndATicket(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	start := map[string]any{"channel_id": testChannel, "thread_ts": "1.1", "plan": "Looking at this"}
	l.refused(opStream, start, "needs recipient")
	start["recipient"] = "U0DANA"
	l.refused(opStream, start, "no ticket covers this post")
	if n := l.slack.callCount("chat.startStream"); n != 0 {
		t.Fatalf("a refused start reached Slack %d times", n)
	}
	l.do(opStream, l.hooked(opStream, start))
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if got := l.slack.streams[0]; got.Get("recipient_user_id") != "U0DANA" || got.Get("recipient_team_id") != l.slack.auth.TeamID {
		t.Fatalf("stream form = %v, want the recipient and team", got)
	}
}

func TestARefusedWorkingLineKeepsTheStepsAndSaysSo(t *testing.T) {
	l := startDaemon(t)
	dm := loginAs(t, l, "yasyf").DMChannelID
	l.slack.fail("assistant.threads.setStatus", slack.SlackErrorResponse{Err: "not_allowed"})
	reply := l.do(opStream, map[string]any{"channel_id": dm, "thread_ts": "1.1", "plan": "Looking at this"})
	var res streamResult
	if err := json.Unmarshal(reply.Body, &res); err != nil {
		t.Fatal(err)
	}
	if res.TS != testStreamTS || res.LineError == "" {
		t.Fatalf("result = %+v, want the stream's ts and the line's refusal", res)
	}
}

func TestAPickupSlackRefusesTheWorkingLineForFailsAndSaysWhy(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	l.slack.fail("assistant.threads.setStatus", slack.SlackErrorResponse{Err: "invalid_thread_ts"})
	l.refused(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.2", "thread_ts": "1.1"}, "refused the working line under thread 1.1: invalid_thread_ts")
	if got := l.slack.reactedTo("1.2"); !slices.Equal(got, []string{workingReaction}) {
		t.Fatalf("reactions = %v, want %s kept", got, workingReaction)
	}
}

func TestAPickupOfAReplyPutsTheWorkingLineUnderItsThread(t *testing.T) {
	l := startDaemon(t)
	loginAs(t, l, "yasyf")
	l.slack.add(testChannel, rootMessage(testThread, "root"))
	l.slack.add(testChannel, reply(firstReply, "can you look at this"))
	l.do(opPickup, map[string]string{"channel_id": testChannel, "ts": firstReply})
	l.do(opPickup, map[string]any{"channel_id": testChannel, "ts": firstReply, "done": true})
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if len(l.slack.statuses) != 2 || l.slack.statuses[0].ThreadTS != testThread || l.slack.statuses[0].Status != workingStatus || l.slack.statuses[1].ThreadTS != testThread {
		t.Fatalf("working lines = %+v, want one set and one cleared under the reply's thread %s", l.slack.statuses, testThread)
	}
}

func TestPickupAndStepsRefuseAnAgentNameThatWouldShowAsWords(t *testing.T) {
	l := startDaemon(t)
	dm := loginAs(t, l, "yasyf").DMChannelID
	l.refused(opPickup, map[string]string{"channel_id": testChannel, "ts": "1.1", "agent": "Deploy Is Broken"}, "not a lowercase agent name")
	l.refused(opStream, map[string]string{"channel_id": dm, "thread_ts": "1.1", "agent": "Deploy Is Broken"}, "not a lowercase agent name")
	if n := l.slack.callCount("assistant.threads.setStatus") + l.slack.callCount("chat.startStream"); n != 0 {
		t.Fatalf("a refused agent name reached Slack %d times", n)
	}
}

func TestParseTaskKeepsPipesInDetails(t *testing.T) {
	got, err := parseTask("2|in_progress|Checking|logs | traces")
	if err != nil || got.ID != "2" || got.Status != "in_progress" || got.Title != "Checking" || got.Details != "logs | traces" {
		t.Fatalf("parseTask = %+v, %v", got, err)
	}
	if _, err := parseTask("2|in_progress"); err == nil {
		t.Fatal("parseTask accepted a task with no title")
	}
}

func TestTheWorkingLineIsTheCurrentStepAloneNeverARotationOfEveryOpenStep(t *testing.T) {
	l := startDaemon(t)
	dm := loginAs(t, l, "yasyf").DMChannelID
	read := map[string]string{"id": "1", "status": taskInProgress, "title": "Reading the thread"}
	logs := map[string]string{"id": "2", "status": taskInProgress, "title": "Checking the logs, then the diff"}
	l.do(opStream, map[string]any{"channel_id": dm, "thread_ts": "1.1", "tasks": []any{read, logs}})
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if got := l.slack.statuses[0].LoadingMessages; !slices.Equal(got, []string{"Checking the logs‚ then the diff…"}) {
		t.Fatalf("working line = %q, want the newest open step alone, with no comma for Slack to split it on", got)
	}
}

func TestFitWorkingLineBoundsLengthAndPreservesReadableUnicodeAndClear(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{"empty clear", "", ""},
		{"whitespace clear", "  \t\n  ", ""},
		{"40 runes kept verbatim", strings.Repeat("b", 40), strings.Repeat("b", 40)},
		{"49 runes kept verbatim", strings.Repeat("a", 49), strings.Repeat("a", 49)},
		{"50 rune boundary kept verbatim", strings.Repeat("a", workingLineMaxRunes), strings.Repeat("a", workingLineMaxRunes)},
		{"50 rune accented Unicode kept verbatim", strings.Repeat("é", workingLineMaxRunes), strings.Repeat("é", workingLineMaxRunes)},
		{"50 rune CJK kept verbatim", strings.Repeat("漢", workingLineMaxRunes), strings.Repeat("漢", workingLineMaxRunes)},
		{"50 rune emoji kept verbatim", strings.Repeat("🚀", workingLineMaxRunes), strings.Repeat("🚀", workingLineMaxRunes)},
		{"51 rune no spaces cut to 50 with ellipsis", strings.Repeat("a", workingLineMaxRunes+1), strings.Repeat("a", workingLineMaxRunes-1) + "…"},
		{"51 rune space at index 49 keeps full first word", strings.Repeat("a", workingLineMaxRunes-1) + " b", strings.Repeat("a", workingLineMaxRunes-1) + "…"},
		{"51 rune accented Unicode cut safely", strings.Repeat("é", workingLineMaxRunes+1), strings.Repeat("é", workingLineMaxRunes-1) + "…"},
		{"51 rune CJK cut safely", strings.Repeat("漢", workingLineMaxRunes+1), strings.Repeat("漢", workingLineMaxRunes-1) + "…"},
		{"51 rune emoji cut safely", strings.Repeat("🚀", workingLineMaxRunes+1), strings.Repeat("🚀", workingLineMaxRunes-1) + "…"},
		{"56 rune reported example snaps to word boundary", "Stop the benchmark run and read a ruling record template", "Stop the benchmark run and read a ruling record…"},
		{"57 rune line snaps to word boundary", "Inspect the failed status calls and check the Slack limit", "Inspect the failed status calls and check the…"},
		{"77 rune line snaps to word boundary", "Comparing the three rejected updates, checking Slack API docs, and adding fix", "Comparing the three rejected updates, checking…"},
		{"trailing comma at snap boundary stripped before ellipsis", "Checking café metrics, reviewing résumé diffs, and verifying 🚀 deploys", "Checking café metrics, reviewing résumé diffs…"},
		{"short prefix before long token keeps useful text", "Run " + strings.Repeat("x", 60), "Run " + strings.Repeat("x", workingLineMaxRunes-5) + "…"},
		{"newlines and repeated spaces collapse before fitting", "Stop the benchmark run\n  and\tread a ruling record template", "Stop the benchmark run and read a ruling record…"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := fitWorkingLine(tt.in)
			if got != tt.want {
				t.Fatalf("fitWorkingLine(%q) = %q (%d runes), want %q (%d runes)", tt.in, got, runes(got), tt.want, runes(tt.want))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("fitWorkingLine(%q) produced invalid UTF-8: %q", tt.in, got)
			}
			if runes(got) > workingLineMaxRunes {
				t.Fatalf("fitWorkingLine(%q) = %d runes, past Slack's %d", tt.in, runes(got), workingLineMaxRunes)
			}
		})
	}
}

func TestSetWorkingLineFitsLongStreamStepsAndPickupStates(t *testing.T) {
	l := startDaemon(t)
	dm := loginAs(t, l, "yasyf").DMChannelID
	long := "Stop the benchmark run and read a ruling record template"
	l.do(opStream, map[string]any{
		"channel_id": dm,
		"thread_ts":  "1.1",
		"tasks":      []any{map[string]string{"id": "1", "status": taskInProgress, "title": long}},
	})
	l.do(opPickup, map[string]string{
		"channel_id": dm,
		"ts":         "1.2",
		"thread_ts":  "1.1",
		"state":      long,
	})
	l.slack.mu.Lock()
	defer l.slack.mu.Unlock()
	if len(l.slack.statuses) != 2 {
		t.Fatalf("statuses = %d, want 2", len(l.slack.statuses))
	}
	want := []string{"Stop the benchmark run and read a ruling record…"}
	for i, s := range l.slack.statuses {
		if s.Status != workingStatus || !slices.Equal(s.LoadingMessages, want) {
			t.Fatalf("status %d = (%q, %q), want (%q, %q)", i, s.Status, s.LoadingMessages, workingStatus, want)
		}
	}
}

func TestSetWorkingLinePreservesLongStatusUnchangedWhenNoLoadingMessagesArePassed(t *testing.T) {
	fake := newFakeSlack()
	long := "  Comparing the three rejected updates, checking Slack API docs, and adding fix  "
	if failed := setWorkingLine(t.Context(), fake, identity{}, testChannel, testThread, long, nil); failed != "" {
		t.Fatalf("setWorkingLine(long, nil) = %q", failed)
	}
	if failed := setWorkingLine(t.Context(), fake, identity{}, testChannel, testThread, "", []string{"ignored"}); failed != "" {
		t.Fatalf("setWorkingLine(\"\", loading) = %q", failed)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if len(fake.statuses) != 2 {
		t.Fatalf("statuses = %d, want 2", len(fake.statuses))
	}
	if got := fake.statuses[0]; got.Status != long || len(got.LoadingMessages) != 0 {
		t.Fatalf("voice-style status = (%q, %q), want (%q, nil)", got.Status, got.LoadingMessages, long)
	}
	if got := fake.statuses[1]; got.Status != "" || len(got.LoadingMessages) != 0 {
		t.Fatalf("cleared status = (%q, %q), want (\"\", nil)", got.Status, got.LoadingMessages)
	}
}
