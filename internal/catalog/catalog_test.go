package catalog

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"iptv-steady/internal/config"
	"iptv-steady/internal/testkit"
	"iptv-steady/internal/xtream"
)

func testNormalizer(t *testing.T) *normalizer {
	t.Helper()
	cfg := testkit.Config(t).Catalog
	n, err := newNormalizer(cfg.Identity, cfg.Categories.UppercaseWords)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// TestFoldDropsAccentsAsTheUnicodeChainDid holds fold to the result of the chain of transforms it once ran for every
// name: keys, and the numbers kept under them, must not change.
func TestFoldDropsAccentsAsTheUnicodeChainDid(t *testing.T) {
	chain := transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC)
	names := []string{
		"", "plain ascii 2024", "ACCIÓN", "Pokémon", "Ñandú", "Ça Va", "Mãe", "ÜBER", "Tiếng Việt", "한국어", "日本語",
		"Ελληνικά", "Ölçü", "e\u0301", "\u01c4", "İstanbul", "\ufb01lm", "emoji 😀", "\xff broken", "Ⅻ",
		"a" + strings.Repeat("\u0301", 40) + "b",
	}
	for _, name := range names {
		want, _, err := transform.String(chain, strings.ToLower(name))
		if err != nil {
			want = strings.ToLower(name)
		}
		if got := fold(name); got != want {
			t.Errorf("fold(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestParseTitle(t *testing.T) {
	n := testNormalizer(t)
	cases := []struct {
		name, yearField, wantKey string
		wantYear                 int
	}{
		{"Guardianes de la galaxia (2014).", "", "guardianes de la galaxia", 2014},
		{"La noche del demonio [2010, PG-13, 6.9][Full HD - Latino-Ingles][CruzCrispin]", "", "la noche del demonio", 2010},
		{"Brigada A   Los magníficos (2010)", "", "brigada a los magnificos", 2010},
		{"Brigada A: Los magníficos (2010)", "", "brigada a los magnificos", 2010},
		{"Shut In (Dual)", "", "shut in", 0},
		{"LAT - Avatar (2009)", "", "avatar", 2009},
		{"Five Nights at Freddy's 2 (2025) - CAM SUBTITULADA", "", "five nights at freddy s 2", 2025},
		{"the last sharknado its about time 2018", "", "the last sharknado its about time", 2018},
		{"Blade Runner 2049 (2017)", "", "blade runner 2049", 2017},
		{"1917 (2019)", "", "1917", 2019},
		{"2012", "2009", "2012", 2009},
		{"Copia de El supersabio", "", "el supersabio", 0},
		{"Amazon_ Jeff Bezos _ DW Documental(720P_HD)", "", "amazon jeff bezos dw documental", 0},
		{"Alvin y las ardillas 2 (2009)", "", "alvin las ardillas 2", 2009},
	}
	for _, c := range cases {
		key, year, _ := n.parse(c.name, c.yearField, "")
		if key != c.wantKey || year != c.wantYear {
			t.Errorf("parse(%q) = %q, %d; want %q, %d", c.name, key, year, c.wantKey, c.wantYear)
		}
	}
}

func TestParseTitleKeepsNonLatinNames(t *testing.T) {
	key, year, _ := testNormalizer(t).parse("僕のヒーローアカデミア (2018)", "", "")
	if key == "" || year != 2018 {
		t.Fatalf("key %q, year %d", key, year)
	}
}

func TestDisplayName(t *testing.T) {
	n := testNormalizer(t)
	cases := []struct {
		name string
		year int
		want string
	}{
		{"La noche del demonio [2010, PG-13, 6.9][Full HD - Latino-Ingles][CruzCrispin]", 2010, "La noche del demonio"},
		{"Shut In (Dual)", 0, "Shut In"},
		{"Shut In (Encerrada) (2022)", 2022, "Shut In (Encerrada)"},
		{"El prodigio HD", 0, "El prodigio"},
		{"the last sharknado its about time 2018", 2018, "The Last Sharknado Its About Time"},
		{"BAJO LA ESCALERA DE JACOB", 0, "Bajo La Escalera De Jacob"},
	}
	for _, c := range cases {
		if got := n.display(c.name, c.year); got != c.want {
			t.Errorf("display(%q) = %q; want %q", c.name, got, c.want)
		}
	}
}

func TestCategoryIdentityIgnoresDecoration(t *testing.T) {
	c, err := newCategorizer(testkit.Config(t).Catalog.Categories, false)
	if err != nil {
		t.Fatal(err)
	}
	groups := [][]string{
		{"🎞️ VOD | COMEDIA", "♦️ CINE COMEDIA", "⭐️VOD COMEDIA 2"},
		{"⭐️VOD ROMANCE 1", "⭐️VOD ROMANCE 2", "♦️ CINE ROMANCE"},
	}
	for _, group := range groups {
		first, _ := c.identify(group[0])
		for _, name := range group[1:] {
			if key, _ := c.identify(name); key != first {
				t.Errorf("identify(%q) = %q; want %q", name, key, first)
			}
		}
	}
	if _, shown := c.identify("♦️ CINE ACCION"); shown != "Acción" {
		t.Errorf("alias = %q", shown)
	}
	if key, shown := c.identify(""); shown != "Others" || key == "" {
		t.Errorf("fallback = %q, %q", key, shown)
	}
}

func TestSectionRulesOnlyApplyToTheirSection(t *testing.T) {
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) {
		cfg.Categories.Aliases = map[string]string{"chile": "Cine Chileno", "others": "Otros"}
		cfg.Categories.Sections = map[string]config.CategorySection{"live": {Aliases: map[string]string{"chile": "Chile TV"}, Pinned: []string{"^chile"}}}
	})
	if _, shown := builder.categories[xtream.VOD].identify("Chile"); shown != "Cine Chileno" {
		t.Errorf("vod = %q", shown)
	}
	if _, shown := builder.categories[xtream.Live].identify("Chile"); shown != "Chile TV" {
		t.Errorf("live = %q", shown)
	}
	if _, shown := builder.categories[xtream.Live].identify(""); shown != "Otros" {
		t.Errorf("fallback = %q", shown)
	}
	if rank := builder.categories[xtream.Live].pinRank("chile tv"); rank != 0 {
		t.Errorf("live pin rank = %d", rank)
	}
	if rank := builder.categories[xtream.VOD].pinRank("premieres 2026"); rank != 0 {
		t.Errorf("vod pin rank = %d", rank)
	}
}

func liveSource(categories map[string]string, streams ...xtream.Stream) []Source {
	var list []xtream.Category
	for id, name := range categories {
		list = append(list, xtream.Category{ID: xtream.Text(id), Name: xtream.Text(name)})
	}
	return []Source{{Account: "a", Data: &xtream.Catalog{
		FetchedAt:  time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{xtream.Live: list},
		Streams:    map[xtream.Kind][]xtream.Stream{xtream.Live: streams},
	}}}
}

func withLiveAliases(t *testing.T, ids *IDs, aliases map[string]string) *Builder {
	t.Helper()
	cfg := testkit.Config(t).Catalog
	cfg.Categories.Sections = map[string]config.CategorySection{"live": {Aliases: aliases}}
	builder, err := NewBuilder(cfg, ids)
	if err != nil {
		t.Fatal(err)
	}
	return builder
}

func TestRenamingALiveCategoryKeepsChannelNumbers(t *testing.T) {
	channels := liveSource(map[string]string{"1": "TV Colombia"}, movie("10", "Caracol", "1"))
	original, ids := newTestBuilder(t, nil)
	before := original.Build(channels).Section(xtream.Live).Titles[0].ID

	section := withLiveAliases(t, ids, map[string]string{"tv colombia": "Colombia"}).Build(channels).Section(xtream.Live)

	if section.Titles[0].ID != before || section.Categories[0].Name != "Colombia" {
		t.Fatalf("id %d, want %d; categories %+v", section.Titles[0].ID, before, section.Categories)
	}
}

func TestJoiningLiveCategoriesJoinsChannelsAndKeepsOldNumbers(t *testing.T) {
	channels := liveSource(map[string]string{"1": "TV Colombia", "2": "Colombia Tvº"}, movie("10", "Caracol", "1"), movie("20", "Caracol", "2"))
	original, ids := newTestBuilder(t, nil)
	separate := original.Build(channels).Section(xtream.Live).Titles
	if len(separate) != 2 {
		t.Fatalf("titles before = %v", len(separate))
	}

	section := withLiveAliases(t, ids, map[string]string{"tv colombia": "Colombia", "colombia tvº": "Colombia"}).Build(channels).Section(xtream.Live)

	if len(section.Titles) != 1 || len(section.Titles[0].Copies) != 2 || len(section.Categories) != 1 {
		t.Fatalf("titles %d, categories %d", len(section.Titles), len(section.Categories))
	}
	for _, old := range separate {
		if ids.Resolve(old.ID) != section.Titles[0].ID {
			t.Errorf("number %d no longer reaches the channel", old.ID)
		}
	}
}

type account struct {
	name       string
	categories map[string]string
	streams    []xtream.Stream
}

func sources(accounts ...account) []Source {
	out := make([]Source, 0, len(accounts))
	for _, a := range accounts {
		var categories []xtream.Category
		for id, name := range a.categories {
			categories = append(categories, xtream.Category{ID: xtream.Text(id), Name: xtream.Text(name)})
		}
		out = append(out, Source{Account: a.name, Data: &xtream.Catalog{
			FetchedAt:  time.Now(),
			Categories: map[xtream.Kind][]xtream.Category{xtream.VOD: categories},
			Streams:    map[xtream.Kind][]xtream.Stream{xtream.VOD: a.streams},
		}})
	}
	return out
}

func newTestBuilder(t *testing.T, tune func(*config.Catalog)) (*Builder, *IDs) {
	t.Helper()
	cfg := testkit.Config(t).Catalog
	if tune != nil {
		tune(&cfg)
	}
	ids, err := LoadIDs(filepath.Join(t.TempDir(), "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	builder, err := NewBuilder(cfg, ids)
	if err != nil {
		t.Fatal(err)
	}
	return builder, ids
}

func names(section *Section) []string {
	out := make([]string, 0, len(section.Titles))
	for _, title := range section.Titles {
		out = append(out, title.Name)
	}
	slices.Sort(out)
	return out
}

func movie(id, name, category string) xtream.Stream {
	return xtream.Stream{StreamID: xtream.Text(id), Name: xtream.Text(name), CategoryID: xtream.Text(category), Extension: "mp4"}
}

func TestSameTitleFromSeveralAccountsBecomesOne(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	catalog := builder.Build(sources(
		account{"a", map[string]string{"1": "⭐️VOD DRAMA"}, []xtream.Stream{movie("10", "Matrix (1999)", "1")}},
		account{"b", map[string]string{"7": "♦️ CINE DRAMA"}, []xtream.Stream{movie("70", "Matrix [1999, R][Full HD - Latino][Uploader]", "7")}},
		account{"c", map[string]string{"3": "Drama"}, []xtream.Stream{movie("30", "Matrix (2000)", "3"), movie("31", "Matrix (2021)", "3")}},
	))
	section := catalog.Section(xtream.VOD)
	if want := []string{"Matrix (1999)", "Matrix (2021)"}; !slices.Equal(names(section), want) {
		t.Fatalf("titles = %v", names(section))
	}
	if len(section.Categories) != 1 {
		t.Fatalf("categories = %d", len(section.Categories))
	}
	for _, title := range section.Titles {
		if title.Name == "Matrix (1999)" && len(title.Copies) != 3 {
			t.Fatalf("copies = %+v", title.Copies)
		}
	}
}

func TestSharedPosterJoinsTranslatedTitles(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	poster := "https://image.tmdb.org/t/p/w500/abcdefghijklmnopqrstuvwxyz.jpg"
	first, second := movie("1", "Pet Sematary (2019)", "1"), movie("2", "Cementerio maldito (2019)", "1")
	first.Icon, second.Icon = xtream.Text(poster), xtream.Text(poster)
	section := builder.Build(sources(account{"a", map[string]string{"1": "Terror"}, []xtream.Stream{first, second}})).Section(xtream.VOD)
	if len(section.Titles) != 1 {
		t.Fatalf("titles = %v", names(section))
	}
}

func TestTheEditionsOfAnAnnualEventStayApart(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	poster := xtream.Text("https://image.tmdb.org/t/p/w500/wweRoyalRumbleLogoPoster01.jpg")
	edition := func(id, name string) xtream.Stream {
		stream := movie(id, name, "1")
		stream.Icon = poster
		return stream
	}
	categories := map[string]string{"1": "Wrestling"}
	section := builder.Build(sources(
		account{"a", categories, []xtream.Stream{
			edition("1", "WWE Royal Rumble 2019"), edition("2", "WWE Royal Rumble 2020"),
			edition("3", "WWE Royal Rumble 2021"), edition("4", "WWE Royal Rumble 2022"),
		}},
		account{"b", categories, []xtream.Stream{edition("9", "WWE Royal Rumble 2020")}},
	)).Section(xtream.VOD)

	want := []string{"WWE Royal Rumble (2019)", "WWE Royal Rumble (2020)", "WWE Royal Rumble (2021)", "WWE Royal Rumble (2022)"}
	if !slices.Equal(names(section), want) {
		t.Fatalf("titles = %v", names(section))
	}
	for _, title := range section.Titles {
		if copies := len(title.Copies); (title.Name == "WWE Royal Rumble (2020)") != (copies == 2) {
			t.Fatalf("%s has %d copies", title.Name, copies)
		}
	}
}

func TestATitleThatSplitsKeepsItsNumberWhereItsFirstCopyIs(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	categories := map[string]string{"1": "Wrestling"}
	first := account{"a", categories, []xtream.Stream{movie("1", "WWE Royal Rumble 2021", "1")}}
	before := builder.Build(sources(first, account{"b", categories, []xtream.Stream{movie("8", "WWE Royal Rumble 2020", "1")}})).Section(xtream.VOD)
	if len(before.Titles) != 1 {
		t.Fatalf("titles = %v", names(before))
	}

	after := builder.Build(sources(first, account{"b", categories, []xtream.Stream{
		movie("8", "WWE Royal Rumble 2020", "1"), movie("9", "WWE Royal Rumble 2021", "1"),
	}})).Section(xtream.VOD)

	for _, title := range after.Titles {
		if leads := title.Copies[0].Account == "a"; leads != (title.ID == before.Titles[0].ID) {
			t.Fatalf("%s (copies %v) has number %d; the title had %d", title.Name, title.Copies, title.ID, before.Titles[0].ID)
		}
	}
}

func TestAFilmOneAccountListsTwiceAYearApartStaysOneTitle(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Action"}, []xtream.Stream{movie("1", "300 (2007)", "1"), movie("2", "300 - 2006", "1")}},
	)).Section(xtream.VOD)

	if len(section.Titles) != 1 || len(section.Titles[0].Copies) != 2 {
		t.Fatalf("titles = %v", names(section))
	}
}

func TestATitleNeverSpansYearsFartherApartThanTheTolerance(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	poster := xtream.Text("https://image.tmdb.org/t/p/w500/akiraPosterSharedByRemakes1.jpg")
	film := func(id, name string) xtream.Stream {
		stream := movie(id, name, "1")
		stream.Icon = poster
		return stream
	}
	categories := map[string]string{"1": "Anime"}
	section := builder.Build(sources(
		account{"a", categories, []xtream.Stream{film("1", "Akira (1988)")}},
		account{"b", categories, []xtream.Stream{film("2", "Akira")}},
		account{"c", categories, []xtream.Stream{film("3", "Akira (2016)"), movie("4", "Matrix (1999)", "1")}},
		account{"d", categories, []xtream.Stream{movie("5", "Matrix (2000)", "1")}},
		account{"e", categories, []xtream.Stream{movie("6", "Matrix (2001)", "1")}},
	)).Section(xtream.VOD)

	for _, title := range section.Titles {
		if len(title.Copies) > 2 {
			t.Fatalf("%s joins %d copies: %v", title.Name, len(title.Copies), names(section))
		}
	}
	if len(section.Titles) != 4 {
		t.Fatalf("titles = %v", names(section))
	}
}

func TestBlockedContentDisappearsEvenFromOtherCategories(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Adult Movies", "2": "Drama", "3": "Cartoons Adult"}, []xtream.Stream{
			movie("10", "Hidden (2001)", "1"),
			movie("11", "Visible (2002)", "2"),
			movie("12", "(OFFLINE) Gone (2003)", "2"),
			movie("13", "Rick (2013)", "3"),
		}},
		account{"b", map[string]string{"5": "Drama"}, []xtream.Stream{movie("50", "Hidden (2001)", "5")}},
	)).Section(xtream.VOD)
	if want := []string{"Rick (2013)", "Visible (2002)"}; !slices.Equal(names(section), want) {
		t.Fatalf("titles = %v; want %v", names(section), want)
	}
}

