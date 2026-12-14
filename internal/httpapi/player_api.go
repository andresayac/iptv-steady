package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/xtream"
)

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, refused := s.login(r.FormValue("username"), r.FormValue("password"))
	if user == nil || refused != "" {
		info := map[string]any{"auth": 0}
		if refused != "" {
			// Players that read it tell the viewer why, rather than that the password is wrong.
			info["status"] = refused
		}
		writeJSON(w, map[string]any{"user_info": info})
		return
	}
	action := r.FormValue("action")
	if action != "" && !s.catalogReady(w) {
		return
	}
	switch action {
	case "":
		s.writeLogin(w, r, user)
	case "get_vod_categories":
		s.writeCategories(w, r, user, xtream.VOD)
	case "get_series_categories":
		s.writeCategories(w, r, user, xtream.Series)
	case "get_live_categories":
		s.writeCategories(w, r, user, xtream.Live)
	case "get_vod_streams":
		s.writeStreams(w, r, user, xtream.VOD)
	case "get_series":
		s.writeStreams(w, r, user, xtream.Series)
	case "get_live_streams":
		s.writeStreams(w, r, user, xtream.Live)
	case "get_vod_info":
		s.handleMovieInfo(w, r, user)
	case "get_series_info":
		s.handleSeriesInfo(w, r, user)
	case "get_short_epg", "get_simple_data_table":
		s.handleEPG(w, r, user, action)
	default:
		writeJSON(w, []any{})
	}
}

// visible finds a title the user may see: in a section they see, carried by an account they may use.
func (s *Server) visible(user *config.User, kind xtream.Kind, id int64) *catalog.Title {
	if !user.Sees(string(kind)) {
		return nil
	}
	if title := s.catalog.Find(kind, id); title != nil && title.SeenIn(scopeOf(user)) {
		return title
	}
	return nil
}

func (s *Server) latestExpiry() string {
	var latest int64
	for _, account := range s.pool.All() {
		if health := account.Health(); health != nil && health.Status.ExpiresAt > latest {
			latest = health.Status.ExpiresAt
		}
	}
	if latest == 0 {
		return "null"
	}
	return strconv.FormatInt(latest, 10)
}

// expiry is when the login ends, as players show it: the user's own end, or else the last of the accounts'.
func (s *Server) expiry(user *config.User) string {
	if !user.ExpiresAt.IsZero() {
		return strconv.FormatInt(user.ExpiresAt.Unix(), 10)
	}
	return s.latestExpiry()
}

func (s *Server) writeLogin(w http.ResponseWriter, r *http.Request, user *config.User) {
	base, _ := url.Parse(s.publicBase(r))
	port, httpsPort := publicPort(base), ""
	if base.Scheme == "https" {
		httpsPort = port
	}
	now := time.Now().UTC()
	writeJSON(w, map[string]any{
		"user_info": map[string]any{
			"username": user.Username, "password": user.Password, "message": "", "auth": 1, "status": "Active", "exp_date": s.expiry(user),
			"is_trial": "0", "active_cons": strconv.Itoa(s.devices.count(user.Username)), "created_at": "0", "max_connections": strconv.Itoa(user.MaxConnections), "allowed_output_formats": []string{"ts"},
		},
		"server_info": map[string]any{
			"url": base.Hostname(), "port": port, "https_port": httpsPort, "server_protocol": base.Scheme, "rtmp_port": "", "timezone": "UTC",
			"timestamp_now": now.Unix(), "time_now": now.Format(time.DateTime),
		},
	})
}

func (s *Server) writeCategories(w http.ResponseWriter, r *http.Request, user *config.User, kind xtream.Kind) {
	section := s.sectionFor(user, kind)
	if section == nil {
		writeJSON(w, []any{})
		return
	}
	writePayload(w, r, section.CategoryList())
}

func (s *Server) writeStreams(w http.ResponseWriter, r *http.Request, user *config.User, kind xtream.Kind) {
	section := s.sectionFor(user, kind)
	if section == nil {
		writeJSON(w, []any{})
		return
	}
	if category := r.FormValue("category_id"); category != "" {
		writePayload(w, r, section.ListCategory(parseID(category), s.art(w, r)))
		return
	}
	writePayload(w, r, section.List(s.art(w, r)))
}

func (s *Server) handleMovieInfo(w http.ResponseWriter, r *http.Request, user *config.User) {
	title := s.visible(user, xtream.VOD, parseID(r.FormValue("vod_id")))
	if title == nil {
		writeJSON(w, map[string]any{"info": []any{}, "movie_data": []any{}})
		return
	}
	scope := scopeOf(user)
	writeRawJSON(w, s.leadArt(s.details.movie(r.Context(), title, scope), s.art(w, r)))
	// A viewer opens a film's page before playing it: time enough to learn how rich each copy is.
	go s.engine.Measure(context.Background(), mediaOf(xtream.VOD, title, scope))
}

func (s *Server) handleSeriesInfo(w http.ResponseWriter, r *http.Request, user *config.User) {
	empty := map[string]any{"seasons": []any{}, "info": []any{}, "episodes": []any{}}
	title := s.visible(user, xtream.Series, parseID(r.FormValue("series_id")))
	if title == nil {
		writeJSON(w, empty)
		return
	}
	entry, err := s.details.series(r.Context(), title)
	if err != nil {
		slog.Warn("series details unavailable", "title", title.Name, "error", err)
		writeJSON(w, empty)
		return
	}
	body, err := entry.body(scopeOf(user))
	if err != nil {
		slog.Warn("series details unavailable", "title", title.Name, "error", err)
		writeJSON(w, empty)
		return
	}
	writeRawJSON(w, s.leadArt(body, s.art(w, r)))
}

func (s *Server) handleEPG(w http.ResponseWriter, r *http.Request, user *config.User, action string) {
	if title := s.visible(user, xtream.Live, parseID(r.FormValue("stream_id"))); title != nil {
		// The joined guide knows channels whose own account has no guide, or one pointing at another channel.
		if g := s.guides.Current(); g != nil && title.EPG != "" && g.Has(title.EPG) {
			writeListings(w, g, title.EPG, action, r.FormValue("limit"))
			return
		}
		for _, version := range title.CopiesIn(scopeOf(user)) {
			account := s.pool.Get(version.Account)
			if account == nil {
				continue
			}
			params := url.Values{"stream_id": {version.ID}}
			if limit := r.FormValue("limit"); limit != "" {
				params.Set("limit", limit)
			}
			var answer json.RawMessage
			ctx, cancel := context.WithTimeout(r.Context(), s.cfg.Details.VODTimeout)
			err := account.Client().Get(ctx, action, params, &answer)
			cancel()
			if err == nil {
				writeRawJSON(w, answer)
				return
			}
			slog.Debug("guide lookup failed", "error", err)
		}
	}
	writeJSON(w, map[string]any{"epg_listings": []any{}})
}
