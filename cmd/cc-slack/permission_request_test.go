package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yasyf/cc-interact/daemon"
)

type parsedActionButton struct {
	ActionID string
	Value    string
	Text     string
	Tap      askTap
}

func waitForPostedPermissionCard(t *testing.T, l *liveDaemon) fakePost {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if sent := l.slack.sent(); len(sent) > 0 {
			return sent[0]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for permission card to post to Slack")
	return fakePost{}
}

func parsePermissionButtons(t *testing.T, rawBlocks string) []parsedActionButton {
	t.Helper()
	var blocks []struct {
		Type     string `json:"type"`
		Elements []struct {
			Type     string          `json:"type"`
			ActionID string          `json:"action_id"`
			Value    string          `json:"value"`
			Text     json.RawMessage `json:"text"`
		} `json:"elements"`
	}
	if err := json.Unmarshal([]byte(rawBlocks), &blocks); err != nil {
		t.Fatalf("parse card blocks: %v", err)
	}
	var out []parsedActionButton
	for _, b := range blocks {
		if b.Type != "actions" {
			continue
		}
		for _, el := range b.Elements {
			if el.Type != "button" {
				continue
			}
			var k askTap
			_ = json.Unmarshal([]byte(el.Value), &k)
			var label struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(el.Text, &label); err != nil {
				t.Fatalf("parse button text: %v", err)
			}
			out = append(out, parsedActionButton{
				ActionID: el.ActionID,
				Value:    el.Value,
				Text:     label.Text,
				Tap:      k,
			})
		}
	}
	return out
}

func findButtonByLabel(t *testing.T, buttons []parsedActionButton, label string) parsedActionButton {
	t.Helper()
	for _, b := range buttons {
		if b.Tap.Label == label {
			return b
		}
	}
	t.Fatalf("button with label %q not found in %+v", label, buttons)
	return parsedActionButton{}
}

func dispatchPermissionAsync(ctx context.Context, l *liveDaemon, session, scope string, body permissionRequestBody) <-chan daemon.Reply {
	done := make(chan daemon.Reply, 1)
	go func() {
		done <- l.srv.Dispatch(ctx, daemon.Envelope{
			Op:        opPermissionRequest,
			Session:   session,
			ClaudePID: testPID,
			Scope:     scope,
			Body:      mustJSON(body),
		})
	}()
	return done
}

func decodePermissionDecision(t *testing.T, reply daemon.Reply) permissionDecision {
	t.Helper()
	if !reply.OK {
		t.Fatalf("permission-request failed: %s", reply.Error)
	}
	var dec permissionDecision
	if err := json.Unmarshal(reply.Body, &dec); err != nil {
		t.Fatalf("decode permission decision: %v (%s)", err, string(reply.Body))
	}
	return dec
}

func TestPermissionRequestAllowAndDenyTapsInSlack(t *testing.T) {
	cases := []struct {
		name       string
		tapLabel   string
		wantAction string
		wantReason string
	}{
		{"allow button", permissionAllowLabel, "allow", ""},
		{"deny button", permissionDenyLabel, "block", "Denied by operator in Slack"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := startDaemon(t)
			loggedIn(t, l)
			id, err := loadIdentity(l.ctx, l.srv.DB())
			if err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
			defer cancel()
			done := dispatchPermissionAsync(ctx, l, "pi-perm-1", t.TempDir(), permissionRequestBody{
				ToolName:      "Bash",
				ToolInput:     json.RawMessage(`{"command":"rm -rf build && echo option 1"}`),
				PromptMessage: "Run shell command",
			})

			card := waitForPostedPermissionCard(t, l)
			buttons := parsePermissionButtons(t, card.blocks)
			btn := findButtonByLabel(t, buttons, tc.tapLabel)
			if !strings.HasPrefix(btn.Tap.ID, piPermissionPrefix) {
				t.Fatalf("waits id = %q, want prefix %q", btn.Tap.ID, piPermissionPrefix)
			}

			l.tap(id, cardActionPush{
				User:      testUser,
				Channel:   id.DMChannelID,
				MessageTS: card.ts,
				ThreadTS:  cmp.Or(card.threadTS, card.ts),
				ActionID:  btn.ActionID,
				Value:     btn.Value,
				ActionTS:  fmt.Sprintf("%d.000100", time.Now().Unix()),
				Seq:       "001800000100000-perm0001",
			})

			dec := decodePermissionDecision(t, <-done)
			if dec.Action != tc.wantAction || dec.Reason != tc.wantReason {
				t.Fatalf("decision = %+v, want action=%q reason=%q", dec, tc.wantAction, tc.wantReason)
			}
			if edits := editsOf(l.slack.edited(), card.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "✓ *"+tc.tapLabel+"*") {
				t.Fatalf("card edits = %v, want answered card showing %q", edits, tc.tapLabel)
			}
		})
	}
}

