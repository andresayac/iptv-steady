package tmdb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestATitleIsTheCandidateOfItsNameAndYear(t *testing.T) {
	candidate := func(id, title, original string, year int) Candidate {
		return Candidate{Ref: NewRef(Movie, id), Entry: Entry{Title: title, Original: original, Year: year}}
	}
	halloween := []Candidate{candidate("1", "Halloween", "Halloween", 1978), candidate("2", "Halloween", "Halloween", 2007), candidate("3", "Halloween", "Halloween", 2018)}
	for _, c := range []struct {
		about      string
		candidates []Candidate
		name       string
		year       int
		want       Ref
	}{
		{"its name in the language asked", []Candidate{candidate("603", "Matrix", "The Matrix", 1999)}, "Matrix", 1999, "movie:603"},
		{"its original name, written otherwise", []Candidate{candidate("9", "Rápidos y furiosos", "Fast & Furious", 2009)}, "Fast and Furious", 2009, "movie:9"},
		{"accents and case do not count", []Candidate{candidate("5", "Coco", "Coco", 2017)}, "COCÓ", 2017, "movie:5"},
		{"a year apart", []Candidate{candidate("7", "Dune", "Dune", 2021)}, "Dune", 2020, "movie:7"},
		{"never two years apart", []Candidate{candidate("7", "Dune", "Dune", 2021)}, "Dune", 2019, ""},
		{"never another name", []Candidate{candidate("8", "Matrix Reloaded", "The Matrix Reloaded", 2003)}, "Matrix", 2003, ""},
		{"of several, the one of its year", halloween, "Halloween", 2007, "movie:2"},
		{"without a year, never one of several", halloween, "Halloween", 0, ""},
		{"without a year, the only one", []Candidate{candidate("4", "Coco", "Coco", 2017)}, "Coco", 0, "movie:4"},
		{"never one without a year when the title has one", []Candidate{candidate("6", "Coco", "Coco", 0)}, "Coco", 2017, ""},
		{"two of the same year are none", []Candidate{candidate("1", "Alone", "Alone", 2020), candidate("2", "Alone", "Alone", 2020)}, "Alone", 2020, ""},
	} {
		picked, ok := choose(c.candidates, c.name, spanOf(c.year, 0))
		if got := picked.Ref; got != c.want || ok != (c.want != "") {
			t.Errorf("%s: picked %q (%v), want %q", c.about, got, ok, c.want)
		}
	}
}

func TestRefsTakeOnlyIDs(t *testing.T) {
	for id, want := range map[string]Ref{"603": "movie:603", " 603 ": "movie:603", "": "", "0": "", "n/a": "", "-3": ""} {
		if got := NewRef(Movie, id); got != want {
			t.Errorf("NewRef(%q) = %q, want %q", id, got, want)
		}
	}
}

// fakeTMDB answers searches from films by name, and details by id.
type fakeTMDB struct {
	server *httptest.Server
	mu     sync.Mutex
	films  map[string][]result
	byID   map[string]result
	// aliases are the other names a film is known by, which searches find it by too.
	aliases map[string][]string
	paths   []string
	refuse  bool
	tooMany atomic.Int32
}

