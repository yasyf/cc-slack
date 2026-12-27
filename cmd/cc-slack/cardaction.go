package main

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"

	"github.com/yasyf/cc-interact/event"
)

const (
	cardActionEventType = "cc_slack_action"
	eventAction         = "slack.action"
)

var (
	permissionCard = regexp.MustCompile(`^slack:([A-Z0-9]+):(\d+\.\d+)?:[0-9a-f]{12}$`)
	headerEmoji    = regexp.MustCompile(`^:[a-z0-9_+-]+:\s*`)
)

type cardActionPush struct {
	User      string `json:"user"`
	Channel   string `json:"channel"`
	MessageTS string `json:"message_ts"`
	ThreadTS  string `json:"thread_ts"`
	ActionID  string `json:"action_id"`
	Value     string `json:"value"`
	ActionTS  string `json:"action_ts"`
	Seq       string `json:"seq"`
	Typed     bool   `json:"-"`
}

// cardPress says how his answer reached a card: the Slack action or message it came from, and whether he pressed the button, typed its number in the thread, wrote in the card's thread, or answered another card it copies.
type cardPress struct {
	ActionTS string
	Source   string
}

func (a cardActionPush) press() cardPress {
	if a.Typed {
		return cardPress{a.ActionTS, "typed its number in the thread"}
	}
	return cardPress{a.ActionTS, "pressed the button"}
}

type actionPayload struct {
	Type        string   `json:"type"`
	WatchID     int64    `json:"watch_id"`
	ChannelID   string   `json:"channel_id"`
	ThreadTS    string   `json:"thread_ts"`
	TS          string   `json:"ts"`
	ActionTS    string   `json:"action_ts"`
	Label       string   `json:"label"`
	ID          string   `json:"id,omitempty"`
	Waits       bool     `json:"waits,omitempty"`
	Other       bool     `json:"other,omitempty"`
	Question    string   `json:"question,omitempty"`
	Options     []string `json:"options,omitempty"`
	Via         string   `json:"via,omitempty"`
	Capture     string   `json:"capture,omitempty"`
	NotesLabel  string   `json:"notes_label,omitempty"`
	PosterEnded bool     `json:"poster_ended,omitempty"`
	Undo        bool     `json:"undo,omitempty"`
	Recorded    bool     `json:"recorded,omitempty"`
	Asks        bool     `json:"asks,omitempty"`
	Permalink   string   `json:"permalink"`
}

type askTap struct {
	Fold     bool     `json:"-"`
	ID       string   `json:"id"`
	Label    string   `json:"label"`
	Expires  int64    `json:"exp,omitempty"`
	Question string   `json:"q,omitempty"`
	Options  []string `json:"o,omitempty"`
	Waits    bool     `json:"-"`
	Explain  bool     `json:"-"`
	Other    bool     `json:"-"`
	Row      bool     `json:"-"`
	Undo     bool     `json:"-"`
}

type tapQueue struct {
	mu   sync.Mutex
	last map[string]chan struct{}
	busy sync.WaitGroup
}

type tapTurnKey struct{}

func (q *tapQueue) run(ctx context.Context, card string, tap func(context.Context)) {
	q.mu.Lock()
	before, done := q.last[card], make(chan struct{})
	q.last[card] = done
	q.mu.Unlock()
	q.busy.Go(func() {
		tap(context.WithValue(ctx, tapTurnKey{}, before))
		if before != nil {
			<-before
		}
		q.mu.Lock()
		if q.last[card] == done {
			delete(q.last, card)
		}
		q.mu.Unlock()
		close(done)
	})
}

func inTurn(ctx context.Context) {
	if before, _ := ctx.Value(tapTurnKey{}).(chan struct{}); before != nil {
		<-before
	}
}

type cardRef struct {
	channel, thread, ts string
}

type waitsAnswer struct {
	card        cardRef
	tap         askTap
	other       bool
	at          time.Time
	actionTS    string
	source      string
	where       string
	via         string
	viaName     string
	surface     string
	skipSession string
	dedup       string
	undo        string
	press       cardPress
	records     bool
	drawn       bool
	settled     bool
	withdrawn   bool
	quotes      bool
}

var (
	errNoStatusSession = errors.New("no session on " + hostName() + " posted that message")
	errCardMoved       = errors.New("the card was redrawn with another question after this answer was drawn")
	errUndoClosed      = errors.New("the ten minutes to undo this answer had passed")
	errNoAnswers       = errors.New("its message offers no answers")
)

func hostName() string {
	name, _ := os.Hostname()
	return name
}

type cardAnswerResult struct {
	Answered  bool      `json:"answered"`
	Already   bool      `json:"already_answered,omitempty"`
	Label     string    `json:"label"`
	Other     bool      `json:"other,omitempty"`
	At        time.Time `json:"at"`
	UndoUntil time.Time `json:"undo_until,omitzero"`
}

func (k askTap) expired(now time.Time) bool {
	return k.Expires != 0 && !now.Before(time.Unix(k.Expires, 0))
}

func (a cardActionPush) tap() (askTap, bool) {
	switch {
	case a.ActionID == cardAckAction:
		return askTap{Label: cardAckLabel}, true
	case a.ActionID == cardPauseAction:
		return askTap{Label: cardPauseLabel}, true
	case a.ActionID == cardFoldAction:
		return askTap{Label: cardExplainLabel, Fold: true}, true
	case strings.HasPrefix(a.ActionID, cardUndoAction):
		return askTap{ID: strings.TrimPrefix(a.ActionID, cardUndoAction), Label: cardUndoLabel, Undo: true}, true
	case strings.HasPrefix(a.ActionID, cardOptionAction) && a.Value != "":
		return askTap{Label: a.Value}, true
	case strings.HasPrefix(a.ActionID, cardAskAction):
		k, ok := decodeTap(a.Value, strings.TrimPrefix(a.ActionID, cardAskAction))
		return k, ok && k.Label != ""
	case strings.HasPrefix(a.ActionID, cardWaitAction):
		_, waits, _ := strings.Cut(strings.TrimPrefix(a.ActionID, cardWaitAction), ":")
		k, ok := decodeTap(a.Value, waits)
		k.Waits = true
		return k, ok && k.Label != ""
	case strings.HasPrefix(a.ActionID, cardRowAction):
		_, row, _ := strings.Cut(strings.TrimPrefix(a.ActionID, cardRowAction), ":")
		k, ok := decodeTap(a.Value, row)
		k.Row = true
		return k, ok && k.Label != ""
	case strings.HasPrefix(a.ActionID, cardWroteAction):
		k, ok := decodeTap(a.Value, strings.TrimPrefix(a.ActionID, cardWroteAction))
		k.Label, k.Waits, k.Other = strings.TrimSpace(k.Label), true, true
		return k, ok && k.Label != ""
	case strings.HasPrefix(a.ActionID, cardExplainAction):
		k, ok := decodeTap(a.Value, strings.TrimPrefix(a.ActionID, cardExplainAction))
		k.Waits, k.Explain = true, true
		return k, ok && k.Label == cardExplainLabel
	}
	return askTap{}, false
}

func decodeTap(value, id string) (askTap, bool) {
	var k askTap
	if err := json.Unmarshal([]byte(value), &k); err != nil || k.ID != id {
		return askTap{}, false
	}
	return k, true
}

func (a cardActionPush) ref() cardRef { return cardRef{a.Channel, a.ThreadTS, a.MessageTS} }

func (a cardActionPush) check(id identity) error {
	if a.User != id.UserID || a.Channel != id.DMChannelID {
		return fmt.Errorf("tap by %s in %s is not %s's own DM", a.User, a.Channel, id.UserID)
	}
	for _, ts := range []string{a.MessageTS, a.ThreadTS, a.ActionTS} {
		if !slackTSPattern.MatchString(ts) {
			return fmt.Errorf("tap ts %q is not a Slack ts", ts)
		}
	}
	return nil
}

func slackTime(ts string) time.Time {
	secs, _, _ := strings.Cut(ts, ".")
	n, err := strconv.ParseInt(secs, 10, 64)
	if err != nil {
		panic(fmt.Sprintf("slack ts %q passed validation but has no seconds: %v", ts, err))
	}
	return time.Unix(n, 0)
}

func captureLine(id identity, k askTap, at time.Time, where string) string {
	return fmt.Sprintf("%s answered %q with %q at %s on %s", id.name(), k.Question, k.Label, at.UTC().Format(time.RFC3339), where)
}

func cardSource(id identity, how, posted, permalink string) string {
	return fmt.Sprintf("%s from %s, your operator, on your status card posted %s (%s)", how, id.name(), posted, permalink)
}

func tapLine(who string, k askTap, capture string, recorded bool) string {
	if k.Explain {
		return fmt.Sprintf("%s: they asked you to explain the waiting ask %q more. Reply with `cc-present reply --block %q --body <answer>` when the card is on a cc-present board, "+
			"otherwise with slack_dm_status text and about %q; either way the reply lands in the card's own thread, so it calls the card this card and never links it, "+
			"since a link there draws the card again under the reply. "+
			"Say the question in plain words and what each answer would do. The lane that asked stays stopped until they tap an answer.",
			who, k.ID, k.ID, k.ID)
	}
	if k.Waits && recorded {
		return fmt.Sprintf("%s: they answered the waiting ask %q with %q. Your card command already posted this answer as the one record the lane that asked reads: "+
			"post no record or capture of it.", who, k.ID, k.Label)
	}
	if k.Waits {
		record := "record the capture in cc-notes"
		if label := slackLabel(k); label != "" {
			record += " with the label " + label
		}
		return fmt.Sprintf("%s: they answered the waiting ask %q with %q. The lane that asked is stopped on this answer: hand it to that lane now, "+
			"and %s: %s", who, k.ID, k.Label, record, capture)
	}
	if k.ID != "" {
		return fmt.Sprintf("%s: they answered your ask %q with %q. Act on it as operator steering; a later card may have superseded it.",
			who, k.ID, k.Label)
	}
	switch label := k.Label; label {
	case cardAckLabel:
		return who + ": Ack. They have seen the card; no action is needed."
	case cardPauseLabel:
		return who + ": Pause. Start no new lanes, applies, deploys, or PRs; let in-flight work settle, then post a needs_you status card " +
			"naming what is paused and what resuming would start."
	}
	return fmt.Sprintf("%s: they chose %q. Act on it as operator steering; nothing waits on this tap, and a later card may have superseded it.",
		who, k.Label)
}

func slackLabel(k askTap) string {
	place := permissionCard.FindStringSubmatch(k.ID)
	if place == nil || k.Other {
		return ""
	}
	prefix := map[string]string{"Yes": "slack-grant:", "No": "slack-revoke:"}[k.Label]
	switch {
	case prefix == "":
		return ""
	case place[2] == "":
		return prefix + place[1]
	}
	return prefix + place[1] + "/" + place[2]
}

func (p *poller) dmWatches(ctx context.Context, db *sql.DB, channelID, threadTS string) ([]watch, error) {
	bound, err := p.threads.bound(ctx, channelID, []string{threadTS})
	if err != nil {
		return nil, err
	}
	return dmSubscriptions(ctx, db, channelID, bound[threadTS])
}

func (p *poller) cardListeners(ctx context.Context, db *sql.DB, id identity, channelID, threadTS string) ([]watch, error) {
	watches, err := p.dmWatches(ctx, db, channelID, threadTS)
	if err != nil || len(watches) > 0 {
		return watches, err
	}
	w, held, err := dmHolderWatch(ctx, db, id.dm(), channelID)
	if err != nil || !held {
		return nil, err
	}
	return []watch{w}, nil
}

func (p *poller) threadPosters(ctx context.Context, channelID, threadTS string) ([]watch, error) {
	bound, err := p.threads.bound(ctx, channelID, []string{threadTS})
	if err != nil {
		return nil, err
	}
	posters := make([]watch, 0, len(bound[threadTS]))
	for _, subjectID := range bound[threadTS] {
		posters = append(posters, watch{SubjectID: subjectID, Kind: kindDM, ChannelID: channelID, ThreadTS: threadTS})
	}
	return posters, nil
}

func tapHow(k askTap) string {
	if k.Other {
		return "Slack answer written in"
	}
	return "Slack tap"
}

