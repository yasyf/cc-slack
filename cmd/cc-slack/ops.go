package main

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/agent"
	"github.com/yasyf/cc-interact/daemon"
	"github.com/yasyf/cc-interact/subject"
)

const (
	opSessionStart  daemon.Op = "session-start"
	opLogin         daemon.Op = "login"
	opReload        daemon.Op = "reload"
	opWhoami        daemon.Op = "whoami"
	opSend          daemon.Op = "send"
	opReply         daemon.Op = "reply"
	opReact         daemon.Op = "react"
	opUnreact       daemon.Op = "unreact"
	opPin           daemon.Op = "pin"
	opPickup        daemon.Op = "pickup"
	opStream        daemon.Op = "stream"
	opEdit          daemon.Op = "edit"
	opDelete        daemon.Op = "delete"
	opThread        daemon.Op = "thread"
	opHistory       daemon.Op = "history"
	opFile          daemon.Op = "file"
	opChannels      daemon.Op = "channels"
	opUsers         daemon.Op = "users"
	opDMPeer        daemon.Op = "dm-peer"
	opChannelInfo   daemon.Op = "channel-info"
	opDMOwed        daemon.Op = "dm-owed"
	opRedrawPRCards daemon.Op = "redraw-pr-cards"
	opDrawPRLines   daemon.Op = "draw-pr-lines"
	opFollow        daemon.Op = "follow"
	opHoldDelivery  daemon.Op = "hold-delivery"
	opUnfollow      daemon.Op = "unfollow"
	opFollows       daemon.Op = "follows"
	opThreadSeen    daemon.Op = "thread-seen"
	opDMStatus      daemon.Op = "dm-status"
	opOperatorChan  daemon.Op = "operator-channel"
	opCardAnswer    daemon.Op = "card-answer"
	opCardFold      daemon.Op = "card-fold"
	opCardReopen    daemon.Op = "card-reopen"
	opDMRelay       daemon.Op = "dm-relay"
	opRevoke        daemon.Op = "revoke"
	opAgentSubject  daemon.Op = "agent-subject"

	opChannelCreate  daemon.Op = "channel-create"
	opChannelArchive daemon.Op = "channel-archive"
	opChannelInvite  daemon.Op = "channel-invite"
	opChannelTopic   daemon.Op = "channel-topic"
	opChannelJoin    daemon.Op = "channel-join"
)

const (
	kindThread  = "thread"
	kindChannel = "channel"
	kindDM      = "dm"

	defaultThreadLimit  = 50
	defaultHistoryLimit = 20
	historyBudget       = 25 * time.Second

	rawNeedsTS       = "raw prints one message as Slack sends it: name it with ts, or url as its permalink"
	addressedNeedsTS = "addressed judges one message of the operator's: name it with ts, or url as its permalink"
)

type opBody struct {
	StreamPID int               `json:"stream_pid"`
	ChannelID string            `json:"channel_id"`
	ThreadTS  string            `json:"thread_ts"`
	TS        string            `json:"ts"`
	Text      string            `json:"text"`
	Name      string            `json:"name"`
	Limit     int               `json:"limit"`
	SinceTS   string            `json:"since_ts"`
	Owner     string            `json:"owner"`
	WatchID   int64             `json:"watch_id"`
	URL       string            `json:"url"`
	Token     string            `json:"token"`
	Email     string            `json:"email"`
	SocketURL string            `json:"socket_url"`
	RepoRoot  string            `json:"repo_root"`
	OrcaPath  string            `json:"orca_path"`
	CaptHook  string            `json:"capt_hook_path"`
	AvatarKey string            `json:"avatar_key_id"`
	AvatarSec string            `json:"avatar_secret"`
	Config    config            `json:"config"`
	Files     []string          `json:"files"`
	Blocks    []json.RawMessage `json:"blocks"`
	Card      *statusCard       `json:"card"`
	RootOnly  bool              `json:"root_only"`
	Users     []string          `json:"users"`
	Topic     string            `json:"topic"`
	Purpose   string            `json:"purpose"`
	Prefix    string            `json:"prefix"`
	Query     string            `json:"query"`
	From      string            `json:"from"`
	After     string            `json:"after"`
	Before    string            `json:"before"`
	FileID    string            `json:"file_id"`
	Out       string            `json:"out"`
	Broadcast bool              `json:"broadcast"`
	NoWatch   bool              `json:"no_watch"`

	Raw          bool     `json:"raw"`
	Addressed    bool     `json:"addressed"`
	Agent        string   `json:"agent"`
	Mirrored     bool     `json:"mirrored"`
	Waits        string   `json:"waits"`
	Label        string   `json:"label"`
	Other        bool     `json:"other"`
	Settled      bool     `json:"settled"`
	Withdrawn    bool     `json:"withdrawn"`
	Reason       string   `json:"reason"`
	Via          string   `json:"via"`
	Surface      string   `json:"surface"`
	BoardSession string   `json:"board_session"`
	Replaces     string   `json:"replaces"`
	About        string   `json:"about"`
	Drive        string   `json:"drive"`
	AsHolder     bool     `json:"as_holder"`
	TapPRs       []string `json:"tap_prs"`
	DryRun       bool     `json:"dry_run,omitempty"`
	PR           string   `json:"pr"`
	Stored       bool     `json:"stored"`
	Lines        []cardPR `json:"lines"`
	Plan         string   `json:"plan"`
	Tasks        []task   `json:"tasks"`
	Stop         bool     `json:"stop"`
	Done         bool     `json:"done"`
	State        string   `json:"state"`
	Recipient    string   `json:"recipient"`
	Verdict      string   `json:"verdict"`
	Kinds        []string `json:"kinds"`
	Match        string   `json:"match"`

	RequestKey    string   `json:"request_key"`
	RequestResend bool     `json:"request_resend"`
	CursorAgentID string   `json:"cursor_agent_id,omitempty"`
	Room          string   `json:"room"`
	Channels      []string `json:"channels"`
	Tag           string   `json:"tag"`
	ticketSpend
}

type ticketResult struct {
	TicketID string `json:"ticket_id"`
}

type postResult struct {
	ChannelID     string              `json:"channel_id"`
	TS            string              `json:"ts"`
	ThreadTS      string              `json:"thread_ts"`
	Permalink     string              `json:"permalink"`
	WatchID       int64               `json:"watch_id,omitempty"`
	TicketID      string              `json:"ticket_id,omitempty"`
	Posted        bool                `json:"posted"`
	Watched       bool                `json:"watched"`
	WatchError    string              `json:"watch_error,omitempty"`
	Replayed      bool                `json:"replayed,omitempty"`
	Warning       string              `json:"warning,omitempty"`
	Channel       daemon.ChannelState `json:"channel,omitempty"`
	CardTS        string              `json:"card_ts,omitempty"`
	CardPermalink string              `json:"card_permalink,omitempty"`
	PagePermalink string              `json:"page_permalink,omitempty"`
	AsUser        bool                `json:"as_user,omitempty"`
}

func (r receipt) result(replayed bool) postResult {
	return postResult{
		ChannelID: r.ChannelID, TS: r.TS, Permalink: r.Permalink, WatchID: r.WatchID, TicketID: r.TicketID,
		Posted: true, Watched: r.WatchID != 0, WatchError: r.WatchError, Replayed: replayed,
	}
}

type channelResult struct {
	ChannelID string `json:"channel_id"`
	Permalink string `json:"permalink"`
	TicketID  string `json:"ticket_id,omitempty"`
	Replayed  bool   `json:"replayed,omitempty"`
}

func (r receipt) channelResult(replayed bool) channelResult {
	return channelResult{ChannelID: r.ChannelID, Permalink: r.Permalink, TicketID: r.TicketID, Replayed: replayed}
}

type readMessage struct {
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts,omitempty"`
	User     string `json:"user"`
	UserName string `json:"user_name"`
	authorship
	Dashboard   bool            `json:"dashboard,omitempty"`
	Text        string          `json:"text"`
	Answer      string          `json:"answer,omitempty"`
	ChannelID   string          `json:"channel_id,omitempty"`
	ReplyCount  int             `json:"reply_count,omitempty"`
	LatestReply string          `json:"latest_reply,omitempty"`
	Files       []messageFile   `json:"files,omitempty"`
	Shares      []sharedMessage `json:"shares,omitempty"`
	Unfurls     []string        `json:"unfurls,omitempty"`
	Buttons     []string        `json:"buttons,omitempty"`

	Raw json.RawMessage `json:"raw,omitempty"`
}

type messageFile struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Mimetype  string `json:"mimetype"`
	Permalink string `json:"permalink"`
	Path      string `json:"path,omitempty"`
	PathError string `json:"path_error,omitempty"`
}

type threadResult struct {
	ChannelID string          `json:"channel_id"`
	ThreadTS  string          `json:"thread_ts"`
	Messages  []readMessage   `json:"messages"`
	Truncated bool            `json:"truncated"`
	Addressed *addressReading `json:"addressed,omitempty"`
}

type historyResult struct {
	ChannelID string        `json:"channel_id"`
	Query     string        `json:"query,omitempty"`
	Total     int           `json:"total,omitempty"`
	Messages  []readMessage `json:"messages"`
	Partial   bool          `json:"partial,omitempty"`
}

type channelInfo struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	PreviousNames []string `json:"previous_names,omitempty"`
	Created       int64    `json:"created"`
	ExtShared     bool     `json:"ext_shared,omitempty"`
}

type dmOwedResult struct {
	Replies       []owedReply `json:"replies"`
	HolderSession string      `json:"holder_session"`
}

type channelsResult struct {
	Channels []channelInfo `json:"channels"`
}

type userInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	RealName    string `json:"real_name"`
	Email       string `json:"email"`
}

type usersResult struct {
	Users []userInfo `json:"users"`
}

type dmPeerResult struct {
	ChannelID string   `json:"channel_id"`
	Peer      string   `json:"peer"`
	PeerName  string   `json:"peer_name"`
	PeerNames []string `json:"peer_names,omitempty"`
	Own       bool     `json:"own,omitempty"`
	OwnDM     string   `json:"own_dm,omitempty"`
}

type followResult struct {
	WatchID   int64               `json:"watch_id"`
	ChannelID string              `json:"channel_id"`
	Joined    bool                `json:"joined"`
	Cursor    string              `json:"cursor"`
	Channel   daemon.ChannelState `json:"channel,omitempty"`
	HeldBy    string              `json:"held_by,omitempty"`
}

type unfollowResult struct {
	Stopped   bool `json:"stopped"`
	Remaining int  `json:"remaining"`
}

type followedWatch struct {
	WatchID   int64  `json:"watch_id"`
	Kind      string `json:"kind"`
	ChannelID string `json:"channel_id"`
	ThreadTS  string `json:"thread_ts,omitempty"`
	Owner     string `json:"owner,omitempty"`
	Created   int64  `json:"created"`
}

type followsResult struct {
	Session string          `json:"session"`
	Watches []followedWatch `json:"watches"`
}

type whoami struct {
	identity
	Username string `json:"username"`
	Socket   string `json:"socket"`
}

func newWhoami(id identity, socket string) whoami {
	id.Config.GitHub, id.Config.Buildkite = id.Config.GitHub.redacted(), id.Config.Buildkite.redacted()
	id.Config.Pictures.Secret = ""
	return whoami{identity: id, Username: id.username(), Socket: socket}
}

func (a *app) register(s *daemon.Server) {
	register := func(op daemon.Op, h daemon.HandlerFunc) { s.Register(op, timedOp(op, h)) }
	a.channelState = func(hc daemon.HandlerCtx, subjectID string) daemon.ChannelState {
		return s.ChannelState(hc, subjectID, channelConsumer)
	}
	register(opSessionStart, a.handleSessionStart)
	register(opPreCompact, a.handlePreCompact)
	register(opLogin, a.handleLogin)
	register(opReload, a.handleReload)
	register(opWhoami, a.handleWhoami)
	register(opSend, a.handlePost(false))
	register(opReply, a.handlePost(true))
	register(opReact, a.handleReaction(actionReact, "already_reacted", slackAPI.AddReactionContext))
	register(opUnreact, a.handleReaction(actionUnreact, "no_reaction", slackAPI.RemoveReactionContext))
	register(opPin, a.handlePin)
	register(opPickup, a.handlePickup)
	register(opStream, a.handleStream)
	register(opEdit, a.handleEdit)
	register(opDelete, a.handleDelete)
	register(opApplyRead, a.handleApplyRead)
	register(opApplyChange, a.handleApplyChange)
	register(opThread, a.handleThread)
	register(opHistory, a.handleHistory)
	register(opFile, a.handleFile)
	register(opChannels, a.handleChannels)
	register(opUsers, a.handleUsers)
	register(opDMPeer, a.handleDMPeer)
	register(opChannelInfo, a.handleChannelInfo)
	register(opDMOwed, a.handleDMOwed)
	register(opDriveCards, a.handleDriveCards)
	register(opCanvas, a.handleCanvas)
	register(opRedrawPRCards, a.handleRedrawPRCards)
	register(opDrawPRLines, a.handleDrawPRLines)
	register(opFollow, a.handleFollow)
	register(opHoldDelivery, a.handleHoldDelivery)
	register(opUnfollow, a.handleUnfollow)
	register(opFollows, a.handleFollows)
	register(opThreadSeen, a.handleThreadSeen)
	register(opDMStatus, a.handleDMStatus)
	register(opOperatorChan, a.handleOperatorChannel)
	register(opCardAnswer, a.handleCardAnswer)
	register(opCardFold, a.handleCardFold)
	register(opCardReopen, a.handleCardReopen)
	register(opDMRelay, a.handleDMRelay)
	register(opWithdrawPRCard, a.handleWithdrawPRCard)
	register(opMoveCard, a.handleMoveCard)
	register(opRevoke, a.handleRevoke)
	register(opAgentSubject, a.handleAgentSubject)
	register(opChannelCreate, a.handleChannel(approveCreate, createChannel))
	register(opChannelArchive, a.handleChannel(approveArchive, a.archiveChannel))
	register(opChannelInvite, a.handleChannel(approveInvite, a.inviteToChannel))
	register(opChannelTopic, a.handleTopicOrRename(a.handleChannel(approveTopic, a.setChannelTopic)))
	register(opChannelJoin, a.handleChannel(approveJoin, a.joinChannel))
	register(opGrants, a.handleGrants)
	register(opAnswers, a.handleAnswers)
	register(opRooms, a.handleRooms)
	register(opPermissionReads, a.handlePermissionReads)
	register(opPermissionRequest, a.handlePermissionRequest)
}

func ok(v any) daemon.Reply {
	body, err := json.Marshal(v)
	if err != nil {
		return fail(err.Error())
	}
	return daemon.Reply{OK: true, Body: body}
}

func fail(msg string) daemon.Reply { return daemon.Reply{OK: false, Error: msg} }

var sinceTSPattern = regexp.MustCompile(`^\d{10}(\.\d{1,6})?$`)

var bodyFields = sync.OnceValue(func() []string {
	var names []string
	for _, t := range []reflect.Type{reflect.TypeFor[opBody](), reflect.TypeFor[ticketSpend]()} {
		for i := range t.NumField() {
			if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
})

func refuseUnknownFields(hc daemon.HandlerCtx) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(hc.Env.Body, &fields); err != nil {
		return fmt.Errorf("bad %s body: %w", hc.Env.Op, err)
	}
	for _, key := range slices.Sorted(maps.Keys(fields)) {
		if !slices.Contains(bodyFields(), key) {
			return fmt.Errorf("%s takes no field %q, and never reads past one it does not know; name the conversation as channel_id", hc.Env.Op, key)
		}
	}
	return nil
}

func decodeBody(hc daemon.HandlerCtx) (opBody, error) {
	var b opBody
	if len(hc.Env.Body) == 0 {
		return b, nil
	}
	if err := json.Unmarshal(hc.Env.Body, &b); err != nil {
		return b, fmt.Errorf("bad %s body: %w", hc.Env.Op, err)
	}
	err := b.fillFromPermalink()
	return b, err
}

func (a *app) decodeRequest(hc daemon.HandlerCtx) (context.Context, opBody, func(), error) {
	b, err := decodeBody(hc)
	if err != nil {
		return nil, b, nil, err
	}
	ctx, err := withRequest(withPostWarnings(hc.Ctx), b)
	if err != nil || b.RequestKey == "" {
		return ctx, b, func() {}, err
	}
	return ctx, b, a.requests.take(b.RequestKey), nil
}

func (b *opBody) fillFromPermalink() error {
	if b.URL == "" {
		return nil
	}
	ref, err := parsePermalink(b.URL)
	if err != nil {
		return err
	}
	if b.ChannelID == "" {
		b.ChannelID = ref.channelID
	}
	if b.TS == "" {
		b.TS = ref.ts
	}
	if b.ThreadTS == "" {
		b.ThreadTS = ref.threadTS
	}
	if b.FileID == "" {
		b.FileID = ref.fileID
	}
	return nil
}

type permalinkRef struct {
	channelID string
	ts        string
	threadTS  string
	fileID    string
}

func parsePermalink(raw string) (permalinkRef, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return permalinkRef{}, fmt.Errorf("parse Slack url %q: %w", raw, err)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 3 && parts[0] == "files" {
		return permalinkRef{fileID: parts[2]}, nil
	}
	if len(parts) < 2 || parts[0] != "archives" {
		return permalinkRef{}, fmt.Errorf("not a Slack archives or files url: %q", raw)
	}
	ref := permalinkRef{channelID: parts[1]}
	if len(parts) > 2 {
		digits, found := strings.CutPrefix(parts[2], "p")
		if !found || len(digits) <= 6 {
			return permalinkRef{}, fmt.Errorf("not a Slack message url: %q", raw)
		}
		ref.ts = digits[:len(digits)-6] + "." + digits[len(digits)-6:]
		ref.threadTS = ref.ts
	}
	if thread := u.Query().Get("thread_ts"); thread != "" {
		ref.threadTS = thread
	}
	return ref, nil
}

func (b opBody) skipsWatch(id identity, channelID string) bool {
	return b.NoWatch && channelID != id.DMChannelID
}

func (b opBody) messageThread() string {
	if b.ThreadTS == b.TS {
		return ""
	}
	return b.ThreadTS
}

func messageThreadOf(ctx context.Context, api slackAPI, channelID string, b opBody) (string, error) {
	if thread := b.messageThread(); thread != "" {
		return thread, nil
	}
	msgs, _, _, err := api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: channelID, Timestamp: b.TS, Limit: 1})
	if err != nil {
		return "", fmt.Errorf("read the thread of message %s: %w", b.TS, err)
	}
	for _, m := range msgs {
		if m.Timestamp == b.TS && m.ThreadTimestamp != "" && m.ThreadTimestamp != b.TS {
			return m.ThreadTimestamp, nil
		}
	}
	return "", nil
}

