package relay

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"iptv-steady/internal/events"
)

const (
	waitingToStart    = "waiting for the first data"
	waitingToContinue = "waiting for more data"
)

// fileSession serves one HTTP request for a movie or an episode. After start, its state belongs to the pump goroutine, except what the viewer side reads: queue, arrived, answered, firstByte and serving.
type fileSession struct {
	playback
	want      byteRange
	queue     *queue
	arrived   time.Time
	answered  time.Time
	firstByte int64
	serving   atomic.Pointer[Source]

	source      Source
	contentType string
	position    int64
	end         int64
	total       int64

	tail          []byte
	notIdentical  map[Source]bool
	episodeStart  time.Time
	attempts      int
	sinceRecovery int64
	gauge         reserveGauge
	replacedAt    time.Time
	// speed is what the last connection sent while the proxy only waited on it, zero when too short to tell.
	speed int64
	watch *watch
}

func (e *Engine) ServeFile(w http.ResponseWriter, r *http.Request, viewer Viewer, media Media) {
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	s := &fileSession{
		playback:     playback{engine: e, viewer: viewer, media: media},
		want:         parseRange(r.Header.Get("Range")),
		queue:        newQueue(int64(e.file.ReadAhead)),
		arrived:      time.Now(),
		notIdentical: map[Source]bool{},
		gauge:        reserveGauge{cfg: e.file.Reserve, window: e.file.SlowWindow},
	}
	s.watch = e.startWatch(s.playback, func(out *Watch) {
		out.Account, out.Buffered = s.servingAccount(), s.queue.buffered()
	})
	defer func() { e.endWatch(s.watch, s.servingAccount()) }()
	up, err := s.start(ctx)
	if err != nil {
		s.refuse(ctx, w, err)
		return
	}
	s.writeHeaders(w)
	if r.Method == http.MethodHead {
		up.close()
		return
	}
	pumped := make(chan struct{})
	go func() {
		defer close(pumped)
		s.pump(ctx, up)
	}()
	failed := s.deliver(ctx, w)
	cancel()
	<-pumped
	if failed {
		panic(http.ErrAbortHandler)
	}
}

func (s *fileSession) bindingKey() string {
	return fmt.Sprintf("%s|%s|%d", s.viewer.User, s.media.Kind, s.media.TitleID)
}

func (s *fileSession) start(ctx context.Context) (*upstream, error) {
	e := s.engine
	bound, isBound := e.bindings.Get(s.bindingKey())
	var preferred *Source
	if isBound {
		preferred = &bound.source
	}
	mustMatch := isBound && s.want.continuesFile()
	// After its passes, a start goes on while a copy only asked to wait, until busy_wait from the request.
	waitBusy := s.arrived.Add(e.pool.BusyWait())
	var last error = errNoSources
	for pass := 0; pass < e.file.OpenPasses || errors.Is(last, errBusy) && time.Now().Before(waitBusy); pass++ {
		if pass > 0 && !sleep(ctx, delayFor(e.file.RetryDelays, pass)) {
			return nil, ctx.Err()
		}
		extra := pass >= e.file.OpenPasses
		var candidates []Source
		for _, source := range e.ordered(s.media, preferred) {
			if mustMatch && e.holdsOtherFile(s.media.Kind, source, bound.total) || extra && e.isDead(s.media.Kind, source) {
				continue
			}
			candidates = append(candidates, source)
		}
		up, err := s.race(ctx, candidates, mustMatch, bound.total)
		if err == nil {
			s.adopt(up)
			return up, nil
		}
		if ctx.Err() != nil || errors.Is(err, errUnsatisfiable) {
			return nil, err
		}
		if !errors.Is(err, errNoSources) {
			last = err
		}
	}
	return nil, last
}

