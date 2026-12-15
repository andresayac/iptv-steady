// Package testkit provides a scriptable fake Xtream panel for fault-injection tests.
package testkit

import (
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	Username = "provider-user"
	Password = "provider-secret"

	writeStep         = 8 << 10
	crawlEvery        = 100 * time.Millisecond
	gapLasts          = 400 * time.Millisecond
	lateBy            = 400 * time.Millisecond
	trickleEvery      = 20 * time.Millisecond
	livePacket        = 188
	livePackets       = 7
	liveEvery         = 2 * time.Millisecond
	tsSync       byte = 0x47
)

type FaultKind int

const (
	// Stall keeps the connection open and silent once the offset is reached.
	Stall FaultKind = iota + 1
	// Cut drops the connection once the offset is reached.
	Cut
	// Status answers an HTTP error instead of the file.
	Status
	// EmptyBody answers 200 with an empty HTML body, as dead links on real panels do.
	EmptyBody
	// Trickle sends almost nothing once the offset is reached.
	Trickle
	// Crawl keeps sending at a modest pace once the offset is reached, slower than playback but not dead.
	Crawl
	// Gap goes silent for a moment once the offset is reached, then continues normally.
	Gap
	// ErrorPage answers 200 with an HTML page, as offline channels on real panels do.
	ErrorPage
	// Playlist answers an HLS playlist instead of a transport stream.
	Playlist
	// Late answers only after a while, then normally.
	Late
)

type Fault struct {
	Kind FaultKind
	At   int64
	Code int
	// RetryAfter is sent with a Status answer when set.
	RetryAfter string
	// Lasts is how long a Gap stays silent or a Late answer waits, when set.
	Lasts time.Duration
}

func (f Fault) lasts(otherwise time.Duration) time.Duration {
	if f.Lasts > 0 {
		return f.Lasts
	}
	return otherwise
}

type Request struct {
	Path  string
	Range string
}

type asset struct {
	content []byte
	live    bool
	// serve answers in place of a file or channel, unless a fault strikes.
	serve  func(http.ResponseWriter, *http.Request)
	queued []Fault
	always *Fault
}

// Panel is a fake provider. Faults are consumed one per request, unless set with Always.
type Panel struct {
	server *httptest.Server

	mu     sync.Mutex
	assets map[string]*asset
	lists  map[string]string
	series map[string]string
	// seriesAsked counts get_series_info requests by series id.
	seriesAsked map[string]int
	guide       string
	limit       int
	active      int
	lag         time.Duration
	requests    []Request
	broken      bool
	expired     bool
	inUse       int
}

func NewPanel(t testing.TB) *Panel {
	p := &Panel{assets: map[string]*asset{}, lists: map[string]string{}, series: map[string]string{}, seriesAsked: map[string]int{}}
	p.server = httptest.NewServer(p)
	t.Cleanup(p.Close)
	return p
}

func (p *Panel) URL() string { return p.server.URL }

func (p *Panel) Close() {
	p.server.CloseClientConnections()
	p.server.Close()
}

func Content(size int) []byte {
	content := make([]byte, size)
	_, _ = rand.NewChaCha8([32]byte{7}).Read(content)
	return content
}

func streamPath(segment, id, extension string) string {
	return fmt.Sprintf("/%s/%s/%s/%s.%s", segment, Username, Password, id, extension)
}

func (p *Panel) add(path string, item *asset) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.assets[path] = item
	return path
}

func (p *Panel) AddMovie(id, extension string, content []byte) string {
	return p.add(streamPath("movie", id, extension), &asset{content: content})
}

func (p *Panel) AddEpisode(id, extension string, content []byte) string {
	return p.add(streamPath("series", id, extension), &asset{content: content})
}

func (p *Panel) AddChannel(id string) string {
	return p.add(streamPath("live", id, "ts"), &asset{live: true})
}

// HLSChannel is a channel a panel offers as HLS only.
type HLSChannel struct {
	// Segments are what its playlist lists, in order.
	Segments [][]byte
	// Key is the key its playlist names.
	Key []byte
	// Paths are where the panel serves its playlists, segments and key, credentials included.
	Paths []string
}