type sessionStartBody struct {
	Source        string `json:"source"`
	CursorAgentID string `json:"cursor_agent_id,omitempty"`
}

type sessionStartResult struct {
	WatchesBack int64 `json:"watches_back"`
}

func (a *app) handleSessionStart(hc daemon.HandlerCtx) daemon.Reply {
	var b sessionStartBody
	if len(hc.Env.Body) > 0 {
		if err := json.Unmarshal(hc.Env.Body, &b); err != nil {
			return fail(fmt.Sprintf("bad %s body: %v", hc.Env.Op, err))
		}
	}
	sub, resumed, err := hc.Subjects.Start(hc.Ctx, hc.Window, hc.Scope, "", lifecycle, false)
	if err != nil {
		return fail(err.Error())
	}
	a.poller.steer.bind(sub.ID, hc.Env.Session, b.CursorAgentID)
	if b.Source != "compact" && a.poller.endCompacting(hc.Ctx, sub.ID) {
		a.poller.log.Printf("session %s started again with source %q while marked compacting", hc.Env.Session, b.Source)
	}
	var res sessionStartResult
	if resumed {
		if res.WatchesBack, err = a.watchesBack(hc.Ctx, hc.DB, sub.ID); err != nil {
			return fail(err.Error())
		}
	}
	reply := ok(res)
	reply.SubjectID, reply.HTTPPort = sub.ID, hc.HTTPPort
	return reply
}

func (a *app) watchesBack(ctx context.Context, db *sql.DB, subjectID string) (int64, error) {
	id, err := loadIdentity(ctx, db)
	if errors.Is(err, errNoIdentity) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	back, err := reviveWatches(ctx, db, subjectID, id.DMChannelID)
	if err != nil || len(back) == 0 {
		return 0, err
	}
	keys := make([]cursorKey, 0, len(back))
	for _, w := range back {
		if w.Kind == kindDM {
			a.poller.reconcileAll()
		}
		keys = append(keys, cursorKey{w.ChannelID, w.ThreadTS})
	}
	a.poller.nudge(keys...)
	return int64(len(back)), nil
}

func reviveWatches(ctx context.Context, db *sql.DB, subjectID, dmChannelID string) ([]watch, error) {
	rows, err := db.QueryContext(ctx, `UPDATE watches SET status = 'active' WHERE id IN (
		SELECT MAX(o.id) FROM watches o
		WHERE o.subject_id = ? AND o.owner_agent_id = ? AND o.status = 'orphaned'
			AND NOT EXISTS (SELECT 1 FROM watches a WHERE a.subject_id = o.subject_id AND a.owner_agent_id = o.owner_agent_id
				AND a.kind = o.kind AND a.channel_id = o.channel_id AND a.thread_ts = o.thread_ts AND a.status = 'active')
			AND NOT (o.kind = 'channel' AND o.channel_id = ? AND EXISTS (SELECT 1 FROM watches h
				WHERE h.channel_id = o.channel_id AND h.thread_ts = '' AND h.kind = 'channel' AND h.status = 'active'))
		GROUP BY o.kind, o.channel_id, o.thread_ts) RETURNING kind, channel_id, thread_ts`, subjectID, agent.TopLevel, dmChannelID)
	if err != nil {
		return nil, fmt.Errorf("bring back watches: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var back []watch
	for rows.Next() {
		var w watch
		if err := rows.Scan(&w.Kind, &w.ChannelID, &w.ThreadTS); err != nil {
			return nil, fmt.Errorf("scan a watch brought back: %w", err)
		}
		back = append(back, w)
	}
	return back, rows.Err()
}

func (a *app) handleLogin(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.Token == "" || b.Email == "" || b.RepoRoot == "" {
		return fail("login needs a token, an email, and a repo_root")
	}
	if err := b.Config.validate(); err != nil {
		return fail("login: " + err.Error())
	}
	if b.Config.Avatars.enabled() && (b.AvatarKey == "" || b.AvatarSec == "") {
		return fail("login needs an avatar_key_id and an avatar_secret when the config sets [avatars]")
	}
	if b.Config.Pictures.enabled() && (b.Config.Pictures.KeyID == "" || b.Config.Pictures.Secret == "") {
		return fail("login needs the picture bucket's key when the config sets [pictures]")
	}
	id, err := resolveIdentity(hc.Ctx, a.newAPI(b.Token), b.Token, b.Email, a.now())
	if err != nil {
		return fail(fmt.Sprintf("login: %s", errorCode(err)))
	}
	id.SocketURL, id.RepoRoot, id.OrcaPath, id.CaptHookPath = b.SocketURL, b.RepoRoot, b.OrcaPath, b.CaptHook
	id.AvatarKeyID, id.AvatarSecret, id.Config = b.AvatarKey, b.AvatarSec, b.Config
	if id.AvatarURL, err = a.avatar(hc.Ctx, id); err != nil {
		return fail(fmt.Sprintf("login: agent avatar: %v", err))
	}
	if err := saveIdentity(hc.Ctx, hc.DB, id); err != nil {
		return fail(err.Error())
	}
	a.cards.usePictures(id.Config.Pictures)
	a.poller.steer.configure(id.Config.Cursor)
	a.poller.reconcileAll()
	a.socket.restart()
	a.shortcuts.spawn(a.warmPermissionCaches)
	return ok(newWhoami(id, a.socket.status()))
}

func (a *app) handleReload(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if err := b.Config.validate(); err != nil {
		return fail("reload: " + err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	if b.Config.Avatars.enabled() && (id.AvatarKeyID == "" || id.AvatarSecret == "") {
		return fail("reload: the config sets [avatars], and the last login read no avatar key: run `cc-slack login`")
	}
	b.Config.Pictures.KeyID, b.Config.Pictures.Secret = id.Config.Pictures.KeyID, id.Config.Pictures.Secret
	if b.Config.Pictures.enabled() && b.Config.Pictures.KeyID == "" {
		return fail("reload: the config sets [pictures], and the last login read no picture key: run `cc-slack login`")
	}
	avatarsChanged := b.Config.Avatars != id.Config.Avatars
	id.Config = b.Config
	if avatarsChanged {
		if id.AvatarURL, err = a.avatar(hc.Ctx, id); err != nil {
			return fail(fmt.Sprintf("reload: agent avatar: %v", err))
		}
	}
	if err := saveIdentity(hc.Ctx, hc.DB, id); err != nil {
		return fail(err.Error())
	}
	a.cards.usePictures(id.Config.Pictures)
	a.poller.steer.configure(id.Config.Cursor)
	a.poller.reconcileAll()
	a.socket.restart()
	return ok(newWhoami(id, a.socket.status()))
}

func (a *app) handleWhoami(hc daemon.HandlerCtx) daemon.Reply {
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	return ok(newWhoami(id, a.socket.status()))
}

func (a *app) handlePost(requireThread bool) daemon.HandlerFunc {
	return func(hc daemon.HandlerCtx) daemon.Reply {
		ctx, b, done, err := a.decodeRequest(hc)
		if err != nil {
			return fail(err.Error())
		}
		defer done()
		hc.Ctx = ctx
		extra, err := checkPost(b, hc.Env.Op, requireThread)
		if err != nil {
			return fail(err.Error())
		}
		sub, _, err := hc.Subjects.Start(hc.Ctx, hc.Window, hc.Scope, "", lifecycle, false)
		if err != nil {
			return fail(err.Error())
		}
		a.poller.steer.bind(sub.ID, hc.Env.Session, b.CursorAgentID)
		id, err := loadIdentity(hc.Ctx, hc.DB)
		if err != nil {
			return fail(fallback(actionWrite, err))
		}
		id.Agent = b.Agent
		api := a.newAPI(id.Token)
		channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
		if err != nil {
			return fail(fallback(actionWrite, err))
		}
		texts, crowded := b.pagesIn(id, channelID, a.cards.drawsIn(channelID, b.ThreadTS, ""))
		if err := cmp.Or(a.refuseWaitsWithoutCard(id, channelID, b), a.refuseCardCopies(id, channelID, b), crowded); err != nil {
			return fail(err.Error())
		}
		w := write{action: approvePost, named: b.ChannelID, channelID: channelID, threadTS: b.ThreadTS, text: b.Text}
		ticket, replay, err := a.authorize(hc, api, id, b.ticketSpend, w)
		if err != nil {
			return fail(err.Error())
		}
		if replay != nil {
			return a.replayedPost(hc, sub.ID, *replay)
		}
		blocks, render, err := postBlocks(b)
		if err != nil {
			return fail(a.handBack(hc.Ctx, hc.DB, id, b.ticketSpend, ticket, false, err.Error()))
		}
		if err := a.claimReceipt(hc.Ctx, hc.DB, ticket, w); err != nil {
			return fail(err.Error())
		}
		pages, linked := a.linkedPages(hc.Ctx, id, hc.Env.Scope, channelID, b, texts, blocks)
		tap, err := a.tapCardsFirst(hc.Ctx, id, hc.Env.Scope, channelID, b.ThreadTS, b, linked)
		if err != nil {
			return fail(a.handBack(hc.Ctx, hc.DB, id, b.ticketSpend, ticket, true, err.Error()))
		}
		pages[0] = a.laidOut(id, channelID, b.ThreadTS, pages[0], b.Files, render)
		first := pages[0]
		var res postResult
		err = a.writeAndRetry(hc.Ctx, api, id, channelID, func() (err error) {
			res, err = postAs(atStep(hc.Ctx, "post"), api, hc.DB, a.avatar, a.poller.log, a.now(), id, channelID, b.ThreadTS, first.text, first.blocks, b.Files, first.options(extra)...)
			return err
		})
		if err != nil {
			return a.failedPost(hc, sub.ID, id, b, ticket, channelID, pages, a.outsideDM(hc.Ctx, id, channelID, err))
		}
		res.Posted = true
		res.ThreadTS = cmp.Or(b.ThreadTS, res.TS)
		a.wrote(hc.Ctx, res.ChannelID, res.ThreadTS)
		a.drewLinks(hc.Ctx, hc.DB, id, first.draw, res)
		res.TicketID = ticket.ID
		r := receipt{TicketID: ticket.ID, ChannelID: res.ChannelID, TS: res.TS, Permalink: res.Permalink}
		if ticket.once() {
			if err := a.saveReceipt(hc.Ctx, hc.DB, r); err != nil {
				return fail(fmt.Sprintf("posted %s but could not record its receipt, so do not resend: %v", res.Permalink, err))
			}
		}
		shown, err := a.sendLinkPages(hc, sub.ID, id, res, b, pages, render)
		if err != nil {
			return fail(fmt.Sprintf("posted %s, so do not post it again, but its next page failed: %v", res.Permalink, err))
		}
		res.PagePermalink = strings.Join(shown, " ")
		a.answered(hc.Ctx, id, res.ChannelID, b.ThreadTS, res.TS)
		post := cardRef{res.ChannelID, res.ThreadTS, res.TS}
		drawn, undrawn := a.placeTapCards(hc.Ctx, hc.DB, sub, id, post, tap)
		notePostWarning(hc.Ctx, a.undrawnWarning(id, post, tap.settles, undrawn))
		res.CardTS, res.CardPermalink = drawn.named(id)
		res.Warning = postWarningsIn(hc.Ctx)
		if b.skipsWatch(id, res.ChannelID) {
			return ok(res)
		}
		if r.WatchID, err = a.watchPostThread(hc.Ctx, hc.DB, sub.ID, res.ChannelID, res.ThreadTS, res.TS); err != nil {
			r.WatchError = err.Error()
		}
		res.WatchID, res.Watched, res.WatchError = r.WatchID, r.WatchID != 0, r.WatchError
		if ticket.once() {
			if err := a.attachWatchReceipt(hc.Ctx, hc.DB, r); err != nil {
				res.WatchError = err.Error()
			}
		}
		return ok(a.reportChannel(hc, sub.ID, res))
	}
}

func (a *app) failedPost(hc daemon.HandlerCtx, subjectID string, id identity, b opBody, ticket hookTicket, channelID string, pages []linkedPage, botErr error) daemon.Reply {
	if !resendsAsUser(botErr) || len(b.Files) > 0 || len(pages) > 1 || len(pages[0].more) > 0 {
		return fail(a.slackFailed(hc, id, b.ticketSpend, ticket, actionWrite, botErr))
	}
	text, blocks := fitText(withoutHidden(pages[0].text), pages[0].blocks)
	tool := cmp.Or(id.Agent, defaultAgent)
	mark := fmt.Sprintf("_(%s's %s)_", cmp.Or(id.FirstName, id.name()), strings.ToUpper(tool[:1])+tool[1:])
	opts := []slack.MsgOption{textOption(mark + " " + text), slack.MsgOptionDisableLinkUnfurl()}
	if b.ThreadTS != "" {
		opts = append(opts, slack.MsgOptionTS(b.ThreadTS))
	}
	if len(blocks) > 0 {
		opts = append(opts, slack.MsgOptionBlocks(append([]slack.Block{slack.NewContextBlock("", slack.NewTextBlockObject(slack.MarkdownType, mark, false, false))}, blocks...)...))
	}
	var ch, ts string
	err := a.asUser(hc.Ctx, id, botErr, func(user slackAPI) (err error) {
		ch, ts, err = user.PostMessageContext(hc.Ctx, channelID, opts...)
		return err
	})
	if err != nil {
		return fail(a.slackFailed(hc, id, b.ticketSpend, ticket, actionWrite, err))
	}
	postRecorder(hc.Ctx, hc.DB, a.poller.log)(ch, ts)
	res := postResult{ChannelID: ch, TS: ts, ThreadTS: cmp.Or(b.ThreadTS, ts), Permalink: id.permalink(ch, ts, b.ThreadTS), TicketID: ticket.ID, Posted: true, AsUser: true}
	a.wrote(hc.Ctx, res.ChannelID, res.ThreadTS)
	a.answered(hc.Ctx, id, ch, b.ThreadTS, ts)
	if ticket.once() {
		if err := a.saveReceipt(hc.Ctx, hc.DB, receipt{TicketID: ticket.ID, ChannelID: ch, TS: ts, Permalink: res.Permalink}); err != nil {
			return fail(fmt.Sprintf("posted %s as you but could not record its receipt, so do not resend: %v", res.Permalink, err))
		}
	}
	return ok(a.reportChannel(hc, subjectID, res))
}

type linkedPage struct {
	text     string
	blocks   []slack.Block
	more     [][]slack.Block
	previews []slack.Attachment
	draw     linkDraw
}

func (a *app) linkedPages(ctx context.Context, id identity, scope, channelID string, b opBody, texts []string, blocks []slack.Block) ([]linkedPage, []string) {
	texts, _ = a.linkPRs(ctx, id, scope, texts...)
	pages := make([]linkedPage, len(texts))
	pages[0].blocks = blocks
	for i, text := range texts {
		pages[i].text, pages[i].previews = a.linkPreviews(ctx, id, channelID, text, nil)
	}
	return pages, a.linkedTapPRs(b, texts...)
}

func (a *app) laidOut(id identity, channelID, threadTS string, page linkedPage, files []string, render bool) linkedPage {
	page.draw = a.linkDraw(id, channelID, threadTS, page.text, page.blocks, files)
	page.text, page.blocks = eachText(page.text, page.blocks, page.draw.marked)
	if !render {
		return page
	}
	var rendered [][]slack.Block
	page.text, rendered = textPages(withoutHidden(page.text), cardMaxPageBlock-len(files))
	page.blocks, page.more = rendered[0], rendered[1:]
	return page
}

func (p linkedPage) options(extra []slack.MsgOption) []slack.MsgOption {
	return p.draw.options(append(extra, slack.MsgOptionAttachments(p.previews...)))
}

func (a *app) postMore(ctx context.Context, db *sql.DB, id identity, channelID, thread string, page linkedPage) error {
	for n, blocks := range page.more {
		if _, err := a.send(substep(ctx, fmt.Sprintf("more:%d", n+1)), db, id, channelID, thread, page.text, blocks, nil, page.draw.options(nil)...); err != nil {
			return err
		}
	}
	return nil
}

func (a *app) sendLinkPages(hc daemon.HandlerCtx, subjectID string, id identity, first postResult, b opBody, pages []linkedPage, render bool) ([]string, error) {
	if err := a.postMore(atStep(hc.Ctx, "post"), hc.DB, id, first.ChannelID, first.ThreadTS, pages[0]); err != nil {
		return nil, err
	}
	shown := make([]string, 0, len(pages)-1)
	for n, page := range pages[1:] {
		res, err := a.post(atStep(hc.Ctx, fmt.Sprintf("page:%d", n+1)), hc.DB, id, first.ChannelID, b.ThreadTS, page, nil, render)
		if err != nil {
			return shown, err
		}
		if b.ThreadTS == "" && !b.skipsWatch(id, first.ChannelID) {
			if _, err := a.watchPostThread(hc.Ctx, hc.DB, subjectID, res.ChannelID, res.TS, res.TS); err != nil {
				a.poller.log.Printf("page %s goes unwatched: %v", res.Permalink, err)
			}
		}
		shown = append(shown, res.Permalink)
	}
	return shown, nil
}

func (a *app) replayedPost(hc daemon.HandlerCtx, subjectID string, replay receipt) daemon.Reply {
	res := replay.result(true)
	posted, err := parsePermalink(res.Permalink)
	if err != nil {
		return fail(err.Error())
	}
	res.ThreadTS = posted.threadTS
	return ok(a.reportChannel(hc, subjectID, res))
}

func checkPost(b opBody, op daemon.Op, requireThread bool) ([]slack.MsgOption, error) {
	if b.ChannelID == "" || (b.Text == "" && len(b.Files) == 0) {
		return nil, fmt.Errorf("%s needs channel_id and text or files (or a Slack url)", op)
	}
	if requireThread && b.ThreadTS == "" {
		return nil, errors.New("reply needs thread_ts (or a Slack message url)")
	}
	if !b.Broadcast {
		return nil, nil
	}
	if b.ThreadTS == "" {
		return nil, errors.New("broadcast needs thread_ts (or a Slack message url)")
	}
	return []slack.MsgOption{slack.MsgOptionBroadcast()}, nil
}

func (a *app) reportChannel(hc daemon.HandlerCtx, subjectID string, res postResult) postResult {
	if res.Watched {
		res.Channel = a.channelState(hc, subjectID)
	}
	return res
}

func (a *app) followChannel(hc daemon.HandlerCtx, subjectID, owner string) daemon.ChannelState {
	if owner != agent.TopLevel {
		return ""
	}
	return a.channelState(hc, subjectID)
}

func (a *app) watchPostThread(ctx context.Context, db *sql.DB, subjectID, channelID, threadTS, postTS string) (int64, error) {
	if existing, _, found, err := activeWatch(ctx, db, subjectID, agent.TopLevel, channelID, threadTS); err != nil || found {
		return existing, err
	}
	watchID, _, err := insertWatch(ctx, db, subjectID, agent.TopLevel, kindThread, channelID, threadTS, postTS, a.now())
	if err != nil {
		return 0, err
	}
	a.poller.nudge(cursorKey{channelID, threadTS})
	return watchID, nil
}

func (a *app) post(ctx context.Context, db *sql.DB, id identity, channelID, threadTS string, page linkedPage, files []string, render bool) (postResult, error) {
	page = a.laidOut(id, channelID, threadTS, page, files, render)
	res, err := a.send(ctx, db, id, channelID, threadTS, page.text, page.blocks, files, page.options(nil)...)
	if err != nil {
		return res, err
	}
	a.drewLinks(ctx, db, id, page.draw, res)
	if err := a.postMore(ctx, db, id, channelID, cmp.Or(threadTS, res.TS), page); err != nil {
		return res, fmt.Errorf("posted the start of this reply at %s, but its next page failed: %w", res.Permalink, err)
	}
	return res, nil
}

func (a *app) send(ctx context.Context, db *sql.DB, id identity, channelID, threadTS, text string, blocks []slack.Block, files []string, extra ...slack.MsgOption) (postResult, error) {
	blocks = fitHeaders(blocks)
	if err := checkBlocks(blocks); err != nil {
		return postResult{}, err
	}
	res, err := postAs(ctx, a.newAPI(id.Token), db, a.avatar, a.poller.log, a.now(), id, channelID, threadTS, text, blocks, files, extra...)
	if err == nil && threadTS != "" {
		a.wrote(ctx, res.ChannelID, threadTS)
	}
	return res, err
}

func (a *app) answered(ctx context.Context, id identity, channelID, threadTS, ts string) {
	if threadTS == "" || !slices.Contains(id.operatorChannelIDs(), channelID) {
		return
	}
	if err := a.owed.answeredIn(ctx, threadTS, ts); err != nil {
		notePostWarning(ctx, fmt.Sprintf("the post went out, but the replies above it in its thread are still owed: %v", err))
	}
}

func (a *app) wrote(ctx context.Context, channelID, threadTS string) {
	if err := a.cache.invalidate(ctx, channelID, threadTS); err != nil {
		a.poller.log.Printf("%v", err)
	}
	a.rooms.dirtyThread(channelID, threadTS)
}

func postAs(ctx context.Context, api slackAPI, db *sql.DB, publish avatarPublisher, logger *log.Logger, now time.Time, id identity, channelID, threadTS, text string, blocks []slack.Block, files []string, extra ...slack.MsgOption) (postResult, error) {
	id, err := refreshProfile(ctx, api, db, publish, id, now)
	if err != nil {
		logger.Printf("refresh profile: %v", err)
	}
	ch, ts, err := postMessage(ctx, api, db, logger, id, channelID, threadTS, withoutHidden(text), blocks, files, extra...)
	if err != nil {
		return postResult{}, err
	}
	return postResult{ChannelID: ch, TS: ts, Permalink: id.permalink(ch, ts, threadTS)}, nil
}

func postMessage(ctx context.Context, api slackAPI, db *sql.DB, logger *log.Logger, id identity, channelID, threadTS, text string, blocks []slack.Block, files []string, extra ...slack.MsgOption) (string, string, error) {
	metadata := docCards(ctx, api, logger, id.Config.DocCards, channelID, text)
	if metadata == nil {
		metadata = []slack.MsgOption{id.authorMetadata()}
	}
	extra = append(metadata, extra...)
	record := postRecorder(ctx, db, logger)
	ch, ts, err := publish(ctx, api, record, id, channelID, threadTS, text, blocks, files, extra...)
	if err != nil {
		return "", "", err
	}
	record(ch, ts)
	return ch, ts, nil
}

func postRecorder(ctx context.Context, db *sql.DB, logger *log.Logger) func(channelID, ts string) {
	return func(channelID, ts string) {
		if _, err := db.ExecContext(ctx, `INSERT OR IGNORE INTO posts(channel_id, ts) VALUES (?, ?)`, channelID, ts); err != nil {
			logger.Printf("record post %s/%s, the poller may route it back: %v", channelID, ts, err)
		}
	}
}

func ownPost(ctx context.Context, db *sql.DB, channelID, ts string) (bool, error) {
	var one int
	err := db.QueryRowContext(ctx, `SELECT 1 FROM posts WHERE channel_id = ? AND ts = ?`, channelID, ts).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check own post %s/%s: %w", channelID, ts, err)
	}
	return true, nil
}

func publish(ctx context.Context, api slackAPI, record func(channelID, ts string), id identity, channelID, threadTS, text string, blocks []slack.Block, files []string, extra ...slack.MsgOption) (string, string, error) {
	if len(files) == 0 {
		text, blocks = fitText(text, blocks)
		text, blocks = eachText(text, blocks, func(t string) string { return threadParentAsWords(t, channelID, threadTS) })
		opts := id.postOptions(text, threadTS, extra...)
		if len(blocks) > 0 {
			opts = append(opts, slack.MsgOptionBlocks(blocks...))
		}
		return api.PostMessageContext(ctx, channelID, opts...)
	}
	images, err := allImages(files)
	if err != nil {
		return "", "", err
	}
	if images {
		return postImages(ctx, api, record, id, channelID, threadTS, text, blocks, files)
	}
	return shareFiles(ctx, api, id, channelID, threadTS, text, files)
}

var freshPosts atomic.Int64

func eachText(text string, blocks []slack.Block, rewrite func(string) string) (string, []slack.Block) {
	rewritten := make([]slack.Block, len(blocks))
	for i, block := range blocks {
		switch b := block.(type) {
		case *slack.SectionBlock:
			section := *b
			section.Text = rewriteTextObject(b.Text, rewrite)
			section.Fields = make([]*slack.TextBlockObject, len(b.Fields))
			for j, field := range b.Fields {
				section.Fields[j] = rewriteTextObject(field, rewrite)
			}
			rewritten[i] = &section
		case *slack.ContextBlock:
			line := *b
			line.ContextElements.Elements = make([]slack.MixedElement, len(b.ContextElements.Elements))
			for j, element := range b.ContextElements.Elements {
				if t, ok := element.(*slack.TextBlockObject); ok {
					element = rewriteTextObject(t, rewrite)
				}
				line.ContextElements.Elements[j] = element
			}
			rewritten[i] = &line
		default:
			rewritten[i] = block
		}
	}
	return rewrite(text), rewritten
}

func rewriteTextObject(t *slack.TextBlockObject, rewrite func(string) string) *slack.TextBlockObject {
	if t == nil {
		return nil
	}
	rewritten := *t
	rewritten.Text = rewrite(t.Text)
	return &rewritten
}

func threadParentAsWords(text, channelID, threadTS string) string {
	if threadTS == "" {
		return text
	}
	parent := func(link string) bool {
		ref, err := parsePermalink(link)
		return err == nil && ref.channelID == channelID && ref.ts == threadTS
	}
	return messageLinkMarkup.ReplaceAllStringFunc(text, func(markup string) string {
		found := messageLinkMarkup.FindStringSubmatch(markup)
		if !parent(cmp.Or(found[1], markup)) {
			return markup
		}
		return cmp.Or(strings.TrimSpace(found[2]), threadParentWords)
	})
}

func linksTo(text string, blocks []slack.Block, link *regexp.Regexp) bool {
	return link.MatchString(text) || slices.ContainsFunc(blockTexts(slack.Blocks{BlockSet: blocks}), link.MatchString)
}

var sayRefs = regexp.MustCompile("(?s)" + slackCode + `|\{(?:card|pr|order|record|answer|started|at):[^{}\s|]+(?:\|[^{}]+)?\}`)

func postBlocks(b opBody) (blocks []slack.Block, render bool, err error) {
	if blocks, err = checkMessage(b); err != nil || len(blocks) > 0 {
		return blocks, false, err
	}
	render, err = allImages(b.Files)
	return nil, render, err
}

func checkMessage(b opBody) ([]slack.Block, error) {
	if len(b.Blocks) > 0 && b.Text == "" {
		return nil, errors.New("blocks need text too: Slack shows the text in notifications and where blocks cannot render")
	}
	if err := checkAgent(b.Agent); err != nil {
		return nil, err
	}
	for _, found := range sayRefs.FindAllString(b.Text, -1) {
		if strings.HasPrefix(found, "{") {
			return nil, fmt.Errorf("%s is the drive's say syntax, which only say turns into a link, so Slack would show the braces raw: post it through say, or write the link as <url|words>", found)
		}
	}
	for _, raw := range b.TapPRs {
		if pr, ok := parseRef(raw); !ok || pr.Kind != refPR {
			return nil, fmt.Errorf("tap_prs takes pull request URLs, not %q", raw)
		}
	}
	blocks, err := parseBlocks(b.Blocks)
	if err != nil {
		return nil, err
	}
	return blocks, checkAttachments(b.Text, blocks, b.Files, b.Broadcast)
}

func (a *app) handleEdit(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" || b.TS == "" || b.Text == "" {
		return fail("edit needs channel_id, ts, and text (or a Slack url and text)")
	}
	blocks, err := checkMessage(b)
	if err != nil {
		return fail(err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionEdit, err))
	}
	if err := cmp.Or(a.refuseBlanking(id, b), refuseEditPastFive(id, b, a.cards.drawsIn(id.DMChannelID, cmp.Or(b.messageThread(), b.TS), b.TS)), a.refuseCardCopies(id, b.ChannelID, b)); err != nil {
		return fail(err.Error())
	}
	return a.changeOwnMessage(hc, b, approveEdit, actionEdit, func(ctx context.Context, api slackAPI, id identity, channelID, thread string) error {
		var fileIDs []string
		if len(b.Files) > 0 {
			files, err := uploadFiles(ctx, api, b.Files)
			if err != nil {
				return err
			}
			if err := api.ShareFilesContext(ctx, fileShare{files: files}); err != nil {
				return err
			}
			for _, file := range files {
				fileIDs = append(fileIDs, file.ID)
			}
		}
		texts, _ := a.linkPRs(ctx, id, hc.Env.Scope, withoutHidden(b.Text))
		key := cmp.Or(thread, b.TS)
		a.cards.mu.Lock()
		draw := a.cards.linkDrawIn(channelID, key, b.TS, texts[0], blocks, false)
		a.cards.mu.Unlock()
		if !draw.inline {
			draw.cards = nil
		}
		linked := linkedRefs(texts[0], blocks)
		text, blocks := eachText(texts[0], blocks, draw.marked)
		if len(blocks) == 0 && len(fileIDs) == 0 {
			var pages [][]slack.Block
			text, pages = textPages(text, cardMaxBlocks)
			blocks = slices.Concat(pages...)
		}
		text, blocks = eachText(text, blocks, func(t string) string { return threadParentAsWords(t, channelID, thread) })
		withFiles := slack.MsgOptionFileIDs(fileIDs)
		err := a.cards.editByHand(channelID, b.TS, func() error {
			if draw.inline {
				return changeMessage(ctx, api, channelID, b.TS, text, blocks, append(draw.options(nil), withFiles)...)
			}
			return updateMessage(ctx, api, channelID, b.TS, text, blocks, withFiles)
		})
		if err != nil {
			return err
		}
		a.cards.drew(channelID, key, b.TS, "", draw.cards, a.now())
		return a.cards.unlinkDropped(ctx, api, channelID, key, b.TS, linked, a.now())
	})
}

func (a *app) handleDelete(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" || b.TS == "" || b.Text != "" || len(b.Blocks) > 0 {
		return fail("delete needs channel_id and ts (or a Slack url), and no text or blocks")
	}
	return a.changeOwnMessage(hc, b, approveDelete, actionDelete, func(ctx context.Context, api slackAPI, _ identity, channelID, _ string) error {
		if _, _, err := api.DeleteMessageContext(ctx, channelID, b.TS); err != nil {
			return err
		}
		return a.owed.forget(ctx, b.TS)
	})
}

