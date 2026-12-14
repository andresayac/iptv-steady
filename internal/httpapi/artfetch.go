package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"iptv-steady/internal/config"
)

// Some image hosts cut most images off after a few seconds while their cache does not hold them, and start again where
// asked. The server reads each image to its end, resuming where its host stopped, keeps it on disk, and serves it from
// there: a page never gets half an image, and an image is read from its host once. The reading goes on when the viewer
// leaves, so a slow image is there the next time, and viewers asking for an image meanwhile wait for the same reading.
// An image its host never lets through is remembered for a while, so that it is refused at once instead of being read
// again, and does not hold one of the few readings its host is given while viewers of other images wait.

const (
	// artLimit is the largest image kept.
	artLimit = 20 << 20
	// artCaching lets browsers keep an image a day: hosts version artwork that changes in its address.
	artCaching      = "public, max-age=86400"
	artConnsPerHost = 16
	artRedirects    = 5
	// sniffSize is how much of a file tells what it holds.
	sniffSize = 512
	// artBudget is how long the server goes on reading an image its host keeps cutting off. A host that cuts an image
	// off and resumes it gets it through in seconds; one that resumes nothing never does.
	artBudget = 2 * time.Minute
	// artStall ends a request that brings nothing for that long; the next one resumes where it stopped.
	artStall = 10 * time.Second
	// artIdleReadings that bring nothing in a row end the reading of an image, each after a longer pause, up to
	// artPause.
	artIdleReadings = 6
	artPause        = 3 * time.Second
	// artReadingsPerHost bounds the images read from one host at a time. Past it, a viewer waits up to artQueueWait for
	// a reading to end, and is then told to come back.
	artReadingsPerHost = artConnsPerHost
	artQueueWait       = 30 * time.Second
	// artFailureMemory is how long an image that could not be read is refused without asking its host again;
	// artBusyMemory, when its host only said it was busy.
	artFailureMemory = 30 * time.Minute
	artBusyMemory    = time.Minute
	// artFailuresKept is how many failures are kept before those past their time are dropped.
	artFailuresKept = 4096
	// artCacheSize bounds the images kept on disk. Past it, those shown least recently go first.
	artCacheSize = 2 << 30
	// artHeader is the room before each kept image that holds its content type.
	artHeader = 64
	// partSuffix marks an image still being read.
	partSuffix = ".part"
)

var (
	errLocalAddress = errors.New("artwork on a local address")
	errArtGone      = errors.New("the image host has no such image")
	errArtRefused   = errors.New("the image host sent no usable image")
	errArtBusy      = errors.New("the image host is busy")
	errArtCut       = errors.New("the image host kept cutting the image off")
)

// artwork reads the images artwork addresses name, and keeps them in dir.
type artwork struct {
	client    *http.Client
	userAgent string
	dir       string
	// seen are the hosts details named artwork on, which the catalog may not.
	seen sync.Map
	// size is about how many bytes dir holds; trimming reads the real figure.
	size     atomic.Int64
	trimming sync.Mutex
	// readings are the images being read, by key.
	readings sync.Map
	// perHost and queueWait are artReadingsPerHost and artQueueWait, which tests make smaller.
	perHost   int
	queueWait time.Duration
	mu        sync.Mutex
	// slots holds a token for each image being read from a host.
	slots map[string]chan struct{}
	// failed are the images that could not be read lately, by key.
	failed map[string]artFailure
}

// artFailure is why an image could not be read, and until when it is refused for that.
type artFailure struct {
	err   error
	until time.Time
}

// artDownload is the reading of one image, which every viewer asking for the image meanwhile waits for.
type artDownload struct {
	done chan struct{}
	path string
	err  error
}