func TestPermissionRequestOtherAnswerReturnsOperatorReason(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	done := dispatchPermissionAsync(ctx, l, "pi-perm-other", t.TempDir(), permissionRequestBody{
		ToolName:  "Write",
		ToolInput: json.RawMessage(`{"file_path":"/tmp/doc.md","content":"![](shot.png)\n` + "```chart\\n```" + `"}`),
	})

	card := waitForPostedPermissionCard(t, l)
	buttons := parsePermissionButtons(t, card.blocks)
	allowBtn := findButtonByLabel(t, buttons, permissionAllowLabel)
	waitsID := allowBtn.Tap.ID

	l.tap(id, cardActionPush{
		User:      testUser,
		Channel:   id.DMChannelID,
		MessageTS: card.ts,
		ThreadTS:  cmp.Or(card.threadTS, card.ts),
		ActionID:  cardWroteAction + waitsID,
		Value: string(mustJSON(askTap{
			ID:       waitsID,
			Label:    "use a temp file instead",
			Question: allowBtn.Tap.Question,
			Options:  allowBtn.Tap.Options,
		})),
		ActionTS: fmt.Sprintf("%d.000200", time.Now().Unix()),
		Seq:      "001800000100000-perm0002",
	})

	dec := decodePermissionDecision(t, <-done)
	if dec.Action != "block" || dec.Reason != "Denied by operator in Slack: use a temp file instead" {
		t.Fatalf("decision = %+v, want block with operator reason", dec)
	}
}

func TestPermissionRequestCardAnswerOpRefused(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(l.ctx, 10*time.Second)
	defer cancel()
	done := dispatchPermissionAsync(ctx, l, "pi-perm-card-answer", t.TempDir(), permissionRequestBody{
		ToolName:  "Edit",
		ToolInput: json.RawMessage(`{"file_path":"/repo/main.go"}`),
	})

	card := waitForPostedPermissionCard(t, l)
	allowBtn := findButtonByLabel(t, parsePermissionButtons(t, card.blocks), permissionAllowLabel)
	waitsID := allowBtn.Tap.ID
	cardURL := id.permalink(id.DMChannelID, card.ts, cmp.Or(card.threadTS, card.ts))

	for _, body := range []map[string]any{
		{"waits": waitsID, "url": cardURL, "label": permissionAllowLabel, "via": "https://dashboard.local/perm-1"},
		{"url": cardURL, "label": permissionAllowLabel, "via": "https://dashboard.local/perm-1"},
		{"url": cardURL, "label": "Timed out", "withdrawn": true, "via": cardURL},
		{"url": cardURL, "label": "Approved elsewhere", "other": true, "settled": true, "via": "https://dashboard.local/perm-1"},
	} {
		l.refused(opCardAnswer, body, "resolves only from a Slack tap")
	}

	select {
	case reply := <-done:
		t.Fatalf("permission-request resolved without a Slack tap: %+v", reply)
	default:
	}
	if edits := editsOf(l.slack.edited(), card.ts); len(edits) != 0 {
		t.Fatalf("card edits = %v, want none after refused card-answer", edits)
	}

	l.tap(id, cardActionPush{
		User:      testUser,
		Channel:   id.DMChannelID,
		MessageTS: card.ts,
		ThreadTS:  cmp.Or(card.threadTS, card.ts),
		ActionID:  allowBtn.ActionID,
		Value:     allowBtn.Value,
		ActionTS:  fmt.Sprintf("%d.000400", time.Now().Unix()),
		Seq:       "001800000100000-perm0004",
	})

	dec := decodePermissionDecision(t, <-done)
	if dec.Action != "allow" {
		t.Fatalf("decision = %+v, want allow after real Slack tap", dec)
	}
}

