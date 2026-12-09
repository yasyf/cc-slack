package main

import (
	"context"
	"log"
	"os"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/slack-go/slack"
	"github.com/spf13/cobra"

	"github.com/yasyf/cc-interact/cmd"
	"github.com/yasyf/cc-interact/daemon"
)

const (
	opRooms daemon.Op = "rooms"

	roomPages       = 10
	roomScanWorkers = 6
)

var (
	roomOpenedPattern  = regexp.MustCompile(`Incident opened:\W*<#(C[A-Z0-9]+)`)
	agentPosterPattern = regexp.MustCompile(` \([^()]+\)$`)
)

type roomsResult struct {
	Room      string `json:"room"`
	ChannelID string `json:"channel_id"`
	ThreadTS  string `json:"thread_ts,omitempty"`
}

type indexedThread struct {
	rooms map[string]bool
	msgTS []string
}

type channelRooms struct {
	opMu         sync.Mutex
	filled       bool
	filledAt     time.Time
	followed     bool
	historyDirty bool
	rescanAll    bool
	historyGen   int64
	roots        []string
	threads      map[string]*indexedThread
	dirtyThreads map[string]bool
	threadGen    map[string]int64
	msgThread    map[string]string
}

func newChannelRooms() *channelRooms {
	return &channelRooms{
		threads:      map[string]*indexedThread{},
		dirtyThreads: map[string]bool{},
		threadGen:    map[string]int64{},
		msgThread:    map[string]string{},
	}
}

func (ch *channelRooms) setThread(threadTS string, rooms map[string]bool, msgTS []string) {
	if prev := ch.threads[threadTS]; prev != nil {
		for _, ts := range prev.msgTS {
			if ch.msgThread[ts] == threadTS {
				delete(ch.msgThread, ts)
			}
		}
	}
	ch.threads[threadTS] = &indexedThread{rooms: rooms, msgTS: msgTS}
	ch.msgThread[threadTS] = threadTS
	for _, ts := range msgTS {
		ch.msgThread[ts] = threadTS
	}
}

func (ch *channelRooms) deleteThread(threadTS string) {
	if prev := ch.threads[threadTS]; prev != nil {
		for _, ts := range prev.msgTS {
			if ch.msgThread[ts] == threadTS {
				delete(ch.msgThread, ts)
			}
		}
	}
	if ch.msgThread[threadTS] == threadTS {
		delete(ch.msgThread, threadTS)
	}
	delete(ch.threads, threadTS)
	delete(ch.dirtyThreads, threadTS)
}

func (ch *channelRooms) markDirtyThread(threadTS string) {
	ch.dirtyThreads[threadTS] = true
	ch.threadGen[threadTS]++
}

func sortRootsDesc(roots []string) {
	slices.SortFunc(roots, func(a, b string) int {
		switch {
		case tsLess(b, a):
			return -1
		case tsLess(a, b):
			return 1
		default:
			return 0
		}
	})
}

func (ch *channelRooms) addRoot(ts string) {
	if slices.Contains(ch.roots, ts) {
		return
	}
	ch.roots = append(ch.roots, ts)
	sortRootsDesc(ch.roots)
	if len(ch.roots) > roomPages {
		for _, old := range ch.roots[roomPages:] {
			ch.deleteThread(old)
		}
		ch.roots = ch.roots[:roomPages]
	}
}

func (ch *channelRooms) removeRoot(ts string) bool {
	idx := slices.Index(ch.roots, ts)
	if idx < 0 {
		return false
	}
	ch.roots = slices.Delete(ch.roots, idx, idx+1)
	ch.deleteThread(ts)
	return true
}

func (ch *channelRooms) mergeRoots(roots, before []string) {
	merged := slices.Clone(roots)
	for _, ts := range ch.roots {
		if !slices.Contains(before, ts) && !slices.Contains(merged, ts) {
			merged = append(merged, ts)
		}
	}
	sortRootsDesc(merged)
	if len(merged) > roomPages {
		merged = merged[:roomPages]
	}
	keep := make(map[string]bool, len(merged))
	for _, ts := range merged {
		keep[ts] = true
	}
	for ts := range ch.threads {
		if !keep[ts] {
			ch.deleteThread(ts)
		}
	}
	for ts := range ch.dirtyThreads {
		if !keep[ts] {
			delete(ch.dirtyThreads, ts)
		}
	}
	ch.roots = merged
}

func (ch *channelRooms) fresh(now time.Time, live bool) bool {
	if !ch.filled || ch.historyDirty || len(ch.dirtyThreads) > 0 {
		return false
	}
	if ch.followed && live {
		return true
	}
	return now.Sub(ch.filledAt) < cacheFresh
}

