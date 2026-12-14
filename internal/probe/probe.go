// Package probe opens every account's copy of random titles and measures how each one plays, to show what choosing
// between copies could gain before the proxy is changed to do it.
package probe

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/xtream"
)

type Options struct {
	Titles int
	// Seed picks the titles; zero picks a new one.
	Seed uint64
	// Reading is how long each copy is read once it answers. Its first quarter is reported apart, to show whether a
	// provider speeds up once it is sending.
	Reading time.Duration
}

const (
	answerTimeout = 10 * time.Second
	infoTimeout   = 10 * time.Second
	// maxRead keeps a fast copy from downloading more than its speed needs to show: 20 s at about 25 Mbit/s.
	maxRead = 64 << 20
	// sampleBytes are compared at both ends of a file to tell whether two copies are the same file.
	sampleBytes = 64 << 10
	// smooth is the speed, over the copy's own bitrate, that leaves room for the bitrate's peaks.
	smooth    = 1.5
	minLength = time.Minute
	// tooSmall is a bitrate below any film, in bytes per second: a copy under it is a trailer or a broken file.
	tooSmall = 300_000 / 8
	// minLater is the least reading after the start that gives the rest of the reading a speed of its own.
	minLater = time.Second
)

var contentRange = regexp.MustCompile(`^bytes \d+-\d+/(\d+)$`)

// result is what one account's copy of a title showed.
type result struct {
	account string
	quality int
	length  time.Duration
	// borrowed is set when the running time came from another account's copy, its own provider having none.
	borrowed bool
	width    int
	height   int
	size     int64
	server   string
	answer   time.Duration
	// speed is over the whole reading; start and later split it at the end of its first quarter.
	speed   float64
	start   float64
	later   float64
	head    [sha256.Size]byte
	headed  bool
	tail    [sha256.Size]byte
	tailed  bool
	failure string
}

func (r *result) bitrate() float64 {
	if r.size <= 0 || r.length < minLength {
		return 0
	}
	return float64(r.size) / r.length.Seconds()
}

// kept is the speed the copy can be counted on for: the speed after the start when it is the lower one, since a provider
// that sends a burst and then slows down stalls the film once the burst has played.
func (r *result) kept() float64 {
	if r.later > 0 && r.later < r.speed {
		return r.later
	}
	return r.speed
}

// ratio is the kept speed over the copy's bitrate, zero when either is unknown.
func (r *result) ratio() float64 {
	if bitrate, speed := r.bitrate(), r.kept(); bitrate > 0 && speed > 0 {
		return speed / bitrate
	}
	return 0
}

// small is a copy far too small for its running time to be the film.
func (r *result) small() bool {
	bitrate := r.bitrate()
	return bitrate > 0 && bitrate < tooSmall
}

func (r *result) smooth() bool { return r.failure == "" && !r.small() && r.ratio() >= smooth }

func sameFile(a, b *result) bool {
	return a.failure == "" && b.failure == "" && a.size > 0 && a.size == b.size && a.headed && b.headed && a.head == b.head && a.tailed && b.tailed && a.tail == b.tail
}

type prober struct {
	pool    *accounts.Pool
	reading time.Duration
	// window is the start of the reading, whose speed is reported apart.
	window time.Duration
}

// Run probes random titles that more than one account holds, one copy at a time, and writes what each copy showed.
func Run(ctx context.Context, pool *accounts.Pool, current *catalog.Catalog, out io.Writer, options Options) error {
	if options.Reading <= 0 {
		return errors.New("the reading time must be positive")
	}
	if options.Seed == 0 {
		options.Seed = rand.Uint64()
	}
	titles := pick(current.Section(xtream.VOD), pool, options)
	if len(titles) == 0 {
		return errors.New("no movie is held by more than one account")
	}
	fmt.Fprintf(out, "Probing %d movies held by more than one account, one copy at a time. Seed %d: run again with -seed %d for the same movies.\n", len(titles), options.Seed, options.Seed)
	p := &prober{pool: pool, reading: options.Reading, window: options.Reading / 4}
	var probed []titleResult
	for at, title := range titles {
		results := p.title(ctx, title)
		if ctx.Err() != nil {
			break
		}
		probed = append(probed, titleResult{title, results})
		if err := writeTitle(out, at+1, len(titles), title, results, p.window); err != nil {
			return err
		}
	}
	return writeSummary(out, probed, pool, p.window)
}

