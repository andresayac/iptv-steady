package catalog

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"iptv-steady/internal/config"
	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/xtream"
)

// Source is the catalog of one account. Empty Sections publishes everything. Tag is shown after the name of each
// channel the account carries.
type Source struct {
	Account  string
	Data     *xtream.Catalog
	Sections []string
	Tag      string
}

func (s Source) publishes(kind xtream.Kind) bool {
	return len(s.Sections) == 0 || slices.Contains(s.Sections, string(kind))
}

type Builder struct {
	cfg        config.Catalog
	ids        *IDs
	filters    *filterSet
	names      *normalizer
	categories map[xtream.Kind]*categorizer
	traits     []trait
	guides     []guideRule
	// guide holds the channels of the guide, for channels to take the guide id of the one of their name.
	guide atomic.Pointer[guideIndex]
	// tmdb tells the TMDB titles films and series are, when set.
	tmdb TMDB
}

// TMDB tells the TMDB titles films and series are: the one a provider's details gave for a copy, the one looking a
// copy's name up found, and what TMDB says of it.
type TMDB interface {
	Given(kind tmdb.Kind, account, id string) tmdb.Ref
	Found(kind tmdb.Kind, name string, year int) tmdb.Ref
	Entry(ref tmdb.Ref) (tmdb.Entry, bool)
}

// SetTMDB has builds take TMDB titles from known. Set it before the first build.
func (b *Builder) SetTMDB(known TMDB) { b.tmdb = known }

func tmdbKind(kind xtream.Kind) tmdb.Kind {
	switch kind {
	case xtream.VOD:
		return tmdb.Movie
	case xtream.Series:
		return tmdb.TV
	}
	return ""
}

// SetGuide gives the builder the channels the guide has programmes for, and tells whether they differ from those it had.
func (b *Builder) SetGuide(channels []GuideChannel) bool {
	index := newGuideIndex(channels)
	if old := b.guide.Load(); old != nil && old.fingerprint == index.fingerprint {
		return false
	}
	b.guide.Store(index)
	return true
}

func NewBuilder(cfg config.Catalog, ids *IDs) (*Builder, error) {
	filters, err := newFilterSet(cfg.Filters)
	if err != nil {
		return nil, err
	}
	names, err := newNormalizer(cfg.Identity, cfg.Categories.UppercaseWords)
	if err != nil {
		return nil, err
	}
	categories := make(map[xtream.Kind]*categorizer, len(xtream.Kinds))
	for _, kind := range xtream.Kinds {
		if categories[kind], err = newCategorizer(cfg.Categories.For(string(kind)), cfg.OriginalNames); err != nil {
			return nil, err
		}
	}
	traits, err := newTraits(cfg.CopyTraits)
	if err != nil {
		return nil, err
	}
	guides, err := newGuideRules(cfg.GuideIDs)
	if err != nil {
		return nil, err
	}
	return &Builder{cfg: cfg, ids: ids, filters: filters, names: names, categories: categories, traits: traits, guides: guides}, nil
}

func (b *Builder) Build(sources []Source) *Catalog {
	catalog := &Catalog{sections: map[xtream.Kind]*Section{}}
	for _, source := range sources {
		if source.Data.FetchedAt.After(catalog.FetchedAt) {
			catalog.FetchedAt = source.Data.FetchedAt
		}
	}
	// Reading the rows is most of the work and needs nothing from other sections, so every section reads at once.
	// Numbers are handed out one section after another, so they never depend on which section finished first.
	read := make([]sectionRows, len(xtream.Kinds))
	var reading sync.WaitGroup
	for i, kind := range xtream.Kinds {
		reading.Go(func() { read[i] = b.collect(kind, sources) })
	}
	reading.Wait()
	tags := map[string]string{}
	for _, source := range sources {
		if tag := strings.TrimSpace(source.Tag); tag != "" {
			tags[source.Account] = tag
		}
	}
	for i, kind := range xtream.Kinds {
		catalog.sections[kind] = b.section(kind, read[i], tags)
	}
	return catalog
}

