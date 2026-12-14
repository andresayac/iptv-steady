package httpapi

import (
	"bufio"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/xtream"
)

const (
	defaultLiveExtension = "ts"
	hlsExtension         = "m3u8"
	playlistBufferSize   = 64 << 10
)

func (s *Server) play(kind xtream.Kind) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		user, ok := s.player(w, r)
		if !ok {
			return
		}
		name, extension, _ := strings.Cut(r.PathValue("file"), ".")
		id, err := strconv.ParseInt(name, 10, 64)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if !s.catalogReady(w) {
			return
		}
		media, found := s.media(r.Context(), user, kind, id)
		if !found {
			http.NotFound(w, r)
			return
		}
		viewer := s.viewer(r, user)
		leave, admitted := s.admit(w, r, user, viewer, media)
		if !admitted {
			return
		}
		defer leave()
		r, release := s.streams.hold(user.Username, r)
		defer func() {
			if release() {
				// Cut off: what the stream left kept for the player goes too.
				s.engine.Disconnect(user.Username)
			}
		}()
		switch {
		case kind != xtream.Live:
			s.engine.ServeFile(w, r, viewer, media)
		case extension == hlsExtension:
			s.engine.ServeHLS(w, r, viewer, media, hlsExtension)
		default:
			s.engine.ServeLive(w, r, viewer, media, liveExtension(extension))
		}
	}
}

// player finds the user a stream's address names. A user who may not play is told why.
func (s *Server) player(w http.ResponseWriter, r *http.Request) (*config.User, bool) {
	user, refused := s.login(r.PathValue("user"), r.PathValue("password"))
	switch {
	case user == nil:
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	case refused == refusedDisabled:
		http.Error(w, "this login is disabled", http.StatusForbidden)
		return nil, false
	case refused == refusedExpired:
		http.Error(w, "this login has expired", http.StatusForbidden)
		return nil, false
	}
	return user, true
}

func liveExtension(requested string) string {
	if requested == "" {
		return defaultLiveExtension
	}
	return requested
}

// viewer describes who asks. The playlists and segments a relayed HLS playlist lists are asked for under the viewer's
// own login, as every stream is.
func (s *Server) viewer(r *http.Request, user *config.User) relay.Viewer {
	parts := fmt.Sprintf("%s/hls/%s/%s/", s.publicBase(r), url.PathEscape(r.PathValue("user")), url.PathEscape(r.PathValue("password")))
	return relay.Viewer{User: user.Username, Player: r.UserAgent(), Parts: parts}
}

// playPart relays a playlist or segment that a relayed HLS playlist listed.
func (s *Server) playPart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	user, ok := s.player(w, r)
	if !ok {
		return
	}
	if !user.Sees(string(xtream.Live)) {
		http.NotFound(w, r)
		return
	}
	viewer := s.viewer(r, user)
	leave, admitted := s.admit(w, r, user, viewer, relay.Media{Kind: xtream.Live})
	if !admitted {
		return
	}
	defer leave()
	r, release := s.streams.hold(user.Username, r)
	defer release()
	s.engine.ServeHLSPart(w, r, viewer, r.PathValue("part"))
}

// admit holds the request's device among the user's for as long as the stream lasts. When the user already plays on as
// many devices as max_connections allows, it turns the request away itself.
func (s *Server) admit(w http.ResponseWriter, r *http.Request, user *config.User, viewer relay.Viewer, media relay.Media) (func(), bool) {
	leave, admitted := s.devices.enter(user.Username, user.MaxConnections, device{address: clientAddress(r), player: r.UserAgent()})
	if !admitted {
		s.engine.TurnAway(viewer, media, fmt.Sprintf("already playing on %d devices, the most this login allows", user.MaxConnections))
		http.Error(w, "this login already plays on as many devices as it may", http.StatusForbidden)
	}
	return leave, admitted
}

// media is what a user may play of a title: its copies on the accounts they may use, in a section they see.
func (s *Server) media(ctx context.Context, user *config.User, kind xtream.Kind, id int64) (relay.Media, bool) {
	if !user.Sees(string(kind)) {
		return relay.Media{}, false
	}
	scope := scopeOf(user)
	if kind == xtream.Series {
		media, found := s.details.episodeMedia(ctx, id)
		media.Sources = slices.DeleteFunc(media.Sources, func(source relay.Source) bool { return !scope.Allows(source.Account) })
		return media, found && len(media.Sources) > 0
	}
	title := s.catalog.Find(kind, id)
	if title == nil {
		return relay.Media{}, false
	}
	media := mediaOf(kind, title, scope)
	if len(media.Sources) == 0 {
		return relay.Media{}, false
	}
	if kind == xtream.VOD {
		media.Length = s.details.movieLength(title)
	}
	return media, true
}

// mediaOf is a title's copies on the scope's accounts.
func mediaOf(kind xtream.Kind, title *catalog.Title, scope catalog.Scope) relay.Media {
	copies := title.CopiesIn(scope)
	sources := make([]relay.Source, 0, len(copies))
	for _, version := range copies {
		sources = append(sources, relay.Source{Account: version.Account, ID: version.ID, Extension: version.Extension, Quality: version.Score})
	}
	return relay.Media{Kind: kind, TitleID: title.ID, Title: title.Name, Sources: sources}
}

func attribute(value string) string {
	return strings.NewReplacer(`"`, "'", "\n", " ", "\r", " ").Replace(value)
}

func (s *Server) handlePlaylist(w http.ResponseWriter, r *http.Request) {
	username, password := r.FormValue("username"), r.FormValue("password")
	user := s.authenticate(username, password)
	if user == nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !s.catalogReady(w) {
		return
	}
	w.Header().Set("Content-Type", "audio/x-mpegurl; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="playlist.m3u"`)
	var out io.Writer = w
	if acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		compressor, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
		defer compressor.Close()
		out = compressor
	}
	buffered := bufio.NewWriterSize(out, playlistBufferSize)
	defer buffered.Flush()
	base, art := s.publicBase(r), s.art(w, r)
	credentials := url.PathEscape(username) + "/" + url.PathEscape(password)
	fmt.Fprintln(buffered, "#EXTM3U")
	for _, kind := range []xtream.Kind{xtream.Live, xtream.VOD} {
		if section := s.sectionFor(user, kind); section != nil {
			writeEntries(buffered, section, scopeOf(user), art, base, credentials)
		}
	}
}

func writeEntries(w io.Writer, section *catalog.Section, scope catalog.Scope, art catalog.Art, base, credentials string) {
	names := make(map[int64]string, len(section.Categories))
	for _, category := range section.Categories {
		names[category.ID] = category.Name
	}
	for _, title := range section.Titles {
		segment, extension := "movie", title.ExtensionIn(scope)
		if section.Kind == xtream.Live {
			segment, extension = "live", defaultLiveExtension
		}
		name := section.NameIn(title, scope)
		fmt.Fprintf(w, "#EXTINF:-1 tvg-id=\"%s\" tvg-name=\"%s\" tvg-logo=\"%s\" group-title=\"%s\",%s\n", attribute(title.EPG), attribute(name), attribute(art.URL(title.Icon)), attribute(names[title.CategoriesIn(scope)[0]]), attribute(name))
		fmt.Fprintf(w, "%s/%s/%s/%d.%s\n", base, segment, credentials, title.ID, extension)
	}
}
