package catalog

import (
	"cmp"
	"maps"
	"slices"
	"sort"

	"iptv-steady/internal/tmdb"
)

// links joins rows into titles. Providers date one film a year apart, so rows whose years are that close join; but
// joins must not chain, or every edition of an annual event, and films that share a name, end up in one title. So a join
// is refused when the title would span more years than the tolerance, or when one account would name two editions in it.
type links struct {
	parent    []int
	tolerance int
	// first and last are, at each title's root, its earliest and latest years, 0 when it has none.
	first, last []int
	// editions holds, at each title's root, the year each account writes bare at the end of the title's name.
	editions [][]accountYear
}

type accountYear struct {
	account string
	year    int
}

// newLinks starts with every row apart. Years keep rows apart only when dated: channels join by their names alone.
func newLinks(rows []*row, tolerance int, dated bool) *links {
	l := &links{parent: make([]int, len(rows)), tolerance: tolerance, first: make([]int, len(rows)), last: make([]int, len(rows)), editions: make([][]accountYear, len(rows))}
	entries := make([]accountYear, len(rows))
	for i, r := range rows {
		l.parent[i] = i
		// A copy of one season is dated by the season, or by the series' first: its year bounds no join.
		if !dated || r.season > 0 {
			continue
		}
		l.first[i], l.last[i] = r.year, r.year
		if r.edition {
			entries[i] = accountYear{account: r.account, year: r.year}
			l.editions[i] = entries[i : i+1 : i+1]
		}
	}
	return l
}

func (l *links) find(x int) int {
	for l.parent[x] != x {
		l.parent[x] = l.parent[l.parent[x]]
		x = l.parent[x]
	}
	return x
}

// join puts two rows in one title, unless that title would span too many years or hold two editions of one account. It
// reports whether the rows are together.
func (l *links) join(a, b int) bool {
	rootA, rootB := l.find(a), l.find(b)
	if rootA == rootB {
		return true
	}
	first, last := l.first[rootA], l.last[rootA]
	if first == 0 || (l.first[rootB] != 0 && l.first[rootB] < first) {
		first = l.first[rootB]
	}
	last = max(last, l.last[rootB])
	if first != 0 && last-first > l.tolerance {
		return false
	}
	merged := l.editions[rootA]
	for _, edition := range l.editions[rootB] {
		at := slices.IndexFunc(merged, func(known accountYear) bool { return known.account == edition.account })
		switch {
		case at < 0:
			merged = append(merged, edition)
		case merged[at].year != edition.year:
			return false
		}
	}
	l.parent[rootB] = rootA
	l.first[rootA], l.last[rootA] = first, last
	l.editions[rootA], l.editions[rootB] = merged, nil
	return true
}

func linkEqualKeys(rows []*row, links *links, key func(*row) string) {
	first := map[string]int{}
	for i, r := range rows {
		k := key(r)
		if j, found := first[k]; found {
			links.join(j, i)
		} else {
			first[k] = i
		}
	}
}

// linkByTitle joins rows of one title whose years are close. Rows without a year join the most common year.
func linkByTitle(rows []*row, links *links, tolerance int) {
	byTitle := map[string]map[int][]int{}
	for i, r := range rows {
		if byTitle[r.key] == nil {
			byTitle[r.key] = map[int][]int{}
		}
		byTitle[r.key][r.year] = append(byTitle[r.key][r.year], i)
	}
	for _, years := range byTitle {
		dated := make([]int, 0, len(years))
		for year := range years {
			if year != 0 {
				dated = append(dated, year)
			}
		}
		sort.Ints(dated)
		for _, year := range dated {
			for _, member := range years[year][1:] {
				links.join(years[year][0], member)
			}
			for distance := 1; distance <= tolerance; distance++ {
				if earlier, found := years[year-distance]; found {
					links.join(years[year][0], earlier[0])
				}
			}
		}
		linkUndated(years, dated, links)
	}
}

func linkUndated(years map[int][]int, dated []int, links *links) {
	undated := years[0]
	if len(undated) == 0 {
		return
	}
	anchor, most := undated[0], 0
	for _, year := range dated {
		if len(years[year]) > most {
			anchor, most = years[year][0], len(years[year])
		}
	}
	for _, member := range undated {
		links.join(anchor, member)
	}
}

// linkByPoster joins differently named rows that share a poster, such as a translated title. Posters are taken in order,
// because a refused join makes the result depend on which joins came first.
func linkByPoster(rows []*row, links *links, maxTitles, tolerance int) int {
	byPoster := map[string][]int{}
	for i, r := range rows {
		if r.poster != "" {
			byPoster[r.poster] = append(byPoster[r.poster], i)
		}
	}
	merges := 0
	for _, poster := range slices.Sorted(maps.Keys(byPoster)) {
		indexes := byPoster[poster]
		titles := map[string]bool{}
		for _, i := range indexes {
			titles[rows[i].key] = true
		}
		if len(titles) > maxTitles {
			continue
		}
		merges += linkNearYears(rows, links, indexes, tolerance, rowYear)
	}
	return merges
}

func rowYear(r *row) int { return r.year }