// sectionRows are the rows read from the accounts for one section, with the tallies reading them leaves.
type sectionRows struct {
	list  []*row
	stats Stats
}

type row struct {
	account  string
	priority int
	// order is the row's place in the accounts' lists, which settles ties between copies.
	order  int
	stream *xtream.Stream
	id     string
	name   string
	key    string
	year   int
	// edition is set when the year is written bare at the end of the name, as an annual event names its editions.
	edition bool
	// formerKey is the key a channel had before a + in its name counted, when that differs.
	formerKey string
	poster    string

	categoryOrigin string
	// categoryListed is the category the provider lists the stream in.
	categoryListed   string
	categoryKey      string
	categoryShown    string
	categoryPosition int
	score            int
	label            string
	blocked          bool
	hidden           bool
	// guide is the guide id a rule gives the channel, when guided.
	guide  string
	guided bool
	// tmdb is the TMDB title the copy is; given is set when its provider said so.
	tmdb  tmdb.Ref
	given bool
	// season is the season a provider that lists each season of a series as a series names the copy by, as in
	// "Ozark T2", and show is the key of the series' name without it. Such a copy may hold the whole series.
	season int
	show   string
}

type group struct {
	keys []string
	rows []*row
	// inherits is set when the group takes a number it had before channels split or a + counted.
	inherits bool
}

type categoryTally struct {
	id       int64
	shown    string
	count    int
	position int
}

func newStats() Stats {
	return Stats{Accounts: map[string]*AccountStats{}, BlockedContent: map[string]int{}, HiddenCategories: map[string]int{}}
}

func (b *Builder) section(kind xtream.Kind, read sectionRows, tags map[string]string) *Section {
	stats := read.stats
	section := &Section{Kind: kind, slim: b.cfg.SlimLists, tags: tags}
	categories := map[string]*categoryTally{}
	groups := b.group(kind, read.list, &stats)
	numbers := b.number(groups)
	for i, g := range groups {
		if !g.visible() {
			stats.BlockedRows += len(g.rows)
			continue
		}
		section.Titles = append(section.Titles, b.title(kind, g, numbers[i], categories, tags, &stats))
	}
	section.Categories = b.orderCategories(kind, categories)
	section.Stats = stats
	sortByAdded(section.Titles)
	for _, t := range section.Titles {
		if t.want != nil {
			section.wants = append(section.wants, *t.want)
			t.want = nil
		}
	}
	section.prepare()
	return section
}

// number gives each visible group its ID. Channels inheriting a number go first, so the channel they take it from
// cannot keep it. Then groups whose copy plays first go first: when a title splits, its number stays with the part that
// holds the copy its viewers were given.
func (b *Builder) number(groups []group) []int64 {
	order := make([]int, len(groups))
	leading := make([]*row, len(groups))
	for i, g := range groups {
		order[i], leading[i] = i, slices.MinFunc(g.rows, playsBefore)
	}
	slices.SortStableFunc(order, func(x, y int) int { return playsBefore(leading[x], leading[y]) })
	used := map[int64]bool{}
	numbers := make([]int64, len(groups))
	for _, inheriting := range []bool{true, false} {
		for _, i := range order {
			if g := groups[i]; g.inherits == inheriting && g.visible() {
				numbers[i] = b.ids.GroupID(g.keys, used)
			}
		}
	}
	return numbers
}

func (g group) visible() bool {
	listed := false
	for _, r := range g.rows {
		if r.blocked {
			return false
		}
		listed = listed || !r.hidden
	}
	return listed
}

// providerCategory is a category as an account lists it. Positions follow the accounts' order, then each provider's own.
type providerCategory struct {
	name     string
	position int
}

const unlisted = math.MaxInt

