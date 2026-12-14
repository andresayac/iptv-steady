package relay

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/events"
)

const (
	liveContentType = "video/mp2t"
	// tunerQueue is how many chunks a viewer may fall behind a channel before it is dropped, so that one slow viewer
	// never holds the others up.
	tunerQueue = 512
	// releaseWait bounds how long a stream waits for an idle channel to close and hand over its account's place.
	releaseWait = 2 * time.Second
)

var (
	errTooSlow    = errors.New("viewer fell too far behind the channel")
	errChannelEnd = errors.New("channel ended")
)

// channel relays one channel from one provider connection to every viewer tuned to it, and reconnects, on any account
// that has the channel, while one watches. After the last viewer leaves it lingers, for one who comes back.
type channel struct {
	playback
	key       string
	extension string
	since     time.Time
	// reconnecting is set while a lost connection is being replaced.
	reconnecting atomic.Bool
	ctx          context.Context
	cancel       context.CancelFunc
	done         chan struct{}

	// Kept by run alone.
	current      *Source
	flapping     bool
	episodeStart time.Time
	attempts     int
	packets      packets

	mu      sync.Mutex
	tuners  map[*tuner]struct{}
	backlog [][]byte
	queued  int
	// opened closes once the first connection is open, or has failed: then failure says why, or hls that the provider
	// answered a playlist.
	opened  chan struct{}
	playing bool
	failure error
	hls     bool
	ended   bool
	idle    *time.Timer
	account string
}

// tuner is one viewer's request for a channel.
type tuner struct {
	chunks chan []byte
	// ended closes when the channel ends or drops the viewer; err tells why.
	ended chan struct{}
	err   error
}

type channels struct {
	mu   sync.Mutex
	open map[string]*channel
}

// ServeLive relays a channel to a viewer, sharing one provider connection with everyone watching it.
func (e *Engine) ServeLive(w http.ResponseWriter, r *http.Request, viewer Viewer, media Media, extension string) {
	ctx, arrived := r.Context(), time.Now()
	c, t := e.tune(viewer, media, extension)
	defer c.leave(t)
	p := playback{engine: e, viewer: viewer, media: media}
	watch := e.startWatch(p, func(out *Watch) {
		out.Account, out.Viewers = c.servingAccount(), c.watchers()
		if c.reconnecting.Load() {
			out.State = stateNames[stateRecovering]
		}
	})
	defer func() { e.endWatch(watch, c.servingAccount()) }()
	select {
	case <-ctx.Done():
		return
	case <-c.opened:
	}
	c.mu.Lock()
	playing, hls, failure := c.playing, c.hls, c.failure
	c.mu.Unlock()
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	switch {
	case hls:
		e.ServeHLS(w, r, viewer, media, c.extension)
		return
	case !playing:
		p.record(events.Event{Kind: events.GaveUp, Detail: failure.Error()})
		http.Error(w, "no working source", http.StatusBadGateway)
		return
	}
	header.Set("Content-Type", liveContentType)
	w.WriteHeader(http.StatusOK)
	controller := http.NewResponseController(w)
	started := false
	for {
		select {
		case <-ctx.Done():
			return
		case chunk := <-t.chunks:
			if _, err := w.Write(chunk); err != nil {
				return
			}
			_ = controller.Flush()
			watch.sent.Add(int64(len(chunk)))
			if !started {
				started = true
				watch.state.Store(statePlaying)
				p.record(events.Event{Kind: events.Started, Account: c.servingAccount(), DowntimeMS: max(time.Since(arrived).Milliseconds(), 1)})
			}
		case <-t.ended:
			if errors.Is(t.err, errTooSlow) {
				return
			}
			// The viewer must see an error, not a clean end, so that its player tries again.
			panic(http.ErrAbortHandler)
		}
	}
}

