package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
)

// Players in web pages fetch artwork with the page's own requests, which a browser lets them read only when the image
// host says the page may: few do. With proxy_images on, lists, details and playlists name artwork on this server
// instead, at /art/, and the server fetches it from its host.

const (
	artPath = "/art/"
	// artLimit is the largest image relayed.
	artLimit = 20 << 20
	// artCaching lets browsers keep an image a day: hosts version artwork that changes in its address.
	artCaching      = "public, max-age=86400"
	artTimeout      = 30 * time.Second
	artConnsPerHost = 8
	artRedirects    = 5
	// sniffSize is how much of an answer tells what it holds.
	sniffSize = 512
)

var errLocalAddress = errors.New("artwork on a local address")

// artKeys are the fields of details that hold artwork: an address, or a list of them.
var artKeys = map[string]bool{"movie_image": true, "cover": true, "cover_big": true, "cover_tmdb": true, "backdrop_path": true, "stream_icon": true}

// artwork fetches the images artwork addresses name.
type artwork struct {
	client *http.Client
	// seen are the hosts details named artwork on, which the catalog may not.
	seen sync.Map
}

func newArtwork(cfg config.Upstream, localAllowed func() bool) *artwork {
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
		MaxConnsPerHost:       artConnsPerHost,
		MaxIdleConnsPerHost:   artConnsPerHost,
		IdleConnTimeout:       time.Minute,
	}
	client := &http.Client{Transport: transport, Timeout: artTimeout, CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= artRedirects {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	return &artwork{client: client}
}

func isLocalIP(ip net.IP) bool {
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified()
}

func isLocalHost(host string) bool {
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && isLocalIP(ip)
}

// localArtAllowed lets artwork come from the server's own network only when a provider is there too, as in a test.
func (s *Server) localArtAllowed() bool {
	for _, account := range s.store.Accounts() {
		if parsed, err := url.Parse(account.URL); err == nil && isLocalHost(parsed.Hostname()) {
			return true
		}
	}
	return false
}

// art is how the answer to r names artwork: on this server, or as providers give it.
func (s *Server) art(w http.ResponseWriter, r *http.Request) catalog.Art {
	base := strings.TrimRight(s.cfg.Server.PublicURL, "/")
	mode := s.cfg.Server.ProxyImages
	switch {
	case base == "" || mode == config.ImagesOff:
		return catalog.Art{}
	case mode == config.ImagesAll:
		return catalog.ArtAt(base + artPath)
	}
	// Players outside a browser fetch artwork from its host, as before. A web page's request carries its site, and
	// gets the artwork on this server: a cache must keep the two answers apart.
	vary(w.Header(), "Origin")
	if r.Header.Get("Origin") == "" {
		return catalog.Art{}
	}
	return catalog.ArtAt(base + artPath)
}

// leadArt names the artwork in a details answer on this server.
func (s *Server) leadArt(body []byte, art catalog.Art) []byte {
	if !art.On() {
		return body
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return body
	}
	led, err := json.Marshal(s.leadValue(value, art, false))
	if err != nil {
		return body
	}
	return led
}

func (s *Server) leadValue(value any, art catalog.Art, isArt bool) any {
	switch typed := value.(type) {
	case map[string]any:
		for key, item := range typed {
			typed[key] = s.leadValue(item, art, artKeys[key])
		}
	case []any:
		for i, item := range typed {
			typed[i] = s.leadValue(item, art, isArt)
		}
	case string:
		if !isArt {
			return value
		}
		if host := catalog.ArtHost(typed); host != "" {
			s.artwork.seen.Store(host, true)
			return art.URL(typed)
		}
	}
	return value
}

// knownArtHost reports whether the catalog or details named artwork on host.
func (s *Server) knownArtHost(host string) bool {
	if _, seen := s.artwork.seen.Load(strings.ToLower(host)); seen {
		return true
	}
	current := s.catalog.Current()
	return current != nil && current.HasArtHost(host)
}

// artTarget is the artwork address a request to /art/ names: /art/https/host/path?query.
func artTarget(r *http.Request) (*url.URL, bool) {
	rest, found := strings.CutPrefix(r.URL.EscapedPath(), artPath)
	scheme, rest, cut := strings.Cut(rest, "/")
	if !found || !cut || scheme != "http" && scheme != "https" {
		return nil, false
	}
	address := scheme + "://" + rest
	if r.URL.RawQuery != "" {
		address += "?" + r.URL.RawQuery
	}
	target, err := url.Parse(address)
	if err != nil || target.Host == "" || target.User != nil {
		return nil, false
	}
	return target, true
}

// handleArt relays an image the catalog or details named, with the headers that let any page read it.
func (s *Server) handleArt(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	target, ok := artTarget(r)
	if !ok || !s.knownArtHost(target.Host) {
		http.NotFound(w, r)
		return
	}
	request, err := http.NewRequestWithContext(r.Context(), http.MethodGet, target.String(), nil)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	request.Header.Set("User-Agent", s.cfg.Upstream.UserAgent)
	request.Header.Set("Accept", "image/*")
	for _, name := range []string{"If-None-Match", "If-Modified-Since"} {
		if value := r.Header.Get(name); value != "" {
			request.Header.Set(name, value)
		}
	}
	response, err := s.artwork.client.Do(request)
	if err != nil {
		http.Error(w, "image unavailable", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	header := w.Header()
	switch {
	case response.StatusCode == http.StatusNotModified:
		copyArtHeaders(header, response.Header)
		w.WriteHeader(http.StatusNotModified)
		return
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone:
		http.NotFound(w, r)
		return
	case response.StatusCode != http.StatusOK || response.ContentLength > artLimit:
		http.Error(w, "image unavailable", http.StatusBadGateway)
		return
	}
	head := make([]byte, sniffSize)
	n, err := io.ReadFull(response.Body, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		http.Error(w, "image unavailable", http.StatusBadGateway)
		return
	}
	head = head[:n]
	contentType := response.Header.Get("Content-Type")
	if !isImage(contentType) {
		// Some hosts call every file application/octet-stream.
		if contentType = http.DetectContentType(head); !isImage(contentType) {
			http.Error(w, "not an image", http.StatusBadGateway)
			return
		}
	}
	copyArtHeaders(header, response.Header)
	header.Set("Content-Type", contentType)
	if response.ContentLength >= 0 {
		header.Set("Content-Length", response.Header.Get("Content-Length"))
	}
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(head); err != nil {
		return
	}
	_, _ = io.Copy(w, io.LimitReader(response.Body, artLimit-int64(n)))
}

// copyArtHeaders keeps what lets a browser keep and check an image again, and stops an image opened on its own, such as
// an SVG, from running scripts on this server's site.
func copyArtHeaders(to, from http.Header) {
	for _, name := range []string{"ETag", "Last-Modified"} {
		if value := from.Get(name); value != "" {
			to.Set(name, value)
		}
	}
	to.Set("Cache-Control", artCaching)
	to.Set("X-Content-Type-Options", "nosniff")
	to.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
}

func isImage(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.HasPrefix(mediaType, "image/")
}