type titleResult struct {
	title   *catalog.Title
	results []*result
}

// pick takes random titles with copies on at least two accounts this server knows.
func pick(section *catalog.Section, pool *accounts.Pool, options Options) []*catalog.Title {
	var held []*catalog.Title
	for _, title := range section.Titles {
		if len(firstCopies(title, pool)) > 1 {
			held = append(held, title)
		}
	}
	random := rand.New(rand.NewPCG(options.Seed, options.Seed))
	random.Shuffle(len(held), func(i, j int) { held[i], held[j] = held[j], held[i] })
	return held[:min(options.Titles, len(held))]
}

// firstCopies is the best copy of each account, in the catalog's order: quality first, then the accounts' order.
func firstCopies(title *catalog.Title, pool *accounts.Pool) []catalog.Copy {
	seen := map[string]bool{}
	var out []catalog.Copy
	for _, version := range title.Copies {
		if !seen[version.Account] && pool.Get(version.Account) != nil {
			seen[version.Account] = true
			out = append(out, version)
		}
	}
	return out
}

func (p *prober) title(ctx context.Context, title *catalog.Title) []*result {
	var results []*result
	for _, version := range firstCopies(title, p.pool) {
		if ctx.Err() != nil {
			break
		}
		results = append(results, p.copy(ctx, p.pool.Get(version.Account), version))
	}
	borrowLengths(results)
	return results
}

// borrowLengths gives a copy whose provider has no running time the one of another copy of the same movie: of the same
// file first, whose running time is exact, then of any.
func borrowLengths(results []*result) {
	for _, r := range results {
		if r.failure != "" || r.length >= minLength {
			continue
		}
		var lender *result
		for _, other := range results {
			if other == r || other.borrowed || other.length < minLength {
				continue
			}
			if sameFile(r, other) {
				lender = other
				break
			}
			if lender == nil {
				lender = other
			}
		}
		if lender != nil {
			r.length, r.borrowed = lender.length, true
		}
	}
}

func (p *prober) copy(ctx context.Context, account *accounts.Account, version catalog.Copy) *result {
	r := &result{account: version.Account, quality: version.Score}
	if full, why := p.full(ctx, account); full {
		r.failure = why
		return r
	}
	p.info(ctx, account, version, r)
	if err := p.stream(ctx, account, version, r); err != nil {
		r.failure = err.Error()
		return r
	}
	if err := p.sampleTail(ctx, account, version, r); err == nil {
		r.tailed = true
	}
	return r
}

// full keeps the probe from taking the connection a viewer of the proxy may need.
func (p *prober) full(ctx context.Context, account *accounts.Account) (bool, string) {
	checking, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	status, err := account.Client().Status(checking)
	if err != nil {
		return true, "status check failed: " + err.Error()
	}
	if status.Max > 0 && status.Active >= status.Max {
		return true, fmt.Sprintf("skipped: %d of %d connections in use", status.Active, status.Max)
	}
	return false, ""
}

func (p *prober) info(ctx context.Context, account *accounts.Account, version catalog.Copy, r *result) {
	asking, cancel := context.WithTimeout(ctx, infoTimeout)
	defer cancel()
	var answer struct {
		Info xtream.Info `json:"info"`
	}
	if account.Client().Get(asking, "get_vod_info", url.Values{"vod_id": {version.ID}}, &answer) != nil {
		return
	}
	r.length = answer.Info.RunningTime()
	r.width, r.height = answer.Info.Picture()
}

func (p *prober) open(ctx context.Context, account *accounts.Account, version catalog.Copy, rangeHeader string) (*http.Response, error) {
	target := account.Client().StreamURL(xtream.VOD, version.ID, version.Extension)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, account.Client().Sanitize(err)
	}
	request.Header.Set("User-Agent", p.pool.UserAgent())
	request.Header.Set("Range", rangeHeader)
	response, err := p.pool.StreamClient().Do(request)
	if err != nil {
		return nil, account.Client().Sanitize(err)
	}
	if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
		response.Body.Close()
		return nil, fmt.Errorf("refused: HTTP %d", response.StatusCode)
	}
	if kind := strings.ToLower(response.Header.Get("Content-Type")); strings.Contains(kind, "html") || strings.Contains(kind, "json") || strings.HasPrefix(kind, "text/") {
		response.Body.Close()
		return nil, errors.New("answered a page instead of the film")
	}
	return response, nil
}

