package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yasyf/cc-interact/channel"
	"github.com/yasyf/cc-interact/cmd"
)

const (
	toolListCeiling     = 14550
	instructionsCeiling = 600
)

func TestInstructionsLeaveTheReceiveStepsToAPendingResult(t *testing.T) {
	got := channelInstructions(testSession)
	for _, absent := range []string{"watch --until-proven", "Deduplicate", "deduplicate"} {
		if strings.Contains(got, absent) {
			t.Fatalf("instructions carry %q, which belongs in a pending result:\n%s", absent, got)
		}
	}
	for _, want := range []string{"cc-slack channel-ack --session " + testSession, "pending or inactive"} {
		if !strings.Contains(got, want) {
			t.Fatalf("instructions lack %q:\n%s", want, got)
		}
	}
}

func TestAResultTeachesTheReceiveStepsOnlyWhenTheChannelIsNotActive(t *testing.T) {
	for _, tc := range []struct {
		body  string
		steps bool
	}{
		{`{"watch_id":3,"channel":"active"}`, false},
		{`{"watch_id":3}`, false},
		{`{"channels":[]}`, false},
		{`[1]`, false},
		{`{"watch_id":3,"channel":"pending"}`, true},
		{`{"channel_id":"D1","thread_ts":"1.2","channel":"inactive"}`, true},
	} {
		got := withReceiveSteps(json.RawMessage(tc.body), testSession)
		if !strings.HasPrefix(got, tc.body) {
			t.Fatalf("result for %s = %q, want the body unchanged first", tc.body, got)
		}
		if !tc.steps {
			if got != tc.body {
				t.Fatalf("result for %s = %q, want the body alone", tc.body, got)
			}
			continue
		}
		for _, want := range []string{
			"cc-slack watch --until-proven --session " + testSession,
			"cc-slack channel-ack --session " + testSession,
			"On every channel.probe tag",
			"deduplicate by (channel_id, ts)",
			"slack_unwatch reports remaining 0",
		} {
			if !strings.Contains(got, want) {
				t.Fatalf("result for %s lacks %q:\n%s", tc.body, want, got)
			}
		}
	}
}

func TestStandingContextStaysUnderItsCeiling(t *testing.T) {
	tools, _, instructions, err := channelTools(cmd.Deps{}, "01234567-89ab-cdef-0123-456789abcdef", "/scope")
	if err != nil {
		t.Fatal(err)
	}
	listed := make([]map[string]any, 0, len(tools))
	for _, tool := range tools {
		listed = append(listed, map[string]any{"name": tool.Name, "description": tool.Description, "inputSchema": tool.InputSchema})
	}
	list, err := json.Marshal(listed)
	if err != nil {
		t.Fatal(err)
	}
	toolServerInstructions := toolServerConfig().Instructions
	t.Logf("tool list %d bytes, channel instructions %d bytes, toolserver instructions %d bytes", len(list), len(instructions), len(toolServerInstructions))
	if len(list) > toolListCeiling {
		t.Errorf("tool list is %d bytes, over its %d-byte ceiling; move guidance to the slack skill", len(list), toolListCeiling)
	}
	for name, got := range map[string]string{"channel": instructions, "toolserver": toolServerInstructions} {
		if len(got) > instructionsCeiling {
			t.Errorf("%s instructions are %d bytes, over their %d-byte ceiling; move guidance to a tool result or the slack skill", name, len(got), instructionsCeiling)
		}
	}
}

