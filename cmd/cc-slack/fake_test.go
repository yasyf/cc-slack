package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/agent"
	"github.com/yasyf/cc-interact/event"
	"github.com/yasyf/cc-interact/store"
	"github.com/yasyf/cc-interact/subject"
	spawnllm "github.com/yasyf/spawnllm/go"
)

type fakePost struct {
	channelID   string
	threadTS    string
	text        string
	username    string
	iconURL     string
	ts          string
	broadcast   bool
	unfurlLinks string
	blocks      string
	metadata    string
	attachments string
	request     string
	step        string
	parse       string
}

const fakeEditedAt = "9999999999.000000"

type fakeEdit struct {
	channelID   string
	ts          string
	text        string
	blocks      string
	metadata    string
	attachments string
	unfurlLinks string
	parse       string
	fileIDs     string
}

type fakeSlack struct {
	mu        sync.Mutex
	uploads   map[string][]byte
	downloads map[string][]byte
	complete  [][]slack.FileSummary
	shared    map[string]slack.Share
	files     map[string]slack.File
	pending   int
	auth      slack.AuthTestResponse
	users     map[string]*slack.User
	channels  map[string][]slack.Message
	listed    []slack.Channel
	dms       map[string][]string
	errs      map[string][]error
	calls     map[string]int
	oldest    []string
	posts     []fakePost
	edits     []fakeEdit
	deletes   []fakeEdit
	reactions []fakeEdit
	pins      []slack.ItemRef
	statuses  []slack.AssistantThreadsSetStatusParameters
	streams   []url.Values
	sequence  []string
	joined    []string
	created   []string
	private   []string
	archived  []string
	invites   map[string][]string
	topics    map[string]string
	cards     []slack.WorkObjectEntity
	asked     []string
	searched  []string
	matches   []slack.SearchMessage
	clock     int64
	canvases  map[string]fakeCanvas
	renamed   map[string]string
	purposes  map[string]string
	gone      []string
	elsewhere map[string]bool
}

type fakeCanvas struct {
	tab, title, page string
}

func newFakeSlack() *fakeSlack {
	return &fakeSlack{
		auth:      slack.AuthTestResponse{URL: "https://acme.slack.com/", TeamID: "T1", UserID: "UBOT", BotID: "BBOT"},
		users:     map[string]*slack.User{},
		channels:  map[string][]slack.Message{},
		dms:       map[string][]string{},
		errs:      map[string][]error{},
		calls:     map[string]int{},
		uploads:   map[string][]byte{},
		downloads: map[string][]byte{},
		shared:    map[string]slack.Share{},
		files:     map[string]slack.File{},
		invites:   map[string][]string{},
		topics:    map[string]string{},
		canvases:  map[string]fakeCanvas{},
		renamed:   map[string]string{},
		purposes:  map[string]string{},
		elsewhere: map[string]bool{},
		clock:     1_800_000_000,
	}
}

func (f *fakeSlack) call(method string) error {
	f.calls[method]++
	f.sequence = append(f.sequence, method)
	queue := f.errs[method]
	if len(queue) == 0 {
		return nil
	}
	f.errs[method] = queue[1:]
	return queue[0]
}

func (f *fakeSlack) DocCardsContext(_ context.Context, serviceURL, channelID, text string) ([]slack.WorkObjectEntity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, serviceURL+" "+channelID+" "+text)
	if err := f.call("doc-cards"); err != nil {
		return nil, err
	}
	return f.cards, nil
}

const methodRawMessage = methodReplies + " one message"

func (f *fakeSlack) RawMessage(_ context.Context, channelID, _, ts string) (json.RawMessage, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(methodRawMessage); err != nil {
		return nil, err
	}
	for _, m := range f.channels[channelID] {
		if m.Timestamp == ts {
			return mustJSON(m), nil
		}
	}
	return nil, errMessageGone
}

func historyOf(channelID string) string { return methodHistory + " " + channelID }

func repliesOf(channelID, threadTS string) string {
	return methodReplies + " " + channelID + "/" + threadTS
}

func (f *fakeSlack) fail(method string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs[method] = append(f.errs[method], err)
}

func (f *fakeSlack) threadElsewhere(channelID, ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.elsewhere[channelID+"/"+ts] = true
}

func (f *fakeSlack) repliesOldest() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.oldest)
}

func (f *fakeSlack) setText(ts, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for ch, msgs := range f.channels {
		for i, m := range msgs {
			if m.Timestamp == ts {
				f.channels[ch][i].Text = text
			}
		}
	}
}

func (f *fakeSlack) remove(channelID, ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[channelID] = slices.DeleteFunc(f.channels[channelID], func(m slack.Message) bool { return m.Timestamp == ts })
}

func (f *fakeSlack) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

func (f *fakeSlack) callTotal() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		n += c
	}
	return n
}

func (f *fakeSlack) add(channelID string, m slack.Message) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.channels[channelID] = append(f.channels[channelID], m)
}

func (f *fakeSlack) AuthTestContext(context.Context) (*slack.AuthTestResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("auth.test"); err != nil {
		return nil, err
	}
	auth := f.auth
	return &auth, nil
}