func TestHiddenCategoryOnlyHidesTheCategory(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build(sources(account{"a", map[string]string{"1": "Karaoke", "2": "Drama"}, []xtream.Stream{
		movie("10", "Only Karaoke (2001)", "1"),
		movie("11", "Listed Twice (2002)", "1"),
		movie("12", "Listed Twice (2002)", "2"),
	}})).Section(xtream.VOD)
	if want := []string{"Listed Twice (2002)"}; !slices.Equal(names(section), want) {
		t.Fatalf("titles = %v", names(section))
	}
	if len(section.Categories) != 1 || section.Categories[0].Name != "Drama" {
		t.Fatalf("categories = %+v", section.Categories)
	}
}

func TestAdultFlagFromProviderIsHonored(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	flagged := movie("10", "Flagged (2001)", "1")
	flagged.IsAdult = "1"
	section := builder.Build(sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{flagged}})).Section(xtream.VOD)
	if len(section.Titles) != 0 {
		t.Fatalf("titles = %v", names(section))
	}
}

func TestCopiesAreRankedByConfiguredTraits(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{movie("10", "Up (2009) CAM", "1")}},
		account{"b", map[string]string{"1": "Drama"}, []xtream.Stream{movie("20", "Up (2009) (Sub)", "1")}},
		account{"c", map[string]string{"1": "Drama"}, []xtream.Stream{movie("30", "Up (2009) (Lat)", "1")}},
		account{"d", map[string]string{"1": "Drama"}, []xtream.Stream{movie("40", "Up (2009)", "1")}},
	)).Section(xtream.VOD)
	var order []string
	for _, version := range section.Titles[0].Copies {
		order = append(order, version.Account)
	}
	if want := []string{"c", "d", "b", "a"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v; want %v", order, want)
	}
}

