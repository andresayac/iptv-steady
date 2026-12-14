package relay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/events"
	"iptv-steady/internal/xtream"
)

var (
	errStalled       = errors.New("provider stopped sending data")
	errSlow          = errors.New("provider is too slow")
	errBehind        = fmt.Errorf("%w: it supplies less than the viewer consumes", errSlow)
	errDropped       = errors.New("provider closed the connection early")
	errParked        = errors.New("upstream released while the viewer is paused")
	errDeadLink      = errors.New("link is dead")
	errRejected      = errors.New("provider rejected the request")
	errBusy          = errors.New("provider is busy for now")
	errUnreachable   = errors.New("provider is unreachable")
	errUnsatisfiable = errors.New("requested range is not satisfiable")
	errRangeIgnored  = errors.New("provider ignored the requested range")
	errDifferentFile = errors.New("copy is not the same file")
	errNoSources     = errors.New("no source available")
	errClientGone    = errors.New("viewer disconnected")
)

const (
	sniffBytes = 16
	// busyFor is how long an account that said it is busy is left alone when it does not say how long.
	busyFor = 2 * time.Second
	// maxBusyFor bounds what a provider can ask for in Retry-After.
	maxBusyFor = time.Minute
	// statusBandwidthExceeded is what some panels answer when an account uses more than it is allowed.
	statusBandwidthExceeded = 509
)

var (
	contentRange   = regexp.MustCompile(`^bytes (\d+)-(\d+)/(\d+|\*)$`)
	playlistHeader = []byte("#EXTM3U")
)

type openRequest struct {
	kind      xtream.Kind
	source    Source
	extension string
	// address is asked instead of the stream's own when set: a playlist or segment an HLS playlist listed.
	address     string
	rangeHeader string
	offset      int64
	suffix      bool
	timeout     time.Duration
	bufferSize  int
}

// upstream is one open connection to a provider, holding one of the account's connection slots.
type upstream struct {
	source      Source
	body        *bufio.Reader
	closer      io.Closer
	contentType string
	// location is where the provider answered from, after its redirects.
	location *url.URL
	start    int64
	end      int64
	total    int64

	cancel  context.CancelFunc
	release func()
	timer   *time.Timer
	expired atomic.Bool
	// retryAfter is how long a provider that said it is busy asked to wait.
	retryAfter time.Duration
}

func (u *upstream) expire() {
	u.expired.Store(true)
	u.cancel()
}

func (u *upstream) close() {
	u.timer.Stop()
	u.cancel()
	if u.closer != nil {
		u.closer.Close()
	}
	u.release()
}

func (u *upstream) read(buffer []byte, stall time.Duration) (int, error) {
	u.timer.Reset(stall)
	n, err := u.body.Read(buffer)
	u.timer.Stop()
	if err != nil && u.expired.Load() {
		return n, errStalled
	}
	return n, err
}

func (u *upstream) readFull(buffer []byte, limit time.Duration) error {
	u.timer.Reset(limit)
	_, err := io.ReadFull(u.body, buffer)
	u.timer.Stop()
	if err != nil && u.expired.Load() {
		return errStalled
	}
	return err
}

// isPlaylist reports whether the provider answered an HLS playlist, which can happen even for a .ts request.
func (u *upstream) isPlaylist() bool {
	head, _ := u.body.Peek(len(playlistHeader))
	return bytes.Equal(head, playlistHeader)
}

func (e *Engine) open(ctx context.Context, request openRequest) (*upstream, error) {
	account := e.pool.Get(request.source.Account)
	if account == nil {
		return nil, errNoSources
	}
	// A channel nobody watches gives its place up, and a connection the account would refuse for a moment only waits for
	// it, rather than being refused and asked again.
	if account.Full() {
		e.releaseIdle(account.Name)
	}
	if !account.Wait(ctx, e.pool.BusyWait()) && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	attempt, cancel := context.WithCancel(ctx)
	u := &upstream{source: request.source, cancel: cancel, release: account.Acquire(request.kind == xtream.Live)}
	u.timer = time.AfterFunc(request.timeout, u.expire)
	err := u.connect(attempt, e.pool, account, request)
	if err != nil {
		u.close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		switch {
		case errors.Is(err, errBusy):
			account.MarkBusy(u.retryAfter)
		case countsAgainstAccount(err):
			account.Failed()
		}
		return nil, err
	}
	u.timer.Stop()
	account.Succeeded()
	e.rememberSize(request.kind, request.source, u.total)
	return u, nil
}

// countsAgainstAccount tells the failures that say something is wrong with the account, rather than with a link or a
// request, or than a provider asking to wait.
func countsAgainstAccount(err error) bool {
	return !errors.Is(err, errDeadLink) && !errors.Is(err, errUnsatisfiable) && !errors.Is(err, errRangeIgnored) && !errors.Is(err, errBusy)
}

// chargesAccount tells the failures whose wait the ranking puts down to the account: a provider asking to wait is not
// broken, but a viewer waited on it all the same.
func chargesAccount(err error) bool {
	return (countsAgainstAccount(err) || errors.Is(err, errBusy)) && !errors.Is(err, errDifferentFile)
}

