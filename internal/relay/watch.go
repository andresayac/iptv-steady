package relay

import (
	"cmp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/events"
)

// What a viewer's request is doing.
const (
	stateStarting = iota
	statePlaying
	stateRecovering
)

var stateNames = [...]string{stateStarting: "starting", statePlaying: "playing", stateRecovering: "recovering"}

// Watch is a viewer's request while it lasts, as the admin panel shows it.
type Watch struct {
	ID      uint64    `json:"id"`
	User    string    `json:"user"`
	Player  string    `json:"player"`
	Media   string    `json:"media"`
	TitleID int64     `json:"title_id"`
	Title   string    `json:"title"`
	Since   time.Time `json:"since"`
	State   string    `json:"state"`
	Account string    `json:"account,omitempty"`
	// Sent is what the viewer received.
	Sent int64 `json:"sent"`
	// Buffered is, for a file, what was read ahead for the viewer.
	Buffered int64 `json:"buffered"`
	// Offset and Total place a file request: the byte it started at and the file's size, -1 when unknown.
	Offset int64 `json:"offset"`
	Total  int64 `json:"total"`
	// Viewers is, for a channel, how many share its provider connection.
	Viewers int `json:"viewers,omitempty"`
}

// ChannelState is a channel open at a provider, as the admin panel shows it.
type ChannelState struct {
	TitleID   int64     `json:"title_id"`
	Title     string    `json:"title"`
	Extension string    `json:"extension"`
	Account   string    `json:"account,omitempty"`
	Since     time.Time `json:"since"`
	Viewers   int       `json:"viewers"`
	// Lingering is an open connection nobody watches, kept for a viewer who comes back.
	Lingering bool `json:"lingering"`
}

type watch struct {
	playback
	id     uint64
	since  time.Time
	state  atomic.Int32
	sent   atomic.Int64
	offset atomic.Int64
	total  atomic.Int64
	// describe adds what the request's own kind knows: its account, read-ahead or audience.
	describe func(*Watch)
	// note is what the request asked for, as its watched event tells. Only the request's own goroutine uses it.
	note string
}

type watching struct {
	mu   sync.Mutex
	last uint64
	open map[uint64]*watch
}

// startWatch registers a viewer's request until endWatch.
func (e *Engine) startWatch(p playback, describe func(*Watch)) *watch {
	w := &watch{playback: p, since: time.Now(), describe: describe}
	w.offset.Store(-1)
	w.total.Store(-1)
	e.watching.mu.Lock()
	defer e.watching.mu.Unlock()
	if e.watching.open == nil {
		e.watching.open = map[uint64]*watch{}
	}
	e.watching.last++
	w.id = e.watching.last
	e.watching.open[w.id] = w
	return w
}

// endWatch forgets the request and records what its viewer received.
func (e *Engine) endWatch(w *watch, account string) {
	e.watching.mu.Lock()
	delete(e.watching.open, w.id)
	e.watching.mu.Unlock()
	if sent := w.sent.Load(); sent > 0 {
		w.record(events.Event{
			Kind: events.Watched, Account: account, Bytes: sent, DurationMS: time.Since(w.since).Milliseconds(),
			Position: max(w.offset.Load(), 0), Detail: w.note,
		})
	}
}

// Watching lists the viewers' requests in progress, oldest first.
func (e *Engine) Watching() []Watch {
	e.watching.mu.Lock()
	open := make([]*watch, 0, len(e.watching.open))
	for _, w := range e.watching.open {
		open = append(open, w)
	}
	e.watching.mu.Unlock()
	out := make([]Watch, 0, len(open))
	for _, w := range open {
		snapshot := Watch{
			ID: w.id, User: w.viewer.User, Player: w.viewer.Player, Media: string(w.media.Kind), TitleID: w.media.TitleID,
			Title: w.media.Title, Since: w.since.UTC(), State: stateNames[w.state.Load()], Sent: w.sent.Load(),
			Offset: w.offset.Load(), Total: w.total.Load(),
		}
		if w.describe != nil {
			w.describe(&snapshot)
		}
		out = append(out, snapshot)
	}
	slices.SortFunc(out, func(a, b Watch) int { return cmp.Compare(a.ID, b.ID) })
	return out
}

// Channels lists the channels open at a provider, with or without viewers.
func (e *Engine) Channels() []ChannelState {
	e.channels.mu.Lock()
	open := make([]*channel, 0, len(e.channels.open))
	for _, c := range e.channels.open {
		open = append(open, c)
	}
	e.channels.mu.Unlock()
	out := make([]ChannelState, 0, len(open))
	for _, c := range open {
		c.mu.Lock()
		state := ChannelState{
			TitleID: c.media.TitleID, Title: c.media.Title, Extension: c.extension, Account: c.account, Since: c.since.UTC(),
			Viewers: len(c.tuners), Lingering: len(c.tuners) == 0 && c.playing && !c.ended,
		}
		c.mu.Unlock()
		out = append(out, state)
	}
	slices.SortFunc(out, func(a, b ChannelState) int { return a.Since.Compare(b.Since) })
	return out
}