func (f *fakeSlack) GetUserByEmailContext(_ context.Context, email string) (*slack.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("users.lookupByEmail"); err != nil {
		return nil, err
	}
	for _, u := range f.users {
		if u.Profile.Email == email {
			return u, nil
		}
	}
	return nil, slack.SlackErrorResponse{Err: "users_not_found"}
}

func (f *fakeSlack) GetUsersContext(_ context.Context, _ ...slack.GetUsersOption) ([]slack.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("users.list"); err != nil {
		return nil, err
	}
	var out []slack.User
	for _, u := range f.users {
		out = append(out, *u)
	}
	return out, nil
}

func (f *fakeSlack) GetUserInfoContext(_ context.Context, user string) (*slack.User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("users.info"); err != nil {
		return nil, err
	}
	if u, ok := f.users[user]; ok {
		return u, nil
	}
	return nil, slack.SlackErrorResponse{Err: "user_not_found"}
}

func (f *fakeSlack) OpenConversationContext(_ context.Context, params *slack.OpenConversationParameters) (*slack.Channel, bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.open"); err != nil {
		return nil, false, false, err
	}
	ch := &slack.Channel{}
	ch.ID = "D" + params.Users[0]
	if len(params.Users) > 1 {
		ch.ID = "G" + strings.Join(params.Users, "")
	}
	f.dms[ch.ID] = slices.Clone(params.Users)
	return ch, false, false, nil
}

func (f *fakeSlack) GetConversationInfoContext(_ context.Context, input *slack.GetConversationInfoInput) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.info"); err != nil {
		return nil, err
	}
	for _, c := range f.listed {
		if c.ID == input.ChannelID {
			ch := c
			return &ch, nil
		}
	}
	ch := &slack.Channel{}
	ch.ID = input.ChannelID
	ch.Name = strings.ToLower(input.ChannelID)
	if users, found := f.dms[input.ChannelID]; found {
		ch.IsIM, ch.IsMpIM = len(users) == 1, len(users) > 1
		if ch.IsIM {
			ch.User = users[0]
		}
	}
	return ch, nil
}

func (f *fakeSlack) GetUsersInConversationContext(_ context.Context, params *slack.GetUsersInConversationParameters) ([]string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.members"); err != nil {
		return nil, "", err
	}
	return append([]string{f.auth.UserID}, f.dms[params.ChannelID]...), "", nil
}

func (f *fakeSlack) JoinConversationContext(_ context.Context, channelID string) (*slack.Channel, string, []string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.join"); err != nil {
		return nil, "", nil, err
	}
	f.joined = append(f.joined, channelID)
	return &slack.Channel{}, "", nil, nil
}

func (f *fakeSlack) PostMessageContext(ctx context.Context, channelID string, options ...slack.MsgOption) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("chat.postMessage"); err != nil {
		return "", "", err
	}
	values, err := sentForm(channelID, options...)
	if err != nil {
		return "", "", err
	}
	if err := f.checkPicturesShared(channelID, values); err != nil {
		return "", "", err
	}
	f.clock++
	ts := fmt.Sprintf("%d.000000", f.clock)
	thread := values.Get("thread_ts")
	if f.elsewhere[channelID+"/"+thread] {
		thread = ""
	}
	p := fakePost{
		channelID: channelID, threadTS: thread, text: values.Get("text"),
		username: values.Get("username"), iconURL: values.Get("icon_url"), ts: ts,
		broadcast: values.Get("reply_broadcast") == "true", unfurlLinks: values.Get("unfurl_links"), blocks: values.Get("blocks"),
		metadata: values.Get("metadata"), attachments: values.Get("attachments"), parse: values.Get("parse"),
	}
	if r, keyed := ctx.Value(requestCtxKey{}).(request); keyed {
		p.request = r.key
	}
	p.step, _ = ctx.Value(stepCtxKey{}).(string)
	f.posts = append(f.posts, p)
	var attachments []slack.Attachment
	if p.attachments != "" {
		if err := json.Unmarshal([]byte(p.attachments), &attachments); err != nil {
			return "", "", err
		}
	}
	var blocks slack.Blocks
	if p.blocks != "" {
		if err := json.Unmarshal([]byte(p.blocks), &blocks); err != nil {
			return "", "", err
		}
	}
	var metadata slack.SlackMetadata
	if p.metadata != "" {
		if err := json.Unmarshal([]byte(p.metadata), &metadata); err != nil {
			return "", "", err
		}
	}
	f.channels[channelID] = append(f.channels[channelID], slack.Message{Msg: slack.Msg{
		Timestamp: ts, ThreadTimestamp: p.threadTS, User: f.auth.UserID, BotID: f.auth.BotID, Username: p.username, Text: p.text,
		Blocks: blocks, Metadata: metadata, Attachments: attachments,
	}})
	return channelID, ts, nil
}

type formCapture struct{ values url.Values }

func (c *formCapture) Do(r *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	if c.values, err = url.ParseQuery(string(body)); err != nil {
		return nil, err
	}
	return &http.Response{
		StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(strings.NewReader(`{"ok":true}`)), Request: r,
	}, nil
}