func (ch *channelRooms) historyStale(now time.Time, live bool) bool {
	if !ch.filled || ch.historyDirty {
		return true
	}
	if ch.followed && live {
		return false
	}
	return now.Sub(ch.filledAt) >= cacheFresh
}

type roomIndex struct {
	a      *app
	plane  plane
	log    *log.Logger
	wakeCh chan struct{}

	mu       sync.Mutex
	channels map[string]*channelRooms
}

func newRoomIndex(a *app) *roomIndex {
	return &roomIndex{
		a:        a,
		log:      log.New(os.Stderr, "["+binaryName+" rooms] ", log.LstdFlags),
		wakeCh:   make(chan struct{}, 1),
		channels: map[string]*channelRooms{},
	}
}

func (r *roomIndex) channel(channelID string) *channelRooms {
	r.mu.Lock()
	defer r.mu.Unlock()
	ch := r.channels[channelID]
	if ch == nil {
		ch = newChannelRooms()
		r.channels[channelID] = ch
	}
	return ch
}

func (r *roomIndex) wake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

func (r *roomIndex) caughtUp() {
	r.wake()
}

func (r *roomIndex) missedNudges() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ch := range r.channels {
		ch.historyDirty = true
		ch.rescanAll = true
		ch.historyGen++
	}
}

func (r *roomIndex) dirtyThread(channelID, threadTS string) {
	if channelID == "" || threadTS == "" {
		return
	}
	r.mu.Lock()
	ch := r.channels[channelID]
	dirty := false
	if ch != nil && slices.Contains(ch.roots, threadTS) {
		ch.markDirtyThread(threadTS)
		dirty = true
	}
	r.mu.Unlock()
	if dirty {
		r.wake()
	}
}

func (r *roomIndex) edited(channelID, ts string, affected []string) {
	if channelID == "" {
		return
	}
	r.mu.Lock()
	ch := r.channels[channelID]
	dirty := false
	if ch != nil {
		for _, t := range candidateRoomThreads(ch, ts, "", affected) {
			if slices.Contains(ch.roots, t) {
				ch.markDirtyThread(t)
				dirty = true
			}
		}
		if ts != "" && slices.Contains(ch.roots, ts) {
			ch.markDirtyThread(ts)
			dirty = true
		}
	}
	r.mu.Unlock()
	if dirty {
		r.wake()
	}
}

func (r *roomIndex) nudged(n messageNudge, affected []string) {
	if n.Channel == "" {
		return
	}
	r.mu.Lock()
	ch := r.channels[n.Channel]
	dirty := false
	if ch != nil {
		dirty = applyRoomNudge(ch, n, affected)
	}
	r.mu.Unlock()
	if dirty {
		r.wake()
	}
}

func applyRoomNudge(ch *channelRooms, n messageNudge, affected []string) bool {
	switch n.Subtype {
	case deletedSubtype:
		return applyRoomDelete(ch, n, affected)
	case editedSubtype:
		return applyRoomEdit(ch, n, affected)
	default:
		if n.ThreadTS != "" && n.ThreadTS != n.TS {
			if slices.Contains(ch.roots, n.ThreadTS) {
				ch.markDirtyThread(n.ThreadTS)
				return true
			}
			return false
		}
		if n.TS != "" {
			ch.addRoot(n.TS)
		}
		return false
	}
}

func applyRoomDelete(ch *channelRooms, n messageNudge, affected []string) bool {
	target := n.targetTS()
	handled := false
	if target != "" && ch.removeRoot(target) {
		ch.historyDirty = true
		ch.historyGen++
		handled = true
	}
	for _, t := range candidateRoomThreads(ch, target, n.targetThreadTS(), affected) {
		if slices.Contains(ch.roots, t) {
			ch.markDirtyThread(t)
			handled = true
		}
	}
	if !handled {
		if target != "" && len(ch.roots) >= roomPages && tsLess(target, ch.roots[len(ch.roots)-1]) {
			return false
		}
		ch.historyDirty = true
		ch.rescanAll = true
		ch.historyGen++
	}
	return true
}

func applyRoomEdit(ch *channelRooms, n messageNudge, affected []string) bool {
	target := n.targetTS()
	dirty := false
	for _, t := range candidateRoomThreads(ch, target, n.targetThreadTS(), affected) {
		if slices.Contains(ch.roots, t) {
			ch.markDirtyThread(t)
			dirty = true
		}
	}
	if target != "" && slices.Contains(ch.roots, target) {
		ch.markDirtyThread(target)
		dirty = true
	}
	return dirty
}

