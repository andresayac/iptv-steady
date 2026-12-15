package catalog

import (
	"sync"
	"time"

	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/xtream"
)

// Copy is one account's version of a title. Category is the category its account lists it in, 0 when hidden.
type Copy struct {
	Account   string
	ID        string
	Extension string
	Score     int
	Category  int64
	// Season is the season the copy's name gives, as in "Ozark T2", when its provider lists each season as a series.
	Season int
}

type Title struct {
	ID          int64
	Name        string
	Year        int
	Icon        string
	Rating      string
	Rating5     string
	Added       string
	Modified    string
	Plot        string
	Cast        string
	Director    string
	Genre       string
	ReleaseDate string
	Trailer     string
	Runtime     string
	EPG         string
	// TMDB is the film's or series' TMDB id, when known.
	TMDB       string
	Backdrop   []string
	Categories []int64
	Copies     []Copy
	// plain is a channel's name before the tags of its accounts.
	plain string
	// want is how to look the title up on TMDB, when its id is not known.
	want *tmdb.Want
}

// BareName is the title without the year suffix added for display.
func (t *Title) BareName() string {
	return trimYearSuffix(t.Name, t.Year)
}

type Category struct {
	ID    int64
	Name  string
	Count int
}

type AccountStats struct {
	Rows      int
	Titles    int
	Exclusive int
}

type Stats struct {
	RawRows      int
	BlockedRows  int
	Titles       int
	MultiAccount int
	PosterMerges int
	// SeasonMerges counts the joins of copies of seasons of a series, listed each as a series, with each other and with the
	// whole series.
	SeasonMerges int
	// GuideByName counts the channels that took the guide id of the guide channel of their name.
	GuideByName int
	// TMDBTitles counts the titles whose TMDB id is known; TMDBMerges, the joins of copies that share it; TMDBArtwork, the
	// titles that took their poster from TMDB.
	TMDBTitles, TMDBMerges, TMDBArtwork int
	Accounts                            map[string]*AccountStats
	BlockedContent                      map[string]int
	HiddenCategories                    map[string]int
}

type Section struct {
	Kind       xtream.Kind
	Titles     []*Title
	Categories []*Category
	Stats      Stats

	slim bool
	// tags are the accounts' channel tags; scope, the accounts whose titles this section shows, all for a whole section.
	tags       map[string]string
	scope      Scope
	views      sync.Map
	index      map[int64]*Title
	list       Payload
	categories Payload
	byCategory sync.Map
	// ledLists are the lists with artwork led through the proxy, by prefix, built when first asked for.
	ledLists sync.Map
	// wants are the titles to look up on TMDB, newest first.
	wants []tmdb.Want
}

func (s *Section) Lookup(id int64) *Title { return s.index[id] }

type Catalog struct {
	FetchedAt time.Time
	sections  map[xtream.Kind]*Section
	art       artHosts
}

func (c *Catalog) Section(kind xtream.Kind) *Section { return c.sections[kind] }

// Wants are the films and series to look up on TMDB, newest first, a film and a series in turn.
func (c *Catalog) Wants() []tmdb.Want {
	var films, series []tmdb.Want
	if section := c.sections[xtream.VOD]; section != nil {
		films = section.wants
	}
	if section := c.sections[xtream.Series]; section != nil {
		series = section.wants
	}
	wants := make([]tmdb.Want, 0, len(films)+len(series))
	for i := range max(len(films), len(series)) {
		if i < len(films) {
			wants = append(wants, films[i])
		}
		if i < len(series) {
			wants = append(wants, series[i])
		}
	}
	return wants
}