func (p *poller) tapWaits(ctx context.Context, id identity, a cardActionPush, k askTap, at time.Time, who, permalink string) error {
	if pr, ok := p.cards.prCard(a.Channel, a.ThreadTS, k.ID); ok && !k.Other && len(id.Config.PRLinks.CardCommand) > 0 {
		return p.tapPRCard(ctx, id, a, k, pr, at)
	}
	if err := p.cards.stillAsks(a.Channel, a.ThreadTS, k.ID, k.Question); err != nil {
		return err
	}
	undo := ""
	if p.undoable(id, a.ref(), k) {
		undo = tapKey(a)
	}
	res, err := p.answerWaits(ctx, id, waitsAnswer{
		card: a.ref(), tap: k, other: k.Other, at: at, actionTS: a.ActionTS, source: who, where: "Slack card " + permalink,
		dedup: tapKey(a), undo: undo, press: a.press(), records: true,
	})
	if err == nil && res.Answered && !k.Other {
		if !p.answerCopies(ctx, id, a.ref(), k.Label, false, at, undo) {
			p.recordPRTap(ctx, id, a.ref(), k.ID, k.Label, a.press())
		}
	}
	return err
}

func (p *poller) recordPRTap(ctx context.Context, id identity, card cardRef, waits, label string, press cardPress) {
	pr, ok := p.cards.waitingPR(card.channel, card.thread, waits)
	if !ok || len(id.Config.PRLinks.CardCommand) == 0 {
		return
	}
	inTurn(ctx)
	if _, err := runCardCommand(ctx, id.Config.PRLinks.CardCommand, map[string]any{"answer": newPRAnswer(pr, waits, label, press, p.cards.heads(card))}); err != nil {
		p.log.Printf("waiting card %s: %q stays with the sessions alone, since the card command did not take it: %v", waits, label, err)
	}
}

type prAnswer struct {
	ActionTS string            `json:"action_ts"`
	Heads    map[string]string `json:"heads"`
	Label    string            `json:"label"`
	Number   int               `json:"number"`
	Repo     string            `json:"repo"`
	Source   string            `json:"source"`
	Waits    string            `json:"waits"`
}

func newPRAnswer(pr refID, waits, label string, press cardPress, heads map[string]string) prAnswer {
	return prAnswer{Repo: pr.Owner + "/" + pr.Repo, Number: pr.Number, Waits: waits, Label: label, ActionTS: press.ActionTS, Source: press.Source, Heads: heads}
}

type owedTap struct {
	Card        string          `json:"card"`
	Row         bool            `json:"row,omitempty"`
	Answer      prAnswer        `json:"answer"`
	Question    *questionAnswer `json:"question,omitempty"`
	Line        string          `json:"line,omitempty"`
	Via         string          `json:"via,omitempty"`
	Surface     string          `json:"surface,omitempty"`
	SkipSession string          `json:"skip_session,omitempty"`
	Due         time.Time       `json:"due"`
}

type questionAnswer struct {
	ActionTS  string    `json:"action_ts"`
	Label     string    `json:"label"`
	Other     bool      `json:"other"`
	Source    string    `json:"source"`
	UndoUntil time.Time `json:"undo_until,omitzero"`
	Undone    bool      `json:"undone"`
	URL       string    `json:"url"`
	Waits     string    `json:"waits"`
}

type tapRecord int

const (
	tapUnrecorded tapRecord = iota
	tapRecording
	tapRecorded
	tapRefused
	tapUndone
	tapAsking
)

func (p *poller) applyPRTap(ctx context.Context, id identity, card cardRef, tap owedTap) bool {
	inTurn(ctx)
	_, err := runCardCommand(ctx, id.Config.PRLinks.CardCommand, map[string]any{"answer": tap.Answer})
	switch {
	case err == nil:
		p.cards.oweTap(card.channel, card.thread, tap.Answer.Waits, nil)
		return true
	case errors.Is(err, errCardCommandUnfinished):
		tap.Due = p.now().Add(prCardPatience)
		p.cards.oweTap(card.channel, card.thread, tap.Answer.Waits, &tap)
		p.wake()
		p.log.Printf("PR card %s: %q not applied yet, applied again at %s: %v", tap.Answer.Waits, tap.Answer.Label, tap.Due.Format(time.RFC3339), err)
		return true
	}
	p.log.Printf("PR card %s: %q not applied: %v", tap.Answer.Waits, tap.Answer.Label, err)
	p.reopenPRCard(ctx, id, card, tap.Answer.Waits, tap.Answer.Label, tap.Row)
	return false
}

func (p *poller) reopenPRCard(ctx context.Context, id identity, card cardRef, waits, label string, row bool) {
	p.cards.release(card.channel, card.thread, waits)
	if row || p.cards.markReply(card.channel, card.thread, card.ts, func(m *liveMessage) { m.Tapped = "" }) {
		if _, err := p.cards.redraw(ctx, p.newAPI(id.Token), card.channel, card.thread, card.ts, p.now()); err != nil {
			p.log.Printf("PR card %s: the card still shows %q: %v", waits, label, err)
		}
	}
	if pr, ok := p.cards.prCard(card.channel, card.thread, waits); ok && !row {
		p.recard(ctx, id, card, pr)
	}
}

func (p *poller) retryTaps(ctx context.Context, id identity) time.Time {
	due, next := p.cards.owedTaps(p.now(), 2*prCardPatience)
	for _, owed := range due {
		p.taps.run(context.WithoutCancel(ctx), owed.card.channel+"/"+owed.card.ts, func(ctx context.Context) {
			if owed.tap.Question == nil {
				p.applyPRTap(ctx, id, owed.card, owed.tap)
				return
			}
			if rec := p.applyQuestionTap(ctx, id, owed.card, owed.tap); rec == tapUnrecorded || rec == tapRecorded {
				p.tellOwed(ctx, id, owed.card, owed.tap, rec)
			}
		})
	}
	return next
}

func (p *poller) tellOwed(ctx context.Context, id identity, card cardRef, tap owedTap, rec tapRecord) {
	q := *tap.Question
	_, m, _ := p.cards.waitingAt(card.channel, card.thread, card.ts)
	tapped := cardActionPush{Channel: card.channel, ThreadTS: card.thread, MessageTS: card.ts, ActionTS: q.ActionTS}
	k := askTap{ID: q.Waits, Label: q.Label, Other: q.Other, Question: m.Card.Title, Options: m.Card.answers(), Waits: true}
	permalink := id.permalink(card.channel, card.ts, card.thread)
	w := waitsAnswer{
		card: card, tap: k, other: q.Other, at: slackTime(q.ActionTS), actionTS: q.ActionTS,
		source: cardSource(id, tapHow(k), slackTime(card.ts).In(pacific).Format(cardTimeLayout), permalink), where: "Slack card " + permalink,
		via: tap.Via, surface: tap.Surface, skipSession: tap.SkipSession, dedup: tapKey(tapped), press: cardPress{q.ActionTS, q.Source},
	}
	if tap.Via != "" {
		kind, surface, name := answeredFrom(tap.Surface, tap.Via)
		w.source = fmt.Sprintf("%s from %s, your operator, on %s for your status card posted %s (%s)", kind, id.name(), tap.Via, m.At.In(pacific).Format(cardTimeLayout), permalink)
		w.where = surface + " " + tap.Via + ", which answers Slack card " + permalink
		w.viaName = name
	}
	err := p.tellWaits(ctx, id, w, rec, w.answeredLine(p.now()))
	if errors.Is(err, errNoStatusSession) {
		err = p.handOn(ctx, id, tapped, k, w.at)
	}
	if err != nil {
		p.log.Printf("waiting card %s: %q is with no session: %v", q.Waits, q.Label, err)
	}
}

func (p *poller) recordQuestionTap(ctx context.Context, id identity, card cardRef, k askTap, undone bool, press cardPress) (tapRecord, error) {
	if !p.recordsQuestions(id, card, k.ID) {
		return tapUnrecorded, nil
	}
	return p.runQuestionTap(ctx, id, newQuestionAnswer(id, card, k, undone, press))
}

func (p *poller) recordsQuestions(id identity, card cardRef, askID string) bool {
	_, pr := p.cards.waitingPR(card.channel, card.thread, askID)
	return !pr && len(id.Config.PRLinks.CardCommand) > 0
}

func newQuestionAnswer(id identity, card cardRef, k askTap, undone bool, press cardPress) questionAnswer {
	return questionAnswer{
		Waits: k.ID, Label: k.Label, Other: k.Other, Undone: undone, URL: id.permalink(card.channel, card.ts, card.thread),
		ActionTS: press.ActionTS, Source: press.Source,
	}
}

func (p *poller) runQuestionTap(ctx context.Context, id identity, answer questionAnswer) (tapRecord, error) {
	inTurn(ctx)
	out, err := runCardCommand(ctx, id.Config.PRLinks.CardCommand, map[string]any{"answer": answer})
	if errors.Is(err, errCardCommandMissing) {
		return tapUnrecorded, err
	}
	if errors.Is(err, errCardCommandUnfinished) {
		return tapRecording, err
	}
	if err != nil {
		return tapRefused, err
	}
	var said struct {
		OK   bool   `json:"ok"`
		Asks bool   `json:"asks"`
		Why  string `json:"why"`
	}
	if err := json.Unmarshal(out, &said); err != nil {
		return tapRefused, fmt.Errorf("the card command's reply %q: %w", strings.TrimSpace(string(out)), err)
	}
	if said.Asks {
		return tapAsking, errors.New(said.Why)
	}
	if !said.OK {
		return tapUnrecorded, errors.New(said.Why)
	}
	return tapRecorded, nil
}

func (p *poller) recordTap(ctx context.Context, id identity, w waitsAnswer, undoUntil time.Time, answered string) tapRecord {
	if !p.recordsQuestions(id, w.card, w.tap.ID) {
		return tapUnrecorded
	}
	answer := newQuestionAnswer(id, w.card, w.tap, false, w.press)
	answer.UndoUntil = undoUntil
	if !w.drawn {
		p.drawRecording(ctx, id, w.card, w.tap, w.at)
	}
	return p.applyQuestionTap(ctx, id, w.card, owedTap{Card: w.card.ts, Question: &answer, Line: answered, Via: w.via, Surface: w.surface, SkipSession: w.skipSession})
}

func (p *poller) drawRecording(ctx context.Context, id identity, card cardRef, k askTap, at time.Time) {
	recording := "⏳ *" + mrkdwnEscapes.Replace(clipRunes(k.Label, cardMaxDetailLen)) + "* · recording since " + clock(at, p.now())
	if _, drawn := p.cards.cardAt(card.channel, card.ts); drawn {
		if err := p.tapDrawn(card, at, p.markAnswer(ctx, id, card, k.ID, recording)); err != nil {
			p.log.Printf("waiting card %s: %q is being recorded, but the card still shows its buttons: %v", k.ID, k.Label, err)
		}
	}
}

func (p *poller) applyQuestionTap(ctx context.Context, id identity, card cardRef, tap owedTap) tapRecord {
	answer := *tap.Question
	rec, err := p.runQuestionTap(ctx, id, answer)
	if !p.cards.stillAnswered(card, answer) {
		p.log.Printf("waiting card %s: %q was undone before the card command took it, so the card is drawn from the answer it holds now", answer.Waits, answer.Label)
		if _, err := p.cards.redraw(ctx, p.newAPI(id.Token), card.channel, card.thread, card.ts, p.now()); err != nil {
			p.log.Printf("waiting card %s: its redraw after the undone %q failed: %v", answer.Waits, answer.Label, err)
		}
		return tapUndone
	}
	switch rec {
	case tapRecorded:
		p.cards.oweTap(card.channel, card.thread, answer.Waits, nil)
		if err := p.markAnswer(ctx, id, card, answer.Waits, tap.Line); err != nil {
			p.log.Printf("waiting card %s: %q is recorded, but the card still shows it recording: %v", answer.Waits, answer.Label, err)
		}
		p.react(ctx, id, card, cardAnsweredReaction)
		p.cards.answerDelivered(card.channel, card.thread, answer.Waits)
	case tapRecording, tapRefused:
		tap.Due = p.now().Add(prCardPatience)
		p.cards.oweTap(card.channel, card.thread, answer.Waits, &tap)
		p.wake()
		p.log.Printf("waiting card %s: %q not recorded yet, recorded again at %s: %v", answer.Waits, answer.Label, tap.Due.Format(time.RFC3339), err)
	case tapUnrecorded:
		p.cards.oweTap(card.channel, card.thread, answer.Waits, nil)
		p.log.Printf("waiting card %s: %q stays with the sessions alone, since the card command does not record it: %v", answer.Waits, answer.Label, err)
	case tapAsking:
		p.cards.oweTap(card.channel, card.thread, answer.Waits, nil)
		p.log.Printf("waiting card %s: %q answers nothing, so the card waits again: %v", answer.Waits, answer.Label, err)
		if err := p.askedOn(ctx, id, card, answer); err != nil {
			p.log.Printf("waiting card %s: its session is not told of %q: %v", answer.Waits, answer.Label, err)
		}
	}
	return rec
}