// AddHLSChannel offers a channel as HLS only. Asked for as .m3u8 it redirects to a playlist elsewhere, as real panels do,
// and asked for as .ts it answers a playlist too. The playlists name the provider's credentials, list a segment by a
// relative address and another by a full one, and name a key by an absolute path.
func (p *Panel) AddHLSChannel(id string) HLSChannel {
	session := fmt.Sprintf("/hlsr/session-token/%s/%s/%s", Username, Password, id)
	key := fmt.Sprintf("/keys/%s/%s/%s.key", Username, Password, id)
	channel := HLSChannel{Segments: [][]byte{liveContent(3), liveContent(5)}, Key: Content(16)}
	text := func(body string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/x-mpegURL")
			fmt.Fprint(w, body)
		}
	}
	binary := func(content []byte, kind string) func(http.ResponseWriter, *http.Request) {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", kind)
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			_, _ = w.Write(content)
		}
	}
	media := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n" +
		fmt.Sprintf("#EXT-X-KEY:METHOD=AES-128,URI=\"%s\",IV=0x1\n", key) +
		"#EXTINF:2.0,\nseg1.ts\n" +
		fmt.Sprintf("#EXTINF:2.0,\n%s%s/low/seg2.ts\n", p.URL(), session)
	served := map[string]func(http.ResponseWriter, *http.Request){
		streamPath("live", id, "m3u8"): func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, p.URL()+session+"/master.m3u8", http.StatusFound)
		},
		streamPath("live", id, "ts"): text(fmt.Sprintf("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\n%s/low/index.m3u8\n", session)),
		session + "/master.m3u8":     text("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nlow/index.m3u8\n"),
		session + "/low/index.m3u8":  text(media),
		session + "/low/seg1.ts":     binary(channel.Segments[0], "video/mp2t"),
		session + "/low/seg2.ts":     binary(channel.Segments[1], "video/mp2t"),
		key:                          binary(channel.Key, "application/octet-stream"),
	}
	for path, serve := range served {
		p.add(path, &asset{serve: serve})
		channel.Paths = append(channel.Paths, path)
	}
	return channel
}

func liveContent(packets int) []byte {
	content := Content(livePacket * packets)
	for i := 0; i < len(content); i += livePacket {
		content[i] = tsSync
	}
	return content
}

func (p *Panel) Inject(path string, faults ...Fault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.assets[path].queued = append(p.assets[path].queued, faults...)
}

func (p *Panel) Always(path string, fault Fault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.assets[path].always = &fault
}

func (p *Panel) Heal(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.assets[path].always, p.assets[path].queued = nil, nil
}

func (p *Panel) SetList(action, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lists[action] = body
}

func (p *Panel) SetSeries(id, body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.series[id] = body
}

// SeriesAsked counts the times a series' details were asked for.
func (p *Panel) SeriesAsked(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.seriesAsked[id]
}

// SetGuide makes xmltv.php answer 200 with this body, as real panels do even when it is an error
// page. Without a guide it answers 404.
func (p *Panel) SetGuide(body string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.guide = body
}

// SetBroken makes the API answer 500, as a provider outage does.
func (p *Panel) SetBroken(broken bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.broken = broken
}

// SetExpired makes the status check report the login as expired.
func (p *Panel) SetExpired(expired bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.expired = expired
}

// SetInUse makes the status check report this many of the account's three connections in use elsewhere.
func (p *Panel) SetInUse(connections int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inUse = connections
}

// SetLimit makes the panel refuse streams beyond this many at once.
func (p *Panel) SetLimit(limit int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.limit = limit
}

// SetReleaseLag makes the panel count a stream against its limit for this long after it ends, as real panels do.
func (p *Panel) SetReleaseLag(lag time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lag = lag
}

func (p *Panel) Active() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.active
}

func (p *Panel) Requests(path string) []Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []Request
	for _, request := range p.requests {
		if request.Path == path {
			out = append(out, request)
		}
	}
	return out
}

func (p *Panel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/player_api.php":
		p.serveAPI(w, r)
		return
	case "/xmltv.php":
		p.serveGuide(w, r)
		return
	}
	item, fault, allowed := p.admit(r)
	if !allowed {
		http.Error(w, "too many connections", http.StatusForbidden)
		return
	}
	defer p.leave()
	switch {
	case item == nil:
		http.NotFound(w, r)
	case item.serve != nil && fault.Kind == 0:
		item.serve(w, r)
	case item.serve != nil:
		serveLive(w, r, fault)
	case item.live:
		serveLive(w, r, fault)
	default:
		serveFile(w, r, item.content, fault)
	}
}

func (p *Panel) admit(r *http.Request) (*asset, Fault, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, Request{r.URL.Path, r.Header.Get("Range")})
	if p.limit > 0 && p.active >= p.limit {
		return nil, Fault{}, false
	}
	p.active++
	item := p.assets[r.URL.Path]
	var fault Fault
	switch {
	case item == nil:
	case len(item.queued) > 0:
		fault, item.queued = item.queued[0], item.queued[1:]
	case item.always != nil:
		fault = *item.always
	}
	return item, fault, true
}

func (p *Panel) leave() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lag > 0 {
		time.AfterFunc(p.lag, func() {
			p.mu.Lock()
			defer p.mu.Unlock()
			p.active--
		})
		return
	}
	p.active--
}

func (p *Panel) serveAPI(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	broken, expired, inUse, action := p.broken, p.expired, p.inUse, r.URL.Query().Get("action")
	list, listed := p.lists[action]
	series := p.series[r.URL.Query().Get("series_id")]
	if action == "get_series_info" {
		p.seriesAsked[r.URL.Query().Get("series_id")]++
	}
	p.mu.Unlock()
	switch {
	case broken:
		http.Error(w, "outage", http.StatusInternalServerError)
	case action == "" && expired:
		fmt.Fprint(w, `{"user_info":{"auth":1,"status":"Expired","exp_date":"1000000000","active_cons":"0","max_connections":"3"}}`)
	case action == "":
		fmt.Fprintf(w, `{"user_info":{"auth":1,"status":"Active","exp_date":"1900000000","active_cons":"%d","max_connections":"3"}}`, inUse)
	case action == "get_series_info":
		fmt.Fprint(w, series)
	case listed:
		fmt.Fprint(w, list)
	case action == "get_vod_info":
		fmt.Fprint(w, `{"info":{"plot":"a plot"},"movie_data":{}}`)
	default:
		fmt.Fprint(w, `[]`)
	}
}