func categoryIndex(categories []xtream.Category, offset int) map[string]providerCategory {
	index := make(map[string]providerCategory, len(categories))
	for i, c := range categories {
		index[string(c.ID)] = providerCategory{name: string(c.Name), position: offset + i}
	}
	return index
}

func categoryOf(index map[string]providerCategory, stream *xtream.Stream) providerCategory {
	if found, ok := index[string(stream.CategoryID)]; ok {
		return found
	}
	for _, id := range stream.CategoryIDs {
		if found, ok := index[id]; ok {
			return found
		}
	}
	return providerCategory{position: unlisted}
}

// collect reads a section's rows from every account, each account's on its own, and lists them in the accounts' order.
func (b *Builder) collect(kind xtream.Kind, sources []Source) sectionRows {
	read := make([]sectionRows, len(sources))
	var reading sync.WaitGroup
	offset := 0
	for priority, source := range sources {
		if !source.publishes(kind) {
			continue
		}
		listed := source.Data.Categories[kind]
		categories := &accountCategories{listed: categoryIndex(listed, offset), facts: map[string]*categoryFacts{}}
		offset += len(listed)
		reading.Go(func() { read[priority] = b.readAccount(kind, source, priority, categories) })
	}
	reading.Wait()
	all := sectionRows{stats: newStats()}
	for priority, source := range sources {
		if !source.publishes(kind) {
			continue
		}
		part := read[priority]
		all.stats.Accounts[source.Account] = &AccountStats{Rows: len(part.list)}
		all.stats.RawRows += part.stats.RawRows
		for category, count := range part.stats.BlockedContent {
			all.stats.BlockedContent[category] += count
		}
		for category, count := range part.stats.HiddenCategories {
			all.stats.HiddenCategories[category] += count
		}
		for _, r := range part.list {
			r.order = len(all.list)
			all.list = append(all.list, r)
		}
	}
	return all
}

// readAccount reads one account's rows of a section.
func (b *Builder) readAccount(kind xtream.Kind, source Source, priority int, categories *accountCategories) sectionRows {
	streams := source.Data.Streams[kind]
	read := sectionRows{stats: newStats()}
	read.stats.RawRows = len(streams)
	for i := range streams {
		if r := b.row(kind, source.Account, priority, &streams[i], categories, &read.stats); r != nil {
			read.list = append(read.list, r)
		}
	}
	return read
}

// accountCategories are one account's categories of a section: where each sits in the lists, and what the section makes
// of each name, worked out once for all the titles it holds.
type accountCategories struct {
	listed map[string]providerCategory
	facts  map[string]*categoryFacts
}

type categoryFacts struct {
	folded string
	origin string
	key    string
	shown  string
	hidden bool
}

func (b *Builder) categoryFacts(kind xtream.Kind, name string, categories *accountCategories) *categoryFacts {
	if facts, found := categories.facts[name]; found {
		return facts
	}
	categorizer := b.categories[kind]
	facts := &categoryFacts{folded: fold(name), origin: categorizer.origin(name)}
	facts.key, facts.shown = categorizer.identify(name)
	facts.hidden = b.filters.hidesCategory(facts.folded)
	categories.facts[name] = facts
	return facts
}