// openFailure is the event for an attempt to open a copy that failed after took.
func openFailure(source Source, err error, took time.Duration) events.Event {
	event := events.Event{Kind: events.Rejected, Account: source.Account, Detail: err.Error()}
	if errors.Is(err, errDeadLink) {
		event.Kind = events.DeadLink
	}
	if chargesAccount(err) {
		event.DowntimeMS = max(took.Milliseconds(), 1)
	}
	return event
}

// retryAfter reads the wait a busy provider asks for, in seconds or as a date, bounded.
func retryAfter(header string, now time.Time) time.Duration {
	if header == "" {
		return busyFor
	}
	var wait time.Duration
	if seconds, err := strconv.Atoi(strings.TrimSpace(header)); err == nil {
		wait = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(header); err == nil {
		wait = at.Sub(now)
	} else {
		return busyFor
	}
	return min(max(wait, 0), maxBusyFor)
}

func (u *upstream) connect(ctx context.Context, pool *accounts.Pool, account *accounts.Account, request openRequest) error {
	target := request.address
	if target == "" {
		target = account.Client().StreamURL(request.kind, request.source.ID, request.extension)
	}
	outgoing, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return account.Client().Sanitize(err)
	}
	outgoing.Header.Set("User-Agent", pool.UserAgent())
	if request.rangeHeader != "" {
		outgoing.Header.Set("Range", request.rangeHeader)
	}
	response, err := pool.StreamClient().Do(outgoing)
	if err != nil {
		if u.expired.Load() {
			return errStalled
		}
		return fmt.Errorf("%w: %v", errUnreachable, account.Client().Sanitize(err))
	}
	u.closer = response.Body
	u.location = response.Request.URL
	if err := u.describe(response, request); err != nil {
		return err
	}
	u.body = bufio.NewReaderSize(response.Body, request.bufferSize)
	head, _ := u.body.Peek(sniffBytes)
	if u.expired.Load() {
		return errStalled
	}
	u.contentType = response.Header.Get("Content-Type")
	if len(head) == 0 && request.kind == xtream.Live {
		// An offline channel answers a page; one that answers nothing is most often an account at its limit.
		u.retryAfter = busyFor
		return fmt.Errorf("%w: it answered nothing", errBusy)
	}
	// Some providers send a channel's playlist as plain text: it is still a playlist, not an error page.
	if request.kind == xtream.Live && bytes.HasPrefix(head, playlistHeader) {
		return nil
	}
	if isErrorBody(head, u.contentType) {
		return errDeadLink
	}
	return nil
}

func (u *upstream) describe(response *http.Response, request openRequest) error {
	switch response.StatusCode {
	case http.StatusOK:
		if request.offset > 0 || request.suffix {
			return errRangeIgnored
		}
		u.total, u.end = -1, -1
		if response.ContentLength >= 0 {
			u.total, u.end = response.ContentLength, response.ContentLength-1
		}
		return nil
	case http.StatusPartialContent:
		return u.describePartial(response.Header.Get("Content-Range"), request)
	case http.StatusNotFound, http.StatusGone:
		return errDeadLink
	case http.StatusRequestedRangeNotSatisfiable:
		return errUnsatisfiable
	case http.StatusTooManyRequests, http.StatusServiceUnavailable, statusBandwidthExceeded:
		u.retryAfter = retryAfter(response.Header.Get("Retry-After"), time.Now())
		return fmt.Errorf("%w: HTTP %d", errBusy, response.StatusCode)
	}
	return fmt.Errorf("%w: HTTP %d", errRejected, response.StatusCode)
}

func (u *upstream) describePartial(header string, request openRequest) error {
	match := contentRange.FindStringSubmatch(header)
	if match == nil {
		return errRangeIgnored
	}
	u.start, _ = strconv.ParseInt(match[1], 10, 64)
	u.end, _ = strconv.ParseInt(match[2], 10, 64)
	u.total = -1
	if match[3] != "*" {
		u.total, _ = strconv.ParseInt(match[3], 10, 64)
	}
	if !request.suffix && u.start != request.offset {
		return errRangeIgnored
	}
	return nil
}

func isMediaHeader(head []byte) bool {
	switch {
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
	case len(head) >= 4 && bytes.Equal(head[:4], []byte{0x1a, 0x45, 0xdf, 0xa3}):
	case len(head) >= 4 && string(head[:4]) == "RIFF":
	case len(head) >= 3 && string(head[:3]) == "FLV":
	case len(head) >= 4 && bytes.Equal(head[:3], []byte{0, 0, 1}) && head[3] >= 0xb0:
	case len(head) >= 1 && head[0] == 0x47:
	default:
		return false
	}
	return true
}

func isErrorBody(head []byte, contentType string) bool {
	if len(head) == 0 {
		return true
	}
	if isMediaHeader(head) {
		return false
	}
	kind := strings.ToLower(contentType)
	return strings.Contains(kind, "html") || strings.Contains(kind, "json") || strings.HasPrefix(kind, "text/plain")
}