// tune joins the viewer to the channel, opening it when nobody watches it. Viewers share a channel when they may use
// the same accounts, so that nobody plays from an account they may not use.
func (e *Engine) tune(viewer Viewer, media Media, extension string) (*channel, *tuner) {
	accounts := make([]string, 0, len(media.Sources))
	for _, source := range media.Sources {
		accounts = append(accounts, source.Account)
	}
	key := fmt.Sprintf("%d|%s|%s", media.TitleID, extension, strings.Join(slices.Compact(slices.Sorted(slices.Values(accounts))), ","))
	e.channels.mu.Lock()
	defer e.channels.mu.Unlock()
	if c := e.channels.open[key]; c != nil {
		if t := c.join(); t != nil {
			return c, t
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &channel{
		playback: playback{engine: e, viewer: viewer, media: media}, key: key, extension: extension, since: time.Now(), ctx: ctx, cancel: cancel,
		done: make(chan struct{}), tuners: map[*tuner]struct{}{}, opened: make(chan struct{}),
	}
	if e.channels.open == nil {
		e.channels.open = map[string]*channel{}
	}
	e.channels.open[key] = c
	t := c.join()
	go c.run()
	return c, t
}

// join adds a viewer, who first receives the backlog. It returns nil once the channel has ended.
func (c *channel) join() *tuner {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ended {
		return nil
	}
	if c.idle != nil {
		c.idle.Stop()
		c.idle = nil
	}
	t := &tuner{chunks: make(chan []byte, tunerQueue), ended: make(chan struct{})}
	for _, chunk := range c.backlog[max(len(c.backlog)-tunerQueue/2, 0):] {
		t.chunks <- chunk
	}
	c.tuners[t] = struct{}{}
	return t
}

// leave removes a viewer. The last one to leave lets the channel linger, then close.
func (c *channel) leave(t *tuner) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.tuners, t)
	if len(c.tuners) > 0 || c.ended || c.idle != nil {
		return
	}
	linger := c.engine.live.Linger
	if linger <= 0 || !c.playing {
		c.cancel()
		return
	}
	c.idle = time.AfterFunc(linger, func() {
		c.mu.Lock()
		empty := len(c.tuners) == 0
		c.mu.Unlock()
		if empty {
			c.cancel()
		}
	})
}

func (c *channel) servingAccount() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.account
}

// end closes the channel for every viewer, with the reason, and forgets it.
func (c *channel) end(err error) {
	c.mu.Lock()
	c.ended, c.failure = true, err
	if c.idle != nil {
		c.idle.Stop()
	}
	for t := range c.tuners {
		t.err = err
		close(t.ended)
	}
	clear(c.tuners)
	c.backlog, c.queued = nil, 0
	select {
	case <-c.opened:
	default:
		close(c.opened)
	}
	c.mu.Unlock()
	c.cancel()
	channels := &c.engine.channels
	channels.mu.Lock()
	if channels.open[c.key] == c {
		delete(channels.open, c.key)
	}
	channels.mu.Unlock()
	close(c.done)
}

func (c *channel) run() {
	up, err := c.connect()
	if err != nil {
		c.end(err)
		return
	}
	if up.isPlaylist() {
		c.mu.Lock()
		c.hls = true
		c.mu.Unlock()
		up.close()
		c.end(errChannelEnd)
		return
	}
	c.mu.Lock()
	c.playing = true
	close(c.opened)
	c.mu.Unlock()
	for {
		opened := time.Now()
		relayed, err := c.forward(up)
		up.close()
		c.recordServed(up.source.Account, relayed, 0)
		if c.ctx.Err() != nil || c.watchers() == 0 {
			c.end(errChannelEnd)
			return
		}
		c.record(events.Event{Kind: eventKindOf(err), Account: up.source.Account, Detail: err.Error()})
		c.noteDisconnect(time.Since(opened))
		c.packets.restart()
		began := time.Now()
		c.reconnecting.Store(true)
		up, err = c.connect()
		c.reconnecting.Store(false)
		if err != nil {
			if c.ctx.Err() == nil {
				c.record(events.Event{Kind: events.GaveUp, Detail: err.Error()})
			}
			c.end(err)
			return
		}
		c.record(events.Event{Kind: events.Recovered, Account: up.source.Account, DowntimeMS: time.Since(began).Milliseconds()})
	}
}

func (c *channel) watchers() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.tuners)
}

// noteDisconnect keeps one recovery budget across connections that die right after opening, so a dead channel cannot loop forever.
func (c *channel) noteDisconnect(lived time.Duration) {
	c.flapping = lived < c.engine.live.HealthyAfter
	if !c.flapping {
		c.episodeStart, c.attempts = time.Time{}, 0
	}
	if c.episodeStart.IsZero() {
		c.episodeStart = time.Now()
	}
}