// seriesYear is the year a copy dates its series by, 0 for a copy of one season, which may be dated by the season.
func seriesYear(r *row) int {
	if r.season > 0 {
		return 0
	}
	return r.year
}

// linkSeasons joins the copies of a series that providers list one season at a time, as "Ozark T1" and "Ozark T2", with
// each other and with the series listed whole under its name. A copy's season and year give the years its series may
// have started in, as a provider dates such a copy by its season or by the series' first. Copies of one name join while
// those years overlap and no account lists a season twice, so "Doctor Who T2" of 2006 and of 2024 stay two series.
// Copies so joined join the whole series of their name that started in their years, when there is just one.
func linkSeasons(rows []*row, links *links) int {
	byShow := map[string][]int{}
	for i, r := range rows {
		if r.season > 0 {
			byShow[r.show] = append(byShow[r.show], i)
		}
	}
	if len(byShow) == 0 {
		return 0
	}
	whole := map[string][]int{}
	for i, r := range rows {
		if r.season == 0 && byShow[r.key] != nil {
			whole[r.key] = append(whole[r.key], i)
		}
	}
	merges := 0
	join := func(a, b int) {
		if links.find(a) != links.find(b) && links.join(a, b) {
			merges++
		}
	}
	for _, show := range slices.Sorted(maps.Keys(byShow)) {
		for _, part := range seasonParts(rows, byShow[show]) {
			for _, i := range part.indexes[1:] {
				join(part.indexes[0], i)
			}
			if anchor, found := part.wholeSeries(rows, whole[show], links); found {
				join(anchor, part.indexes[0])
			}
		}
	}
	return merges
}

// seasonPart is copies of seasons of one series: the years it may have started in, from and to, or any when to is 0,
// and the seasons each account lists.
type seasonPart struct {
	indexes  []int
	from, to int
	held     map[accountSeason]bool
}

type accountSeason struct {
	account string
	season  int
}

// seasonParts splits the copies of seasons of one name into series, taking the copies in order of their years.
func seasonParts(rows []*row, indexes []int) []*seasonPart {
	slices.SortFunc(indexes, func(x, y int) int {
		return cmp.Or(cmp.Compare(rows[x].year, rows[y].year), cmp.Compare(rows[x].season, rows[y].season), cmp.Compare(x, y))
	})
	var parts []*seasonPart
	for _, i := range indexes {
		r := rows[i]
		from, to := tmdb.SeasonYears(r.year, r.season)
		held := accountSeason{r.account, r.season}
		at := slices.IndexFunc(parts, func(p *seasonPart) bool {
			return !p.held[held] && (p.to == 0 || to == 0 || max(p.from, from) <= min(p.to, to))
		})
		if at < 0 {
			parts = append(parts, &seasonPart{held: map[accountSeason]bool{}})
			at = len(parts) - 1
		}
		p := parts[at]
		p.indexes = append(p.indexes, i)
		p.held[held] = true
		if to != 0 {
			if p.to == 0 {
				p.from, p.to = from, to
			} else {
				p.from, p.to = max(p.from, from), min(p.to, to)
			}
		}
	}
	return parts
}

// wholeSeries is a copy of the series listed whole that started in the part's years, when those copies are of one
// series.
func (p *seasonPart) wholeSeries(rows []*row, candidates []int, links *links) (int, bool) {
	found, root := -1, -1
	for _, i := range candidates {
		if year := rows[i].year; p.to != 0 && (year < p.from || year > p.to) {
			continue
		}
		switch {
		case found < 0:
			found, root = i, links.find(i)
		case links.find(i) != root:
			return 0, false
		}
	}
	return found, found >= 0
}

// linkByTMDB joins rows that are one TMDB title, such as a film each provider names in another language. Years still
// keep rows apart, against a wrong id, except those of copies of one season, which may be dated by the season.
func linkByTMDB(rows []*row, links *links, tolerance int) int {
	byRef := map[tmdb.Ref][]int{}
	for i, r := range rows {
		if r.tmdb != "" {
			byRef[r.tmdb] = append(byRef[r.tmdb], i)
		}
	}
	merges := 0
	for _, ref := range slices.Sorted(maps.Keys(byRef)) {
		merges += linkNearYears(rows, links, byRef[ref], tolerance, seriesYear)
	}
	return merges
}

// linkNearYears joins rows in order of their years, each with the one before when their years are close.
func linkNearYears(rows []*row, links *links, indexes []int, tolerance int, yearOf func(*row) int) int {
	sort.Slice(indexes, func(x, y int) bool {
		yearX, yearY := yearOf(rows[indexes[x]]), yearOf(rows[indexes[y]])
		if (yearX == 0) != (yearY == 0) {
			return yearY == 0
		}
		return yearX < yearY
	})
	merges := 0
	for i := 1; i < len(indexes); i++ {
		previous, current := yearOf(rows[indexes[i-1]]), yearOf(rows[indexes[i]])
		if previous != 0 && current != 0 && current-previous > tolerance {
			continue
		}
		if links.find(indexes[i-1]) != links.find(indexes[i]) && links.join(indexes[i-1], indexes[i]) {
			merges++
		}
	}
	return merges
}