func newFakeTMDB(t *testing.T) *fakeTMDB {
	f := &fakeTMDB{films: map[string][]result{}, byID: map[string]result{}, aliases: map[string][]string{}}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.paths = append(f.paths, r.URL.Path+"?"+r.URL.RawQuery)
		switch {
		case f.refuse || r.Header.Get("Authorization") != "Bearer a.b.c":
			w.WriteHeader(http.StatusUnauthorized)
		case f.tooMany.Add(-1) >= 0:
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
		case strings.HasPrefix(r.URL.Path, "/search/movie"):
			var found []result
			for _, film := range f.films[comparable(r.URL.Query().Get("query"))] {
				if year := r.URL.Query().Get("year"); year == "" || strings.HasPrefix(film.ReleaseDate, year) {
					found = append(found, film)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"results": found})
		case strings.HasPrefix(r.URL.Path, "/movie/"):
			id := strings.TrimPrefix(r.URL.Path, "/movie/")
			film, known := f.byID[id]
			if !known {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			var answer titled
			answer.result = film
			for _, alias := range f.aliases[id] {
				answer.AlternativeTitles.Titles = append(answer.AlternativeTitles.Titles, struct{ Title string }{alias})
			}
			json.NewEncoder(w).Encode(answer)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeTMDB) add(film result, aliases ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := strconv.FormatInt(film.ID, 10)
	for _, name := range append([]string{film.Title}, aliases...) {
		f.films[comparable(name)] = append(f.films[comparable(name)], film)
	}
	f.byID[id] = film
	f.aliases[id] = aliases
}

func (f *fakeTMDB) requests(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, path := range f.paths {
		if strings.HasPrefix(path, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeTMDB) open(t *testing.T, path string) *Resolver {
	r := Open(path, Options{Token: "a.b.c", BaseURL: f.server.URL, RequestsPerSecond: 1000})
	r.notice = 0
	return r
}

// run runs the resolver until it calls changed, and returns it stopped.
func run(t *testing.T, r *Resolver) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	changed := make(chan struct{}, 1)
	go func() {
		defer close(done)
		r.Run(ctx, func() {
			select {
			case changed <- struct{}{}:
			default:
			}
		})
	}()
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Error("the resolver never said the catalog changed")
	}
	cancel()
	<-done
}

func TestTitlesFoundAreKeptUnderTheirCopiesKeysAcrossRestarts(t *testing.T) {
	fake := newFakeTMDB(t)
	fake.add(result{ID: 603, Title: "Matrix", OriginalTitle: "The Matrix", ReleaseDate: "1999-03-31", PosterPath: "/matrix.jpg", Overview: "Neo."})
	path := filepath.Join(t.TempDir(), "tmdb.json.gz")
	r := fake.open(t, path)
	r.Want([]Want{{Kind: Movie, Names: []string{"Matrix"}, Year: 1999, Keys: []Key{{"matrix", 1999}, {"the matrix", 1999}}}})

	run(t, r)

	again := Open(path, Options{})
	for _, key := range []string{"matrix", "the matrix"} {
		if ref := again.Found(Movie, key, 1999); ref != "movie:603" {
			t.Fatalf("key %q found %q after a restart, want movie:603", key, ref)
		}
	}
	entry, _ := again.Entry("movie:603")
	if entry.PosterURL() != "https://image.tmdb.org/t/p/w500/matrix.jpg" || entry.Plot != "Neo." {
		t.Fatalf("entry = %+v", entry)
	}
}

func TestATitleFoundNowhereIsLookedUpAgainOnlyAfterAWhile(t *testing.T) {
	fake := newFakeTMDB(t)
	path := filepath.Join(t.TempDir(), "tmdb.json.gz")
	r := fake.open(t, path)
	nowhere := Want{Kind: Movie, Names: []string{"Nowhere"}, Year: 2001, Keys: []Key{{"nowhere", 2001}}}
	r.Want([]Want{nowhere})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx, func() {}) }()
	for deadline := time.Now().Add(5 * time.Second); r.Pending() > 0 && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	// By name, then by name and year.
	if searches := fake.requests("/search/movie"); searches != 2 {
		t.Fatalf("searches = %d, want 2", searches)
	}

	r = fake.open(t, path)
	r.Want([]Want{nowhere})
	if r.Pending() != 0 {
		t.Fatal("a title just looked up was wanted again")
	}
	r.retry = time.Nanosecond
	r.Want([]Want{nowhere})
	if r.Pending() != 1 {
		t.Fatal("a title looked up long ago was not wanted again")
	}
}

func TestAnIDAProviderGivesIsReadOnce(t *testing.T) {
	fake := newFakeTMDB(t)
	fake.add(result{ID: 27205, Title: "El origen", OriginalTitle: "Inception", ReleaseDate: "2010-07-15", PosterPath: "/inception.jpg"})
	fake.tooMany.Store(1)
	r := fake.open(t, filepath.Join(t.TempDir(), "tmdb.json.gz"))
	r.Give(Movie, "one", "77", "27205")
	r.Give(Movie, "two", "12", "27205")

	run(t, r)

	if r.Given(Movie, "one", "77") != "movie:27205" || r.Given(Movie, "two", "12") != "movie:27205" {
		t.Fatal("the ids given were not kept")
	}
	if entry, _ := r.Entry("movie:27205"); entry.Title != "El origen" {
		t.Fatalf("entry = %+v, read after TMDB asked to wait", entry)
	}
	if reads := fake.requests("/movie/27205"); reads != 2 {
		t.Fatalf("reads = %d, want 2: one refused as too many, then one", reads)
	}
}