func TestPermissionRequestTimeoutWithdrawsCardAndFallsThrough(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)

	ctx, cancel := context.WithTimeout(l.ctx, 100*time.Millisecond)
	defer cancel()
	done := dispatchPermissionAsync(ctx, l, "pi-perm-timeout", t.TempDir(), permissionRequestBody{
		ToolName:  "Bash",
		ToolInput: json.RawMessage(`{"command":"echo slow"}`),
	})

	card := waitForPostedPermissionCard(t, l)
	dec := decodePermissionDecision(t, <-done)
	if dec.Action != "fallthrough" || dec.CardTS != card.ts {
		t.Fatalf("decision = %+v, want fallthrough with card_ts=%s", dec, card.ts)
	}
	if edits := editsOf(l.slack.edited(), card.ts); len(edits) == 0 || !strings.Contains(edits[len(edits)-1], "*Withdrawn:*") {
		t.Fatalf("card edits = %v, want withdrawn card after timeout", edits)
	}
}

func TestPermissionRequestUnloggedInFallsThrough(t *testing.T) {
	l := startDaemon(t)
	reply := l.srv.Dispatch(l.ctx, daemon.Envelope{
		Op:        opPermissionRequest,
		Session:   "pi-perm-unlogged",
		ClaudePID: testPID,
		Scope:     t.TempDir(),
		Body: mustJSON(permissionRequestBody{
			ToolName: "Bash",
		}),
	})
	dec := decodePermissionDecision(t, reply)
	if dec.Action != "fallthrough" {
		t.Fatalf("decision = %+v, want fallthrough when not logged in", dec)
	}
}

func TestPermissionRequestCLIPrintsDecisionJSON(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	id, err := loadIdentity(l.ctx, l.srv.DB())
	if err != nil {
		t.Fatal(err)
	}

	c := permissionRequestCmd(l.deps)
	var out bytes.Buffer
	in := mustJSON(map[string]any{
		"session_id":      "pi-cli-1",
		"cwd":             t.TempDir(),
		"tool_name":       "Bash",
		"tool_input":      map[string]any{"command": "ls"},
		"timeout_seconds": 10,
	})
	c.SetArgs([]string{})
	c.SetIn(bytes.NewReader(in))
	c.SetOut(&out)
	c.SetErr(&out)

	errCh := make(chan error, 1)
	go func() {
		errCh <- c.ExecuteContext(l.ctx)
	}()

	card := waitForPostedPermissionCard(t, l)
	btn := findButtonByLabel(t, parsePermissionButtons(t, card.blocks), permissionAllowLabel)
	l.tap(id, cardActionPush{
		User:      testUser,
		Channel:   id.DMChannelID,
		MessageTS: card.ts,
		ThreadTS:  cmp.Or(card.threadTS, card.ts),
		ActionID:  btn.ActionID,
		Value:     btn.Value,
		ActionTS:  fmt.Sprintf("%d.000300", time.Now().Unix()),
		Seq:       "001800000100000-perm0003",
	})

	if err := <-errCh; err != nil {
		t.Fatalf("permission-request CLI: %v (out=%s)", err, out.String())
	}
	var dec permissionDecision
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &dec); err != nil {
		t.Fatalf("parse CLI output %q: %v", out.String(), err)
	}
	if dec.Action != "allow" {
		t.Fatalf("CLI decision = %+v, want allow", dec)
	}
}
