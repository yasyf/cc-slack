package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/yasyf/cc-interact/agent"
	"github.com/yasyf/cc-interact/channel"
	"github.com/yasyf/cc-interact/daemon"
	"github.com/yasyf/cc-interact/procs"
	"github.com/yasyf/cc-interact/store"
	"github.com/yasyf/cc-interact/subject"
	spawnllm "github.com/yasyf/spawnllm/go"
)

const channelConsumer = "channel"

var lifecycle = subject.Lifecycle{Initial: statusOpen, Closed: statusClosed}

type app struct {
	newAPI    func(token string) slackAPI
	user      *userSession
	cache     *readCache
	answers   *answerCache
	rooms     *roomIndex
	owed      *owedReplies
	replay    *replayCursor
	poller    *poller
	cards     *liveCards
	shortcuts *shortcutHandler
	socket    *socketClient
	transport *transport
	cardWork  sync.WaitGroup
	captHook  commandRunner
	claudeCwd func(ctx context.Context, pid int) (string, error)
	avatar    avatarPublisher
	now       func() time.Time

	channelState func(hc daemon.HandlerCtx, subjectID string) daemon.ChannelState

	peers     sync.Map
	channels  sync.Map
	owned     sync.Map
	requests  requestTurns
	operators sync.Mutex
}

func jitter() float64 { return rand.Float64()*2 - 1 } //nolint:gosec // G404: schedule jitter, not a secret

func newApp(newAPI func(token string) slackAPI, alive func(pid int) bool, cache *readCache, owed *owedReplies, holds *deliveryHolds, feeds *feedStore, threads *dmThreads, replay *replayCursor, tr *transport) *app {
	newAPI = cache.expiring(newAPI)
	avatars := newAvatarStore(&http.Client{Timeout: 30 * time.Second})
	shortcuts := &shortcutHandler{
		newAPI:        newAPI,
		avatar:        avatars.publish,
		orca:          execOrca,
		http:          &http.Client{Timeout: 10 * time.Second},
		now:           time.Now,
		readyWait:     orcaReadyWait,
		readyPoll:     orcaReadyPoll,
		createTimeout: orcaCreateTimeout,
		settleWait:    orcaSettleWait,
		settlePoll:    orcaSettlePoll,
		log:           log.New(os.Stderr, "["+binaryName+" shortcut] ", log.LstdFlags),
		inflight:      map[shortcutKey]bool{},
	}
	cards := &liveCards{
		path:    liveCardsPath(),
		client:  newRefClient([]string{"ccx", "vcs", "gh"}, &http.Client{Timeout: 30 * time.Second}, buildkiteAPI, time.Now),
		log:     log.New(os.Stderr, "["+binaryName+" cards] ", log.LstdFlags),
		now:     time.Now,
		newAPI:  newAPI,
		wakeCh:  make(chan struct{}, 1),
		dueCh:   make(chan time.Time, 1),
		threads: map[string]*liveThread{},
		refs:    map[string]refState{},
		hosts:   map[string]*refHost{},
		drawing: map[string]*sync.Mutex{},
		undrawn: map[string]map[string]bool{},
	}
	p := &poller{
		decide:       spawnllm.Decide,
		newAPI:       newAPI,
		alive:        alive,
		now:          time.Now,
		boardRetries: []time.Duration{time.Second, 4 * time.Second, 15 * time.Second},
		cache:        cache,
		owed:         owed,
		holds:        holds,
		feeds:        feeds,
		threads:      threads,
		replay:       replay,
		transport:    tr,
		shortcuts:    shortcuts,
		cards:        cards,
		steer:        newCursorSteerStore(cursorSteerPath()),
		taps:         tapQueue{last: map[string]chan struct{}{}},
		wakeCh:       make(chan struct{}, 1),
		paused:       map[string]time.Time{},
		pending:      map[cursorKey]uint64{},
		since:        map[cursorKey]string{},
		compact:      map[string]transcriptMark{},
		edits:        map[string]bool{},
		log:          log.New(os.Stderr, "["+binaryName+" poller] ", log.LstdFlags),
	}
	a := &app{
		newAPI:    newAPI,
		user:      newUserSession(),
		cache:     cache,
		answers:   newAnswerCache(),
		owed:      owed,
		replay:    replay,
		captHook:  waitingForReinstall(captHookReinstallWait, captHookReinstallPoll, execCommand),
		claudeCwd: claudeCwd,
		avatar:    avatars.publish,
		now:       time.Now,
		poller:    p,
		cards:     cards,
		shortcuts: shortcuts,
		transport: tr,
		socket: &socketClient{
			onFrame:    socketFrames(shortcuts, p, replay),
			pingEvery:  socketPingEvery,
			minBackoff: socketMinBackoff,
			maxBackoff: socketMaxBackoff,
			jitter:     jitter,
			wakeCh:     make(chan struct{}, 1),
			log:        log.New(os.Stderr, "["+binaryName+" socket] ", log.LstdFlags),
			state:      socketNoIdentity,
		},
	}
	a.rooms = newRoomIndex(a)
	p.rooms = a.rooms
	cache.onEdited = a.rooms.edited
	a.socket.hello = a.hello
	cache.live = func() bool { return a.socket.status() == socketConnected && replay.current() }
	p.recard, cards.recard = a.recardPR, a.recardPR
	p.keepUser = a.keepUserToken
	return a
}

const waiterAgentType = "cc-slack:slack-waiter"