func candidateRoomThreads(ch *channelRooms, target, threadTS string, affected []string) []string {
	out := make([]string, 0, len(affected)+2)
	add := func(ts string) {
		if ts != "" && !slices.Contains(out, ts) {
			out = append(out, ts)
		}
	}
	if target != "" {
		add(ch.msgThread[target])
	}
	add(threadTS)
	for _, ts := range affected {
		add(ts)
	}
	return out
}

func (r *roomIndex) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wakeCh:
			r.refreshDirty(ctx)
		}
	}
}

func (r *roomIndex) refreshDirty(ctx context.Context) {
	if r.plane == nil {
		return
	}
	r.mu.Lock()
	var dirty []string
	for id, ch := range r.channels {
		if ch.historyDirty || len(ch.dirtyThreads) > 0 {
			dirty = append(dirty, id)
		}
	}
	r.mu.Unlock()
	if len(dirty) == 0 {
		return
	}
	id, err := loadIdentity(ctx, r.plane.DB())
	if err != nil {
		return
	}
	refreshCtx, cancel := context.WithTimeout(ctx, historyBudget)
	defer cancel()
	for _, channelID := range dirty {
		if err := r.refreshChannel(refreshCtx, id, channelID); err != nil && refreshCtx.Err() == nil {
			r.log.Printf("refresh %s: %v", channelID, err)
		}
	}
}

func (r *roomIndex) warm(ctx context.Context, id identity, channels []string) {
	if len(channels) == 0 {
		return
	}
	warmCtx, cancel := context.WithTimeout(ctx, historyBudget)
	defer cancel()
	var wg sync.WaitGroup
	for _, chID := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.refreshChannel(warmCtx, id, chID); err != nil && warmCtx.Err() == nil {
				r.log.Printf("warm %s: %v", chID, err)
			}
		}()
	}
	wg.Wait()
}

func dedupeChannels(channels []string) []string {
	unique := make([]string, 0, len(channels))
	for _, chID := range channels {
		if chID != "" && !slices.Contains(unique, chID) {
			unique = append(unique, chID)
		}
	}
	return unique
}

func channelAnnouncesRoom(ch *channelRooms, room string) (string, bool) {
	if ch == nil {
		return "", false
	}
	for _, ts := range ch.roots {
		if t := ch.threads[ts]; t != nil && t.rooms[room] {
			return ts, true
		}
	}
	return "", false
}

func (r *roomIndex) announced(ctx context.Context, id identity, channels []string, room string) (roomsResult, error) {
	unique := dedupeChannels(channels)
	if len(unique) == 0 {
		return roomsResult{Room: room}, nil
	}
	if err := r.ensureFresh(ctx, id, unique); err != nil {
		return roomsResult{}, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, chID := range unique {
		if ts, found := channelAnnouncesRoom(r.channels[chID], room); found {
			return roomsResult{Room: room, ChannelID: chID, ThreadTS: ts}, nil
		}
	}
	return roomsResult{Room: room}, nil
}

func (r *roomIndex) announcedIn(ctx context.Context, id identity, channels []string, room string) roomsAnnouncedResult {
	unique := dedupeChannels(channels)
	errs := make([]error, len(unique))
	var wg sync.WaitGroup
	for i, chID := range unique {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = r.refreshChannel(ctx, id, chID)
		}()
	}
	wg.Wait()
	res := roomsAnnouncedResult{AnnouncedIn: []string{}, Failed: map[string]string{}}
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, chID := range unique {
		if errs[i] != nil {
			res.Failed[chID] = readFailure(errs[i], id)
		} else if _, matched := channelAnnouncesRoom(r.channels[chID], room); matched {
			res.AnnouncedIn = append(res.AnnouncedIn, chID)
		}
	}
	slices.Sort(res.AnnouncedIn)
	return res
}