func (p *poller) askedOn(ctx context.Context, id identity, card cardRef, answer questionAnswer) error {
	at := slackTime(answer.ActionTS)
	hint := "🔎 *You asked:* " + mrkdwnEscapes.Replace(clipRunes(answer.Label, cardMaxDetailLen)) + " · " + clock(at, p.now()) +
		". An answer follows in this thread, and the card still waits for your pick."
	undone := p.cards.undoReply(card, answer.Label)
	for _, u := range undone {
		p.cards.markReply(u.card.channel, u.card.thread, u.card.ts, func(m *liveMessage) { m.Hint = hint })
	}
	p.redrawUndone(ctx, id, undone, cardPress{ActionTS: answer.ActionTS})
	k := askTap{ID: answer.Waits, Label: answer.Label, Other: true, Waits: true}
	if len(undone) > 0 {
		k.Question = undone[0].question
	}
	db := p.plane.DB()
	watches, err := p.cardListeners(ctx, db, id, card.channel, card.thread)
	if err != nil {
		return err
	}
	if len(watches) == 0 {
		return p.keepTap(ctx, id, cardActionPush{Channel: card.channel, ThreadTS: card.thread, MessageTS: card.ts, ActionTS: answer.ActionTS}, k)
	}
	permalink := id.permalink(card.channel, card.ts, card.thread)
	who := cardSource(id, tapHow(k), slackTime(card.ts).In(pacific).Format(cardTimeLayout), permalink)
	line := fmt.Sprintf("%s: they wrote %q in the Other box of the waiting ask %q, and your card command read it as only asking about the card or remarking on it, "+
		"so it recorded nothing and the card offers its options again, waiting for their pick. Answer them in the card's own thread with slack_dm_status text and about %q, "+
		"calling the card this card and never linking it, and post no record of these words.", who, answer.Label, answer.Waits, answer.Waits)
	for _, w := range watches {
		msg := actionPayload{
			WatchID: w.ID, ChannelID: card.channel, ThreadTS: card.thread, TS: card.ts, ActionTS: answer.ActionTS, Label: answer.Label, ID: answer.Waits,
			Waits: true, Other: true, Question: k.Question, Asks: true, Permalink: permalink,
		}
		if err := p.deliver(ctx, db, w, slackDelivery{
			base:   eventAction,
			origin: event.OriginHuman,
			dedup:  fmt.Sprintf("slack-asked:%s:%s:%s", card.channel, card.ts, answer.ActionTS),
			line:   line,
			payload: func(typ string) []byte {
				msg.Type = typ
				return mustJSON(msg)
			},
		}); err != nil {
			return fmt.Errorf("telling watch %d failed: %w", w.ID, err)
		}
	}
	return nil
}

func (p *poller) redrawOffer(ctx context.Context, id identity, card cardRef, askID string) {
	if !p.recordsQuestions(id, card, askID) || !p.cards.markReply(card.channel, card.thread, card.ts, func(m *liveMessage) { m.Tapped = "" }) {
		return
	}
	if _, err := p.cards.redraw(ctx, p.newAPI(id.Token), card.channel, card.thread, card.ts, p.now()); err != nil {
		p.log.Printf("card %s/%s: its answers are offered again, but the card does not show them: %v", card.thread, card.ts, err)
	}
}

func (p *poller) cardAction(ctx context.Context, id identity, a cardActionPush) error {
	if strings.HasPrefix(a.ActionID, voiceOptionAction) {
		return p.voiceAnswer(ctx, id, a)
	}
	id = id.at(a.Channel)
	if err := a.check(id); err != nil {
		p.log.Printf("card action %s: dropped: %v", a.ActionID, err)
		return nil
	}
	card, threaded := p.cards.located(a)
	var err error
	if !threaded {
		var thread string
		thread, err = messageThreadOf(ctx, p.newAPI(id.Token), card.Channel, opBody{TS: card.MessageTS})
		card.ThreadTS = cmp.Or(thread, card.MessageTS)
	}
	at := slackTime(a.ActionTS)
	k, ok := card.tap()
	if !ok {
		p.log.Printf("card action %q: dropped: not a status-card button", a.ActionID)
		return nil
	}
	p.laneHeard(ctx, id, card.Channel, card.ThreadTS, a.ActionTS, tapWords(k))
	defer p.cards.drawingTap()()
	if err == nil {
		err = p.takeTap(ctx, id, card, k)
	}
	if errors.Is(err, errNoStatusSession) && !k.Undo {
		err = p.handOn(ctx, id, card, k, at)
	}
	if why, dropped := droppedBecause(err); dropped {
		p.log.Printf("card action %s on %s/%s: dropped: %v", a.ActionID, a.Channel, a.ThreadTS, err)
		p.noteTap(ctx, id, a.ref(), card.ref(), at, "⚠️ *"+mrkdwnEscapes.Replace(k.Label)+"* was not taken: "+why)
		err = nil
	}
	if told := p.readBack(ctx, id, a, card, k, err); told && err != nil {
		p.log.Printf("card action %s on %s: reported in its thread, so it is not taken again: %v", a.ActionID, a.MessageTS, err)
		return nil
	}
	return err
}

func (p *poller) takeTap(ctx context.Context, id identity, a cardActionPush, k askTap) error {
	if done, err := p.unfold(ctx, id, a, k); done {
		return err
	}
	return p.applyTap(ctx, id, a, k)
}

func tapKey(a cardActionPush) string {
	return fmt.Sprintf("slack-action:%s:%s:%s", a.Channel, a.MessageTS, a.ActionTS)
}

func (p *poller) handOn(ctx context.Context, id identity, a cardActionPush, k askTap, at time.Time) error {
	if k.Explain {
		held, err := p.tellHolder(ctx, id, a, k, id.permalink(a.Channel, a.MessageTS, a.ThreadTS))
		if err != nil {
			return err
		}
		line := askedForMore(at, p.now())
		if !held {
			if err := p.keepTap(ctx, id, a, k); err != nil {
				return err
			}
			line = "🔎 *You asked for more at " + clock(at, p.now()) + ".* The next session to hold " + id.place(a.Channel) + " explains it in this thread."
		}
		return p.tapDrawn(a.ref(), at, p.markHint(ctx, id, a.ref(), line))
	}
	label := mrkdwnEscapes.Replace(k.Label)
	undo := ""
	if k.ID != "" {
		if p.undoable(id, a.ref(), k) {
			undo = tapKey(a)
		}
		won, prior, err := p.cards.claim(a.Channel, a.ThreadTS, k.ID, waitsAnswer{card: a.ref(), tap: k, other: k.Other, at: at, dedup: tapKey(a), undo: undo}.recorded(p.now()))
		if err != nil {
			return err
		}
		if !won {
			p.log.Printf("ask %s: %q dropped: already answered with %q", k.ID, k.Label, prior.Label)
			return nil
		}
	}
	if err := p.handOver(ctx, id, a, k, "✓ *"+label+"* · answered "+clock(at, p.now())); err != nil {
		return err
	}
	if k.ID != "" {
		db := p.plane.DB()
		ended, err := p.threadPosters(ctx, a.Channel, a.ThreadTS)
		if err != nil {
			p.log.Printf("waiting ask %s: the board was not told: %v", k.ID, err)
		}
		p.forwardAnswer(ctx, db, ended, boardAnswer{Waits: k.ID, Label: k.Label, Other: k.Other, At: at, Permalink: id.permalink(a.Channel, a.MessageTS, a.ThreadTS)})
	}
	if k.ID != "" && !k.Other && !p.answerCopies(ctx, id, a.ref(), k.Label, false, at, undo) {
		p.recordPRTap(ctx, id, a.ref(), k.ID, k.Label, a.press())
	}
	return nil
}

func (p *poller) handOver(ctx context.Context, id identity, a cardActionPush, k askTap, answered string) error {
	held, err := p.tellHolder(ctx, id, a, k, id.permalink(a.Channel, a.MessageTS, a.ThreadTS))
	if err == nil && !held {
		err = p.keepTap(ctx, id, a, k)
	}
	if err != nil {
		if k.ID != "" {
			p.cards.release(a.Channel, a.ThreadTS, k.ID)
		}
		return fmt.Errorf("%w, and no one else was told: %w", errNoStatusSession, err)
	}
	sent := " · kept for the next session to hold " + id.place(a.Channel)
	if held {
		sent = " · sent to the session holding " + id.place(a.Channel)
		p.cards.answerDelivered(a.Channel, a.ThreadTS, k.ID)
	}
	if err := p.markAnswer(ctx, id, a.ref(), k.ID, answered+sent); err != nil {
		p.log.Printf("card action %s on %s: sent on, but the card still shows its buttons: %v", a.ActionID, a.MessageTS, err)
	}
	p.react(ctx, id, a.ref(), cardAnsweredReaction)
	return nil
}

func (p *poller) tellHolder(ctx context.Context, id identity, a cardActionPush, k askTap, permalink string) (bool, error) {
	db := p.plane.DB()
	w, held, err := dmHolderWatch(ctx, db, id.dm(), a.Channel)
	if err != nil || !held {
		return false, err
	}
	who := cardSource(id, tapHow(k), slackTime(a.MessageTS).In(pacific).Format(cardTimeLayout), permalink)
	capture := captureLine(id, k, slackTime(a.ActionTS), "Slack card "+permalink)
	line := tapLine(who, k, capture, false) +
		" The session that posted the card has ended, so this comes to you as the session holding " + id.holding(a.Channel) + ": route it to the lane it is for."
	msg := actionPayload{
		WatchID: w.ID, ChannelID: a.Channel, ThreadTS: a.ThreadTS, TS: a.MessageTS, ActionTS: a.ActionTS, Label: k.Label, ID: k.ID,
		Waits: k.Waits, Other: k.Other, Question: k.Question, Options: k.Options, PosterEnded: true, Permalink: permalink,
	}
	if k.Waits && !k.Explain {
		msg.Capture, msg.NotesLabel = capture, slackLabel(k)
	}
	if err := p.deliver(ctx, db, w, slackDelivery{
		base:   eventAction,
		origin: event.OriginHuman,
		dedup:  tapKey(a),
		line:   line,
		payload: func(typ string) []byte {
			msg.Type = typ
			return mustJSON(msg)
		},
	}); err != nil {
		return false, err
	}
	if k.ID != "" {
		return true, nil
	}
	return true, p.keepTap(ctx, id, a, k)
}

func (p *poller) keepTap(ctx context.Context, id identity, a cardActionPush, k askTap) error {
	return p.owed.owe(ctx, owedReply{ThreadTS: a.ThreadTS, TS: a.ActionTS, Text: "Tapped " + k.Label + " on " + cmp.Or(k.Question, "a card"),
		Permalink: id.permalink(a.Channel, a.MessageTS, a.ThreadTS)})
}

func droppedBecause(err error) (string, bool) {
	switch {
	case errors.Is(err, errCardMoved):
		return "this card now asks something else.", true
	case errors.Is(err, errUndoClosed):
		return "the ten minutes to undo this answer had passed, so it stands.", true
	}
	return "", false
}

func (p *poller) noteTap(ctx context.Context, id identity, tapped, card cardRef, at time.Time, line string) {
	p.cards.markReply(card.channel, card.thread, card.ts, func(m *liveMessage) { m.Hint = line })
	for _, r := range slices.Compact([]cardRef{card, tapped}) {
		if err := p.tapDrawn(r, at, p.drawNote(ctx, id, r, line)); err != nil {
			p.log.Printf("card %s/%s: its tap note is not drawn: %v", r.thread, r.ts, err)
		}
	}
}

