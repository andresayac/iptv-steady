package relay

import (
	"context"
	"io"
	"slices"
	"sync"
	"time"
)

type roomState int

const (
	roomAvailable roomState = iota
	roomTimedOut
	roomCancelled
)

// queue is the read-ahead buffer between a provider and a viewer, bounded in bytes. It knows where its bytes sit in the
// file, and keeps up to keep of those already delivered, so that a request starting a little before the next byte can
// be served from it too.
type queue struct {
	limit int64
	keep  int64

	mu     sync.Mutex
	chunks [][]byte
	queued int64
	// at is the offset in the file of the next byte to deliver.
	at int64
	// behind holds the last bytes delivered, oldest first, the last of them ending at at.
	behind  [][]byte
	kept    int64
	done    bool
	err     error
	changed chan struct{}
}

func newQueue(limit, keep int64) *queue {
	return &queue{limit: limit, keep: keep, changed: make(chan struct{})}
}

func (q *queue) notify() {
	close(q.changed)
	q.changed = make(chan struct{})
}

// begin places the queue at the file's offset its first byte will have.
func (q *queue) begin(at int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.at = at
}

func (q *queue) push(chunk []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.chunks = append(q.chunks, chunk)
	q.queued += int64(len(chunk))
	q.notify()
}

func (q *queue) finish(err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.done, q.err = true, err
	q.notify()
}

// next is the offset in the file of the next byte to deliver.
func (q *queue) next() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.at
}

func (q *queue) buffered() int64 {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queued
}

// failed reports that the stream ended in an error, so nothing more comes.
func (q *queue) failed() bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.done && q.err != nil
}

// waitRoom blocks until the buffer can take more data. A timeout of zero waits indefinitely.
func (q *queue) waitRoom(ctx context.Context, timeout time.Duration) roomState {
	var expired <-chan time.Time
	if timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		expired = timer.C
	}
	for {
		q.mu.Lock()
		hasRoom, changed := q.queued < q.limit, q.changed
		q.mu.Unlock()
		if hasRoom {
			return roomAvailable
		}
		select {
		case <-ctx.Done():
			return roomCancelled
		case <-expired:
			return roomTimedOut
		case <-changed:
		}
	}
}

// pop returns the next bytes, at most most of them when most is above zero, io.EOF after a clean end, or the error the
// stream failed with.
func (q *queue) pop(ctx context.Context, most int64) ([]byte, error) {
	for {
		q.mu.Lock()
		if len(q.chunks) > 0 {
			chunk := q.chunks[0]
			if most > 0 && int64(len(chunk)) > most {
				chunk, q.chunks[0] = chunk[:most], chunk[most:]
			} else {
				q.chunks[0] = nil
				q.chunks = q.chunks[1:]
			}
			q.queued -= int64(len(chunk))
			q.at += int64(len(chunk))
			q.remember(chunk)
			q.notify()
			q.mu.Unlock()
			return chunk, nil
		}
		if q.done {
			err := q.err
			q.mu.Unlock()
			if err == nil {
				return nil, io.EOF
			}
			return nil, err
		}
		changed := q.changed
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-changed:
		}
	}
}

// remember keeps delivered bytes, dropping the oldest beyond keep. The caller holds mu.
func (q *queue) remember(chunk []byte) {
	if q.keep <= 0 {
		return
	}
	q.behind = append(q.behind, chunk)
	q.kept += int64(len(chunk))
	for q.kept > q.keep {
		oldest, excess := q.behind[0], q.kept-q.keep
		if int64(len(oldest)) > excess {
			q.behind[0] = oldest[excess:]
			q.kept -= excess
			break
		}
		q.behind[0] = nil
		q.behind = q.behind[1:]
		q.kept -= int64(len(oldest))
	}
}

// seek moves the next byte to deliver to offset, and reports false, changing nothing, when the queue holds neither that
// byte nor the one before it, or its stream failed.
func (q *queue) seek(offset int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.done && q.err != nil || offset < q.at-q.kept || offset > q.at+q.queued {
		return false
	}
	for offset < q.at {
		last := q.behind[len(q.behind)-1]
		take := min(int64(len(last)), q.at-offset)
		cut := int64(len(last)) - take
		if cut == 0 {
			q.behind[len(q.behind)-1] = nil
			q.behind = q.behind[:len(q.behind)-1]
		} else {
			q.behind[len(q.behind)-1] = last[:cut]
		}
		q.chunks = slices.Insert(q.chunks, 0, last[cut:])
		q.queued += take
		q.kept -= take
		q.at -= take
	}
	for offset > q.at {
		first := q.chunks[0]
		take := min(int64(len(first)), offset-q.at)
		if take == int64(len(first)) {
			q.chunks[0] = nil
			q.chunks = q.chunks[1:]
		} else {
			q.chunks[0] = first[take:]
		}
		q.queued -= take
		q.at += take
		q.remember(first[:take])
	}
	q.notify()
	return true
}
