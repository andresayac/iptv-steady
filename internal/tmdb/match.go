package tmdb

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// span is the years a title's TMDB title may come from: any when to is zero. year, when set, is the one preferred.
type span struct{ year, from, to int }

// spanOf is the span of a title of a year, a year apart either way. A later season of a series is dated by the season,
// while TMDB dates a series by its first: its series may come from up to two years a season earlier.
func spanOf(year, season int) span {
	switch {
	case year == 0:
		return span{}
	case season > 1:
		return span{from: year - 2*(season-1) - 1, to: year + 1}
	}
	return span{year: year, from: year - 1, to: year + 1}
}

// SeasonYears are the years a series may have started in, given a copy of one of its seasons and the copy's year: a
// provider dates the copy by the season or by the series' first. Both are 0 when the copy has no year.
func SeasonYears(year, season int) (from, to int) {
	years := spanOf(year, season)
	return years.from, years.to
}

func (s span) holds(year int) bool { return s.to == 0 || year != 0 && year >= s.from && year <= s.to }

// choose picks the title a search found for a name, or none. A candidate fits when its name, in the language asked or
// its original one, is the name searched, written alike, and it comes from the title's span of years. Of several that
// fit, the one of the title's own year wins; when that still leaves more than one, as for a remake of the same year, or
// when the title has no year and several fit, none is taken: a wrong id would give a title another film's poster and
// join it with that film.
func choose(candidates []Candidate, name string, years span) (Candidate, bool) {
	wanted := comparable(name)
	if wanted == "" {
		return Candidate{}, false
	}
	var fits, sameYear []Candidate
	for _, c := range candidates {
		if comparable(c.Entry.Title) != wanted && comparable(c.Entry.Original) != wanted || !years.holds(c.Entry.Year) {
			continue
		}
		fits = append(fits, c)
		if years.year != 0 && c.Entry.Year == years.year {
			sameYear = append(sameYear, c)
		}
	}
	switch {
	case len(fits) == 1:
		return fits[0], true
	case len(sameYear) == 1:
		return sameYear[0], true
	}
	return Candidate{}, false
}

// seasonMark ends the name of one season of a series: "Ozark T1", "Cuna de Lobos S1", "Takki Temp.1", "Vera Temporada 7".
var seasonMark = regexp.MustCompile(`(?i)[\s:,.-]+(?:t|s|temp\.?|temporada|season)\s*0*([0-9]{1,2})\s*$`)

// Season splits the name of one season of a series into the series' name and the season, 0 for a name of no season.
func Season(name string) (string, int) {
	match := seasonMark.FindStringSubmatchIndex(name)
	if match == nil || match[0] == 0 {
		return name, 0
	}
	season, _ := strconv.Atoi(name[match[2]:match[3]])
	return strings.TrimSpace(name[:match[0]]), season
}

// joiningWords join a title's parts, written one way or another: "Fast & Furious", "Fast and Furious".
var joiningWords = map[string]bool{"and": true, "y": true, "e": true}

// comparable is a name as names compare: in lower case, without accents, punctuation or joining words.
func comparable(name string) string {
	folded := strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(name))
	words := strings.FieldsFunc(folded, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	kept := words[:0]
	for _, word := range words {
		if !joiningWords[word] {
			kept = append(kept, word)
		}
	}
	return strings.Join(kept, " ")
}