// stream reads the start of the copy: how long it took to send its first bytes, and how fast it sent the rest. It reads
// for the reading time, and longer if needed to sample the start of the file, but never beyond answerTimeout more.
func (p *prober) stream(ctx context.Context, account *accounts.Account, version catalog.Copy, r *result) error {
	reading, cancel := context.WithCancel(ctx)
	defer cancel()
	unanswered := time.AfterFunc(answerTimeout, cancel)
	began := time.Now()
	response, err := p.open(reading, account, version, "bytes=0-")
	if err != nil {
		if !unanswered.Stop() {
			return fmt.Errorf("no answer in %s", answerTimeout)
		}
		return err
	}
	defer response.Body.Close()
	r.size, r.server = totalSize(response), servedBy(response)
	head := sha256.New()
	buffer := make([]byte, 64<<10)
	var read int64
	meter := pace{window: p.window}
	for read < maxRead && (meter.first.IsZero() || time.Since(meter.first) < p.reading || read < sampleBytes) {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if meter.first.IsZero() {
				unanswered.Stop()
				r.answer = time.Since(began)
				time.AfterFunc(p.reading+answerTimeout, cancel)
			}
			meter.add(n, time.Now())
			if read < sampleBytes {
				head.Write(buffer[:min(int64(n), sampleBytes-read)])
			}
			read += int64(n)
		}
		if err != nil {
			break
		}
	}
	if meter.first.IsZero() {
		return fmt.Errorf("no data in %s", answerTimeout)
	}
	if read >= sampleBytes || read == r.size {
		copy(r.head[:], head.Sum(nil))
		r.headed = true
	}
	r.speed, r.start, r.later = meter.speeds(time.Now())
	return nil
}

// pace measures what a copy sent after its first bytes, which only say when it answered. It splits the reading at the
// end of its window, to show whether a provider speeds up once it is sending.
type pace struct {
	window time.Duration
	first  time.Time
	early  int64
	total  int64
}

func (p *pace) add(n int, at time.Time) {
	if p.first.IsZero() {
		p.first = at
		return
	}
	p.total += int64(n)
	if at.Sub(p.first) <= p.window {
		p.early += int64(n)
	}
}

// speeds returns the speed over the whole reading, over its window, and after it. The speed after the window is zero
// when too little of the reading came after it.
func (p *pace) speeds(end time.Time) (whole, start, later float64) {
	elapsed := end.Sub(p.first)
	if elapsed <= 0 || p.total == 0 {
		return 0, 0, 0
	}
	whole = float64(p.total) / elapsed.Seconds()
	if p.window > 0 {
		start = float64(p.early) / min(elapsed, p.window).Seconds()
	}
	if rest := elapsed - p.window; rest >= minLater {
		later = float64(p.total-p.early) / rest.Seconds()
	}
	return whole, start, later
}

// servedBy names the server that sent the film: "panel" when it was the provider's own address, the host the provider
// redirected to otherwise.
func servedBy(response *http.Response) string {
	asked := response.Request
	for asked.Response != nil && asked.Response.Request != nil {
		asked = asked.Response.Request
	}
	if asked.URL.Host == response.Request.URL.Host {
		return "panel"
	}
	return response.Request.URL.Host
}

func (p *prober) sampleTail(ctx context.Context, account *accounts.Account, version catalog.Copy, r *result) error {
	if r.size <= sampleBytes {
		return errors.New("size unknown")
	}
	reading, cancel := context.WithTimeout(ctx, answerTimeout)
	defer cancel()
	response, err := p.open(reading, account, version, fmt.Sprintf("bytes=%d-", r.size-sampleBytes))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	tail := sha256.New()
	if _, err := io.CopyN(tail, response.Body, sampleBytes); err != nil {
		return err
	}
	copy(r.tail[:], tail.Sum(nil))
	return nil
}

func totalSize(response *http.Response) int64 {
	if match := contentRange.FindStringSubmatch(response.Header.Get("Content-Range")); match != nil {
		total, _ := strconv.ParseInt(match[1], 10, 64)
		return total
	}
	if response.StatusCode == http.StatusOK {
		return response.ContentLength
	}
	return -1
}