func (b *Builder) row(kind xtream.Kind, account string, priority int, stream *xtream.Stream, categories *accountCategories, stats *Stats) *row {
	name := strings.TrimSpace(string(stream.Name))
	id := stream.Identifier(kind)
	if name == "" || id == "" {
		return nil
	}
	listed := categoryOf(categories.listed, stream)
	category := listed.name
	facts := b.categoryFacts(kind, category, categories)
	foldedName := fold(name)
	r := &row{account: account, priority: priority, stream: stream, id: id, name: name}
	r.blocked = b.filters.blocksContent(facts.folded, foldedName, string(stream.IsAdult) == "1")
	r.hidden = facts.hidden
	switch {
	case r.blocked:
		stats.BlockedContent[category]++
	case r.hidden:
		stats.HiddenCategories[category]++
	}
	unnamed := "#" + account + "|" + id
	r.key, r.year, r.edition = b.names.parse(name, string(stream.Year), stream.Release())
	r.key = cmp.Or(r.key, unnamed)
	// "Win Sports+" is another channel than "Win Sports", so a + after a word counts as the word "plus".
	if kind == xtream.Live && strings.Contains(name, "+") {
		if plus := plusSign.ReplaceAllString(name, "$1 plus$2"); plus != name {
			r.formerKey = r.key
			r.key, r.year, r.edition = b.names.parse(plus, string(stream.Year), stream.Release())
			r.key = cmp.Or(r.key, unnamed)
		}
	}
	r.poster = b.names.posterKey(stream.Artwork(kind))
	if kind == xtream.Series {
		if series, season := tmdb.Season(name); season > 0 {
			if show, _, _ := b.names.parse(series, "", ""); show != "" {
				r.season, r.show = season, show
			}
		}
	}
	if kind != xtream.Live && b.tmdb != nil {
		r.tmdb = b.tmdb.Given(tmdbKind(kind), account, id)
		r.given = r.tmdb != ""
		if !r.given && r.key != unnamed {
			r.tmdb = b.tmdb.Found(tmdbKind(kind), r.key, r.year)
		}
	}
	r.categoryOrigin, r.categoryListed = facts.origin, category
	r.categoryKey, r.categoryShown = facts.key, facts.shown
	// A move by name keeps categoryOrigin, so the title keeps its number.
	if named, found := b.categories[kind].named(foldedName); found {
		moved := b.categoryFacts(kind, named, categories)
		r.categoryKey, r.categoryShown = moved.key, moved.shown
	}
	r.categoryPosition = listed.position
	r.score, r.label = evaluateTraits(b.traits, foldedName+" | "+facts.folded)
	if kind == xtream.Live {
		r.guide, r.guided = guideOf(b.guides, foldedName, r.categoryKey)
	}
	return r
}

func (b *Builder) merges(kind xtream.Kind) bool {
	switch kind {
	case xtream.VOD:
		return b.cfg.Merge.VOD
	case xtream.Series:
		return b.cfg.Merge.Series
	}
	return b.cfg.Merge.Live
}

func (b *Builder) identity(kind xtream.Kind, r *row, category string) string {
	switch {
	case !b.merges(kind):
		return fmt.Sprintf("%s|%s|%s", kind, r.account, r.id)
	case kind == xtream.Live && b.cfg.Merge.LivePerAccount:
		return accountChannel(r.account, category, r.key)
	case kind == xtream.Live:
		return joinedChannel(category, r.key)
	}
	return fmt.Sprintf("%s|%s|%d", kind, r.key, r.year)
}

func joinedChannel(category, key string) string {
	return fmt.Sprintf("%s|%s|%s", xtream.Live, category, key)
}

// accountChannel's "@" keeps its keys apart from joined channels' keys, whose category may contain "|".
func accountChannel(account, category, key string) string {
	return fmt.Sprintf("%s@%s|%s|%s", xtream.Live, account, category, key)
}

// formerIdentity is the identity a channel's row had before a + counted.
func (b *Builder) formerIdentity(r *row) string {
	former := *r
	former.key = cmp.Or(r.formerKey, r.key)
	return b.identity(xtream.Live, &former, r.categoryOrigin)
}

// formerIdentities are the identities a channel's row had before channels split by account or a + counted.
func (b *Builder) formerIdentities(r *row) []string {
	identities := []string{joinedChannel(r.categoryOrigin, r.key)}
	if r.formerKey != "" {
		identities = append(identities, joinedChannel(r.categoryOrigin, r.formerKey))
		if b.cfg.Merge.LivePerAccount {
			identities = append(identities, accountChannel(r.account, r.categoryOrigin, r.formerKey))
		}
	}
	return identities
}

