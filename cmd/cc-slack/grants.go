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
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

const (
	opGrants  daemon.Op = "grants"
	opAnswers daemon.Op = "answers"

	grantLabel        = "slack-grant:"
	revokeLabel       = "slack-revoke:"
	boardLabel        = "board-answer"
	ownerLabel        = "from:owner"
	noStoreStderr     = "open git repository"
	grantsTimeout     = 10 * time.Second
	answerWatchPeriod = 2 * time.Second
	bootWarmBudget    = 5 * time.Second
)

var roomChannelPattern = regexp.MustCompile(`^[CG][A-Z0-9]{8,}$`)

type grantsResult struct {
	Answers []json.RawMessage `json:"answers"`
}

type answerMeta struct {
	ID           string   `json:"id"`
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	UpdatedAt    string   `json:"updated_at"`
	Tags         []string `json:"tags"`
	SupersededBy any      `json:"superseded_by"`
}

type indexedAnswer struct {
	meta   answerMeta
	folded string
	raw    json.RawMessage
}

type answerSnapshot struct {
	all         []indexedAnswer
	grants      []json.RawMessage
	byTag       map[string][]json.RawMessage
	bySlackID   map[string][]int
	byOwnerName map[string][]int
}

type answerStoreEntry struct {
	loadMu   sync.Mutex
	stamp    string
	snapshot answerSnapshot
}

type answerCache struct {
	mu      sync.Mutex
	entries map[string]*answerStoreEntry
	run     func(ctx context.Context, repo string) ([]byte, error)
	period  time.Duration
}

func newAnswerCache() *answerCache {
	return &answerCache{
		entries: map[string]*answerStoreEntry{},
		run:     execCCNList,
		period:  answerWatchPeriod,
	}
}

func (a *answerCache) entry(storeDir string) *answerStoreEntry {
	a.mu.Lock()
	defer a.mu.Unlock()
	e := a.entries[storeDir]
	if e == nil {
		e = &answerStoreEntry{}
		a.entries[storeDir] = e
	}
	return e
}

func (a *answerCache) snapshot(ctx context.Context, repo string) (answerSnapshot, bool, error) {
	if repo == "" {
		return answerSnapshot{}, false, nil
	}
	storeDir, ok := resolveStoreDir(repo)
	if !ok {
		return answerSnapshot{}, false, nil
	}
	e := a.entry(storeDir)
	e.loadMu.Lock()
	defer e.loadMu.Unlock()
	if e.stamp != "" && storeStamp(storeDir) == e.stamp {
		return e.snapshot, true, nil
	}
	before := storeStamp(storeDir)
	snap, err := a.load(ctx, storeDir)
	if err != nil {
		return answerSnapshot{}, false, err
	}
	if storeStamp(storeDir) == before {
		e.stamp = before
		e.snapshot = snap
	} else {
		e.stamp = ""
		e.snapshot = answerSnapshot{}
	}
	return snap, true, nil
}

func (a *answerCache) grants(ctx context.Context, repo string) ([]json.RawMessage, error) {
	snap, ok, err := a.snapshot(ctx, repo)
	if err != nil || !ok {
		return []json.RawMessage{}, err
	}
	return cloneOrEmpty(snap.grants), nil
}

func (a *answerCache) forTag(ctx context.Context, repo, tag string) ([]json.RawMessage, error) {
	if tag == "" {
		return []json.RawMessage{}, nil
	}
	snap, ok, err := a.snapshot(ctx, repo)
	if err != nil || !ok {
		return []json.RawMessage{}, err
	}
	return cloneOrEmpty(snap.byTag[tag]), nil
}

func (a *answerCache) forChannel(ctx context.Context, repo, channel string, names ...string) ([]json.RawMessage, error) {
	if channel == "" {
		return []json.RawMessage{}, nil
	}
	snap, ok, err := a.snapshot(ctx, repo)
	if err != nil || !ok {
		return []json.RawMessage{}, err
	}
	if isSlackID(channel) {
		return snap.forSlackID(channel, names), nil
	}
	grantTag := grantLabel + channel
	out := []json.RawMessage{}
	for _, item := range snap.all {
		if slices.Contains(item.meta.Tags, grantTag) || holdsText(item.folded, channel) {
			out = append(out, item.raw)
		}
	}
	return out, nil
}

