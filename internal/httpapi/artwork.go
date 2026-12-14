package httpapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strings"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
)

// Players in web pages fetch artwork with the page's own requests, which a browser lets them read only when the image
// host says the page may: few do. With proxy_images on, lists, details and playlists name artwork on this server
// instead, at /art/, and the server reads it from its host and keeps it: see artfetch.go.

const artPath = "/art/"

// artKeys are the fields of details that hold artwork: an address, or a list of them.
var artKeys = map[string]bool{"movie_image": true, "cover": true, "cover_big": true, "cover_tmdb": true, "backdrop_path": true, "stream_icon": true}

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

// handleArt serves an image the catalog or details named, read from its host the first time, with the headers that
// let any page read it.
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
	path, err := s.artwork.image(r.Context(), strings.ToLower(target.Host), target.String())
	if err == nil {
		err = serveArt(w, r, path)
	}
	switch {
	case err == nil:
	case errors.Is(err, errArtGone):
		http.NotFound(w, r)
	case errors.Is(err, errArtBusy):
		w.Header().Set("Retry-After", "10")
		http.Error(w, "image host busy, try again", http.StatusServiceUnavailable)
	default:
		http.Error(w, "image unavailable", http.StatusBadGateway)
	}
}

func isImage(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && strings.HasPrefix(mediaType, "image/")
}
