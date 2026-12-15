package catalog

import (
	"slices"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/xtream"
)

// knownTMDB is what a resolver would know: ids given by account and copy, ids found by key and year, and entries.
type knownTMDB struct {
	given   map[string]tmdb.Ref
	found   map[tmdb.Key]tmdb.Ref
	entries map[tmdb.Ref]tmdb.Entry
}

func (k knownTMDB) Given(kind tmdb.Kind, account, id string) tmdb.Ref {
	return k.given[string(kind)+"|"+account+"|"+id]
}

func (k knownTMDB) Found(kind tmdb.Kind, name string, year int) tmdb.Ref {
	return k.found[tmdb.Key{Name: name, Year: year}]
}

func (k knownTMDB) Entry(ref tmdb.Ref) (tmdb.Entry, bool) {
	entry, found := k.entries[ref]
	return entry, found
}

func TestFilmsTakeTheirTMDBTitleTheirArtworkAndAreJoinedByIt(t *testing.T) {
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) { cfg.AvoidArtworkHosts = []string{"slow.example"} })
	key := func(name string) string {
		k, _, _ := builder.names.parse(name, "", "")
		return k
	}
	spanish, english := movie("10", "La sirenita (2023)", "1"), movie("20", "The Little Mermaid (2023)", "1")
	spanish.Icon = "https://slow.example/images/sirenita"
	heat := movie("30", "Heat (1995)", "1")
	heat.Icon, heat.Plot = "https://image.example/heat.jpg", "Their own plot."
	oldDune, newDune := movie("40", "Dune (1984)", "1"), movie("50", "Dune (2021)", "1")
	unknown := movie("60", "Unknown Film (2001)", "1")
	builder.SetTMDB(knownTMDB{
		given: map[string]tmdb.Ref{"movie|a|10": "movie:447277", "movie|b|30": "movie:949"},
		found: map[tmdb.Key]tmdb.Ref{
			{Name: key("The Little Mermaid"), Year: 2023}: "movie:447277",
			// A wrong id: the years keep the films apart all the same.
			{Name: key("Dune"), Year: 1984}: "movie:438631", {Name: key("Dune"), Year: 2021}: "movie:438631",
		},
		entries: map[tmdb.Ref]tmdb.Entry{
			"movie:447277": {Title: "La sirenita", Year: 2023, Poster: "/mermaid.jpg", Backdrop: "/sea.jpg", Plot: "Ariel."},
			"movie:949":    {Title: "Fuego contra fuego", Year: 1995, Poster: "/heat.jpg", Plot: "TMDB's plot."},
		},
	})

	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{spanish, oldDune, unknown}},
		account{"b", map[string]string{"1": "Drama"}, []xtream.Stream{english, heat, newDune}},
	)).Section(xtream.VOD)

	byName := map[string]*Title{}
	for _, title := range section.Titles {
		byName[title.BareName()] = title
	}
	mermaid := byName["La sirenita"]
	if mermaid == nil || len(mermaid.Copies) != 2 || mermaid.TMDB != "447277" {
		t.Fatalf("the two names of one film were not joined by their TMDB id: %v", names(section))
	}
	if mermaid.Icon != "https://image.tmdb.org/t/p/w500/mermaid.jpg" || mermaid.Backdrop[0] != "https://image.tmdb.org/t/p/w1280/sea.jpg" || mermaid.Plot != "Ariel." {
		t.Fatalf("a film with its poster on a host to avoid took %q, %v, %q", mermaid.Icon, mermaid.Backdrop, mermaid.Plot)
	}
	if h := byName["Heat"]; h.TMDB != "949" || h.Icon != heat.Icon.String() || h.Plot != "Their own plot." {
		t.Fatalf("a film with its own artwork and plot kept %q and %q, want them kept", h.Icon, h.Plot)
	}
	if dunes := slices.DeleteFunc(slices.Clone(section.Titles), func(t *Title) bool { return t.BareName() != "Dune" }); len(dunes) != 2 {
		t.Fatalf("films %d years apart sharing a TMDB id were joined", 2021-1984)
	}
	if section.Stats.TMDBTitles != 4 || section.Stats.TMDBMerges != 1 || section.Stats.TMDBArtwork != 1 {
		t.Fatalf("stats = %d titles, %d joins, %d posters; want 4, 1, 1", section.Stats.TMDBTitles, section.Stats.TMDBMerges, section.Stats.TMDBArtwork)
	}
	if want := section.wants; len(want) != 1 || want[0].Kind != tmdb.Movie || !slices.Equal(want[0].Names, []string{"Unknown Film"}) || want[0].Year != 2001 || want[0].Keys[0] != (tmdb.Key{Name: key("Unknown Film"), Year: 2001}) {
		t.Fatalf("titles to look up = %+v, want only Unknown Film (2001)", want)
	}
	for _, row := range decodeRows(t, section.List(Art{})) {
		if row["name"] == mermaid.Name && row["tmdb"] != "447277" {
			t.Fatalf("list row = %v, want its tmdb id", row)
		}
	}
}