func (a *app) changeOwnMessage(hc daemon.HandlerCtx, b opBody, verb string, act action, change func(ctx context.Context, api slackAPI, id identity, channelID, thread string) error) daemon.Reply {
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(act, err))
	}
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(fallback(act, err))
	}
	thread, err := messageThreadOf(hc.Ctx, api, channelID, b)
	if err != nil {
		return fail(fallback(act, err))
	}
	w := write{action: verb, named: b.ChannelID, channelID: channelID, threadTS: thread, text: b.Text}
	ticket, replay, err := a.authorize(hc, api, id, b.ticketSpend, w)
	if err != nil {
		return fail(err.Error())
	}
	if replay != nil {
		return ok(replay.result(true))
	}
	if err := a.claimReceipt(hc.Ctx, hc.DB, ticket, w); err != nil {
		return fail(err.Error())
	}
	err = a.writeAndRetry(hc.Ctx, api, id, channelID, func() error {
		return change(hc.Ctx, api, id, channelID, thread)
	})
	if err != nil {
		return fail(a.slackFailed(hc, id, b.ticketSpend, ticket, act, err))
	}
	touched := thread
	if touched == "" {
		touched = b.TS
	}
	a.wrote(hc.Ctx, channelID, touched)
	r := receipt{TicketID: ticket.ID, ChannelID: channelID, TS: b.TS, Permalink: id.permalink(channelID, b.TS, thread)}
	if !ticket.once() {
		return ok(r.result(false))
	}
	if err := a.saveReceipt(hc.Ctx, hc.DB, r); err != nil {
		return fail(fmt.Sprintf("made %s of %s but could not record its receipt, so do not resend: %v", w.target(), r.Permalink, err))
	}
	return ok(r.result(false))
}

func channelWrite(action string, b opBody) (write, error) {
	w := write{action: action, named: b.ChannelID}
	switch action {
	case approveCreate:
		if b.Name == "" {
			return w, errors.New("channel-create needs name")
		}
		w.named, w.text = b.Name, b.Name
		return w, nil
	case approveInvite:
		if len(b.Users) == 0 {
			return w, errors.New("channel-invite needs users")
		}
		w.users = slices.Sorted(slices.Values(b.Users))
	case approveTopic:
		if b.Topic == "" {
			return w, errors.New("channel-topic needs topic")
		}
		w.text = b.Topic
	}
	if b.ChannelID == "" {
		return w, fmt.Errorf("channel-%s needs channel_id (or a Slack url)", action)
	}
	return w, nil
}

type channelCall func(ctx context.Context, api slackAPI, id identity, w write) (string, error)

func (a *app) handleChannel(action string, call channelCall) daemon.HandlerFunc {
	return func(hc daemon.HandlerCtx) daemon.Reply {
		b, err := decodeBody(hc)
		if err != nil {
			return fail(err.Error())
		}
		w, err := channelWrite(action, b)
		if err != nil {
			return fail(err.Error())
		}
		id, err := loadIdentity(hc.Ctx, hc.DB)
		if err != nil {
			return fail(fallback(actionChannel, err))
		}
		api := a.newAPI(id.Token)
		if w.channelID, err = conversationID(hc.Ctx, api, id, b.ChannelID); err != nil {
			return fail(fallback(actionChannel, err))
		}
		ticket, replay, err := a.authorize(hc, api, id, b.ticketSpend, w)
		if err != nil {
			return fail(err.Error())
		}
		if replay != nil {
			return ok(replay.channelResult(true))
		}
		if err := a.claimReceipt(hc.Ctx, hc.DB, ticket, w); err != nil {
			return fail(err.Error())
		}
		channelID, err := call(hc.Ctx, api, id, w)
		if err != nil {
			return fail(a.slackFailed(hc, id, b.ticketSpend, ticket, actionChannel, err))
		}
		r := receipt{TicketID: ticket.ID, ChannelID: channelID, TS: formatTS(a.now()), Permalink: id.channelLink(channelID)}
		if !ticket.once() {
			return ok(r.channelResult(false))
		}
		if err := a.saveReceipt(hc.Ctx, hc.DB, r); err != nil {
			return fail(fmt.Sprintf("made %s but could not record its receipt, so do not resend: %v", w.target(), err))
		}
		return ok(r.channelResult(false))
	}
}

func createChannel(ctx context.Context, api slackAPI, _ identity, w write) (string, error) {
	ch, err := api.CreateConversationContext(ctx, slack.CreateConversationParams{ChannelName: w.text, IsPrivate: w.private})
	if err != nil {
		return "", err
	}
	return ch.ID, nil
}

func (a *app) archiveChannel(ctx context.Context, api slackAPI, id identity, w write) (string, error) {
	err := a.writeAndRetry(ctx, api, id, w.channelID, func() error { return api.ArchiveConversationContext(ctx, w.channelID) })
	if err != nil && errorCode(err) != "already_archived" {
		return "", err
	}
	return w.channelID, nil
}

func (a *app) inviteToChannel(ctx context.Context, api slackAPI, id identity, w write) (string, error) {
	err := a.writeAndRetry(ctx, api, id, w.channelID, func() error {
		_, err := api.InviteUsersToConversationContext(ctx, w.channelID, w.users...)
		return err
	})
	if err != nil && errorCode(err) != "already_in_channel" {
		return "", err
	}
	return w.channelID, nil
}

func (a *app) setChannelTopic(ctx context.Context, api slackAPI, id identity, w write) (string, error) {
	err := a.writeAndRetry(ctx, api, id, w.channelID, func() error {
		_, err := api.SetTopicOfConversationContext(ctx, w.channelID, w.text)
		return err
	})
	if err != nil {
		return "", err
	}
	return w.channelID, nil
}

func (a *app) joinChannel(ctx context.Context, api slackAPI, id identity, w write) (string, error) {
	_, _, _, err := api.JoinConversationContext(ctx, w.channelID)
	if err == nil {
		return w.channelID, nil
	}
	if code := errorCode(err); code != "channel_not_found" && code != "method_not_supported_for_channel_type" {
		return "", err
	}
	if err := a.inviteBot(ctx, id, w.channelID); err != nil {
		return "", inviteNeededError{channelID: w.channelID, inviteErr: err}
	}
	a.poller.log.Printf("invited the bot to %s as %s", w.channelID, id.UserID)
	return w.channelID, nil
}

func (a *app) handleRevoke(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.TicketID == "" {
		return fail("revoke needs ticket_id")
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionWrite, err))
	}
	if id.CaptHookPath == "" {
		return fail("capt-hook is not configured on this login; install capt-hook and rerun `cc-slack login`")
	}
	if _, err := a.captHook(hc.Ctx, id.CaptHookPath, "ticket", "revoke", b.TicketID); err != nil {
		return fail(fmt.Sprintf("revoke ticket %s: %v", b.TicketID, err))
	}
	return ok(ticketResult{TicketID: b.TicketID})
}