func TestLabelMarksTitlesThatOnlyHaveWeakCopies(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	section := builder.Build(sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{movie("10", "Up (2009) CAM", "1")}})).Section(xtream.VOD)
	if section.Titles[0].Name != "Up (2009) [CAM]" {
		t.Fatalf("name = %q", section.Titles[0].Name)
	}
}

func TestMergingCanBeDisabled(t *testing.T) {
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) { cfg.Merge.VOD = false })
	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{movie("10", "Up (2009)", "1")}},
		account{"b", map[string]string{"1": "Drama"}, []xtream.Stream{movie("20", "Up (2009)", "1")}},
	)).Section(xtream.VOD)
	if len(section.Titles) != 2 {
		t.Fatalf("titles = %d", len(section.Titles))
	}
}

// orderedSource keeps categories in the order the provider lists them, which the map-based helper cannot.
func orderedSource(name string, categories []xtream.Category, streams ...xtream.Stream) Source {
	return Source{Account: name, Data: &xtream.Catalog{
		FetchedAt:  time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{xtream.VOD: categories},
		Streams:    map[xtream.Kind][]xtream.Stream{xtream.VOD: streams},
	}}
}

func originalNamesSources() []Source {
	return []Source{
		orderedSource("a", []xtream.Category{{ID: "1", Name: "⭐️VOD DRAMA"}, {ID: "2", Name: "Acción"}},
			movie("10", "Matrix (1999) [LAT]", "1"), movie("11", "Up (2009) CAM", "2")),
		orderedSource("b", []xtream.Category{{ID: "5", Name: "Zeta"}, {ID: "6", Name: "acción "}},
			movie("50", "Matrix [1999, R][Full HD - Latino]", "6"), movie("51", "Solo (2018)", "5")),
	}
}