func (p *poller) drawNote(ctx context.Context, id identity, r cardRef, line string) error {
	api := p.newAPI(id.Token)
	post, err := messageAt(ctx, api, r.channel, r.thread, r.ts)
	if err != nil {
		return err
	}
	return updateMessage(ctx, api, r.channel, r.ts, post.Text, notedBlocks(post.Blocks.BlockSet, line))
}

func notedBlocks(blocks []slack.Block, line string) []slack.Block {
	kept := slices.DeleteFunc(slices.Clone(blocks), func(b slack.Block) bool { return b.ID() == cardTapNoteBlock || b.ID() == cardWaitBlock })
	return append(kept, mrkdwn(cardTapNoteBlock, line))
}

func (p *poller) readBack(ctx context.Context, id identity, tapped, card cardActionPush, k askTap, tapErr error) bool {
	api := p.newAPI(id.Token)
	r := tapped.ref()
	post, err := messageAt(ctx, api, r.channel, r.thread, r.ts)
	if err != nil {
		p.log.Printf("card %s/%s: its tap cannot be read back: %v", r.thread, r.ts, err)
		return false
	}
	if tapShows(post, tapped.ActionID, slackTime(tapped.ActionTS)) {
		return false
	}
	if ans, done := p.cards.answer(card.Channel, card.ThreadTS, k.ID); k.ID != "" && done && post.Text == cardCopyLead {
		p.answerCopy(ctx, id, api, card.ref(), r, post, ans)
		return false
	}
	line := p.unshownTap(card, k, tapErr)
	p.log.Printf("card %s/%s: tap read back unchanged: %s", r.thread, r.ts, line)
	if _, _, err := api.PostMessageContext(ctx, r.channel, id.postOptions(line, r.thread)...); err != nil {
		p.log.Printf("card %s/%s: its unchanged tap is not reported in the thread: %v", r.thread, r.ts, err)
		return false
	}
	return true
}

func (p *poller) answerCopy(ctx context.Context, id identity, api slackAPI, card, copied cardRef, post slack.Message, ans askAnswer) {
	if p.cards.copyIn(copied.channel, copied.thread, card.ts) == "" {
		p.cards.rememberCopy(copied.channel, copied.thread, liveCardCopy{Card: card.ts, TS: copied.ts}, p.now())
	}
	line := "✓ *" + mrkdwnEscapes.Replace(clipRunes(ans.Label, cardMaxDetailLen)) + "* · answered " + clock(ans.At, p.now())
	if err := markCopy(ctx, api, id, card, copied, post, line, p.cards.undoing(card)); err != nil {
		p.log.Printf("card copy %s stays as drawn after its answer: %v", copied.ts, err)
	}
}

func (p *poller) unshownTap(a cardActionPush, k askTap, tapErr error) string {
	line := "⚠️ Your tap on *" + mrkdwnEscapes.Replace(k.Label) + "* did not change this message"
	if ans, done := p.cards.answer(a.Channel, a.ThreadTS, k.ID); k.ID != "" && done {
		return line + ", but the answer on record is *" + mrkdwnEscapes.Replace(ans.Label) + "*."
	}
	if tapErr != nil {
		return line + " and was not taken: " + mrkdwnEscapes.Replace(clipRunes(tapErr.Error(), cardMaxReasonLen)) + "."
	}
	return line + ", but it was taken."
}

func tapShows(post slack.Message, actionID string, at time.Time) bool {
	if post.Edited != nil && !slackTime(post.Edited.Timestamp).Before(at) {
		return true
	}
	return !slices.ContainsFunc(post.Blocks.BlockSet, func(b slack.Block) bool { return offersAction(b, actionID) })
}

func offersAction(block slack.Block, actionID string) bool {
	switch b := block.(type) {
	case *slack.ActionBlock:
		return slices.ContainsFunc(b.Elements.ElementSet, func(e slack.BlockElement) bool {
			button, isButton := e.(*slack.ButtonBlockElement)
			return isButton && button.ActionID == actionID
		})
	case *slack.SectionBlock:
		return b.Accessory != nil && b.Accessory.ButtonElement != nil && b.Accessory.ButtonElement.ActionID == actionID
	}
	return false
}

func (p *poller) unfold(ctx context.Context, id identity, a cardActionPush, k askTap) (bool, error) {
	if !k.Fold && !k.Explain {
		return false, nil
	}
	shown, err := p.showFold(ctx, id, a.ref())
	return shown || k.Fold || err != nil, err
}

func (p *poller) applyTap(ctx context.Context, id identity, a cardActionPush, k askTap) error {
	if k.Undo {
		return p.undoTap(ctx, id, a, k)
	}
	if k.expired(slackTime(a.ActionTS)) {
		p.log.Printf("card action %s on %s: dropped: the ask expired", a.ActionID, a.MessageTS)
		if err := p.markAsk(ctx, id, a, k); err != nil {
			p.log.Printf("card action %s on %s: the card still offers the expired ask: %v", a.ActionID, a.MessageTS, err)
		}
		return nil
	}
	if repeated, err := p.answeredTap(ctx, id, a, k); repeated {
		return err
	}
	tappedAt := slackTime(a.ActionTS)
	permalink := id.permalink(a.Channel, a.MessageTS, a.ThreadTS)
	who := cardSource(id, tapHow(k), slackTime(a.MessageTS).In(pacific).Format(cardTimeLayout), permalink)
	if k.Waits && !k.Explain {
		return p.tapWaits(ctx, id, a, k, tappedAt, who, permalink)
	}
	if k.Row {
		return p.tapRow(ctx, id, a, k, tappedAt, permalink)
	}
	db := p.plane.DB()
	watches, err := p.dmWatches(ctx, db, a.Channel, a.ThreadTS)
	if err != nil {
		return err
	}
	if len(watches) == 0 {
		return errNoStatusSession
	}
	switch {
	case k.Explain:
		err = p.markHint(ctx, id, a.ref(), askedForMore(tappedAt, p.now()))
	case k.ID != "":
		err = p.markAsk(ctx, id, a, k)
	default:
		err = p.markOption(ctx, id, a.ref(), "✓ *"+k.Label+"* · "+p.now().In(pacific).Format(cardTimeLayout))
	}
	if p.tapDrawn(a.ref(), tappedAt, err) != nil {
		p.log.Printf("card action %s on %s: the card still shows its buttons: %v", a.ActionID, a.MessageTS, err)
	}
	line := tapLine(who, k, "", false)
	for _, w := range watches {
		msg := actionPayload{
			WatchID: w.ID, ChannelID: a.Channel, ThreadTS: a.ThreadTS, TS: a.MessageTS, ActionTS: a.ActionTS, Label: k.Label, ID: k.ID,
			Waits: k.Waits, Question: k.Question, Options: k.Options, Permalink: permalink,
		}
		if err := p.deliver(ctx, db, w, slackDelivery{
			base:   eventAction,
			origin: event.OriginHuman,
			dedup:  tapKey(a),
			line:   line,
			payload: func(typ string) []byte {
				msg.Type = typ
				return mustJSON(msg)
			},
		}); err != nil {
			if k.ID != "" && !k.Explain {
				p.cards.release(a.Channel, a.ThreadTS, k.ID)
			}
			return err
		}
	}
	p.cards.answerDelivered(a.Channel, a.ThreadTS, k.ID)
	return nil
}

func (p *poller) numberedTap(id identity, m slack.Message) (cardActionPush, bool) {
	if !id.fromOperator(m) || m.SubType != "" || m.ThreadTimestamp == "" || m.ThreadTimestamp == m.Timestamp {
		return cardActionPush{}, false
	}
	ts, pick, ok := p.cards.numberedPick(id.DMChannelID, m.ThreadTimestamp, strings.TrimSpace(m.Text))
	return cardActionPush{User: m.User, Channel: id.DMChannelID, MessageTS: ts, ThreadTS: m.ThreadTimestamp,
		ActionID: pick.actionID, Value: pick.value, ActionTS: m.Timestamp, Typed: true}, ok
}

func (p *poller) tapPRCard(ctx context.Context, id identity, a cardActionPush, k askTap, pr refID, at time.Time) error {
	card := offeredCard{ref: a.ref(), waits: k.ID, pr: pr}
	if p.answerPRCard(ctx, id, card, k.Label, at, "✓ *"+mrkdwnEscapes.Replace(k.Label)+"* · answered "+clock(at, p.now()), false, a.press()) {
		p.answerCopies(ctx, id, a.ref(), k.Label, true, at, "")
	}
	return nil
}

func (p *poller) answerPRCard(ctx context.Context, id identity, c offeredCard, label string, at time.Time, line string, applied bool, press cardPress) bool {
	tap, won := p.claimPRCard(ctx, id, c, label, at, line, applied, press)
	if !won || applied {
		return applied
	}
	return p.applyPRTap(ctx, id, c.ref, tap)
}

func (p *poller) claimPRCard(ctx context.Context, id identity, c offeredCard, label string, at time.Time, line string, applied bool, press cardPress) (owedTap, bool) {
	tap := owedTap{Card: c.ref.ts, Answer: newPRAnswer(c.pr, c.waits, label, press, p.cards.heads(c.ref)), Due: p.now().Add(prCardPatience)}
	ans := askAnswer{At: at, Label: label}
	if !applied {
		ans.Owed = &tap
	}
	won, prior, err := p.cards.claim(c.ref.channel, c.ref.thread, c.waits, ans)
	switch {
	case err != nil:
		p.log.Printf("PR card %s: %q dropped: %v", c.waits, label, err)
		return tap, false
	case !won:
		p.log.Printf("PR card %s: %q dropped: already answered with %q", c.waits, label, prior.Label)
		return tap, false
	}
	if err := p.tapDrawn(c.ref, at, p.markAnswer(ctx, id, c.ref, c.waits, line)); err != nil {
		p.log.Printf("PR card %s: %q taken, but the card still shows its buttons: %v", c.waits, label, err)
	}
	return tap, true
}

func (p *poller) answerCopies(ctx context.Context, id identity, tapped cardRef, label string, applied bool, at time.Time, undo string) bool {
	prs, picks := p.cards.otherOffers(tapped)
	if len(id.Config.PRLinks.CardCommand) == 0 {
		prs = nil
	}
	link := id.permalink(tapped.channel, tapped.ts, tapped.thread)
	line := "✓ *" + mrkdwnEscapes.Replace(label) + "* · answered " + clock(at, p.now()) + " on " + slackLink(link, "the other card")
	for _, c := range prs {
		if applied = p.answerPRCard(ctx, id, c, label, at, line, applied, cardPress{tapped.ts, "answered " + link}); !applied {
			break
		}
	}
	for _, c := range picks {
		copied := waitsAnswer{
			card: c.ref, tap: askTap{ID: c.waits, Label: label, Question: c.question, Options: c.options, Waits: true}, at: at,
			source: cardSource(id, "Slack tap", at.In(pacific).Format(cardTimeLayout), link), where: "Slack card " + link,
			dedup: fmt.Sprintf("slack-copy:%s:%s:%s", c.ref.channel, c.ref.ts, c.waits), undo: undo,
		}
		_, err := p.answerWaits(ctx, id, copied)
		if errors.Is(err, errNoStatusSession) {
			copied.settled, copied.via = true, link
			_, err = p.answerWaits(ctx, id, copied)
		}
		if err != nil {
			p.log.Printf("waiting ask %s stays open after the tap on %s: %v", c.waits, tapped.ts, err)
		}
	}
	return applied
}

