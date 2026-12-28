package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/slack-go/slack"
	"github.com/yasyf/cc-interact/agent"
)

func envMap(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestDefaultAgentLabel(t *testing.T) {
	cases := []struct {
		name     string
		explicit string
		env      map[string]string
		want     string
	}{
		{"claude default stays empty", "", map[string]string{"CLAUDE_CODE_SESSION_ID": "s1"}, ""},
		{"explicit env overrides auto", "", map[string]string{"CC_SLACK_AGENT_LABEL": "cursor-cloud", "CURSOR_VERSION": "1.0"}, "cursor-cloud"},
		{"auto detects cursor version", "", map[string]string{"CURSOR_VERSION": "0.50.0"}, "cursor"},
		{"auto detects cursor trace id", "", map[string]string{"CURSOR_TRACE_ID": "trace-123"}, "cursor"},
		{"auto detects cursor code remote", "", map[string]string{"CURSOR_CODE_REMOTE": "1"}, "cursor"},
		{"auto detects cursor agent socket", "", map[string]string{"CURSOR_AGENT_SOCKET": "/run/cursor/api.sock"}, "cursor"},
		{"auto detects cursor conversation id", "", map[string]string{"CURSOR_CONVERSATION_ID": "conv-1"}, "cursor"},
		{"auto detects pi session id", "", map[string]string{"PI_SESSION_ID": "pi-1"}, "pi"},
		{"auto detects pi provider", "", map[string]string{"CAPT_HOOK_PROVIDER": "pi"}, "pi"},
		{"explicit flag wins over env", "codex", map[string]string{"CC_SLACK_AGENT_LABEL": "cursor"}, "codex"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveAgent(tc.explicit, envMap(tc.env)); got != tc.want {
				t.Fatalf("resolveAgent(%q) = %q, want %q", tc.explicit, got, tc.want)
			}
		})
	}
}

func startFakeCursorSocket(t *testing.T, handler http.Handler) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "cc-slack-csock-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "api.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})
	return sock
}