func (s answerSnapshot) forSlackID(channel string, names []string) []json.RawMessage {
	base := s.bySlackID[channel]
	var extra []int
	for _, name := range names {
		key := strings.ToLower(strings.TrimPrefix(name, "#"))
		if key == "" {
			continue
		}
		extra = append(extra, s.byOwnerName[key]...)
	}
	if len(extra) == 0 {
		return s.rawsFor(base)
	}
	merged := make([]int, 0, len(base)+len(extra))
	merged = append(merged, base...)
	merged = append(merged, extra...)
	slices.Sort(merged)
	return s.rawsFor(slices.Compact(merged))
}

func (s answerSnapshot) rawsFor(indices []int) []json.RawMessage {
	if len(indices) == 0 {
		return []json.RawMessage{}
	}
	out := make([]json.RawMessage, len(indices))
	for i, idx := range indices {
		out[i] = s.all[idx].raw
	}
	return out
}

func (a *answerCache) watch(ctx context.Context) {
	ticker := time.NewTicker(a.period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.refreshStale(ctx)
		}
	}
}

func (a *answerCache) refreshStale(ctx context.Context) {
	a.mu.Lock()
	stores := make([]string, 0, len(a.entries))
	entries := make([]*answerStoreEntry, 0, len(a.entries))
	for dir, e := range a.entries {
		stores = append(stores, dir)
		entries = append(entries, e)
	}
	a.mu.Unlock()
	for i, storeDir := range stores {
		if ctx.Err() != nil {
			return
		}
		a.refreshOne(ctx, storeDir, entries[i])
	}
}

func (a *answerCache) refreshOne(ctx context.Context, storeDir string, e *answerStoreEntry) {
	if !e.loadMu.TryLock() {
		return
	}
	defer e.loadMu.Unlock()
	if e.stamp != "" && storeStamp(storeDir) == e.stamp {
		return
	}
	before := storeStamp(storeDir)
	snap, err := a.load(ctx, storeDir)
	if err != nil {
		return
	}
	if storeStamp(storeDir) != before {
		e.stamp = ""
		e.snapshot = answerSnapshot{}
		return
	}
	e.stamp = before
	e.snapshot = snap
}

func (a *answerCache) load(ctx context.Context, storeDir string) (answerSnapshot, error) {
	runCtx, cancel := context.WithTimeout(ctx, grantsTimeout)
	defer cancel()
	rawList, err := a.run(runCtx, storeDir)
	if err != nil {
		return answerSnapshot{}, err
	}
	return indexAnswers(rawList)
}