func TestBothReadToolsShowAQuestionCardsButtonsAndItsBlocksRaw(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	card := postWaiting(t, l, statusCard{
		Status: "needs_you", Title: "Which store keeps the tally?", Waits: "w1", Options: []string{"Ring", "Table"}, Recommended: "Ring",
		Hints: map[string]string{"Ring": "A ring buffer in the daemon's memory.", "Table": "A SQLite table beside the read cache."},
	})
	tools, _, _, err := channelTools(l.deps, testSession, "/any/cwd")
	if err != nil {
		t.Fatal(err)
	}
	type rawBlock struct {
		BlockID   string `json:"block_id"`
		Accessory struct {
			ActionID string `json:"action_id"`
			Style    string `json:"style"`
		} `json:"accessory"`
	}
	for name, args := range map[string]map[string]any{
		"slack_thread":  {"channel_id": card.id.DMChannelID, "thread_ts": card.ts, "ts": card.ts, "raw": true},
		"slack_history": {"channel_id": card.id.DMChannelID, "ts": card.ts, "raw": true},
	} {
		at := slices.IndexFunc(tools, func(tool channel.Tool) bool { return tool.Name == name })
		out, failed := tools[at].Handler(l.ctx, mustJSON(args), func(string) {})
		var read struct {
			Messages []readMessage `json:"messages"`
		}
		if err := json.Unmarshal([]byte(out), &read); failed || err != nil {
			t.Fatalf("%s = %s, %v", name, out, err)
		}
		i := slices.IndexFunc(read.Messages, func(m readMessage) bool { return m.TS == card.ts })
		if i < 0 {
			t.Fatalf("%s reads %+v, want the card %s", name, read.Messages, card.ts)
		}
		m := read.Messages[i]
		if want := []string{cardPickLabel, cardPickLabel, cardOtherLabel, cardExplainLabel}; !slices.Equal(m.Buttons, want) {
			t.Errorf("%s buttons = %v, want %v", name, m.Buttons, want)
		}
		var raw struct {
			Blocks []rawBlock `json:"blocks"`
		}
		if err := json.Unmarshal(m.Raw, &raw); err != nil {
			t.Fatalf("%s raw = %s: %v", name, m.Raw, err)
		}
		ring := slices.IndexFunc(raw.Blocks, func(b rawBlock) bool { return b.BlockID == cardOptionBlock+"0" })
		if ring < 0 || raw.Blocks[ring].Accessory.ActionID != cardWaitAction+"0:w1" || raw.Blocks[ring].Accessory.Style != "primary" {
			t.Errorf("%s raw blocks = %+v, want %s0 holding Ring's primary Pick", name, raw.Blocks, cardOptionBlock)
		}
	}
}

func TestSlackThreadReadsALinePerMessageWithItsTextWhole(t *testing.T) {
	l := startDaemon(t)
	loggedIn(t, l)
	l.slack.add(testChannel, rootMessage(testThread, "root"))
	l.slack.add(testChannel, reply(firstReply, "first\nsecond line"))
	tools, _, _, err := channelTools(l.deps, testSession, "/any/cwd")
	if err != nil {
		t.Fatal(err)
	}
	at := slices.IndexFunc(tools, func(tool channel.Tool) bool { return tool.Name == "slack_thread" })
	out, failed := tools[at].Handler(l.ctx, mustJSON(map[string]any{"channel_id": testChannel, "thread_ts": testThread}), func(string) {})
	if header := fmt.Sprintf("thread %s in %s\n", testThread, testChannel); failed || !strings.HasPrefix(out, header) || !strings.Contains(out, firstReply) ||
		!strings.Contains(out, "first\n  second line\n") || strings.Contains(out, "{") {
		t.Fatalf("slack_thread = %q, want %q then a line per message with its later lines indented", out, header)
	}
}

func TestAwaitHonorsTheCallersWindowAndDefaultsToOneMinute(t *testing.T) {
	shrinkAwaitReconnect(t, time.Minute)
	for _, tc := range []struct {
		in   string
		want int
	}{
		{`{"agent_id":"a1","timeout_seconds":3600}`, 3600},
		{`{"agent_id":"a1"}`, 60},
	} {
		var resumed struct {
			TimeoutSeconds int `json:"timeout_seconds"`
		}
		calls := 0
		tool := reconnectAwait(channel.Tool{
			Handler: func(_ context.Context, args json.RawMessage, _ func(string)) (string, bool) {
				calls++
				if calls == 1 {
					return "await: resolve subject: no daemon is listening", true
				}
				if err := json.Unmarshal(args, &resumed); err != nil {
					t.Fatal(err)
				}
				return "no directive", false
			},
		})
		if _, isErr := tool.Handler(context.Background(), json.RawMessage(tc.in), func(string) {}); isErr {
			t.Fatalf("await(%s) errored", tc.in)
		}
		if resumed.TimeoutSeconds > tc.want || resumed.TimeoutSeconds < tc.want-5 {
			t.Fatalf("await(%s) resumed with %ds, want the remainder of a %ds window", tc.in, resumed.TimeoutSeconds, tc.want)
		}
	}
	if awaitTimeout != time.Minute {
		t.Fatalf("default await window = %s, want one minute", awaitTimeout)
	}
}

