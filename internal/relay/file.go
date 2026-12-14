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
	"strings"
	"sync/atomic"
	"time"

	"iptv-steady/internal/events"
)

const (
	waitingToStart    = "waiting for the first data"
	waitingToContinue = "waiting for more data"
	// keptBehind is how much of what it delivered a session holds on to while it waits for the player's next request.
	// A player that closes a request loses what was still on its way, and asks for it again.
	keptBehind = 8 << 20
	// noteLimit bounds what a request's watched event repeats of the range it asked for.
	noteLimit = 64
)

// fileSession is one provider stream of a movie or an episode, read ahead for its viewer, serving one request at a time.
// With file.linger it outlives the request that opened it: it stays open, still reading ahead, and the player's next
// request for the same title plays on from it when it asks for a byte the session holds. After start, its state belongs
// to the pump goroutine, except what the viewer side reads: queue, serving and watch, and what start set for good:
// contentType, end and total.
type fileSession struct {
	playback
	// want is the range the request that opened the session asked for.
	want     byteRange
	queue    *queue
	arrived  time.Time
	answered time.Time
	serving  atomic.Pointer[Source]
	// watch is the request the session serves, nil while it waits for the next one.
	watch atomic.Pointer[watch]
	// life ends with the session: its pump stops and its connection closes.
	life   context.Context
	stop   context.CancelFunc
	pumped chan struct{}
	key    string
	// idle closes the session when no request takes it in time. The engine's kept.mu guards it.
	idle *time.Timer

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
}

// fileRequest is one viewer request for a movie or an episode.
type fileRequest struct {
	want    byteRange
	arrived time.Time
	// answered is when the account that answered was asked: the rest of the wait went on accounts that failed before it.
	answered time.Time
	first    int64
	// last is the last byte the request receives, -1 for the end of the file.
	last int64
	// kept is set when a session kept from an earlier request serves it.
	kept  bool
	watch *watch
}

func (e *Engine) ServeFile(w http.ResponseWriter, r *http.Request, viewer Viewer, media Media) {
	request := &fileRequest{want: parseRange(r.Header.Get("Range")), arrived: time.Now()}
	s := e.takeKept(viewer, media, request.want)
	if s != nil {
		request.kept, request.answered = true, request.arrived
	} else {
		s = e.newFileSession(viewer, media, request)
	}
	request.watch = e.startWatch(playback{engine: e, viewer: viewer, media: media}, func(out *Watch) {
		out.Account, out.Buffered = s.servingAccount(), s.queue.buffered()
	})
	request.watch.note = requestNote(r.Header.Get("Range"), request.kept)
	defer func() { e.endWatch(request.watch, s.servingAccount()) }()
	if !request.kept {
		up, err := s.open(r.Context())
		if err != nil {
			s.stop()
			s.refuse(r.Context(), w, err)
			return
		}
		s.adopt(up)
		request.answered = s.answered
		if r.Method == http.MethodHead && e.file.Linger <= 0 {
			up.close()
			s.stop()
			s.attach(request)
			s.writeHeaders(w, request)
			return
		}
		go s.run(up)
	}
	s.attach(request)
	s.writeHeaders(w, request)
	failed := r.Method != http.MethodHead && s.deliver(r.Context(), w, request)
	e.release(s, request)
	if failed {
		panic(http.ErrAbortHandler)
	}
}

func (e *Engine) newFileSession(viewer Viewer, media Media, request *fileRequest) *fileSession {
	var keep int64
	if e.file.Linger > 0 {
		keep = keptBehind
	}
	life, stop := context.WithCancel(context.Background())
	return &fileSession{
		playback:     playback{engine: e, viewer: viewer, media: media},
		want:         request.want,
		queue:        newQueue(int64(e.file.ReadAhead), keep),
		arrived:      request.arrived,
		life:         life,
		stop:         stop,
		pumped:       make(chan struct{}),
		key:          keptKey(viewer, media),
		notIdentical: map[Source]bool{},
		gauge:        reserveGauge{cfg: e.file.Reserve, window: e.file.SlowWindow},
	}
}

// requestNote is what a request asked for, and whether a kept session served it, as its watched event tells.
func requestNote(header string, kept bool) string {
	note := strings.TrimSpace(header)
	if len(note) > noteLimit {
		note = note[:noteLimit]
	}
	if note == "" {
		note = "the whole file"
	}
	if kept {
		note += ", on a kept connection"
	}
	return note
}

func (s *fileSession) bindingKey() string {
	return fmt.Sprintf("%s|%s|%d", s.viewer.User, s.media.Kind, s.media.TitleID)
}

// open starts the session at the first byte its request asks for. Its connections belong to the session, so that they
// can outlive the request, but a request that ends before one answers ends the session.
func (s *fileSession) open(request context.Context) (*upstream, error) {
	abort := context.AfterFunc(request, s.stop)
	up, err := s.start(s.life)
	if !abort() {
		if err == nil {
			up.close()
		}
		return nil, request.Err()
	}
	return up, err
}

// run reads the provider into the read-ahead until the session ends.
func (s *fileSession) run(up *upstream) {
	defer close(s.pumped)
	s.pump(s.life, up)
}

