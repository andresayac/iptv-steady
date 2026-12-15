package catalog

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strconv"
	"sync"

	"iptv-steady/internal/xtream"
)

const defaultMovieExtension = "mp4"

// Payload is a ready-to-send, compressed JSON document.
type Payload struct {
	Compressed []byte
	ETag       string
}

func encodePayload(value any) Payload {
	var buffer bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	_ = json.NewEncoder(writer).Encode(value)
	_ = writer.Close()
	hash := fnv.New64a()
	hash.Write(buffer.Bytes())
	return Payload{Compressed: buffer.Bytes(), ETag: fmt.Sprintf(`"%x"`, hash.Sum64())}
}

type vodRow struct {
	Num         int     `json:"num"`
	Name        string  `json:"name"`
	StreamType  string  `json:"stream_type"`
	StreamID    int64   `json:"stream_id"`
	StreamIcon  string  `json:"stream_icon"`
	Rating      string  `json:"rating"`
	Rating5     float64 `json:"rating_5based"`
	Added       string  `json:"added"`
	CategoryID  string  `json:"category_id"`
	CategoryIDs []int64 `json:"category_ids"`
	Extension   string  `json:"container_extension"`
	CustomSID   string  `json:"custom_sid"`
	Direct      string  `json:"direct_source"`
	Title       string  `json:"title,omitempty"`
	Year        string  `json:"year,omitempty"`
	Plot        string  `json:"plot,omitempty"`
	Cast        string  `json:"cast,omitempty"`
	Director    string  `json:"director,omitempty"`
	Genre       string  `json:"genre,omitempty"`
	ReleaseDate string  `json:"release_date,omitempty"`
	Trailer     string  `json:"youtube_trailer,omitempty"`
	Runtime     string  `json:"episode_run_time,omitempty"`
	TMDB        string  `json:"tmdb,omitempty"`
}

type seriesRow struct {
	Num         int      `json:"num"`
	Name        string   `json:"name"`
	StreamType  string   `json:"stream_type"`
	SeriesID    int64    `json:"series_id"`
	Cover       string   `json:"cover"`
	Modified    string   `json:"last_modified"`
	Rating      string   `json:"rating"`
	Rating5     float64  `json:"rating_5based"`
	CategoryID  string   `json:"category_id"`
	CategoryIDs []int64  `json:"category_ids"`
	Title       string   `json:"title,omitempty"`
	Year        string   `json:"year,omitempty"`
	Plot        string   `json:"plot,omitempty"`
	Cast        string   `json:"cast,omitempty"`
	Director    string   `json:"director,omitempty"`
	Genre       string   `json:"genre,omitempty"`
	ReleaseDate string   `json:"releaseDate,omitempty"`
	Backdrop    []string `json:"backdrop_path,omitempty"`
	Trailer     string   `json:"youtube_trailer,omitempty"`
	Runtime     string   `json:"episode_run_time,omitempty"`
	TMDB        string   `json:"tmdb,omitempty"`
}

type liveRow struct {
	Num         int     `json:"num"`
	Name        string  `json:"name"`
	StreamType  string  `json:"stream_type"`
	StreamID    int64   `json:"stream_id"`
	StreamIcon  string  `json:"stream_icon"`
	EPG         string  `json:"epg_channel_id"`
	Added       string  `json:"added"`
	CategoryID  string  `json:"category_id"`
	CategoryIDs []int64 `json:"category_ids"`
	CustomSID   string  `json:"custom_sid"`
	TVArchive   int     `json:"tv_archive"`
	Direct      string  `json:"direct_source"`
	ArchiveDays int     `json:"tv_archive_duration"`
}

type categoryRow struct {
	ID     string `json:"category_id"`
	Name   string `json:"category_name"`
	Parent int    `json:"parent_id"`
}

func yearText(year int) string {
	if year == 0 {
		return ""
	}
	return strconv.Itoa(year)
}

