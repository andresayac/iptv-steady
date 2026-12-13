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
	// Reading is how long each copy is read once it answers.
	Reading time.Duration
}

const (
	answerTimeout = 10 * time.Second
	infoTimeout   = 10 * time.Second
	// maxRead keeps a fast copy from downloading more than its speed needs to show.
	maxRead = 16 << 20
	// sampleBytes are compared at both ends of a file to tell whether two copies are the same file.
	sampleBytes = 64 << 10
	// smooth is the speed, over the copy's own bitrate, that leaves room for the bitrate's peaks.
	smooth    = 1.5
	minLength = time.Minute
)

var contentRange = regexp.MustCompile(`^bytes \d+-\d+/(\d+)$`)

// result is what one account's copy of a title showed.
type result struct {
	account string
	quality int
	length  time.Duration
	width   int
	height  int
	size    int64
	answer  time.Duration
	speed   float64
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

// ratio is the speed over the copy's bitrate, zero when either is unknown.
func (r *result) ratio() float64 {
	if bitrate := r.bitrate(); bitrate > 0 && r.speed > 0 {
		return r.speed / bitrate
	}
	return 0
}

func (r *result) smooth() bool { return r.failure == "" && r.ratio() >= smooth }

func sameFile(a, b *result) bool {
	return a.failure == "" && b.failure == "" && a.size > 0 && a.size == b.size && a.headed && b.headed && a.head == b.head && a.tailed && b.tailed && a.tail == b.tail
}

type prober struct {
	pool    *accounts.Pool
	reading time.Duration
}

// Run probes random titles that more than one account holds, one copy at a time, and writes what each copy showed.
func Run(ctx context.Context, pool *accounts.Pool, current *catalog.Catalog, out io.Writer, options Options) error {
	if options.Seed == 0 {
		options.Seed = rand.Uint64()
	}
	titles := pick(current.Section(xtream.VOD), pool, options)
	if len(titles) == 0 {
		return errors.New("no movie is held by more than one account")
	}
	fmt.Fprintf(out, "Probing %d movies held by more than one account, one copy at a time. Seed %d: run again with -seed %d for the same movies.\n", len(titles), options.Seed, options.Seed)
	p := &prober{pool: pool, reading: options.Reading}
	var probed []titleResult
	for at, title := range titles {
		results := p.title(ctx, title)
		if ctx.Err() != nil {
			break
		}
		probed = append(probed, titleResult{title, results})
		if err := writeTitle(out, at+1, len(titles), title, results); err != nil {
			return err
		}
	}
	return writeSummary(out, probed, pool)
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
	return results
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
	status, err := account.Client.Status(checking)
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
	if account.Client.Get(asking, "get_vod_info", url.Values{"vod_id": {version.ID}}, &answer) != nil {
		return
	}
	r.length = answer.Info.RunningTime()
	r.width, r.height = answer.Info.Picture()
}

func (p *prober) open(ctx context.Context, account *accounts.Account, version catalog.Copy, rangeHeader string) (*http.Response, error) {
	target := account.Client.StreamURL(xtream.VOD, version.ID, version.Extension)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, account.Client.Sanitize(err)
	}
	request.Header.Set("User-Agent", p.pool.UserAgent())
	request.Header.Set("Range", rangeHeader)
	response, err := p.pool.StreamClient().Do(request)
	if err != nil {
		return nil, account.Client.Sanitize(err)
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
	r.size = totalSize(response)
	head := sha256.New()
	buffer := make([]byte, 64<<10)
	var read, afterFirst int64
	var firstAt time.Time
	for read < maxRead && (firstAt.IsZero() || time.Since(firstAt) < p.reading || read < sampleBytes) {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			if firstAt.IsZero() {
				unanswered.Stop()
				firstAt, r.answer = time.Now(), time.Since(began)
				time.AfterFunc(p.reading+answerTimeout, cancel)
			} else {
				afterFirst += int64(n)
			}
			if read < sampleBytes {
				head.Write(buffer[:min(int64(n), sampleBytes-read)])
			}
			read += int64(n)
		}
		if err != nil {
			break
		}
	}
	if firstAt.IsZero() {
		return fmt.Errorf("no data in %s", answerTimeout)
	}
	if read >= sampleBytes || read == r.size {
		copy(r.head[:], head.Sum(nil))
		r.headed = true
	}
	if elapsed := time.Since(firstAt); elapsed > 0 && afterFirst > 0 {
		r.speed = float64(afterFirst) / elapsed.Seconds()
	}
	return nil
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