func (r *roomIndex) ensureFresh(ctx context.Context, id identity, channels []string) error {
	now := r.a.now()
	live := r.a.cache.live()
	stale := make([]string, 0, len(channels))
	r.mu.Lock()
	for _, chID := range channels {
		ch := r.channels[chID]
		if ch == nil || !ch.fresh(now, live) {
			stale = append(stale, chID)
		}
	}
	r.mu.Unlock()
	if len(stale) == 0 {
		return nil
	}
	refreshCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(stale))
	var wg sync.WaitGroup
	for i, chID := range stale {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := r.refreshChannel(refreshCtx, id, chID); err != nil {
				errs[i] = err
				cancel()
			}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type scannedThread struct {
	ts    string
	gen   int64
	rooms map[string]bool
	msgTS []string
}

func (r *roomIndex) refreshChannel(ctx context.Context, id identity, channelID string) error {
	ch := r.channel(channelID)
	ch.opMu.Lock()
	defer ch.opMu.Unlock()
	for range 2 {
		r.mu.Lock()
		now := r.a.now()
		live := r.a.cache.live()
		if ch.fresh(now, live) {
			r.mu.Unlock()
			return nil
		}
		needHistory := ch.historyStale(now, live)
		histGen := ch.historyGen
		beforeRoots := slices.Clone(ch.roots)
		dirty := snapshotDirtyThreads(ch)
		r.mu.Unlock()
		var err error
		if needHistory {
			err = r.refreshFromHistory(ctx, id, channelID, ch, histGen, beforeRoots, live)
		} else if len(dirty) > 0 {
			err = r.refreshThreads(ctx, id, channelID, ch, dirty)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func snapshotDirtyThreads(ch *channelRooms) map[string]int64 {
	out := make(map[string]int64, len(ch.dirtyThreads))
	for ts := range ch.dirtyThreads {
		if slices.Contains(ch.roots, ts) {
			out[ts] = ch.threadGen[ts]
		}
	}
	return out
}

func (r *roomIndex) refreshFromHistory(ctx context.Context, id identity, channelID string, ch *channelRooms, histGen int64, beforeRoots []string, live bool) error {
	api := r.a.newAPI(id.Token)
	var msgs []slack.Message
	usedAPI, err := r.a.readJoinedOrAsUser(ctx, api, id, channelID, func(api slackAPI) (err error) {
		msgs, _, err = fetchRecentTopLevel(ctx, api, channelID, roomPages)
		return err
	})
	if err != nil {
		return err
	}
	_, asUser := usedAPI.(userReads)
	followed := !asUser
	roots, toScan, emptyRoots := r.planHistoryScan(ch, msgs, followed, live)
	scanned, err := r.scanThreads(ctx, usedAPI, id, channelID, toScan)
	if err != nil {
		return err
	}
	r.mu.Lock()
	ch.followed = followed
	ch.filled = true
	ch.filledAt = r.a.now()
	if ch.historyGen == histGen {
		ch.historyDirty = false
		ch.rescanAll = false
		ch.mergeRoots(roots, beforeRoots)
	}
	for ts, gen := range emptyRoots {
		if ch.threadGen[ts] == gen {
			ch.setThread(ts, nil, []string{ts})
			delete(ch.dirtyThreads, ts)
		}
	}
	for _, s := range scanned {
		if ch.threadGen[s.ts] == s.gen {
			ch.setThread(s.ts, s.rooms, s.msgTS)
			delete(ch.dirtyThreads, s.ts)
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *roomIndex) planHistoryScan(ch *channelRooms, msgs []slack.Message, followed, live bool) ([]string, map[string]int64, map[string]int64) {
	roots := make([]string, 0, len(msgs))
	toScan := map[string]int64{}
	emptyRoots := map[string]int64{}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, m := range msgs {
		roots = append(roots, m.Timestamp)
		if m.ReplyCount > 0 || m.LatestReply != "" || ch.dirtyThreads[m.Timestamp] {
			if _, ok := ch.threads[m.Timestamp]; !ok || ch.dirtyThreads[m.Timestamp] || ch.rescanAll || !followed || !live {
				toScan[m.Timestamp] = ch.threadGen[m.Timestamp]
			}
		} else {
			emptyRoots[m.Timestamp] = ch.threadGen[m.Timestamp]
		}
	}
	return roots, toScan, emptyRoots
}

func (r *roomIndex) refreshThreads(ctx context.Context, id identity, channelID string, ch *channelRooms, dirty map[string]int64) error {
	api := r.a.newAPI(id.Token)
	scanned, err := r.scanThreads(ctx, api, id, channelID, dirty)
	if err != nil {
		return err
	}
	r.mu.Lock()
	for _, s := range scanned {
		if ch.threadGen[s.ts] == s.gen {
			ch.setThread(s.ts, s.rooms, s.msgTS)
			delete(ch.dirtyThreads, s.ts)
		}
	}
	r.mu.Unlock()
	return nil
}

func (r *roomIndex) scanThreads(ctx context.Context, api slackAPI, id identity, channelID string, targets map[string]int64) ([]scannedThread, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	type job struct {
		ts  string
		gen int64
	}
	jobs := make([]job, 0, len(targets))
	for ts, gen := range targets {
		jobs = append(jobs, job{ts: ts, gen: gen})
	}
	scanCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, roomScanWorkers)
	out := make([]scannedThread, len(jobs))
	errs := make([]error, len(jobs))
	var wg sync.WaitGroup
	for i, j := range jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-scanCtx.Done():
				errs[i] = scanCtx.Err()
				return
			}
			rooms, msgTS, err := r.readThreadRooms(scanCtx, api, id, channelID, j.ts)
			if err != nil {
				errs[i] = err
				cancel()
				return
			}
			out[i] = scannedThread{ts: j.ts, gen: j.gen, rooms: rooms, msgTS: msgTS}
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (r *roomIndex) readThreadRooms(ctx context.Context, api slackAPI, id identity, channelID, threadTS string) (map[string]bool, []string, error) {
	reads := withoutRateWait(ctx)
	var msgs []slack.Message
	usedAPI, err := r.a.readJoinedOrAsUser(ctx, api, id, channelID, func(api slackAPI) (err error) {
		msgs, err = r.a.cache.replies(reads, api, channelID, threadTS)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	rooms, msgTS := extractAnnouncedRooms(reads, usedAPI, id, r.a.cache.name, msgs)
	return rooms, msgTS, nil
}

func extractAnnouncedRooms(ctx context.Context, api slackAPI, id identity, nameOf func(context.Context, slackAPI, slack.Message) string, msgs []slack.Message) (map[string]bool, []string) {
	answered := false
	candidates := map[string]bool{}
	msgTS := make([]string, 0, len(msgs))
	for _, raw := range msgs {
		msgTS = append(msgTS, raw.Timestamp)
		m := dashboardWords(id, raw)
		auth := id.authorship(m)
		if !auth.FromClaude && !auth.FromBot {
			continue
		}
		userName := nameOf(ctx, api, m)
		isAgent := agentPosterPattern.MatchString(userName)
		if auth.FromClaude && isAgent {
			answered = true
		}
		if auth.FromBot && !isAgent {
			for _, match := range roomOpenedPattern.FindAllStringSubmatch(ownText(m), -1) {
				candidates[match[1]] = true
			}
		}
	}
	if !answered || len(candidates) == 0 {
		return nil, msgTS
	}
	return candidates, msgTS
}

func (a *app) warmPermissionCaches(ctx context.Context) {
	if a.rooms.plane == nil {
		return
	}
	id, err := loadIdentity(ctx, a.rooms.plane.DB())
	if err != nil || id.RepoRoot == "" {
		return
	}
	answers, err := a.answers.grants(ctx, id.RepoRoot)
	if err != nil {
		a.rooms.log.Printf("warm grants %s: %v", id.RepoRoot, err)
		return
	}
	channels := grantingChannels(answers)
	if len(channels) == 0 {
		return
	}
	api := a.newAPI(id.Token)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		a.rooms.warm(ctx, id, channels)
	}()
	for _, chID := range channels {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := a.channelInfo(ctx, api, id, chID); err != nil && ctx.Err() == nil {
				a.rooms.log.Printf("warm channel %s: %v", chID, err)
			}
		}()
	}
	wg.Wait()
}

func (a *app) handleRooms(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.Room == "" {
		return fail("rooms needs room")
	}
	if len(b.Channels) == 0 {
		return ok(roomsResult{Room: b.Room})
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	ctx, cancel := context.WithTimeout(hc.Ctx, historyBudget)
	defer cancel()
	res, err := a.rooms.announced(ctx, id, b.Channels, b.Room)
	if err != nil {
		return fail(readFailure(err, id))
	}
	return ok(res)
}

func roomsCmd(d cmd.Deps) *cobra.Command {
	c := &cobra.Command{
		Use:    "rooms",
		Hidden: true,
		Short:  "Query the daemon's incident-room announcement index",
	}
	c.AddCommand(roomsAnnouncedCmd(d))
	return c
}

func roomsAnnouncedCmd(d cmd.Deps) *cobra.Command {
	var f sessionFlags
	var room string
	var channels []string
	c := &cobra.Command{
		Use:   "announced",
		Short: "Check whether any granting channel announced a room",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return runOp(c, d, f, opRooms, map[string]any{
				"room":     room,
				"channels": channels,
			})
		},
	}
	f.bind(c)
	c.Flags().StringVar(&room, "room", "", "room channel id")
	c.Flags().StringArrayVar(&channels, "in", nil, "granting channel id to check (repeatable)")
	return c
}