func agentGreeting(info agent.Info) string {
	if info.AgentType != waiterAgentType {
		return ""
	}
	return fmt.Sprintf("You are agent %s; owner=%s scopes slack_watch to you, and await with your agent id parks for directives.",
		info.AgentID, info.AgentID)
}

func subscribe(_ subject.Subject, info agent.Info) []string {
	return []string{ownedType(eventMessage, info.AgentID), ownedType(eventFeed, info.AgentID), ownedType(eventWatchError, info.AgentID)}
}

func (a *app) buildServer() (*daemon.Server, error) {
	c := channel.Connectivity{}
	spec, err := appSpec()
	if err != nil {
		return nil, err
	}
	s, err := daemon.New(daemon.Config{
		AppName:           binaryName,
		Paths:             appPaths(),
		Daemon:            spec,
		RuntimeBuild:      appVersion,
		ActiveStatuses:    []string{statusOpen},
		ScopeResolve:      func(context.Context, string) string { return scopeName },
		PresenceEventType: c.Type(),
		OnPresenceChange:  c.OnPresenceChange,
		BootReconcile: func(ctx context.Context, s *daemon.Server) error {
			if err := c.BootReconcile(ctx, s); err != nil {
				return err
			}
			a.poller.plane = s
			a.cards.plane = s
			a.rooms.plane = s
			if err := a.poller.threads.convert(ctx, s.DB(), a.now()); err != nil {
				return err
			}
			if err := a.cards.load(); err != nil {
				return err
			}
			if err := a.poller.steer.load(); err != nil {
				return err
			}
			if id, err := loadIdentity(ctx, s.DB()); err == nil {
				a.cards.usePictures(id.Config.Pictures)
				a.poller.steer.configure(id.Config.Cursor)
			}
			if err := a.resumeConsent(ctx); err != nil {
				a.poller.log.Printf("serve the pending consent's redirect: %v", err)
			}
			a.shortcuts.plane = s
			a.shortcuts.spawn = s.Background
			a.socket.plane = s
			s.Background(a.poller.run)
			s.Background(a.socket.run)
			s.Background(a.cards.run)
			s.Background(a.rooms.run)
			s.Background(a.answers.watch)
			s.Background(a.poller.taps.settle)
			s.Background(a.serveTransport)
			s.Background(func(ctx context.Context) {
				voice := newVoiceSender(a, spawnllm.Decide)
				go voice.backfill(ctx)
				serveTools(ctx, s, voice)
			})
			warmCtx, cancel := context.WithTimeout(ctx, bootWarmBudget)
			defer cancel()
			a.warmPermissionCaches(warmCtx)
			return nil
		},
		AgentGreeting: agentGreeting,
		Subscribe:     subscribe,
		MuteConsumer:  channelConsumer,
		WithholdFrame: a.endedWatchFrame,
		StoreSchema:   storeSchema,
		ToolServer:    toolServerConfig(),
	})
	if err != nil {
		return nil, err
	}
	a.register(s)
	return s, nil
}

func serve(ctx context.Context) error {
	if err := reachUserBin(); err != nil {
		return err
	}
	cache, err := openReadCache(ctx, cachePath())
	if err != nil {
		return err
	}
	defer func() { _ = cache.Close() }()
	owed, err := openOwedReplies(ctx, owedRepliesPath())
	if err != nil {
		return err
	}
	defer func() { _ = owed.Close() }()
	holds, err := openDeliveryHolds(ctx, deliveryHoldsPath())
	if err != nil {
		return err
	}
	defer func() { _ = holds.Close() }()
	feeds, err := openFeeds(ctx, feedsPath())
	if err != nil {
		return err
	}
	defer func() { _ = feeds.Close() }()
	threads, err := openDMThreads(ctx, dmThreadsPath())
	if err != nil {
		return err
	}
	defer func() { _ = threads.Close() }()
	replay, err := loadReplayCursor(replayPath())
	if err != nil {
		return err
	}
	tr, err := openTransport(ctx, transportPath())
	if err != nil {
		return err
	}
	defer func() { _ = tr.Close() }()
	a := newApp(cachedSlackAPI(), procs.LiveWindow, cache, owed, holds, feeds, threads, replay, tr)
	defer func() { _ = a.cards.close() }()
	s, err := a.buildServer()
	if err != nil {
		return err
	}
	err = s.Serve(ctx)
	if errors.Is(err, store.ErrUnsupportedSchema) && !errors.Is(err, errLiveCardsStore) {
		log.Printf("%s predates this build's schema; leaving it for `cc-slack login` to archive: %v", statePath(), err)
		return nil
	}
	return err
}

// reachUserBin appends ~/.local/bin, where Claude Code's installer links claude,
// to the PATH daemonkit pins into the LaunchAgent, so the card command and Jev
// find claude in the daemon as they do in a session.
func reachUserBin() error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve the home directory for ~/.local/bin: %w", err)
	}
	bin := filepath.Join(home, ".local", "bin")
	path := os.Getenv("PATH")
	if slices.Contains(filepath.SplitList(path), bin) {
		return nil
	}
	return os.Setenv("PATH", path+string(os.PathListSeparator)+bin)
}

func cachedSlackAPI() func(token string) slackAPI {
	var mu sync.Mutex
	clients := map[string]slackAPI{}
	return func(token string) slackAPI {
		mu.Lock()
		defer mu.Unlock()
		if c, ok := clients[token]; ok {
			return c
		}
		c := newSlackAPI(token)
		clients[token] = c
		return c
	}
}
