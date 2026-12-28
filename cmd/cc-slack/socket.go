package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	socketPingEvery  = 60 * time.Second
	socketMinBackoff = time.Second
	socketMaxBackoff = 60 * time.Second
	userHeader       = "X-Cc-Slack-User"
	pingFrame        = "ping"
	pongFrame        = "pong"
	maxErrorBytes    = 500

	socketNoIdentity = "not logged in"
	socketPostOnly   = "post-only: this host takes no taps"
	socketConnecting = "connecting"
	socketConnected  = "connected"
)

var slackTSPattern = regexp.MustCompile(`^\d{10}\.\d{6}$`)

type socketPush struct {
	Type         string          `json:"type"`
	Seq          string          `json:"seq"`
	EventType    string          `json:"event_type"`
	EventPayload json.RawMessage `json:"event_payload"`
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > maxErrorBytes {
		return s[:maxErrorBytes] + "…"
	}
	return s
}

func socketFrames(p *poller, r *replayCursor) func(ctx context.Context, id identity, frame []byte) error {
	return func(ctx context.Context, id identity, frame []byte) error {
		if string(frame) == pongFrame {
			return nil
		}
		var push socketPush
		if err := json.Unmarshal(frame, &push); err != nil {
			p.log.Printf("socket frame %q: not a push: %v", clip(string(frame)), err)
			return nil
		}
		if push.Type != "" {
			r.caughtUp(push.Seq)
			if p.rooms != nil {
				p.rooms.caughtUp()
			}
			p.wake()
			return nil
		}
		switch push.EventType {
		case nudgeEventType:
			var n messageNudge
			if err := json.Unmarshal(push.EventPayload, &n); err != nil {
				return fmt.Errorf("decode nudge %q: %w", clip(string(frame)), err)
			}
			if e, ok := nudgeEvent(id, n); ok {
				if err := p.transport.keep(ctx, id, e); err != nil {
					return err
				}
			}
			affected := p.cache.nudged(ctx, n)
			if p.rooms != nil {
				p.rooms.nudged(n, affected)
			}
			p.nudged(n)
			r.nudged(n.Seq)
			p.wake()
			return nil
		case reactionEventType:
			var reaction reactionPush
			if err := json.Unmarshal(push.EventPayload, &reaction); err != nil {
				return fmt.Errorf("decode reaction %q: %w", clip(string(frame)), err)
			}
			if err := p.transport.keep(ctx, id, reactionEvent(id, reaction)); err != nil {
				return err
			}
			r.nudged(reaction.Seq)
			return nil
		case tapEventType:
			var tap cardActionPush
			if err := json.Unmarshal(push.EventPayload, &tap); err != nil {
				return fmt.Errorf("decode tap %q: %w", clip(string(frame)), err)
			}
			if err := p.transport.keep(ctx, id, tapEvent(id, tap)); err != nil {
				return err
			}
			r.nudged(tap.Seq)
			return nil
		case cardActionEventType:
			var action cardActionPush
			if err := json.Unmarshal(push.EventPayload, &action); err != nil {
				return fmt.Errorf("decode card action %q: %w", clip(string(frame)), err)
			}
			return p.pressed(ctx, id, r, action)
		}
		p.log.Printf("socket frame: ignoring event_type %q", push.EventType)
		return nil
	}
}

func (p *poller) pressed(ctx context.Context, id identity, r *replayCursor, action cardActionPush) error {
	if err := p.transport.keep(ctx, id, tapEvent(id, action)); err != nil {
		return err
	}
	card := action.Channel + "/" + action.MessageTS
	press := card + "/" + action.ActionID + "/" + action.Value
	if !p.startApplying(press) {
		p.log.Printf("card action %s on %s: dropped: a tap on the card is still applying", action.ActionID, action.MessageTS)
		r.nudged(action.Seq)
		return nil
	}
	p.taps.run(context.WithoutCancel(ctx), card, func(ctx context.Context) {
		defer p.doneApplying(press)
		if err := p.cardAction(ctx, id, action); err != nil {
			p.log.Printf("card action %s on %s: %v", action.ActionID, action.MessageTS, err)
			return
		}
		r.nudged(action.Seq)
	})
	return nil
}