func updateMessage(ctx context.Context, api slackAPI, channelID, ts, text string, blocks []slack.Block, extra ...slack.MsgOption) error {
	return changeMessage(ctx, api, channelID, ts, text, blocks, append([]slack.MsgOption{slack.MsgOptionAttachments([]slack.Attachment{}...), slack.MsgOptionDisableLinkUnfurl()}, extra...)...)
}

func changeMessage(ctx context.Context, api slackAPI, channelID, ts, text string, blocks []slack.Block, extra ...slack.MsgOption) error {
	blocks = fitHeaders(blocks)
	if err := checkBlocks(blocks); err != nil {
		return err
	}
	text, blocks = fitText(text, blocks)
	_, _, _, err := api.UpdateMessageContext(ctx, channelID, ts, append([]slack.MsgOption{textOption(text), slack.MsgOptionBlocks(blocks...)}, extra...)...)
	return err
}

func (a *app) handleReaction(act action, settled string, apply func(slackAPI, context.Context, string, slack.ItemRef) error) daemon.HandlerFunc {
	return func(hc daemon.HandlerCtx) daemon.Reply {
		b, err := decodeBody(hc)
		if err != nil {
			return fail(err.Error())
		}
		name := strings.Trim(b.Name, ":")
		if b.ChannelID == "" || b.TS == "" || name == "" {
			return fail(fmt.Sprintf("%s needs channel_id, ts, and name (or a Slack url and name)", hc.Env.Op))
		}
		id, err := loadIdentity(hc.Ctx, hc.DB)
		if err != nil {
			return fail(fallback(act, err))
		}
		api := a.newAPI(id.Token)
		channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
		if err != nil {
			return fail(fallback(act, err))
		}
		ref := slack.ItemRef{Channel: channelID, Timestamp: b.TS}
		err = a.joinAndRetry(hc.Ctx, api, channelID, func() error { return apply(api, hc.Ctx, name, ref) })
		if resendsAsUser(err) && errorCode(err) != settled {
			err = a.asUser(hc.Ctx, id, err, func(user slackAPI) error { return apply(user, hc.Ctx, name, ref) })
		}
		if err != nil && errorCode(err) != settled {
			return fail(fallback(act, err))
		}
		if act == actionReact && answeringReactions[name] && slices.Contains(id.operatorChannelIDs(), channelID) {
			if err := a.owed.answer(hc.Ctx, b.TS); err != nil {
				return fail(err.Error())
			}
		}
		return ok(map[string]bool{"ok": true})
	}
}

func (a *app) handlePin(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" || b.TS == "" {
		return fail("pin needs channel_id and ts (or a Slack url)")
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionPin, err))
	}
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(fallback(actionPin, err))
	}
	if err := api.AddPinContext(hc.Ctx, channelID, slack.NewRefToMessage(channelID, b.TS)); err != nil && errorCode(err) != "already_pinned" {
		return fail(fallback(actionPin, err))
	}
	return ok(map[string]bool{"ok": true})
}

func (a *app) threadFor(ctx context.Context, db *sql.DB, channelID, threadTS string) daemon.Reply {
	id, err := loadIdentity(ctx, db)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	res, err := a.readThread(ctx, id, opBody{ChannelID: channelID, ThreadTS: threadTS}, defaultThreadLimit)
	if err != nil {
		return fail(threadReadFailure(err, channelID, id, threadTS))
	}
	return ok(res)
}

func (a *app) handleThread(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ThreadTS == "" {
		return fail("thread needs thread_ts (or a Slack url)")
	}
	if err := refuseUnknownFields(hc); err != nil {
		return fail(err.Error())
	}
	if b.SinceTS != "" && !sinceTSPattern.MatchString(b.SinceTS) {
		return fail(fmt.Sprintf("since_ts %q is not a Slack ts such as 1790210144.444179, or whole seconds such as 1790210144", b.SinceTS))
	}
	if b.Raw && b.TS == "" {
		return fail(rawNeedsTS)
	}
	if b.Addressed && b.TS == "" {
		return fail(addressedNeedsTS)
	}
	limit := b.Limit
	if limit <= 0 {
		limit = defaultThreadLimit
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	res, err := a.readThread(hc.Ctx, id, b, limit)
	if err != nil {
		return fail(threadReadFailure(err, b.ChannelID, id, b.ThreadTS))
	}
	if b.Addressed {
		if res.Addressed, err = a.readAddressed(hc.Ctx, hc.DB, id, res.ChannelID, b.ThreadTS, b.TS); err != nil {
			return fail(err.Error())
		}
	}
	return ok(res)
}

func (a *app) readThread(ctx context.Context, id identity, b opBody, limit int) (threadResult, error) {
	api := a.newAPI(id.Token)
	channelID, err := conversationID(ctx, api, id, cmp.Or(b.ChannelID, id.DMChannelID))
	if err != nil {
		return threadResult{}, err
	}
	reads := withoutRateWait(ctx)
	var msgs []slack.Message
	api, err = a.readJoinedOrAsUser(ctx, api, id, channelID, func(api slackAPI) (err error) {
		msgs, err = a.cache.repliesHolding(reads, api, channelID, b.ThreadTS, b.TS)
		return err
	})
	if err != nil {
		return threadResult{}, err
	}
	msgs, truncated := threadPage(msgs, b.SinceTS, limit)
	raw := map[string]json.RawMessage{}
	if b.Raw {
		if raw[b.TS], err = api.RawMessage(ctx, channelID, b.ThreadTS, b.TS); err != nil {
			return threadResult{}, err
		}
	}
	answers := a.cards.answersIn(channelID)
	out := make([]readMessage, 0, len(msgs))
	for _, m := range msgs {
		msg, err := a.readMessageOf(ctx, reads, api, id, m, raw[m.Timestamp])
		if err != nil {
			return threadResult{}, err
		}
		msg.Answer = answers[m.Timestamp]
		out = append(out, msg)
	}
	return threadResult{ChannelID: channelID, ThreadTS: b.ThreadTS, Messages: out, Truncated: truncated}, nil
}

func threadPage(msgs []slack.Message, sinceTS string, limit int) ([]slack.Message, bool) {
	if sinceTS == "" {
		return msgs[max(len(msgs)-limit, 0):], len(msgs) > limit
	}
	msgs = slices.DeleteFunc(slices.Clone(msgs), func(m slack.Message) bool { return !tsLess(sinceTS, m.Timestamp) })
	return msgs[:min(len(msgs), limit)], len(msgs) > limit
}

func (a *app) handleHistory(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.Query != "" || b.From != "" || b.After != "" || b.Before != "" {
		return a.searchMessages(hc, b)
	}
	if b.ChannelID == "" {
		return fail("history needs channel_id (or a Slack url)")
	}
	if b.Raw && b.TS == "" {
		return fail(rawNeedsTS)
	}
	limit := b.Limit
	if limit <= 0 {
		limit = defaultHistoryLimit
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(fallback(actionRead, err))
	}
	ctx, cancel := context.WithTimeout(hc.Ctx, historyBudget)
	defer cancel()
	var msgs []slack.Message
	var partial bool
	api, err = a.readJoinedOrAsUser(ctx, api, id, channelID, func(api slackAPI) (err error) {
		msgs, partial, err = fetchRecentTopLevel(ctx, api, channelID, limit)
		return err
	})
	if err != nil {
		return fail(readFailure(err, id))
	}
	raw := map[string]json.RawMessage{}
	if b.Raw {
		if raw[b.TS], err = api.RawMessage(ctx, channelID, b.TS, b.TS); err != nil {
			return fail(fallback(actionRead, err))
		}
	}
	out := make([]readMessage, 0, len(msgs))
	for _, m := range msgs {
		msg, err := a.readMessageOf(ctx, ctx, api, id, m, raw[m.Timestamp])
		if errors.Is(err, context.DeadlineExceeded) {
			partial = true
			break
		}
		if err != nil {
			return fail(fallback(actionRead, err))
		}
		out = append(out, msg)
	}
	return ok(historyResult{ChannelID: channelID, Messages: out, Partial: partial})
}

func (a *app) readMessageOf(ctx, shareCtx context.Context, api slackAPI, id identity, m slack.Message, raw json.RawMessage) (readMessage, error) {
	m = dashboardWords(id, m)
	files, err := messageFiles(ctx, api, m)
	if err != nil {
		return readMessage{}, err
	}
	return readMessage{
		TS: m.Timestamp, ThreadTS: m.ThreadTimestamp, User: m.User, UserName: a.cache.name(ctx, api, m),
		authorship: id.authorship(m), Dashboard: typedOnDashboard(m), Text: ownText(m),
		ReplyCount: m.ReplyCount, LatestReply: m.LatestReply, Files: files, Shares: a.sharedMessages(shareCtx, api, id, m),
		Unfurls: linkUnfurls(m), Buttons: messageButtons(m), Raw: raw,
	}, nil
}

func messageFiles(ctx context.Context, api slackAPI, m slack.Message) ([]messageFile, error) {
	var out []messageFile
	seen := map[string]bool{}
	for _, f := range m.Files {
		seen[f.ID] = true
		out = append(out, attachedFile(ctx, api, &f))
	}
	for _, block := range m.Blocks.BlockSet {
		image, ok := block.(*slack.ImageBlock)
		if !ok || image.SlackFile == nil || image.SlackFile.ID == "" || seen[image.SlackFile.ID] {
			continue
		}
		seen[image.SlackFile.ID] = true
		f, _, _, err := api.GetFileInfoContext(ctx, image.SlackFile.ID, 0, 0)
		if errors.As(err, new(slack.SlackErrorResponse)) {
			out = append(out, messageFile{ID: image.SlackFile.ID, Name: image.AltText, PathError: fallback(actionFile, err)})
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, attachedFile(ctx, api, f))
	}
	return out, nil
}

func messageText(m slack.Message) string {
	blocks := blockTexts(m.Blocks)
	parts := append([]string{notificationText(m, blocks)}, blocks...)
	for _, at := range m.Attachments {
		if ref, shared := shareRef(at); shared {
			parts = append(parts, fmt.Sprintf("Shared from %s in <#%s>: %s", shareAuthor(at), ref.channelID, cmp.Or(at.Text, at.Fallback)))
			continue
		}
		parts = append(parts, at.Pretext, at.Title, at.Text, at.TitleLink)
		if at.Title == "" && at.Text == "" {
			parts = append(parts, at.Fallback)
		}
		for _, f := range at.Fields {
			parts = append(parts, strings.TrimPrefix(f.Title+": "+f.Value, ": "))
		}
		parts = append(parts, blockTexts(at.Blocks)...)
		for _, action := range at.Actions {
			parts = append(parts, action.URL)
		}
	}
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) == "" || slices.ContainsFunc(out, func(o string) bool { return strings.Contains(o, p) }) {
			continue
		}
		out = append(slices.DeleteFunc(out, func(o string) bool { return strings.Contains(p, o) }), p)
	}
	return strings.Join(out, "\n")
}

func ownText(m slack.Message) string {
	m.Attachments = slices.DeleteFunc(slices.Clone(m.Attachments), func(at slack.Attachment) bool {
		_, shared := shareRef(at)
		return shared
	})
	return messageText(m)
}

func messageButtons(m slack.Message) []string {
	var labels []string
	add := func(element any) {
		if button, ok := element.(*slack.ButtonBlockElement); ok && button.Text != nil {
			labels = append(labels, button.Text.Text)
		}
	}
	for _, block := range m.Blocks.BlockSet {
		switch b := block.(type) {
		case *slack.ActionBlock:
			if b.Elements != nil {
				for _, element := range b.Elements.ElementSet {
					add(element)
				}
			}
		case *slack.SectionBlock:
			if b.Accessory != nil && b.Accessory.ButtonElement != nil {
				add(b.Accessory.ButtonElement)
			}
		}
	}
	return labels
}

func appendTexts(out []string, objects ...*slack.TextBlockObject) []string {
	for _, t := range objects {
		if t != nil {
			out = append(out, t.Text)
		}
	}
	return out
}

func appendButtonURL(out []string, e slack.BlockElement) []string {
	if b, ok := e.(*slack.ButtonBlockElement); ok && b.URL != "" {
		return append(out, b.URL)
	}
	return out
}

func blockTexts(blocks slack.Blocks) []string {
	var out []string
	for _, block := range blocks.BlockSet {
		switch b := block.(type) {
		case *slack.HeaderBlock:
			out = appendTexts(out, b.Text)
		case *slack.SectionBlock:
			out = appendTexts(out, b.Text)
			out = appendTexts(out, b.Fields...)
			if b.Accessory != nil && b.Accessory.ButtonElement != nil {
				out = appendButtonURL(out, b.Accessory.ButtonElement)
			}
		case *slack.ContextBlock:
			for _, e := range b.ContextElements.Elements {
				if t, ok := e.(*slack.TextBlockObject); ok {
					out = appendTexts(out, t)
				}
			}
		case *slack.ActionBlock:
			if b.Elements != nil {
				for _, e := range b.Elements.ElementSet {
					out = appendButtonURL(out, e)
				}
			}
		case *slack.MarkdownBlock:
			out = append(out, b.Text)
		case *slack.ContainerBlock:
			out = appendTexts(out, b.Title, b.Subtitle)
			out = append(out, blockTexts(b.ChildBlocks)...)
		case *slack.TableBlock:
			out = append(out, tableText(b.Rows, cellText))
		case *slack.DataTableBlock:
			out = append(out, tableText(b.Rows, dataCellText))
		case *slack.DataVisualizationBlock:
			out = append(out, b.Title)
		}
	}
	return out
}

func tableText[C any](rows [][]C, text func(C) string) string {
	lines := append(make([]string, 0, len(rows)+2), "[table block]")
	for i, row := range rows {
		cells := make([]string, len(row))
		for j, cell := range row {
			cells[j] = text(cell)
		}
		lines = append(lines, "| "+strings.Join(cells, " | ")+" |")
		if i == 0 {
			lines = append(lines, "|"+strings.Repeat(" --- |", len(row)))
		}
	}
	return strings.Join(lines, "\n")
}

func cellText(cell slack.TableCell) string {
	switch c := cell.(type) {
	case nil:
		return ""
	case *slack.TableRawTextCell:
		return c.Text
	case *slack.TableRawNumberCell:
		return cmp.Or(c.Text, strconv.FormatFloat(c.Value, 'f', -1, 64))
	case *slack.TableRichTextCell:
		return richCellText(c.Elements)
	}
	panic(fmt.Sprintf("table cell of type %s", cell.TableCellType()))
}

func dataCellText(cell slack.DataTableCell) string {
	switch c := cell.(type) {
	case *slack.DataTableRawTextCell:
		return c.Text
	case *slack.DataTableRawNumberCell:
		return cmp.Or(c.Text, strconv.FormatFloat(c.Value, 'f', -1, 64))
	case *slack.DataTableRichTextCell:
		return richCellText(c.Elements)
	}
	panic(fmt.Sprintf("data_table cell of type %s", cell.DataTableCellType()))
}

func richCellText(elements []slack.RichTextElement) string {
	var text strings.Builder
	for _, element := range elements {
		if section, ok := element.(*slack.RichTextSection); ok {
			for _, e := range section.Elements {
				text.WriteString(richTextWords(e))
			}
		}
	}
	return text.String()
}

func richTextWords(e slack.RichTextSectionElement) string {
	switch w := e.(type) {
	case *slack.RichTextSectionTextElement:
		switch {
		case w.Style != nil && w.Style.Code:
			return "`" + w.Text + "`"
		case w.Style != nil && w.Style.Bold:
			return "*" + w.Text + "*"
		}
		return w.Text
	case *slack.RichTextSectionLinkElement:
		return slackLink(w.URL, cmp.Or(w.Text, w.URL))
	case *slack.RichTextSectionEmojiElement:
		return ":" + w.Name + ":"
	case *slack.RichTextSectionUserElement:
		return "<@" + w.UserID + ">"
	case *slack.RichTextSectionChannelElement:
		return "<#" + w.ChannelID + ">"
	}
	return ""
}

func notificationText(m slack.Message, blocks []string) string {
	full, rebuilt := sectionedText(m)
	if rebuilt || len(blocks) == 0 {
		return full
	}
	drawn := strings.Join(strings.Fields(strings.Join(blocks, "\n")), " ")
	var lines []string
	for line := range strings.SplitSeq(m.Text, "\n") {
		unsaid := slices.DeleteFunc(strings.Split(line, " — "), func(piece string) bool {
			return strings.Contains(drawn, strings.Join(strings.Fields(strings.TrimSuffix(strings.TrimSpace(piece), "…")), " "))
		})
		if len(unsaid) > 0 {
			lines = append(lines, strings.Join(unsaid, " — "))
		}
	}
	return strings.Join(lines, "\n")
}

func sectionedText(m slack.Message) (string, bool) {
	prefix, short := strings.CutSuffix(m.Text, "…")
	if !short {
		return m.Text, false
	}
	var full strings.Builder
	for _, block := range m.Blocks.BlockSet {
		if section, ok := block.(*slack.SectionBlock); ok && section.Text != nil {
			full.WriteString(section.Text.Text)
		}
	}
	if full.Len() <= len(prefix) || !strings.HasPrefix(full.String(), prefix) {
		return m.Text, false
	}
	return full.String(), true
}

func (a *app) handleChannels(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionChannels, err))
	}
	channels, err := fetchChannels(hc.Ctx, a.newAPI(id.Token))
	if err != nil {
		return fail(fallback(actionChannels, slackCallError{"conversations.list", err}))
	}
	out := []channelInfo{}
	for _, c := range channels {
		if strings.HasPrefix(c.Name, b.Prefix) {
			out = append(out, channelInfo{ID: c.ID, Name: c.Name, PreviousNames: c.PreviousNames, Created: int64(c.Created), ExtShared: c.IsExtShared})
		}
	}
	slices.SortFunc(out, func(x, y channelInfo) int { return strings.Compare(x.Name, y.Name) })
	return ok(channelsResult{Channels: out})
}

func (a *app) handleUsers(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.Query == "" {
		return fail("users needs a query")
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionUsers, err))
	}
	users, err := findUsers(hc.Ctx, a.newAPI(id.Token), b.Query)
	if err != nil {
		return fail(fallback(actionUsers, err))
	}
	out := []userInfo{}
	for _, u := range users {
		if !u.Deleted {
			out = append(out, userInfo{ID: u.ID, Name: u.Name, DisplayName: u.Profile.DisplayName, RealName: u.RealName, Email: u.Profile.Email})
		}
	}
	slices.SortFunc(out, func(x, y userInfo) int { return strings.Compare(x.Name, y.Name) })
	return ok(usersResult{Users: out})
}

var (
	slackUserID  = regexp.MustCompile(`^[UW][A-Z0-9]{8,}$`)
	emailAddress = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
)

