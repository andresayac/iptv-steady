package catalog

import (
	"cmp"
	"crypto/sha256"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// Channels whose provider gives no guide id, or one the guide has no programme for, take the id of a guide channel of
// the same name. A name counts without the words that tell a feed's quality or number ("HD", "op2") and without the
// country that qualifies it: in brackets, before a colon or bar ("Spain: AXN"), or as a code at its end ("Neox ES").
// That country, or one its category names, must not differ from the guide channel's: Canal 1 of Costa Rica never takes
// the guide of Canal 1 of Colombia. A country written into the name, as in "CNN Chile", is part of it; the name without
// it counts only for a channel and a guide channel of that same country.

// GuideChannel is a channel the guide has programmes for, with the names the guide gives it.
type GuideChannel struct {
	ID    string
	Names []string
}

// guideIndex finds the guide channels of a name.
type guideIndex struct {
	// fingerprint tells two guides of the same channels and names apart from different ones.
	fingerprint [sha256.Size]byte
	ids         map[string]bool
	// byName holds the guide channels of each name; byBare, of each name without the country it ends with.
	byName, byBare map[string][]guideCandidate
}

type guideCandidate struct {
	id        string
	countries []string
}

func newGuideIndex(channels []GuideChannel) *guideIndex {
	index := &guideIndex{ids: make(map[string]bool, len(channels)), byName: map[string][]guideCandidate{}, byBare: map[string][]guideCandidate{}}
	hash := sha256.New()
	for _, channel := range channels {
		hash.Write([]byte(channel.ID + "\x00" + strings.Join(channel.Names, "\x01") + "\x02"))
		index.ids[channel.ID] = true
		candidate := guideCandidate{id: channel.ID, countries: guideCountries(channel)}
		for _, name := range channel.Names {
			parts := parseChannelName(name)
			addCandidate(index.byName, parts.key, candidate)
			addCandidate(index.byBare, parts.bare, candidate)
		}
	}
	hash.Sum(index.fingerprint[:0])
	return index
}

func addCandidate(names map[string][]guideCandidate, key string, candidate guideCandidate) {
	if key != "" && !slices.ContainsFunc(names[key], func(c guideCandidate) bool { return c.id == candidate.id }) {
		names[key] = append(names[key], candidate)
	}
}

// match returns the guide id for a channel known by these names, in categories with these names, or "" when none fits.
func (x *guideIndex) match(names, categories []string) string {
	parsed := make([]channelName, len(names))
	var countries []string
	for i, name := range names {
		parsed[i] = parseChannelName(name)
		countries = union(countries, parsed[i].countries)
	}
	for _, category := range categories {
		countries = union(countries, parseChannelName(category).countries)
	}
	for _, name := range parsed {
		// "Canal 7" is a channel of many countries: it takes the guide of its own only.
		if id := pick(x.byName[name.key], countries, numberedCanal.MatchString(name.key)); id != "" {
			return id
		}
	}
	// A name without the country it ends with, on either side, only within that country.
	for _, name := range parsed {
		if id := cmp.Or(pick(x.byBare[name.key], countries, true), pick(x.byName[name.bare], countries, true)); id != "" {
			return id
		}
	}
	return ""
}

// numberedCanal is the key of a name that is only "Canal" and a number.
var numberedCanal = regexp.MustCompile(`^canal[0-9]+$`)

// pick chooses among the guide channels of one name. A channel that names countries takes one of them, or, unless
// sameCountry, when one is Latin American, a guide channel that names no country, as feeds for the whole region do. A
// channel that names no country is taken for a Latin American feed: it takes a guide channel that names no country or a
// Latin American one, and only when those of its name do not name different countries.
func pick(candidates []guideCandidate, countries []string, sameCountry bool) string {
	if len(countries) > 0 {
		for _, c := range candidates {
			if slices.ContainsFunc(c.countries, func(country string) bool { return slices.Contains(countries, country) }) {
				return c.id
			}
		}
		if sameCountry || !slices.ContainsFunc(countries, isLatinAmerican) {
			return ""
		}
		for _, c := range candidates {
			if len(c.countries) == 0 {
				return c.id
			}
		}
		return ""
	}
	if sameCountry {
		return ""
	}
	var fits []guideCandidate
	var named []string
	for _, c := range candidates {
		if len(c.countries) == 0 || slices.ContainsFunc(c.countries, isLatinAmerican) {
			fits = append(fits, c)
			named = union(named, c.countries)
		}
	}
	if len(fits) == 0 {
		return ""
	}
	if len(named) <= 1 {
		return fits[0].id
	}
	for _, c := range fits {
		if len(c.countries) == 0 {
			return c.id
		}
	}
	return ""
}

func isLatinAmerican(country string) bool { return slices.Contains(latinAmerica, country) }

// feedWords tell a feed's quality or which of several feeds it is, not which channel.
var feedWords = map[string]bool{
	"hd": true, "fhd": true, "uhd": true, "sd": true, "4k": true, "8k": true, "hevc": true, "h264": true, "h265": true,
	"1080p": true, "720p": true, "1080": true, "720": true, "1080i": true, "576i": true, "480i": true, "480p": true, "2160p": true, "60fps": true, "50fps": true, "fps": true,
	"alt": true, "backup": true, "op": true, "p": true, "tv": true, "channel": true,
}

// countryNames are country names as folded words, in Spanish and English, by the country's code.
var countryNames = map[string]string{
	"colombia": "co", "mexico": "mx", "argentina": "ar", "chile": "cl", "peru": "pe", "ecuador": "ec", "venezuela": "ve",
	"uruguay": "uy", "paraguay": "py", "bolivia": "bo", "costa rica": "cr", "panama": "pa", "honduras": "hn",
	"guatemala": "gt", "el salvador": "sv", "nicaragua": "ni", "cuba": "cu", "republica dominicana": "do",
	"dominicana": "do", "dominican republic": "do", "puerto rico": "pr", "espana": "es", "spain": "es",
	"estados unidos": "us", "united states": "us", "usa": "us", "eeuu": "us", "ee uu": "us", "brasil": "br",
	"brazil": "br", "portugal": "pt", "francia": "fr", "france": "fr", "alemania": "de", "germany": "de", "italia": "it",
	"italy": "it", "reino unido": "uk", "united kingdom": "uk", "uk": "uk", "canada": "ca", "republica checa": "cz",
	"chequia": "cz", "czech republic": "cz", "czechia": "cz", "eslovaquia": "sk", "slovakia": "sk", "polonia": "pl",
	"poland": "pl", "hungria": "hu", "hungary": "hu", "rumania": "ro", "romania": "ro", "bulgaria": "bg", "serbia": "rs",
	"croacia": "hr", "croatia": "hr", "eslovenia": "si", "slovenia": "si", "albania": "al", "grecia": "gr",
	"greece": "gr", "turquia": "tr", "turkey": "tr", "turkiye": "tr", "rusia": "ru", "russia": "ru", "ucrania": "ua",
	"ukraine": "ua", "paises bajos": "nl", "holanda": "nl", "netherlands": "nl", "belgica": "be", "belgium": "be",
	"suiza": "ch", "switzerland": "ch", "austria": "at", "irlanda": "ie", "ireland": "ie", "suecia": "se",
	"sweden": "se", "noruega": "no", "norway": "no", "dinamarca": "dk", "denmark": "dk", "finlandia": "fi",
	"finland": "fi", "israel": "il", "marruecos": "ma", "morocco": "ma", "egipto": "eg", "egypt": "eg",
	"arabia saudita": "sa", "saudi arabia": "sa", "emiratos": "ae", "india": "in", "pakistan": "pk", "china": "cn",
	"japon": "jp", "japan": "jp", "corea": "kr", "korea": "kr", "filipinas": "ph", "philippines": "ph",
	"indonesia": "id", "tailandia": "th", "thailand": "th", "vietnam": "vn", "australia": "au",
	"nueva zelanda": "nz", "new zealand": "nz", "sudafrica": "za", "south africa": "za",
}

// latinAmerica are the codes of the countries a feed "for Latin America" is shown in.
var latinAmerica = []string{"co", "mx", "ar", "cl", "pe", "ec", "ve", "uy", "py", "bo", "cr", "pa", "hn", "gt", "sv", "ni", "cu", "do", "pr"}

// suffixCountries are the codes that, ending a name as in "Neox ES", tell a country.
var suffixCountries = append([]string{"es", "us", "pt", "br", "fr"}, latinAmerica...)

// sourceEndings end guide ids, as in "teleSUR.ch" or "Now.Rock.be", to name a guide's source rather than a country.
// Any other country code ending an id, as in "ESPN.co", tells the country of the guide it comes from.
var sourceEndings = []string{"ch", "be"}

// latinAmericaWords name the region, as folded words.
var latinAmericaWords = []string{"latinoamerica", "latam", "latin america", "latino america", "america latina"}

var (
	// countryPrefix is a qualifier before the name, as in "Spain: AXN" or "PE| TV Peru".
	countryPrefix = regexp.MustCompile(`^\s*([^:|/]{2,24}?)\s*[:|/]+\s*(\S.*)$`)
	bracketed     = regexp.MustCompile(`\([^)]*\)|\[[^\]]*\]`)
)

// channelName is a channel name as it counts for the guide: key, without feed words and the country that qualifies it;
// bare, the key without a country name it ends with, when it has one; countries, those it names.
type channelName struct {
	key, bare string
	countries []string
}

func parseChannelName(name string) channelName {
	var p channelName
	text := plusSign.ReplaceAllString(name, "$1 plus$2")
	if m := countryPrefix.FindStringSubmatch(text); m != nil {
		if code := countryOf(tokenize(fold(m[1]))); code != "" {
			p.countries = union(p.countries, []string{code})
			text = m[2]
		}
	}
	for _, inner := range bracketed.FindAllString(text, -1) {
		words := tokenize(fold(inner))
		if code := countryOf(words); code != "" {
			p.countries = union(p.countries, []string{code})
		}
		p.countries = union(p.countries, namedCountries(words))
	}
	words := slices.DeleteFunc(tokenize(fold(bracketed.ReplaceAllString(text, " "))), func(word string) bool {
		return feedWords[word] || isFeedNumber(word)
	})
	if n := len(words); n > 1 && slices.Contains(suffixCountries, words[n-1]) {
		p.countries = union(p.countries, []string{words[n-1]})
		words = words[:n-1]
	}
	p.countries = union(p.countries, namedCountries(words))
	p.key = lettered(strings.Join(words, ""))
	for length := 2; length >= 1; length-- {
		if n := len(words); n > length && countryNames[strings.Join(words[n-length:], " ")] != "" {
			p.bare = lettered(strings.Join(words[:n-length], ""))
			break
		}
	}
	return p
}

// lettered returns key, or "" when it has no letter: "24" alone names no channel.
func lettered(key string) string {
	if strings.IndexFunc(key, unicode.IsLetter) < 0 {
		return ""
	}
	return key
}

// countryOf returns the country words name on their own, by name or code.
func countryOf(words []string) string {
	joined := strings.Join(words, " ")
	if code := countryNames[joined]; code != "" {
		return code
	}
	if len(words) == 1 && slices.Contains(codes(), joined) {
		return joined
	}
	return ""
}

// namedCountries returns the countries words name anywhere among them.
func namedCountries(words []string) []string {
	var countries []string
	for i := range words {
		for length := 2; length >= 1; length-- {
			if i+length <= len(words) {
				if code := countryNames[strings.Join(words[i:i+length], " ")]; code != "" {
					countries = union(countries, []string{code})
					break
				}
			}
		}
	}
	return countries
}

// codes are the country codes known.
func codes() []string {
	var all []string
	for _, code := range countryNames {
		if !slices.Contains(all, code) {
			all = append(all, code)
		}
	}
	return all
}

// isFeedNumber tells "op2" and the like, which number a provider's feeds of one channel.
func isFeedNumber(word string) bool {
	digits, found := strings.CutPrefix(word, "op")
	return found && digits != "" && strings.Trim(digits, "0123456789") == ""
}

// guideCountries are the countries a guide channel is for: those its names or id name, none for a feed they say is for
// all Latin America, or else the country code its id ends with.
func guideCountries(channel GuideChannel) []string {
	// The id's own words name countries only in full: its ending is told apart below.
	countries := namedCountries(tokenize(fold(channel.ID)))
	for _, text := range append([]string{channel.ID}, channel.Names...) {
		folded := " " + strings.Join(tokenize(fold(text)), " ") + " "
		if slices.ContainsFunc(latinAmericaWords, func(words string) bool { return strings.Contains(folded, " "+words+" ") }) {
			// A feed for the whole region names no single country.
			return nil
		}
	}
	for _, name := range channel.Names {
		countries = union(countries, parseChannelName(name).countries)
	}
	if len(countries) > 0 {
		return countries
	}
	if dot := strings.LastIndexByte(channel.ID, '.'); dot >= 0 {
		if code := strings.ToLower(channel.ID[dot+1:]); slices.Contains(codes(), code) && !slices.Contains(sourceEndings, code) {
			return []string{code}
		}
	}
	return nil
}

func union(set, more []string) []string {
	for _, item := range more {
		if !slices.Contains(set, item) {
			set = append(set, item)
		}
	}
	return set
}