func categoryNamesOf(section *Section) []string {
	out := make([]string, 0, len(section.Categories))
	for _, c := range section.Categories {
		out = append(out, c.Name)
	}
	return out
}

func TestOriginalNamesKeepProviderNamesAndOrder(t *testing.T) {
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) { cfg.OriginalNames, cfg.Categories.Pinned = true, nil })
	section := builder.Build(originalNamesSources()).Section(xtream.VOD)

	if got, want := names(section), []string{"Matrix (1999) [LAT]", "Solo (2018)", "Up (2009) CAM"}; !slices.Equal(got, want) {
		t.Fatalf("names = %q; want %q", got, want)
	}
	if got, want := categoryNamesOf(section), []string{"⭐️VOD DRAMA", "Acción", "Zeta", "acción"}; !slices.Equal(got, want) {
		t.Fatalf("categories = %q; want the providers' names in their order %q", got, want)
	}
}

func TestPinsStillApplyToOriginalNames(t *testing.T) {
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) { cfg.OriginalNames, cfg.Categories.Pinned = true, []string{"^zeta"} })
	section := builder.Build(originalNamesSources()).Section(xtream.VOD)

	if got, want := categoryNamesOf(section), []string{"Zeta", "⭐️VOD DRAMA", "Acción", "acción"}; !slices.Equal(got, want) {
		t.Fatalf("categories = %q; want %q", got, want)
	}
}