func shrinkAwaitReconnect(t *testing.T, window time.Duration) {
	t.Helper()
	prevWindow, prevBackoff := awaitReconnectWindow, awaitBackoff
	awaitReconnectWindow, awaitBackoff = window, 10*time.Millisecond
	t.Cleanup(func() { awaitReconnectWindow, awaitBackoff = prevWindow, prevBackoff })
}

func TestAwaitResumesTheSubscriptionAcrossADaemonRestart(t *testing.T) {
	shrinkAwaitReconnect(t, time.Minute)
	var polls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("subject") != "subj" || r.URL.Query().Get("agent") != "a1" {
			t.Errorf("poll %s, want subject subj and agent a1", r.URL.RawQuery)
		}
		if polls.Add(1) == 1 {
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("the test server's writer cannot hijack")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			_ = conn.Close()
			return
		}
		_, _ = w.Write([]byte(`{"directives":[{"ID":7,"Origin":"system","Text":"hello"}]}`))
	}))
	defer srv.Close()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}
	var resolves atomic.Int32
	tool := reconnectAwait(channel.NewAwaitTool(channel.AwaitSpec{
		Resolve: func(context.Context) (string, int, error) {
			if resolves.Add(1) == 1 {
				return "", 0, errors.New("no daemon is listening")
			}
			return "subj", port, nil
		},
		Timeout: time.Minute,
	}))
	var progress []string
	out, isErr := tool.Handler(context.Background(), json.RawMessage(`{"agent_id":"a1","timeout_seconds":30}`), func(p string) { progress = append(progress, p) })
	if isErr || !strings.Contains(out, "[system #7] hello") {
		t.Fatalf("await = %q, %v, want the directive delivered after the restart", out, isErr)
	}
	if got := polls.Load(); got != 2 {
		t.Fatalf("polls = %d, want the dropped poll and its resumption", got)
	}
	if len(progress) != 2 || progress[0] != awaitReconnecting || progress[1] != awaitReconnecting {
		t.Fatalf("progress = %q, want one reconnect notice per failure", progress)
	}
}

func TestAwaitErrorsOnceTheDaemonStaysDownPastTheReconnectWindow(t *testing.T) {
	shrinkAwaitReconnect(t, 50*time.Millisecond)
	var resolves atomic.Int32
	tool := reconnectAwait(channel.NewAwaitTool(channel.AwaitSpec{
		Resolve: func(context.Context) (string, int, error) {
			resolves.Add(1)
			return "", 0, errors.New("no daemon is listening")
		},
		Timeout: time.Minute,
	}))
	out, isErr := tool.Handler(context.Background(), json.RawMessage(`{"agent_id":"a1"}`), func(string) {})
	if !isErr || !strings.Contains(out, "no daemon is listening") {
		t.Fatalf("await = %q, %v, want the daemon error", out, isErr)
	}
	if resolves.Load() < 2 {
		t.Fatalf("resolves = %d, want retries before giving up", resolves.Load())
	}
}

func TestAwaitPassesAnArgumentErrorThroughWithoutRetrying(t *testing.T) {
	shrinkAwaitReconnect(t, time.Minute)
	calls := 0
	tool := reconnectAwait(channel.Tool{
		Handler: func(context.Context, json.RawMessage, func(string)) (string, bool) {
			calls++
			return "await: agent_id is required", true
		},
	})
	if out, isErr := tool.Handler(context.Background(), json.RawMessage(`{}`), func(string) {}); !isErr || calls != 1 {
		t.Fatalf("await = %q, %v after %d calls, want one failed call", out, isErr, calls)
	}
}