func TestReadCloudAgentID(t *testing.T) {
	t.Run("plain text", func(t *testing.T) {
		sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/meta-data/agent/id" {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write([]byte("bc-11112222-3333-4444-5555-666677778888\n"))
		}))
		got, err := readCloudAgentID(context.Background(), sock)
		if err != nil || got != "bc-11112222-3333-4444-5555-666677778888" {
			t.Fatalf("readCloudAgentID = (%q, %v), want bc-11112222-3333-4444-5555-666677778888", got, err)
		}
	})

	t.Run("json object", func(t *testing.T) {
		sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"id":"bc-json-agent"}`))
		}))
		got, err := readCloudAgentID(context.Background(), sock)
		if err != nil || got != "bc-json-agent" {
			t.Fatalf("readCloudAgentID = (%q, %v), want bc-json-agent", got, err)
		}
	})
}

func TestResolveCursorSessionPrecedence(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DAEMONKIT_HOME", os.Getenv("HOME"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(os.Getenv("HOME"), ".local", "state"))

	ws := t.TempDir()
	sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("bc-cloud-1"))
	}))

	// 1. Workspace fallback when nothing else is set.
	sess, bc := resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{}), true)
	if !strings.HasPrefix(sess, "cursor-ws-") || bc != "" {
		t.Fatalf("workspace fallback = (%q, %q), want cursor-ws-* and empty bc", sess, bc)
	}

	// 2. Cloud socket bcId used when no lease or env is set.
	sess, bc = resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{cursorAgentSocketEnv: sock}), true)
	if sess != "bc-cloud-1" || bc != "bc-cloud-1" {
		t.Fatalf("cloud socket = (%q, %q), want (bc-cloud-1, bc-cloud-1)", sess, bc)
	}

	// 3. Hook lease beats cloud socket and workspace fallback.
	if err := saveSessionLease(ws, "conv-lease-1", "bc-from-lease"); err != nil {
		t.Fatal(err)
	}
	sess, bc = resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{}), true)
	if sess != "conv-lease-1" || bc != "bc-from-lease" {
		t.Fatalf("hook lease = (%q, %q), want (conv-lease-1, bc-from-lease)", sess, bc)
	}

	// 4. CURSOR_CONVERSATION_ID beats hook lease.
	sess, _ = resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{"CURSOR_CONVERSATION_ID": "conv-env"}), true)
	if sess != "conv-env" {
		t.Fatalf("cursor conversation env = %q, want conv-env", sess)
	}

	// 5. CLAUDE_CODE_SESSION_ID preserves Claude precedence.
	sess, _ = resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{
		"CLAUDE_CODE_SESSION_ID": "claude-sess",
		"CURSOR_CONVERSATION_ID": "conv-env",
	}), true)
	if sess != "claude-sess" {
		t.Fatalf("claude env = %q, want claude-sess", sess)
	}

	// 6. Explicit --session beats everything.
	sess, _ = resolveCursorSession(context.Background(), "explicit-sess", ws, envMap(map[string]string{
		"CLAUDE_CODE_SESSION_ID": "claude-sess",
	}), true)
	if sess != "explicit-sess" {
		t.Fatalf("explicit = %q, want explicit-sess", sess)
	}
}

func TestConfigFilesPrefersCursorThenClaudeOverHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(configEnv, "")
	repo := t.TempDir()

	writeConfig(t, filepath.Join(home, ".config", "cc-slack"), `[pr_links]
repos = ["acme/home"]
`)
	if err := os.MkdirAll(filepath.Join(repo, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, repoConfig), []byte(`[pr_links]
repos = ["acme/claude"]
[links]
tailnet = "claude.ts.net"
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".cursor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, cursorRepoConfig), []byte(`[pr_links]
repos = ["acme/cursor"]
[cursor]
api_base = "https://cursor.internal"
`), 0o600); err != nil {
		t.Fatal(err)
	}

	files, err := configFiles("", repo)
	if err != nil {
		t.Fatal(err)
	}
	c, err := loadConfig(files...)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.PRLinks.Repos) != 1 || c.PRLinks.Repos[0] != "acme/cursor" {
		t.Fatalf("repos = %v, want [acme/cursor] from .cursor/cc-slack.toml", c.PRLinks.Repos)
	}
	if c.Links.Tailnet != "claude.ts.net" {
		t.Fatalf("tailnet = %q, want inherited claude.ts.net from .claude/cc-slack.toml", c.Links.Tailnet)
	}
	if c.Cursor.APIBase != "https://cursor.internal" {
		t.Fatalf("cursor.api_base = %q, want https://cursor.internal", c.Cursor.APIBase)
	}
}

func TestMCPStdioBridgesToDaemonWithoutHeadersHelper(t *testing.T) {
	l := startDaemon(t, func(a *app) { a.claudeCwd = projectWith(t, false) })
	loginAs(t, l, "yasyf")

	ws := t.TempDir()
	if err := saveSessionLease(ws, "cursor-conv-1", ""); err != nil {
		t.Fatal(err)
	}

	sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("bc-stdio-1"))
	}))
	env := envMap(map[string]string{
		"CC_SLACK_AGENT_LABEL": "cursor",
		cursorAgentSocketEnv:   sock,
	})

	srv := newMCPStdioServer(l.deps, "", ws, "", env)
	reqs := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"slack_send","arguments":{"channel_id":"` + testChannel + `","text":"hello from cursor"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"slack_dm_status","arguments":{"text":"working on it"}}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Serve(ctx, strings.NewReader(reqs), &out); err != nil {
		t.Fatalf("mcp-stdio Serve: %v", err)
	}

	replies := map[int]map[string]any{}
	for line := range strings.Lines(strings.TrimSpace(out.String())) {
		var msg struct {
			ID     int            `json:"id"`
			Result map[string]any `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			t.Fatalf("parse reply %q: %v", line, err)
		}
		replies[msg.ID] = msg.Result
	}
	if len(replies) != 4 {
		t.Fatalf("got %d replies, want 4: %s", len(replies), out.String())
	}

	// Verify initialize instructions mention cursor-subscriptions, not channel-ack, and stay within the byte ceiling.
	instr, _ := replies[1]["instructions"].(string)
	if !strings.Contains(instr, "cursor-subscriptions") || strings.Contains(instr, "channel-ack") {
		t.Fatalf("instructions = %q, want Cursor guidance without CC channel-ack", instr)
	}
	if len(instr) > instructionsCeiling {
		t.Fatalf("mcp-stdio instructions are %d bytes, over their %d-byte ceiling", len(instr), instructionsCeiling)
	}

	// Verify slack_send posted as "yasyf (cursor)" and did NOT append CC Monitor receive steps.
	for _, id := range []int{3, 4} {
		if isErr, _ := replies[id]["isError"].(bool); isErr {
			t.Fatalf("tool call %d returned error: %+v", id, replies[id])
		}
	}
	content, _ := replies[3]["content"].([]any)
	firstText, _ := content[0].(map[string]any)["text"].(string)
	if strings.Contains(firstText, "channel-ack") || strings.Contains(firstText, "Monitor") {
		t.Fatalf("slack_send response leaked CC receive steps: %s", firstText)
	}
	sent := l.slack.sent()
	if len(sent) < 2 {
		t.Fatalf("sent %d messages, want at least 2", len(sent))
	}
	if sent[0].username != "yasyf (cursor)" {
		t.Fatalf("first post username = %q, want %q", sent[0].username, "yasyf (cursor)")
	}
	if sent[1].username != "yasyf (cursor)" {
		t.Fatalf("dm-status username = %q, want %q", sent[1].username, "yasyf (cursor)")
	}

	// Verify bcId binding was stored for the subject.
	var subjectID string
	if err := l.srv.DB().QueryRowContext(ctx, `SELECT id FROM subjects WHERE session_id = ?`, "cursor-conv-1").Scan(&subjectID); err != nil {
		t.Fatalf("lookup subject for cursor-conv-1: %v", err)
	}
	binding, ok := l.app.poller.steer.binding(subjectID)
	if !ok || binding.BCID != "bc-stdio-1" {
		t.Fatalf("steer binding = (%+v, %v), want bc-stdio-1", binding, ok)
	}
}