func TestSwitchingToOriginalNamesKeepsTitleNumbers(t *testing.T) {
	ids, err := LoadIDs(filepath.Join(t.TempDir(), "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	numbers := func(original bool) map[string]int64 {
		cfg := testkit.Config(t).Catalog
		cfg.OriginalNames = original
		builder, err := NewBuilder(cfg, ids)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]int64{}
		for _, title := range builder.Build(originalNamesSources()).Section(xtream.VOD).Titles {
			out[title.Copies[0].Account+title.Copies[0].ID] = title.ID
		}
		return out
	}

	before, after := numbers(false), numbers(true)

	if len(before) != 3 || !maps.Equal(before, after) {
		t.Fatalf("numbers changed from %v to %v", before, after)
	}
}

func TestAccountsCanLimitTheSectionsTheyPublish(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	listed := sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{movie("10", "Up (2009)", "1")}})
	listed[0].Sections = []string{"series"}
	if section := builder.Build(listed).Section(xtream.VOD); len(section.Titles) != 0 {
		t.Fatalf("titles = %v", names(section))
	}
	listed[0].Sections = []string{"vod"}
	if section := builder.Build(listed).Section(xtream.VOD); len(section.Titles) != 1 {
		t.Fatalf("titles = %v", names(section))
	}
}

func TestEarliestDateKeepsTitlesFromReappearingAsNew(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	first, second := movie("10", "Up (2009)", "1"), movie("20", "Up (2009)", "1")
	first.Added, second.Added = "200", "100"
	section := builder.Build(sources(
		account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{first}},
		account{"b", map[string]string{"1": "Drama"}, []xtream.Stream{second}},
	)).Section(xtream.VOD)
	if section.Titles[0].Added != "100" {
		t.Fatalf("added = %q", section.Titles[0].Added)
	}
}

func TestIDsSurviveRebuildsAndMerges(t *testing.T) {
	builder, ids := newTestBuilder(t, nil)
	poster := xtream.Text("https://image.tmdb.org/t/p/w500/abcdefghijklmnopqrstuvwxyz.jpg")
	first := movie("1", "Pet Sematary (2019)", "1")
	first.Icon = poster
	second := movie("2", "Cementerio maldito (2019)", "1")
	categories := map[string]string{"1": "Terror"}

	before := builder.Build(sources(account{"a", categories, []xtream.Stream{first, second}})).Section(xtream.VOD)
	if len(before.Titles) != 2 {
		t.Fatalf("titles = %d", len(before.Titles))
	}
	again := builder.Build(sources(account{"a", categories, []xtream.Stream{first, second}})).Section(xtream.VOD)
	if before.Titles[0].ID != again.Titles[0].ID || before.Titles[1].ID != again.Titles[1].ID {
		t.Fatal("IDs changed between identical builds")
	}

	second.Icon = poster
	merged := builder.Build(sources(account{"a", categories, []xtream.Stream{first, second}})).Section(xtream.VOD)
	if len(merged.Titles) != 1 {
		t.Fatalf("titles = %d", len(merged.Titles))
	}
	for _, title := range before.Titles {
		if merged.Lookup(ids.Resolve(title.ID)) == nil {
			t.Fatalf("old ID %d stopped resolving", title.ID)
		}
	}
}

