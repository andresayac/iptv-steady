package httpapi

import (
	"encoding/base64"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"iptv-steady/internal/guide"
)

// guideRefresh is how often the accounts' guides are read again. Panels renew theirs about once a day.
const guideRefresh = 6 * time.Hour

// shortGuideLimit is how many programmes get_short_epg returns when the player does not say, as panels do.
const shortGuideLimit = 4

func (s *Server) handleGuide(w http.ResponseWriter, r *http.Request) {
	if s.authenticate(r.FormValue("username"), r.FormValue("password")) == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	g, err := s.guides.Get(r.Context())
	if err != nil {
		slog.Warn("guide unavailable", "error", err)
		http.Error(w, "guide unavailable", http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	_, _ = w.Write(g.Document())
}

// writeListings answers get_short_epg and get_simple_data_table from the joined guide as panels do: titles and
// descriptions in base64, times in the server's zone and in Unix seconds.
func writeListings(w http.ResponseWriter, g *guide.Guide, channel, action, limit string) {
	now := time.Now()
	programmes := g.Programmes(channel)
	if action == "get_short_epg" {
		count, err := strconv.Atoi(limit)
		if err != nil || count <= 0 {
			count = shortGuideLimit
		}
		programmes = g.Next(channel, now, count)
	}
	listings := make([]map[string]any, 0, len(programmes))
	for i, p := range programmes {
		listing := map[string]any{
			"id":              strconv.Itoa(i + 1),
			"epg_id":          "0",
			"channel_id":      channel,
			"lang":            p.Language,
			"title":           base64.StdEncoding.EncodeToString([]byte(p.Title)),
			"description":     base64.StdEncoding.EncodeToString([]byte(p.Description)),
			"start":           p.Start.Local().Format(time.DateTime),
			"end":             p.Stop.Local().Format(time.DateTime),
			"start_timestamp": strconv.FormatInt(p.Start.Unix(), 10),
			"stop_timestamp":  strconv.FormatInt(p.Stop.Unix(), 10),
		}
		if action == "get_simple_data_table" {
			playing := 0
			if !now.Before(p.Start) && now.Before(p.Stop) {
				playing = 1
			}
			listing["now_playing"], listing["has_archive"] = playing, 0
		}
		listings = append(listings, listing)
	}
	writeJSON(w, map[string]any{"epg_listings": listings})
}