func (p *poller) tapRow(ctx context.Context, id identity, a cardActionPush, k askTap, at time.Time, permalink string) error {
	if pr, ok := p.cards.prRow(a.Channel, a.ThreadTS, k.ID); ok && len(id.Config.PRLinks.CardCommand) > 0 {
		return p.tapPRRow(ctx, id, a, k, pr, at)
	}
	db := p.plane.DB()
	watches, err := p.dmWatches(ctx, db, a.Channel, a.ThreadTS)
	if err != nil {
		return err
	}
	if len(watches) == 0 {
		return errNoStatusSession
	}
	if _, _, err := p.cards.claim(a.Channel, a.ThreadTS, k.ID, askAnswer{At: at, Label: k.Label}); err != nil {
		return err
	}
	if err := p.tapDrawn(a.ref(), at, p.drawTap(ctx, id, a.ref(), cardRowBlock+k.ID, "✓ *"+mrkdwnEscapes.Replace(k.Label)+"* · answered "+clock(at, p.now()), true)); err != nil {
		p.log.Printf("row %s on %s: %q taken, but the card still shows its buttons: %v", k.ID, a.MessageTS, k.Label, err)
	}
	decision := boardDecision{Row: k.ID, Label: k.Label, At: at, Permalink: permalink}
	err = p.decideOnBoard(ctx, db, watches, decision)
	for _, wait := range p.boardRetries {
		if err == nil {
			return nil
		}
		p.log.Printf("row %s on %s: %q not on the board yet, trying again in %s: %v", k.ID, a.MessageTS, k.Label, wait, err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		err = p.decideOnBoard(ctx, db, watches, decision)
	}
	if err == nil {
		return nil
	}
	p.cards.release(a.Channel, a.ThreadTS, k.ID)
	p.log.Printf("row %s on %s: %q did not reach the board: %v", k.ID, a.MessageTS, k.Label, err)
	if _, err := p.cards.redraw(ctx, p.newAPI(id.Token), a.Channel, a.ThreadTS, a.MessageTS, p.now()); err != nil {
		p.log.Printf("row %s: the card still shows %q: %v", k.ID, k.Label, err)
	}
	return p.editTapped(ctx, id, a.ref(), func(text string, blocks []slack.Block) (string, []slack.Block) {
		return text, warnedBlocks(blocks, cardRowBlock+k.ID,
			"⚠️ *"+mrkdwnEscapes.Replace(k.Label)+"* did not reach the board, so tap it again: "+mrkdwnEscapes.Replace(clipRunes(err.Error(), cardMaxDetailLen)))
	})
}

func (p *poller) tapPRRow(ctx context.Context, id identity, a cardActionPush, k askTap, pr refID, at time.Time) error {
	tap := owedTap{Card: a.MessageTS, Row: true, Answer: newPRAnswer(pr, k.ID, k.Label, a.press(), p.cards.heads(a.ref())), Due: p.now().Add(prCardPatience)}
	won, prior, err := p.cards.claim(a.Channel, a.ThreadTS, k.ID, askAnswer{At: at, Label: k.Label, Owed: &tap})
	if err != nil {
		return err
	}
	if !won {
		p.log.Printf("PR row %s: %q dropped: already answered with %q", k.ID, k.Label, prior.Label)
		return nil
	}
	if err := p.tapDrawn(a.ref(), at, p.drawTap(ctx, id, a.ref(), cardRowBlock+k.ID, "✓ *"+mrkdwnEscapes.Replace(k.Label)+"* · answered "+clock(at, p.now()), true)); err != nil {
		p.log.Printf("PR row %s: %q taken, but the card still shows its buttons: %v", k.ID, k.Label, err)
	}
	p.applyPRTap(ctx, id, a.ref(), tap)
	return nil
}

func (p *poller) answeredTap(ctx context.Context, id identity, a cardActionPush, k askTap) (bool, error) {
	ans, done := p.cards.answer(a.Channel, a.ThreadTS, k.ID)
	switch {
	case k.ID == "" || !done:
		return false, nil
	case ans.Settled && slackTime(a.ActionTS).After(ans.At):
		p.log.Printf("card action %s on %s: his tap overrules %q, which the drive settled", a.ActionID, a.MessageTS, ans.Label)
	case ans.Undelivered != tapKey(a):
		p.log.Printf("card action %s on %s: dropped: the ask was already answered", a.ActionID, a.MessageTS)
		return true, p.repeatTap(ctx, id, a, k, ans)
	default:
		p.log.Printf("card action %s on %s: its answer was recorded but never delivered, so it is delivered now", a.ActionID, a.MessageTS)
	}
	p.cards.release(a.Channel, a.ThreadTS, k.ID)
	return false, nil
}

func (p *poller) repeatTap(ctx context.Context, id identity, a cardActionPush, k askTap, ans askAnswer) error {
	tapped := slackTime(a.ActionTS)
	if !k.Waits {
		if err := p.tapDrawn(a.ref(), tapped, p.markAsk(ctx, id, a, k)); err != nil {
			p.log.Printf("card action %s on %s: the card still offers the answered ask: %v", a.ActionID, a.MessageTS, err)
		}
		return nil
	}
	err := p.tapDrawn(a.ref(), tapped, p.drawTap(ctx, id, a.ref(), cardActionsBlock, "✓ *"+mrkdwnEscapes.Replace(clipRunes(ans.Label, cardMaxDetailLen))+"* · answered "+clock(ans.At, p.now()), true))
	if err == nil {
		p.cards.answerDrawn(a.Channel, a.ThreadTS, k.ID)
	}
	return err
}

func (w waitsAnswer) recorded(now time.Time) askAnswer {
	ans := askAnswer{At: w.at, Label: w.tap.Label, Other: w.other, Undelivered: w.dedup, Withdrawn: w.withdrawn, Settled: w.settled, Tap: w.undo, Via: w.via}
	if w.withdrawn || w.settled {
		ans.Undelivered = ""
	}
	if until := w.at.Add(cardUndoWindow); w.undo != "" && now.Before(until) {
		ans.UndoUntil = until
	}
	return ans
}

func (p *poller) answerWaits(ctx context.Context, id identity, w waitsAnswer) (cardAnswerResult, error) {
	if res, won, err := p.claimWaits(w); !won {
		return res, err
	}
	return p.takeWaits(ctx, id, w)
}

func (p *poller) claimWaits(w waitsAnswer) (cardAnswerResult, bool, error) {
	won, prior, err := p.cards.claim(w.card.channel, w.card.thread, w.tap.ID, w.recorded(p.now()))
	if err != nil {
		return cardAnswerResult{}, false, err
	}
	if !won {
		p.log.Printf("waiting ask %s: %q dropped: already answered with %q", w.tap.ID, w.tap.Label, prior.Label)
		return cardAnswerResult{Already: true, Label: prior.Label, Other: prior.Other, At: prior.At}, false, nil
	}
	return cardAnswerResult{}, true, nil
}

func (p *poller) takeWaits(ctx context.Context, id identity, w waitsAnswer) (cardAnswerResult, error) {
	if w.withdrawn {
		return p.withdrawWaits(ctx, id, w)
	}
	if w.settled {
		return p.settleWaits(ctx, id, w)
	}
	if ch, ok := p.takePermissionWaiter(w.tap.ID); ok {
		answered := w.answeredLine(p.now())
		p.drawAnswered(ctx, id, w, answered)
		p.cards.answerDelivered(w.card.channel, w.card.thread, w.tap.ID)
		p.answerSuperseded(ctx, id, w)
		ch <- w
		return cardAnswerResult{Answered: true, Label: w.tap.Label, Other: w.other, At: w.at}, nil
	}
	answered := w.answeredLine(p.now())
	rec := p.recordWaits(ctx, id, w, answered)
	if rec == tapUndone || rec == tapAsking {
		return cardAnswerResult{Label: w.tap.Label, Other: w.other, At: w.at}, nil
	}
	if rec == tapRecording || rec == tapRefused {
		return cardAnswerResult{Answered: true, Label: w.tap.Label, Other: w.other, At: w.at}, nil
	}
	if err := p.tellWaits(ctx, id, w, rec, answered); err != nil {
		return cardAnswerResult{}, err
	}
	return cardAnswerResult{Answered: true, Label: w.tap.Label, Other: w.other, At: w.at}, nil
}

func (p *poller) tellWaits(ctx context.Context, id identity, w waitsAnswer, rec tapRecord, answered string) error {
	db := p.plane.DB()
	watches, err := p.waitsWatches(ctx, db, id, w, rec)
	if err != nil {
		return err
	}
	if rec == tapUnrecorded {
		p.drawAnswered(ctx, id, w, answered)
	}
	permalink := id.permalink(w.card.channel, w.card.ts, w.card.thread)
	if err := p.deliverWaits(ctx, db, id, w, watches, permalink, rec == tapRecorded); err != nil {
		return err
	}
	p.cards.answerDelivered(w.card.channel, w.card.thread, w.tap.ID)
	if w.via == "" {
		p.forwardAnswer(ctx, db, watches, boardAnswer{Waits: w.tap.ID, Label: w.tap.Label, Other: w.other, At: w.at, Permalink: permalink})
	}
	p.answerSuperseded(ctx, id, w)
	return nil
}

func (p *poller) withdrawWaits(ctx context.Context, id identity, w waitsAnswer) (cardAnswerResult, error) {
	line := withdrawnLine(w.tap.Label, w.via, w.card.ts, clock(w.at, p.now()), w.quotes)
	if err := p.tapDrawn(w.card, w.at, p.markAnswer(ctx, id, w.card, w.tap.ID, line)); err != nil {
		p.cards.release(w.card.channel, w.card.thread, w.tap.ID)
		return cardAnswerResult{}, err
	}
	p.react(ctx, id, w.card, cardWithdrawnReaction)
	return cardAnswerResult{Answered: true, Label: w.tap.Label, Other: true, At: w.at}, nil
}

func (p *poller) redrawWithdrawn(ctx context.Context, id identity, r cardRef, label, line string) (cardAnswerResult, error) {
	at := p.now()
	if err := p.tapDrawn(r, at, p.markOption(ctx, id, r, line)); err != nil {
		return cardAnswerResult{}, err
	}
	return cardAnswerResult{Answered: true, Label: label, Other: true, At: at}, nil
}

func withdrawnLine(reason, via, card, at string, quotes bool) string {
	shown := clipRunes(mrkdwnEscapes.Replace(reason), cardMaxReasonLen)
	switch ref, err := parsePermalink(via); {
	case via == "" || err == nil && ref.ts == card:
		return "*Withdrawn:* " + shown + " · " + at
	case err == nil && ref.ts != "" && !quotes:
		return "*Replaced:* " + shown + " · " + at + " · " + slackLink(via, "what replaced it")
	}
	return "*Withdrawn:* " + slackLink(via, clipRunes(reason, cardMaxReasonLen)) + " · " + at
}

func withdrawnAgain(drawn, reason, via, card string) (string, bool) {
	at, unlinked := strings.CutPrefix(drawn, "*Withdrawn:* "+clipRunes(mrkdwnEscapes.Replace(reason), cardMaxReasonLen)+" · ")
	line := withdrawnLine(reason, via, card, at, false)
	return line, unlinked && line != drawn
}

func (p *poller) settleWaits(ctx context.Context, id identity, w waitsAnswer) (cardAnswerResult, error) {
	line := "✓ " + slackLink(w.via, clipRunes(w.tap.Label, cardMaxDetailLen)) + " · " + clock(w.at, p.now())
	if err := p.tapDrawn(w.card, w.at, p.markAnswer(ctx, id, w.card, w.tap.ID, line)); err != nil {
		p.cards.release(w.card.channel, w.card.thread, w.tap.ID)
		return cardAnswerResult{}, err
	}
	p.react(ctx, id, w.card, cardAnsweredReaction)
	p.answerSuperseded(ctx, id, w)
	return cardAnswerResult{Answered: true, Label: w.tap.Label, Other: true, At: w.at}, nil
}

func (w waitsAnswer) answeredLine(now time.Time) string {
	if !w.other && w.via == "" {
		return answeredLine(w.tap.Label, w.at, now)
	}
	answer := "✓ *" + mrkdwnEscapes.Replace(w.tap.Label) + "* · answered "
	if w.other {
		answer = "✓ *Other:* " + mrkdwnEscapes.Replace(clipRunes(w.tap.Label, cardMaxDetailLen)) + " · answered "
	}
	if w.via != "" {
		answer += "on " + slackLink(w.via, w.viaName) + " "
	}
	return answer + clock(w.at, now)
}

func (p *poller) recordWaits(ctx context.Context, id identity, w waitsAnswer, answered string) tapRecord {
	if !w.records {
		return tapUnrecorded
	}
	undoUntil := time.Time{}
	if w.via != "" {
		undoUntil = w.undoUntil()
	}
	return p.recordTap(ctx, id, w, undoUntil, answered)
}

func (p *poller) waitsWatches(ctx context.Context, db *sql.DB, id identity, w waitsAnswer, rec tapRecord) ([]watch, error) {
	watches, err := p.dmWatches(ctx, db, w.card.channel, w.card.thread)
	if err == nil {
		watches, err = excludeWatchSession(ctx, db, watches, w.skipSession)
	}
	if rec != tapUnrecorded {
		if err != nil {
			p.log.Printf("waiting ask %s: recorded, but its posting session is not told: %v", w.tap.ID, err)
		}
		return watches, nil
	}
	if err == nil && len(watches) == 0 && w.skipSession == "" {
		err = fmt.Errorf("%w: %s/%s", errNoStatusSession, w.card.channel, w.card.thread)
	}
	if err != nil {
		p.cards.release(w.card.channel, w.card.thread, w.tap.ID)
		p.redrawOffer(ctx, id, w.card, w.tap.ID)
		return nil, err
	}
	return watches, nil
}

func (p *poller) drawAnswered(ctx context.Context, id identity, w waitsAnswer, answered string) {
	if err := p.tapDrawn(w.card, w.at, p.markAnswer(ctx, id, w.card, w.tap.ID, answered)); err != nil {
		p.log.Printf("waiting ask %s on %s: answered, but the card still shows its buttons: %v", w.tap.ID, w.card.ts, err)
	}
	p.react(ctx, id, w.card, cardAnsweredReaction)
}

func (p *poller) deliverWaits(ctx context.Context, db *sql.DB, id identity, w waitsAnswer, watches []watch, permalink string, recorded bool) error {
	capture, notesLabel := "", ""
	if !recorded {
		capture, notesLabel = captureLine(id, w.tap, w.at, w.where), slackLabel(w.tap)
	}
	line := tapLine(w.source, w.tap, capture, recorded)
	for _, watch := range watches {
		msg := actionPayload{
			WatchID: watch.ID, ChannelID: w.card.channel, ThreadTS: w.card.thread, TS: w.card.ts, ActionTS: w.actionTS, Label: w.tap.Label, ID: w.tap.ID,
			Waits: true, Other: w.other, Question: w.tap.Question, Options: w.tap.Options, Via: w.via,
			Capture: capture, NotesLabel: notesLabel, Recorded: recorded, Permalink: permalink,
		}
		if err := p.deliver(ctx, db, watch, slackDelivery{
			base:   eventAction,
			origin: event.OriginHuman,
			dedup:  w.dedup,
			line:   line,
			payload: func(typ string) []byte {
				msg.Type = typ
				return mustJSON(msg)
			},
		}); err != nil {
			return fmt.Errorf("waiting ask %s keeps its answer %q, but delivering it to watch %d failed: %w", w.tap.ID, w.tap.Label, watch.ID, err)
		}
	}
	return nil
}

const (
	surfaceDashboard      = "dashboard"
	cardAnsweredReaction  = "white_check_mark"
	cardNoLongerWaits     = "This PR no longer waits on your tap."
	cardWithdrawnReaction = "x"
)

func unmarkWithdrawn(ctx context.Context, api slackAPI, r cardRef) error {
	if err := api.RemoveReactionContext(ctx, cardWithdrawnReaction, slack.NewRefToMessage(r.channel, r.ts)); err != nil && errorCode(err) != "no_reaction" {
		return err
	}
	return nil
}

func (p *poller) react(ctx context.Context, id identity, r cardRef, name string) {
	if err := p.newAPI(id.Token).AddReactionContext(ctx, name, slack.NewRefToMessage(r.channel, r.ts)); err != nil && errorCode(err) != "already_reacted" {
		p.log.Printf("card %s/%s: edited, but the %s reaction failed: %v", r.channel, r.ts, name, err)
	}
}

func (p *poller) answerSuperseded(ctx context.Context, id identity, w waitsAnswer) {
	card := slackLink(id.permalink(w.card.channel, w.card.ts, w.card.thread), "the card")
	p.noteSuperseded(ctx, id, p.cards.supersedes(w.card.channel, w.card.thread, w.card.ts),
		"✓ *"+mrkdwnEscapes.Replace(w.tap.Question)+"* · answered *"+mrkdwnEscapes.Replace(clipRunes(w.tap.Label, cardMaxDetailLen))+"* "+clock(w.at, p.now())+" on "+card)
}

func (p *poller) noteSuperseded(ctx context.Context, id identity, posts []string, line string) {
	api := p.newAPI(id.Token)
	for _, post := range posts {
		ref, _ := parsePermalink(post)
		if err := updateMessage(ctx, api, ref.channelID, ref.ts, line, nil); err != nil {
			p.log.Printf("superseded post %s not edited: %v", post, err)
		}
	}
}

func askedAgain(title, card string) string {
	return "↪ *" + mrkdwnEscapes.Replace(title) + "* is asked again as a card with buttons: " + slackLink(card, "answer it there")
}

func (p *poller) undoable(id identity, card cardRef, k askTap) bool {
	if _, drawn := p.cards.cardAt(card.channel, card.ts); permissionAsk(k.ID) || isPiPermissionAsk(k.ID) || !drawn {
		return false
	}
	if len(id.Config.PRLinks.CardCommand) == 0 || k.Other {
		return true
	}
	prs, _ := p.cards.otherOffers(card)
	_, carriesPR := p.cards.waitingPR(card.channel, card.thread, k.ID)
	return !carriesPR && len(prs) == 0
}

func (p *poller) undoTap(ctx context.Context, id identity, a cardActionPush, k askTap) error {
	ans, done := p.cards.answer(a.Channel, a.ThreadTS, k.ID)
	if !done {
		p.log.Printf("card action %s on %s: dropped: the answer was already undone", a.ActionID, a.MessageTS)
		return nil
	}
	if at := slackTime(a.ActionTS); ans.Tap == "" || !at.Before(ans.UndoUntil) {
		p.cards.redrawClosedUndos(ctx, id, p.cards.closeUndos(at), p.now())
		return errUndoClosed
	}
	return p.undoAnswer(ctx, id, a.ref(), ans, a.press(), "Slack tap")
}

func (p *poller) reopenAnswer(ctx context.Context, id identity, card string) error {
	link, err := parsePermalink(card)
	if err != nil {
		return err
	}
	id = id.at(link.channelID)
	ref, ok := p.cards.cardAt(link.channelID, link.ts)
	if !ok || ref.channel != id.DMChannelID {
		return fmt.Errorf("no card at %s in your DM", card)
	}
	waits := p.cards.undoing(ref)
	if waits == "" {
		return fmt.Errorf("card %s shows no answer to take back: %w", card, errUndoClosed)
	}
	ans, _ := p.cards.answer(ref.channel, ref.thread, waits)
	return p.undoAnswer(ctx, id, ref, ans, cardPress{formatTS(p.now()), "took the answer back off Slack"}, "Undo")
}

func (p *poller) undoAnswer(ctx context.Context, id identity, card cardRef, ans askAnswer, press cardPress, how string) error {
	undone := p.redrawUndone(ctx, id, p.cards.undo(card.channel, ans.Tap), press)
	inTurn(ctx)
	undone = append(undone, p.redrawUndone(ctx, id, p.cards.undo(card.channel, ans.Tap), press)...)
	db := p.plane.DB()
	var errs []error
	for _, u := range undone {
		if err := p.reopen(ctx, id, db, press, u, how, fmt.Sprintf("they undid their answer %q", u.answer.Label)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *poller) reopenGiven(ctx context.Context, id identity, card, via string) error {
	cardLink, err := parsePermalink(card)
	if err != nil {
		return err
	}
	id = id.at(cardLink.channelID)
	ref, ok := p.cards.cardAt(cardLink.channelID, cardLink.ts)
	if !ok || ref.channel != id.DMChannelID {
		return fmt.Errorf("no card at %s in your DM", card)
	}
	if waits, m, ok := p.cards.prCardAt(ref.channel, ref.thread, ref.ts); ok {
		return p.reopenPRAnswer(ctx, id, ref, waits, m, via)
	}
	return p.reopenReply(ctx, id, ref, card, via)
}

func (p *poller) reopenPRAnswer(ctx context.Context, id identity, ref cardRef, waits string, m liveMessage, surface string) error {
	ans, done := p.cards.answer(ref.channel, ref.thread, waits)
	if !done || !strings.Contains(m.Tapped, " · answered on <"+surface+"|") {
		return fmt.Errorf("PR card %s shows no answer given on %s to take back: it shows %q", id.permalink(ref.channel, ref.ts, ref.thread), surface, m.Tapped)
	}
	p.reopenPRCard(ctx, id, ref, waits, ans.Label, false)
	return nil
}

func (p *poller) reopenReply(ctx context.Context, id identity, ref cardRef, card, reply string) error {
	replyLink, err := parsePermalink(reply)
	if err != nil {
		return err
	}
	msgs, err := fetchReplies(ctx, p.newAPI(id.Token), ref.channel, ref.thread, justBefore(replyLink.ts))
	if err != nil {
		return err
	}
	for i, m := range msgs {
		msgs[i] = dashboardWords(id, m)
	}
	at := slices.IndexFunc(msgs, func(m slack.Message) bool {
		return replyLink.channelID == ref.channel && m.Timestamp == replyLink.ts && m.Timestamp != ref.thread && id.fromOperator(m)
	})
	if at < 0 {
		return fmt.Errorf("%s is no reply of %s's in the thread of card %s", reply, id.name(), card)
	}
	words := strings.TrimSpace(msgs[at].Text)
	press := cardPress{replyLink.ts, "wrote in the card's thread"}
	undone := p.redrawUndone(ctx, id, p.cards.undoReply(ref, words), press)
	if len(undone) == 0 {
		return fmt.Errorf("card %s is not answered with the words of %s, %q", card, reply, words)
	}
	db := p.plane.DB()
	var errs []error
	for _, u := range undone {
		if err := p.reopen(ctx, id, db, press, u, "reply in the card's thread",
			fmt.Sprintf("their reply %q was taken as their answer", words)); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (p *poller) redrawUndone(ctx context.Context, id identity, undone []undoneAnswer, press cardPress) []undoneAnswer {
	api := p.newAPI(id.Token)
	for _, u := range undone {
		_, err := p.cards.redraw(ctx, api, u.card.channel, u.card.thread, u.card.ts, p.now())
		if p.tapDrawn(u.card, slackTime(press.ActionTS), err) != nil {
			p.log.Printf("card %s: its answer %q is undone, but the card still shows it: %v", u.card.ts, u.answer.Label, err)
		}
		if err := p.cards.redrawCopies(ctx, id, u.card); err != nil {
			p.log.Printf("card %s: its answer %q is undone, but its copies still show it: %v", u.card.ts, u.answer.Label, err)
		}
	}
	return undone
}

func (p *poller) reopen(ctx context.Context, id identity, db *sql.DB, press cardPress, u undoneAnswer, how, why string) error {
	api := p.newAPI(id.Token)
	if err := api.RemoveReactionContext(ctx, cardAnsweredReaction, slack.NewRefToMessage(u.card.channel, u.card.ts)); err != nil && errorCode(err) != "no_reaction" {
		p.log.Printf("card %s: its answer is undone, but the %s reaction stays: %v", u.card.ts, cardAnsweredReaction, err)
	}
	permalink := id.permalink(u.card.channel, u.card.ts, u.card.thread)
	p.noteSuperseded(ctx, id, u.supersedes, askedAgain(u.question, permalink))
	watches, err := p.cardListeners(ctx, db, id, u.card.channel, u.card.thread)
	if err != nil {
		return err
	}
	who := cardSource(id, how, slackTime(u.card.ts).In(pacific).Format(cardTimeLayout), permalink)
	rec, err := p.recordQuestionTap(ctx, id, u.card, askTap{ID: u.waits, Label: u.answer.Label, Other: u.answer.Other}, true, press)
	if err != nil {
		p.log.Printf("waiting card %s: the undo of %q stays with the sessions alone, since the card command did not take it: %v", u.waits, u.answer.Label, err)
	}
	recorded := rec == tapRecorded
	if len(watches) == 0 && !recorded {
		undid := cardActionPush{Channel: u.card.channel, ThreadTS: u.card.thread, MessageTS: u.card.ts, ActionTS: press.ActionTS}
		if err := p.keepTap(ctx, id, undid, askTap{Label: "Undo of " + u.answer.Label, Question: u.question}); err != nil {
			return err
		}
		p.tellBoardUndone(ctx, db, u, slackTime(press.ActionTS), permalink)
		return nil
	}
	line := fmt.Sprintf("%s: %s to the waiting ask %q, so treat it as never given. Tell the lane that asked to stop or redirect "+
		"whatever it started on that answer and to supersede anything recorded from it; the card waits for their answer again.", who, why, u.waits)
	if recorded {
		line = fmt.Sprintf("%s: %s to the waiting ask %q, so treat it as never given. Your card command already posted the undo as the one record "+
			"the lane that asked reads: post no record of it; the card waits for their answer again.", who, why, u.waits)
	}
	for _, w := range watches {
		msg := actionPayload{
			WatchID: w.ID, ChannelID: u.card.channel, ThreadTS: u.card.thread, TS: u.card.ts, ActionTS: press.ActionTS, Label: u.answer.Label, ID: u.waits,
			Waits: true, Other: u.answer.Other, Question: u.question, Undo: true, Recorded: recorded, Permalink: permalink,
		}
		if err := p.deliver(ctx, db, w, slackDelivery{
			base:   eventAction,
			origin: event.OriginHuman,
			dedup:  fmt.Sprintf("slack-undo:%s:%s:%s", u.card.channel, u.card.ts, press.ActionTS),
			line:   line,
			payload: func(typ string) []byte {
				msg.Type = typ
				return mustJSON(msg)
			},
		}); err != nil {
			return fmt.Errorf("waiting ask %s is open again, but telling watch %d its answer %q was undone failed: %w", u.waits, w.ID, u.answer.Label, err)
		}
	}
	p.tellBoardUndone(ctx, db, u, slackTime(press.ActionTS), permalink)
	return nil
}

func (p *poller) tellBoardUndone(ctx context.Context, db *sql.DB, u undoneAnswer, at time.Time, permalink string) {
	if u.waits == "" || u.answer.Via != "" {
		return
	}
	bw, err := p.dmWatches(ctx, db, u.card.channel, u.card.thread)
	if err != nil {
		p.log.Printf("waiting ask %s: the board was not told: %v", u.waits, err)
	}
	if len(bw) == 0 {
		bw, err = p.threadPosters(ctx, u.card.channel, u.card.thread)
		if err != nil {
			p.log.Printf("waiting ask %s: the board was not told: %v", u.waits, err)
		}
	}
	p.forwardUndo(ctx, db, bw, boardAnswer{Waits: u.waits, Label: u.answer.Label, Other: u.answer.Other, At: at, Permalink: permalink})
}

func (p *poller) answerElsewhere(ctx context.Context, id identity, named, card, label string, other, settled, withdrawn bool, via, from, replaces, boardSession string) (cardAnswerResult, error) {
	link, err := parsePermalink(card)
	if err != nil {
		return cardAnswerResult{}, err
	}
	id = id.at(link.channelID)
	ref, ok := p.cards.cardAt(link.channelID, link.ts)
	if !ok {
		ref = cardRef{link.channelID, cmp.Or(link.threadTS, link.ts), link.ts}
	}
	if ref.channel != id.DMChannelID {
		return cardAnswerResult{}, fmt.Errorf("no waiting card %q at %s in your DM", named, card)
	}
	thread := ref.thread
	kind, surface, name := answeredFrom(from, via)
	if waits, m, ok := p.cards.prCardAt(id.DMChannelID, thread, ref.ts); ok {
		switch {
		case withdrawn && m.Tapped != "":
			return cardAnswerResult{}, fmt.Errorf("PR card %s no longer waits on a tap: it shows %q", card, m.Tapped)
		case withdrawn:
			return p.withdrawPRCard(ctx, id, offeredCard{ref: cardRef{id.DMChannelID, thread, m.TS}, waits: waits, question: m.Card.Title}, label, via, false)
		case !other && !settled:
			return p.answerPRCardElsewhere(ctx, id, cardRef{id.DMChannelID, thread, m.TS}, waits, m, label, via, name)
		}
	}
	waits, m, err := p.answerableCard(ctx, id, named, card, cardRef{id.DMChannelID, thread, ref.ts})
	if err != nil {
		return cardAnswerResult{}, err
	}
	p.cards.dropTap(cardRef{id.DMChannelID, thread, m.TS}, replaces)
	if line, again := withdrawnAgain(m.Tapped, label, via, m.TS); withdrawn && again {
		return p.redrawWithdrawn(ctx, id, cardRef{id.DMChannelID, thread, m.TS}, label, line)
	}
	if waits == "" && m.Tapped != "" {
		return cardAnswerResult{}, fmt.Errorf("no waiting card %q at %s in your DM: %w", named, card, errNoAnswers)
	}
	answers := m.Card.answers()
	if !other && !withdrawn && !slices.Contains(answers, label) {
		return cardAnswerResult{}, fmt.Errorf("%q is not one of waiting card %q's answers %q; pass other for a write-in", label, cmp.Or(waits, card), answers)
	}
	at := p.now()
	permalink := id.permalink(id.DMChannelID, m.TS, thread)
	answer := waitsAnswer{
		card:        cardRef{id.DMChannelID, thread, m.TS},
		tap:         askTap{ID: waits, Label: label, Question: m.Card.Title, Options: answers, Waits: true},
		other:       other,
		at:          at,
		source:      fmt.Sprintf("%s from %s, your operator, on %s for your status card posted %s (%s)", kind, id.name(), via, m.At.In(pacific).Format(cardTimeLayout), permalink),
		where:       surface + " " + via + ", which answers Slack card " + permalink,
		via:         via,
		viaName:     name,
		surface:     from,
		skipSession: boardSession,
		dedup:       fmt.Sprintf("slack-answer:%s:%s:%s", id.DMChannelID, thread, waits),
		press:       cardPress{formatTS(at), "answered on " + name},
		records:     true,
		settled:     settled,
		withdrawn:   withdrawn,
	}
	if waits == "" {
		if withdrawn {
			return p.withdrawWaits(ctx, id, answer)
		}
		return p.settleWaits(ctx, id, answer)
	}
	return p.answerWaitsElsewhere(ctx, id, answer, from)
}

func (p *poller) answerWaitsElsewhere(ctx context.Context, id identity, answer waitsAnswer, from string) (cardAnswerResult, error) {
	answer.undo = p.dashboardUndoKey(id, answer, from)
	if res, won, err := p.claimWaits(answer); !won {
		return res, err
	}
	if answer.settled || answer.withdrawn || !answer.records || !p.recordsQuestions(id, answer.card, answer.tap.ID) {
		return p.takeWaitsElsewhere(ctx, id, answer)
	}
	answer.drawn = true
	p.drawRecording(ctx, id, answer.card, answer.tap, answer.at)
	p.offAck(ctx, answer.card, func(ctx context.Context) {
		if _, err := p.takeWaitsElsewhere(ctx, id, answer); err != nil {
			p.log.Printf("waiting ask %s: %q answered %s, but taking it failed: %v", answer.tap.ID, answer.tap.Label, answer.via, err)
		}
	})
	return cardAnswerResult{Answered: true, Label: answer.tap.Label, Other: answer.other, At: answer.at, UndoUntil: answer.undoUntil()}, nil
}

func (p *poller) takeWaitsElsewhere(ctx context.Context, id identity, answer waitsAnswer) (cardAnswerResult, error) {
	res, err := p.takeWaits(ctx, id, answer)
	if errors.Is(err, errNoStatusSession) {
		answer.settled = true
		res, err = p.answerWaits(ctx, id, answer)
	}
	if err == nil && res.Answered && !answer.other && !answer.withdrawn {
		p.offAck(ctx, answer.card, func(ctx context.Context) {
			if !p.answerCopies(ctx, id, answer.card, answer.tap.Label, false, answer.at, answer.undo) {
				p.recordPRTap(ctx, id, answer.card, answer.tap.ID, answer.tap.Label, cardPress{"", "answered " + answer.via})
			}
		})
		res.UndoUntil = answer.undoUntil()
	}
	return res, err
}

func (p *poller) offAck(ctx context.Context, card cardRef, apply func(context.Context)) {
	p.taps.run(context.WithoutCancel(ctx), card.channel+"/"+card.ts, apply)
}

func (p *poller) answerableCard(ctx context.Context, id identity, named, card string, r cardRef) (string, liveMessage, error) {
	waits, m, err := p.waitingCard(ctx, id, r)
	if err != nil {
		return "", liveMessage{}, fmt.Errorf("no waiting card %q at %s in your DM: %w", named, card, err)
	}
	if isPiPermissionAsk(waits) {
		return "", liveMessage{}, fmt.Errorf("permission card %s resolves only from a Slack tap", card)
	}
	return waits, m, nil
}

func (p *poller) waitingCard(ctx context.Context, id identity, r cardRef) (string, liveMessage, error) {
	if waits, m, ok := p.cards.waitingAt(r.channel, r.thread, r.ts); ok {
		return waits, m, nil
	}
	post, err := messageAt(ctx, p.newAPI(id.Token), r.channel, r.thread, r.ts)
	if err != nil {
		return "", liveMessage{}, err
	}
	var options []string
	for _, b := range post.Blocks.BlockSet {
		switch b := b.(type) {
		case *slack.SectionBlock:
			if strings.HasPrefix(b.BlockID, cardOptionBlock) && b.Accessory != nil && b.Accessory.ButtonElement != nil && strings.HasPrefix(b.Accessory.ButtonElement.ActionID, cardOptionAction) {
				options = append(options, b.Accessory.ButtonElement.Value)
			}
		case *slack.ActionBlock:
			if b.BlockID != cardActionsBlock {
				continue
			}
			for _, e := range b.Elements.ElementSet {
				button, isButton := e.(*slack.ButtonBlockElement)
				if !isButton {
					continue
				}
				if waits, other := strings.CutPrefix(button.ActionID, cardOtherAction); other {
					if k, ok := decodeTap(button.Value, waits); ok {
						return waits, liveMessage{TS: r.ts, At: slackTime(r.ts), Card: statusCard{Title: k.Question, Waits: waits, Options: k.Options}}, nil
					}
				}
				if strings.HasPrefix(button.ActionID, cardOptionAction) {
					options = append(options, button.Value)
				}
			}
		}
	}
	if len(options) > 0 {
		return "", liveMessage{TS: r.ts, At: slackTime(r.ts), Card: statusCard{Title: post.Text, Options: options}}, nil
	}
	if tapped := outcomeLine(post.Blocks.BlockSet); tapped != "" {
		return "", liveMessage{TS: r.ts, At: slackTime(r.ts), Card: statusCard{Title: post.Text}, Tapped: tapped}, nil
	}
	return "", liveMessage{}, errNoAnswers
}

func (p *poller) dashboardUndoKey(id identity, a waitsAnswer, from string) string {
	if from != surfaceDashboard || a.other || a.withdrawn || !p.undoable(id, a.card, a.tap) {
		return ""
	}
	return a.dedup
}

func (w waitsAnswer) undoUntil() time.Time {
	if w.undo == "" {
		return time.Time{}
	}
	return w.at.Add(cardUndoWindow)
}

func (p *poller) withdrawPRCards(ctx context.Context, id identity, pr refID, reason, via string) ([]string, error) {
	withdrawn := []string{}
	for _, c := range p.cards.openPRCards(pr) {
		permalink := id.permalink(c.ref.channel, c.ref.ts, c.ref.thread)
		res, err := p.withdrawPRCard(ctx, id, c, reason, via, true)
		if err != nil {
			return nil, fmt.Errorf("PR card %s still waits on a tap: %w", permalink, err)
		}
		if res.Answered {
			withdrawn = append(withdrawn, permalink)
		}
	}
	for _, c := range p.cards.withdrawnPRCards(pr) {
		if c.reason == reason && strings.Contains(c.tapped, via) {
			continue
		}
		permalink := id.permalink(c.ref.channel, c.ref.ts, c.ref.thread)
		at := p.now()
		if err := p.tapDrawn(c.ref, at, p.markOption(ctx, id, c.ref, withdrawnLine(reason, via, c.ref.ts, clock(at, at), true))); err != nil {
			return nil, fmt.Errorf("PR card %s still shows its earlier withdrawal: %w", permalink, err)
		}
		p.cards.rewithdrawn(c.ref, c.waits, reason, at)
		withdrawn = append(withdrawn, permalink)
	}
	return withdrawn, nil
}

func (p *poller) withdrawPRCard(ctx context.Context, id identity, c offeredCard, reason, via string, quotes bool) (cardAnswerResult, error) {
	return p.answerWaits(ctx, id, waitsAnswer{card: c.ref, tap: askTap{ID: c.waits, Label: reason, Question: c.question, Waits: true}, at: p.now(), via: via, withdrawn: true, quotes: quotes})
}

func isSlackPermalink(via string) bool {
	ref, err := parsePermalink(via)
	return err == nil && ref.ts != ""
}

func answeredFrom(from, via string) (kind, surface, name string) {
	if from == surfaceDashboard {
		return "Dashboard answer", "the drive dashboard", "the dashboard"
	}
	if isSlackPermalink(via) {
		return "Answer relayed", "Slack message", "Slack"
	}
	return "Board answer", "the cc-present board", "the board"
}

func (p *poller) answerPRCardElsewhere(ctx context.Context, id identity, r cardRef, waits string, m liveMessage, label, via, name string) (cardAnswerResult, error) {
	permalink := id.permalink(r.channel, r.ts, r.thread)
	if answers := m.Card.answers(); !slices.Contains(answers, label) {
		return cardAnswerResult{}, fmt.Errorf("%q is not one of PR card %q's answers %q", label, waits, answers)
	}
	if prior, done := p.cards.answer(r.channel, r.thread, waits); done {
		return cardAnswerResult{Already: true, Label: prior.Label, Other: prior.Other, At: prior.At}, nil
	}
	if len(id.Config.PRLinks.CardCommand) == 0 {
		return cardAnswerResult{}, fmt.Errorf("PR card %s cannot take an answer: [pr_links] card_command is not set", permalink)
	}
	at := p.now()
	card := offeredCard{ref: r, waits: waits, pr: m.Card.refIDs()[0]}
	line := "✓ *" + mrkdwnEscapes.Replace(label) + "* · answered on " + slackLink(via, name) + " " + clock(at, p.now())
	tap, won := p.claimPRCard(ctx, id, card, label, at, line, false, cardPress{"", "answered on " + via})
	if !won {
		return cardAnswerResult{}, fmt.Errorf("PR card %s did not take %q; the daemon log says why", permalink, label)
	}
	p.offAck(ctx, r, func(ctx context.Context) {
		if p.applyPRTap(ctx, id, r, tap) {
			p.answerCopies(ctx, id, r, label, true, at, "")
		}
	})
	return cardAnswerResult{Answered: true, Label: label, At: at}, nil
}

func (p *poller) showFold(ctx context.Context, id identity, r cardRef) (bool, error) {
	pages := p.cards.fold(r.channel, r.thread, r.ts, p.now())
	if len(pages) == 0 {
		return false, nil
	}
	api := p.newAPI(id.Token)
	for _, page := range pages {
		if err := checkBlocks(page); err != nil {
			return true, err
		}
		if _, _, err := api.PostMessageContext(ctx, r.channel, id.postOptions(cardExplainLabel, r.thread, slack.MsgOptionBlocks(page...))...); err != nil {
			return true, fmt.Errorf("post the rest of card %s: %w", r.ts, err)
		}
	}
	p.cards.markReply(r.channel, r.thread, r.ts, func(m *liveMessage) { m.Unfolded = true })
	_, err := p.cards.redraw(ctx, api, r.channel, r.thread, r.ts, p.now())
	return true, err
}

func (p *poller) markOption(ctx context.Context, id identity, r cardRef, line string) error {
	defer p.cards.markCopies(ctx, id, r, line)
	return p.drawTap(ctx, id, r, cardActionsBlock, line, p.cards.markReply(r.channel, r.thread, r.ts, func(m *liveMessage) { m.Tapped = line }))
}

func (p *poller) markAnswer(ctx context.Context, id identity, r cardRef, askID, line string) error {
	err := p.markOption(ctx, id, r, line)
	if err == nil {
		p.cards.answerDrawn(r.channel, r.thread, askID)
	}
	return err
}

func askedForMore(at, now time.Time) string {
	return "🔎 *You asked for more at " + clock(at, now) + ".* An explanation follows in this thread."
}

func (p *poller) markHint(ctx context.Context, id identity, r cardRef, line string) error {
	return p.drawTap(ctx, id, r, cardWaitBlock, line, p.cards.markReply(r.channel, r.thread, r.ts, func(m *liveMessage) { m.Hint = line }))
}

func (p *poller) drawTap(ctx context.Context, id identity, r cardRef, blockID, line string, tracked bool) error {
	if tracked {
		redrawn, err := p.cards.redraw(ctx, p.newAPI(id.Token), r.channel, r.thread, r.ts, p.now())
		if redrawn[r.ts] {
			return err
		}
		if err != nil {
			p.log.Printf("card %s: its redraw failed, so the tap is drawn on the post as Slack holds it: %v", r.ts, err)
		}
	}
	return p.confirmTap(ctx, id, r, blockID, line)
}

func (p *poller) redrawWithFreshPRLines(ctx context.Context, id identity, r cardRef) error {
	var asked []refID
	p.cards.markReply(r.channel, r.thread, r.ts, func(m *liveMessage) {
		for _, pr := range m.Card.allPRs() {
			if ref, ok := parseRef(pr.URL); ok {
				asked = append(asked, ref)
			}
		}
	})
	if len(asked) == 0 {
		return nil
	}
	provided, _, err := askPRCards(ctx, id, asked, true)
	if err != nil {
		return err
	}
	changed := false
	p.cards.markReply(r.channel, r.thread, r.ts, func(m *liveMessage) {
		for _, pr := range m.Card.allPRs() {
			ref, _ := parseRef(pr.URL)
			at := slices.IndexFunc(provided, func(c providedCard) bool {
				return c.Number == ref.Number && strings.EqualFold(c.Repo, ref.Owner+"/"+ref.Repo) && len(c.Card.PRs) > 0
			})
			if at < 0 {
				continue
			}
			fresh := pr.withLines(provided[at].Card.PRs[0])
			changed = changed || !reflect.DeepEqual(fresh, *pr)
			*pr = fresh
		}
	})
	if !changed {
		return nil
	}
	_, err = p.cards.redraw(ctx, p.newAPI(id.Token), r.channel, r.thread, r.ts, p.now())
	return err
}

func (p *poller) tapDrawn(r cardRef, tapped time.Time, err error) error {
	if err == nil {
		p.log.Printf("card %s/%s: tap drawn %s after it", r.thread, r.ts, p.now().Sub(tapped).Round(time.Second))
	}
	return err
}

func (p *poller) markAsk(ctx context.Context, id identity, a cardActionPush, k askTap) error {
	at := slackTime(a.ActionTS)
	if !k.expired(at) {
		if _, _, err := p.cards.claim(a.Channel, a.ThreadTS, k.ID, askAnswer{At: at, Label: k.Label, Undelivered: tapKey(a)}); err != nil {
			return err
		}
	}
	line := "✓ *" + mrkdwnEscapes.Replace(k.Label) + "* · answered " + clock(at, p.now())
	if k.expired(at) {
		line = "⌛ *" + mrkdwnEscapes.Replace(k.Label) + "* · expired " + clock(time.Unix(k.Expires, 0), p.now())
	}
	return p.drawTap(ctx, id, a.ref(), cardAskBlock+k.ID, line, true)
}

func (p *poller) confirmTap(ctx context.Context, id identity, r cardRef, blockID, line string) error {
	p.cards.forgetDrawn(r.channel, r.ts)
	return p.editTapped(ctx, id, r, func(text string, blocks []slack.Block) (string, []slack.Block) {
		if blockID == cardActionsBlock {
			if title, settled := settledMessage(blocks, line); settled != nil {
				return title, settled
			}
			if slices.ContainsFunc(blocks, func(b slack.Block) bool { return b.ID() == cardFoldedBlock }) {
				title := messageTitle(slack.Message{Msg: slack.Msg{Text: text, Blocks: slack.Blocks{BlockSet: blocks}}})
				return foldedCard(title, line)
			}
		}
		return text, tappedBlocks(blocks, blockID, line)
	})
}

func (p *poller) editTapped(ctx context.Context, id identity, r cardRef, edit func(text string, blocks []slack.Block) (string, []slack.Block)) error {
	api := p.newAPI(id.Token)
	msgs, _, _, err := api.GetConversationRepliesContext(ctx, &slack.GetConversationRepliesParameters{
		ChannelID: r.channel, Timestamp: r.thread, Oldest: r.ts, Latest: r.ts, Inclusive: true,
	})
	if err != nil {
		return fmt.Errorf("read the tapped card: %w", err)
	}
	for _, m := range msgs {
		if m.Timestamp != r.ts {
			continue
		}
		text, blocks := edit(m.Text, m.Blocks.BlockSet)
		if blocks == nil {
			return nil
		}
		return updateMessage(ctx, api, r.channel, r.ts, text, blocks)
	}
	return fmt.Errorf("card %s is gone from its thread", r.ts)
}

func settledMessage(blocks []slack.Block, line string) (string, []slack.Block) {
	if !slices.ContainsFunc(blocks, func(b slack.Block) bool { return b.ID() == cardActionsBlock }) {
		return "", nil
	}
	title := ""
	settled := make([]slack.Block, 0, len(blocks))
	for _, block := range blocks {
		if text, isTitle := cardTitle(block); isTitle {
			title = cmp.Or(headerEmoji.ReplaceAllString(text, ""), text)
			settled = append(settled, header(title))
			continue
		}
		if b, ok := block.(*slack.SectionBlock); ok && strings.HasPrefix(b.BlockID, cardAskBlock) && b.Accessory != nil {
			settled = append(settled, b)
		}
	}
	return title, append(settled, mrkdwn(cardTappedBlock+cardActionsBlock, line))
}

func outcomeLine(blocks []slack.Block) string {
	if at := slices.IndexFunc(blocks, func(b slack.Block) bool { return b.ID() == cardTappedBlock+cardActionsBlock }); at >= 0 {
		return strings.Join(blockTexts(slack.Blocks{BlockSet: blocks[at : at+1]}), "")
	}
	for _, block := range blocks {
		if b, ok := block.(*slack.SectionBlock); ok && b.BlockID == cardFoldedBlock && b.Text != nil {
			return foldedOutcome(b.Text.Text)
		}
	}
	return ""
}

func warnedBlocks(blocks []slack.Block, blockID, line string) []slack.Block {
	out := make([]slack.Block, 0, len(blocks)+1)
	warned := false
	for _, b := range blocks {
		switch b.ID() {
		case cardTappedBlock + blockID:
			continue
		case blockID:
			out = append(out, mrkdwn(cardTappedBlock+blockID, line))
			warned = true
		}
		out = append(out, b)
	}
	if !warned {
		return nil
	}
	return out
}

func tappedBlocks(blocks []slack.Block, blockID, line string) []slack.Block {
	out := make([]slack.Block, 0, len(blocks))
	tapped := false
	for _, b := range blocks {
		if blockID != cardWaitBlock && strings.HasSuffix(b.ID(), cardWaitBlock) {
			continue
		}
		if b.ID() != blockID && b.ID() != cardTappedBlock+blockID {
			out = append(out, b)
			continue
		}
		tapped = true
		out = append(out, mrkdwn(cardTappedBlock+blockID, line))
	}
	if !tapped {
		return nil
	}
	return out
}

func (p *poller) startApplying(card string) bool {
	p.applyingMu.Lock()
	defer p.applyingMu.Unlock()
	if p.applying[card] {
		return false
	}
	if p.applying == nil {
		p.applying = map[string]bool{}
	}
	p.applying[card] = true
	return true
}

func (p *poller) doneApplying(card string) {
	p.applyingMu.Lock()
	defer p.applyingMu.Unlock()
	delete(p.applying, card)
}