func TestIDsArePersisted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ids.json")
	ids, err := LoadIDs(path)
	if err != nil {
		t.Fatal(err)
	}
	assigned := ids.Assign("key")
	episode := ids.AssignEpisode(7, 1, 2)
	if err := ids.Save(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadIDs(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Assign("key") != assigned {
		t.Fatal("key changed after reload")
	}
	if series, found := reloaded.EpisodeSeries(episode); !found || series != 7 {
		t.Fatalf("episode series = %d, %v", series, found)
	}
}

func TestEpisodesKeepTheirNumbersWhenTheirSeriesMerges(t *testing.T) {
	ids, err := LoadIDs(filepath.Join(t.TempDir(), "ids.json"))
	if err != nil {
		t.Fatal(err)
	}
	first := ids.GroupID([]string{"series|ozark t1|2017"}, map[int64]bool{})
	second := ids.GroupID([]string{"series|ozark t2|2018"}, map[int64]bool{})
	watched := ids.AssignEpisode(second, 2, 3)

	merged := ids.GroupID([]string{"series|ozark t1|2017", "series|ozark t2|2018"}, map[int64]bool{})
	formers := ids.Formers(merged)

	if merged != first || !slices.Equal(formers, []int64{second}) {
		t.Fatalf("merged into %d with formers %v, want %d with [%d]", merged, formers, first, second)
	}
	if episode := ids.AssignEpisodeOf(merged, formers, 2, 3); episode != watched {
		t.Fatalf("an episode watched before its series merged has number %d, want %d", episode, watched)
	}
	if series, _ := ids.EpisodeSeries(watched); series != merged {
		t.Fatalf("the episode belongs to series %d, want %d", series, merged)
	}
	if ids.AssignEpisodeOf(merged, formers, 2, 4) == watched {
		t.Fatal("another episode took the number of a watched one")
	}
}

func TestSlimListsOmitHeavyFields(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)
	stream := movie("10", "Up (2009)", "1")
	stream.Plot = "a long synopsis"
	section := builder.Build(sources(account{"a", map[string]string{"1": "Drama"}, []xtream.Stream{stream}})).Section(xtream.VOD)
	row := section.row(1, section.Titles[0], section.Titles[0].Categories[0], Art{}).(vodRow)
	if row.Plot != "" {
		t.Fatal("slim rows should not carry the plot")
	}
	if section.Titles[0].Plot == "" {
		t.Fatal("the plot should stay available for details")
	}
}

func TestChannelNamesShowTheTagsOfTheAccountsCarryingThem(t *testing.T) {
	channels := func(account, id, name string) Source {
		return Source{Account: account, Data: &xtream.Catalog{
			FetchedAt:  time.Now(),
			Categories: map[xtream.Kind][]xtream.Category{xtream.Live: {{ID: "1", Name: "Colombia"}}, xtream.VOD: {{ID: "1", Name: "Drama"}}},
			Streams: map[xtream.Kind][]xtream.Stream{
				xtream.Live: {movie(id, name, "1"), movie(id+"1", name, "1")},
				xtream.VOD:  {movie(id, "Matrix (1999)", "1")},
			},
		}}
	}
	all := []Source{channels("first", "10", "Caracol"), channels("second", "20", "Caracol"), channels("untagged", "30", "Caracol TV")}
	builder, _ := newTestBuilder(t, nil)
	before := builder.Build(all).Section(xtream.Live)

	catalog := builder.Build(withTags(all, map[string]string{"first": "MH", "second": "GP"}))

	section := catalog.Section(xtream.Live)
	if want := []string{"Caracol TV", "Caracol [MH+GP]"}; !slices.Equal(names(section), want) {
		t.Fatalf("channels = %v, want %v", names(section), want)
	}
	for at, title := range section.Titles {
		if title.ID != before.Titles[at].ID {
			t.Fatalf("tagging %q changed its number", title.Name)
		}
	}
	if movies := names(catalog.Section(xtream.VOD)); !slices.Equal(movies, []string{"Matrix (1999)"}) {
		t.Fatalf("movies = %v; tags are for channels only", movies)
	}
}

func colombianChannels(account, id string, channels ...string) Source {
	streams := make([]xtream.Stream, 0, len(channels))
	for i, name := range channels {
		streams = append(streams, movie(fmt.Sprintf("%s%d", id, i), name, "1"))
	}
	return Source{Account: account, Data: &xtream.Catalog{
		FetchedAt:  time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{xtream.Live: {{ID: "1", Name: "Colombia"}}},
		Streams:    map[xtream.Kind][]xtream.Stream{xtream.Live: streams},
	}}
}

// withTags gives the sources the channel tags of their accounts.
func withTags(sources []Source, tags map[string]string) []Source {
	tagged := slices.Clone(sources)
	for i := range tagged {
		tagged[i].Tag = tags[tagged[i].Account]
	}
	return tagged
}

func perAccountBuilder(t *testing.T, ids *IDs) *Builder {
	t.Helper()
	cfg := testkit.Config(t).Catalog
	cfg.Merge.LivePerAccount = true
	builder, err := NewBuilder(cfg, ids)
	if err != nil {
		t.Fatal(err)
	}
	return builder
}

func channelNumbers(section *Section) map[string]int64 {
	numbers := map[string]int64{}
	for _, title := range section.Titles {
		numbers[title.Name] = title.ID
	}
	return numbers
}

func TestChannelsSplitByAccountKeepTheirNumbers(t *testing.T) {
	all := withTags([]Source{
		colombianChannels("first", "10", "Caracol", "Caracol"),
		colombianChannels("second", "20", "Caracol", "Caracol TV"),
	}, map[string]string{"first": "A", "second": "B"})
	joined, ids := newTestBuilder(t, nil)
	before := channelNumbers(joined.Build(withTags(all, nil)).Section(xtream.Live))
	split := perAccountBuilder(t, ids)

	section := split.Build(all).Section(xtream.Live)

	if want := []string{"Caracol TV [B]", "Caracol [A]", "Caracol [B]"}; !slices.Equal(names(section), want) {
		t.Fatalf("channels = %v, want %v", names(section), want)
	}
	for _, title := range section.Titles {
		if title.Name == "Caracol [A]" && len(title.Copies) != 2 {
			t.Fatalf("%q has %d copies; an account's own feeds should still join", title.Name, len(title.Copies))
		}
	}
	after := channelNumbers(section)
	if after["Caracol [A]"] != before["Caracol"] || after["Caracol TV [B]"] != before["Caracol TV"] {
		t.Fatalf("numbers before %v, after %v: the first account and lone channels should keep theirs", before, after)
	}
	if fresh := after["Caracol [B]"]; fresh == before["Caracol"] || fresh == before["Caracol TV"] {
		t.Fatalf("the second account's channel reused number %d", fresh)
	}
	if again := channelNumbers(split.Build(all).Section(xtream.Live)); !maps.Equal(again, after) {
		t.Fatalf("numbers moved on the next build: %v, then %v", after, again)
	}
	if alone := channelNumbers(split.Build(all[1:]).Section(xtream.Live)); alone["Caracol [B]"] != after["Caracol [B]"] {
		t.Fatalf("with the first account gone, the second's channel moved from %d to %d", after["Caracol [B]"], alone["Caracol [B]"])
	}
	if back := channelNumbers(joined.Build(withTags(all, nil)).Section(xtream.Live)); back["Caracol"] != before["Caracol"] {
		t.Fatalf("joining the channels again gave number %d, want %d", back["Caracol"], before["Caracol"])
	}
}

