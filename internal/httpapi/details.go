package httpapi

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/ttlcache"
	"iptv-steady/internal/xtream"
)

// seriesEntry is a series' seasons as every account holds them. Its body for each scope is written when first asked for.
type seriesEntry struct {
	title      *catalog.Title
	info       map[string]any
	seasonInfo map[int]map[string]any
	// slots are the episodes in order: by season, then by number.
	slots    []*episodeSlot
	episodes map[int64][]relay.Source
	lengths  map[int64]time.Duration
	bodies   sync.Map
}

// movieEntry is a film's details, as its providers give them.
type movieEntry struct {
	info   map[string]any
	length time.Duration
}

// Details serves title information on demand and merges the seasons each account holds.
type Details struct {
	cfg     config.Details
	catalog *catalog.Manager
	pool    *accounts.Pool
	movies  *ttlcache.Cache[*movieEntry]
	shows   *ttlcache.Cache[*seriesEntry]
	warming sync.Map
	// avoid are image hosts whose artwork gives way to the title's own, when that is elsewhere.
	avoid []string
}

func newDetails(cfg config.Details, manager *catalog.Manager, pool *accounts.Pool, avoid []string) *Details {
	return &Details{
		cfg: cfg, catalog: manager, pool: pool, avoid: avoid,
		movies: ttlcache.New[*movieEntry](cfg.CacheEntries),
		shows:  ttlcache.New[*seriesEntry](cfg.CacheEntries),
	}
}

// forget drops the details fetched so far, as when accounts change: a series then lists the episodes of the accounts in
// use.
func (d *Details) forget() {
	d.movies.Clear()
	d.shows.Clear()
}

func cacheKey(id int64) string { return strconv.FormatInt(id, 10) }

func setIfEmpty(target map[string]any, key, value string) {
	if value == "" {
		return
	}
	if current, found := target[key]; !found || current == nil || current == "" {
		target[key] = value
	}
}

func (d *Details) fillInfo(info map[string]any, title *catalog.Title, coverKey string) {
	d.preferTitleArt(info, title)
	info["name"] = title.BareName()
	setIfEmpty(info, "title", title.BareName())
	setIfEmpty(info, coverKey, title.Icon)
	setIfEmpty(info, "plot", title.Plot)
	setIfEmpty(info, "cast", title.Cast)
	setIfEmpty(info, "director", title.Director)
	setIfEmpty(info, "genre", title.Genre)
	setIfEmpty(info, "rating", title.Rating)
	setIfEmpty(info, "youtube_trailer", title.Trailer)
	setIfEmpty(info, "releasedate", title.ReleaseDate)
	setIfEmpty(info, "releaseDate", title.ReleaseDate)
	setIfEmpty(info, "tmdb_id", title.TMDB)
}

// noteTMDB keeps the TMDB id a provider's details give for its copy, so that the copy joins the others of its title and
// takes TMDB's artwork. Panels write it as tmdb_id or tmdb.
func (d *Details) noteTMDB(kind tmdb.Kind, version catalog.Copy, info map[string]any) {
	if id := cmp.Or(text(info["tmdb_id"]), text(info["tmdb"])); id != "" {
		d.catalog.TMDB().Give(kind, version.Account, version.ID, id)
	}
}

// preferTitleArt drops artwork the details have on a host to avoid when the title has its own elsewhere, so that the
// title's takes its place.
func (d *Details) preferTitleArt(info map[string]any, title *catalog.Title) {
	if title.Icon != "" && !catalog.ArtAvoided(title.Icon, d.avoid) {
		for _, key := range []string{"movie_image", "cover", "cover_big"} {
			if address, ok := info[key].(string); ok && catalog.ArtAvoided(address, d.avoid) {
				info[key] = title.Icon
			}
		}
	}
	if backdrops, ok := info["backdrop_path"].([]any); ok && len(title.Backdrop) > 0 && !catalog.ArtAvoided(title.Backdrop[0], d.avoid) {
		if !slices.ContainsFunc(backdrops, func(b any) bool { address, _ := b.(string); return !catalog.ArtAvoided(address, d.avoid) }) {
			info["backdrop_path"] = title.Backdrop
		}
	}
}

func text(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case float64:
		return strconv.FormatInt(int64(typed), 10)
	}
	return ""
}

func number(value any) int {
	switch typed := value.(type) {
	case float64:
		return int(typed)
	case string:
		parsed, _ := strconv.Atoi(strings.TrimSpace(typed))
		return parsed
	}
	return 0
}