func sentForm(channelID string, options ...slack.MsgOption) (url.Values, error) {
	capture := &formCapture{}
	if _, _, err := slack.New("xoxb-fake", slack.OptionHTTPClient(capture)).PostMessageContext(context.Background(), channelID, options...); err != nil {
		return nil, err
	}
	return capture.values, nil
}

func (f *fakeSlack) SetAssistantThreadsStatusContext(_ context.Context, params slack.AssistantThreadsSetStatusParameters) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("assistant.threads.setStatus"); err != nil {
		return err
	}
	if len(params.LoadingMessages) > workingLineMaxMessages {
		return slack.SlackErrorResponse{Err: "invalid_arguments"}
	}
	for _, line := range params.LoadingMessages {
		if line == "" || runes(line) > workingLineMaxRunes {
			return slack.SlackErrorResponse{Err: "invalid_arguments"}
		}
	}
	f.statuses = append(f.statuses, params)
	return nil
}

func (f *fakeSlack) StartStreamContext(_ context.Context, channelID string, options ...slack.MsgOption) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	values, err := sentForm(channelID, options...)
	if err != nil {
		return "", "", err
	}
	f.streams = append(f.streams, values)
	return channelID, "1791000000.000900", f.call("chat.startStream")
}

func (f *fakeSlack) AppendStreamContext(_ context.Context, channelID, timestamp string, _ ...slack.MsgOption) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return channelID, timestamp, f.call("chat.appendStream")
}

func (f *fakeSlack) StopStreamContext(_ context.Context, channelID, timestamp string, _ ...slack.MsgOption) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return channelID, timestamp, f.call("chat.stopStream")
}

func (f *fakeSlack) AddReactionContext(_ context.Context, name string, item slack.ItemRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("reactions.add"); err != nil {
		return err
	}
	f.reactions = append(f.reactions, fakeEdit{channelID: item.Channel, ts: item.Timestamp, text: name})
	return nil
}

func (f *fakeSlack) AddPinContext(_ context.Context, _ string, item slack.ItemRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("pins.add"); err != nil {
		return err
	}
	if slices.Contains(f.pins, item) {
		return slack.SlackErrorResponse{Err: "already_pinned"}
	}
	f.pins = append(f.pins, item)
	return nil
}

func (f *fakeSlack) pinned() []slack.ItemRef {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.pins)
}

func (f *fakeSlack) reactedTo(ts string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var names []string
	for _, r := range f.reactions {
		if r.ts == ts {
			names = append(names, r.text)
		}
	}
	return names
}

var namedSlackFile = regexp.MustCompile(`"slack_file":\{"id":"([^"]+)"`)

// Slack accepts a block naming a file nobody else can read, so the refusal lives here: it stands in for the person's broken image.
func (f *fakeSlack) checkPicturesShared(channelID string, values url.Values) error {
	for _, named := range namedSlackFile.FindAllStringSubmatch(values.Get("blocks")+values.Get("metadata"), -1) {
		if _, shared := f.shared[named[1]].Public[channelID]; !shared {
			return fmt.Errorf("message names file %s, which is not shared into %s, so its reader sees a broken image", named[1], channelID)
		}
	}
	return nil
}

func (f *fakeSlack) UpdateMessageContext(_ context.Context, channelID, timestamp string, options ...slack.MsgOption) (string, string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("chat.update"); err != nil {
		return "", "", "", err
	}
	values, err := sentForm(channelID, options...)
	if err != nil {
		return "", "", "", err
	}
	if err := f.checkPicturesShared(channelID, values); err != nil {
		return "", "", "", err
	}
	f.edits = append(f.edits, fakeEdit{channelID: channelID, ts: timestamp, text: values.Get("text"), blocks: values.Get("blocks"), metadata: values.Get("metadata"), attachments: values.Get("attachments"), unfurlLinks: values.Get("unfurl_links"), parse: values.Get("parse"), fileIDs: values.Get("file_ids")})
	var blocks slack.Blocks
	if values.Get("blocks") != "" {
		if err := json.Unmarshal([]byte(values.Get("blocks")), &blocks); err != nil {
			return "", "", "", err
		}
	}
	for i, m := range f.channels[channelID] {
		if m.Timestamp != timestamp {
			continue
		}
		f.channels[channelID][i].Text = values.Get("text")
		f.channels[channelID][i].Edited = &slack.Edited{Timestamp: fakeEditedAt}
		if values.Has("blocks") {
			f.channels[channelID][i].Blocks = blocks
		}
	}
	return channelID, timestamp, values.Get("text"), nil
}

func (f *fakeSlack) edited() []fakeEdit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeEdit(nil), f.edits...)
}

func (f *fakeSlack) DeleteMessageContext(_ context.Context, channelID, timestamp string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("chat.delete"); err != nil {
		return "", "", err
	}
	f.channels[channelID] = slices.DeleteFunc(f.channels[channelID], func(m slack.Message) bool { return m.Timestamp == timestamp })
	f.deletes = append(f.deletes, fakeEdit{channelID: channelID, ts: timestamp})
	return channelID, timestamp, nil
}

