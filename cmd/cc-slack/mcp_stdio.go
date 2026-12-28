package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"sync"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/channel"
	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

var agentOps = map[daemon.Op]bool{
	opSend:     true,
	opReply:    true,
	opDMStatus: true,
	opPickup:   true,
	opStream:   true,
}

var cursorBindOps = map[daemon.Op]bool{
	opSend:         true,
	opReply:        true,
	opDMStatus:     true,
	opFollow:       true,
	opSessionStart: true,
}

func mcpStdioCmd(d cmd.Deps) *cobra.Command {
	var (
		session   string
		cwd       string
		agentName string
	)
	c := &cobra.Command{
		Use:   "mcp-stdio",
		Short: "Run the cc-slack tools as a stdio MCP server (for Cursor and other non-Claude hosts)",
		Long: "Serve all cc-slack MCP tools over stdio, bridging cleanly to the shared local\n" +
			"cc-slack daemon over its Unix socket without headersHelper or ~/.claude/sessions\n" +
			"PID lookups. The session is resolved on each call from --session, environment\n" +
			"variables (CLAUDE_CODE_SESSION_ID, CC_SLACK_SESSION_ID, CURSOR_CONVERSATION_ID,\n" +
			"CURSOR_SESSION_ID), a Cursor hook session lease for --cwd, the Cloud Agent\n" +
			"CURSOR_AGENT_SOCKET metadata endpoint, or a workspace-scoped binding.",
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if strings.Contains(cwd, "${") {
				cwd = ""
			}
			scope := cwdOr(cmp.Or(cwd, os.Getenv("CURSOR_PROJECT_DIR")))
			srv := newMCPStdioServer(d, session, scope, agentName, os.Getenv)
			return srv.Serve(c.Context(), c.InOrStdin(), c.OutOrStdout())
		},
	}
	c.Flags().StringVar(&session, "session", "", "explicit session id (defaults to env, Cursor hook lease, Cloud agent id, or workspace binding)")
	c.Flags().StringVar(&cwd, "cwd", "", "workspace directory (defaults to $CURSOR_PROJECT_DIR or current directory)")
	bindAgent(c, &agentName)
	return c
}

const maxMCPInitSniffBytes = 64 * 1024

type mcpStdioServer struct {
	server   *channel.Server
	onClient func(string)
}

func (s *mcpStdioServer) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	return s.server.Serve(ctx, &mcpInitializeSniffReader{src: in, onClient: s.onClient}, out)
}

type mcpInitializeSniffReader struct {
	src      io.Reader
	onClient func(string)
	buf      []byte
	lines    int
	done     bool
}

func (r *mcpInitializeSniffReader) Read(p []byte) (int, error) {
	n, err := r.src.Read(p)
	if n > 0 && !r.done {
		r.sniff(p[:n])
	}
	return n, err
}

func (r *mcpInitializeSniffReader) sniff(chunk []byte) {
	for len(chunk) > 0 && !r.done {
		idx := bytes.IndexByte(chunk, '\n')
		if idx < 0 {
			if len(r.buf)+len(chunk) > maxMCPInitSniffBytes {
				r.stop()
				return
			}
			r.buf = append(r.buf, chunk...)
			return
		}
		line := chunk[:idx]
		if len(r.buf) > 0 {
			if len(r.buf)+len(line) > maxMCPInitSniffBytes {
				r.stop()
				return
			}
			line = append(r.buf, line...)
			r.buf = r.buf[:0]
		}
		r.inspectLine(line)
		chunk = chunk[idx+1:]
	}
}

