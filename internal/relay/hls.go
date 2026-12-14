package relay

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/events"
	"iptv-steady/internal/xtream"
)

// Channels a player asks for as HLS, or that a provider only offers as HLS, are relayed playlist by playlist and
// segment by segment. Every address in a playlist is sealed into a name on the proxy, so the player never learns the
// provider's address or its credentials.

const (
	hlsContentType = "application/vnd.apple.mpegurl"
	// playlistLimit bounds how much of a playlist is read: a live one lists a few segments.
	playlistLimit = 1 << 20
	hlsChunk      = 32 << 10
	sealKeySize   = 32
)

var (
	uriAttribute  = regexp.MustCompile(`URI="([^"]*)"`)
	partExtension = regexp.MustCompile(`^\.[A-Za-z0-9]{1,5}$`)
	errNotSealed  = errors.New("not a name the proxy gave")
)

// part is what a sealed name holds: the provider address, the account that may ask for it and the viewer it was
// given to.
type part struct {
	user    string
	account string
	address string
}

// sealer hides provider addresses in names only the proxy can read.
type sealer struct{ aead cipher.AEAD }

func newSealer(key []byte) sealer {
	block, err := aes.NewCipher(key)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return sealer{aead: aead}
}

func randomSealKey() []byte {
	key := make([]byte, sealKeySize)
	_, _ = rand.Read(key)
	return key
}

// KeepSealKey seals names with the key kept at path, made the first time, so that a player watching an HLS channel
// carries on through a restart. Without it every start makes a new key, and the names players hold stop working. A file
// that holds no key is replaced: that only ends the names given before.
func (e *Engine) KeepSealKey(path string) error {
	key, err := os.ReadFile(path)
	if err == nil && len(key) == sealKeySize {
		e.sealer = newSealer(key)
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	key = randomSealKey()
	if err := writeSealKey(path, key); err != nil {
		return err
	}
	e.sealer = newSealer(key)
	return nil
}

func writeSealKey(path string, key []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	temporary := path + ".tmp"
	if err := os.WriteFile(temporary, key, 0o600); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		_ = os.Remove(temporary)
		return fmt.Errorf("saving the HLS key: %w", err)
	}
	return nil
}

func (s sealer) seal(p part) string {
	nonce := make([]byte, s.aead.NonceSize())
	_, _ = rand.Read(nonce)
	plain := []byte(p.user + "\n" + p.account + "\n" + p.address)
	return base64.RawURLEncoding.EncodeToString(s.aead.Seal(nonce, nonce, plain, nil))
}

func (s sealer) open(name string) (part, error) {
	raw, err := base64.RawURLEncoding.DecodeString(name)
	size := s.aead.NonceSize()
	if err != nil || len(raw) < size {
		return part{}, errNotSealed
	}
	plain, err := s.aead.Open(nil, raw[:size], raw[size:], nil)
	if err != nil {
		return part{}, errNotSealed
	}
	fields := strings.SplitN(string(plain), "\n", 3)
	if len(fields) != 3 {
		return part{}, errNotSealed
	}
	return part{user: fields[0], account: fields[1], address: fields[2]}, nil
}

// ServeHLS relays a channel as HLS: the provider's playlist, with every address in it pointing back at the proxy.
func (e *Engine) ServeHLS(w http.ResponseWriter, r *http.Request, viewer Viewer, media Media, extension string) {
	p := playback{engine: e, viewer: viewer, media: media}
	failure := errNoSources
	for _, source := range e.ordered(media, nil) {
		account := e.pool.Get(source.Account)
		if account == nil {
			// Removed since the copies were ordered.
			continue
		}
		opened := time.Now()
		up, err := e.fetchPart(r.Context(), account, source, account.Client().StreamURL(media.Kind, source.ID, extension))
		if r.Context().Err() != nil {
			return
		}
		if err != nil {
			if errors.Is(err, errDeadLink) {
				e.markDead(media.Kind, source)
			}
			p.record(openFailure(source, err, time.Since(opened)))
			failure = err
			continue
		}
		if !up.isPlaylist() {
			// The provider answered the stream itself rather than a playlist: it holds a place for as long as it plays.
			up.release = account.Acquire(true)
		}
		e.relayPart(w, r, viewer, up)
		return
	}
	p.record(events.Event{Kind: events.GaveUp, Detail: failure.Error()})
	http.Error(w, "no working source", http.StatusBadGateway)
}

