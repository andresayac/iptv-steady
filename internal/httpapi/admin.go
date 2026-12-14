package httpapi

import (
	"compress/gzip"
	"crypto/subtle"
	_ "embed"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/xtream"
)

var (
	//go:embed admin/index.html
	adminPage []byte
	//go:embed admin/app.js
	adminScript []byte
	//go:embed admin/manage.js
	manageScript []byte
)

const (
	defaultAdminDays = 7
	// adminFailureDelay slows down guessing the admin password.
	adminFailureDelay = time.Second
)

// adminState is what the panel shows of the server right now.
type adminState struct {
	Now      time.Time            `json:"now"`
	Started  time.Time            `json:"started"`
	Catalog  adminCatalog         `json:"catalog"`
	Accounts []accounts.State     `json:"accounts"`
	Watching []relay.Watch        `json:"watching"`
	Channels []relay.ChannelState `json:"channels"`
	// RetentionDays is how far back events.json can go.
	RetentionDays int `json:"retention_days"`
}

type adminCatalog struct {
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	Live      int       `json:"live"`
	VOD       int       `json:"vod"`
	Series    int       `json:"series"`
}

// registerAdmin serves the admin panel when an admin login is configured.
func (s *Server) registerAdmin(mux *http.ServeMux) {
	if s.cfg.Admin.Username == "" {
		return
	}
	mux.HandleFunc("GET /admin", s.adminOnly(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(adminPage)
	}))
	mux.HandleFunc("GET /admin/{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusMovedPermanently)
	})
	mux.HandleFunc("GET /admin/app.js", s.adminOnly(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(adminScript)
	}))
	mux.HandleFunc("GET /admin/state.json", s.adminOnly(s.handleAdminState))
	mux.HandleFunc("GET /admin/events.json", s.adminOnly(s.handleAdminEvents))
	mux.HandleFunc("GET /admin/manage.js", s.adminOnly(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(manageScript)
	}))
	s.registerManage(mux)
}

// adminOnly asks for the admin login and keeps the panel's answers out of caches, frames and other sites.
func (s *Server) adminOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Del("Access-Control-Allow-Origin")
		header.Del("Access-Control-Expose-Headers")
		header.Del("Access-Control-Allow-Credentials")
		header.Set("Cache-Control", "no-store")
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("X-Frame-Options", "DENY")
		header.Set("Referrer-Policy", "no-referrer")
		header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		username, password, given := r.BasicAuth()
		admin := s.cfg.Admin
		match := subtle.ConstantTimeCompare([]byte(username), []byte(admin.Username)) & subtle.ConstantTimeCompare([]byte(password), []byte(admin.Password))
		if !given || match != 1 {
			if given {
				time.Sleep(adminFailureDelay)
			}
			header.Set("WWW-Authenticate", `Basic realm="iptv-steady admin", charset="UTF-8"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

func (s *Server) handleAdminState(w http.ResponseWriter, r *http.Request) {
	state := adminState{
		Now: time.Now().UTC(), Started: s.started.UTC(), Watching: s.engine.Watching(), Channels: s.engine.Channels(),
		RetentionDays: s.cfg.Events.RetentionDays,
	}
	for _, account := range s.pool.All() {
		state.Accounts = append(state.Accounts, account.State())
	}
	if current := s.catalog.Current(); current != nil {
		state.Catalog = adminCatalog{
			FetchedAt: current.FetchedAt.UTC(),
			Live:      sectionSize(current.Section(xtream.Live)),
			VOD:       sectionSize(current.Section(xtream.VOD)),
			Series:    sectionSize(current.Section(xtream.Series)),
		}
	}
	writeJSON(w, state)
}

// handleAdminEvents answers the events of the last days, oldest first: ?days=N, at most the days events are kept.
func (s *Server) handleAdminEvents(w http.ResponseWriter, r *http.Request) {
	days := defaultAdminDays
	if value := r.URL.Query().Get("days"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 {
			http.Error(w, "days must be a positive number", http.StatusBadRequest)
			return
		}
		days = parsed
	}
	if retention := s.cfg.Events.RetentionDays; retention > 0 {
		days = min(days, retention)
	}
	recorded, err := events.Read(events.Dir(s.cfg.DataDir), time.Now().AddDate(0, 0, -days))
	if err != nil {
		http.Error(w, "events could not be read", http.StatusInternalServerError)
		return
	}
	if recorded == nil {
		recorded = []events.Event{}
	}
	header := w.Header()
	header.Set("Content-Type", "application/json")
	var out io.Writer = w
	if acceptsGzip(r) {
		header.Set("Content-Encoding", "gzip")
		compressor, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer compressor.Close()
		out = compressor
	}
	_ = json.NewEncoder(out).Encode(recorded)
}

func sectionSize(section *catalog.Section) int {
	if section == nil {
		return 0
	}
	return len(section.Titles)
}