func (f *fakeSlack) deleted() []fakeEdit {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeEdit(nil), f.deletes...)
}

func (f *fakeSlack) RemoveReactionContext(_ context.Context, name string, item slack.ItemRef) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("reactions.remove"); err != nil {
		return err
	}
	f.reactions = slices.DeleteFunc(f.reactions, func(r fakeEdit) bool {
		return r.channelID == item.Channel && r.ts == item.Timestamp && r.text == name
	})
	return nil
}

func (f *fakeSlack) GetConversationRepliesContext(_ context.Context, params *slack.GetConversationRepliesParameters) ([]slack.Message, bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(methodReplies); err != nil {
		return nil, false, "", err
	}
	if err := f.call(repliesOf(params.ChannelID, params.Timestamp)); err != nil {
		return nil, false, "", err
	}
	if f.elsewhere[params.ChannelID+"/"+params.Timestamp] {
		return nil, false, "", slack.SlackErrorResponse{Err: "thread_not_found"}
	}
	f.oldest = append(f.oldest, params.Oldest)
	var out []slack.Message
	for _, m := range f.channels[params.ChannelID] {
		if !params.IncludeAllMetadata {
			m.Metadata = slack.SlackMetadata{}
		}
		if m.Timestamp == params.Timestamp {
			out = append([]slack.Message{m}, out...)
			continue
		}
		afterOldest := params.Oldest == "" || tsLess(params.Oldest, m.Timestamp) || params.Inclusive && params.Oldest == m.Timestamp
		beforeLatest := params.Latest == "" || tsLess(m.Timestamp, params.Latest) || params.Inclusive && params.Latest == m.Timestamp
		if m.ThreadTimestamp == params.Timestamp && afterOldest && beforeLatest {
			out = append(out, m)
		}
	}
	if params.Limit == 0 || len(out) <= params.Limit {
		return out, false, "", nil
	}
	start, _ := strconv.Atoi(params.Cursor)
	end := min(start+params.Limit, len(out))
	if end == len(out) {
		return out[start:end], false, "", nil
	}
	return out[start:end], true, strconv.Itoa(end), nil
}

func (f *fakeSlack) GetConversationHistoryContext(_ context.Context, params *slack.GetConversationHistoryParameters) (*slack.GetConversationHistoryResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call(methodHistory); err != nil {
		return nil, err
	}
	if err := f.call(historyOf(params.ChannelID)); err != nil {
		return nil, err
	}
	resp := &slack.GetConversationHistoryResponse{}
	msgs := f.channels[params.ChannelID]
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if !params.IncludeAllMetadata {
			m.Metadata = slack.SlackMetadata{}
		}
		top := m.ThreadTimestamp == "" || m.ThreadTimestamp == m.Timestamp
		afterOldest := params.Oldest == "" || tsLess(params.Oldest, m.Timestamp) || params.Inclusive && params.Oldest == m.Timestamp
		beforeLatest := params.Latest == "" || tsLess(m.Timestamp, params.Latest) || params.Inclusive && params.Latest == m.Timestamp
		if top && afterOldest && beforeLatest {
			m.LatestReply = cmp.Or(latestReply(msgs, m.Timestamp), m.LatestReply)
			resp.Messages = append(resp.Messages, m)
		}
		if params.Limit > 0 && len(resp.Messages) == params.Limit {
			break
		}
	}
	return resp, nil
}

func latestReply(msgs []slack.Message, parent string) string {
	latest := ""
	for _, m := range msgs {
		if m.ThreadTimestamp == parent && m.Timestamp != parent && (latest == "" || tsLess(latest, m.Timestamp)) {
			latest = m.Timestamp
		}
	}
	return latest
}

const fakeListPage = 2

func (f *fakeSlack) GetConversationsContext(_ context.Context, params *slack.GetConversationsParameters) ([]slack.Channel, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.list"); err != nil {
		return nil, "", err
	}
	if !params.ExcludeArchived || !slices.Equal(params.Types, []string{"public_channel", "private_channel"}) {
		return nil, "", fmt.Errorf("conversations.list params = %+v, want unarchived public and private channels", params)
	}
	start, _ := strconv.Atoi(params.Cursor)
	end := min(start+fakeListPage, len(f.listed))
	var out []slack.Channel
	for _, c := range f.listed[start:end] {
		if !c.IsArchived {
			out = append(out, c)
		}
	}
	if end == len(f.listed) {
		return out, "", nil
	}
	return out, strconv.Itoa(end), nil
}

func (f *fakeSlack) list(channels ...slack.Channel) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, channels...)
}

func (f *fakeSlack) GetUploadURLExternalContext(_ context.Context, params slack.GetUploadURLExternalParameters) (*slack.GetUploadURLExternalResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("files.getUploadURLExternal"); err != nil {
		return nil, err
	}
	id := fmt.Sprintf("F%d", len(f.uploads)+1)
	f.uploads[id] = nil
	return &slack.GetUploadURLExternalResponse{UploadURL: "https://files.slack.test/upload/" + id, FileID: id}, nil
}