func findUsers(ctx context.Context, api slackAPI, query string) ([]slack.User, error) {
	if slackUserID.MatchString(query) {
		u, err := api.GetUserInfoContext(ctx, query)
		return oneUser(u, err, "users.info", "user_not_found")
	}
	if emailAddress.MatchString(query) {
		u, err := api.GetUserByEmailContext(ctx, query)
		return oneUser(u, err, "users.lookupByEmail", "users_not_found")
	}
	users, err := api.GetUsersContext(ctx, slack.GetUsersOptionLimit(listPageLimit))
	if err != nil {
		return nil, slackCallError{"users.list", err}
	}
	lower := strings.ToLower(query)
	return slices.DeleteFunc(users, func(u slack.User) bool {
		return !slices.ContainsFunc([]string{u.Name, u.Profile.DisplayName, u.RealName, u.Profile.Email}, func(f string) bool {
			return strings.Contains(strings.ToLower(f), lower)
		})
	}), nil
}

func oneUser(u *slack.User, err error, method, missing string) ([]slack.User, error) {
	if err == nil {
		return []slack.User{*u}, nil
	}
	if errorCode(err) == missing {
		return nil, nil
	}
	return nil, slackCallError{method, err}
}

func (a *app) handleRedrawPRCards(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.Stored {
		return ok(map[string]int{"redrawing": a.cards.redrawStoredPRCards()})
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	if len(id.Config.PRLinks.CardCommand) == 0 {
		return fail("redraw-pr-cards needs a [pr_links] card_command on this machine")
	}
	posted := a.cards.postedPRCards(b.PR != "")
	var listing []cardRef
	if b.PR != "" {
		only, found := parseRef(b.PR)
		if !found {
			return fail(fmt.Sprintf("pr takes a pull request URL, not %q", b.PR))
		}
		posted = slices.DeleteFunc(posted, func(card postedPRCard) bool { return !card.carries(only) })
		listing = a.cards.cardsListing(only)
	}
	var stays []string
	for _, card := range posted {
		if err := a.redrawPRCard(hc.Ctx, id, card.card, card.prs[0]); err != nil {
			stays = append(stays, fmt.Sprintf("%s stays as drawn: %v", id.permalink(card.card.channel, card.card.ts, card.card.thread), err))
		}
	}
	for _, card := range listing {
		if err := a.poller.redrawWithFreshPRLines(hc.Ctx, id, card); err != nil {
			stays = append(stays, fmt.Sprintf("%s keeps the PR lines it was drawn with: %v", id.permalink(card.channel, card.ts, card.thread), err))
			continue
		}
		if err := a.cards.redrawCopies(hc.Ctx, id, card); err != nil {
			stays = append(stays, fmt.Sprintf("the copies of %s keep the lines they were drawn with: %v", id.permalink(card.channel, card.ts, card.thread), err))
		}
	}
	if len(stays) > 0 {
		return fail(strings.Join(stays, "; "))
	}
	return ok(map[string]int{"redrawing": len(posted) + len(listing)})
}

func (a *app) handleDrawPRLines(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	lines := map[string]cardPR{}
	for _, row := range b.Lines {
		pr, found := parseRef(row.URL)
		if !found {
			return fail(fmt.Sprintf("lines take pull request URLs, not %q", row.URL))
		}
		lines[pr.key()] = row
	}
	return ok(map[string]int{"drawn": a.cards.drawPRLines(lines, a.now())})
}

func (a *app) handleHoldDelivery(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	sub, found, err := hc.Subjects.Find(hc.Ctx, hc.Window, hc.Scope)
	if err != nil {
		return fail(err.Error())
	}
	if !found {
		return fail("no cc-slack session for this Claude window, so it has no messages to hold")
	}
	if err := a.poller.holds.hold(hc.Ctx, sub.ID, b.StreamPID); err != nil {
		return fail(err.Error())
	}
	return ok(map[string]any{"held": sub.ID})
}

func (a *app) handleDMOwed(hc daemon.HandlerCtx) daemon.Reply {
	replies, err := a.owed.list(hc.Ctx)
	if err != nil {
		return fail(err.Error())
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	holder, err := dmHolder(hc.Ctx, hc.DB, id.DMChannelID, id.DMChannelID)
	if err != nil {
		return fail(err.Error())
	}
	others, err := othersCardThreads(hc.Ctx, hc.DB, a.poller.threads, id.DMChannelID, replies, holder, a.now())
	if err != nil {
		return fail(err.Error())
	}
	if replies, err = a.unansweredByCards(hc.Ctx, replies); err != nil {
		return fail(err.Error())
	}
	if replies, err = a.unansweredInThreads(hc.Ctx, id, replies); err != nil {
		return fail(err.Error())
	}
	replies = slices.DeleteFunc(replies, func(r owedReply) bool { return others[r.ThreadTS] })
	if err := heldReplies(hc.Ctx, hc.DB, id, replies); err != nil {
		return fail(err.Error())
	}
	return ok(dmOwedResult{Replies: replies, HolderSession: holder.session})
}

func (a *app) unansweredInThreads(ctx context.Context, id identity, replies []owedReply) ([]owedReply, error) {
	api := a.newAPI(id.Token)
	var owed []owedReply
	for _, r := range replies {
		at, err := parsePermalink(r.Permalink)
		if err != nil {
			return nil, err
		}
		thread, err := a.cache.replies(ctx, api, at.channelID, r.ThreadTS)
		if err != nil {
			owed = append(owed, r)
			continue
		}
		by, answered := answeredInThread(id.at(at.channelID), thread, r.TS)
		if !answered {
			owed = append(owed, r)
			continue
		}
		a.poller.log.Printf("owed %s/%s: answered by %s in its thread", at.channelID, r.TS, by)
		if err := a.owed.answer(ctx, r.TS); err != nil {
			return nil, err
		}
	}
	return owed, nil
}

func (a *app) unansweredByCards(ctx context.Context, replies []owedReply) ([]owedReply, error) {
	var owed []owedReply
	for _, r := range replies {
		at, err := parsePermalink(r.Permalink)
		if err != nil {
			return nil, err
		}
		if !a.cards.recordedAsAnswer(at.channelID, r.ThreadTS, r.TS) {
			owed = append(owed, r)
			continue
		}
		if err := a.owed.answer(ctx, r.TS); err != nil {
			return nil, err
		}
	}
	return owed, nil
}

func (a *app) dmPeerFor(ctx context.Context, db *sql.DB, channelID string) (dmPeerResult, daemon.Reply) {
	if channelID == "" {
		return dmPeerResult{}, fail("dm-peer needs channel_id (or a Slack url)")
	}
	id, err := loadIdentity(ctx, db)
	if err != nil {
		return dmPeerResult{}, fail(fallback(actionRead, err))
	}
	api := a.newAPI(id.Token)
	peer, err := a.dmPeer(ctx, api, id, channelID)
	if err != nil {
		return dmPeerResult{}, fail(fallback(actionRead, err))
	}
	if peer == "" {
		res := dmPeerResult{ChannelID: channelID, OwnDM: id.DMChannelID}
		return res, ok(res)
	}
	name := a.cache.name(ctx, api, slack.Message{Msg: slack.Msg{User: peer}})
	res := dmPeerResult{ChannelID: channelID, Peer: peer, PeerName: name, PeerNames: peerNames(ctx, api, peer, name), Own: channelID == id.DMChannelID, OwnDM: id.DMChannelID}
	return res, ok(res)
}

func (a *app) handleDMPeer(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	_, reply := a.dmPeerFor(hc.Ctx, hc.DB, b.ChannelID)
	return reply
}

func (a *app) channelInfo(ctx context.Context, api slackAPI, id identity, channelID string) (channelInfo, error) {
	if held, found := a.channels.Load(channelID); found {
		info, _ := held.(channelInfo)
		return info, nil
	}
	c, err := api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channelID})
	if err != nil {
		return channelInfo{}, err
	}
	info := channelInfo{ID: c.ID, Name: c.Name, PreviousNames: c.PreviousNames, Created: int64(c.Created), ExtShared: c.IsExtShared}
	a.channels.Store(channelID, info)
	if !c.IsIM && !c.IsMpIM {
		a.peers.Store(peerKey{id.UserID, channelID}, "")
	}
	return info, nil
}

func (a *app) channelInfoFor(ctx context.Context, db *sql.DB, channelID string) (channelInfo, daemon.Reply) {
	if channelID == "" {
		return channelInfo{}, fail("channel-info needs channel_id")
	}
	if held, found := a.channels.Load(channelID); found {
		info, _ := held.(channelInfo)
		return info, ok(info)
	}
	id, err := loadIdentity(ctx, db)
	if err != nil {
		return channelInfo{}, fail(fallback(actionRead, err))
	}
	info, err := a.channelInfo(ctx, a.newAPI(id.Token), id, channelID)
	if err != nil {
		return channelInfo{}, fail(fallback(actionRead, err))
	}
	return info, ok(info)
}

func (a *app) handleChannelInfo(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	_, reply := a.channelInfoFor(hc.Ctx, hc.DB, b.ChannelID)
	return reply
}

func peerNames(ctx context.Context, api slackAPI, peer, name string) []string {
	names := []string{name}
	if u, err := api.GetUserInfoContext(ctx, peer); err == nil {
		names = append(names, u.RealName, u.Profile.DisplayName, u.Name)
	}
	return slices.Compact(slices.Sorted(slices.Values(slices.DeleteFunc(names, func(n string) bool { return n == "" }))))
}

var fallbackMarker = regexp.MustCompile(`^\s*_\([^)\n]+['’]s Claude\)_`)

type authorship struct {
	FromUser   bool `json:"from_user,omitempty"`
	FromClaude bool `json:"from_claude"`
	FromBot    bool `json:"from_bot,omitempty"`
}

func (id identity) authorship(m slack.Message) authorship {
	return authorship{FromUser: m.User == id.UserID, FromClaude: id.fromClaude(m), FromBot: m.BotID != ""}
}

func (id identity) fromClaude(m slack.Message) bool {
	return id.botPosted(m) || fallbackMarker.MatchString(m.Text)
}

func (id identity) botPosted(m slack.Message) bool {
	return (id.BotID != "" && m.BotID == id.BotID) || (id.BotUserID != "" && m.User == id.BotUserID)
}

func (id identity) fromOperator(m slack.Message) bool {
	return m.User == id.UserID && !id.fromClaude(m)
}

func (a *app) handleFollow(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.ChannelID == "" {
		return fail("follow needs channel_id (or a Slack url)")
	}
	sub, _, err := hc.Subjects.Start(hc.Ctx, hc.Window, hc.Scope, "", lifecycle, false)
	if err != nil {
		return fail(err.Error())
	}
	a.poller.steer.bind(sub.ID, hc.Env.Session, b.CursorAgentID)
	subjectID := sub.ID
	if b.Owner != agent.TopLevel {
		if subjectID, err = agentSubject(hc, b.Owner); err != nil {
			return fail(err.Error())
		}
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionWatch, err))
	}
	kind, err := followKind(b)
	if err != nil {
		return fail(err.Error())
	}
	api := a.newAPI(id.Token)
	channelID, err := conversationID(hc.Ctx, api, id, b.ChannelID)
	if err != nil {
		return fail(fallback(actionWatch, err))
	}
	if kind == kindChannel && channelID == id.DMChannelID {
		holder, err := dmHolder(hc.Ctx, hc.DB, id.DMChannelID, channelID)
		if err != nil {
			return fail(err.Error())
		}
		if holder.subject != "" && holder.subject != subjectID {
			return ok(followResult{ChannelID: channelID, HeldBy: holder.session})
		}
	}
	if existing, oldest, found, err := activeWatch(hc.Ctx, hc.DB, subjectID, b.Owner, channelID, b.ThreadTS); err != nil {
		return fail(err.Error())
	} else if found {
		return a.subscribed(hc.Ctx, b, followResult{WatchID: existing, ChannelID: channelID, Cursor: oldest, Channel: a.followChannel(hc, subjectID, b.Owner)})
	}
	joined, err := joinPublic(hc.Ctx, api, channelID)
	if err != nil {
		return fail(fallback(actionWatch, err))
	}
	latest, err := a.latestTS(hc.Ctx, api, channelID, b.ThreadTS)
	if err != nil {
		return fail(fallback(actionWatch, err))
	}
	watchID, cursor, err := insertWatch(hc.Ctx, hc.DB, subjectID, b.Owner, kind, channelID, b.ThreadTS, latest, a.now())
	if err != nil {
		return fail(err.Error())
	}
	reply := a.subscribed(hc.Ctx, b, followResult{WatchID: watchID, ChannelID: channelID, Joined: joined, Cursor: cursor, Channel: a.followChannel(hc, subjectID, b.Owner)})
	a.poller.nudge(cursorKey{channelID, b.ThreadTS})
	return reply
}

func followKind(b opBody) (string, error) {
	if unknown := slices.DeleteFunc(slices.Clone(b.Kinds), func(k string) bool { return slices.Contains(feedKinds, k) }); len(unknown) > 0 {
		return "", fmt.Errorf("unknown subscription kinds %s: a subscription takes %s", strings.Join(unknown, ", "), strings.Join(feedKinds, ", "))
	}
	switch {
	case b.ThreadTS == "":
		return kindChannel, nil
	case len(b.Kinds) > 0:
		return "", errors.New("a subscription covers a whole channel: drop thread_ts")
	}
	return kindThread, nil
}

func (a *app) subscribed(ctx context.Context, b opBody, res followResult) daemon.Reply {
	if len(b.Kinds) > 0 {
		if err := a.poller.feeds.subscribe(ctx, res.WatchID, b.Kinds, b.Match); err != nil {
			return fail(err.Error())
		}
	}
	return ok(res)
}

func (a *app) handleAgentSubject(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	subjectID, err := agentSubject(hc, b.Owner)
	if err != nil {
		return fail(err.Error())
	}
	return daemon.Reply{OK: true, SubjectID: subjectID, HTTPPort: hc.HTTPPort}
}

func agentSubject(hc daemon.HandlerCtx, agentID string) (string, error) {
	var subjectID string
	err := hc.DB.QueryRowContext(hc.Ctx, `SELECT a.subject_id FROM agents a JOIN subjects s ON s.id = a.subject_id
		WHERE a.agent_id = ? AND s.scope = ? AND (s.session_id = ? OR (s.claude_pid <> 0 AND s.claude_pid = ?))
		ORDER BY a.started_at DESC LIMIT 1`,
		agentID, hc.Scope, hc.Window.Session, hc.Window.ClaudePID).Scan(&subjectID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("unknown agent %q in this Claude window: pass the agent id a cc-slack:slack-waiter's greeting named", agentID)
	}
	if err != nil {
		return "", fmt.Errorf("look up agent %s: %w", agentID, err)
	}
	return subjectID, nil
}

func conversationID(ctx context.Context, api slackAPI, id identity, channelID string) (string, error) {
	if !strings.HasPrefix(channelID, "U") && !strings.HasPrefix(channelID, "W") {
		return channelID, nil
	}
	users := []string{channelID}
	if channelID != id.UserID {
		users = append(users, id.UserID)
	}
	dm, _, _, err := api.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: users})
	if err != nil {
		return "", err
	}
	return dm.ID, nil
}

type peerKey struct {
	userID    string
	channelID string
}

func (a *app) dmPeer(ctx context.Context, api slackAPI, id identity, channelID string) (string, error) {
	if channelID == id.DMChannelID && id.DMChannelID != "" {
		return id.UserID, nil
	}
	key := peerKey{id.UserID, channelID}
	if cached, ok := a.peers.Load(key); ok {
		peer, _ := cached.(string)
		return peer, nil
	}
	peer, err := a.lookupDMPeer(ctx, api, id, channelID)
	if err != nil {
		return "", err
	}
	if peer == "" && strings.HasPrefix(channelID, "D") {
		if peer, err = a.dmPeerAsUser(ctx, id, channelID); err != nil {
			a.poller.log.Printf("%s is a DM the app cannot see, and reading its other member as %s failed, so its peer stays unknown: %v", channelID, id.UserID, err)
			return "", nil
		}
	}
	a.peers.Store(key, peer)
	return peer, nil
}

func (a *app) lookupDMPeer(ctx context.Context, api slackAPI, id identity, channelID string) (string, error) {
	if strings.HasPrefix(channelID, "U") || strings.HasPrefix(channelID, "W") {
		return channelID, nil
	}
	info, err := api.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channelID})
	if err != nil {
		if errorCode(err) == "channel_not_found" {
			return "", nil
		}
		return "", err
	}
	if !info.IsIM && !info.IsMpIM {
		a.channels.Store(channelID, channelInfo{ID: info.ID, Name: info.Name, PreviousNames: info.PreviousNames, Created: int64(info.Created), ExtShared: info.IsExtShared})
		return "", nil
	}
	var members []string
	cursor := ""
	for {
		page, next, err := api.GetUsersInConversationContext(ctx, &slack.GetUsersInConversationParameters{ChannelID: channelID, Cursor: cursor})
		if err != nil {
			return "", err
		}
		members = append(members, page...)
		if next == "" {
			break
		}
		cursor = next
	}
	others := slices.DeleteFunc(members, func(member string) bool { return member == id.BotUserID || member == id.UserID })
	switch len(others) {
	case 0:
		return id.UserID, nil
	case 1:
		return others[0], nil
	}
	return "", nil
}

func joinPublic(ctx context.Context, api slackAPI, channelID string) (bool, error) {
	joined, err := join(ctx, api, channelID)
	if err != nil && errorCode(err) == "method_not_supported_for_channel_type" {
		return false, nil
	}
	return joined, err
}

func (a *app) readJoinedOrAsUser(ctx context.Context, api slackAPI, id identity, channelID string, read func(slackAPI) error) (slackAPI, error) {
	err := read(api)
	if err == nil {
		return api, nil
	}
	if errorCode(err) == "not_in_channel" {
		joined, joinErr := join(ctx, api, channelID)
		if joinErr != nil {
			a.poller.log.Printf("join %s to read there: %v", channelID, joinErr)
		}
		if joined {
			a.poller.log.Printf("joined %s to read there", channelID)
			return api, read(api)
		}
	}
	if !id.Config.OAuth.enabled() || !outsideBot(err) {
		return api, err
	}
	user, err := a.userAPI(ctx, id)
	if err != nil {
		return api, err
	}
	return user, read(user)
}

func join(ctx context.Context, api slackAPI, channelID string) (bool, error) {
	if !strings.HasPrefix(channelID, "C") {
		return false, nil
	}
	_, warning, _, err := api.JoinConversationContext(ctx, channelID)
	if err != nil {
		return false, err
	}
	return warning != "already_in_channel", nil
}

type inviteNeededError struct {
	channelID string
	inviteErr error
}

func (e inviteNeededError) Error() string {
	if e.inviteErr != nil {
		return fmt.Sprintf("<#%s> is private and the bot is not in it, and inviting it as the user failed (%v)", e.channelID, e.inviteErr)
	}
	return fmt.Sprintf("<#%s> is private and the bot is not in it: add it with channel-join under the user's approval, then retry", e.channelID)
}

