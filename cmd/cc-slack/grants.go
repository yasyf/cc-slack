package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

const (
	opGrants daemon.Op = "grants"

	grantLabel    = "slack-grant:"
	revokeLabel   = "slack-revoke:"
	boardLabel    = "board-answer"
	noStoreStderr = "open git repository"
	grantsTimeout = 10 * time.Second
)

var roomChannelPattern = regexp.MustCompile(`^[CG][A-Z0-9]{8,}$`)

type grantsResult struct {
	Answers []json.RawMessage `json:"answers"`
}

type grantAnswerMeta struct {
	ID           string   `json:"id"`
	UpdatedAt    string   `json:"updated_at"`
	Tags         []string `json:"tags"`
	SupersededBy any      `json:"superseded_by"`
}

type grantStoreEntry struct {
	loadMu  sync.Mutex
	stamp   string
	ids     []string
	answers []json.RawMessage
}

type grantCache struct {
	mu      sync.Mutex
	entries map[string]*grantStoreEntry
	run     func(ctx context.Context, repo, term string) ([]byte, error)
}

func newGrantCache() *grantCache {
	return &grantCache{
		entries: map[string]*grantStoreEntry{},
		run:     execCCNSearch,
	}
}

func (g *grantCache) entry(storeDir string) *grantStoreEntry {
	g.mu.Lock()
	defer g.mu.Unlock()
	e := g.entries[storeDir]
	if e == nil {
		e = &grantStoreEntry{}
		g.entries[storeDir] = e
	}
	return e
}

func (g *grantCache) answers(ctx context.Context, repo string) ([]json.RawMessage, error) {
	if repo == "" {
		return []json.RawMessage{}, nil
	}
	storeDir, ok := resolveStoreDir(repo)
	if !ok {
		return []json.RawMessage{}, nil
	}
	e := g.entry(storeDir)
	e.loadMu.Lock()
	defer e.loadMu.Unlock()
	if e.stamp != "" && storeStamp(storeDir, e.ids) == e.stamp {
		return slices.Clone(e.answers), nil
	}
	before := storeStamp(storeDir, nil)
	loaded, ids, err := g.load(ctx, repo)
	if err != nil {
		return nil, err
	}
	if storeStamp(storeDir, nil) == before {
		e.stamp = storeStamp(storeDir, ids)
		e.ids = ids
		e.answers = loaded
	} else {
		e.stamp = ""
		e.ids = nil
		e.answers = nil
	}
	return slices.Clone(loaded), nil
}

func (g *grantCache) load(ctx context.Context, repo string) ([]json.RawMessage, []string, error) {
	runCtx, cancel := context.WithTimeout(ctx, grantsTimeout)
	defer cancel()
	terms := []string{grantLabel, revokeLabel}
	outputs := make([][]byte, len(terms))
	errs := make([]error, len(terms))
	var wg sync.WaitGroup
	for i, term := range terms {
		wg.Add(1)
		go func() {
			defer wg.Done()
			outputs[i], errs[i] = g.run(runCtx, repo, term)
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, nil, err
		}
	}
	return mergeGrantAnswers(outputs)
}

func mergeGrantAnswers(outputs [][]byte) ([]json.RawMessage, []string, error) {
	type item struct {
		meta grantAnswerMeta
		raw  json.RawMessage
	}
	byID := map[string]item{}
	for _, rawList := range outputs {
		var rows []json.RawMessage
		if err := json.Unmarshal(rawList, &rows); err != nil {
			return nil, nil, fmt.Errorf("decode ccn answer search: %w", err)
		}
		for _, row := range rows {
			var meta grantAnswerMeta
			if err := json.Unmarshal(row, &meta); err != nil {
				return nil, nil, fmt.Errorf("decode ccn answer: %w", err)
			}
			if meta.ID == "" || isSuperseded(meta.SupersededBy) || !hasGrantTag(meta.Tags) {
				continue
			}
			byID[meta.ID] = item{meta: meta, raw: row}
		}
	}
	items := make([]item, 0, len(byID))
	for _, it := range byID {
		items = append(items, it)
	}
	slices.SortFunc(items, func(a, b item) int {
		if c := compareUpdatedAt(a.meta.UpdatedAt, b.meta.UpdatedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.meta.ID, b.meta.ID)
	})
	answers := make([]json.RawMessage, 0, len(items))
	ids := make([]string, 0, len(items))
	for _, it := range items {
		answers = append(answers, it.raw)
		ids = append(ids, it.meta.ID)
	}
	slices.Sort(ids)
	return answers, ids, nil
}