func (f *fakeSlack) UploadToURL(_ context.Context, params slack.UploadToURLParameters) error {
	body, err := io.ReadAll(params.Reader)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("upload"); err != nil {
		return err
	}
	f.uploads[strings.TrimPrefix(params.UploadURL, "https://files.slack.test/upload/")] = body
	return nil
}

func (f *fakeSlack) ShareFilesContext(_ context.Context, share fileShare) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("files.completeUploadExternal"); err != nil {
		return err
	}
	f.complete = append(f.complete, share.files)
	if share.channelID == "" {
		return nil
	}
	f.clock++
	ts := fmt.Sprintf("%d.000000", f.clock)
	p := fakePost{channelID: share.channelID, threadTS: share.threadTS, text: share.text, username: share.username, iconURL: share.iconURL, ts: ts}
	if len(share.blocks) > 0 {
		p.blocks = string(mustJSON(share.blocks))
	}
	f.posts = append(f.posts, p)
	f.channels[share.channelID] = append(f.channels[share.channelID], slack.Message{Msg: slack.Msg{
		Timestamp: ts, ThreadTimestamp: p.threadTS, User: f.auth.UserID, BotID: f.auth.BotID, Username: p.username, Text: p.text,
	}})
	for _, file := range share.files {
		f.shared[file.ID] = slack.Share{Public: map[string][]slack.ShareFileInfo{share.channelID: {{Ts: ts, ThreadTs: share.threadTS}}}}
	}
	return nil
}

func (f *fakeSlack) GetFileInfoContext(_ context.Context, fileID string, _, _ int) (*slack.File, []slack.Comment, *slack.Paging, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("files.info"); err != nil {
		return nil, nil, nil, err
	}
	known := f.files[fileID]
	file := &slack.File{
		ID: fileID, Name: known.Name, Mimetype: known.Mimetype, Permalink: known.Permalink, Shares: f.shared[fileID],
		URLPrivateDownload: known.URLPrivateDownload, Size: known.Size,
	}
	if canvas, found := f.canvases[fileID]; found {
		file.Title, file.User = canvas.title, f.auth.UserID
	}
	if f.pending > 0 {
		f.pending--
		return file, nil, nil, nil
	}
	file.OriginalW = 640
	return file, nil, nil, nil
}

func (f *fakeSlack) serveFile(file slack.File, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[file.ID] = file
	f.downloads[file.URLPrivateDownload] = body
}

func (f *fakeSlack) GetFileContext(_ context.Context, downloadURL string, w io.Writer) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("files.download"); err != nil {
		return err
	}
	_, err := w.Write(f.downloads[downloadURL])
	return err
}

func (f *fakeSlack) CreateConversationContext(_ context.Context, params slack.CreateConversationParams) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.create"); err != nil {
		return nil, err
	}
	if slices.ContainsFunc(f.listed, func(c slack.Channel) bool { return c.Name == params.ChannelName }) {
		return nil, slack.SlackErrorResponse{Err: "name_taken"}
	}
	f.created = append(f.created, params.ChannelName)
	if params.IsPrivate {
		f.private = append(f.private, params.ChannelName)
	}
	ch := &slack.Channel{}
	ch.ID, ch.Name, ch.IsPrivate = fmt.Sprintf("CNEW%d", len(f.created)), params.ChannelName, params.IsPrivate
	f.listed = append(f.listed, *ch)
	return ch, nil
}

func (f *fakeSlack) ArchiveConversationContext(_ context.Context, channelID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.archive"); err != nil {
		return err
	}
	f.archived = append(f.archived, channelID)
	return nil
}

func (f *fakeSlack) InviteUsersToConversationContext(_ context.Context, channelID string, users ...string) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.invite"); err != nil {
		return nil, err
	}
	f.invites[channelID] = append(f.invites[channelID], users...)
	ch := &slack.Channel{}
	ch.ID = channelID
	return ch, nil
}

func (f *fakeSlack) SetTopicOfConversationContext(_ context.Context, channelID, topic string) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.setTopic"); err != nil {
		return nil, err
	}
	f.topics[channelID] = topic
	ch := &slack.Channel{}
	ch.ID = channelID
	return ch, nil
}

func (f *fakeSlack) TabCanvasContext(_ context.Context, channelID, title string, page slack.DocumentContent) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("canvases.create"); err != nil {
		return "", err
	}
	id := fmt.Sprintf("FCANVAS%d", len(f.canvases)+1)
	f.canvases[id] = fakeCanvas{channelID, title, page.Markdown}
	return id, nil
}

func (f *fakeSlack) ChannelCanvasIDsContext(_ context.Context, channelID string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.info"); err != nil {
		return nil, err
	}
	ids := []string{}
	for id, canvas := range f.canvases {
		if canvas.tab == channelID {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids, nil
}

func (f *fakeSlack) SetPurposeOfConversationContext(_ context.Context, channelID, purpose string) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.setPurpose"); err != nil {
		return nil, err
	}
	f.purposes[channelID] = purpose
	ch := &slack.Channel{}
	ch.ID = channelID
	return ch, nil
}

func (f *fakeSlack) channelPurposes() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.purposes)
}