func (c *channel) connect() (*upstream, error) {
	cfg := c.engine.live
	if c.episodeStart.IsZero() {
		c.episodeStart = time.Now()
	}
	deadline := c.episodeStart.Add(cfg.ReconnectBudget)
	answeredDead := map[Source]bool{}
	var last error = errNoSources
	for time.Now().Before(deadline) {
		order := c.candidates(answeredDead)
		if len(order) == 0 {
			break
		}
		if !sleep(c.ctx, delayFor(cfg.RetryDelays, c.attempts)) {
			return nil, c.ctx.Err()
		}
		source := order[c.attempts%len(order)]
		c.attempts++
		began := time.Now()
		up, err := c.engine.open(c.ctx, openRequest{
			kind: c.media.Kind, source: source, extension: c.extension,
			timeout: min(cfg.OpenTimeout, max(time.Until(deadline), time.Millisecond)), bufferSize: int(cfg.ChunkSize),
		})
		if err == nil {
			c.current = &up.source
			c.mu.Lock()
			c.account = up.source.Account
			c.mu.Unlock()
			return up, nil
		}
		if c.ctx.Err() != nil {
			return nil, c.ctx.Err()
		}
		c.record(openFailure(source, err, time.Since(began)))
		last = err
		if errors.Is(err, errDeadLink) {
			c.engine.markDead(c.media.Kind, source)
			answeredDead[source] = true
		}
	}
	return nil, last
}

// candidates leaves out sources that just answered as offline, unless the channel is already playing: then an error page can be a passing fault.
func (c *channel) candidates(answeredDead map[Source]bool) []Source {
	order := c.order()
	if c.current != nil {
		return order
	}
	return slices.DeleteFunc(order, func(source Source) bool { return answeredDead[source] })
}

// order leaves a source that keeps failing right after connecting for last.
func (c *channel) order() []Source {
	order := c.engine.ordered(c.media, c.current)
	if c.flapping && len(order) > 1 && order[0] == *c.current {
		return append(order[1:], order[0])
	}
	return order
}

func (c *channel) forward(up *upstream) (int64, error) {
	cfg := c.engine.live
	buffer := make([]byte, cfg.ChunkSize)
	var relayed int64
	for {
		n, err := up.read(buffer, cfg.StallTimeout)
		if n > 0 {
			relayed += int64(n)
			if whole := c.packets.whole(buffer[:n]); len(whole) > 0 {
				c.broadcast(whole)
			}
		}
		if err != nil {
			if c.ctx.Err() != nil {
				return relayed, c.ctx.Err()
			}
			return relayed, classifyRead(err)
		}
	}
}

// broadcast hands a chunk to every viewer and keeps the latest ones for viewers who tune in later.
func (c *channel) broadcast(chunk []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if limit := int(c.engine.live.Backlog); limit > 0 {
		c.backlog = append(c.backlog, chunk)
		c.queued += len(chunk)
		for c.queued > limit && len(c.backlog) > 1 {
			c.queued -= len(c.backlog[0])
			c.backlog[0] = nil
			c.backlog = c.backlog[1:]
		}
	}
	for t := range c.tuners {
		select {
		case t.chunks <- chunk:
		default:
			delete(c.tuners, t)
			t.err = errTooSlow
			close(t.ended)
		}
	}
}

// releaseIdle closes what holds one of an account's places for nobody: channels nobody watches, and movie sessions
// waiting for their player's next request. Another stream can then have the place; it waits a moment for them to let go.
func (e *Engine) releaseIdle(account string) {
	sessions := e.unkeepAll(account)
	var closing []*channel
	e.channels.mu.Lock()
	for _, c := range e.channels.open {
		c.mu.Lock()
		if len(c.tuners) == 0 && !c.ended && c.account == account {
			closing = append(closing, c)
		}
		c.mu.Unlock()
	}
	e.channels.mu.Unlock()
	timeout := time.NewTimer(releaseWait)
	defer timeout.Stop()
	for _, s := range sessions {
		s.stop()
		select {
		case <-s.pumped:
		case <-timeout.C:
			return
		}
	}
	for _, c := range closing {
		c.cancel()
		select {
		case <-c.done:
		case <-timeout.C:
			return
		}
	}
}