func (s *fileSession) firstRequest(source Source) openRequest {
	return openRequest{
		kind: s.media.Kind, source: source, extension: source.Extension,
		rangeHeader: s.want.header(), offset: s.want.start, suffix: s.want.suffix > 0,
		timeout: s.engine.file.OpenTimeout, bufferSize: int(s.engine.file.ChunkSize),
	}
}

// noteOpenFailure records, when the account is to blame, how long the attempt kept the viewer waiting.
func (s *fileSession) noteOpenFailure(source Source, err error, took time.Duration) {
	if errors.Is(err, errDeadLink) {
		s.engine.markDead(s.media.Kind, source)
	}
	s.record(openFailure(source, err, took))
}

func (s *fileSession) servingAccount() string {
	if source := s.serving.Load(); source != nil {
		return source.Account
	}
	return ""
}

func (s *fileSession) adopt(up *upstream) {
	s.source, s.contentType = up.source, up.contentType
	s.position, s.end, s.total = up.start, up.end, up.total
	s.firstByte = up.start
	s.watch.offset.Store(up.start)
	s.watch.total.Store(up.total)
	s.gauge.bitrate = filmBitrate(s.total, s.media.Length)
	s.serving.Store(&up.source)
	if s.want.end >= 0 && (s.end < 0 || s.want.end < s.end) {
		s.end = s.want.end
	}
	s.engine.bindings.Set(s.bindingKey(), binding{up.source, up.total}, s.engine.file.StickyTTL)
}

func (s *fileSession) refuse(ctx context.Context, w http.ResponseWriter, err error) {
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, errUnsatisfiable):
		http.Error(w, "range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
	default:
		s.record(events.Event{Kind: events.GaveUp, Detail: err.Error()})
		http.Error(w, "no working source", http.StatusBadGateway)
	}
}