func (f *fakeSlack) RenameConversationContext(_ context.Context, channelID, channelName string) (*slack.Channel, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("conversations.rename"); err != nil {
		return nil, err
	}
	f.renamed[channelID] = channelName
	ch := &slack.Channel{}
	ch.ID, ch.Name = channelID, channelName
	return ch, nil
}

func (f *fakeSlack) EditCanvasContext(_ context.Context, params slack.EditCanvasParams) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("canvases.edit"); err != nil {
		return err
	}
	canvas, found := f.canvases[params.CanvasID]
	if !found {
		return slack.SlackErrorResponse{Err: "canvas_not_found"}
	}
	canvas.page = params.Changes[0].DocumentContent.Markdown
	f.canvases[params.CanvasID] = canvas
	return nil
}

func (f *fakeSlack) DeleteCanvasContext(_ context.Context, canvasID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("canvases.delete"); err != nil {
		return err
	}
	delete(f.canvases, canvasID)
	f.gone = append(f.gone, canvasID)
	return nil
}

func (f *fakeSlack) renames() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.renamed)
}

func (f *fakeSlack) deletedCanvases() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.gone)
}

func (f *fakeSlack) canvasPages() map[string]fakeCanvas {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.canvases)
}

func (f *fakeSlack) channelChanges() ([]string, []string, map[string][]string, map[string]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.created), slices.Clone(f.archived), maps.Clone(f.invites), maps.Clone(f.topics)
}

func (f *fakeSlack) createdPrivate() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.private)
}

func (f *fakeSlack) completed() [][]slack.FileSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]slack.FileSummary(nil), f.complete...)
}

type directed struct {
	subjectID string
	agentID   string
	origin    string
	text      string
	eventSeq  int64
}

type fakePlane struct {
	st         *store.Store
	events     []event.Event
	directives []directed
	appendErr  error
	directErr  error
	now        func() time.Time
}

func (f *fakePlane) DB() *sql.DB { return f.st.DB() }

func (f *fakePlane) Append(ctx context.Context, e *event.Event) (int64, error) {
	if f.appendErr != nil {
		return 0, f.appendErr
	}
	seq, err := f.st.AppendEvent(ctx, e)
	if err != nil {
		return 0, err
	}
	f.events = append(f.events, *e)
	return seq, nil
}

func (f *fakePlane) Direct(ctx context.Context, subjectID, agentID, origin, text string) (agent.Directive, error) {
	return f.direct(ctx, subjectID, agentID, origin, text, sql.NullInt64{})
}

func (f *fakePlane) DirectEvent(ctx context.Context, subjectID, origin, text string, eventSeq int64) (agent.Directive, error) {
	return f.direct(ctx, subjectID, agent.TopLevel, origin, text, sql.NullInt64{Int64: eventSeq, Valid: true})
}

func (f *fakePlane) direct(ctx context.Context, subjectID, agentID, origin, text string, eventSeq sql.NullInt64) (agent.Directive, error) {
	if f.directErr != nil {
		return agent.Directive{}, f.directErr
	}
	d, _, err := f.st.EnqueueDirective(ctx, subjectID, agentID, origin, text, eventSeq, f.now())
	if err != nil {
		return agent.Directive{}, err
	}
	f.directives = append(f.directives, directed{subjectID: subjectID, agentID: agentID, origin: origin, text: text, eventSeq: eventSeq.Int64})
	return d, nil
}

const (
	testSubject = "0123456789abcdef0123456789abcdef"
	testSession = "sess-1"
	testUser    = "U0OWNER01"
	testChannel = "C1"
	testThread  = "1800000000.000100"
)

var testPID = os.Getpid()

type fixture struct {
	t         *testing.T
	ctx       context.Context
	slack     *fakeSlack
	plane     *fakePlane
	poller    *poller
	app       *app
	cache     *readCache
	orca      *fakeOrca
	responses *fakeResponses
	now       time.Time
	alive     map[int]bool
	id        identity
	user      *fakeUserToken
	jev       *fakeJev
}

type fakeJev struct {
	mu     sync.Mutex
	states []addressState
	pYes   func(addressState) float64
	err    error
}

func (j *fakeJev) decide(_ context.Context, state any, _ map[string]spawnllm.Question, _ spawnllm.DecideOpts) (spawnllm.Decision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	asked, ok := state.(addressState)
	if !ok {
		return spawnllm.Decision{}, fmt.Errorf("fake Jev got a %T state, want addressState", state)
	}
	j.states = append(j.states, asked)
	if j.err != nil {
		return spawnllm.Decision{}, j.err
	}
	return spawnllm.Decision{Answers: map[string]spawnllm.Answer{"to_agents": spawnllm.BinaryAnswer{PYes: j.pYes(asked)}}}, nil
}

func (j *fakeJev) asked() []addressState {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.Clone(j.states)
}

func answersLikeJev(s addressState) float64 {
	toAgents := strings.Contains(s.Message, "@bot") || s.Where == whereThread && !strings.Contains(s.Message, "@") &&
		slices.ContainsFunc(s.Around, func(l spoken) bool { return l.From == ownAgents })
	if toAgents {
		return 0.95
	}
	return 0.05
}