func (a *app) joinAndRetry(ctx context.Context, api slackAPI, channelID string, call func() error) error {
	err := call()
	if err == nil {
		return nil
	}
	if code := errorCode(err); code != "not_in_channel" && code != "channel_not_found" {
		return err
	}
	joined, joinErr := join(ctx, api, channelID)
	if joinErr != nil {
		switch errorCode(joinErr) {
		case "channel_not_found", "method_not_supported_for_channel_type":
			return inviteNeededError{channelID: channelID}
		}
		return joinErr
	}
	if !joined {
		return err
	}
	a.poller.log.Printf("joined %s to write there", channelID)
	return call()
}

func (a *app) writeAndRetry(ctx context.Context, api slackAPI, id identity, channelID string, call func() error) error {
	err := a.joinAndRetry(ctx, api, channelID, call)
	var need inviteNeededError
	if !errors.As(err, &need) {
		return err
	}
	if need.inviteErr = a.inviteBot(ctx, id, channelID); need.inviteErr != nil {
		return need
	}
	a.poller.log.Printf("invited the bot to %s as %s to write there", channelID, id.UserID)
	return call()
}

func (a *app) outsideDM(ctx context.Context, id identity, channelID string, err error) error {
	if !strings.HasPrefix(channelID, "D") || errorCode(err) != "channel_not_found" {
		return err
	}
	peer, lookupErr := a.dmPeerAsUser(ctx, id, channelID)
	return outsideDMError{channelID: channelID, peer: peer, lookupErr: lookupErr, cause: err}
}

func (a *app) dmPeerAsUser(ctx context.Context, id identity, channelID string) (string, error) {
	user, err := a.userAPI(ctx, id)
	if err != nil {
		return "", err
	}
	info, err := user.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: channelID})
	if err != nil {
		return "", fmt.Errorf("conversations.info: %w", err)
	}
	return info.User, nil
}

func (a *app) inviteBot(ctx context.Context, id identity, channelID string) error {
	user, err := a.userAPI(ctx, id)
	if err != nil {
		return err
	}
	if _, err := user.InviteUsersToConversationContext(ctx, channelID, id.BotUserID); err != nil && errorCode(err) != "already_in_channel" {
		return fmt.Errorf("conversations.invite: %w", err)
	}
	return nil
}

func resendsAsUser(err error) bool {
	resp, refused := errors.AsType[slack.SlackErrorResponse](err)
	return refused && !slices.Contains(maybeApplied, resp.Err) && !errors.As(err, new(outsideDMError))
}

func (a *app) asUser(ctx context.Context, id identity, botErr error, call func(slackAPI) error) error {
	user, err := a.userAPI(ctx, id)
	if err != nil {
		return asUserError{botErr: botErr, userErr: err}
	}
	err = call(user)
	if err == nil {
		a.poller.log.Printf("acted as %s after Slack refused the bot (%s)", id.UserID, failureCode(botErr))
		return nil
	}
	if errorCode(err) == "missing_scope" {
		return asUserError{botErr: botErr, userErr: a.consentAgain(ctx, id)}
	}
	return asUserError{botErr: botErr, userErr: err, called: true}
}

func (a *app) userAPI(ctx context.Context, id identity) (slackAPI, error) {
	a.user.mu.Lock()
	defer a.user.mu.Unlock()
	tok, err := a.user.read()
	switch {
	case errors.Is(err, errNoUserToken), err == nil && (tok.UserID != id.UserID || tok.TeamID != id.TeamID):
		return nil, a.askConsent(ctx, id)
	case err != nil:
		return nil, err
	}
	if tok.due(a.now()) {
		if tok, err = a.renewUserToken(ctx, id, tok); err != nil {
			return nil, err
		}
	}
	user := a.user.api(tok.AccessToken)
	switch err := checkUserSession(ctx, user, id); {
	case err == nil:
		return userReads{user}, nil
	case staleSession(err):
		if err := a.user.forget(); err != nil {
			return nil, err
		}
		return nil, a.askConsent(ctx, id)
	default:
		return nil, err
	}
}

func checkUserSession(ctx context.Context, user slackAPI, id identity) error {
	auth, err := user.AuthTestContext(ctx)
	if err != nil {
		return fmt.Errorf("the Slack user token failed auth.test: %w", err)
	}
	if auth.UserID != id.UserID || auth.TeamID != id.TeamID {
		return fmt.Errorf("the Slack user token is %s in %s, not %s in %s", auth.UserID, auth.TeamID, id.UserID, id.TeamID)
	}
	return nil
}

func (a *app) latestTS(ctx context.Context, api slackAPI, channelID, threadTS string) (string, error) {
	var (
		msgs []slack.Message
		err  error
	)
	if threadTS != "" {
		msgs, err = a.cache.replies(ctx, api, channelID, threadTS)
	} else {
		msgs, err = fetchHistory(ctx, api, channelID, "", 1)
	}
	if err != nil {
		return "", err
	}
	if len(msgs) == 0 {
		return formatTS(a.now()), nil
	}
	return msgs[len(msgs)-1].Timestamp, nil
}

func activeWatch(ctx context.Context, db *sql.DB, subjectID, owner, channelID, threadTS string) (int64, string, bool, error) {
	var (
		id     int64
		oldest string
	)
	err := db.QueryRowContext(ctx, `SELECT w.id, c.oldest_ts FROM watches w
		JOIN cursors c ON c.channel_id = w.channel_id AND c.thread_ts = w.thread_ts
		WHERE w.subject_id = ? AND w.owner_agent_id = ? AND w.channel_id = ? AND w.thread_ts = ? AND w.kind <> 'dm' AND w.status = 'active'`,
		subjectID, owner, channelID, threadTS).Scan(&id, &oldest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, "", false, nil
	}
	if err != nil {
		return 0, "", false, fmt.Errorf("find watch: %w", err)
	}
	return id, oldest, true, nil
}

