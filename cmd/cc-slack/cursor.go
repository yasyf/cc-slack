package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/yasyf/cc-interact/delivery"
)

const (
	agentLabelEnv            = "CC_SLACK_AGENT_LABEL"
	cursorAgentLabel         = "cursor"
	piAgentLabel             = "pi"
	cursorSessionEnv         = "CC_SLACK_SESSION_ID"
	cursorAgentSocketEnv     = "CURSOR_AGENT_SOCKET"
	defaultCursorAgentSocket = "/run/cursor/api.sock"
	cursorAPIBaseEnv         = "CURSOR_API_BASE_URL"
	defaultCursorAPIBase     = "https://api.cursor.com"
	cursorAuthEnv            = "CURSOR_API_KEY"
	cursorLeasesDir          = "cursor-leases"
	cursorSteerFile          = "cursor-steer.json"
	cursorLeaseTTL           = 7 * 24 * time.Hour
	cursorMetaTimeout        = 2 * time.Second
	cursorSteerTimeout       = 10 * time.Second
	cursorMetaMaxBytes       = 1024
)

var cursorEnvMarkers = []string{
	"CURSOR_AGENT",
	"CURSOR_AGENT_SOCKET",
	"CURSOR_CODE_REMOTE",
	"CURSOR_CONVERSATION_ID",
	"CURSOR_SESSION_ID",
	"CURSOR_PROJECT_DIR",
	"CURSOR_PLUGIN_ROOT",
	"CURSOR_TRACE_ID",
	"CURSOR_VERSION",
	"CURSOR_TRANSCRIPT_PATH",
}

var cursorAgentSocketPath = defaultCursorAgentSocket

func hasDefaultCursorAgentSocket() bool {
	if cursorAgentSocketPath == "" {
		return false
	}
	info, err := os.Stat(cursorAgentSocketPath)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

func inCursor(getenv func(string) string) bool {
	for _, name := range cursorEnvMarkers {
		if getenv(name) != "" {
			return true
		}
	}
	return hasDefaultCursorAgentSocket()
}

func isCursorClientName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	return lower == cursorAgentLabel ||
		strings.HasPrefix(lower, cursorAgentLabel+"-") ||
		strings.HasPrefix(lower, cursorAgentLabel+" ") ||
		strings.HasPrefix(lower, cursorAgentLabel+"_")
}

func inPi(getenv func(string) string) bool {
	return strings.TrimSpace(getenv(delivery.PiSessionEnv)) != "" || strings.TrimSpace(getenv("CAPT_HOOK_PROVIDER")) == piAgentLabel
}

func defaultAgentLabel(getenv func(string) string) string {
	if label := strings.TrimSpace(getenv(agentLabelEnv)); label != "" {
		return label
	}
	if inCursor(getenv) {
		return cursorAgentLabel
	}
	if inPi(getenv) {
		return piAgentLabel
	}
	return ""
}

func resolveAgent(explicit string, getenv func(string) string) string {
	if explicit != "" {
		return explicit
	}
	return defaultAgentLabel(getenv)
}

func cursorAgentSocket(getenv func(string) string) string {
	if sock := strings.TrimSpace(getenv(cursorAgentSocketEnv)); sock != "" {
		return sock
	}
	if hasDefaultCursorAgentSocket() {
		return cursorAgentSocketPath
	}
	return ""
}

func readCloudAgentID(ctx context.Context, socketPath string) (string, error) {
	if socketPath == "" {
		return "", nil
	}
	ctx, cancel := context.WithTimeout(ctx, cursorMetaTimeout)
	defer cancel()
	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", socketPath)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://localhost/v1/meta-data/agent/id", http.NoBody)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("cursor agent socket returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, cursorMetaMaxBytes))
	if err != nil {
		return "", err
	}
	id := parseCloudAgentID(raw)
	if id == "" || strings.ContainsAny(id, " \t\r\n/") {
		return "", fmt.Errorf("invalid cursor agent id %q", id)
	}
	return id, nil
}

func parseCloudAgentID(raw []byte) string {
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "{") {
		var body struct {
			ID      string `json:"id"`
			AgentID string `json:"agent_id"`
			BCID    string `json:"bc_id"`
		}
		if json.Unmarshal([]byte(trimmed), &body) == nil {
			return strings.TrimSpace(cmp.Or(body.ID, body.AgentID, body.BCID))
		}
	}
	return trimmed
}

