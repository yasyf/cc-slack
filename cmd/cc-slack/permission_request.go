package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

const (
	opPermissionRequest daemon.Op = "permission-request"

	piPermissionPrefix        = "pi-perm:"
	permissionAllowLabel      = "Allow"
	permissionDenyLabel       = "Deny"
	defaultPermissionTimeout  = 290 * time.Second
	permissionWithdrawTimeout = 5 * time.Second
	permissionBodyMaxRunes    = 2400
)

type permissionRequestBody struct {
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input,omitempty"`
	ToolUseID      string          `json:"tool_use_id,omitempty"`
	PromptMessage  string          `json:"prompt_message,omitempty"`
	Agent          string          `json:"agent,omitempty"`
	TimeoutSeconds int             `json:"timeout_seconds,omitempty"`
}

type permissionDecision struct {
	Action string `json:"action"`
	Reason string `json:"reason,omitempty"`
	CardTS string `json:"card_ts,omitempty"`
	Waits  string `json:"waits,omitempty"`
}

type permissionHookInput struct {
	SessionID      string          `json:"session_id"`
	ConversationID string          `json:"conversation_id"`
	Cwd            string          `json:"cwd"`
	WorkspaceRoots []string        `json:"workspace_roots"`
	ToolName       string          `json:"tool_name"`
	ToolInput      json.RawMessage `json:"tool_input"`
	ToolUseID      string          `json:"tool_use_id"`
	ToolCallID     string          `json:"tool_call_id"`
	PromptMessage  string          `json:"prompt_message"`
	TimeoutSeconds int             `json:"timeout_seconds"`
}

func (in permissionHookInput) session() string {
	return cmp.Or(in.SessionID, in.ConversationID)
}

func (in permissionHookInput) dir() string {
	if in.Cwd != "" {
		return in.Cwd
	}
	if len(in.WorkspaceRoots) > 0 {
		return in.WorkspaceRoots[0]
	}
	return ""
}

func isPiPermissionAsk(waits string) bool {
	return strings.HasPrefix(waits, piPermissionPrefix)
}

func newPermissionWaitsID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return piPermissionPrefix + hex.EncodeToString(buf[:])
}

func (p *poller) watchPermission(waitsID string) (<-chan waitsAnswer, func()) {
	ch := make(chan waitsAnswer, 1)
	p.mu.Lock()
	if p.permWaiters == nil {
		p.permWaiters = map[string]chan waitsAnswer{}
	}
	p.permWaiters[waitsID] = ch
	p.mu.Unlock()
	return ch, func() {
		p.mu.Lock()
		if p.permWaiters[waitsID] == ch {
			delete(p.permWaiters, waitsID)
		}
		p.mu.Unlock()
	}
}

func (p *poller) takePermissionWaiter(waitsID string) (chan waitsAnswer, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch, ok := p.permWaiters[waitsID]
	if ok {
		delete(p.permWaiters, waitsID)
	}
	return ch, ok
}

func permissionCardTitle(toolName string, rawInput json.RawMessage) string {
	var fields map[string]any
	if len(rawInput) > 0 && json.Unmarshal(rawInput, &fields) == nil {
		for _, key := range []string{"file_path", "path", "target_file"} {
			if target, ok := fields[key].(string); ok && strings.TrimSpace(target) != "" {
				return clipRunes(fmt.Sprintf("Allow %s on %s?", toolName, filepath.Base(strings.TrimSpace(target))), cardMaxTitleLen)
			}
		}
	}
	return clipRunes(fmt.Sprintf("Allow %s?", toolName), cardMaxTitleLen)
}

func permissionCardBody(toolName string, rawInput json.RawMessage, promptMessage string) string {
	var parts []string
	if msg := strings.TrimSpace(promptMessage); msg != "" {
		parts = append(parts, msg)
	}
	trimmed := bytes.TrimSpace(rawInput)
	var fields map[string]any
	if len(trimmed) > 0 && json.Unmarshal(trimmed, &fields) == nil && len(fields) > 0 {
		if command, ok := fields["command"].(string); ok && strings.TrimSpace(command) != "" {
			if desc, ok := fields["description"].(string); ok && strings.TrimSpace(desc) != "" {
				parts = append(parts, strings.TrimSpace(desc))
			}
			safe := strings.ReplaceAll(strings.TrimSpace(command), "```", "` ` `")
			parts = append(parts, "```\n"+safe+"\n```")
			return clipRunes(strings.Join(parts, "\n\n"), permissionBodyMaxRunes)
		}
		for _, key := range []string{"file_path", "path", "target_file"} {
			if target, ok := fields[key].(string); ok && strings.TrimSpace(target) != "" {
				parts = append(parts, "`"+strings.TrimSpace(target)+"`")
				break
			}
		}
		var pretty bytes.Buffer
		if json.Indent(&pretty, trimmed, "", "  ") == nil {
			safe := strings.ReplaceAll(pretty.String(), "```", "` ` `")
			parts = append(parts, "```\n"+safe+"\n```")
		}
	} else if len(trimmed) > 0 && string(trimmed) != "{}" && string(trimmed) != "null" {
		safe := strings.ReplaceAll(string(trimmed), "```", "` ` `")
		parts = append(parts, "```\n"+safe+"\n```")
	}
	if len(parts) == 0 {
		return fmt.Sprintf("Tool: `%s`", toolName)
	}
	return clipRunes(strings.Join(parts, "\n\n"), permissionBodyMaxRunes)
}