func indexAnswers(rawList []byte) (answerSnapshot, error) {
	type item struct {
		meta answerMeta
		raw  json.RawMessage
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(rawList, &rows); err != nil {
		return answerSnapshot{}, fmt.Errorf("decode ccn answer list: %w", err)
	}
	byID := make(map[string]item, len(rows))
	for _, row := range rows {
		var meta answerMeta
		if err := json.Unmarshal(row, &meta); err != nil {
			return answerSnapshot{}, fmt.Errorf("decode ccn answer: %w", err)
		}
		if meta.ID == "" || isSuperseded(meta.SupersededBy) {
			continue
		}
		byID[meta.ID] = item{meta: meta, raw: row}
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
	snap := answerSnapshot{
		all:         make([]indexedAnswer, 0, len(items)),
		grants:      []json.RawMessage{},
		byTag:       map[string][]json.RawMessage{},
		bySlackID:   map[string][]int{},
		byOwnerName: map[string][]int{},
	}
	for idx, it := range items {
		snap.indexItem(idx, it.meta, it.raw)
	}
	return snap, nil
}

func (s *answerSnapshot) indexItem(idx int, meta answerMeta, raw json.RawMessage) {
	folded := foldWhitespace(meta.Title + "\n" + meta.Body)
	s.all = append(s.all, indexedAnswer{meta: meta, folded: folded, raw: raw})
	if hasGrantTag(meta.Tags) {
		s.grants = append(s.grants, raw)
	}
	seenTags := map[string]struct{}{}
	seenIDs := map[string]struct{}{}
	isOwner := false
	for _, tag := range meta.Tags {
		if _, dup := seenTags[tag]; !dup {
			seenTags[tag] = struct{}{}
			s.byTag[tag] = append(s.byTag[tag], raw)
		}
		if tag == ownerLabel {
			isOwner = true
		}
		if ch, ok := strings.CutPrefix(tag, grantLabel); ok && isSlackID(ch) {
			seenIDs[ch] = struct{}{}
		}
	}
	collectSlackIDs(folded, seenIDs)
	for id := range seenIDs {
		s.bySlackID[id] = append(s.bySlackID[id], idx)
	}
	if !isOwner {
		return
	}
	seenNames := map[string]struct{}{}
	collectChannelNames(folded, seenNames)
	for name := range seenNames {
		s.byOwnerName[name] = append(s.byOwnerName[name], idx)
	}
}

func cloneOrEmpty(in []json.RawMessage) []json.RawMessage {
	if len(in) == 0 {
		return []json.RawMessage{}
	}
	return slices.Clone(in)
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || r == '_'
}

func isChannelNameRune(r rune) bool {
	return isWordRune(r) || r == '-'
}

func foldWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func isSlackID(tok string) bool {
	if len(tok) < 9 {
		return false
	}
	switch tok[0] {
	case 'C', 'D', 'G', 'U':
	default:
		return false
	}
	for i := 1; i < len(tok); i++ {
		c := tok[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func collectSlackIDs(text string, seen map[string]struct{}) {
	start := -1
	for i, r := range text {
		if isWordRune(r) {
			if start < 0 {
				start = i
			}
			continue
		}
		if start >= 0 {
			if tok := text[start:i]; isSlackID(tok) {
				seen[tok] = struct{}{}
			}
			start = -1
		}
	}
	if start >= 0 {
		if tok := text[start:]; isSlackID(tok) {
			seen[tok] = struct{}{}
		}
	}
}

func collectChannelNames(text string, seen map[string]struct{}) {
	for i := 0; i < len(text); {
		idx := strings.IndexByte(text[i:], '#')
		if idx < 0 {
			return
		}
		pos := i + idx
		i = pos + 1
		if pos > 0 {
			prev, _ := utf8.DecodeLastRuneInString(text[:pos])
			if isChannelNameRune(prev) {
				continue
			}
		}
		end := i
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			if !isChannelNameRune(r) {
				break
			}
			end += size
		}
		if end > i {
			seen[strings.ToLower(text[i:end])] = struct{}{}
		}
		i = end
	}
}

func holdsText(foldedText, query string) bool {
	folded := foldWhitespace(query)
	if folded == "" {
		return false
	}
	for start := 0; start <= len(foldedText)-len(folded); {
		idx := strings.Index(foldedText[start:], folded)
		if idx < 0 {
			return false
		}
		pos := start + idx
		end := pos + len(folded)
		beforeOK := pos == 0
		if !beforeOK {
			r, _ := utf8.DecodeLastRuneInString(foldedText[:pos])
			beforeOK = !isChannelNameRune(r)
		}
		afterOK := end == len(foldedText)
		if !afterOK {
			r, _ := utf8.DecodeRuneInString(foldedText[end:])
			afterOK = !isChannelNameRune(r)
		}
		if beforeOK && afterOK {
			return true
		}
		_, size := utf8.DecodeRuneInString(foldedText[pos:])
		start = pos + size
	}
	return false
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

func execCCNList(ctx context.Context, storeDir string) ([]byte, error) {
	c := exec.CommandContext(ctx, "ccn", "answer", "list", "--full", "--json", "--limit", "0", "-R", storeDir) //nolint:gosec // G204: fixed ccn binary and subcommand with repo store path argument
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
		return nil, fmt.Errorf("ccn answer list: %s", msg)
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

func resolveCCNPath() string {
	bin, err := exec.LookPath("ccn")
	if err != nil {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return ""
	}
	return resolved
}

func storeStamp(storeDir string) string {
	h := sha256.New()
	writeStat := func(label, path string) {
		_, _ = h.Write([]byte(label))
		_, _ = h.Write([]byte{0})
		if path == "" {
			_, _ = h.Write([]byte("missing\n"))
			return
		}
		info, err := os.Stat(path)
		if err != nil {
			_, _ = h.Write([]byte("missing\n"))
			return
		}
		var ino uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			ino = st.Ino
		}
		_, _ = h.Write([]byte(strconv.FormatInt(info.Size(), 10)))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(strconv.FormatInt(info.ModTime().UnixNano(), 10)))
		_, _ = h.Write([]byte{':'})
		_, _ = h.Write([]byte(strconv.FormatUint(ino, 10)))
		_, _ = h.Write([]byte{'\n'})
	}
	writeStat("answers.stamp", filepath.Join(storeDir, "cc-notes-managed", "answers.stamp"))
	writeStat("ccn", resolveCCNPath())
	return hex.EncodeToString(h.Sum(nil))
}

func parseGrantCandidates(answers []json.RawMessage) ([]answerMeta, []string) {
	metas := make([]answerMeta, 0, len(answers))
	candSet := map[string]bool{}
	for _, raw := range answers {
		var meta answerMeta
		if err := json.Unmarshal(raw, &meta); err != nil {
			continue
		}
		metas = append(metas, meta)
		for _, tag := range meta.Tags {
			if ch, matched := strings.CutPrefix(tag, grantLabel); matched && roomChannelPattern.MatchString(ch) {
				candSet[ch] = true
			}
		}
	}
	candidates := make([]string, 0, len(candSet))
	for ch := range candSet {
		candidates = append(candidates, ch)
	}
	slices.Sort(candidates)
	return metas, candidates
}

func grantingChannels(answers []json.RawMessage) []string {
	return grantedChannels(answers, false)
}

func grantedChannels(answers []json.RawMessage, boards bool) []string {
	metas, candidates := parseGrantCandidates(answers)
	return slices.DeleteFunc(candidates, func(ch string) bool { return !topLevelGranted(metas, ch, boards) })
}

func topLevelGranted(metas []answerMeta, channel string, boards bool) bool {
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
		} else if hasGrant && (boards || !hasBoard) {
			decided, grants = true, true
		}
	}
	return decided && grants
}

func (a *app) grantsFor(ctx context.Context, repo string) ([]json.RawMessage, daemon.Reply) {
	answers, err := a.answers.grants(ctx, repo)
	if err != nil {
		return nil, fail(err.Error())
	}
	return answers, ok(grantsResult{Answers: answers})
}

func (a *app) handleGrants(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	_, reply := a.grantsFor(hc.Ctx, cmp.Or(b.RepoRoot, hc.Scope))
	return reply
}

func (a *app) answersFor(ctx context.Context, repo, tag, channelID string, names ...string) daemon.Reply {
	if (tag == "") == (channelID == "") {
		return fail("answers needs exactly one of tag or channel_id")
	}
	var (
		answers []json.RawMessage
		err     error
	)
	if tag != "" {
		answers, err = a.answers.forTag(ctx, repo, tag)
	} else {
		answers, err = a.answers.forChannel(ctx, repo, channelID, names...)
	}
	if err != nil {
		return fail(err.Error())
	}
	return ok(grantsResult{Answers: answers})
}

func (a *app) handleAnswers(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	return a.answersFor(hc.Ctx, cmp.Or(b.RepoRoot, hc.Scope), b.Tag, b.ChannelID)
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

func answersCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var repo, tag, channel string
	c := &cobra.Command{
		Use:    "answers",
		Hidden: true,
		Short:  "Query live cc-notes answers for a repo by tag or channel",
		Args:   cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opAnswers, map[string]any{
				"repo_root":  cmp.Or(repo, cwdOr(f.cwd)),
				"tag":        tag,
				"channel_id": channel,
			})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&repo, "repo", "", "git repository or worktree path (defaults to the current directory)")
	c.Flags().StringVar(&tag, "tag", "", "return live answers carrying this exact tag")
	c.Flags().StringVar(&channel, "channel", "", "return live answers tagged slack-grant:<channel> or naming <channel>")
	return c
}