func (s *fileSession) writeHeaders(w http.ResponseWriter) {
	header := w.Header()
	header.Set("Content-Type", s.resolvedContentType())
	header.Set("Accept-Ranges", "bytes")
	header.Set("Cache-Control", "no-store")
	if s.end >= 0 {
		header.Set("Content-Length", strconv.FormatInt(s.end-s.position+1, 10))
	}
	status := http.StatusOK
	if s.want.present && s.total >= 0 {
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", s.position, s.end, s.total))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
}

func (s *fileSession) resolvedContentType() string {
	if s.contentType != "" {
		return s.contentType
	}
	if guessed := mime.TypeByExtension("." + s.source.Extension); guessed != "" {
		return guessed
	}
	return "application/octet-stream"
}

// deliver writes buffered data to the viewer and reports whether the stream ended in failure.
func (s *fileSession) deliver(ctx context.Context, w http.ResponseWriter) bool {
	controller := http.NewResponseController(w)
	waiting, offset, activity := s.arrived, s.firstByte, waitingToStart
	for {
		chunk, err := s.queue.pop(ctx)
		s.noteWait(time.Since(waiting), offset, activity)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil {
			return ctx.Err() == nil
		}
		_ = controller.SetWriteDeadline(time.Now().Add(s.engine.file.ClientIdleTimeout))
		if _, err := w.Write(chunk); err != nil {
			return false
		}
		_ = controller.Flush()
		s.watch.sent.Add(int64(len(chunk)))
		s.watch.state.CompareAndSwap(stateStarting, statePlaying)
		if activity == waitingToStart && s.firstByte == 0 {
			s.record(events.Event{Kind: events.Started, Account: s.serving.Load().Account, DowntimeMS: max(time.Since(s.arrived).Milliseconds(), 1)})
		}
		waiting, offset, activity = time.Now(), offset+int64(len(chunk)), waitingToContinue
	}
}

func (s *fileSession) noteWait(waited time.Duration, offset int64, activity string) {
	if waited < s.engine.file.StarvedAfter {
		return
	}
	event := events.Event{Kind: events.Starved, Account: s.serving.Load().Account, Position: offset, DowntimeMS: waited.Milliseconds(), Detail: activity}
	if activity == waitingToStart {
		// Never zero, so that readers can tell it was measured.
		event.OpenMS = max((waited - s.answered.Sub(s.arrived)).Milliseconds(), 1)
	}
	s.record(event)
}

func (s *fileSession) pump(ctx context.Context, up *upstream) {
	for {
		from := s.position
		next, err := s.transfer(ctx, up)
		up.close()
		s.recordServed(up.source.Account, s.position-from, s.speed)
		if next != nil {
			s.takeOver(next)
			up = next.up
			continue
		}
		if err == nil || ctx.Err() != nil {
			s.queue.finish(ctx.Err())
			return
		}
		if up, err = s.recover(ctx, err); err != nil {
			s.queue.finish(err)
			return
		}
	}
}

func (s *fileSession) finished() bool {
	return s.end >= 0 && s.position > s.end
}

// slowDetector only counts time spent waiting on the provider, so a paused viewer never looks like a slow provider.
type slowDetector struct {
	window   time.Duration
	waited   time.Duration
	received int64
}

// add returns the provider's speed in bytes per second each time a window of waiting on it is complete.
func (d *slowDetector) add(received int, took time.Duration) (float64, bool) {
	d.waited += took
	d.received += int64(received)
	if d.waited < d.window {
		return 0, false
	}
	rate := float64(d.received) / d.waited.Seconds()
	d.waited, d.received = 0, 0
	return rate, true
}

const (
	// A provider's speed counts once it was measured this long, or over this much data, which a fast one sends at once.
	minFreeRunTime  = 2 * time.Second
	minFreeRunBytes = 16 << 20
)

// freeRun measures a provider while the read-ahead has room, so that the proxy only waits on it: from the first read of a
// connection until the read-ahead first fills. After that, what the provider sent meanwhile waits in the network and is
// read at any speed.
type freeRun struct {
	waited   time.Duration
	received int64
	over     bool
}

func (f *freeRun) add(received int, took time.Duration) {
	if !f.over {
		f.waited += took
		f.received += int64(received)
	}
}

// speed is in bytes per second, zero when the measure lasted too little to tell.
func (f *freeRun) speed() int64 {
	if f.waited <= 0 || f.waited < minFreeRunTime && f.received < minFreeRunBytes {
		return 0
	}
	return int64(float64(f.received) / f.waited.Seconds())
}

// transfer reads one connection into the read-ahead until the file ends or the connection fails. A connection opened
// beside a silent one that answered first is returned to play on.
func (s *fileSession) transfer(ctx context.Context, up *upstream) (*takeover, error) {
	cfg := s.engine.file
	buffer := make([]byte, cfg.ChunkSize)
	detector := slowDetector{window: cfg.SlowWindow}
	var run freeRun
	defer func() { s.speed = run.speed() }()
	s.gauge.restart(time.Now(), s.queue.buffered())
	for !s.finished() {
		if s.queue.buffered() >= s.queue.limit {
			run.over = true
		}
		switch s.queue.waitRoom(ctx, cfg.ParkAfter) {
		case roomTimedOut:
			return nil, errParked
		case roomCancelled:
			return nil, ctx.Err()
		}
		timeout := s.gauge.stallTimeout(s.queue.buffered(), cfg.StallTimeout)
		began := time.Now()
		n, next, err := s.readOrHedge(ctx, up, buffer, timeout)
		run.add(n, time.Since(began))
		if next != nil {
			return &takeover{up: next, silent: began}, nil
		}
		if n > 0 {
			s.accept(buffer[:n])
		}
		switch {
		case s.finished():
			return nil, nil
		case errors.Is(err, io.EOF) && s.end < 0:
			return nil, nil
		case err != nil:
			return nil, classifyRead(err)
		}
		if timeout <= cfg.StallTimeout {
			if rate, measured := detector.add(n, time.Since(began)); measured {
				if rate < float64(cfg.SlowMinRate) {
					return nil, errSlow
				}
				if err := s.shortOfFilm(rate); err != nil {
					return nil, err
				}
			}
		}
		if s.fellBehind(n) {
			return nil, errBehind
		}
	}
	return nil, nil
}

// shortOfFilm reports a provider whose speed, while the proxy waits on it, stays under min_supply of the film's bitrate
// with fewer than reserve.low seconds buffered. Like falling behind, it acts at most once per replace_cooldown.
func (s *fileSession) shortOfFilm(rate float64) error {
	reserve, need := s.engine.file.Reserve, s.gauge.bitrate
	if need <= 0 || rate >= reserve.MinSupply*need || s.gauge.seconds(s.queue.buffered()) >= reserve.Low.Seconds() || time.Since(s.replacedAt) < reserve.ReplaceCooldown {
		return nil
	}
	s.replacedAt = time.Now()
	return fmt.Errorf("%w: it sends %d KB/s and the film needs %d KB/s", errSlow, int(rate/1000), int(need/1000))
}

// fellBehind allows replacing a connection that cannot keep up with the viewer, at most once per cooldown so a slow provider is not hammered.
func (s *fileSession) fellBehind(received int) bool {
	if !s.gauge.observe(time.Now(), received, s.queue.buffered()) || time.Since(s.replacedAt) < s.engine.file.Reserve.ReplaceCooldown {
		return false
	}
	s.replacedAt = time.Now()
	return true
}

func classifyRead(err error) error {
	if errors.Is(err, errStalled) {
		return err
	}
	return fmt.Errorf("%w: %v", errDropped, err)
}

func (s *fileSession) accept(data []byte) {
	if s.end >= 0 {
		data = data[:min(int64(len(data)), s.end-s.position+1)]
	}
	s.queue.push(bytes.Clone(data))
	s.position += int64(len(data))
	s.rememberTail(data)
	s.sinceRecovery += int64(len(data))
	if !s.episodeStart.IsZero() && s.sinceRecovery >= int64(s.engine.file.ProgressBytes) {
		s.episodeStart, s.attempts = time.Time{}, 0
	}
}

func (s *fileSession) rememberTail(data []byte) {
	limit := int(s.engine.file.TailCheck)
	if len(data) >= limit {
		s.tail = append(s.tail[:0], data[len(data)-limit:]...)
		return
	}
	s.tail = append(s.tail, data...)
	if excess := len(s.tail) - limit; excess > 0 {
		s.tail = append(s.tail[:0], s.tail[excess:]...)
	}
}

func eventKindOf(cause error) events.Kind {
	switch {
	case errors.Is(cause, errStalled):
		return events.Stalled
	case errors.Is(cause, errSlow):
		return events.Slow
	case errors.Is(cause, errParked):
		return events.Parked
	}
	return events.Dropped
}

// recover reopens the stream at the exact next byte: first on the same copy, then on any copy proven to be the same file.
func (s *fileSession) recover(ctx context.Context, cause error) (*upstream, error) {
	cfg := s.engine.file
	s.watch.state.Store(stateRecovering)
	s.record(events.Event{Kind: eventKindOf(cause), Account: s.source.Account, Position: s.position, Buffered: s.queue.buffered(), Detail: cause.Error()})
	if errors.Is(cause, errParked) && s.queue.waitRoom(ctx, 0) != roomAvailable {
		return nil, ctx.Err()
	}
	began := time.Now()
	if s.episodeStart.IsZero() || errors.Is(cause, errParked) {
		s.episodeStart, s.attempts = began, 0
	}
	deadline := s.episodeStart.Add(cfg.RecoveryBudget)
	var last error = errNoSources
	for time.Now().Before(deadline) {
		source, found := s.nextRecoverySource(errors.Is(cause, errSlow))
		if !found {
			break
		}
		if !sleep(ctx, delayFor(cfg.RetryDelays, s.attempts)) {
			return nil, ctx.Err()
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		s.attempts++
		up, err := s.reopen(ctx, source, min(remaining, cfg.ReopenTimeout))
		if err == nil {
			s.resumed(up, cause, began)
			return up, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		last = err
		if errors.Is(err, errDifferentFile) {
			s.notIdentical[source] = true
		}
	}
	s.record(events.Event{Kind: events.GaveUp, Account: s.source.Account, Position: s.position, DowntimeMS: time.Since(began).Milliseconds(), Detail: last.Error()})
	return nil, fmt.Errorf("gave up after %s: %w", time.Since(began).Round(time.Millisecond), last)
}

// recoveryOrder retries the same copy first, except after slowness: a provider too slow for the film rarely gets faster
// on reconnecting, so identical copies on other accounts are tried before it.
func (s *fileSession) recoveryOrder(slow bool) []Source {
	same := slices.Repeat([]Source{s.source}, s.engine.file.RetriesPerCopy)
	var others []Source
	for _, source := range s.engine.ordered(s.media, nil) {
		if source != s.source && !s.notIdentical[source] && !s.engine.holdsOtherFile(s.media.Kind, source, s.total) {
			others = append(others, source)
		}
	}
	if slow {
		return append(others, same...)
	}
	return append(same, others...)
}

// nextRecoverySource advances across recoveries of one episode, so a copy that keeps failing right after reconnecting is left behind.
func (s *fileSession) nextRecoverySource(slow bool) (Source, bool) {
	order := s.recoveryOrder(slow)
	if len(order) == 0 {
		return Source{}, false
	}
	return order[s.attempts%len(order)], true
}

// resumeRequest asks a copy for the rest of the file from the next byte. Another copy also sends the bytes delivered just
// before it, to prove it holds the same file.
func (s *fileSession) resumeRequest(source Source, timeout time.Duration) openRequest {
	from := s.position
	if source != s.source {
		from -= int64(len(s.tail))
	}
	return openRequest{
		kind: s.media.Kind, source: source, extension: source.Extension,
		rangeHeader: rangeHeader(from, s.end), offset: from,
		timeout: timeout, bufferSize: int(s.engine.file.ChunkSize),
	}
}

func (s *fileSession) reopen(ctx context.Context, source Source, timeout time.Duration) (*upstream, error) {
	same := source == s.source
	up, err := s.engine.open(ctx, s.resumeRequest(source, timeout))
	if err != nil {
		return nil, err
	}
	if s.total >= 0 && up.total != s.total {
		up.close()
		return nil, errDifferentFile
	}
	if !same {
		if err := s.verifyTail(up, timeout); err != nil {
			up.close()
			return nil, err
		}
	}
	return up, nil
}

// verifyTail proves another account's file is byte-identical by comparing the data delivered just before the resume point.
func (s *fileSession) verifyTail(up *upstream, timeout time.Duration) error {
	if len(s.tail) == 0 {
		return nil
	}
	received := make([]byte, len(s.tail))
	if err := up.readFull(received, timeout); err != nil {
		return err
	}
	if !bytes.Equal(received, s.tail) {
		return errDifferentFile
	}
	return nil
}

func (s *fileSession) resumed(up *upstream, cause error, began time.Time) {
	s.watch.state.Store(statePlaying)
	if up.source != s.source {
		s.record(events.Event{Kind: events.SwitchedCopy, Account: up.source.Account, Position: s.position, Detail: "from " + s.source.Account})
		s.source, s.attempts = up.source, 0
		s.serving.Store(&up.source)
		s.engine.bindings.Set(s.bindingKey(), binding{up.source, s.total}, s.engine.file.StickyTTL)
	}
	s.sinceRecovery = 0
	if !errors.Is(cause, errParked) {
		s.record(events.Event{Kind: events.Recovered, Account: up.source.Account, Position: s.position, Buffered: s.queue.buffered(), DowntimeMS: time.Since(began).Milliseconds()})
	}
}