// ServeHLSPart relays a playlist or segment that a relayed playlist listed under a sealed name.
func (e *Engine) ServeHLSPart(w http.ResponseWriter, r *http.Request, viewer Viewer, name string) {
	sealed, _, _ := strings.Cut(name, ".")
	listed, err := e.sealer.open(sealed)
	account := e.pool.Get(listed.account)
	if err != nil || listed.user != viewer.User || account == nil || !mayFetch(account.Client().Host(), listed.address) {
		http.NotFound(w, r)
		return
	}
	up, err := e.fetchPart(r.Context(), account, Source{Account: listed.account}, listed.address)
	switch {
	case err == nil:
		e.relayPart(w, r, viewer, up)
	case r.Context().Err() != nil:
	case errors.Is(err, errDeadLink):
		http.NotFound(w, r)
	case errors.Is(err, errBusy):
		http.Error(w, "provider is busy", http.StatusServiceUnavailable)
	default:
		http.Error(w, "provider unavailable", http.StatusBadGateway)
	}
}

// mayFetch tells whether the proxy asks for an address a provider's playlist listed. A provider on the internet may not
// make the proxy ask for addresses on its own machine or network, which nothing outside could reach.
func mayFetch(providerHost, address string) bool {
	target, err := url.Parse(address)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") {
		return false
	}
	return !isLocal(target.Hostname()) || isLocal(providerHost)
}

func isLocal(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
}

// fetchPart asks a provider for a playlist or a segment. It takes none of the account's places: providers count an HLS
// viewer by the session its addresses carry, not by its requests.
func (e *Engine) fetchPart(ctx context.Context, account *accounts.Account, source Source, address string) (*upstream, error) {
	attempt, cancel := context.WithCancel(ctx)
	up := &upstream{source: source, cancel: cancel, release: func() {}}
	up.timer = time.AfterFunc(e.live.OpenTimeout, up.expire)
	err := up.connect(attempt, e.pool, account, openRequest{kind: xtream.Live, source: source, address: address, bufferSize: hlsChunk})
	if err != nil {
		up.close()
		if errors.Is(err, errBusy) {
			account.MarkBusy(up.retryAfter)
		}
		return nil, err
	}
	up.timer.Stop()
	return up, nil
}

func (e *Engine) relayPart(w http.ResponseWriter, r *http.Request, viewer Viewer, up *upstream) {
	defer up.close()
	header := w.Header()
	header.Set("Cache-Control", "no-store")
	if up.isPlaylist() {
		playlist, err := e.readPlaylist(up)
		if err != nil {
			http.Error(w, "the provider's playlist could not be read", http.StatusBadGateway)
			return
		}
		rewritten := e.rewrite(playlist, up.location, viewer, up.source.Account)
		header.Set("Content-Type", hlsContentType)
		header.Set("Content-Length", strconv.Itoa(len(rewritten)))
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(rewritten)
		}
		return
	}
	if up.contentType != "" {
		header.Set("Content-Type", up.contentType)
	}
	if up.total >= 0 {
		header.Set("Content-Length", strconv.FormatInt(up.total, 10))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	buffer := make([]byte, hlsChunk)
	for {
		n, err := up.read(buffer, e.live.StallTimeout)
		if n > 0 {
			if _, err := w.Write(buffer[:n]); err != nil {
				return
			}
		}
		if errors.Is(err, io.EOF) {
			return
		}
		if err != nil {
			// The player must see a broken segment, not a short one that looks whole.
			panic(http.ErrAbortHandler)
		}
	}
}

func (e *Engine) readPlaylist(up *upstream) ([]byte, error) {
	var playlist bytes.Buffer
	buffer := make([]byte, hlsChunk)
	for playlist.Len() <= playlistLimit {
		n, err := up.read(buffer, e.live.StallTimeout)
		playlist.Write(buffer[:n])
		if errors.Is(err, io.EOF) {
			return playlist.Bytes(), nil
		}
		if err != nil {
			return nil, err
		}
	}
	return nil, errors.New("playlist too long")
}

// rewrite points every address in a playlist at the proxy. Addresses resolve against where the playlist was found, after
// the provider's redirects.
func (e *Engine) rewrite(playlist []byte, base *url.URL, viewer Viewer, account string) []byte {
	lines := strings.Split(string(playlist), "\n")
	for i, line := range lines {
		text := strings.TrimSpace(line)
		switch {
		case text == "":
		case strings.HasPrefix(text, "#"):
			lines[i] = uriAttribute.ReplaceAllStringFunc(line, func(attribute string) string {
				address := uriAttribute.FindStringSubmatch(attribute)[1]
				return `URI="` + e.partName(base, address, viewer, account) + `"`
			})
		default:
			lines[i] = e.partName(base, text, viewer, account)
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// partName is where the viewer asks for an address a playlist lists. Only web addresses are the provider's: a key given
// inline, as data, stays as it is.
func (e *Engine) partName(base *url.URL, address string, viewer Viewer, account string) string {
	target, err := base.Parse(address)
	if err == nil && target.Scheme != "http" && target.Scheme != "https" {
		return address
	}
	if err == nil {
		address = target.String()
	}
	name := viewer.Parts + e.sealer.seal(part{user: viewer.User, account: account, address: address})
	if err == nil && partExtension.MatchString(path.Ext(target.Path)) {
		name += path.Ext(target.Path)
	}
	return name
}