func agentAvatar(_ context.Context, id identity) (string, error) {
	return id.Image512 + "?agent" + avatarStyle, nil
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "state.db"), storeSchema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := &fixture{
		t: t, ctx: ctx, slack: newFakeSlack(), plane: &fakePlane{st: st},
		now: time.Unix(1_800_000_100, 0), alive: map[int]bool{testPID: true},
		orca: newFakeOrca(), responses: &fakeResponses{}, jev: &fakeJev{pYes: answersLikeJev},
	}
	f.slack.users[testUser] = &slack.User{ID: testUser, RealName: "Alex Morgan", Profile: slack.UserProfile{
		FirstName: "Alex", Email: "alex@example.com", Image512: "https://avatars/alex.png", DisplayName: "alex",
	}}
	f.slack.users["UOTHER"] = &slack.User{ID: "UOTHER", Profile: slack.UserProfile{DisplayName: "teammate"}}
	f.cache = openTestCache(t)
	f.cache.now = func() time.Time { return f.now }
	f.app = newApp(func(string) slackAPI { return f.slack }, func(pid int) bool { return f.alive[pid] }, f.cache, openTestOwed(t), openTestHolds(t), openTestFeeds(t), openTestDMThreads(t), openTestReplay(t), nil)
	f.app.cards.path = filepath.Join(t.TempDir(), "live-cards.db")
	if err := f.app.cards.load(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.app.cards.close() })
	f.app.now = func() time.Time { return f.now }
	f.app.avatar = agentAvatar
	f.user = newFakeUserToken(t)
	f.app.user = f.user.session()
	f.poller = f.app.poller
	f.poller.plane = f.plane
	f.poller.decide = f.jev.decide
	f.poller.now = func() time.Time { return f.now }
	f.plane.now = func() time.Time { return f.now }
	f.poller.log.SetOutput(testWriter{t})
	sh := f.app.shortcuts
	sh.plane = f.plane
	sh.avatar = agentAvatar
	sh.spawn = func(fn func(context.Context)) { fn(f.ctx) }
	sh.orca = f.orca.run
	sh.http = &http.Client{Transport: f.responses}
	sh.now = func() time.Time { return f.now }
	sh.readyWait = 200 * time.Millisecond
	sh.readyPoll = 10 * time.Millisecond
	sh.createTimeout = 50 * time.Millisecond
	sh.settleWait = 200 * time.Millisecond
	sh.settlePoll = time.Millisecond
	sh.log.SetOutput(testWriter{t})
	if _, err := store.NewSubjectStore(st.DB()).Create(ctx, testSubject, "", testSession, scopeName, testPID, statusOpen); err != nil {
		t.Fatal(err)
	}
	f.id, err = resolveIdentity(ctx, f.slack, "xoxb-test", "alex@example.com", time.Unix(f.slack.clock, 0))
	if err != nil {
		t.Fatal(err)
	}
	f.id.SocketURL, f.id.RepoRoot, f.id.OrcaPath = "wss://socket.example/live", testRepo, "/usr/local/bin/orca"
	f.id.AvatarURL, _ = agentAvatar(ctx, f.id)
	if err := saveIdentity(ctx, st.DB(), f.id); err != nil {
		t.Fatal(err)
	}
	f.poller.reconcileAll()
	return f
}

