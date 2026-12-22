package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yasyf/cc-interact/daemon"
	"github.com/yasyf/cc-interact/delivery"
	"github.com/yasyf/cc-interact/toolserver"
)

func toolServerConfig() *daemon.ToolServerConfig {
	return &daemon.ToolServerConfig{
		Name:         binaryName,
		Description:  "Post to Slack, read and watch Slack threads, and manage channels through the local cc-slack daemon.",
		Instructions: mcpStdioInstructions(),
		Tools: func(s *daemon.Server) []toolserver.Tool {
			return mcpStdioTools(toolServerCaller(s))
		},
	}
}

func toolServerCaller(s *daemon.Server) caller {
	var (
		initMu  sync.Mutex
		started = map[string]bool{}
	)
	ensureSession := func(ctx context.Context, callCtx toolserver.ToolCallContext, pid int) {
		initMu.Lock()
		defer initMu.Unlock()
		if started[callCtx.SessionID] {
			return
		}
		reply := s.Dispatch(ctx, daemon.Envelope{
			Op:        opSessionStart,
			Session:   callCtx.SessionID,
			ClaudePID: pid,
			Scope:     callCtx.CWD,
		})
		if reply.OK {
			started[callCtx.SessionID] = true
		}
	}
	return func(ctx context.Context, op daemon.Op, body json.RawMessage) (daemon.Reply, error) {
		callCtx, ok := toolserver.CallContextFrom(ctx)
		if !ok {
			return daemon.Reply{}, errors.New("tool call missing call context")
		}
		pid := toolServerPID(callCtx)
		if op != opSessionStart {
			ensureSession(ctx, callCtx, pid)
		}
		var err error
		if body, err = resolveToolPaths(op, body, callCtx); err != nil {
			return daemon.Reply{}, err
		}
		if agentOps[op] {
			if label := toolServerAgentLabel(callCtx); label != "" {
				body = injectJSONFields(body, map[string]string{"agent": label})
			}
		}
		ctx, cancel := tapCallContext(ctx, op, body)
		defer cancel()
		if slices.Contains(attachmentWrites, op) {
			staged, cleanup, stageErr := stageWithin(ctx, body)
			if stageErr != nil {
				return daemon.Reply{}, stageErr
			}
			defer cleanup()
			body = staged
		}
		if slices.Contains(threadPostOps, op) {
			if body, _, err = keyedBodies(body, time.Now()); err != nil {
				return daemon.Reply{}, err
			}
		}
		reply := s.Dispatch(ctx, daemon.Envelope{
			Op:        op,
			Session:   callCtx.SessionID,
			ClaudePID: pid,
			Scope:     callCtx.CWD,
			Body:      body,
		})
		if !reply.OK {
			return reply, errors.New(reply.Error)
		}
		afterPost(ctx, origin{env: toolServerEnv(callCtx), dir: callCtx.CWD}, callCtx.SessionID, op, body, reply.Body)
		return reply, nil
	}
}

func toolServerPID(callCtx toolserver.ToolCallContext) int {
	if callCtx.ClientPID != nil && *callCtx.ClientPID > 0 {
		return *callCtx.ClientPID
	}
	if entry, found, err := delivery.LookupSession(callCtx.Env[delivery.AgentCoreSessionsDirEnv], callCtx.SessionID); err == nil && found && entry.Alive() {
		return entry.PID
	}
	return 0
}

func toolServerEnv(callCtx toolserver.ToolCallContext) []string {
	env := os.Environ()
	for k, v := range callCtx.Env {
		env = append(env, k+"="+v)
	}
	return env
}

func toolServerAgentLabel(callCtx toolserver.ToolCallContext) string {
	if label := strings.TrimSpace(callCtx.Env[agentLabelEnv]); label != "" {
		return label
	}
	switch callCtx.Harness {
	case "pi":
		return "pi"
	case "codex":
		return "codex"
	case "cursor-ide", "cursor-cloud", "cursor-cli":
		return cursorAgentLabel
	default:
		return ""
	}
}

func resolveToolPaths(op daemon.Op, body json.RawMessage, callCtx toolserver.ToolCallContext) (json.RawMessage, error) {
	if op == opFile {
		return resolveFileOut(body, callCtx)
	}
	if slices.Contains(attachmentWrites, op) {
		return resolveAttachmentPaths(body, callCtx)
	}
	return body, nil
}

func resolveFileOut(body json.RawMessage, callCtx toolserver.ToolCallContext) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	raw, ok := fields["out"]
	if !ok {
		return body, nil
	}
	var out string
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("out: %w", err)
	}
	if out == "" {
		return body, nil
	}
	var err error
	if fields["out"], err = json.Marshal(callCtx.ResolvePath(out)); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

func resolveAttachmentPaths(body json.RawMessage, callCtx toolserver.ToolCallContext) (json.RawMessage, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	raw, ok := fields["files"]
	if !ok {
		return body, nil
	}
	var paths []string
	if err := json.Unmarshal(raw, &paths); err != nil {
		return nil, fmt.Errorf("files: %w", err)
	}
	if len(paths) == 0 {
		return body, nil
	}
	for i, p := range paths {
		if p != "" {
			paths[i] = callCtx.ResolvePath(p)
		}
	}
	var err error
	if fields["files"], err = json.Marshal(paths); err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}