func (d *Details) movieEntry(ctx context.Context, title *catalog.Title) *movieEntry {
	key := cacheKey(title.ID)
	if cached, found := d.movies.Get(key); found {
		return cached
	}
	info := d.fetchMovieInfo(ctx, title)
	d.fillInfo(info, title, "movie_image")
	entry := newMovieEntry(info)
	d.movies.Set(key, entry, d.cfg.VODTTL)
	return entry
}

func newMovieEntry(info map[string]any) *movieEntry {
	return &movieEntry{info: info, length: xtream.Info(info).RunningTime()}
}

// movie is a film's details as the scope shows them: the categories its accounts list it in, the extension of the copy
// it plays first.
func (d *Details) movie(ctx context.Context, title *catalog.Title, scope catalog.Scope) []byte {
	entry := d.movieEntry(ctx, title)
	categories := title.CategoriesIn(scope)
	if len(categories) == 0 {
		categories = title.Categories
	}
	body, _ := json.Marshal(map[string]any{
		"info": entry.info,
		"movie_data": map[string]any{
			"stream_id": title.ID, "name": title.Name, "title": title.BareName(), "added": title.Added,
			"category_id": strconv.FormatInt(categories[0], 10), "category_ids": categories,
			"container_extension": title.ExtensionIn(scope), "custom_sid": "", "direct_source": "",
		},
	})
	return body
}

// movieLength is the running time in the details already fetched. When they are not, they are fetched in the background,
// so that the requests a player makes after its first one know it.
func (d *Details) movieLength(title *catalog.Title) time.Duration {
	entry, found := d.movies.Get(cacheKey(title.ID))
	if !found {
		d.warm(title)
		return 0
	}
	return entry.length
}

func (d *Details) warm(title *catalog.Title) {
	if _, busy := d.warming.LoadOrStore(title.ID, true); busy {
		return
	}
	go func() {
		defer d.warming.Delete(title.ID)
		d.movieEntry(context.Background(), title)
	}()
}

// fetchMovieInfo prefers a copy that has a synopsis and keeps the first answer as a last resort. When the answer kept
// has no running time, it takes another copy's: some providers never give one, and the proxy needs it to know how much
// a film needs from a provider every second.
func (d *Details) fetchMovieInfo(ctx context.Context, title *catalog.Title) map[string]any {
	var info map[string]any
	var length time.Duration
	for _, version := range title.Copies {
		parsed := d.askMovieInfo(ctx, version)
		if parsed == nil {
			continue
		}
		if info == nil || text(info["plot"]) == "" && text(parsed["plot"]) != "" {
			info = parsed
		}
		if length == 0 {
			length = xtream.Info(parsed).RunningTime()
		}
		if text(info["plot"]) != "" && length > 0 {
			break
		}
	}
	if info == nil {
		return map[string]any{}
	}
	if xtream.Info(info).RunningTime() == 0 && length > 0 {
		info["duration_secs"] = int64(length.Seconds())
		info["duration"] = fmt.Sprintf("%02d:%02d:%02d", int(length.Hours()), int(length.Minutes())%60, int(length.Seconds())%60)
	}
	return info
}

// askMovieInfo is one copy's "info", nil when its provider fails or gives none.
func (d *Details) askMovieInfo(ctx context.Context, version catalog.Copy) map[string]any {
	var answer struct {
		Info json.RawMessage `json:"info"`
	}
	account := d.pool.Get(version.Account)
	if account == nil {
		// Removed or disabled since the catalog was built.
		return nil
	}
	attempt, cancel := context.WithTimeout(ctx, d.cfg.VODTimeout)
	err := account.Client().Get(attempt, "get_vod_info", url.Values{"vod_id": {version.ID}}, &answer)
	cancel()
	if err != nil {
		slog.Debug("movie details failed", "error", err)
		return nil
	}
	var parsed map[string]any
	if json.Unmarshal(answer.Info, &parsed) != nil || len(parsed) == 0 {
		return nil
	}
	d.noteTMDB(tmdb.Movie, version, parsed)
	return parsed
}

type parsedEpisode struct {
	season int
	number int
	data   map[string]any
}

