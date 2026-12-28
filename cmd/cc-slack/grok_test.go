package main

import (
	"encoding/json"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const (
	claudeManifestPath = "../../plugin/.claude-plugin/plugin.json"
	grokManifestPath   = "../../plugin/.grok-plugin/plugin.json"
	claudeHooksPath    = "../../plugin/hooks/hooks.json"
	grokHooksPath      = "../../plugin/.grok-plugin/hooks.json"
)

// grokHandlerFields are the handler fields Grok Build reads; it records a load error for a Claude Code field such as async.
var grokHandlerFields = []string{"type", "command", "args", "url", "prompt", "model", "timeout", "failClosed", "onFailure", "env"}

type pluginHooks struct {
	Hooks map[string][]struct {
		Matcher string           `json:"matcher"`
		Hooks   []map[string]any `json:"hooks"`
	} `json:"hooks"`
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

func matcherFires(matcher, value string) bool {
	return matcher == "" || matcher == "*" || slices.Contains(strings.Split(matcher, "|"), value)
}

func TestGrokManifestIsClaudeManifestWithGrokHooks(t *testing.T) {
	var claude, grok map[string]any
	readJSON(t, claudeManifestPath, &claude)
	readJSON(t, grokManifestPath, &grok)
	if got := grok["hooks"]; got != "./.grok-plugin/hooks.json" {
		t.Fatalf("grok manifest hooks = %v, want ./.grok-plugin/hooks.json", got)
	}
	delete(grok, "hooks")
	if !reflect.DeepEqual(grok, claude) {
		t.Fatalf("grok manifest without hooks differs from the claude manifest:\ngrok:   %v\nclaude: %v", grok, claude)
	}
}

func TestGrokHooksUseOnlyFieldsGrokReads(t *testing.T) {
	var grok pluginHooks
	readJSON(t, grokHooksPath, &grok)
	for event, groups := range grok.Hooks {
		for _, group := range groups {
			for _, handler := range group.Hooks {
				for field := range handler {
					if !slices.Contains(grokHandlerFields, field) {
						t.Errorf("%s handler %v sets %q, which Grok Build reports as a hook load error", event, handler["command"], field)
					}
				}
			}
		}
	}
}

func TestGrokHooksRunEveryClaudeHookCommand(t *testing.T) {
	commands := func(path string) map[string][]string {
		var h pluginHooks
		readJSON(t, path, &h)
		out := map[string][]string{}
		for event, groups := range h.Hooks {
			for _, group := range groups {
				for _, handler := range group.Hooks {
					if cmd, _ := handler["command"].(string); !slices.Contains(out[event], cmd) {
						out[event] = append(out[event], cmd)
					}
				}
			}
		}
		return out
	}
	claude, grok := commands(claudeHooksPath), commands(grokHooksPath)
	if !maps.EqualFunc(claude, grok, slices.Equal) {
		t.Fatalf("grok hook commands = %v, want the claude ones %v", grok, claude)
	}
}

func TestSessionStartFiresOnceForEachHostSource(t *testing.T) {
	tests := []struct {
		name   string
		path   string
		source string
	}{
		{"claude startup", claudeHooksPath, "startup"},
		{"claude clear", claudeHooksPath, "clear"},
		{"claude compact", claudeHooksPath, "compact"},
		{"claude resume", claudeHooksPath, "resume"},
		{"grok new session", grokHooksPath, "new"},
		{"grok reopened session", grokHooksPath, "load"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var h pluginHooks
			readJSON(t, tt.path, &h)
			var fired []any
			for _, group := range h.Hooks["SessionStart"] {
				if matcherFires(group.Matcher, tt.source) {
					for _, handler := range group.Hooks {
						fired = append(fired, handler["command"])
					}
				}
			}
			want := []any{`"${CLAUDE_PLUGIN_ROOT}/bin/cc-slack" session-start`}
			if !reflect.DeepEqual(fired, want) {
				t.Fatalf("SessionStart source %q fires %v, want %v", tt.source, fired, want)
			}
		})
	}
}