func newArtwork(cfg config.Upstream, dir string, localAllowed func() bool) *artwork {
	// The address an image host resolves to is checked when the connection opens, so that no host, nor any host it
	// redirects to, makes the server ask for something on its own machine or network.
	guard := func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if ip := net.ParseIP(host); err == nil && ip != nil && isLocalIP(ip) && !localAllowed() {
			return errLocalAddress
		}
		return nil
	}
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: cfg.TCPKeepAlive, Control: guard}).DialContext,
		TLSHandshakeTimeout:   cfg.TLSTimeout,
		ResponseHeaderTimeout: cfg.HeaderTimeout,
		// Ranges count bytes of the image itself.
		DisableCompression:  true,
		MaxConnsPerHost:     artConnsPerHost,
		MaxIdleConnsPerHost: artConnsPerHost,
		IdleConnTimeout:     time.Minute,
	}
	client := &http.Client{Transport: transport, CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= artRedirects {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	a := &artwork{client: client, userAgent: cfg.UserAgent, dir: dir, perHost: artReadingsPerHost, queueWait: artQueueWait,
		slots: map[string]chan struct{}{}, failed: map[string]artFailure{}}
	a.size.Store(a.tidy())
	return a
}

// tidy deletes what readings cut short by a stop left, and tells how much the kept images take.
func (a *artwork) tidy() int64 {
	entries, _ := os.ReadDir(a.dir)
	var total int64
	for _, entry := range entries {
		path := filepath.Join(a.dir, entry.Name())
		if strings.HasSuffix(entry.Name(), partSuffix) {
			_ = os.Remove(path)
		} else if info, err := entry.Info(); err == nil {
			total += info.Size()
		}
	}
	return total
}

func artKey(address string) string {
	sum := sha256.Sum256([]byte(address))
	return hex.EncodeToString(sum[:])
}

// image is the file that holds the image at address on host, read from its host the first time it is asked for.
func (a *artwork) image(ctx context.Context, host, address string) (string, error) {
	key := artKey(address)
	if path, err, ok := a.known(key); ok {
		return path, err
	}
	if found, ok := a.readings.Load(key); ok {
		return wait(ctx, found.(*artDownload))
	}
	slot, err := a.claim(ctx, host)
	if err != nil {
		return "", err
	}
	// While the viewer waited for a reading to end, the image may have come in, or failed, or begun to be read.
	if path, err, ok := a.known(key); ok {
		<-slot
		return path, err
	}
	found, joined := a.readings.LoadOrStore(key, &artDownload{done: make(chan struct{})})
	download := found.(*artDownload)
	if joined {
		<-slot
		return wait(ctx, download)
	}
	go func() {
		defer func() { <-slot }()
		download.path, download.err = a.download(key, address)
		if download.err != nil {
			slog.Debug("artwork unavailable", "host", host, "error", download.err)
			if fromHost(download.err) {
				a.remember(key, download.err)
			}
		}
		a.readings.Delete(key)
		close(download.done)
	}()
	return wait(ctx, download)
}

func wait(ctx context.Context, download *artDownload) (string, error) {
	select {
	case <-download.done:
		return download.path, download.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// known tells what is known of the image named key without reading it: the file that holds it, or why it was refused.
func (a *artwork) known(key string) (string, error, bool) {
	path := filepath.Join(a.dir, key)
	if _, err := os.Stat(path); err == nil {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
		return path, nil, true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if failure, ok := a.failed[key]; ok {
		if time.Now().Before(failure.until) {
			return "", failure.err, true
		}
		delete(a.failed, key)
	}
	return "", nil, false
}

// fromHost tells whether err is the image host's doing, rather than this server's.
func fromHost(err error) bool {
	for _, cause := range []error{errArtGone, errArtRefused, errArtCut, errArtBusy, errLocalAddress} {
		if errors.Is(err, cause) {
			return true
		}
	}
	return false
}

// remember refuses the image named key for a while, for err.
func (a *artwork) remember(key string, err error) {
	memory := artFailureMemory
	if errors.Is(err, errArtBusy) {
		memory = artBusyMemory
	}
	now := time.Now()
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.failed) >= artFailuresKept {
		for k, failure := range a.failed {
			if !now.Before(failure.until) {
				delete(a.failed, k)
			}
		}
	}
	a.failed[key] = artFailure{err: err, until: now.Add(memory)}
}

// claim takes one of the readings host is given, waiting up to queueWait for one to end. The slot it gives back is
// released by receiving from it.
func (a *artwork) claim(ctx context.Context, host string) (chan struct{}, error) {
	a.mu.Lock()
	slots := a.slots[host]
	if slots == nil {
		slots = make(chan struct{}, a.perHost)
		a.slots[host] = slots
	}
	a.mu.Unlock()
	select {
	case slots <- struct{}{}:
		return slots, nil
	default:
	}
	timer := time.NewTimer(a.queueWait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return slots, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, errArtBusy
	}
}

// download reads the image at address into the file named key.
func (a *artwork) download(key, address string) (string, error) {
	path := filepath.Join(a.dir, key)
	if err := os.MkdirAll(a.dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(a.dir, key+".*"+partSuffix)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), artBudget)
	defer cancel()
	size, err := a.readInto(ctx, address, file)
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		_ = os.Remove(file.Name())
		return "", err
	}
	a.keep(size)
	return path, nil
}

// readInto reads the whole image at address into file, after its content type, and tells the file's size.
func (a *artwork) readInto(ctx context.Context, address string, file *os.File) (int64, error) {
	reading := &artReading{address: address, file: file, total: -1}
	if err := a.read(ctx, reading); err != nil {
		return 0, err
	}
	contentType, err := reading.contentType()
	if err != nil {
		return 0, err
	}
	size := artHeader + reading.written
	if err := file.Truncate(size); err != nil {
		return 0, err
	}
	if _, err := file.WriteAt(fmt.Appendf(nil, "%-*s\n", artHeader-1, contentType), 0); err != nil {
		return 0, err
	}
	return size, nil
}

// artReading is how far the reading of an image has come.
type artReading struct {
	address string
	file    *os.File
	written int64
	// total is the image's size, -1 while unknown; ranges, whether its host can resume it.
	total    int64
	ranges   bool
	etag     string
	declared string
}

// read reads the image to its end, resuming where its host cut it off, while readings keep bringing some of it.
func (a *artwork) read(ctx context.Context, reading *artReading) error {
	for idle := 0; ; {
		before := reading.written
		done, err := a.readOnce(ctx, reading)
		switch {
		case done:
			return nil
		case errors.Is(err, errArtGone), errors.Is(err, errArtRefused), errors.Is(err, errLocalAddress):
			return err
		case ctx.Err() != nil, reading.written > 0 && !reading.ranges:
			return cutOff(err)
		}
		if reading.written > before {
			idle = 0
			continue
		}
		if idle++; idle >= artIdleReadings {
			return cutOff(err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(min(time.Duration(idle)*500*time.Millisecond, artPause)):
		}
	}
}

// cutOff is the end of a reading its host kept cutting off; err, the last request's, says why when it can.
func cutOff(err error) error {
	if err == nil {
		return errArtCut
	}
	return fmt.Errorf("%w: %w", errArtCut, err)
}

// readOnce asks for the image, or the rest of it, and writes what comes until its host stops or the image ends.
func (a *artwork) readOnce(ctx context.Context, reading *artReading) (bool, error) {
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	request, err := http.NewRequestWithContext(attempt, http.MethodGet, reading.address, nil)
	if err != nil {
		return false, errArtRefused
	}
	request.Header.Set("User-Agent", a.userAgent)
	request.Header.Set("Accept", "image/*")
	resuming := reading.written > 0
	if resuming {
		request.Header.Set("Range", "bytes="+strconv.FormatInt(reading.written, 10)+"-")
		if reading.etag != "" {
			request.Header.Set("If-Range", reading.etag)
		}
	}
	response, err := a.client.Do(request)
	if err != nil {
		return false, err
	}
	defer response.Body.Close()
	if err := reading.accept(response, resuming); err != nil {
		return false, err
	}
	stall := time.AfterFunc(artStall, cancel)
	defer stall.Stop()
	buffer := make([]byte, 32<<10)
	for {
		n, err := response.Body.Read(buffer)
		if n > 0 {
			stall.Reset(artStall)
			if reading.written+int64(n) > artLimit {
				return false, errArtRefused
			}
			if _, err := reading.file.WriteAt(buffer[:n], artHeader+reading.written); err != nil {
				return false, fmt.Errorf("%w: %v", errArtRefused, err)
			}
			reading.written += int64(n)
		}
		if errors.Is(err, io.EOF) {
			return reading.total < 0 || reading.written == reading.total, nil
		}
		if err != nil {
			return false, err
		}
	}
}

// accept checks an answer: the image from its start, or the rest of it from where the reading stopped.
func (r *artReading) accept(response *http.Response, resuming bool) error {
	switch status := response.StatusCode; {
	case status == http.StatusNotFound || status == http.StatusGone:
		return errArtGone
	case status == http.StatusTooManyRequests || status >= http.StatusInternalServerError:
		return errArtBusy
	case resuming && status == http.StatusPartialContent:
		start, total, ok := contentRange(response.Header.Get("Content-Range"))
		if !ok || start != r.written {
			return errArtRefused
		}
		r.total = total
		return nil
	case status != http.StatusOK:
		return fmt.Errorf("%w: HTTP %d", errArtRefused, status)
	}
	// The whole image, the first time or from a host that would not resume it.
	declared := response.Header.Get("Content-Type")
	if mediaType, _, err := mime.ParseMediaType(declared); declared != "" && (err != nil || !isImage(declared) && !slices.Contains(binaryTypes, mediaType)) {
		return fmt.Errorf("%w: %s", errArtRefused, declared)
	}
	if response.ContentLength > artLimit {
		return errArtRefused
	}
	r.written, r.total, r.declared, r.etag = 0, response.ContentLength, declared, response.Header.Get("ETag")
	r.ranges = strings.EqualFold(response.Header.Get("Accept-Ranges"), "bytes")
	return nil
}

// binaryTypes are those some hosts give every file, images too.
var binaryTypes = []string{"application/octet-stream", "binary/octet-stream"}

// contentRange reads "bytes 100-199/1000": where the piece starts, and the size of the whole, -1 when unknown.
func contentRange(value string) (start, total int64, ok bool) {
	spec, found := strings.CutPrefix(value, "bytes ")
	span, size, cut := strings.Cut(spec, "/")
	first, _, dash := strings.Cut(span, "-")
	if !found || !cut || !dash {
		return 0, 0, false
	}
	start, err := strconv.ParseInt(first, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	if total, err = strconv.ParseInt(size, 10, 64); err != nil {
		total = -1
	}
	return start, total, true
}

// contentType is the image's type, from its first bytes when they tell it: some hosts call a JPEG image/* or image/jpg.
func (r *artReading) contentType() (string, error) {
	if r.written == 0 {
		return "", errArtRefused
	}
	head := make([]byte, min(sniffSize, r.written))
	if _, err := r.file.ReadAt(head, artHeader); err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	if sniffed := http.DetectContentType(head); isImage(sniffed) {
		return sniffed, nil
	}
	if mediaType, _, err := mime.ParseMediaType(r.declared); err == nil && isImage(mediaType) && !strings.Contains(mediaType, "*") && len(mediaType) < artHeader {
		return mediaType, nil
	}
	return "", errArtRefused
}

// keep counts a new image, and when the images take more than artCacheSize, deletes those shown least recently.
func (a *artwork) keep(size int64) {
	if a.size.Add(size) <= artCacheSize || !a.trimming.TryLock() {
		return
	}
	defer a.trimming.Unlock()
	type kept struct {
		path string
		size int64
		used time.Time
	}
	var files []kept
	var total int64
	entries, _ := os.ReadDir(a.dir)
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || strings.HasSuffix(entry.Name(), partSuffix) {
			continue
		}
		files = append(files, kept{filepath.Join(a.dir, entry.Name()), info.Size(), info.ModTime()})
		total += info.Size()
	}
	slices.SortFunc(files, func(x, y kept) int { return x.used.Compare(y.used) })
	for _, file := range files {
		if total <= artCacheSize*9/10 {
			break
		}
		if os.Remove(file.path) == nil {
			total -= file.size
		}
	}
	a.size.Store(total)
}

// serveArt answers with a kept image, its type in front of it.
func serveArt(w http.ResponseWriter, r *http.Request, path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	head := make([]byte, artHeader)
	if _, err := file.ReadAt(head, 0); err != nil {
		return err
	}
	header := w.Header()
	header.Set("Content-Type", strings.TrimSpace(string(head)))
	// A kept image never changes: its address names it.
	header.Set("ETag", `"`+filepath.Base(path)[:24]+`"`)
	header.Set("Cache-Control", artCaching)
	// An image opened on its own, such as an SVG, must not run scripts on this server's site.
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	http.ServeContent(w, r, "", time.Time{}, io.NewSectionReader(file, artHeader, info.Size()-artHeader))
	return nil
}
