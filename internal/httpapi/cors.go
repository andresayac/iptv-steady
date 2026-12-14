package httpapi

import (
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"iptv-steady/internal/config"
)

const (
	// corsMethods are those the server answers: player_api.php takes POST too.
	corsMethods = "GET, HEAD, POST, OPTIONS"
	// corsHeaders are those players send that make a browser ask first: a Range with more than one piece, or a player
	// that names itself (Firefox lets a page set User-Agent).
	corsHeaders = "Range, If-None-Match, Accept-Encoding, User-Agent"
	// corsExposed are those a player must read: a film is read in pieces with Range, and the player needs to see where
	// each piece sits and how long the file is.
	corsExposed   = "Accept-Ranges, Content-Length, Content-Range, Content-Type, ETag"
	defaultMaxAge = 24 * time.Hour
)

// cors lets a player that runs in a web page use the proxy. Such a player reads the lists, the files and the artwork
// itself, from a page served from another address, and the browser hands it the answer only when the answer says that
// page may read it. Viewers' credentials travel in the address, never in cookies, so allowing every site gives a page
// nothing it could not already ask for.
type cors struct {
	// any allows every site; sites and subdomains, the sites allowed by name and the scheme and domain suffixes allowed.
	any         bool
	sites       map[string]bool
	subdomains  [][2]string
	credentials bool
	headers     string
	// mirror allows whatever headers the page asks to send.
	mirror bool
	maxAge string
}

func newCORS(cfg config.CORS) *cors {
	c := &cors{any: len(cfg.Origins) == 0, sites: map[string]bool{}, credentials: cfg.Credentials, headers: corsHeaders}
	for _, origin := range cfg.Origins {
		scheme, domain, wildcard := strings.Cut(origin, "://*.")
		switch {
		case origin == "*":
			c.any = true
		case wildcard:
			c.subdomains = append(c.subdomains, [2]string{scheme + "://", "." + domain})
		default:
			c.sites[origin] = true
		}
	}
	for _, header := range cfg.Headers {
		if header == "*" {
			c.mirror = true
		} else {
			c.headers += ", " + header
		}
	}
	maxAge := cfg.MaxAge
	if maxAge == 0 {
		maxAge = defaultMaxAge
	}
	c.maxAge = strconv.Itoa(int(maxAge.Seconds()))
	return c
}

// allowed is what Access-Control-Allow-Origin tells a page of origin: * when any page may read without credentials,
// the page's own site when it may read, and nothing when it may not.
func (c *cors) allowed(origin string) string {
	switch {
	case c.any && !c.credentials:
		return "*"
	case origin == "":
		return ""
	case c.any || c.sites[origin] || slices.ContainsFunc(c.subdomains, func(s [2]string) bool { return inSubdomain(origin, s[0], s[1]) }):
		return origin
	}
	return ""
}

// inSubdomain reports whether origin is a site under suffix: https://tv.example under https:// and .example.
func inSubdomain(origin, scheme, suffix string) bool {
	host, found := strings.CutPrefix(origin, scheme)
	if !found || !strings.HasSuffix(host, suffix) {
		return false
	}
	name := strings.TrimSuffix(host, suffix)
	return name != "" && !strings.ContainsAny(name, "/:")
}

func (c *cors) handler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		allowed := c.allowed(r.Header.Get("Origin"))
		if allowed != "*" {
			// The answer depends on the page that asks: a cache must not hand one site's answer to another.
			vary(header, "Origin")
		}
		if allowed != "" {
			header.Set("Access-Control-Allow-Origin", allowed)
			header.Set("Access-Control-Expose-Headers", corsExposed)
			if c.credentials {
				header.Set("Access-Control-Allow-Credentials", "true")
			}
		}
		// The question a browser asks before a request it may not send unasked. A page that may not read gets no
		// permission, and its browser does not send the request.
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if allowed != "" {
				headers := c.headers
				if c.mirror {
					vary(header, "Access-Control-Request-Headers")
					if asked := r.Header.Get("Access-Control-Request-Headers"); asked != "" {
						headers = asked
					}
				}
				header.Set("Access-Control-Allow-Methods", corsMethods)
				header.Set("Access-Control-Allow-Headers", headers)
				header.Set("Access-Control-Max-Age", c.maxAge)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// vary adds name to the request headers a cache must match before it reuses an answer, once.
func vary(header http.Header, name string) {
	for _, value := range header.Values("Vary") {
		for part := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(part), name) {
				return
			}
		}
	}
	header.Add("Vary", name)
}