func insertWatch(ctx context.Context, db *sql.DB, subjectID, owner, kind, channelID, threadTS, oldest string, now time.Time) (int64, string, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, "", fmt.Errorf("begin watch tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	inUse, err := countActive(ctx, tx, `SELECT COUNT(*) FROM watches WHERE status = 'active' AND channel_id = ?
		AND (thread_ts = ? AND kind <> 'dm' OR ? <> '' AND kind = 'dm')`, channelID, threadTS, threadTS)
	if err != nil {
		return 0, "", err
	}
	if err := claimCursor(ctx, tx, channelID, threadTS, oldest, now, inUse); err != nil {
		return 0, "", err
	}
	watchID, err := addWatch(ctx, tx, subjectID, owner, kind, channelID, threadTS, now)
	if err != nil {
		return 0, "", err
	}
	var cursor string
	if err := tx.QueryRowContext(ctx, `SELECT oldest_ts FROM cursors WHERE channel_id = ? AND thread_ts = ?`, channelID, threadTS).Scan(&cursor); err != nil {
		return 0, "", fmt.Errorf("read cursor: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, "", fmt.Errorf("commit watch: %w", err)
	}
	return watchID, cursor, nil
}

func addWatch(ctx context.Context, tx *sql.Tx, subjectID, owner, kind, channelID, threadTS string, now time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx, `INSERT INTO watches(subject_id, owner_agent_id, kind, channel_id, thread_ts, status, created_at)
		VALUES (?, ?, ?, ?, ?, 'active', ?)`, subjectID, owner, kind, channelID, threadTS, now.Unix())
	if err != nil {
		return 0, fmt.Errorf("insert watch: %w", err)
	}
	watchID, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("insert watch id: %w", err)
	}
	return watchID, nil
}

func countActive(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	var n int
	if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return false, fmt.Errorf("count active watches: %w", err)
	}
	return n > 0, nil
}

func claimCursor(ctx context.Context, tx *sql.Tx, channelID, threadTS, oldest string, now time.Time, keep bool) error {
	query := `INSERT INTO cursors(channel_id, thread_ts, oldest_ts, next_poll_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(channel_id, thread_ts) DO UPDATE SET oldest_ts = excluded.oldest_ts, next_poll_at = excluded.next_poll_at, backoff_s = 0`
	if keep {
		query = `INSERT OR IGNORE INTO cursors(channel_id, thread_ts, oldest_ts, next_poll_at) VALUES (?, ?, ?, ?)`
	}
	if _, err := tx.ExecContext(ctx, query, channelID, threadTS, oldest, now.UnixMilli()); err != nil {
		return fmt.Errorf("claim cursor: %w", err)
	}
	return nil
}

func (a *app) handleUnfollow(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if (b.WatchID == 0) == (b.ChannelID == "") {
		return fail("unfollow needs exactly one of watch_id and channel_id (with thread_ts, or a Slack url)")
	}
	sub, found, err := hc.Subjects.Find(hc.Ctx, hc.Window, hc.Scope)
	if err != nil {
		return fail(err.Error())
	}
	if !found {
		return fail("no cc-slack session for this Claude window, so it holds no watch to stop")
	}
	stopped, err := a.stopWatches(hc, sub.ID, b)
	if err != nil {
		return fail(err.Error())
	}
	var remaining int
	if err := hc.DB.QueryRowContext(hc.Ctx, `SELECT COUNT(*) FROM watches WHERE subject_id = ? AND owner_agent_id = ? AND status = 'active'`,
		sub.ID, agent.TopLevel).Scan(&remaining); err != nil {
		return fail(fmt.Sprintf("count watches: %v", err))
	}
	return ok(unfollowResult{Stopped: stopped, Remaining: remaining})
}

func (a *app) stopWatches(hc daemon.HandlerCtx, subjectID string, b opBody) (bool, error) {
	mine := `status = 'active' AND subject_id IN (SELECT id FROM subjects WHERE scope = ? AND (id = ? OR (claude_pid <> 0 AND claude_pid = ?)))`
	if b.WatchID != 0 {
		res, err := hc.DB.ExecContext(hc.Ctx, `UPDATE watches SET status = 'stopped' WHERE id = ? AND `+mine,
			b.WatchID, hc.Scope, subjectID, hc.Window.ClaudePID)
		return stoppedAny(res, err)
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return false, err
	}
	channelID, err := conversationID(hc.Ctx, a.newAPI(id.Token), id, b.ChannelID)
	if err != nil {
		return false, err
	}
	unbound := false
	if channelID == id.DMChannelID && b.ThreadTS != "" {
		if unbound, err = a.poller.threads.unbind(hc.Ctx, channelID, b.ThreadTS, subjectID); err != nil {
			return false, err
		}
	}
	res, err := hc.DB.ExecContext(hc.Ctx, `UPDATE watches SET status = 'stopped' WHERE channel_id = ? AND thread_ts = ? AND `+mine,
		channelID, b.ThreadTS, hc.Scope, subjectID, hc.Window.ClaudePID)
	stopped, err := stoppedAny(res, err)
	if stopped && channelID == id.DMChannelID && b.ThreadTS == "" {
		a.poller.leave(subjectID)
	}
	return stopped || unbound, err
}

func stoppedAny(res sql.Result, err error) (bool, error) {
	if err != nil {
		return false, fmt.Errorf("stop watch: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("stop watch: %w", err)
	}
	return n > 0, nil
}

func (a *app) handleFollows(hc daemon.HandlerCtx) daemon.Reply {
	sub, found, err := hc.Subjects.Find(hc.Ctx, hc.Window, hc.Scope)
	if err != nil {
		return fail(err.Error())
	}
	if !found {
		return fail("no cc-slack session for this Claude window, so it follows nothing")
	}
	rows, err := hc.DB.QueryContext(hc.Ctx, `SELECT id, kind, channel_id, thread_ts, owner_agent_id, created_at FROM watches
		WHERE subject_id = ? AND status = 'active' ORDER BY kind, id`, sub.ID)
	if err != nil {
		return fail(fmt.Sprintf("list watches: %v", err))
	}
	defer func() { _ = rows.Close() }()
	res := followsResult{Session: sub.SessionID, Watches: []followedWatch{}}
	for rows.Next() {
		var w followedWatch
		if err := rows.Scan(&w.WatchID, &w.Kind, &w.ChannelID, &w.ThreadTS, &w.Owner, &w.Created); err != nil {
			return fail(fmt.Sprintf("list watches: %v", err))
		}
		res.Watches = append(res.Watches, w)
	}
	if err := rows.Err(); err != nil {
		return fail(fmt.Sprintf("list watches: %v", err))
	}
	return ok(res)
}

func (a *app) handleDMStatus(hc daemon.HandlerCtx) daemon.Reply {
	ctx, b, done, err := a.decodeRequest(hc)
	if err != nil {
		return fail(err.Error())
	}
	defer done()
	hc.Ctx = ctx
	if b.Card != nil && !b.RootOnly {
		b.Card.fill(b.Text)
		b.Text = ""
	}
	id, err := operatorIdentity(hc.Ctx, hc.DB, b.ChannelID)
	if err != nil {
		return fail(fallback(actionWrite, err))
	}
	if len(b.TapPRs) > 0 && b.Card == nil && b.Text == "" && len(b.Blocks) == 0 && len(b.Files) == 0 && b.About == "" {
		return a.drawCardsOnly(hc, id, b)
	}
	if b.DryRun {
		return fail("dm-status dry_run only draws cards: pass tap_prs and no text, card, blocks or files; nothing was sent")
	}
	return a.postDMStatus(hc, id, b)
}

func (a *app) postDMStatus(hc daemon.HandlerCtx, id identity, b opBody) daemon.Reply {
	texts, crowded := b.pagesIn(id, id.DMChannelID, a.cards.drawsIn(id.DMChannelID, b.ThreadTS, ""))
	if err := cmp.Or(checkDMStatus(b, a.now(), id), a.refuseWaitsWithoutCard(id, id.DMChannelID, b), a.refuseCardCopies(id, id.DMChannelID, b), crowded); err != nil {
		return fail(err.Error())
	}
	blocks, err := checkMessage(b)
	if err != nil {
		return fail(err.Error())
	}
	sub, err := a.dmPoster(hc, id, b)
	if err != nil {
		return fail(err.Error())
	}
	a.poller.steer.bind(sub.ID, hc.Env.Session, b.CursorAgentID)
	id.Agent, id.Drive = b.Agent, b.Drive
	if err := cmp.Or(a.poller.threads.recordDrive(hc.Ctx, sub.ID, b.Drive), a.uploadCardPictures(hc.Ctx, id, b)); err != nil {
		return fail(fallback(actionWrite, err))
	}
	if b.Card != nil {
		b.Card.dropUnopenable(hc.Ctx, id.Config.Links.Tailnet)
	}
	pages, linked := a.dmPagesOf(hc, id, b, blocks, texts)
	msg := pages[0]
	if b.Card != nil && b.Card.Replaces != "" && b.Card.Waits == "" {
		return a.replaceCardReply(hc, sub, id, b, linked, msg.tag)
	}
	if reply, answered := a.rewordAnswered(hc, sub, id, b); answered {
		return reply
	}
	under, err := a.dmThreadOf(hc, sub, id, b)
	if err != nil {
		return fail(err.Error())
	}
	tap, err := a.tapCardsFirst(hc.Ctx, id, hc.Env.Scope, id.DMChannelID, under, b, linked)
	if err != nil {
		return fail(err.Error() + "; nothing was sent")
	}
	thread, ts, posted, err := a.dmStatus(atStep(hc.Ctx, "status"), hc.DB, sub, id, under, msg)
	if errors.Is(err, errAskedAgain) {
		return fail(err.Error())
	}
	if err != nil && !posted {
		return fail(fallback(actionWrite, err))
	}
	if err != nil {
		return fail(err.Error())
	}
	shown, err := a.postLinkPages(hc, sub, id, thread, ts, pages)
	if err != nil {
		return fail(err.Error())
	}
	post := cardRef{id.DMChannelID, thread, ts}
	drawn, undrawn := a.placeTapCards(hc.Ctx, hc.DB, sub, id, post, tap)
	if refused := a.settleTapLine(hc.Ctx, id, post, shown, b, posted, tap.settles, undrawn); refused != "" {
		return fail(refused)
	}
	if posted && !b.AsHolder {
		a.answered(hc.Ctx, id, id.DMChannelID, thread, ts)
	}
	notePostWarning(hc.Ctx, a.linesCarried(hc.Ctx, id, post, a.cards.continued(id.DMChannelID, thread), b.Card))
	return a.tappedReply(hc, sub, id, thread, ts, b, shown, drawn)
}

func (a *app) undrawnWarning(id identity, post cardRef, asked []string, undrawn map[string]string) string {
	said := undrawnAsked(asked, undrawn)
	if len(said) == 0 {
		return ""
	}
	link := id.permalink(post.channel, post.ts, post.thread)
	a.poller.log.Printf("tap PRs drew no card beside %s: %s", link, strings.Join(said, "; "))
	return fmt.Sprintf("posted %s, so do not post it again, but drew no card for %s", link, strings.Join(said, "; "))
}

func (a *app) settleTapLine(ctx context.Context, id identity, post cardRef, pages []string, b opBody, posted bool, settles []string, undrawn map[string]string) string {
	if said := undrawnAsked(settles, undrawn); len(said) > 0 && posted && b.Card == nil {
		return a.takeDown(ctx, id, post, pages, said)
	}
	notePostWarning(ctx, a.undrawnWarning(id, post, settles, undrawn))
	return ""
}

func (a *app) takeDown(ctx context.Context, id identity, post cardRef, pages, said []string) string {
	link := id.permalink(post.channel, post.ts, post.thread)
	a.poller.log.Printf("tap PRs drew no card under %s, so it comes down: %s", link, strings.Join(said, "; "))
	stamps := []string{post.ts}
	for _, page := range pages {
		ref, err := parsePermalink(page)
		if err != nil {
			return fmt.Sprintf("posted %s, so do not post it again, but drew no card under it for %s, and its page %s reads as no Slack message to take down: %v", link, strings.Join(said, "; "), page, err)
		}
		stamps = append(stamps, ref.ts)
	}
	api := a.newAPI(id.Token)
	for _, ts := range stamps {
		if _, _, err := api.DeleteMessageContext(context.WithoutCancel(ctx), post.channel, ts); err != nil && !goneCardCodes[errorCode(err)] {
			return fmt.Sprintf("posted %s, so do not post it again, but drew no card under it for %s, and taking it down failed: %v", link, strings.Join(said, "; "), err)
		}
	}
	return fmt.Sprintf("drew no card under %s for %s, so took that post down; nothing was sent", link, strings.Join(said, "; "))
}

func operatorIdentity(ctx context.Context, db *sql.DB, channelID string) (identity, error) {
	id, err := loadIdentity(ctx, db)
	if err != nil || channelID == "" {
		return id, err
	}
	if at := id.at(channelID); at.DMChannelID == channelID {
		return at, nil
	}
	return identity{}, fmt.Errorf("%s is not one of your operator channels; make one with cc-slack operator-channel <name>", channelID)
}

func (a *app) handleOperatorChannel(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	a.operators.Lock()
	defer a.operators.Unlock()
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(fallback(actionChannel, err))
	}
	if b.ChannelID != "" {
		return a.renameOperatorChannel(hc, id, b)
	}
	if i := slices.IndexFunc(id.OperatorChannels, func(c operatorChannel) bool { return c.Name == b.Name }); i >= 0 {
		return ok(id.OperatorChannels[i])
	}
	user, err := a.userAPI(hc.Ctx, id)
	if err != nil {
		return fail(err.Error())
	}
	ch, err := user.CreateConversationContext(hc.Ctx, slack.CreateConversationParams{ChannelName: b.Name, IsPrivate: true})
	if err != nil {
		return fail(fmt.Sprintf("create the private channel #%s as you: %s", b.Name, errorCode(err)))
	}
	if _, err := user.InviteUsersToConversationContext(hc.Ctx, ch.ID, id.BotUserID); err != nil && errorCode(err) != "already_in_channel" {
		return fail(fmt.Sprintf("made #%s (%s) but could not invite the bot: %s", b.Name, ch.ID, errorCode(err)))
	}
	made := operatorChannel{ID: ch.ID, Name: b.Name}
	if err := storeJSON(operatorChannelsPath(), append(id.OperatorChannels, made)); err != nil {
		return fail(fmt.Sprintf("made #%s (%s) but could not record it, so run operator-channel again only after adding it by hand: %v", b.Name, ch.ID, err))
	}
	a.poller.reconcileAll()
	return ok(made)
}

func (a *app) handleTopicOrRename(topic daemon.HandlerFunc) daemon.HandlerFunc {
	return func(hc daemon.HandlerCtx) daemon.Reply {
		b, err := decodeBody(hc)
		if err != nil {
			return fail(err.Error())
		}
		if b.Name == "" && b.Purpose == "" {
			return topic(hc)
		}
		if b.Topic != "" {
			return fail("channel-topic sets a topic, or renames or describes an operator channel with name and purpose, never both in one call")
		}
		if b.ChannelID == "" {
			return fail("channel-topic with name or purpose needs the operator channel's channel_id (or a Slack url)")
		}
		return a.handleOperatorChannel(hc)
	}
}

func (a *app) renameOperatorChannel(hc daemon.HandlerCtx, id identity, b opBody) daemon.Reply {
	i := slices.IndexFunc(id.OperatorChannels, func(c operatorChannel) bool { return c.ID == b.ChannelID })
	if i < 0 {
		return fail(fmt.Sprintf("%s is not one of your operator channels; make one with cc-slack operator-channel <name>", b.ChannelID))
	}
	user, err := a.userAPI(hc.Ctx, id)
	if err != nil {
		return fail(err.Error())
	}
	renamed := slices.Clone(id.OperatorChannels)
	if b.Name != "" && b.Name != renamed[i].Name {
		ch, err := user.RenameConversationContext(hc.Ctx, b.ChannelID, b.Name)
		if err != nil {
			return fail(fmt.Sprintf("rename #%s (%s) to #%s as you: %s", id.OperatorChannels[i].Name, b.ChannelID, b.Name, errorCode(err)))
		}
		renamed[i].Name = ch.Name
		if err := storeJSON(operatorChannelsPath(), renamed); err != nil {
			return fail(fmt.Sprintf("renamed %s to #%s in Slack but could not record it, so fix its name in %s by hand: %v", b.ChannelID, ch.Name, operatorChannelsPath(), err))
		}
	}
	if b.Purpose != "" {
		if _, err := user.SetPurposeOfConversationContext(hc.Ctx, b.ChannelID, b.Purpose); err != nil {
			return fail(fmt.Sprintf("set the description of #%s (%s) as you: %s", renamed[i].Name, b.ChannelID, errorCode(err)))
		}
	}
	return ok(renamed[i])
}

func (a *app) dmPoster(hc daemon.HandlerCtx, id identity, b opBody) (subject.Subject, error) {
	caller, _, err := hc.Subjects.Start(hc.Ctx, hc.Window, hc.Scope, "", lifecycle, false)
	if err != nil || !b.AsHolder {
		return caller, err
	}
	hold, err := dmHolder(hc.Ctx, hc.DB, id.dm(), id.DMChannelID)
	if err != nil || hold.subject == "" {
		return caller, err
	}
	drives, err := a.poller.threads.drives(hc.Ctx, []string{hold.subject})
	if err != nil {
		return caller, err
	}
	if held, ok := drives[hold.subject]; !ok || held != b.Drive {
		return caller, nil
	}
	return hc.Subjects.Store.Get(hc.Ctx, hold.subject)
}

func (a *app) drawCardsOnly(hc daemon.HandlerCtx, id identity, b opBody) daemon.Reply {
	if err := refuseTapCards(id, id.DMChannelID, b.TapPRs); err != nil {
		return fail(err.Error())
	}
	if b.ThreadTS != "" && !slackTSPattern.MatchString(b.ThreadTS) {
		return fail(fmt.Sprintf("dm-status thread_ts %q is not a Slack ts", b.ThreadTS))
	}
	if err := a.missingDMThread(hc.Ctx, id, b.ThreadTS); err != nil {
		return fail(err.Error() + "; nothing was sent")
	}
	t := tapCards{undrawn: map[string]string{}}
	for _, pr := range a.tapPRs(hc.Ctx, id, hc.Env.Scope, b) {
		if pr.state.terminal() {
			return fail(fmt.Sprintf("drew no card for %s: it is %s; nothing was sent", prURL(pr.ref), pr.state.State))
		}
		t.ask = append(t.ask, pr.ref)
	}
	t.waiting = t.ask
	a.askCardCommand(hc.Ctx, id, id.DMChannelID, b.ThreadTS, &t)
	for i := range t.provided {
		t.provided[i].reasks = true
	}
	if said := undrawnAsked(b.TapPRs, t.undrawn); len(said) > 0 {
		return fail("drew no card for tap_prs " + strings.Join(said, "; ") + "; nothing was sent")
	}
	if b.DryRun {
		return ok(a.dryCards(id, t))
	}
	sub, err := a.dmPoster(hc, id, b)
	if err != nil {
		return fail(err.Error())
	}
	a.poller.steer.bind(sub.ID, hc.Env.Session, b.CursorAgentID)
	id.Agent, id.Drive = b.Agent, b.Drive
	if err := a.poller.threads.recordDrive(hc.Ctx, sub.ID, b.Drive); err != nil {
		return fail(fallback(actionWrite, err))
	}
	ctx := context.WithoutCancel(hc.Ctx)
	placed := a.postPRCards(ctx, hc.DB, id, id.DMChannelID, b.ThreadTS, cardBeside{}, t, func(thread string) error {
		return a.bindSessionThread(ctx, hc.DB, sub, id, thread)
	})
	if missed := a.cards.uncarded(placed, t.waiting); len(missed) > 0 {
		return fail(fmt.Sprintf("drew no card for tap_prs %s: its card was neither redrawn nor posted; the daemon log says why", prURLs(missed)))
	}
	return a.tappedReply(hc, sub, id, placed[0].thread, placed[0].ts, b, nil, tapDrawn{cards: placed})
}

// dryCards is a draw-only dm-status run with dry_run: each card the card command drew, checked and laid out as it would post, and nothing posted, bound or recorded, so a drive renders his Approve cards before an install goes live.
func (a *app) dryCards(id identity, t tapCards) map[string]any {
	now := a.now()
	verdict, reasons := "ok", []string{}
	drawn := []map[string]any{}
	for _, p := range t.provided {
		if err := p.Card.check(now, false, id.Config.Links.Tailnet); err != nil {
			verdict, reasons = "refused", append(reasons, fmt.Sprintf("%s#%d: %v", p.Repo, p.Number, err))
			continue
		}
		blocks, fold := p.Card.layout(cardView{at: now, now: now})
		drawn = append(drawn, map[string]any{"repo": p.Repo, "number": p.Number, "text": p.Card.text(), "blocks": blocks, "fold": fold})
	}
	return map[string]any{"verdict": verdict, "reason": strings.Join(reasons, "; "), "cards": drawn}
}

func (a *app) missingDMThread(ctx context.Context, id identity, thread string) error {
	if thread == "" {
		return nil
	}
	_, _, _, err := a.newAPI(id.Token).GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{ChannelID: id.DMChannelID, Timestamp: thread, Limit: 1})
	if err == nil || errorCode(err) != "thread_not_found" {
		return nil
	}
	return fmt.Errorf("thread %s is no thread in your DM with the app, and Slack posts a reply under a thread it cannot find at the DM root", thread)
}

func (a *app) replaceCardReply(hc daemon.HandlerCtx, sub subject.Subject, id identity, b opBody, linked []string, tag cardTag) daemon.Reply {
	old, err := a.replacedCard(id, b.Card.Replaces)
	if err != nil {
		return fail(err.Error())
	}
	tap, err := a.tapCardsFirst(hc.Ctx, id, hc.Env.Scope, id.DMChannelID, old.thread, b, linked)
	if err != nil {
		return fail(err.Error() + "; nothing was sent")
	}
	if err := a.replaceCard(hc.Ctx, id, old, *b.Card, tag, slices.Concat(b.TapPRs, linked)); err != nil {
		return fail(fallback(actionWrite, err))
	}
	drawn, undrawn := a.placeTapCards(hc.Ctx, hc.DB, sub, id, old, tap)
	notePostWarning(hc.Ctx, a.undrawnWarning(id, old, tap.settles, undrawn))
	return a.tappedReply(hc, sub, id, old.thread, old.ts, b, nil, drawn)
}

func (a *app) tappedReply(hc daemon.HandlerCtx, sub subject.Subject, id identity, thread, ts string, b opBody, pages []string, drawn tapDrawn) daemon.Reply {
	res := a.dmStatusReply(hc, sub.ID, id, thread, ts, b)
	if len(pages) > 0 {
		res["page_permalink"] = strings.Join(pages, " ")
	}
	if len(drawn.cards) > 0 {
		res["card_ts"], res["card_permalink"] = drawn.named(id)
	}
	return ok(res)
}

func (a *app) rewordAnswered(hc daemon.HandlerCtx, sub subject.Subject, id identity, b opBody) (daemon.Reply, bool) {
	if b.Card == nil || !b.Mirrored || b.Card.Waits == "" {
		return daemon.Reply{}, false
	}
	threads, err := a.poller.threads.sessionThreads(hc.Ctx, id.DMChannelID, sub.ID)
	if err != nil {
		return fail(err.Error()), true
	}
	if !a.cards.holds(id.DMChannelID, threads, *b.Card) {
		return a.refuseClosedPost(hc.Ctx, id, *b.Card)
	}
	card, reworded := a.cards.reword(id.DMChannelID, threads, *b.Card)
	if !reworded {
		return daemon.Reply{}, false
	}
	if _, err := a.cards.redraw(hc.Ctx, a.newAPI(id.Token), card.channel, card.thread, card.ts, a.now()); err != nil {
		return fail(fmt.Sprintf("edit answered card %q in place: %v", b.Card.Waits, err)), true
	}
	return ok(a.dmStatusReply(hc, sub.ID, id, card.thread, card.ts, b)), true
}

func (a *app) refuseClosedPost(ctx context.Context, id identity, card statusCard) (daemon.Reply, bool) {
	if card.Replaces == "" {
		return daemon.Reply{}, false
	}
	ref, _ := parsePermalink(card.Replaces)
	post, err := messageAt(ctx, a.newAPI(id.Token), id.DMChannelID, ref.threadTS, ref.ts)
	if err != nil {
		return fail(fmt.Sprintf("read the post waiting card %q replaces: %v", card.Waits, err)), true
	}
	if drawn, answers := copiedCard(post.Blocks.BlockSet, ref); drawn == nil || answers > 0 {
		return daemon.Reply{}, false
	}
	return fail(fmt.Errorf("waiting card %q replaces %s, a card with no answer left to tap; %w", card.Waits, card.Replaces, errAskedAgain).Error()), true
}

func (a *app) dmThreadOf(hc daemon.HandlerCtx, sub subject.Subject, id identity, b opBody) (string, error) {
	under := b.ThreadTS
	if b.About != "" {
		if b.Card != nil || b.Text == "" {
			return "", errors.New("about is for a text reply under a waiting card; a card names its card by card.waits, so drop about")
		}
		var err error
		if under, err = a.cardThread(hc.Ctx, sub.ID, id, b.About); err != nil {
			return "", err
		}
	}
	if err := a.missingDMThread(hc.Ctx, id, under); err != nil {
		return "", fmt.Errorf("%w: leave thread_ts out to post at the root, or answer a thread in another channel with slack_reply; nothing was sent", err)
	}
	if err := refuseTapCards(id, id.DMChannelID, b.TapPRs); err != nil {
		return "", fmt.Errorf("%w; nothing was sent", err)
	}
	return under, nil
}

func (a *app) dmPagesOf(hc daemon.HandlerCtx, id identity, b opBody, blocks []slack.Block, texts []string) ([]dmMessage, []string) {
	pages := make([]dmMessage, len(texts))
	var linked []string
	for i, text := range texts {
		b.Text = text
		pages[i] = a.dmMessageOf(hc, id, b, blocks)
		linked = append(linked, pages[i].linked...)
		b.Files, blocks = nil, nil
	}
	return pages, linked
}

func (a *app) postLinkPages(hc daemon.HandlerCtx, sub subject.Subject, id identity, thread, ts string, pages []dmMessage) ([]string, error) {
	shown := make([]string, 0, len(pages)-1)
	for n, page := range pages[1:] {
		_, pageTS, _, err := a.dmStatus(atStep(hc.Ctx, fmt.Sprintf("page:%d", n+1)), hc.DB, sub, id, thread, page)
		if err != nil {
			return nil, fmt.Errorf("posted the start of this post at %s, so do not post it again, but its next page failed: %w", id.permalink(id.DMChannelID, ts, thread), err)
		}
		shown = append(shown, id.permalink(id.DMChannelID, pageTS, thread))
	}
	return shown, nil
}

func (a *app) dmMessageOf(hc daemon.HandlerCtx, id identity, b opBody, blocks []slack.Block) dmMessage {
	texts, _ := a.linkPRs(hc.Ctx, id, hc.Env.Scope, withoutHidden(b.Text))
	msg := dmMessage{text: texts[0], blocks: blocks, files: b.Files, card: b.Card, rootOnly: b.RootOnly}
	if b.Card == nil {
		msg.linked = a.linkedTapPRs(b, texts[0])
		msg.text, msg.previews = a.linkPreviews(hc.Ctx, id, id.DMChannelID, texts[0], nil)
		return msg
	}
	texts, _ = a.linkPRs(hc.Ctx, id, hc.Env.Scope, b.Card.Body, b.Card.Title)
	msg.linked = a.linkedTapPRs(b, texts[0])
	b.Card.Body, msg.previews = a.linkPreviews(hc.Ctx, id, id.DMChannelID, texts[0], b.Card.refIDs())
	msg.tag = gitCardTag(hc.Ctx, hc.Env.Session, hc.Env.Scope)
	a.describeCardPRs(hc.Ctx, id, b.Card)
	return msg
}

func (a *app) replacedCard(id identity, replaces string) (cardRef, error) {
	ref, err := parsePermalink(replaces)
	if err != nil {
		return cardRef{}, err
	}
	stored, _ := a.cards.cardAt(id.DMChannelID, ref.ts)
	return cardRef{id.DMChannelID, cmp.Or(stored.thread, ref.threadTS, ref.ts), ref.ts}, nil
}

func (a *app) replaceCard(ctx context.Context, id identity, old cardRef, card statusCard, tag cardTag, taps []string) error {
	card.Replaces = ""
	api := a.newAPI(id.Token)
	now := a.now()
	tapped := map[string]bool{}
	for _, pr := range taps {
		if found, ok := parseRef(pr); ok {
			tapped[found.key()] = true
		}
	}
	a.cards.keepCarried(id.DMChannelID, old.thread, tapped, now)
	var err error
	if a.cards.markReply(id.DMChannelID, old.thread, old.ts, func(m *liveMessage) {
		m.Card, m.Tapped, m.Hint, m.Final, m.Unfolded, m.Edited = card, "", "", true, false, false
	}) {
		_, err = a.cards.redraw(ctx, api, id.DMChannelID, old.thread, old.ts, now)
	} else {
		v := cardView{tag: tag, at: now, now: now, final: true, pictures: id.Config.Pictures}
		err = updateMessage(ctx, api, id.DMChannelID, old.ts, card.text(), card.replyBlocks(v), card.entities(card.prEntities(v)...)...)
	}
	if err != nil {
		return fmt.Errorf("replace card %s in place: %w", old.ts, err)
	}
	if err := unmarkWithdrawn(ctx, api, cardRef{channel: id.DMChannelID, ts: old.ts}); err != nil {
		a.poller.log.Printf("card %s replaced, but its withdrawn mark stays: %v", old.ts, err)
	}
	return nil
}

func (a *app) uploadCardPictures(ctx context.Context, id identity, b opBody) error {
	if b.Card == nil {
		return nil
	}
	images, err := allImages(b.Files)
	if err != nil {
		return err
	}
	if !images {
		return errors.New("a card attaches PNG, JPEG, GIF, or WebP images only")
	}
	var drawn []string
	for _, artifact := range b.Card.Artifacts {
		if artifact.Image != "" {
			drawn = append(drawn, artifact.Image)
		}
	}
	if images, err = allImages(drawn); err != nil {
		return err
	}
	if !images {
		return errors.New("an artifact's image is a PNG, JPEG, GIF, or WebP")
	}
	pictures := slices.Concat(b.Files, drawn)
	lines, err := loadPictures(ctx, b.Card.pictureLines())
	if err != nil || len(pictures)+len(lines) == 0 {
		return err
	}
	if b.Card.ImagesHash, err = hashFiles(pictures, lines...); err != nil {
		return err
	}
	if shown := a.cards.shownImages(id.DMChannelID, *b.Card); shown != nil {
		b.Card.Images = shown
		return nil
	}
	b.Card.Images, err = uploadPictures(ctx, id, pictures, lines...)
	return err
}

func hashFiles(paths []string, lines ...loadedPicture) (string, error) {
	if len(paths)+len(lines) == 0 {
		return "", nil
	}
	sum := sha256.New()
	for _, path := range paths {
		body, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		file := sha256.Sum256(body)
		sum.Write(file[:])
	}
	for _, line := range lines {
		for _, part := range [][]byte{line.body, []byte(line.Title), []byte(line.Source)} {
			digest := sha256.Sum256(part)
			sum.Write(digest[:])
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (a *app) dmStatusReply(hc daemon.HandlerCtx, subjectID string, id identity, thread, ts string, b opBody) map[string]string {
	res := map[string]string{"channel_id": id.DMChannelID, "thread_ts": thread, "channel": string(a.channelState(hc, subjectID))}
	if ts != "" {
		res["ts"], res["permalink"] = ts, id.permalink(id.DMChannelID, ts, thread)
	}
	if handPostedQuestion(b) {
		res["warning"] = questionOnBoard
	}
	if refusal := postWarningsIn(hc.Ctx); refusal != "" {
		res["warning"] = strings.TrimSpace(res["warning"] + " " + refusal)
	}
	return res
}

func (a *app) handleCardFold(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.URL == "" {
		return fail("card-fold needs url, the card's Slack permalink")
	}
	if b.ChannelID == "" || b.TS == "" {
		return fail(fmt.Sprintf("card-fold url %q names no Slack message", b.URL))
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	folded, err := a.cards.foldCard(hc.Ctx, a.newAPI(id.Token), id, b.ChannelID, b.messageThread(), b.TS, b.Waits)
	if err != nil {
		return fail(err.Error())
	}
	return ok(map[string]int{"folded": folded})
}

func cardAnswerRefusal(b opBody) string {
	switch {
	case strings.TrimSpace(b.Label) == "":
		return "card-answer needs the answer's label, or a write-in with other"
	case b.URL == "":
		return "card-answer needs url, the Slack card's permalink"
	case b.Via == "":
		return "card-answer needs via, the url of the surface the answer came from"
	case b.Withdrawn && (b.Settled || b.Other):
		return "card-answer withdrawn takes the reason as its label, without settled or other"
	case b.Settled && !b.Other:
		return "card-answer settled takes a written-in outcome with other"
	case b.Surface != "" && b.Surface != surfaceDashboard:
		return "card-answer surface is dashboard, or empty for a cc-present board"
	case b.BoardSession != "" && (b.Surface != "" || b.Settled || b.Withdrawn || isSlackPermalink(b.Via)):
		return "card-answer board_session applies only to a cc-present board answer"
	case b.Replaces != "" && (!b.Settled || !slackTSPattern.MatchString(b.Replaces)):
		return "card-answer replaces takes the Slack action ts of the tap a settled write-in replaces"
	}
	return ""
}

func (a *app) handleCardAnswer(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if refusal := cardAnswerRefusal(b); refusal != "" {
		return fail(refusal)
	}
	label := b.Label
	if b.Other || b.Withdrawn {
		label = strings.TrimSpace(withoutHidden(label))
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	res, err := a.poller.answerElsewhere(hc.Ctx, id, b.Waits, b.URL, label, b.Other, b.Settled, b.Withdrawn, b.Via, b.Surface, b.Replaces, b.BoardSession)
	if err != nil {
		return fail(err.Error())
	}
	return ok(res)
}

func (a *app) handleCardReopen(hc daemon.HandlerCtx) daemon.Reply {
	b, err := decodeBody(hc)
	if err != nil {
		return fail(err.Error())
	}
	if b.URL == "" {
		return fail("card-reopen needs url, the card's permalink")
	}
	id, err := loadIdentity(hc.Ctx, hc.DB)
	if err != nil {
		return fail(err.Error())
	}
	if b.Via == "" {
		err = a.poller.reopenAnswer(hc.Ctx, id, b.URL)
	} else {
		err = a.poller.reopenGiven(hc.Ctx, id, b.URL, b.Via)
	}
	if err != nil {
		return fail(err.Error())
	}
	return ok(map[string]bool{"reopened": true})
}

func checkDMStatus(b opBody, now time.Time, id identity) error {
	tailnet := id.Config.Links.Tailnet
	switch {
	case b.Card != nil && (b.Text != "" || len(b.Blocks) > 0 || (len(b.Files) > 0 && b.Card.Waits == "")):
		return errors.New("dm-status takes a card, or blocks and files, never both; only a waiting card carries images")
	case b.Card == nil && b.Text == "" && len(b.Files) == 0:
		return errors.New("dm-status needs a card, text, or files")
	case b.RootOnly && (b.Card == nil || b.ThreadTS != ""):
		return errors.New("dm-status root_only redraws the session's root card; it takes a card and no thread_ts")
	case b.ThreadTS != "" && !slackTSPattern.MatchString(b.ThreadTS):
		return fmt.Errorf("dm-status thread_ts %q is not a Slack ts", b.ThreadTS)
	case b.Card != nil && !b.Card.supersedesIn(id.DMChannelID):
		return errors.New("a card supersedes only the bot's earlier posts in your DM with the app")
	case b.Card != nil && b.Mirrored:
		return b.Card.checkMirrored(now, b.RootOnly, tailnet)
	case b.Card != nil:
		return b.Card.check(now, b.RootOnly, tailnet)
	}
	return nil
}

var errAskedAgain = errors.New("ask again under a new waits id")

type dmMessage struct {
	text     string
	blocks   []slack.Block
	files    []string
	card     *statusCard
	tag      cardTag
	rootOnly bool
	previews []slack.Attachment
	linked   []string
}

func (a *app) dmStatus(ctx context.Context, db *sql.DB, sub subject.Subject, id identity, under string, msg dmMessage) (string, string, bool, error) {
	if under != "" {
		if err := a.bindSessionThread(ctx, db, sub, id, under); err != nil {
			return "", "", false, err
		}
	}
	if msg.card != nil {
		thread, ts, posted, err := a.cardStatus(ctx, db, sub, id, under, msg)
		if err == nil && posted && len(msg.previews) > 0 {
			if _, err := a.post(substep(ctx, "previews"), db, id, id.DMChannelID, thread, linkedPage{text: linkPreviewsLead, previews: msg.previews}, nil, false); err != nil {
				a.poller.log.Printf("previews under card %s: %v", ts, err)
			}
		}
		return thread, ts, posted, err
	}
	res, err := a.post(ctx, db, id, id.DMChannelID, under, linkedPage{text: msg.text, blocks: msg.blocks, previews: msg.previews}, msg.files, len(msg.blocks) == 0)
	if res.TS == "" {
		return "", "", false, err
	}
	if under == "" {
		err = cmp.Or(err, a.bindSessionThread(ctx, db, sub, id, res.TS))
	}
	return cmp.Or(under, res.TS), res.TS, true, err
}

func (a *app) cardStatus(ctx context.Context, db *sql.DB, sub subject.Subject, id identity, under string, msg dmMessage) (string, string, bool, error) {
	thread, ts, posted, was, err := a.placeStatusCard(ctx, db, sub, id, under, msg)
	if err != nil || ts == "" {
		return thread, ts, posted, err
	}
	placed := cardRef{id.DMChannelID, thread, ts}
	for _, old := range was {
		if err := a.cards.withdrawCopies(ctx, id, placed, old); err != nil {
			a.poller.log.Printf("card %s drawn again, but older copies of %s keep their buttons: %v", ts, old, err)
		}
	}
	if slices.Contains(was, ts) {
		return thread, ts, posted, nil
	}
	if err := a.cards.redrawCopies(ctx, id, placed); err != nil {
		a.poller.log.Printf("card %s drawn again with its words, but its copies keep the buttons they were drawn with: %v", ts, err)
	}
	return thread, ts, posted, nil
}

func (a *app) placeStatusCard(ctx context.Context, db *sql.DB, sub subject.Subject, id identity, under string, msg dmMessage) (string, string, bool, []string, error) {
	cards := a.cards
	cards.mu.Lock()
	defer cards.mu.Unlock()
	threads, err := a.poller.threads.sessionThreads(ctx, id.DMChannelID, sub.ID)
	if err != nil {
		return "", "", false, nil, err
	}
	if msg.rootOnly {
		thread, posted, err := a.rootCard(ctx, db, sub, id, threads, msg)
		return thread, "", posted, nil, err
	}
	card := *msg.card
	replaces := ""
	if card.Replaces != "" {
		ref, err := parsePermalink(card.Replaces)
		if err != nil {
			return "", "", false, nil, err
		}
		stored, _ := cards.storedCard(id.DMChannelID, ref.ts)
		under, replaces, card.Replaces = cmp.Or(stored.thread, ref.threadTS, ref.ts), ref.ts, ""
	}
	place, err := cards.placeFor(id.DMChannelID, under, replaces, threads, card)
	if err != nil {
		return "", "", false, nil, err
	}
	if place.nothing {
		return "", "", false, nil, nil
	}
	t, prior, asked, superseded := place.thread, place.prior, place.asked, place.superseded
	was := place.withdraws(card)
	t.apply(card, msg.tag, a.now(), false)
	placed, err := a.placeCard(ctx, db, id, t, asked)
	if err != nil {
		return "", "", false, nil, err
	}
	if place.revived && asked != nil {
		if err := unmarkWithdrawn(ctx, a.newAPI(id.Token), cardRef{channel: id.DMChannelID, ts: asked.TS}); err != nil {
			a.poller.log.Printf("card %s asked again in place, but its withdrawn mark stays: %v", asked.TS, err)
		}
	}
	t.keep(card, placed)
	var changed []string
	if superseded != nil {
		cards.forget(prior, superseded.TS)
		changed = append(changed, threadKey(prior.Channel, prior.Thread))
	}
	for _, older := range place.older {
		cards.forget(older.thread, older.card.TS)
		changed = append(changed, threadKey(older.thread.Channel, older.thread.Thread))
		a.markReworded(ctx, id, older.card, t, placed)
	}
	askedAgainLine := askedAgain(card.Title, id.permalink(id.DMChannelID, placed.TS, t.Thread))
	if asked == nil {
		changed = append(changed, cards.retire(card.Supersedes, placed.TS, askedAgainLine)...)
	}
	changed = append(changed, cards.dropReplaced(t, replaces, placed)...)
	cards.commit(t, changed...)
	if superseded != nil {
		a.foldSuperseded(ctx, id, superseded, t, placed)
	}
	if asked == nil {
		a.poller.noteSuperseded(ctx, id, card.Supersedes, askedAgainLine)
	}
	if prior != nil && asked != nil {
		return t.Thread, placed.TS, true, was, nil
	}
	if err := a.bindSessionThread(ctx, db, sub, id, t.Thread); err != nil {
		return "", placed.TS, true, nil, err
	}
	return t.Thread, placed.TS, true, was, nil
}

func (a *app) foldSuperseded(ctx context.Context, id identity, superseded *liveMessage, t *liveThread, placed *liveMessage) {
	now := a.now()
	line := withdrawnLine("updated with new rows", id.permalink(id.DMChannelID, placed.TS, t.Thread), superseded.TS, clock(now, now), false)
	text, blocks := foldedCard(cmp.Or(withoutHidden(superseded.Card.Title), superseded.Card.emoji()), line)
	if err := updateMessage(ctx, a.newAPI(id.Token), id.DMChannelID, superseded.TS, text, blocks); err != nil && !goneCardCodes[errorCode(err)] {
		a.poller.log.Printf("card %s/%s superseded by %s not folded: %v", id.DMChannelID, superseded.TS, placed.TS, err)
	}
}

func (a *app) markReworded(ctx context.Context, id identity, old *liveMessage, t *liveThread, placed *liveMessage) {
	v := t.view(placed, a.now(), a.cards.canvas())
	v.final = true
	blocks := placed.Card.replyBlocks(v)
	line := mrkdwn(cardCopyBlock+"-reworded", cardRewordedLine+" · "+slackLink(id.permalink(id.DMChannelID, placed.TS, t.Thread), "answer the new card"))
	if err := updateMessage(ctx, a.newAPI(id.Token), id.DMChannelID, old.TS, placed.Card.replyText(v), slices.Insert(blocks, len(blocks)-1, line)); err != nil {
		a.poller.log.Printf("card %s/%s asked again with new words at %s, but it keeps its buttons: %v", id.DMChannelID, old.TS, placed.TS, err)
	}
}

type cardPlace struct {
	thread            *liveThread
	prior             *liveThread
	older             []heldCard
	asked, superseded *liveMessage
	nothing, revived  bool
}

func (p cardPlace) withdraws(card statusCard) []string {
	var was []string
	if p.asked != nil && (p.revived || reworded(p.asked.Card, card)) {
		was = append(was, p.asked.TS)
	}
	for _, older := range p.older {
		was = append(was, older.card.TS)
	}
	return was
}

func reworded(was, now statusCard) bool {
	return now.Waits != "" && was.Waits != "" && !sameCard(was, now)
}

func (l *liveCards) placeFor(channel, under, replaces string, threads []string, card statusCard) (cardPlace, error) {
	place := cardPlace{thread: l.draft(channel, under)}
	place.prior, place.older = l.holders(channel, threads, card)
	if place.prior != nil {
		answer, done := place.prior.Answers[card.Waits]
		if card.Waits != "" && done && !answer.Withdrawn {
			return place, fmt.Errorf("waiting card %q was answered with %q at %s; %w",
				card.Waits, answer.Label, answer.At.In(pacific).Format(cardTimeLayout), errAskedAgain)
		}
		place.revived = card.Waits != "" && done
		place.asked = place.prior.kept(card)
	}
	switch {
	case place.asked != nil && card.gainsRows(place.asked.Card):
		place.superseded, place.asked = place.asked, nil
		place.thread.carryAnswers(place.prior)
	case place.asked != nil:
		place.thread = l.draft(place.prior.Channel, place.prior.Thread)
	case card.Group != "" && len(card.Rows) == 0:
		place.nothing = true
	}
	if place.asked == nil && place.superseded == nil && replaces != "" {
		place.asked = &liveMessage{TS: replaces}
	}
	if place.revived {
		delete(place.thread.Answers, card.Waits)
	}
	return place, nil
}

func (a *app) placeCard(ctx context.Context, db *sql.DB, id identity, t *liveThread, asked *liveMessage) (*liveMessage, error) {
	placed := t.Reply
	text, blocks := t.replyMessage(t.Reply, a.now(), a.cards.canvas())
	prs := placed.Card.prEntities(t.view(placed, a.now(), a.cards.canvas()))
	carrier := asked != nil && asked.TS == t.Thread
	var more [][]slack.Block
	if carrier {
		var carried []slack.WorkObjectEntity
		blocks, more, carried = a.cards.withCarried(t, blocks, a.now())
		prs = append(prs, carried...)
	}
	entities := placed.Card.entities(prs...)
	write := func(do func() error) error {
		if !placed.Card.hostsFiles() {
			return do()
		}
		return whileProcessing(ctx, do)
	}
	if asked != nil {
		placed.TS = asked.TS
		if err := write(func() error {
			return updateMessage(ctx, a.newAPI(id.Token), id.DMChannelID, asked.TS, text, blocks, entities...)
		}); err != nil {
			return nil, fmt.Errorf("edit card %q in place: %w", cmp.Or(placed.Card.Waits, placed.Card.Group, placed.Card.Key), err)
		}
		if !carrier {
			return placed, nil
		}
		continued, err := a.cards.continueCarried(ctx, a.newAPI(id.Token), id.DMChannelID, t.Thread, t.Continued, more)
		t.Continued = continued
		if err != nil {
			t.Stale = true
			a.poller.log.Printf("card %s/%s: the cards it carries past Slack's %d blocks did not all reach its thread, so the next redraw tries again: %v", id.DMChannelID, asked.TS, cardMaxBlocks, err)
		}
		return placed, nil
	}
	var res postResult
	if err := write(func() (err error) {
		res, err = a.postCard(ctx, db, id, t, func(d canvas) (string, []slack.Block) { return t.replyMessage(placed, a.now(), d) }, entities...)
		return err
	}); err != nil {
		return nil, err
	}
	placed.TS, t.Thread = res.TS, cmp.Or(t.Thread, res.TS)
	return placed, nil
}

func (a *app) rootCard(ctx context.Context, db *sql.DB, sub subject.Subject, id identity, threads []string, msg dmMessage) (string, bool, error) {
	cards := a.cards
	now := a.now()
	prior := cards.rooted(id.DMChannelID, threads)
	if prior == nil {
		t := &liveThread{Channel: id.DMChannelID}
		t.apply(*msg.card, msg.tag, now, true)
		res, err := a.postCard(ctx, db, id, t, func(d canvas) (string, []slack.Block) { return t.rootMessage(now, d) }, msg.card.entities()...)
		if err != nil {
			return "", false, err
		}
		t.Thread, t.Root.TS = res.TS, res.TS
		cards.commit(t)
		if err := a.bindSessionThread(ctx, db, sub, id, t.Thread); err != nil {
			return "", true, err
		}
		return t.Thread, true, nil
	}
	t := cards.draft(prior.Channel, prior.Thread)
	t.apply(*msg.card, msg.tag, now, true)
	text, blocks := t.rootMessage(now, cards.canvas())
	if err := updateMessage(ctx, a.newAPI(id.Token), id.DMChannelID, t.Thread, text, blocks, msg.card.entities()...); err != nil {
		return "", false, fmt.Errorf("redraw status card root %s/%s: %w", id.DMChannelID, t.Thread, err)
	}
	cards.commit(t)
	return t.Thread, true, nil
}

func (a *app) bindSessionThread(ctx context.Context, db *sql.DB, sub subject.Subject, id identity, thread string) error {
	if err := a.openSessionThread(ctx, db, sub, id.DMChannelID, thread); err != nil {
		return err
	}
	a.poller.nudge(cursorKey{id.DMChannelID, thread}, cursorKey{id.DMChannelID, ""})
	return nil
}

func (a *app) cardThread(ctx context.Context, subjectID string, id identity, waits string) (string, error) {
	threads, err := a.poller.threads.sessionThreads(ctx, id.DMChannelID, subjectID)
	if err != nil {
		return "", err
	}
	thread, found := a.cards.threadAbout(id.DMChannelID, threads, waits)
	if !found {
		return "", fmt.Errorf("no waiting card %q in your DM to reply under", waits)
	}
	return thread, nil
}

func (a *app) openSessionThread(ctx context.Context, db *sql.DB, sub subject.Subject, dmChannelID, threadTS string) error {
	now := a.now()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin session thread tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO cursors(channel_id, thread_ts, oldest_ts, next_poll_at) VALUES (?, '', ?, ?)
		ON CONFLICT(channel_id, thread_ts) DO UPDATE SET next_poll_at = MIN(next_poll_at, excluded.next_poll_at)`,
		dmChannelID, threadTS, now.UnixMilli()); err != nil {
		return fmt.Errorf("claim DM cursor: %w", err)
	}
	if err := claimCursor(ctx, tx, dmChannelID, threadTS, threadTS, now, true); err != nil {
		return err
	}
	if err := subscribeDM(ctx, tx, sub.ID, dmChannelID, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit session thread: %w", err)
	}
	return a.poller.threads.bind(ctx, dmChannelID, threadTS, sub.ID)
}