func TestTheAccountWhoseCopyPlayedFirstKeepsTheChannelsNumber(t *testing.T) {
	tags := map[string]string{"first": "A", "second": "B", "newcomer": "N"}
	all := withTags([]Source{colombianChannels("first", "10", "Caracol"), colombianChannels("second", "20", "Caracol Latino")}, tags)
	joined, ids := newTestBuilder(t, nil)
	number := joined.Build(withTags(all, nil)).Section(xtream.Live).Titles[0].ID
	split := perAccountBuilder(t, ids)

	after := channelNumbers(split.Build(all).Section(xtream.Live))

	if after["Caracol Latino [B]"] != number {
		t.Fatalf("numbers %v: the better copy, from the second account, played first and should keep %d", after, number)
	}
	withNewcomer := withTags(append([]Source{colombianChannels("newcomer", "30", "Caracol Latino")}, all...), tags)
	later := channelNumbers(split.Build(withNewcomer).Section(xtream.Live))
	if later["Caracol Latino [B]"] != number || later["Caracol Latino [N]"] == number {
		t.Fatalf("numbers %v: a new account took number %d from the channel that holds it", later, number)
	}
}

func TestChannelsMoveIntoACategoryByTheirName(t *testing.T) {
	all := []Source{{Account: "a", Data: &xtream.Catalog{
		FetchedAt: time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{
			xtream.Live: {{ID: "1", Name: "Deportes"}, {ID: "2", Name: "Internacional"}, {ID: "3", Name: "Religión"}, {ID: "4", Name: "Colombia Deportes"}},
			xtream.VOD:  {{ID: "1", Name: "Drama"}},
		},
		Streams: map[xtream.Kind][]xtream.Stream{
			xtream.Live: {movie("10", "WIN SPORTS HD", "1"), movie("11", "Win+ Fútbol", "2"), movie("12", "Channel WIN", "3"), movie("13", "ESPN", "1"), movie("14", "Caracol", "4")},
			xtream.VOD:  {movie("10", "Win Sports (2020)", "1")},
		},
	}}}
	plain, ids := newTestBuilder(t, nil)
	before := channelNumbers(plain.Build(all).Section(xtream.Live))
	cfg := testkit.Config(t).Catalog
	cfg.Categories.Sections = map[string]config.CategorySection{
		"live": {ByName: []config.NamedCategory{{Pattern: `\bwin\s*(sports?\b|\+)`, Category: "Colombia Deportes"}}},
	}
	builder, err := NewBuilder(cfg, ids)
	if err != nil {
		t.Fatal(err)
	}

	catalog := builder.Build(all)

	section := catalog.Section(xtream.Live)
	shown := map[int64]string{}
	for _, c := range section.Categories {
		shown[c.ID] = c.Name
	}
	want := map[string]string{"WIN SPORTS HD": "Colombia Deportes", "Win+ Fútbol": "Colombia Deportes", "Channel WIN": "Religión", "ESPN": "Deportes", "Caracol": "Colombia Deportes"}
	for _, title := range section.Titles {
		if len(title.Categories) != 1 || shown[title.Categories[0]] != want[title.Name] {
			t.Fatalf("%q is in %v, want %q", title.Name, title.Categories, want[title.Name])
		}
		if title.ID != before[title.Name] {
			t.Fatalf("moving %q changed its number from %d to %d", title.Name, before[title.Name], title.ID)
		}
	}
	if movies := categoryNamesOf(catalog.Section(xtream.VOD)); !slices.Equal(movies, []string{"Drama"}) {
		t.Fatalf("movie categories = %v; a rule for live moves only channels", movies)
	}
}

func TestAMoveByNameNeedsAValidPatternAndACategory(t *testing.T) {
	for _, rule := range []config.NamedCategory{{Pattern: `win(`, Category: "Sports"}, {Pattern: `win`, Category: " "}} {
		cfg := testkit.Config(t).Catalog
		cfg.Categories.ByName = []config.NamedCategory{rule}
		if _, err := NewBuilder(cfg, nil); err == nil {
			t.Fatalf("rule %+v was accepted", rule)
		}
	}
}