func isSuperseded(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	default:
		return true
	}
}

func compareUpdatedAt(a, b string) int {
	ta, errA := time.Parse(time.RFC3339Nano, a)
	tb, errB := time.Parse(time.RFC3339Nano, b)
	if errA == nil && errB == nil {
		return ta.Compare(tb)
	}
	return cmp.Compare(a, b)
}

func hasGrantTag(tags []string) bool {
	return slices.ContainsFunc(tags, func(tag string) bool {
		return strings.HasPrefix(tag, grantLabel) || strings.HasPrefix(tag, revokeLabel)
	})
}

func execCCNSearch(ctx context.Context, repo, term string) ([]byte, error) {
	//nolint:gosec // G204: fixed ccn binary and subcommand with repo path argument
	c := exec.CommandContext(ctx, "ccn", "answer", "search", term, "--json", "--limit", "0", "-R", repo)
	var stdout, stderr bytes.Buffer
	c.Stdout = &stdout
	c.Stderr = &stderr
	if err := c.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if strings.Contains(msg, noStoreStderr) {
			return []byte("[]"), nil
		}
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("ccn answer search %s: %s", term, msg)
	}
	return stdout.Bytes(), nil
}

func resolveStoreDir(repo string) (string, bool) {
	commonDir, ok := resolveGitCommonDir(repo)
	if !ok {
		return "", false
	}
	if storage := readCCNotesStorage(filepath.Join(commonDir, "config")); storage != "" {
		if !filepath.IsAbs(storage) {
			storage = filepath.Join(filepath.Dir(commonDir), storage)
		}
		if bound, found := resolveGitCommonDir(storage); found {
			commonDir = bound
		}
	}
	if realDir, err := filepath.EvalSymlinks(commonDir); err == nil {
		commonDir = realDir
	}
	return commonDir, true
}

func resolveGitCommonDir(start string) (string, bool) {
	dir := filepath.Clean(start)
	for {
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Stat(dotGit)
		if err == nil {
			gitDir, ok := parseGitDir(dir, dotGit, info)
			if !ok {
				return "", false
			}
			return followCommonDir(gitDir), true
		}
		if isBareGitDir(dir) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func parseGitDir(repoDir, dotGit string, info os.FileInfo) (string, bool) {
	if info.IsDir() {
		return dotGit, true
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return "", false
	}
	line := strings.TrimSpace(string(raw))
	target, ok := strings.CutPrefix(line, "gitdir:")
	if !ok {
		return "", false
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}
	if !filepath.IsAbs(target) {
		target = filepath.Join(repoDir, target)
	}
	return filepath.Clean(target), true
}

func followCommonDir(gitDir string) string {
	raw, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return gitDir
	}
	rel := strings.TrimSpace(string(raw))
	if rel == "" {
		return gitDir
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel)
	}
	return filepath.Clean(filepath.Join(gitDir, rel))
}

func isBareGitDir(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil {
		return false
	}
	_, err := os.Stat(filepath.Join(dir, "objects"))
	return err == nil
}

func readCCNotesStorage(configPath string) string {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return ""
	}
	inSection := false
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			section := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			inSection = strings.EqualFold(section, "cc-notes")
			continue
		}
		if !inSection {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(k), "storage") {
			continue
		}
		return expandHome(stripGitValue(v))
	}
	return ""
}

func stripGitValue(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "\"") {
		if end := strings.Index(s[1:], "\""); end >= 0 {
			return s[1 : end+1]
		}
	}
	if idx := strings.IndexAny(s, "#;"); idx >= 0 {
		s = s[:idx]
	}
	return strings.TrimSpace(s)
}

func expandHome(path string) string {
	rest, ok := strings.CutPrefix(path, "~/")
	if !ok {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, rest)
}