type sessionLease struct {
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd"`
	BCID      string `json:"bc_id,omitempty"`
	UpdatedAt int64  `json:"updated_at"`
}

func cleanWorkspacePath(cwd string) string {
	if cwd == "" {
		return ""
	}
	abs, err := filepath.Abs(cwd)
	if err != nil {
		return filepath.Clean(cwd)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	return abs
}

func workspaceHash(cwd string) string {
	sum := sha256.Sum256([]byte(cleanWorkspacePath(cwd)))
	return hex.EncodeToString(sum[:8])
}

func workspaceSessionID(cwd string) string {
	return "cursor-ws-" + workspaceHash(cwd)
}

func sessionLeasePath(cwd string) string {
	return filepath.Join(appPaths().StateDir(), cursorLeasesDir, workspaceHash(cwd)+".json")
}

func saveSessionLease(cwd, sessionID, bcID string) error {
	if cwd == "" || sessionID == "" {
		return nil
	}
	path := sessionLeasePath(cwd)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(sessionLease{
		SessionID: sessionID,
		Cwd:       cleanWorkspacePath(cwd),
		BCID:      bcID,
		UpdatedAt: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func loadSessionLease(cwd string) (sessionLease, bool) {
	if cwd == "" {
		return sessionLease{}, false
	}
	path := sessionLeasePath(cwd)
	raw, err := os.ReadFile(path) //nolint:gosec // G304: cc-slack's own lease path under stateDir.
	if err != nil {
		return sessionLease{}, false
	}
	var lease sessionLease
	if json.Unmarshal(raw, &lease) != nil || lease.SessionID == "" {
		return sessionLease{}, false
	}
	if lease.UpdatedAt > 0 && time.Since(time.Unix(lease.UpdatedAt, 0)) > cursorLeaseTTL {
		return sessionLease{}, false
	}
	return lease, true
}

func resolveCursorSession(ctx context.Context, explicit, cwd string, getenv func(string) string, workspaceFallback bool) (sessionID, bcID string) {
	if sock := cursorAgentSocket(getenv); sock != "" {
		if id, err := readCloudAgentID(ctx, sock); err == nil {
			bcID = id
		}
	}
	if explicit != "" {
		return explicit, bcID
	}
	for _, key := range []string{"CLAUDE_CODE_SESSION_ID", delivery.PiSessionEnv, cursorSessionEnv, "CURSOR_CONVERSATION_ID", "CURSOR_SESSION_ID"} {
		if s := strings.TrimSpace(getenv(key)); s != "" {
			return s, bcID
		}
	}
	if lease, ok := loadSessionLease(cwd); ok {
		return lease.SessionID, cmp.Or(bcID, lease.BCID)
	}
	if bcID != "" {
		return bcID, bcID
	}
	if workspaceFallback && cwd != "" {
		return workspaceSessionID(cwd), bcID
	}
	return "", bcID
}

func injectJSONFields(body json.RawMessage, fields map[string]string) json.RawMessage {
	if len(fields) == 0 {
		return body
	}
	obj := map[string]any{}
	if len(body) > 0 && json.Unmarshal(body, &obj) != nil {
		return body
	}
	changed := false
	for k, v := range fields {
		if v == "" {
			continue
		}
		if existing, ok := obj[k].(string); ok && existing != "" {
			continue
		}
		obj[k] = v
		changed = true
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return body
	}
	return out
}

type steerBinding struct {
	SubjectID string `json:"subject_id"`
	SessionID string `json:"session_id,omitempty"`
	BCID      string `json:"bc_id"`
	UpdatedAt int64  `json:"updated_at"`
}

type steerPrompt struct {
	Text string `json:"text"`
}

type steerRequest struct {
	Prompt   steerPrompt `json:"prompt"`
	Delivery string      `json:"delivery"`
}

type cursorSteerStore struct {
	mu       sync.RWMutex
	path     string
	bindings map[string]steerBinding
	apiBase  string
	apiKey   string
	http     *http.Client
	now      func() time.Time
	getenv   func(string) string
	log      *log.Logger
}

func newCursorSteerStore(path string) *cursorSteerStore {
	return &cursorSteerStore{
		path:     path,
		bindings: map[string]steerBinding{},
		http:     &http.Client{Timeout: cursorSteerTimeout},
		now:      time.Now,
		getenv:   os.Getenv,
		log:      log.New(os.Stderr, "["+binaryName+" cursor-steer] ", log.LstdFlags),
	}
}

func cursorSteerPath() string { return filepath.Join(appPaths().StateDir(), cursorSteerFile) }

func (s *cursorSteerStore) configure(cfg cursorConfig) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apiBase = strings.TrimSpace(cfg.APIBase)
	s.apiKey = strings.TrimSpace(cfg.APIKey)
}

func (s *cursorSteerStore) load() error {
	if s == nil || s.path == "" {
		return nil
	}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load cursor steer bindings %s: %w", s.path, err)
	}
	var loaded map[string]steerBinding
	if err := json.Unmarshal(raw, &loaded); err != nil {
		return fmt.Errorf("decode cursor steer bindings %s: %w", s.path, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if loaded != nil {
		s.bindings = loaded
	}
	return nil
}

func (s *cursorSteerStore) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	raw, err := json.Marshal(s.bindings)
	if err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", s.path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

func (s *cursorSteerStore) bind(subjectID, sessionID, bcID string) {
	if s == nil || subjectID == "" || bcID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	prev, ok := s.bindings[subjectID]
	if ok && prev.BCID == bcID && prev.SessionID == sessionID {
		return
	}
	s.bindings[subjectID] = steerBinding{
		SubjectID: subjectID,
		SessionID: sessionID,
		BCID:      bcID,
		UpdatedAt: s.now().Unix(),
	}
	if err := s.saveLocked(); err != nil && s.log != nil {
		s.log.Printf("save cursor steer binding for %s (%s): %v", subjectID, bcID, err)
	}
}

func (s *cursorSteerStore) binding(subjectID string) (steerBinding, bool) {
	if s == nil || subjectID == "" {
		return steerBinding{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bindings[subjectID]
	return b, ok && b.BCID != ""
}

func (s *cursorSteerStore) endpoint() (base, token string) {
	s.mu.RLock()
	cfgBase, cfgKey := s.apiBase, s.apiKey
	getenv := s.getenv
	s.mu.RUnlock()
	if getenv == nil {
		getenv = os.Getenv
	}
	base = cmp.Or(strings.TrimSpace(getenv(cursorAPIBaseEnv)), cfgBase, defaultCursorAPIBase)
	token = cmp.Or(strings.TrimSpace(getenv(cursorAuthEnv)), cfgKey)
	return strings.TrimRight(base, "/"), token
}

func (s *cursorSteerStore) deliver(ctx context.Context, subjectID string, d slackDelivery) error {
	b, ok := s.binding(subjectID)
	if !ok {
		return nil
	}
	base, token := s.endpoint()
	if token == "" && base == defaultCursorAPIBase {
		if s.log != nil {
			s.log.Printf("skip cloud steer for %s (%s): %s is unset", subjectID, b.BCID, cursorAuthEnv)
		}
		return nil
	}
	text := formatSteerPrompt(d)
	if text == "" {
		return nil
	}
	body, err := json.Marshal(steerRequest{
		Prompt:   steerPrompt{Text: text},
		Delivery: "steer",
	})
	if err != nil {
		return err
	}
	endpoint := base + "/v1/agents/" + url.PathEscape(b.BCID) + "/runs"
	reqCtx, cancel := context.WithTimeout(ctx, cursorSteerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := s.http
	if client == nil {
		client = &http.Client{Timeout: cursorSteerTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("cursor cloud steer %s: %w", b.BCID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("cursor cloud steer %s: HTTP %d: %s", b.BCID, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func formatSteerPrompt(d slackDelivery) string {
	var parts []string
	if line := strings.TrimSpace(d.line); line != "" {
		parts = append(parts, line)
	}
	if d.payload != nil {
		raw := d.payload(d.base)
		switch d.base {
		case eventAction:
			var act actionPayload
			if json.Unmarshal(raw, &act) == nil {
				parts = append(parts, fmt.Sprintf("Slack steering card action: label=%q id=%q channel=%s thread_ts=%s permalink=%s", act.Label, act.ID, act.ChannelID, act.ThreadTS, act.Permalink))
			}
		case eventMessage:
			var msg messagePayload
			if json.Unmarshal(raw, &msg) == nil {
				parts = append(parts, fmt.Sprintf("Slack DM message from %s (%s/%s): %s", cmp.Or(msg.UserName, msg.User), msg.ChannelID, msg.ThreadTS, msg.Text))
			}
		}
	}
	return strings.Join(parts, "\n")
}