// parseEpisodes reads both shapes panels use: an object keyed by season or a list of seasons.
func parseEpisodes(value any) []parsedEpisode {
	var out []parsedEpisode
	add := func(fallbackSeason int, list []any) {
		for i, item := range list {
			episode, ok := item.(map[string]any)
			if !ok {
				continue
			}
			season, position := number(episode["season"]), number(episode["episode_num"])
			if season == 0 {
				season = fallbackSeason
			}
			if position == 0 {
				position = i + 1
			}
			out = append(out, parsedEpisode{season, position, episode})
		}
	}
	switch seasons := value.(type) {
	case map[string]any:
		for key, entry := range seasons {
			if list, ok := entry.([]any); ok {
				parsed, _ := strconv.Atoi(key)
				add(parsed, list)
			}
		}
	case []any:
		for i, entry := range seasons {
			if list, ok := entry.([]any); ok {
				add(i+1, list)
			}
		}
		if len(out) == 0 {
			add(1, seasons)
		}
	}
	return out
}

type episodeSlot struct {
	season  int
	number  int
	id      int64
	data    map[string]any
	sources []relay.Source
}

// fetchSeries asks each copy of a series for its seasons. A provider that lists each season as a series may give the
// whole series for each, so of the copies of seasons an account holds, the rest are asked only when the first gives one
// season.
func (d *Details) fetchSeries(ctx context.Context, title *catalog.Title) []map[string]any {
	answers := make([]map[string]any, len(title.Copies))
	var first, rest []int
	firstSeason := map[string]int{}
	for i, version := range title.Copies {
		if _, asked := firstSeason[version.Account]; version.Season > 0 && asked {
			rest = append(rest, i)
			continue
		}
		if version.Season > 0 {
			firstSeason[version.Account] = i
		}
		first = append(first, i)
	}
	d.askSeries(ctx, title, first, answers)
	var more []int
	for _, i := range rest {
		if seasons := seasonsHeld(answers[firstSeason[title.Copies[i].Account]]); seasons < 2 {
			more = append(more, i)
		}
	}
	d.askSeries(ctx, title, more, answers)
	return answers
}

// seasonsHeld counts the seasons an answer holds episodes of.
func seasonsHeld(answer map[string]any) int {
	seasons := map[int]bool{}
	for _, episode := range parseEpisodes(answer["episodes"]) {
		seasons[episode.season] = true
	}
	return len(seasons)
}

func (d *Details) askSeries(ctx context.Context, title *catalog.Title, copies []int, answers []map[string]any) {
	var group sync.WaitGroup
	for _, i := range copies {
		version := title.Copies[i]
		account := d.pool.Get(version.Account)
		if account == nil {
			continue
		}
		group.Go(func() {
			attempt, cancel := context.WithTimeout(ctx, d.cfg.SeriesTimeout)
			defer cancel()
			var answer map[string]any
			if err := account.Client().Get(attempt, "get_series_info", url.Values{"series_id": {version.ID}}, &answer); err != nil {
				slog.Debug("series details failed", "error", err)
				return
			}
			if info, ok := answer["info"].(map[string]any); ok {
				d.noteTMDB(tmdb.TV, version, info)
			}
			answers[i] = answer
		})
	}
	group.Wait()
}

func (d *Details) series(ctx context.Context, title *catalog.Title) (*seriesEntry, error) {
	key := cacheKey(title.ID)
	if cached, found := d.shows.Get(key); found {
		return cached, nil
	}
	answers := d.fetchSeries(ctx, title)
	if !slices.ContainsFunc(answers, func(a map[string]any) bool { return a != nil }) {
		return nil, fmt.Errorf("no account answered for series %d", title.ID)
	}
	slots := map[[2]int]*episodeSlot{}
	info := map[string]any{}
	seasonInfo := map[int]map[string]any{}
	for i, answer := range answers {
		if answer == nil {
			continue
		}
		if parsed, ok := answer["info"].(map[string]any); ok && len(info) == 0 {
			info = parsed
		}
		episodes := parseEpisodes(answer["episodes"])
		season := title.Copies[i].Season
		collectSeasons(answer["seasons"], seasonInfo, renumber(episodes, season), season)
		for _, episode := range episodes {
			slotKey := [2]int{episode.season, episode.number}
			if slots[slotKey] == nil {
				slots[slotKey] = &episodeSlot{season: episode.season, number: episode.number, data: episode.data}
			}
			version := title.Copies[i]
			source := relay.Source{Account: version.Account, ID: text(episode.data["id"]), Extension: text(episode.data["container_extension"]), Quality: version.Score}
			slots[slotKey].sources = append(slots[slotKey].sources, source)
		}
	}
	entry := d.assemble(title, slots, info, seasonInfo)
	d.shows.Set(key, entry, d.cfg.SeriesTTL)
	return entry, nil
}