func permissionDecisionFromAnswer(ans waitsAnswer, cardTS, waitsID string) permissionDecision {
	if ans.withdrawn {
		return permissionDecision{Action: "fallthrough", CardTS: cardTS, Waits: waitsID}
	}
	if !ans.other && ans.tap.Label == permissionAllowLabel {
		return permissionDecision{Action: "allow", CardTS: cardTS, Waits: waitsID}
	}
	if ans.other && strings.TrimSpace(ans.tap.Label) != "" {
		return permissionDecision{Action: "block", Reason: "Denied by operator in Slack: " + strings.TrimSpace(ans.tap.Label), CardTS: cardTS, Waits: waitsID}
	}
	return permissionDecision{Action: "block", Reason: "Denied by operator in Slack", CardTS: cardTS, Waits: waitsID}
}

func (a *app) handlePermissionRequest(hc daemon.HandlerCtx) daemon.Reply {
	var b permissionRequestBody
	if len(hc.Env.Body) > 0 {
		if err := json.Unmarshal(hc.Env.Body, &b); err != nil {
			return fail(fmt.Sprintf("bad %s body: %v", hc.Env.Op, err))
		}
	}
	if strings.TrimSpace(b.ToolName) == "" {
		return fail("permission-request needs tool_name")
	}
	id, err := operatorIdentity(hc.Ctx, hc.DB, "")
	if errors.Is(err, errNoIdentity) {
		return ok(permissionDecision{Action: "fallthrough"})
	}
	if err != nil {
		return fail(fallback(actionWrite, err))
	}

	waitsID := newPermissionWaitsID()
	card := statusCard{
		Status:      "needs_you",
		Title:       permissionCardTitle(b.ToolName, b.ToolInput),
		Body:        permissionCardBody(b.ToolName, b.ToolInput, b.PromptMessage),
		Options:     []string{permissionAllowLabel, permissionDenyLabel},
		Recommended: permissionAllowLabel,
		Waits:       waitsID,
	}

	ch, cleanup := a.poller.watchPermission(waitsID)
	defer cleanup()

	postHC := hc
	postHC.Ctx = withPostWarnings(hc.Ctx)
	reply := a.postDMStatus(postHC, id, opBody{
		Card:  &card,
		Agent: cmp.Or(b.Agent, piAgentLabel),
	})
	if !reply.OK {
		return ok(permissionDecision{Action: "fallthrough"})
	}
	var posted struct {
		ChannelID string `json:"channel_id"`
		ThreadTS  string `json:"thread_ts"`
		TS        string `json:"ts"`
	}
	_ = json.Unmarshal(reply.Body, &posted)

	waitCtx := hc.Ctx
	if b.TimeoutSeconds > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(hc.Ctx, time.Duration(b.TimeoutSeconds)*time.Second)
		defer cancel()
	}

	select {
	case ans := <-ch:
		return ok(permissionDecisionFromAnswer(ans, posted.TS, waitsID))
	case <-waitCtx.Done():
		select {
		case ans := <-ch:
			return ok(permissionDecisionFromAnswer(ans, posted.TS, waitsID))
		default:
		}
		if posted.TS != "" {
			withdrawCtx, withdrawCancel := context.WithTimeout(context.WithoutCancel(hc.Ctx), permissionWithdrawTimeout)
			defer withdrawCancel()
			res, _ := a.poller.answerWaits(withdrawCtx, id, waitsAnswer{
				card: cardRef{
					channel: cmp.Or(posted.ChannelID, id.DMChannelID),
					thread:  cmp.Or(posted.ThreadTS, posted.TS),
					ts:      posted.TS,
				},
				tap: askTap{
					ID:       waitsID,
					Label:    "Timed out waiting for permission",
					Question: card.Title,
					Options:  card.Options,
					Waits:    true,
				},
				at:        a.now(),
				withdrawn: true,
			})
			if res.Already {
				select {
				case ans := <-ch:
					return ok(permissionDecisionFromAnswer(ans, posted.TS, waitsID))
				case <-withdrawCtx.Done():
				}
			}
		}
		return ok(permissionDecision{Action: "fallthrough", CardTS: posted.TS, Waits: waitsID})
	}
}

func permissionRequestCmd(d cmd.Deps) *cobra.Command {
	return &cobra.Command{
		Use:    "permission-request",
		Hidden: true,
		Short:  "PermissionRequest hook: ask the operator in Slack and return the decision",
		Args:   cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			raw, err := io.ReadAll(c.InOrStdin())
			if err != nil {
				return err
			}
			var in permissionHookInput
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &in); err != nil {
					return fmt.Errorf("permission-request hook input: %w", err)
				}
			}
			timeout := defaultPermissionTimeout
			if in.TimeoutSeconds > 0 {
				timeout = time.Duration(in.TimeoutSeconds) * time.Second
			}
			ctx, cancel := context.WithTimeout(c.Context(), timeout+permissionWithdrawTimeout)
			defer cancel()
			dir := cwdOr(in.dir())
			session, _ := resolveCursorSession(ctx, in.session(), dir, os.Getenv, false)
			body := permissionRequestBody{
				ToolName:       in.ToolName,
				ToolInput:      in.ToolInput,
				ToolUseID:      cmp.Or(in.ToolUseID, in.ToolCallID),
				PromptMessage:  in.PromptMessage,
				Agent:          resolveAgent("", os.Getenv),
				TimeoutSeconds: int(timeout.Seconds()),
			}
			reply, err := invoke(ctx, d, session, dir, opPermissionRequest, mustJSON(body))
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(c.OutOrStdout(), string(reply.Body))
			return err
		},
	}
}