func TestCursorCloudSteerCallbackOnDMMessageAndCardAction(t *testing.T) {
	var (
		mu       sync.Mutex
		received []struct {
			path string
			auth string
			req  steerRequest
		}
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req steerRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		received = append(received, struct {
			path string
			auth string
			req  steerRequest
		}{r.URL.Path, r.Header.Get("Authorization"), req})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"run-1"}`))
	}))
	defer apiSrv.Close()

	t.Setenv(cursorAPIBaseEnv, apiSrv.URL)
	t.Setenv(cursorAuthEnv, "test-cursor-key")

	l := startDaemon(t)
	l.app.poller.steer.bind(l.subID, testSession, "bc-cloud-steer-1")

	// 1. DM steering card action triggers POST /v1/agents/{bcId}/runs with delivery: "steer".
	act := actionPayload{
		Type:      eventAction,
		ChannelID: "D" + testUser,
		ThreadTS:  testThread,
		TS:        testThread,
		ActionTS:  "1800000002.000100",
		Label:     "Approve",
		ID:        "card-1",
		Permalink: "https://acme.slack.com/archives/D" + testUser + "/p1800000000000100",
	}
	wDM := watch{ID: 1, SubjectID: l.subID, Owner: agent.TopLevel, Kind: kindDM, ChannelID: "D" + testUser}
	err := l.app.poller.deliverTopLevel(context.Background(), wDM, slackDelivery{
		base:    eventAction,
		origin:  "slack",
		dedup:   "slack-action-test-1",
		line:    `User tapped "Approve" on card-1`,
		payload: func(string) []byte { return mustJSON(act) },
	})
	if err != nil {
		t.Fatalf("deliverTopLevel(action): %v", err)
	}

	// 2. DM message also triggers steer callback.
	msg := messagePayload{
		Type:      eventMessage,
		ChannelID: "D" + testUser,
		ThreadTS:  testThread,
		TS:        "1800000003.000100",
		User:      testUser,
		UserName:  "yasyf",
		Text:      "pause the deploy",
	}
	err = l.app.poller.deliverTopLevel(context.Background(), wDM, slackDelivery{
		base:    eventMessage,
		origin:  "slack",
		dedup:   "slack-dm-test-1",
		line:    "yasyf said in DM: pause the deploy",
		payload: func(string) []byte { return mustJSON(msg) },
	})
	if err != nil {
		t.Fatalf("deliverTopLevel(dm): %v", err)
	}

	// 3. Regular channel message does NOT trigger DM steer callback.
	wChan := watch{ID: 2, SubjectID: l.subID, Owner: agent.TopLevel, Kind: kindChannel, ChannelID: testChannel}
	err = l.app.poller.deliverTopLevel(context.Background(), wChan, slackDelivery{
		base:    eventMessage,
		origin:  "slack",
		dedup:   "slack-chan-test-1",
		line:    "channel noise",
		payload: func(string) []byte { return mustJSON(msg) },
	})
	if err != nil {
		t.Fatalf("deliverTopLevel(channel): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != 2 {
		t.Fatalf("received %d steer calls, want 2: %+v", len(received), received)
	}
	for i, got := range received {
		if got.path != "/v1/agents/bc-cloud-steer-1/runs" {
			t.Errorf("call %d path = %q, want /v1/agents/bc-cloud-steer-1/runs", i, got.path)
		}
		if got.auth != "Bearer test-cursor-key" {
			t.Errorf("call %d auth = %q, want Bearer test-cursor-key", i, got.auth)
		}
		if got.req.Delivery != "steer" {
			t.Errorf("call %d delivery = %q, want steer", i, got.req.Delivery)
		}
	}
	if !strings.Contains(received[0].req.Prompt.Text, "Approve") {
		t.Errorf("action steer prompt = %q, want Approve", received[0].req.Prompt.Text)
	}
	if !strings.Contains(received[1].req.Prompt.Text, "pause the deploy") {
		t.Errorf("dm steer prompt = %q, want pause the deploy", received[1].req.Prompt.Text)
	}

	// Verify bindings persist to disk and reload cleanly.
	reloaded := newCursorSteerStore(l.app.poller.steer.path)
	if err := reloaded.load(); err != nil {
		t.Fatal(err)
	}
	b, ok := reloaded.binding(l.subID)
	if !ok || b.BCID != "bc-cloud-steer-1" {
		t.Fatalf("reloaded binding = (%+v, %v), want bc-cloud-steer-1", b, ok)
	}
}

func TestSessionStartHandlesCursorAndClaudeInputs(t *testing.T) {
	l := startDaemon(t)
	ws := t.TempDir()
	sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("bc-hook-1"))
	}))
	t.Setenv(cursorAgentSocketEnv, sock)
	t.Setenv("CC_SLACK_AGENT_LABEL", "")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")

	var out bytes.Buffer
	c := sessionStartCmd(l.deps)
	c.SetIn(strings.NewReader(fmt.Sprintf(`{"conversation_id":"cursor-conv-9","workspace_roots":[%q]}`, ws)))
	c.SetOut(&out)
	if err := c.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("cursor session-start: %v", err)
	}

	var resp struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("parse cursor session-start output %q: %v", out.String(), err)
	}
	if resp.Env[cursorSessionEnv] != "cursor-conv-9" || resp.Env[agentLabelEnv] != "cursor" {
		t.Fatalf("cursor session-start env = %+v, want CC_SLACK_SESSION_ID=cursor-conv-9 and CC_SLACK_AGENT_LABEL=cursor", resp.Env)
	}

	lease, ok := loadSessionLease(ws)
	if !ok || lease.SessionID != "cursor-conv-9" || lease.BCID != "bc-hook-1" {
		t.Fatalf("saved lease = (%+v, %v), want cursor-conv-9 / bc-hook-1", lease, ok)
	}

	// Claude Code session-start input stays silent when WatchesBack == 0.
	t.Setenv(cursorAgentSocketEnv, "")
	t.Setenv("CAPT_HOOK_PROVIDER", "")
	out.Reset()
	c2 := sessionStartCmd(l.deps)
	c2.SetIn(strings.NewReader(fmt.Sprintf(`{"session_id":"claude-s1","cwd":%q,"source":"startup"}`, ws)))
	c2.SetOut(&out)
	if err := c2.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("claude session-start: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("claude session-start output = %q, want empty when no watches revived", out.String())
	}
}

func TestWatchResolvesCursorSessionWithoutClaudePID(t *testing.T) {
	l := startDaemon(t)
	ws := t.TempDir()
	cursorSession := "cursor-watch-session-1"
	if err := saveSessionLease(ws, cursorSession, ""); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	t.Setenv("CC_SLACK_SESSION_ID", "")
	t.Setenv("CURSOR_CONVERSATION_ID", "")
	t.Setenv("CURSOR_SESSION_ID", "")
	t.Setenv("CURSOR_AGENT_SOCKET", "")
	t.Setenv("CURSOR_VERSION", "1.0.0")

	// Start the subject for cursorSession via session-start and attach an active watch.
	l.deps.ClaudePID = func() int { return 0 }
	l.deps.WindowAlive = func(int) bool { return false }
	subReply, err := invokeWithPID(context.Background(), l.deps, cursorSession, ws, 0, opSessionStart, mustJSON(sessionStartBody{}))
	if err != nil {
		t.Fatalf("start cursor subject: %v", err)
	}
	if _, err := l.srv.DB().ExecContext(l.ctx, `INSERT OR IGNORE INTO watches(id, subject_id, owner_agent_id, kind, channel_id, thread_ts, status, created_at)
		VALUES (77, ?, ?, ?, ?, ?, 'active', 0)`, subReply.SubjectID, agent.TopLevel, kindThread, testChannel, testThread); err != nil {
		t.Fatal(err)
	}
	w := watch{ID: 77, SubjectID: subReply.SubjectID, Owner: agent.TopLevel, Kind: kindThread, ChannelID: testChannel, ThreadTS: testThread}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var out bytes.Buffer
	c := watchCmd(l.deps)
	c.SetArgs([]string{"--cwd", ws, "--once"})
	c.SetOut(&out)
	done := make(chan error, 1)
	go func() { done <- c.ExecuteContext(ctx) }()

	// Deliver a message to cursorSession's subject until watch prints it.
	for i := 0; ; i++ {
		ts := fmt.Sprintf("1800000010.%06d", i)
		l.deliverOn(w, ts, "cursor watch reply")
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("watch failed: %v", err)
			}
			var got messagePayload
			if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &got); err != nil {
				t.Fatalf("parse watch output %q: %v", out.String(), err)
			}
			if got.Text != "cursor watch reply" {
				t.Fatalf("watch got %+v, want cursor watch reply", got)
			}
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestEnvParametersPostOnlyAndFullSocket(t *testing.T) {
	t.Setenv(botEnv, "xoxb-cloud")
	t.Setenv(socketURLEnv, "")

	p, err := envParameters(config{}, true)
	if err != nil || p.token != "xoxb-cloud" || p.socketURL != "" {
		t.Fatalf("envParameters(postOnly=true, no socket) = %+v, %v", p, err)
	}
	if _, err := envParameters(config{}, false); err == nil || !strings.Contains(err.Error(), socketURLEnv) {
		t.Fatalf("envParameters(postOnly=false, no socket) = %v, want error naming %s", err, socketURLEnv)
	}

	t.Setenv(socketURLEnv, "wss://socket.example.com/live")
	p, err = envParameters(config{}, true)
	if err != nil || p.socketURL != "" {
		t.Fatalf("envParameters(postOnly=true, with socket) = %+v, %v, want socket cleared", p, err)
	}
	p, err = envParameters(config{}, false)
	if err != nil || p.socketURL != "wss://socket.example.com/live" {
		t.Fatalf("envParameters(postOnly=false, with socket) = %+v, %v, want socket preserved", p, err)
	}
}

func TestLoginPrefersEnvTokenOverSSMAndSupportsPostOnlyModes(t *testing.T) {
	shortHome(t)
	_, ssm := awsSSOShell(t, awsRefreshFails)
	t.Setenv(botEnv, "xoxb-cloud-env")
	t.Setenv(socketURLEnv, "")
	t.Setenv(avatarKeyIDEnv, "")
	t.Setenv(avatarSigningEnv, "")

	var live *liveDaemon
	out, err := runCommand(t, loginCmd, func(context.Context) error {
		live = launchDaemon(t)
		live.slack.setUser(&slack.User{
			ID:      testUser,
			Name:    "ym",
			Profile: slack.UserProfile{Email: "ym@example.com", DisplayName: "yasyf", Image512: "https://slack.example/img.png"},
		})
		return nil
	}, "--email", "ym@example.com", "--post-only=true")
	if err != nil {
		t.Fatalf("post-only env-over-SSM login: %v", err)
	}
	if reqs := ssm.requests(); len(reqs) != 0 {
		t.Fatalf("SSM requests = %q, want 0 when %s is set", reqs, botEnv)
	}
	var who whoami
	if err := json.Unmarshal([]byte(out), &who); err != nil {
		t.Fatalf("decode whoami %q: %v", out, err)
	}
	if who.UserID != testUser || who.SocketURL != "" || who.Config.Avatars.enabled() || who.Config.Pictures.enabled() {
		t.Fatalf("post-only whoami = %+v, want user %s, empty socket_url, and unkeyed buckets disabled", who, testUser)
	}

	// With --post-only=false and CC_SLACK_SOCKET_URL set, socket_url is retained for Cloud DM steer callbacks.
	t.Setenv(socketURLEnv, "ws://127.0.0.1:1/live")
	out, err = runCommand(t, loginCmd, func(context.Context) error { return nil }, "--email", "ym@example.com", "--post-only=false")
	if err != nil {
		t.Fatalf("full-socket env-over-SSM login: %v", err)
	}
	if err := json.Unmarshal([]byte(out), &who); err != nil {
		t.Fatalf("decode full-socket whoami %q: %v", out, err)
	}
	if who.SocketURL != "ws://127.0.0.1:1/live" {
		t.Fatalf("full-socket whoami socket_url = %q, want ws://127.0.0.1:1/live", who.SocketURL)
	}

	// Unsetting CC_SLACK_BOT_TOKEN falls back to [ssm] as before.
	t.Setenv(botEnv, "")
	t.Setenv(socketURLEnv, "")
	if _, err := runCommand(t, loginCmd, func(context.Context) error { return nil }, "--email", "ym@example.com", "--post-only=true"); err == nil {
		t.Fatal("expected SSM failure when CC_SLACK_BOT_TOKEN is unset and AWS refresh fails")
	}
}

func TestLoginWithoutCaptHookRespectsPermissionsEnabled(t *testing.T) {
	shortHome(t)
	emptyBin := t.TempDir()
	t.Setenv("PATH", emptyBin)
	t.Setenv(botEnv, "xoxb-cloud-nocapthook")
	t.Setenv(socketURLEnv, "")

	disabledCfg := writeConfig(t, t.TempDir(), "[permissions]\nenabled = false\n")
	t.Setenv(configEnv, disabledCfg)

	var live *liveDaemon
	out, err := runCommand(t, loginCmd, func(context.Context) error {
		live = launchDaemon(t)
		live.slack.setUser(&slack.User{
			ID:      testUser,
			Name:    "ym",
			Profile: slack.UserProfile{Email: "ym@example.com", DisplayName: "yasyf"},
		})
		return nil
	}, "--email", "ym@example.com", "--post-only=true")
	if err != nil {
		t.Fatalf("login without capt-hook when permissions disabled: %v", err)
	}
	var who whoami
	if err := json.Unmarshal([]byte(out), &who); err != nil {
		t.Fatalf("decode whoami %q: %v", out, err)
	}
	if who.UserID != testUser || who.CaptHookPath != "" {
		t.Fatalf("whoami = %+v, want user %s and empty capt_hook_path", who, testUser)
	}

	enabledCfg := writeConfig(t, t.TempDir(), "[permissions]\nenabled = true\n")
	t.Setenv(configEnv, enabledCfg)
	if _, err := runCommand(t, loginCmd, func(context.Context) error { return nil }, "--email", "ym@example.com", "--post-only=true"); err == nil || !strings.Contains(err.Error(), captHookBinary) {
		t.Fatalf("login without capt-hook when permissions enabled = %v, want error naming %s", err, captHookBinary)
	}
}

func withCursorAgentSocketPath(t *testing.T, path string) {
	t.Helper()
	prev := cursorAgentSocketPath
	cursorAgentSocketPath = path
	t.Cleanup(func() { cursorAgentSocketPath = prev })
}

func TestCursorSocketDiskFallbackWithoutEnvVars(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("DAEMONKIT_HOME", os.Getenv("HOME"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(os.Getenv("HOME"), ".local", "state"))

	emptyEnv := envMap(map[string]string{})
	if inCursor(emptyEnv) || cursorAgentSocket(emptyEnv) != "" {
		t.Fatalf("baseline with disabled socket path detected cursor unexpectedly")
	}

	// Regular file (not a unix socket) must not trigger detection.
	regularFile := filepath.Join(t.TempDir(), "api.sock")
	if err := os.WriteFile(regularFile, []byte("not-a-socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorAgentSocketPath(t, regularFile)
	if inCursor(emptyEnv) || cursorAgentSocket(emptyEnv) != "" {
		t.Fatalf("regular file at %s falsely triggered Cursor detection", regularFile)
	}

	// Real unix socket on disk detects Cursor and resolves Cloud bcId even when all CURSOR_* env vars are stripped.
	sock := startFakeCursorSocket(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("bc-disk-fallback"))
	}))
	withCursorAgentSocketPath(t, sock)
	if !inCursor(emptyEnv) {
		t.Fatal("inCursor = false, want true when default Cursor agent socket exists on disk")
	}
	if got := resolveAgent("", emptyEnv); got != cursorAgentLabel {
		t.Fatalf("resolveAgent = %q, want %q", got, cursorAgentLabel)
	}
	if got := cursorAgentSocket(emptyEnv); got != sock {
		t.Fatalf("cursorAgentSocket = %q, want %q", got, sock)
	}
	sess, bc := resolveCursorSession(context.Background(), "", t.TempDir(), emptyEnv, true)
	if sess != "bc-disk-fallback" || bc != "bc-disk-fallback" {
		t.Fatalf("resolveCursorSession = (%q, %q), want (bc-disk-fallback, bc-disk-fallback)", sess, bc)
	}
}

func TestIsCursorClientName(t *testing.T) {
	cases := []struct {
		name string
		want bool
	}{
		{"cursor", true},
		{"Cursor", true},
		{"cursor-vscode", true},
		{"Cursor-Agent", true},
		{"Cursor IDE", true},
		{"cursor_cli", true},
		{"claude-code", false},
		{"my-cursor-tool", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := isCursorClientName(tc.name); got != tc.want {
			t.Fatalf("isCursorClientName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestMCPStdioAutoDetectsCursorFromClientInfo(t *testing.T) {
	l := startDaemon(t, func(a *app) { a.claudeCwd = projectWith(t, false) })
	loginAs(t, l, "yasyf")

	runCall := func(t *testing.T, clientInfo, explicitAgent string, env map[string]string, text string) string {
		t.Helper()
		ws := t.TempDir()
		srv := newMCPStdioServer(l.deps, "", ws, explicitAgent, envMap(env))
		reqs := fmt.Sprintf(
			"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"clientInfo\":{\"name\":%q,\"version\":\"1.0.0\"}}}\n"+
				"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"slack_send\",\"arguments\":{\"channel_id\":%q,\"text\":%q}}}\n",
			clientInfo, testChannel, text,
		)
		var out bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		// OneByteReader exercises partial-line reassembly across Read calls.
		if err := srv.Serve(ctx, iotest.OneByteReader(strings.NewReader(reqs)), &out); err != nil {
			t.Fatalf("mcp-stdio Serve (%s): %v", clientInfo, err)
		}
		for _, m := range l.slack.sent() {
			if m.text == text {
				return m.username
			}
		}
		t.Fatalf("sent message %q not found in %+v (out=%s)", text, l.slack.sent(), out.String())
		return ""
	}

	if got := runCall(t, "cursor-vscode", "", map[string]string{}, "from standalone cursor"); got != "yasyf (cursor)" {
		t.Fatalf("cursor-vscode username = %q, want yasyf (cursor)", got)
	}
	if got := runCall(t, "claude-code", "", map[string]string{}, "from non-cursor client"); got != "yasyf (agent)" {
		t.Fatalf("claude-code username = %q, want yasyf (agent)", got)
	}
	if got := runCall(t, "cursor-vscode", "", map[string]string{agentLabelEnv: "cursor-cloud"}, "env beats clientInfo"); got != "yasyf (cursor-cloud)" {
		t.Fatalf("env override username = %q, want yasyf (cursor-cloud)", got)
	}
	if got := runCall(t, "cursor-vscode", "codex", map[string]string{}, "flag beats clientInfo"); got != "yasyf (codex)" {
		t.Fatalf("explicit flag username = %q, want yasyf (codex)", got)
	}
}

func TestCursorPluginConfigsHaveNoForcedOverrides(t *testing.T) {
	for _, rel := range []string{"../../hooks/cursor-hooks.json", "../../mcp.cursor.json"} {
		raw, err := os.ReadFile(rel)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("parse %s: %v", rel, err)
		}
		text := string(raw)
		for _, forbidden := range []string{"CAPT_HOOK_PROVIDER", agentLabelEnv} {
			if strings.Contains(text, forbidden) {
				t.Fatalf("%s must not hardcode %s:\n%s", rel, forbidden, text)
			}
		}
	}
}

func TestResolvePiSession(t *testing.T) {
	ws := t.TempDir()
	got, bcID := resolveCursorSession(context.Background(), "", ws, envMap(map[string]string{"PI_SESSION_ID": "pi-sess-42"}), false)
	if got != "pi-sess-42" || bcID != "" {
		t.Fatalf("resolveCursorSession(PI_SESSION_ID) = (%q, %q), want (pi-sess-42, '')", got, bcID)
	}
}