// playsBefore orders a title's copies: the best score first, then the order of accounts and of their lists.
func playsBefore(x, y *row) int {
	return cmp.Or(cmp.Compare(y.score, x.score), cmp.Compare(x.priority, y.priority), cmp.Compare(x.order, y.order))
}

// group processes keys in sorted order so assigned IDs never depend on map iteration.
func (b *Builder) group(kind xtream.Kind, rows []*row, stats *Stats) []group {
	identity := b.cfg.Identity
	links := newLinks(rows, identity.YearTolerance, kind != xtream.Live)
	switch {
	case !b.merges(kind):
	case kind == xtream.Live:
		linkEqualKeys(rows, links, func(r *row) string { return b.identity(kind, r, r.categoryKey) })
	default:
		linkByTitle(rows, links, identity.YearTolerance)
		if kind == xtream.Series {
			stats.SeasonMerges = linkSeasons(rows, links)
		}
		stats.PosterMerges = linkByPoster(rows, links, identity.PosterMaxTitles, identity.YearTolerance)
		stats.TMDBMerges = linkByTMDB(rows, links, identity.YearTolerance)
	}
	members := map[int][]int{}
	for i := range rows {
		root := links.find(i)
		members[root] = append(members[root], i)
	}
	groups := make([]group, 0, len(members))
	for _, indexes := range members {
		g := group{rows: make([]*row, 0, len(indexes))}
		seen := map[string]bool{}
		for _, i := range indexes {
			g.rows = append(g.rows, rows[i])
			if key := b.identity(kind, rows[i], rows[i].categoryOrigin); !seen[key] {
				seen[key] = true
				g.keys = append(g.keys, key)
			}
		}
		sort.Strings(g.keys)
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].keys[0] < groups[j].keys[0] })
	if kind == xtream.Live && b.merges(kind) {
		b.inherit(groups)
	}
	return groups
}

// inherit lets channels keep the number they had before they split by account or a + in their names counted. Of the
// channels that shared a number, the one whose copy plays first takes it, unless another channel holds it. When a +
// splits a channel, the copy that played first decides, so "Win Sports+" keeps its number even though the copies of
// "Win Sports" still hold it. The rest get new numbers. Only channels seen for the first time inherit, so numbers
// settle after one build and survive accounts coming and going.
func (b *Builder) inherit(groups []group) {
	held := map[int64]bool{}
	fresh := make([]bool, len(groups))
	for i, g := range groups {
		fresh[i] = true
		for _, key := range g.keys {
			if id, found := b.ids.Lookup(key); found {
				held[id] = true
				fresh[i] = false
			}
		}
	}
	type place struct {
		group int
		row   *row
	}
	// played holds, for each number, the copy that played first among those it covered before a + counted.
	played := map[int64]place{}
	for i, g := range groups {
		for _, r := range g.rows {
			if id, found := b.ids.Lookup(b.formerIdentity(r)); found {
				if first, seen := played[id]; !seen || playsBefore(r, first.row) < 0 {
					played[id] = place{i, r}
				}
			}
		}
	}
	heirs := map[string]int{}
	leads := make([]*row, len(groups))
	for i, g := range groups {
		if !fresh[i] {
			continue
		}
		leads[i] = slices.MinFunc(g.rows, playsBefore)
		for _, r := range g.rows {
			for _, former := range b.formerIdentities(r) {
				id, found := b.ids.Lookup(former)
				first, decided := played[id]
				if !found || held[id] && (!decided || first.group != i) {
					continue
				}
				if heir, found := heirs[former]; !found || playsBefore(leads[i], leads[heir]) < 0 {
					heirs[former] = i
				}
			}
		}
	}
	for _, former := range slices.Sorted(maps.Keys(heirs)) {
		groups[heirs[former]].keys = append(groups[heirs[former]].keys, former)
		groups[heirs[former]].inherits = true
	}
}

