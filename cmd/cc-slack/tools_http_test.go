package main

import (
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestRegisteredWindow(t *testing.T) {
	pid := os.Getpid()
	tests := []struct {
		name    string
		entry   string
		want    registryEntry
		wantErr string
	}{
		{"live window", `{"pid":` + strconv.Itoa(pid) + `,"sessionId":"s-1","cwd":"/repo"}`, registryEntry{PID: pid, SessionID: "s-1", Cwd: "/repo"}, ""},
		{"no entry", "", registryEntry{}, "no Claude Code session registry entry"},
		{"another pid", `{"pid":1,"sessionId":"s-1","cwd":"/repo"}`, registryEntry{}, "is not a live window"},
		{"no session", `{"pid":` + strconv.Itoa(pid) + `,"cwd":"/repo"}`, registryEntry{}, "is not a live window"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, "sessions"), 0o700); err != nil {
				t.Fatal(err)
			}
			if tt.entry != "" {
				if err := os.WriteFile(filepath.Join(dir, "sessions", strconv.Itoa(pid)+".json"), []byte(tt.entry), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := registeredWindow(dir, pid)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("registeredWindow() error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Fatalf("registeredWindow() = %+v, %v; want %+v", got, err, tt.want)
			}
		})
	}
}

func TestAToolCallTakesTheTicketItsHookKeptByToolUseIDOnce(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := ticketsDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "toolu_1.json")
	if err := os.WriteFile(kept, []byte(`{"ticket_id":"abc123","ticket_tree":"root","session":"s-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	logger := log.New(io.Discard, "", 0)
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slack_send","arguments":{"channel_id":"C1","text":"hi"},"_meta":{"claudecode/toolUseId":"toolu_1"}}}`
	got, err := ticketed([]byte(call), logger)
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		Params struct {
			Arguments map[string]string `json:"arguments"`
		} `json:"params"`
	}
	if err := json.Unmarshal(got, &req); err != nil {
		t.Fatal(err)
	}
	if req.Params.Arguments["ticket_id"] != "abc123" || req.Params.Arguments["ticket_tree"] != "root" || req.Params.Arguments["text"] != "hi" {
		t.Fatalf("arguments %v, want the kept ticket merged into the typed ones", req.Params.Arguments)
	}
	if _, err := os.Stat(kept); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ticket file still there: %v", err)
	}
	again, err := ticketed([]byte(call), logger)
	if err != nil || strings.Contains(string(again), "ticket_") {
		t.Fatalf("second call = %s, %v; want it to carry no ticket field with no file left", again, err)
	}
}

func TestAToolCallTheHookNeverTicketedIsRefusedWherePermissionsAreOn(t *testing.T) {
	tests := []struct {
		name    string
		enabled bool
		extra   string
		refusal string
	}{
		{"permissions on", true, "", "no ticket covers this post: the permission hook did not run"},
		{"permissions off", false, "", ""},
		{"permissions off beside a key this build does not know", false, "[later]\nkey = 1\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cwd := projectWith(t, tt.enabled)
			dir, err := cwd(t.Context(), testPID)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.OpenFile(filepath.Join(dir, repoConfig), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteString(tt.extra); err != nil {
				t.Fatal(err)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			l := startDaemon(t, func(a *app) { a.claudeCwd = cwd })
			loggedIn(t, l)
			t.Setenv("XDG_STATE_HOME", filepath.Join(os.Getenv("HOME"), "state"))
			call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slack_send","arguments":{"channel_id":"` + testChannel + `","text":"PR is up"},"_meta":{"claudecode/toolUseId":"toolu_unhooked"}}}`
			body, err := ticketed([]byte(call), log.New(io.Discard, "", 0))
			if err != nil {
				t.Fatal(err)
			}
			var req struct {
				Params struct {
					Arguments json.RawMessage `json:"arguments"`
				} `json:"params"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatal(err)
			}
			before, posts := l.slack.callTotal(), l.slack.callCount("chat.postMessage")
			_, err = hostedCaller(l.srv, window{pid: testPID, session: testSession, cwd: "/any"})(l.ctx, opSend, req.Params.Arguments)
			if tt.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tt.refusal) {
					t.Fatalf("slack_send = %v, want a refusal naming %q", err, tt.refusal)
				}
				if after := l.slack.callTotal(); after != before {
					t.Fatalf("Slack calls %d before, %d after, want none for a refused write", before, after)
				}
				if n := l.tickets.callCount(); n != 0 {
					t.Fatalf("capt-hook ran %d times, want never for a write with no ticket", n)
				}
				return
			}
			if err != nil || l.slack.callCount("chat.postMessage") != posts+1 {
				t.Fatalf("slack_send = %v, chat.postMessage %d, want one post with no ticket where permissions are off", err, l.slack.callCount("chat.postMessage")-posts)
			}
		})
	}
}
