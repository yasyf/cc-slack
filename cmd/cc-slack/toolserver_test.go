package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
	"github.com/yasyf/cc-interact/delivery"
	"github.com/yasyf/cc-interact/event"
	"github.com/yasyf/cc-interact/toolserver"
)

type mcpListedTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

func sendToolFrame(t *testing.T, conn net.Conn, msg any) {
	t.Helper()
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal frame: %v", err)
	}
	raw = append(raw, '\n')
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set write deadline: %v", err)
	}
	if _, err := conn.Write(raw); err != nil {
		t.Fatalf("write frame: %v", err)
	}
}

func readToolFrame(t *testing.T, conn net.Conn, r *bufio.Reader) []byte {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	line, err := r.ReadBytes('\n')
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	return line
}

func dialToolSocket(t *testing.T, sockPath string) (net.Conn, *bufio.Reader) {
	t.Helper()
	conn, err := net.DialTimeout("unix", sockPath, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", sockPath, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, bufio.NewReader(conn)
}

func mcpStdioListedTools(t *testing.T, d cmd.Deps, cwd string) []mcpListedTool {
	t.Helper()
	srv := newMCPStdioServer(d, "", cwd, "", func(string) string { return "" })
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Serve(ctx, strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("mcp-stdio Serve: %v", err)
	}
	for line := range strings.Lines(strings.TrimSpace(out.String())) {
		var msg struct {
			ID     int `json:"id"`
			Result struct {
				Tools []mcpListedTool `json:"tools"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("decode mcp-stdio reply %q: %v", line, err)
		}
		if msg.ID == 2 {
			return msg.Result.Tools
		}
	}
	t.Fatalf("mcp-stdio returned no tools/list reply: %s", out.String())
	return nil
}

func TestDaemonToolServerListAndReadOnlyCall(t *testing.T) {
	shortHome(t)
	toolsDir := shortTempDir(t, "ccs-ts-")
	t.Setenv(toolserver.ToolsDirEnv, toolsDir)

	l := launchDaemon(t)
	loginAs(t, l, "alice")

	l.slack.list(
		slack.Channel{
			GroupConversation: slack.GroupConversation{
				Conversation: slack.Conversation{ID: "C01ENG00001"},
				Name:         "eng-core",
			},
		},
		slack.Channel{
			GroupConversation: slack.GroupConversation{
				Conversation: slack.Conversation{ID: "C02OPS00002"},
				Name:         "ops-alerts",
			},
		},
	)
	l.slack.serveFile(slack.File{
		ID:                 "F01REPORT01",
		Name:               "report.txt",
		Mimetype:           "text/plain",
		Size:               len("hello world"),
		URLPrivateDownload: "https://files.slack.test/F01REPORT01",
	}, []byte("hello world"))

	wantSock := filepath.Join(toolsDir, binaryName+".sock")
	if got := l.srv.ToolSocketPath(); got != wantSock {
		t.Fatalf("ToolSocketPath() = %q, want %q", got, wantSock)
	}
	if _, err := os.Stat(wantSock); err != nil {
		t.Fatalf("stat %s: %v", wantSock, err)
	}

	conn, reader := dialToolSocket(t, wantSock)
	pid := os.Getpid()
	sendToolFrame(t, conn, toolserver.HelloRequest{
		V:    toolserver.ProtocolVersion,
		Type: "hello",
		ID:   "h1",
		MinV: toolserver.ProtocolVersion,
		MaxV: toolserver.ProtocolVersion,
		Client: toolserver.HelloClient{
			Name:      "pi",
			Version:   "1.0.0",
			Harness:   "pi",
			SessionID: "pi-ts-1",
			PID:       pid,
		},
	})
	var hello toolserver.HelloResponse
	if err := json.Unmarshal(readToolFrame(t, conn, reader), &hello); err != nil {
		t.Fatalf("decode hello.ok: %v", err)
	}
	if hello.Type != "hello.ok" || hello.SelectedV != toolserver.ProtocolVersion || hello.Server.Name != binaryName {
		t.Fatalf("hello.ok = %+v, want v=%d name=%q", hello, toolserver.ProtocolVersion, binaryName)
	}

	callCWD := t.TempDir()
	sendToolFrame(t, conn, toolserver.ToolsListRequest{
		V:         toolserver.ProtocolVersion,
		Type:      "tools.list",
		ID:        "l1",
		CWD:       callCWD,
		SessionID: "pi-ts-1",
	})
	var listResp toolserver.ToolsListResponse
	if err := json.Unmarshal(readToolFrame(t, conn, reader), &listResp); err != nil {
		t.Fatalf("decode tools.list.ok: %v", err)
	}
	if listResp.Type != "tools.list.ok" || listResp.Namespace.Name != binaryName {
		t.Fatalf("tools.list.ok = %+v, want namespace %q", listResp, binaryName)
	}

	wantTools := mcpStdioListedTools(t, l.deps, callCWD)
	if len(listResp.Tools) != len(wantTools) {
		t.Fatalf("tools.list returned %d tools, want %d from mcp-stdio", len(listResp.Tools), len(wantTools))
	}
	for i, want := range wantTools {
		got := listResp.Tools[i]
		if got.Name != want.Name || got.Description != want.Description || !reflect.DeepEqual(got.InputSchema, want.InputSchema) {
			t.Fatalf("tool[%d] mismatch:\n got: %+v\nwant: %+v", i, got, want)
		}
	}

	sendToolFrame(t, conn, toolserver.ToolsCallRequest{
		V:         toolserver.ProtocolVersion,
		Type:      "tools.call",
		ID:        "c-channels",
		Name:      "slack_channels",
		Arguments: json.RawMessage(`{"prefix":"eng-"}`),
		Context: toolserver.ToolCallContext{
			Harness:   "pi",
			SessionID: "pi-ts-1",
			CWD:       callCWD,
			ClientPID: &pid,
		},
	})
	var chResp toolserver.ToolsResultMessage
	if err := json.Unmarshal(readToolFrame(t, conn, reader), &chResp); err != nil {
		t.Fatalf("decode slack_channels result: %v", err)
	}
	if chResp.Type != "tools.result" || chResp.IsError || len(chResp.Content) != 1 {
		t.Fatalf("slack_channels result = %+v, want non-error single text block", chResp)
	}
	var listed channelsResult
	if err := json.Unmarshal([]byte(chResp.Content[0].Text), &listed); err != nil {
		t.Fatalf("decode channelsResult %q: %v", chResp.Content[0].Text, err)
	}
	if len(listed.Channels) != 1 || listed.Channels[0].ID != "C01ENG00001" || listed.Channels[0].Name != "eng-core" {
		t.Fatalf("slack_channels = %+v, want only C01ENG00001/eng-core", listed.Channels)
	}

	sendToolFrame(t, conn, toolserver.ToolsCallRequest{
		V:         toolserver.ProtocolVersion,
		Type:      "tools.call",
		ID:        "c-file",
		Name:      "slack_file",
		Arguments: json.RawMessage(`{"file_id":"F01REPORT01","out":"downloads/report.txt"}`),
		Context: toolserver.ToolCallContext{
			Harness:   "pi",
			SessionID: "pi-ts-1",
			CWD:       callCWD,
			ClientPID: &pid,
		},
	})
	var fileResp toolserver.ToolsResultMessage
	if err := json.Unmarshal(readToolFrame(t, conn, reader), &fileResp); err != nil {
		t.Fatalf("decode slack_file result: %v", err)
	}
	if fileResp.Type != "tools.result" || fileResp.IsError || len(fileResp.Content) != 1 {
		t.Fatalf("slack_file result = %+v, want non-error single text block", fileResp)
	}
	var saved fileResult
	if err := json.Unmarshal([]byte(fileResp.Content[0].Text), &saved); err != nil {
		t.Fatalf("decode fileResult %q: %v", fileResp.Content[0].Text, err)
	}
	wantPath := filepath.Join(callCWD, "downloads", "report.txt")
	if saved.Path != wantPath {
		t.Fatalf("slack_file path = %q, want %q", saved.Path, wantPath)
	}
	gotBody, err := os.ReadFile(wantPath)
	if err != nil {
		t.Fatalf("read downloaded file %s: %v", wantPath, err)
	}
	if string(gotBody) != "hello world" {
		t.Fatalf("downloaded file body = %q, want %q", string(gotBody), "hello world")
	}
}

func TestChannelDeliversSlackEventsToPiV1DeliverSocket(t *testing.T) {
	l := startDaemon(t)

	delDir := shortTempDir(t, "ccs-del-")
	delSock := filepath.Join(delDir, "deliver.sock")
	ln, err := net.Listen("unix", delSock)
	if err != nil {
		t.Fatalf("listen %s: %v", delSock, err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	delivered := make(chan delivery.MessageDeliver, 8)
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			go func(c net.Conn) {
				defer func() { _ = c.Close() }()
				r := bufio.NewReader(c)
				line, readErr := r.ReadBytes('\n')
				if readErr != nil {
					return
				}
				var req delivery.MessageDeliver
				if err := json.Unmarshal(bytes.TrimSpace(line), &req); err != nil {
					return
				}
				ack, _ := json.Marshal(delivery.MessageAck{
					V:            delivery.ProtocolVersion,
					Type:         "message.ack",
					ID:           req.ID,
					OK:           true,
					DeliveredAs:  delivery.DeliverFollowUp,
					Idle:         true,
					SessionID:    req.SessionID,
					ReceivedAtMs: time.Now().UnixMilli(),
				})
				_, _ = c.Write(append(ack, '\n'))
				delivered <- req
			}(conn)
		}
	}()

	const piSession = "pi-chan-1"
	callCWD := t.TempDir()
	sessionsDir := os.Getenv(delivery.AgentCoreSessionsDirEnv)
	if err := os.MkdirAll(sessionsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	regBytes, err := json.Marshal(delivery.SessionEntry{
		V:             delivery.ProtocolVersion,
		ID:            piSession,
		Harness:       "pi",
		PID:           os.Getpid(),
		Cwd:           callCWD,
		DeliverSocket: &delSock,
		StartedAt:     time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionsDir, delivery.SanitizeSessionID(piSession)+".json"), regBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(delivery.PiSessionEnv, piSession)

	startReply := l.srv.Dispatch(l.ctx, daemon.Envelope{
		Op:        opSessionStart,
		Session:   piSession,
		ClaudePID: os.Getpid(),
		Scope:     callCWD,
	})
	if !startReply.OK || startReply.SubjectID == "" {
		t.Fatalf("session start for pi: %+v", startReply)
	}
	piSubID := startReply.SubjectID

	d := l.deps
	d.ClaudePID = os.Getpid
	d.WindowAlive = nil
	rootCmd := &cobra.Command{Use: binaryName}
	rootCmd.AddCommand(cmd.ChannelCmd(d))
	rootCmd.SetArgs([]string{"channel", "--no-tools"})
	inR, inW := io.Pipe()
	rootCmd.SetIn(inR)
	rootCmd.SetOut(&bytes.Buffer{})
	rootCmd.SetErr(&bytes.Buffer{})

	chanCtx, cancelChan := context.WithCancel(context.Background())
	defer cancelChan()
	chanDone := make(chan error, 1)
	go func() { chanDone <- rootCmd.ExecuteContext(chanCtx) }()

	deadline := time.Now().Add(5 * time.Second)
	for !l.srv.ConsumerConnected(piSubID) {
		if time.Now().After(deadline) {
			t.Fatal("channel consumer never connected to pi subject")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := l.srv.Append(l.ctx, &event.Event{
		SubjectID: piSubID,
		Origin:    event.OriginHuman,
		Type:      eventMessage,
		Payload:   json.RawMessage(`{"type":"slack.message","channel_id":"C1","thread_ts":"1700000000.000001","ts":"1700000001.000001","text":"ship it"}`),
	}); err != nil {
		t.Fatalf("append slack.message: %v", err)
	}
	if _, err := l.srv.Append(l.ctx, &event.Event{
		SubjectID: piSubID,
		Origin:    event.OriginHuman,
		Type:      eventAction,
		Payload:   json.RawMessage(`{"type":"slack.action","id":"ask-1","label":"Approve","waits":true}`),
	}); err != nil {
		t.Fatalf("append slack.action: %v", err)
	}

	seen := map[string]delivery.MessageDeliver{}
	timeout := time.After(5 * time.Second)
	for len(seen) < 2 {
		select {
		case req := <-delivered:
			if req.EventType == eventMessage || req.EventType == eventAction {
				seen[req.EventType] = req
			}
		case <-timeout:
			t.Fatalf("timed out waiting for v1 channel events; got %v", seen)
		}
	}

	msg := seen[eventMessage]
	if msg.Source != binaryName || msg.SubjectID != piSubID || msg.SessionID != piSession || !strings.Contains(msg.Content, `"ship it"`) {
		t.Fatalf("unexpected slack.message frame: %+v", msg)
	}
	act := seen[eventAction]
	if act.Source != binaryName || act.SubjectID != piSubID || act.SessionID != piSession || !strings.Contains(act.Content, `"Approve"`) {
		t.Fatalf("unexpected slack.action frame: %+v", act)
	}

	_ = inW.Close()
	select {
	case err := <-chanDone:
		if err != nil {
			t.Fatalf("channel --no-tools returned %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("channel --no-tools did not exit after stdin EOF")
	}
}