// commonYear is the year most of a title's copies have. A copy of one season of a series counts only when no copy of the
// whole series has a year, and then the earliest year counts: a provider dates such copies by their seasons.
func commonYear(rows []*row) int {
	votes := map[int]int{}
	earliest := 0
	for _, r := range rows {
		switch {
		case r.year == 0:
		case r.season == 0:
			votes[r.year]++
		case earliest == 0 || r.year < earliest:
			earliest = r.year
		}
	}
	if len(votes) == 0 {
		return earliest
	}
	year, best := 0, 0
	for candidate, count := range votes {
		if count > best || (count == best && candidate < year) {
			year, best = candidate, count
		}
	}
	return year
}

func fill(target *string, value xtream.Text) {
	if *target == "" && value != "" && value != "0" {
		*target = string(value)
	}
}

func (b *Builder) title(kind xtream.Kind, g group, id int64, categories map[string]*categoryTally, tags map[string]string, stats *Stats) *Title {
	slices.SortStableFunc(g.rows, playsBefore)
	year := commonYear(g.rows)
	t := &Title{ID: id, Year: year, Name: b.displayName(kind, g.rows, year)}
	accounts := map[string]bool{}
	listed := map[string]bool{}
	var earliest int64
	for _, r := range g.rows {
		fillMetadata(t, kind, r.stream)
		if added, _ := strconv.ParseInt(string(r.stream.Added), 10, 64); added > 0 && (earliest == 0 || added < earliest) {
			earliest = added
		}
		var category int64
		if !r.hidden {
			if !listed[r.categoryKey] {
				listed[r.categoryKey] = true
				t.Categories = append(t.Categories, b.registerCategory(kind, r, categories))
			}
			category = categories[r.categoryKey].id
		}
		t.Copies = append(t.Copies, Copy{Account: r.account, ID: r.id, Extension: string(r.stream.Extension), Score: r.score, Category: category, Season: r.season})
		accounts[r.account] = true
	}
	if earliest > 0 {
		t.Added = strconv.FormatInt(earliest, 10)
	}
	b.avoidArtwork(t, kind, g.rows)
	if kind != xtream.Live && b.tmdb != nil {
		b.takeTMDB(t, kind, g.rows, stats)
	}
	if kind == xtream.Live {
		t.plain = t.Name
		t.Name = tagged(t.Name, t.Copies, tags)
		if i := slices.IndexFunc(g.rows, func(r *row) bool { return r.guided }); i >= 0 {
			t.EPG = g.rows[i].guide
		} else if index := b.guide.Load(); index != nil && !index.ids[t.EPG] {
			if id := index.match(rowNames(g.rows)); id != "" {
				t.EPG = id
				stats.GuideByName++
			}
		}
	}
	countTitle(stats, accounts)
	return t
}

// rowNames are the names a channel's copies have, and those of the categories they are in.
func rowNames(rows []*row) (names, categories []string) {
	for _, r := range rows {
		if !slices.Contains(names, r.name) {
			names = append(names, r.name)
		}
		for _, category := range []string{r.categoryListed, r.categoryShown} {
			if category != "" && !slices.Contains(categories, category) {
				categories = append(categories, category)
			}
		}
	}
	return names, categories
}

// tagged adds to a channel's name the tags of the accounts that carry it, in the order of their copies: quality, then
// the order of the accounts, as in "Caracol TV [MH+GP]". Only the name shown changes, so channel numbers stay the same.
func tagged(name string, copies []Copy, tags map[string]string) string {
	var shown []string
	for _, c := range copies {
		if tag := tags[c.Account]; tag != "" && !slices.Contains(shown, tag) {
			shown = append(shown, tag)
		}
	}
	if len(shown) == 0 {
		return name
	}
	return name + " [" + strings.Join(shown, "+") + "]"
}