func TestWinSportsAndWinSportsPlusStayApart(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)

	section := builder.Build([]Source{colombianChannels("a", "10", "WIN SPORTS HD", "WIN SPORTS+ HD", "Win Sports +", "A+E", "Cine +18", "Cine 18")}).Section(xtream.Live)

	copies := map[string]int{}
	for _, title := range section.Titles {
		copies[title.Name] = len(title.Copies)
	}
	if want := map[string]int{"WIN SPORTS HD": 1, "WIN SPORTS+ HD": 2, "A+E": 1, "Cine +18": 2}; !maps.Equal(copies, want) {
		t.Fatalf("channels and their copies = %v, want %v", copies, want)
	}
}

func TestChannelsJoinByTheirNamesWhateverYearTheyCarry(t *testing.T) {
	builder, _ := newTestBuilder(t, nil)

	section := builder.Build([]Source{colombianChannels("a", "10", "Liga Colombiana 2024", "Liga Colombiana 2026", "Liga Colombiana")}).Section(xtream.Live)

	if len(section.Titles) != 1 || len(section.Titles[0].Copies) != 3 {
		t.Fatalf("channels = %v", names(section))
	}
}

func TestChannelsKeepTheirNumbersOnceAPlusCounts(t *testing.T) {
	for name, perAccount := range map[string]bool{"joined": false, "per account": true} {
		t.Run(name, func(t *testing.T) {
			builder, _ := newTestBuilder(t, func(cfg *config.Catalog) { cfg.Merge.LivePerAccount = perAccount })
			// Before a + counted, "WIN SPORTS+ HD Latino" had the key of "WIN SPORTS HD", "AMC+" that of "AMC",
			// "DSPORTS +" that of "DSPORTS" and "ESPN+" that of "ESPN". The Latino copies score better, so they played
			// first; of copies that score the same, the one listed first played first.
			before := channelNumbers(builder.Build([]Source{colombianChannels("a", "10",
				"WIN SPORTS HD", "WIN SPORTS HD Latino", "AMC Latino", "AMC", "DSPORTS", "DSPORTS", "ESPN")}).Section(xtream.Live))
			now := []Source{colombianChannels("a", "10",
				"WIN SPORTS HD", "WIN SPORTS+ HD Latino", "AMC Latino", "AMC+", "DSPORTS +", "DSPORTS", "ESPN+")}

			after := channelNumbers(builder.Build(now).Section(xtream.Live))

			kept := map[string]string{"WIN SPORTS+ HD Latino": "WIN SPORTS HD Latino", "AMC Latino": "AMC Latino", "DSPORTS +": "DSPORTS", "ESPN+": "ESPN"}
			for channel, was := range kept {
				if after[channel] != before[was] {
					t.Fatalf("numbers before %v, after %v: %q should keep the number of %q", before, after, channel, was)
				}
			}
			for _, channel := range []string{"WIN SPORTS HD", "AMC+", "DSPORTS"} {
				if number := after[channel]; number == 0 || slices.Contains(slices.Collect(maps.Values(before)), number) {
					t.Fatalf("numbers before %v, after %v: %q should get a new number", before, after, channel)
				}
			}
			if again := channelNumbers(builder.Build(now).Section(xtream.Live)); !maps.Equal(again, after) {
				t.Fatalf("numbers moved on the next build: %v, then %v", after, again)
			}
		})
	}
}

func TestRulesGiveChannelsTheirGuideIDs(t *testing.T) {
	channel := func(id, name, category, guide string) xtream.Stream {
		stream := movie(id, name, category)
		stream.EPG = xtream.Text(guide)
		return stream
	}
	all := []Source{{Account: "a", Data: &xtream.Catalog{
		FetchedAt:  time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{xtream.Live: {{ID: "1", Name: "Colombia"}, {ID: "2", Name: "USA"}}},
		Streams: map[xtream.Kind][]xtream.Stream{xtream.Live: {
			channel("10", "Caracol HD", "1", ""),
			channel("11", "CO | 01 • Caracol", "1", "Dubai.ae"),
			channel("12", "Cali TV", "1", "AdultSwim.co"),
			channel("13", "Telecaribe", "1", "Telecaribe.co"),
			channel("14", "Caracol Miami", "2", "caracol.us"),
		}},
	}}}
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) {
		cfg.GuideIDs = []config.GuideID{
			{Pattern: `\bcaracol`, Category: `^colombia`, ID: "caracolhd.co"},
			{Pattern: `\bcali\s*tv`, ID: ""},
		}
	})

	section := builder.Build(all).Section(xtream.Live)

	guides := map[string]string{}
	for _, title := range section.Titles {
		guides[title.Name] = title.EPG
	}
	want := map[string]string{"Caracol HD": "caracolhd.co", "CO | 01 • Caracol": "caracolhd.co", "Cali TV": "", "Telecaribe": "Telecaribe.co", "Caracol Miami": "caracol.us"}
	if !maps.Equal(guides, want) {
		t.Fatalf("guide ids = %v, want %v", guides, want)
	}
}

func TestAGuideRuleNeedsValidPatterns(t *testing.T) {
	for _, rule := range []config.GuideID{{Pattern: `caracol(`, ID: "x"}, {Pattern: `caracol`, Category: `colombia(`, ID: "x"}} {
		cfg := testkit.Config(t).Catalog
		cfg.GuideIDs = []config.GuideID{rule}
		if _, err := NewBuilder(cfg, nil); err == nil {
			t.Fatalf("rule %+v was accepted", rule)
		}
	}
}