type socketClient struct {
	plane      plane
	onFrame    func(ctx context.Context, id identity, frame []byte) error
	hello      func() ([]byte, error)
	pingEvery  time.Duration
	minBackoff time.Duration
	maxBackoff time.Duration
	jitter     func() float64
	wakeCh     chan struct{}
	log        *log.Logger

	mu     sync.Mutex
	cancel context.CancelFunc
	state  string
}

func (c *socketClient) restart() {
	c.mu.Lock()
	if c.cancel != nil {
		c.cancel()
	}
	c.mu.Unlock()
	select {
	case c.wakeCh <- struct{}{}:
	default:
	}
}

func (c *socketClient) status() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *socketClient) setState(state string) {
	c.mu.Lock()
	c.state = state
	c.mu.Unlock()
}

func (c *socketClient) run(ctx context.Context) {
	backoff := c.minBackoff
	for {
		id, err := loadIdentity(ctx, c.plane.DB())
		var wait time.Duration
		switch {
		case errors.Is(err, errNoIdentity):
			c.setState(socketNoIdentity)
		case err != nil:
			c.log.Printf("socket: %v", err)
			wait = backoff
		case id.SocketURL == "":
			c.setState(socketPostOnly)
		default:
			connected, err := c.connect(ctx, id)
			if ctx.Err() != nil {
				return
			}
			if connected {
				backoff = c.minBackoff
			}
			c.setState("disconnected: " + err.Error())
			wait = time.Duration(float64(backoff) * (1 + jitterFraction*c.jitter()))
			backoff = min(2*backoff, c.maxBackoff)
			c.log.Printf("socket: disconnected: %v; reconnecting in %s", err, wait.Round(time.Millisecond))
		}
		if !c.sleep(ctx, wait) {
			return
		}
	}
}

func (c *socketClient) sleep(ctx context.Context, wait time.Duration) bool {
	var due <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		due = timer.C
	}
	select {
	case <-ctx.Done():
		return false
	case <-c.wakeCh:
	case <-due:
	}
	return true
}

func (c *socketClient) connect(parent context.Context, id identity) (bool, error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	c.mu.Lock()
	c.cancel = cancel
	c.state = socketConnecting
	c.mu.Unlock()
	conn, resp, err := websocket.Dial(ctx, id.SocketURL, &websocket.DialOptions{HTTPHeader: http.Header{
		"Authorization": {"Bearer " + id.Token},
		userHeader:      {id.UserID},
	}})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		return false, fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.CloseNow() }()
	hello, err := c.hello()
	if err != nil {
		return true, fmt.Errorf("hello: %w", err)
	}
	c.setState(socketConnected)
	c.log.Printf("socket: connected as %s", id.UserID)
	var pinger sync.WaitGroup
	pinger.Go(func() { c.ping(ctx, cancel, conn) })
	defer func() {
		cancel()
		pinger.Wait()
	}()
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		return true, fmt.Errorf("hello: %w", err)
	}
	for {
		_, frame, err := conn.Read(ctx)
		if err != nil {
			return true, fmt.Errorf("read: %w", err)
		}
		if err := c.onFrame(ctx, id, frame); err != nil {
			c.log.Printf("socket frame: %v", err)
		}
	}
}

func (c *socketClient) ping(ctx context.Context, cancel context.CancelFunc, conn *websocket.Conn) {
	ticker := time.NewTicker(c.pingEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := conn.Write(ctx, websocket.MessageText, []byte(pingFrame)); err != nil {
				c.log.Printf("socket ping: %v", err)
				cancel()
				return
			}
		}
	}
}