func TestFilmsAndSeriesAreLookedUpInTurnNewestFirst(t *testing.T) {
	catalog := &Catalog{sections: map[xtream.Kind]*Section{
		xtream.VOD:    {wants: []tmdb.Want{{Names: []string{"f1"}}, {Names: []string{"f2"}}, {Names: []string{"f3"}}}},
		xtream.Series: {wants: []tmdb.Want{{Names: []string{"s1"}}}},
	}}
	var order []string
	for _, want := range catalog.Wants() {
		order = append(order, want.Names[0])
	}
	if !slices.Equal(order, []string{"f1", "s1", "f2", "f3"}) {
		t.Fatalf("order = %v", order)
	}
}

func seasonCatalog(streams ...xtream.Stream) *xtream.Catalog {
	return &xtream.Catalog{FetchedAt: time.Now(), Categories: map[xtream.Kind][]xtream.Category{xtream.Series: {{ID: "1", Name: "Drama"}}}, Streams: map[xtream.Kind][]xtream.Stream{xtream.Series: streams}}
}

func show(id, name, year string) xtream.Stream {
	return xtream.Stream{SeriesID: xtream.Text(id), Name: xtream.Text(name), Year: xtream.Text(year), CategoryID: "1"}
}

func seriesByName(section *Section) map[string][]*Title {
	byName := map[string][]*Title{}
	for _, title := range section.Titles {
		byName[title.Name] = append(byName[title.Name], title)
	}
	return byName
}

func TestSeasonsListedAsSeriesJoinTheirSeries(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build([]Source{
		// This provider dates each season by its own year.
		{Account: "a", Data: seasonCatalog(
			show("1", "Supernatural T1", "2005"), show("2", "Supernatural T15", "2019"),
			show("3", "Doctor Who T1", "2006"), show("4", "Doctor Who T2", "2006"), show("5", "Doctor Who T2", "2024"),
			show("6", "Charmed T3", "2001"), show("7", "Blacklist T1", "2013"), show("8", "Takki Temp.2", "2021"),
		)},
		// This one dates them by the series' first.
		{Account: "b", Data: seasonCatalog(
			show("1", "Supernatural", "2005"), show("2", "Charmed", "1998"), show("3", "Charmed", "2018"),
			show("4", "Blacklist TEMPORADA 9", "2013"), show("5", "Takki - T1", "2020"),
		)},
	}).Section(xtream.Series)

	byName := seriesByName(section)
	copies := func(name string) []Copy {
		if len(byName[name]) != 1 {
			t.Fatalf("series = %v, want one %q", names(section), name)
		}
		return byName[name][0].Copies
	}
	if got := copies("Supernatural (2005)"); len(got) != 3 || !slices.ContainsFunc(got, func(c Copy) bool { return c.ID == "2" && c.Season == 15 }) {
		t.Fatalf("Supernatural joined %+v, want its two seasons and the whole series, each copy with its season", got)
	}
	if len(copies("Doctor Who (2006)")) != 2 || len(copies("Doctor Who (2024)")) != 1 {
		t.Fatal("an account listing a season twice held one series")
	}
	if len(copies("Charmed (1998)")) != 2 || len(copies("Charmed (2018)")) != 1 {
		t.Fatal("a season joined the series of its name that started later")
	}
	if len(copies("Blacklist (2013)")) != 2 || len(copies("Takki (2020)")) != 2 {
		t.Fatalf("seasons dated by the series' first year were not joined: %v", names(section))
	}
	if len(section.Titles) != 7 || section.Stats.SeasonMerges != 6 {
		t.Fatalf("%d series and %d joins of seasons, want 7 and 6: %v", len(section.Titles), section.Stats.SeasonMerges, names(section))
	}
}

func TestSeasonsListedAsSeriesJoinTheirSeriesByTMDB(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	builder.SetTMDB(knownTMDB{given: map[string]tmdb.Ref{"tv|a|1": "tv:71446", "tv|b|9": "tv:71446"}})

	section := builder.Build([]Source{
		{Account: "a", Data: seasonCatalog(show("1", "Money Heist T5", "2021"), show("2", "Unknown Show T3", "2012"), show("3", "Unknown Show T1", "2010"))},
		{Account: "b", Data: seasonCatalog(show("9", "La casa de papel", "2017"))},
	}).Section(xtream.Series)

	byName := seriesByName(section)
	if heist := byName["La casa de papel (2017)"]; len(heist) != 1 || len(heist[0].Copies) != 2 || heist[0].TMDB != "71446" {
		t.Fatalf("series = %v, want a season named in another language joined with its series by its TMDB id", names(section))
	}
	if len(byName["Unknown Show (2010)"]) != 1 {
		t.Fatalf("series = %v, want the seasons of Unknown Show joined and dated by the first", names(section))
	}
	if want := section.wants; len(want) != 1 || !slices.Equal(want[0].Names, []string{"Unknown Show T1"}) || want[0].Year != 2010 || len(want[0].Keys) != 2 {
		t.Fatalf("titles to look up = %+v, want Unknown Show by its first season's name and year, under both keys", want)
	}
}
