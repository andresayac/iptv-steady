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
		if !dated {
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
		merges += linkNearYears(rows, links, indexes, tolerance)
	}
	return merges
}

// linkByTMDB joins rows that are one TMDB title, such as a film each provider names in another language. A copy of one
// season of a series joins only copies of that season, or episodes of different seasons would play in its place. Years
// still keep rows apart, against a wrong id.
func linkByTMDB(rows []*row, links *links, tolerance int) int {
	type title struct {
		ref    tmdb.Ref
		season int
	}
	byRef := map[title][]int{}
	for i, r := range rows {
		if r.tmdb != "" {
			byRef[title{r.tmdb, r.season}] = append(byRef[title{r.tmdb, r.season}], i)
		}
	}
	merges := 0
	keys := slices.SortedFunc(maps.Keys(byRef), func(x, y title) int {
		return cmp.Or(cmp.Compare(x.ref, y.ref), cmp.Compare(x.season, y.season))
	})
	for _, key := range keys {
		merges += linkNearYears(rows, links, byRef[key], tolerance)
	}
	return merges
}

// linkNearYears joins rows in order of their years, each with the one before when their years are close.
func linkNearYears(rows []*row, links *links, indexes []int, tolerance int) int {
	sort.Slice(indexes, func(x, y int) bool {
		yearX, yearY := rows[indexes[x]].year, rows[indexes[y]].year
		if (yearX == 0) != (yearY == 0) {
			return yearY == 0
		}
		return yearX < yearY
	})
	merges := 0
	for i := 1; i < len(indexes); i++ {
		previous, current := rows[indexes[i-1]].year, rows[indexes[i]].year
		if previous != 0 && current != 0 && current-previous > tolerance {
			continue
		}
		if links.find(indexes[i-1]) != links.find(indexes[i]) && links.join(indexes[i-1], indexes[i]) {
			merges++
		}
	}
	return merges
}