// close ends the session and waits for its pump to let go of its connection.
func (s *fileSession) close() {
	s.stop()
	<-s.pumped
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
	header := s.want.header()
	if s.engine.file.Linger > 0 && s.want.present && s.want.suffix == 0 {
		// A session that outlives its request reads on past the end the player asked for, for the player's next request.
		header = rangeHeader(s.want.start, -1)
	}
	return openRequest{
		kind: s.media.Kind, source: source, extension: source.Extension,
		rangeHeader: header, offset: s.want.start, suffix: s.want.suffix > 0,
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
	s.source, s.contentType = up.source, contentTypeOf(up)
	s.position, s.end, s.total = up.start, up.end, up.total
	if s.engine.file.Linger <= 0 && s.want.end >= 0 && (s.end < 0 || s.want.end < s.end) {
		// Nothing reads past the end the request asked for when the session ends with it.
		s.end = s.want.end
	}
	s.queue.begin(up.start)
	s.gauge.bitrate = filmBitrate(s.total, s.media.Length)
	s.serving.Store(&up.source)
	s.engine.bindings.Set(s.bindingKey(), binding{up.source, up.total}, s.engine.file.StickyTTL)
}

// attach makes the session serve a request, from the queue's next byte to the last byte the request asks for.
func (s *fileSession) attach(request *fileRequest) {
	request.first, request.last = s.queue.next(), s.end
	if want := request.want; want.end >= 0 && (request.last < 0 || want.end < request.last) {
		request.last = want.end
	}
	request.watch.offset.Store(request.first)
	request.watch.total.Store(s.total)
	s.watch.Store(request.watch)
}

// offsetOf is the first byte a request asks for, and false when the session cannot tell it or the file has no such byte.
func (s *fileSession) offsetOf(want byteRange) (int64, bool) {
	switch {
	case !want.present:
		return 0, true
	case want.suffix > 0:
		return max(s.total-want.suffix, 0), s.total >= 0
	}
	return want.start, s.total < 0 || want.start < s.total
}

// release ends a request. With file.linger the session waits for the player's next request, unless its stream failed.
func (e *Engine) release(s *fileSession, request *fileRequest) {
	s.watch.CompareAndSwap(request.watch, nil)
	if e.file.Linger <= 0 || s.queue.failed() {
		s.close()
		return
	}
	e.keep(s)
}

// setState shows what the session does on the request it serves, if any.
func (s *fileSession) setState(state int32) {
	if w := s.watch.Load(); w != nil {
		w.state.Store(state)
	}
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

func (s *fileSession) writeHeaders(w http.ResponseWriter, request *fileRequest) {
	header := w.Header()
	header.Set("Content-Type", s.contentType)
	header.Set("Accept-Ranges", "bytes")
	header.Set("Cache-Control", "no-store")
	if request.last >= 0 {
		header.Set("Content-Length", strconv.FormatInt(request.last-request.first+1, 10))
	}
	status := http.StatusOK
	if request.want.present && s.total >= 0 {
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", request.first, request.last, s.total))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
}

func contentTypeOf(up *upstream) string {
	if up.contentType != "" {
		return up.contentType
	}
	if guessed := mime.TypeByExtension("." + up.source.Extension); guessed != "" {
		return guessed
	}
	return "application/octet-stream"
}

// deliver writes buffered data to the viewer up to the request's last byte, and reports whether the stream ended in
// failure.
func (s *fileSession) deliver(ctx context.Context, w http.ResponseWriter, request *fileRequest) bool {
	controller := http.NewResponseController(w)
	waiting, offset, activity := request.arrived, request.first, waitingToStart
	for request.last < 0 || offset <= request.last {
		var most int64
		if request.last >= 0 {
			most = request.last - offset + 1
		}
		chunk, err := s.queue.pop(ctx, most)
		s.noteWait(request, time.Since(waiting), offset, activity)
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
		request.watch.sent.Add(int64(len(chunk)))
		request.watch.state.CompareAndSwap(stateStarting, statePlaying)
		// A request a kept session serves goes on with a start already timed.
		if activity == waitingToStart && request.first == 0 && !request.kept {
			s.record(events.Event{Kind: events.Started, Account: s.serving.Load().Account, DowntimeMS: max(time.Since(request.arrived).Milliseconds(), 1)})
		}
		waiting, offset, activity = time.Now(), offset+int64(len(chunk)), waitingToContinue
	}
	return false
}

func (s *fileSession) noteWait(request *fileRequest, waited time.Duration, offset int64, activity string) {
	if waited < s.engine.file.StarvedAfter {
		return
	}
	event := events.Event{Kind: events.Starved, Account: s.serving.Load().Account, Position: offset, DowntimeMS: waited.Milliseconds(), Detail: activity}
	if activity == waitingToStart {
		// Never zero, so that readers can tell it was measured.
		event.OpenMS = max((waited - request.answered.Sub(request.arrived)).Milliseconds(), 1)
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
	s.setState(stateRecovering)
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
	s.setState(statePlaying)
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