func TestARefusedTokenStopsTheLookups(t *testing.T) {
	fake := newFakeTMDB(t)
	fake.refuse = true
	r := fake.open(t, filepath.Join(t.TempDir(), "tmdb.json.gz"))
	r.Want([]Want{{Kind: Movie, Names: []string{"Matrix"}, Year: 1999, Keys: []Key{{"matrix", 1999}}}, {Kind: Movie, Names: []string{"Coco"}, Year: 2017, Keys: []Key{{"coco", 2017}}}})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.Run(ctx, func() {}) }()
	for deadline := time.Now().Add(5 * time.Second); r.Searching() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done

	if r.Searching() || fake.requests("/search") != 1 {
		t.Fatalf("searching %v after %d searches; want it stopped after the first", r.Searching(), fake.requests("/search"))
	}
}

func TestAnAPIKeyGoesInTheAddressAndNeverInErrors(t *testing.T) {
	c := newClient("http://127.0.0.1:1", "0123456789abcdef", "es-MX", 1000)
	c.backoff = time.Millisecond
	_, err := c.search(context.Background(), Movie, "Matrix", 0)
	if err == nil || strings.Contains(err.Error(), "0123456789abcdef") {
		t.Fatalf("error = %v, want one without the key", err)
	}
}

func TestATitleNamedAsAnotherCountryNamesItIsFoundByItsOtherNames(t *testing.T) {
	fake := newFakeTMDB(t)
	fake.add(result{ID: 53182, Title: "300: El nacimiento de un imperio", OriginalTitle: "300: Rise of an Empire", ReleaseDate: "2014-03-05"}, "300: El origen de un imperio")
	// A search finds this film by a word of its name, but it is known by no name of the title's.
	fake.add(result{ID: 9, Title: "El origen", OriginalTitle: "Inception", ReleaseDate: "2014-07-15"}, "300 el origen de un imperio parodia")
	r := fake.open(t, filepath.Join(t.TempDir(), "tmdb.json.gz"))

	picked, ok, err := r.Resolve(context.Background(), Want{Kind: Movie, Names: []string{"300 El origen de un imperio"}, Year: 2014})

	if err != nil || !ok || picked.Ref != "movie:53182" || picked.Entry.Title != "300: El nacimiento de un imperio" {
		t.Fatalf("picked %+v (%v, %v), want movie:53182", picked, ok, err)
	}
	if _, ok, _ := r.Resolve(context.Background(), Want{Kind: Movie, Names: []string{"300 el origen de un imperio parodia"}, Year: 1990}); ok {
		t.Fatal("a title of another year was taken")
	}
}

func TestNamesWithAPartInBracketsAreSearchedByEachPart(t *testing.T) {
	for _, c := range []struct {
		names []string
		want  []string
	}{
		{[]string{"Obsesion por las Redes (Ingrid goes west"}, []string{"Obsesion por las Redes (Ingrid goes west", "Obsesion por las Redes", "Ingrid goes west"}},
		{[]string{"Paul (adultos"}, []string{"Paul (adultos", "Paul"}},
		{[]string{"Priest El sicario de Dios (2011"}, []string{"Priest El sicario de Dios (2011", "Priest El sicario de Dios"}},
		{[]string{"Amor más cercano al cielo // Kyou no Kira-kun"}, []string{"Amor más cercano al cielo // Kyou no Kira-kun", "Amor más cercano al cielo", "Kyou no Kira-kun"}},
		{[]string{"61*", "61"}, []string{"61*"}},
	} {
		if got := searchNames(c.names); !slices.Equal(got, c.want) {
			t.Errorf("searchNames(%q) = %q, want %q", c.names, got, c.want)
		}
	}
}

func TestASeasonListedAsASeriesIsLookedUpAsItsSeries(t *testing.T) {
	for name, want := range map[string]struct {
		series string
		season int
	}{
		"Ozark T1": {"Ozark", 1}, "Cuna de Lobos S1": {"Cuna de Lobos", 1}, "Takki Temp.1": {"Takki", 1},
		"Vera Temporada 7": {"Vera", 7}, "Star Trek: Discovery T3": {"Star Trek: Discovery", 3}, "Smallville T09": {"Smallville", 9},
		"Ozark": {"Ozark", 0}, "Blink-182": {"Blink-182", 0}, "T2": {"T2", 0},
	} {
		if series, season := Season(name); series != want.series || season != want.season {
			t.Errorf("Season(%q) = %q, %d; want %q, %d", name, series, season, want.series, want.season)
		}
	}
	smallville := []Candidate{{Ref: "tv:4604", Entry: Entry{Title: "Smallville", Year: 2001}}}
	if _, ok := choose(smallville, "Smallville", spanOf(2009, 9)); !ok {
		t.Error("the ninth season of a series of 2001, dated 2009, did not take it")
	}
	if _, ok := choose(smallville, "Smallville", spanOf(2009, 1)); ok {
		t.Error("the first season of a series dated 2009 took one of 2001")
	}
}