func openTestOwed(t *testing.T) *owedReplies {
	t.Helper()
	o, err := openOwedReplies(context.Background(), filepath.Join(t.TempDir(), "owed-replies.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = o.Close() })
	return o
}

func openTestTransport(t *testing.T) *transport {
	t.Helper()
	tr, err := openTransport(context.Background(), filepath.Join(t.TempDir(), "transport.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Close() })
	return tr
}

func openTestHolds(t *testing.T) *deliveryHolds {
	t.Helper()
	return reopenTestHolds(t, filepath.Join(t.TempDir(), "delivery-holds.db"))
}

func reopenTestHolds(t *testing.T, path string) *deliveryHolds {
	t.Helper()
	h, err := openDeliveryHolds(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = h.Close() })
	return h
}

func openTestFeeds(t *testing.T) *feedStore {
	t.Helper()
	f, err := openFeeds(context.Background(), filepath.Join(t.TempDir(), "feeds.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func openTestDMThreads(t *testing.T) *dmThreads {
	t.Helper()
	d, err := openDMThreads(context.Background(), filepath.Join(t.TempDir(), "dm-threads.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func openTestReplay(t *testing.T) *replayCursor {
	t.Helper()
	r, err := loadReplayCursor(filepath.Join(t.TempDir(), "nudge-seq"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func openTestCache(t *testing.T) *readCache {
	t.Helper()
	c, err := openReadCache(context.Background(), filepath.Join(t.TempDir(), "read-cache.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	c.log.SetOutput(testWriter{t})
	return c
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(string(p))
	return len(p), nil
}

func (f *fixture) db() *sql.DB { return f.plane.st.DB() }

func (f *fixture) watch(owner, oldest string) int64 {
	f.t.Helper()
	id, _, err := insertWatch(f.ctx, f.db(), testSubject, owner, kindThread, testChannel, testThread, oldest, f.now)
	if err != nil {
		f.t.Fatal(err)
	}
	f.nudgeThread()
	return id
}

func (f *fixture) nudgeThread() {
	f.poller.nudged(messageNudge{Channel: testChannel, TS: formatTS(f.now), ThreadTS: testThread})
}

func (f *fixture) tick() time.Time {
	f.t.Helper()
	next, err := f.poller.tick(f.ctx)
	if err != nil {
		f.t.Fatalf("tick: %v", err)
	}
	return next
}

func (f *fixture) cursor() cursorRow {
	f.t.Helper()
	c, err := loadCursor(f.ctx, f.db(), cursorKey{testChannel, testThread})
	if err != nil {
		f.t.Fatal(err)
	}
	return c
}

func (f *fixture) watchStatus(id int64) string {
	f.t.Helper()
	var status string
	if err := f.db().QueryRowContext(f.ctx, `SELECT status FROM watches WHERE id = ?`, id).Scan(&status); err != nil {
		f.t.Fatal(err)
	}
	return status
}

func reply(ts, text string) slack.Message {
	return slack.Message{Msg: slack.Msg{Timestamp: ts, ThreadTimestamp: testThread, User: "UOTHER", Text: text}}
}

func storeSubjects(f *fixture) subject.Store { return store.NewSubjectStore(f.db()) }

func subjectFor(t *testing.T, f *fixture) subject.Subject {
	t.Helper()
	sub, err := storeSubjects(f).Get(f.ctx, testSubject)
	if err != nil {
		t.Fatal(err)
	}
	return sub
}

func registerAgent(t *testing.T, f *fixture) {
	t.Helper()
	if _, err := f.plane.st.RegisterAgent(f.ctx, agent.Info{
		SubjectID: testSubject, AgentID: "agent-1", AgentType: waiterAgentType, SessionID: testSession,
		Status: agent.StatusRunning, StartedAt: f.now,
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeSlack) sent() []fakePost {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakePost(nil), f.posts...)
}

const storedUserToken = "xoxp-stored"

type fakeUserToken struct {
	mu      sync.Mutex
	path    string
	slacks  map[string]*fakeSlack
	grants  []url.Values
	answer  oauthAccess
	err     error
	consent http.Handler
}

func newFakeUserToken(t *testing.T) *fakeUserToken {
	return &fakeUserToken{path: filepath.Join(t.TempDir(), "user-token.json"), slacks: map[string]*fakeSlack{}}
}

func (f *fakeUserToken) session() *userSession {
	return &userSession{path: f.path, consentPath: filepath.Join(filepath.Dir(f.path), "user-consent.json"), oauth: f.oauth, api: f.api, listen: f.listen}
}

func (f *fakeUserToken) oauth(_ context.Context, form url.Values) (oauthAccess, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.grants = append(f.grants, form)
	return f.answer, f.err
}

func (f *fakeUserToken) api(token string) slackAPI {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.slacks[token]
}

func (f *fakeUserToken) listen(_ context.Context, h http.Handler) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.consent = h
	return nil
}

func (f *fakeUserToken) grant(token, userID string) *fakeSlack {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := newFakeSlack()
	s.auth = slack.AuthTestResponse{URL: "https://acme.slack.com/", TeamID: "T1", UserID: userID}
	f.slacks[token] = s
	return s
}

func (f *fakeUserToken) as(userID string) *fakeSlack {
	f.store(userToken{UserID: testUser, TeamID: "T1", AccessToken: storedUserToken})
	return f.grant(storedUserToken, userID)
}

func (f *fakeUserToken) store(tok userToken) {
	if err := os.WriteFile(f.path, mustJSON(tok), 0o600); err != nil {
		panic(err)
	}
}

func (f *fakeUserToken) stored() (userToken, bool) {
	raw, err := os.ReadFile(f.path)
	if errors.Is(err, os.ErrNotExist) {
		return userToken{}, false
	}
	var tok userToken
	if err == nil {
		err = json.Unmarshal(raw, &tok)
	}
	if err != nil {
		panic(err)
	}
	return tok, true
}

func (f *fakeUserToken) sentGrants() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.grants)
}

func (f *fakeSlack) sentTo(channelID string) []fakePost {
	return slices.DeleteFunc(f.sent(), func(p fakePost) bool { return p.channelID != channelID })
}

func (f *fakeSlack) joinedChannels() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.joined...)
}

func (f *fakeSlack) setUser(u *slack.User) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[u.ID] = u
}

func (f *fakeSlack) setDM(channelID string, users ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dms[channelID] = users
}

func (f *fakeSlack) searches() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.searched)
}

func (f *fakeSlack) SearchMessagesContext(_ context.Context, query string, params slack.SearchParameters) (*slack.SearchMessages, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.call("search.messages"); err != nil {
		return nil, err
	}
	f.searched = append(f.searched, query)
	return &slack.SearchMessages{Matches: f.matches[:min(len(f.matches), params.Count)], Total: len(f.matches)}, nil
}