// renumber gives the episodes of a copy of one season, named as in "Ozark T2", that season when they all have another,
// as a provider may number its only season 1. It returns the season they had, or 0 when they keep theirs.
func renumber(episodes []parsedEpisode, season int) (from int) {
	if season == 0 || len(episodes) == 0 {
		return 0
	}
	from = episodes[0].season
	for _, episode := range episodes {
		if episode.season != from {
			return 0
		}
	}
	if from == season {
		return 0
	}
	for i := range episodes {
		episodes[i].season = season
	}
	return from
}

// collectSeasons keeps the description of each season, the first an account gives. A season renumbered, from another
// number to its own, takes the description of the number it had.
func collectSeasons(value any, into map[int]map[string]any, from, to int) {
	list, _ := value.([]any)
	for _, item := range list {
		season, ok := item.(map[string]any)
		if !ok {
			continue
		}
		n := number(season["season_number"])
		if from != 0 {
			if n != from {
				continue
			}
			n = to
			season = maps.Clone(season)
			season["season_number"] = to
		}
		if into[n] == nil {
			into[n] = season
		}
	}
}

func (d *Details) assemble(title *catalog.Title, slots map[[2]int]*episodeSlot, info map[string]any, seasonInfo map[int]map[string]any) *seriesEntry {
	entry := &seriesEntry{title: title, info: info, seasonInfo: seasonInfo, episodes: map[int64][]relay.Source{}, lengths: map[int64]time.Duration{}}
	for _, slot := range slots {
		entry.slots = append(entry.slots, slot)
	}
	slices.SortFunc(entry.slots, func(x, y *episodeSlot) int {
		return cmp.Or(cmp.Compare(x.season, y.season), cmp.Compare(x.number, y.number))
	})
	// Episodes keep the numbers they had in titles merged into this one, so players keep where they stopped watching.
	formers := d.catalog.IDs().Formers(title.ID)
	for _, slot := range entry.slots {
		slot.id = d.catalog.IDs().AssignEpisodeOf(title.ID, formers, slot.season, slot.number)
		entry.episodes[slot.id] = slot.sources
		if info, ok := slot.data["info"].(map[string]any); ok {
			entry.lengths[slot.id] = xtream.Info(info).RunningTime()
		}
		slot.data["id"] = strconv.FormatInt(slot.id, 10)
		slot.data["season"] = slot.season
		slot.data["episode_num"] = slot.number
		slot.data["direct_source"] = ""
	}
	d.fillInfo(info, title, "cover")
	return entry
}

// body is the series as the scope shows it: the episodes its accounts hold, in the seasons they fill.
func (e *seriesEntry) body(scope catalog.Scope) ([]byte, error) {
	if cached, found := e.bodies.Load(scope.Key()); found {
		return cached.([]byte), nil
	}
	episodes := map[string][]map[string]any{}
	var seasonNumbers []int
	for _, slot := range e.slots {
		if !slices.ContainsFunc(slot.sources, func(s relay.Source) bool { return scope.Allows(s.Account) }) {
			continue
		}
		season := strconv.Itoa(slot.season)
		if len(episodes[season]) == 0 {
			seasonNumbers = append(seasonNumbers, slot.season)
		}
		episodes[season] = append(episodes[season], slot.data)
	}
	seasons := make([]map[string]any, 0, len(seasonNumbers))
	for _, n := range seasonNumbers {
		season := maps.Clone(e.seasonInfo[n])
		if season == nil {
			season = map[string]any{"season_number": n, "name": fmt.Sprintf("Season %d", n), "cover": e.title.Icon}
		}
		season["episode_count"] = len(episodes[strconv.Itoa(n)])
		seasons = append(seasons, season)
	}
	body, err := json.Marshal(map[string]any{"seasons": seasons, "info": e.info, "episodes": episodes})
	if err != nil {
		return nil, err
	}
	e.bodies.Store(scope.Key(), body)
	return body, nil
}

func (d *Details) episodeMedia(ctx context.Context, episode int64) (relay.Media, bool) {
	seriesID, found := d.catalog.IDs().EpisodeSeries(episode)
	if !found {
		return relay.Media{}, false
	}
	title := d.catalog.Find(xtream.Series, seriesID)
	if title == nil {
		return relay.Media{}, false
	}
	entry, err := d.series(ctx, title)
	if err != nil || len(entry.episodes[episode]) == 0 {
		return relay.Media{}, false
	}
	return relay.Media{Kind: xtream.Series, TitleID: episode, Title: title.Name, Sources: entry.episodes[episode], Length: entry.lengths[episode]}, true
}