// takeTMDB gives a title its TMDB id, and, from TMDB, the poster and backdrop it lacks or has only on a host to avoid,
// and the synopsis it lacks. A title whose id is not known is to be looked up.
func (b *Builder) takeTMDB(t *Title, kind xtream.Kind, rows []*row, stats *Stats) {
	ref := commonRef(rows)
	if ref == "" {
		t.want = b.tmdbWant(kind, rows, t.Year)
		return
	}
	t.TMDB = ref.ID()
	stats.TMDBTitles++
	entry, found := b.tmdb.Entry(ref)
	if !found {
		return
	}
	avoid := b.cfg.AvoidArtworkHosts
	if poster := entry.PosterURL(); poster != "" && (t.Icon == "" || ArtAvoided(t.Icon, avoid)) {
		t.Icon = poster
		stats.TMDBArtwork++
	}
	if backdrop := entry.BackdropURL(); backdrop != "" && (len(t.Backdrop) == 0 || avoidedOnly(t.Backdrop, avoid)) {
		t.Backdrop = []string{backdrop}
	}
	if t.Plot == "" {
		t.Plot = entry.Plot
	}
}

// commonRef is the TMDB title most of a title's copies are, those their providers named first; ties go to the copy
// that plays first.
func commonRef(rows []*row) tmdb.Ref {
	for _, given := range []bool{true, false} {
		votes := map[tmdb.Ref]int{}
		var best tmdb.Ref
		for _, r := range rows {
			if r.tmdb == "" || r.given != given {
				continue
			}
			votes[r.tmdb]++
			if best == "" || votes[r.tmdb] > votes[best] {
				best = r.tmdb
			}
		}
		if best != "" {
			return best
		}
	}
	return ""
}

// tmdbWant is how to look a title up: by the names its copies show, and under the keys of their names. A series joined
// from copies of its seasons is looked up by the name of a copy of the whole series, or of its earliest season, whose
// year is the title's.
func (b *Builder) tmdbWant(kind xtream.Kind, rows []*row, year int) *tmdb.Want {
	want := &tmdb.Want{Kind: tmdbKind(kind), Year: year}
	named := namingRows(rows)
	for _, r := range rows {
		if strings.HasPrefix(r.key, "#") {
			continue
		}
		if key := (tmdb.Key{Name: r.key, Year: r.year}); !slices.Contains(want.Keys, key) {
			want.Keys = append(want.Keys, key)
		}
		if !named(r) {
			continue
		}
		if name := b.names.display(r.name, r.year); name != "" && !slices.Contains(want.Names, name) {
			want.Names = append(want.Names, name)
		}
	}
	if len(want.Keys) == 0 {
		return nil
	}
	return want
}

// namingRows tells the copies whose names a title is looked up by: those of the whole series when a title joins copies
// of its seasons and of the whole series, else those of the earliest season.
func namingRows(rows []*row) func(*row) bool {
	if !slices.ContainsFunc(rows, func(r *row) bool { return r.season > 0 }) {
		return func(*row) bool { return true }
	}
	if slices.ContainsFunc(rows, func(r *row) bool { return r.season == 0 }) {
		return func(r *row) bool { return r.season == 0 }
	}
	earliest := slices.MinFunc(rows, func(x, y *row) int {
		return cmp.Or(cmp.Compare(undated(x), undated(y)), cmp.Compare(x.year, y.year), cmp.Compare(x.season, y.season))
	})
	return func(r *row) bool { return r.year == earliest.year && r.season == earliest.season }
}

func undated(r *row) int {
	if r.year == 0 {
		return 1
	}
	return 0
}

// avoidArtwork takes a title's artwork from a copy that has it elsewhere when the copy that plays first has it on a host to
// avoid.
func (b *Builder) avoidArtwork(t *Title, kind xtream.Kind, rows []*row) {
	avoid := b.cfg.AvoidArtworkHosts
	if ArtAvoided(t.Icon, avoid) {
		for _, r := range rows {
			if icon := string(r.stream.Artwork(kind)); icon != "" && icon != "0" && !ArtAvoided(icon, avoid) {
				t.Icon = icon
				break
			}
		}
	}
	if avoidedOnly(t.Backdrop, avoid) {
		for _, r := range rows {
			if len(r.stream.Backdrop) > 0 && !avoidedOnly(r.stream.Backdrop, avoid) {
				t.Backdrop = r.stream.Backdrop
				break
			}
		}
	}
}

