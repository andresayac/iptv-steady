package relay

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"iptv-steady/internal/events"
)

var errHedgeUnwanted = errors.New("the silent connection sent again")

// hedge is a second connection to the copy playing, opened at the next byte while the first one is silent and the viewer
// is about to wait. Whichever sends first plays on, and the other is closed.
type hedge struct {
	cancel context.CancelFunc
	// answer receives exactly one answer from the opening.
	answer chan hedgeAnswer

	mu       sync.Mutex
	launched bool
	// unwanted is set once the read on the silent connection returned without the hedge: then it never opens, or is
	// closed if it already did.
	unwanted bool
}

type hedgeAnswer struct {
	up  *upstream
	err error
}

// takeover is the connection a hedge opened, which answered before the silent one sent again.
type takeover struct {
	up *upstream
	// silent is when the old connection was last asked for data.
	silent time.Time
}

// hedgeAfter is how long a connection may be silent before a second one opens beside it, or zero for none. A hedge is
// only worth a second connection when the viewer is about to wait, the account has a place to spare, and the silence
// would not end the connection first.
func (s *fileSession) hedgeAfter(up *upstream, timeout time.Duration) time.Duration {
	reserve := s.engine.file.Reserve
	after := reserve.HedgeAfter
	if after <= 0 || after >= timeout || up.body.Buffered() > 0 || s.gauge.seconds(s.queue.buffered()) >= reserve.Empty.Seconds() {
		return 0
	}
	if !s.engine.available(s.media.Kind, s.source) {
		return 0
	}
	return after
}

// readOrHedge reads from the connection playing. When it stays silent for hedgeAfter, the same copy opens again beside it
// at the next byte, and the first of the two to answer plays on: next is the new connection when it won.
func (s *fileSession) readOrHedge(ctx context.Context, up *upstream, buffer []byte, timeout time.Duration) (int, *upstream, error) {
	after := s.hedgeAfter(up, timeout)
	if after <= 0 {
		n, err := up.read(buffer, timeout)
		return n, nil, err
	}
	h := s.startHedge(ctx, up, after)
	n, err := up.read(buffer, timeout)
	answer := h.settle(n > 0 || err == nil)
	if answer.up != nil {
		return 0, answer.up, nil
	}
	return n, nil, err
}

func (s *fileSession) startHedge(ctx context.Context, silent *upstream, after time.Duration) *hedge {
	opening, cancel := context.WithCancel(ctx)
	h := &hedge{cancel: cancel, answer: make(chan hedgeAnswer, 1)}
	request := s.resumeRequest(s.source, s.engine.file.ReopenTimeout)
	kind, total, engine := s.media.Kind, s.total, s.engine
	go func() {
		timer := time.NewTimer(after)
		defer timer.Stop()
		select {
		case <-opening.Done():
			h.answer <- hedgeAnswer{err: opening.Err()}
			return
		case <-timer.C:
		}
		h.mu.Lock()
		if h.unwanted || !engine.available(kind, request.source) {
			h.mu.Unlock()
			h.answer <- hedgeAnswer{err: errHedgeUnwanted}
			return
		}
		h.launched = true
		h.mu.Unlock()
		up, err := engine.open(opening, request)
		if err == nil && total >= 0 && up.total != total {
			up.close()
			up, err = nil, errDifferentFile
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		switch {
		case err != nil:
		case h.unwanted:
			up.close()
			up, err = nil, errHedgeUnwanted
		default:
			// The read waiting on the silent connection returns at once.
			silent.expire()
		}
		h.answer <- hedgeAnswer{up: up, err: err}
	}()
	return h
}

// settle is called once the read on the silent connection returned. A connection that sent again plays on, and the
// hedge is dropped. One that failed waits for the hedge, when it was opening: it is the reconnection.
func (h *hedge) settle(sentAgain bool) hedgeAnswer {
	h.mu.Lock()
	launched := h.launched
	if sentAgain || !launched {
		h.unwanted = true
	}
	h.mu.Unlock()
	if sentAgain || !launched {
		h.drop()
		return hedgeAnswer{}
	}
	answer := <-h.answer
	if answer.up == nil {
		h.cancel()
	}
	// The context of a hedge that won lives on in its connection, until the session ends.
	return answer
}

// drop stops the hedge and closes its connection if it opened anyway. When the hedge won the race with the read, the
// silent connection was expired: its next read reports a stall, and the usual recovery reopens it at the exact byte.
func (h *hedge) drop() {
	h.cancel()
	go func() {
		if answer := <-h.answer; answer.up != nil {
			answer.up.close()
		}
	}()
}

// takeOver plays on from the connection opened beside the silent one.
func (s *fileSession) takeOver(t *takeover) {
	silent := time.Since(t.silent)
	s.record(events.Event{
		Kind: events.Stalled, Account: s.source.Account, Position: s.position, Buffered: s.queue.buffered(),
		Detail: fmt.Sprintf("silent for %s; a connection opened beside it answered first", silent.Round(time.Millisecond)),
	})
	if s.episodeStart.IsZero() {
		s.episodeStart, s.attempts = t.silent, 0
	}
	s.attempts++
	s.resumed(t.up, errStalled, t.silent)
}