func (r *mcpInitializeSniffReader) inspectLine(line []byte) {
	line = bytes.TrimSpace(line)
	if len(line) == 0 {
		return
	}
	r.lines++
	var msg struct {
		Method string `json:"method"`
		Params struct {
			ClientInfo struct {
				Name string `json:"name"`
			} `json:"clientInfo"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &msg) == nil && msg.Method == "initialize" {
		if name := strings.TrimSpace(msg.Params.ClientInfo.Name); name != "" && r.onClient != nil {
			r.onClient(name)
		}
		r.stop()
		return
	}
	if r.lines >= 8 {
		r.stop()
	}
}

func (r *mcpInitializeSniffReader) stop() {
	r.done = true
	r.buf = nil
}

func newMCPStdioServer(d cmd.Deps, explicitSession, scope, explicitAgent string, getenv func(string) string) *mcpStdioServer {
	var (
		clientMu   sync.RWMutex
		clientName string
	)
	setClient := func(name string) {
		clientMu.Lock()
		clientName = name
		clientMu.Unlock()
	}
	getClient := func() string {
		clientMu.RLock()
		defer clientMu.RUnlock()
		return clientName
	}
	call := mcpStdioCaller(d, explicitSession, scope, explicitAgent, getenv, getClient)
	tools := mcpStdioTools(call)
	return &mcpStdioServer{
		server: channel.NewServer(channel.ServerInfo{
			Name:         binaryName,
			Version:      d.Version,
			Instructions: mcpStdioInstructions(),
		}, tools),
		onClient: setClient,
	}
}

func mcpStdioCaller(d cmd.Deps, explicitSession, scope, explicitAgent string, getenv func(string) string, getClient func() string) caller {
	var (
		initMu  sync.Mutex
		started = map[string]bool{}
	)
	ensureSession := func(ctx context.Context, session, bcID string) {
		if session == "" {
			return
		}
		initMu.Lock()
		defer initMu.Unlock()
		if started[session] {
			return
		}
		_, err := invokeWithPID(ctx, d, session, scope, 0, opSessionStart, mustJSON(sessionStartBody{CursorAgentID: bcID}))
		if err == nil {
			started[session] = true
		}
	}
	return func(ctx context.Context, op daemon.Op, body json.RawMessage) (daemon.Reply, error) {
		session, bcID := resolveCursorSession(ctx, explicitSession, scope, getenv, true)
		if op != opSessionStart {
			ensureSession(ctx, session, bcID)
		}
		extra := map[string]string{}
		if agentOps[op] {
			label := resolveAgent(explicitAgent, getenv)
			if label == "" && getClient != nil && isCursorClientName(getClient()) {
				label = cursorAgentLabel
			}
			if label != "" {
				extra["agent"] = label
			}
		}
		if cursorBindOps[op] && bcID != "" {
			extra["cursor_agent_id"] = bcID
		}
		body = injectJSONFields(body, extra)
		return invokeWithPID(ctx, d, session, scope, 0, op, body)
	}
}

func mcpStdioTools(call caller) []channel.Tool {
	tools := make([]channel.Tool, 0, len(toolSpecList)+1)
	for _, spec := range toolSpecList {
		tools = append(tools, spec.stdioTool(call))
	}
	return append(tools, reconnectAwait(agentAwait(call)))
}

func (t toolSpec) stdioTool(call caller) channel.Tool {
	schema := map[string]any{"type": "object", "properties": t.properties}
	if len(t.required) > 0 {
		schema["required"] = t.required
	}
	return channel.Tool{
		Name:        t.name,
		Description: t.description,
		InputSchema: schema,
		Handler: func(ctx context.Context, args json.RawMessage, _ func(string)) (string, bool) {
			reply, err := call(ctx, t.op, args)
			if err != nil {
				if reply.Error != "" {
					return reply.Error, true
				}
				return fallback(t.failure, err), true
			}
			var asked struct {
				Raw bool `json:"raw"`
			}
			if t.lines != nil && json.Unmarshal(args, &asked) == nil && !asked.Raw {
				text, err := t.lines(reply.Body)
				if err != nil {
					return err.Error(), true
				}
				return text, false
			}
			return string(reply.Body), false
		},
	}
}

func mcpStdioInstructions() string {
	return "cc-slack posts to Slack as <display name> (<agent>) through the shared local daemon and reads/watches Slack threads. " +
		"On Cursor Cloud Agents, prefer cursor-subscriptions (subscribe_slack_thread / subscribe_slack_channel) to wake on Slack thread replies; " +
		"DM status/steering cards posted with slack_dm_status deliver replies and button taps via Cloud Agent steering when configured. " +
		"Locally, run `cc-slack watch` to stream watched-thread events as NDJSON. " +
		"Read the `slack` skill for permission, posting, cards, and receive rules."
}