func storeStamp(storeDir string, ids []string) string {
	h := sha256.New()
	writeStat := func(label, path string) {
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte{0})
		info, err := os.Stat(path)
		if err != nil {
			_, _ = h.Write([]byte("missing\n"))
			return
		}
		_, _ = h.Write([]byte(strconv.FormatInt(info.Size(), 10)))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
		_, _ = h.Write([]byte{'\n'})
	}
	writeRef := func(label, path string) {
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte{0})
		data, err := os.ReadFile(path)
		if err != nil {
			_, _ = h.Write([]byte("missing\n"))
			return
		}
		_, _ = h.Write(bytes.TrimSpace(data))
		_, _ = h.Write([]byte{'\n'})
	}
	writeStat("packed-refs", filepath.Join(storeDir, "packed-refs"))
	writeStat("answers-dir", filepath.Join(storeDir, "refs", "cc-notes", "answers"))
	writeRef("source-live", filepath.Join(storeDir, "refs", "heads", "cc-notes-source-live-v2"))
	writeRef("source-head", filepath.Join(storeDir, "refs", "cc-notes-source-v2", "head"))
	managedDir := filepath.Join(storeDir, "cc-notes-managed")
	if entries, err := os.ReadDir(managedDir); err == nil {
		names := make([]string, 0, len(entries))
		for _, ent := range entries {
			name := ent.Name()
			if strings.HasSuffix(name, ".db") || strings.HasSuffix(name, ".db-wal") {
				names = append(names, name)
			}
		}
		slices.Sort(names)
		for _, name := range names {
			writeStat("managed/"+name, filepath.Join(managedDir, name))
		}
	}
	for _, id := range ids {
		writeRef("answer/"+id, filepath.Join(storeDir, "refs", "cc-notes", "answers", id))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func grantingChannels(answers []json.RawMessage) []string {
	metas := make([]grantAnswerMeta, 0, len(answers))
	candSet := map[string]bool{}
	for _, raw := range answers {
		var meta grantAnswerMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		metas = append(metas, meta)
		for _, tag := range meta.Tags {
			if ch, ok := strings.CutPrefix(tag, grantLabel); ok && roomChannelPattern.MatchString(ch) {
				candSet[ch] = true
			}
		}
	}
	candidates := make([]string, 0, len(candSet))
	for ch := range candSet {
		candidates = append(candidates, ch)
	}
	slices.Sort(candidates)
	out := make([]string, 0, len(candidates))
	for _, ch := range candidates {
		if topLevelGranted(metas, ch) {
			out = append(out, ch)
		}
	}
	return out
}

func topLevelGranted(metas []grantAnswerMeta, channel string) bool {
	grantExact := grantLabel + channel
	revokeExact := revokeLabel + channel
	grantSub := grantExact + "/"
	revokeSub := revokeExact + "/"
	decided := false
	grants := false
	for _, meta := range metas {
		hasSub := false
		hasGrant := false
		hasRevoke := false
		hasBoard := false
		for _, tag := range meta.Tags {
			switch {
			case strings.HasPrefix(tag, grantSub) || strings.HasPrefix(tag, revokeSub):
				hasSub = true
			case tag == revokeExact:
				hasRevoke = true
			case tag == grantExact:
				hasGrant = true
			case tag == boardLabel:
				hasBoard = true
			}
		}
		if hasSub {
			continue
		}
		if hasRevoke {
			decided, grants = true, false
		} else if hasGrant && !hasBoard {
			decided, grants = true, true
		}
	}
	return decided && grants
}

func (a *app) handleGrants(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	repo := cmp.Or(b.RepoRoot, hc.Scope)
	answers, err := a.grants.answers(hc.Ctx, repo)
	if err != nil {
		return fail(err.Error())
	}
	return ok(grantsResult{Answers: answers})
}

func grantsCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var repo string
	c := &cobra.Command{
		Use:    "grants",
		Hidden: true,
		Short:  "List live slack-grant and slack-revoke answers for a repo",
		Args:   cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opGrants, map[string]any{"repo_root": cmp.Or(repo, cwdOr(f.cwd))})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&repo, "repo", "", "git repository or worktree path (defaults to the current directory)")
	return c
}