// row is a title as the section's scope shows it, listed in category, with its artwork where art leads it.
func (s *Section) row(number int, t *Title, category int64, art Art) any {
	categoryID := strconv.FormatInt(category, 10)
	categories := t.CategoriesIn(s.scope)
	rating5, _ := strconv.ParseFloat(t.Rating5, 64)
	switch s.Kind {
	case xtream.Series:
		out := seriesRow{Num: number, Name: t.Name, StreamType: "series", SeriesID: t.ID, Cover: art.URL(t.Icon), Modified: t.Modified, Rating: t.Rating, Rating5: rating5, CategoryID: categoryID, CategoryIDs: categories, TMDB: t.TMDB}
		if !s.slim {
			out.Title, out.Year, out.Plot, out.Cast, out.Director, out.Genre, out.ReleaseDate, out.Backdrop, out.Trailer, out.Runtime = t.BareName(), yearText(t.Year), t.Plot, t.Cast, t.Director, t.Genre, t.ReleaseDate, art.urls(t.Backdrop), t.Trailer, t.Runtime
		}
		return out
	case xtream.Live:
		return liveRow{Num: number, Name: s.NameIn(t, s.scope), StreamType: "live", StreamID: t.ID, StreamIcon: art.URL(t.Icon), EPG: t.EPG, Added: t.Added, CategoryID: categoryID, CategoryIDs: categories}
	}
	out := vodRow{Num: number, Name: t.Name, StreamType: "movie", StreamID: t.ID, StreamIcon: art.URL(t.Icon), Rating: t.Rating, Rating5: rating5, Added: t.Added, CategoryID: categoryID, CategoryIDs: categories, Extension: t.ExtensionIn(s.scope), TMDB: t.TMDB}
	if !s.slim {
		out.Title, out.Year, out.Plot, out.Cast, out.Director, out.Genre, out.ReleaseDate, out.Trailer, out.Runtime = t.BareName(), yearText(t.Year), t.Plot, t.Cast, t.Director, t.Genre, t.ReleaseDate, t.Trailer, t.Runtime
	}
	return out
}

func (t *Title) PreferredExtension() string { return t.ExtensionIn(Scope{}) }

func (s *Section) prepare() {
	s.index = make(map[int64]*Title, len(s.Titles))
	for _, t := range s.Titles {
		s.index[t.ID] = t
	}
	s.list = s.encodeList(Art{})
	categories := make([]categoryRow, 0, len(s.Categories))
	for _, c := range s.Categories {
		categories = append(categories, categoryRow{ID: strconv.FormatInt(c.ID, 10), Name: c.Name})
	}
	s.categories = encodePayload(categories)
}

func (s *Section) encodeList(art Art) Payload {
	rows := make([]any, 0, len(s.Titles))
	for i, t := range s.Titles {
		rows = append(rows, s.row(i+1, t, t.CategoriesIn(s.scope)[0], art))
	}
	return encodePayload(rows)
}

// lazyPayload is built the first time it is asked for, once, however many ask at the same time.
type lazyPayload struct {
	once    sync.Once
	payload Payload
}

// List returns every row, with artwork where art leads it. The rows with artwork led are built when first asked for.
func (s *Section) List(art Art) Payload {
	if !art.On() {
		return s.list
	}
	found, _ := s.ledLists.LoadOrStore(art.prefix, &lazyPayload{})
	led := found.(*lazyPayload)
	led.once.Do(func() { led.payload = s.encodeList(art) })
	return led.payload
}

func (s *Section) CategoryList() Payload { return s.categories }

type categoryKey struct {
	category int64
	art      string
}

// ListCategory returns the rows of one category, with artwork where art leads it, built once per catalog generation.
func (s *Section) ListCategory(category int64, art Art) Payload {
	key := categoryKey{category: category, art: art.prefix}
	if cached, found := s.byCategory.Load(key); found {
		return cached.(Payload)
	}
	rows := []any{}
	for _, t := range s.Titles {
		if slices.Contains(t.CategoriesIn(s.scope), category) {
			rows = append(rows, s.row(len(rows)+1, t, category, art))
		}
	}
	payload := encodePayload(rows)
	s.byCategory.Store(key, payload)
	return payload
}
