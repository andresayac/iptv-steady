package tmdb

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// choose picks the title a search found for a name, or none. A candidate fits when its name, in the language asked or
// its original one, is the name searched, written alike, and it comes from a year at most one apart from the title's.
// Of several that fit, the one of the title's own year wins; when that still leaves more than one, as for a remake of
// the same year, or when the title has no year and several fit, none is taken: a wrong id would give a title another
// film's poster and join it with that film.
func choose(candidates []Candidate, name string, year int) (Candidate, bool) {
	wanted := comparable(name)
	if wanted == "" {
		return Candidate{}, false
	}
	var fits, sameYear []Candidate
	for _, c := range candidates {
		if comparable(c.Entry.Title) != wanted && comparable(c.Entry.Original) != wanted {
			continue
		}
		if year > 0 && (c.Entry.Year == 0 || abs(c.Entry.Year-year) > 1) {
			continue
		}
		fits = append(fits, c)
		if c.Entry.Year == year {
			sameYear = append(sameYear, c)
		}
	}
	switch {
	case len(fits) == 1:
		return fits[0], true
	case year > 0 && len(sameYear) == 1:
		return sameYear[0], true
	}
	return Candidate{}, false
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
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