func (p *Panel) serveGuide(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	guide := p.guide
	p.mu.Unlock()
	if guide == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	fmt.Fprint(w, guide)
}

func parseRange(header string, size int64) (start, end int64, partial, valid bool) {
	spec, found := strings.CutPrefix(header, "bytes=")
	if !found {
		return 0, size - 1, false, true
	}
	first, last, _ := strings.Cut(spec, "-")
	if first == "" {
		suffix, _ := strconv.ParseInt(last, 10, 64)
		return max(size-suffix, 0), size - 1, true, true
	}
	start, _ = strconv.ParseInt(first, 10, 64)
	end = size - 1
	if last != "" {
		end, _ = strconv.ParseInt(last, 10, 64)
		end = min(end, size-1)
	}
	return start, end, true, start < size
}

func flush(w http.ResponseWriter) {
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
}

func serveFile(w http.ResponseWriter, r *http.Request, content []byte, fault Fault) {
	if fault.Kind == Late {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(fault.lasts(lateBy)):
		}
		fault = Fault{}
	}
	size := int64(len(content))
	start, end, partial, valid := parseRange(r.Header.Get("Range"), size)
	if !valid {
		w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
		return
	}
	switch fault.Kind {
	case Status:
		if fault.RetryAfter != "" {
			w.Header().Set("Retry-After", fault.RetryAfter)
		}
		w.WriteHeader(fault.Code)
		return
	case EmptyBody:
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		return
	}
	header := w.Header()
	header.Set("Content-Type", "video/mp4")
	header.Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	status := http.StatusOK
	if partial {
		header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, size))
		status = http.StatusPartialContent
	}
	w.WriteHeader(status)
	stopAt := end + 1
	faulted := fault.Kind != 0 && fault.At >= start && fault.At <= end
	if faulted {
		stopAt = fault.At
	}
	for position := start; position < stopAt; {
		next := min(position+writeStep, stopAt)
		if _, err := w.Write(content[position:next]); err != nil {
			return
		}
		flush(w)
		position = next
	}
	if faulted {
		misbehave(w, r, content[stopAt:end+1], fault)
	}
}

func misbehave(w http.ResponseWriter, r *http.Request, rest []byte, fault Fault) {
	switch fault.Kind {
	case Stall:
		flush(w)
		<-r.Context().Done()
	case Cut:
		panic(http.ErrAbortHandler)
	case Trickle:
		for _, b := range rest {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(trickleEvery):
			}
			if _, err := w.Write([]byte{b}); err != nil {
				return
			}
			flush(w)
		}
	case Crawl:
		for len(rest) > 0 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(crawlEvery):
			}
			step := min(writeStep, len(rest))
			if _, err := w.Write(rest[:step]); err != nil {
				return
			}
			flush(w)
			rest = rest[step:]
		}
	case Gap:
		select {
		case <-r.Context().Done():
			return
		case <-time.After(fault.lasts(gapLasts)):
		}
		for len(rest) > 0 {
			step := min(writeStep, len(rest))
			if _, err := w.Write(rest[:step]); err != nil {
				return
			}
			flush(w)
			rest = rest[step:]
		}
	}
}

func serveLive(w http.ResponseWriter, r *http.Request, fault Fault) {
	switch fault.Kind {
	case Status:
		if fault.RetryAfter != "" {
			w.Header().Set("Retry-After", fault.RetryAfter)
		}
		w.WriteHeader(fault.Code)
		return
	case EmptyBody:
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		return
	case ErrorPage:
		w.Header().Set("Content-Type", "text/html; charset=UTF-8")
		fmt.Fprint(w, "<html><head><title>Channel offline</title></head></html>")
		return
	case Playlist:
		w.Header().Set("Content-Type", "application/x-mpegURL")
		fmt.Fprint(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000\nlow/index.m3u8\n")
		return
	}
	block := make([]byte, livePacket*livePackets)
	for i := 0; i < len(block); i += livePacket {
		block[i] = tsSync
	}
	w.Header().Set("Content-Type", "video/mp2t")
	w.WriteHeader(http.StatusOK)
	var sent int64
	for r.Context().Err() == nil {
		next := block
		if fault.Kind != 0 && sent+int64(len(block)) > fault.At {
			// The fault strikes at its exact byte, which can be inside a packet.
			next = block[:max(fault.At-sent, 0)]
		}
		if _, err := w.Write(next); err != nil {
			return
		}
		flush(w)
		sent += int64(len(next))
		if len(next) < len(block) {
			misbehave(w, r, nil, fault)
			return
		}
		time.Sleep(liveEvery)
	}
}