func fillMetadata(t *Title, kind xtream.Kind, s *xtream.Stream) {
	fill(&t.Icon, xtream.Text(s.Artwork(kind)))
	fill(&t.Rating, s.Rating)
	fill(&t.Rating5, s.Rating5)
	fill(&t.Modified, s.Modified)
	fill(&t.Plot, s.Plot)
	fill(&t.Cast, s.Cast)
	fill(&t.Director, s.Director)
	fill(&t.Genre, s.Genre)
	fill(&t.ReleaseDate, xtream.Text(s.Release()))
	fill(&t.Trailer, s.Trailer)
	fill(&t.Trailer, s.TrailerAlt)
	fill(&t.Runtime, s.Runtime)
	fill(&t.EPG, s.EPG)
	if len(t.Backdrop) == 0 {
		t.Backdrop = s.Backdrop
	}
}

// displayName is the name of the copy that plays first, tidied. A series joined from copies of its seasons is named
// after a copy of the whole series, or without the season.
func (b *Builder) displayName(kind xtream.Kind, rows []*row, year int) string {
	best := rows[0]
	if kind == xtream.Live || b.cfg.OriginalNames {
		return best.name
	}
	shown := best.name
	if best.season > 0 && b.merges(kind) {
		if i := slices.IndexFunc(rows, func(r *row) bool { return r.season == 0 }); i >= 0 {
			shown = rows[i].name
		} else {
			shown, _ = tmdb.Season(best.name)
		}
	}
	name := b.names.display(shown, year)
	if year > 0 {
		name = fmt.Sprintf("%s (%d)", name, year)
	}
	if best.label != "" {
		name += " [" + best.label + "]"
	}
	return name
}

func (b *Builder) registerCategory(kind xtream.Kind, r *row, categories map[string]*categoryTally) int64 {
	entry := categories[r.categoryKey]
	if entry == nil {
		entry = &categoryTally{id: b.ids.Assign(fmt.Sprintf("category|%s|%s", kind, r.categoryKey)), position: r.categoryPosition}
		categories[r.categoryKey] = entry
	}
	entry.position = min(entry.position, r.categoryPosition)
	entry.shown = preferredSpelling(entry.shown, r.categoryShown)
	entry.count++
	return entry.id
}

func countTitle(stats *Stats, accounts map[string]bool) {
	stats.Titles++
	if len(accounts) > 1 {
		stats.MultiAccount++
	}
	for account := range accounts {
		accountStats := stats.Accounts[account]
		accountStats.Titles++
		if len(accounts) == 1 {
			accountStats.Exclusive++
		}
	}
}

func (b *Builder) orderCategories(kind xtream.Kind, categories map[string]*categoryTally) []*Category {
	keys := make([]string, 0, len(categories))
	for key := range categories {
		keys = append(keys, key)
	}
	b.categories[kind].sortKeys(keys, func(key string) int { return categories[key].position })
	ordered := make([]*Category, 0, len(keys))
	for _, key := range keys {
		entry := categories[key]
		ordered = append(ordered, &Category{ID: entry.id, Name: entry.shown, Count: entry.count})
	}
	return ordered
}

func sortByAdded(titles []*Title) {
	sort.SliceStable(titles, func(i, j int) bool {
		addedI, _ := strconv.ParseInt(titles[i].Added, 10, 64)
		addedJ, _ := strconv.ParseInt(titles[j].Added, 10, 64)
		if addedI != addedJ {
			return addedI > addedJ
		}
		return titles[i].ID > titles[j].ID
	})
}
