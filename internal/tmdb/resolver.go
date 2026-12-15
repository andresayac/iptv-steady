package tmdb

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Options say how titles are looked up. The zero Options looks nothing up: titles then take TMDB ids only from their
// providers' details.
type Options struct {
	// Token is a TMDB API read access token or API key.
	Token string
	// Language is the language of the names and synopses taken, es-MX when empty.
	Language string
	// RequestsPerSecond bounds the requests made to TMDB, 20 when zero: TMDB refuses some past about 50.
	RequestsPerSecond float64
	// RetryAfter is how long a title nothing was found for waits before it is looked up again, 30 days when zero.
	RetryAfter time.Duration
	// BaseURL is the address of TMDB's API, its own when empty.
	BaseURL string
}

const (
	defaultLanguage   = "es-MX"
	defaultPerSecond  = 20
	defaultRetryAfter = 30 * 24 * time.Hour
	defaultBaseURL    = "https://api.themoviedb.org/3"
	// noticeEvery spaces the rebuilds what was found asks for while titles are being looked up.
	noticeEvery = 5 * time.Minute
	// failurePause is how long lookups stop after TMDB could not be reached.
	failurePause = time.Minute
	// maxNames bounds the names one title is looked up by.
	maxNames = 2
)

// Want is a title of the catalog no TMDB id is known for: the names it is looked up by, its year, and the keys of its
// copies, under which what is found is kept.
type Want struct {
	Kind  Kind
	Names []string
	Year  int
	Keys  []Key
}

// Key is a copy's name as the catalog compares names, and its year.
type Key struct {
	Name string
	Year int
}

func (k Key) of(kind Kind) string { return string(kind) + "|" + k.Name + "|" + strconv.Itoa(k.Year) }

// found is what a lookup of a key found: a title, or nothing at that time.
type found struct {
	Ref Ref       `json:"ref,omitempty"`
	At  time.Time `json:"at"`
}

// state is what the resolver keeps on disk.
type state struct {
	Entries map[Ref]Entry `json:"entries"`
	// Given holds the ids providers' details give, by kind, account and the provider's own id.
	Given map[string]Ref `json:"given"`
	// Found holds what looking keys up found.
	Found map[string]found `json:"found"`
}

// Resolver keeps the TMDB titles the catalog's titles are, and looks up those no provider tells.
type Resolver struct {
	path   string
	client *client
	retry  time.Duration
	// notice spaces rebuilds; tests shorten it.
	notice time.Duration

	mu    sync.RWMutex
	state state
	// version counts the changes to the state, saved the one last saved; changed is set when a change would show in a
	// build.
	version, saved int
	changed        bool
	// fetch holds ids given without their entry; queue, the titles to look up.
	fetch []Ref
	queue []Want
	wake  chan struct{}
}

// Open reads what was found before from path. A file that cannot be read starts afresh: everything is found again.
func Open(path string, options Options) *Resolver {
	r := &Resolver{
		path: path, retry: options.RetryAfter, notice: noticeEvery, wake: make(chan struct{}, 1),
		state: state{Entries: map[Ref]Entry{}, Given: map[string]Ref{}, Found: map[string]found{}},
	}
	if r.retry <= 0 {
		r.retry = defaultRetryAfter
	}
	if options.Token != "" {
		perSecond := options.RequestsPerSecond
		if perSecond <= 0 {
			perSecond = defaultPerSecond
		}
		language, base := options.Language, options.BaseURL
		if language == "" {
			language = defaultLanguage
		}
		if base == "" {
			base = defaultBaseURL
		}
		r.client = newClient(base, options.Token, language, perSecond)
	}
	if err := r.load(); err != nil {
		slog.Warn("TMDB titles found before could not be read: they are looked up again", "error", err)
	}
	for _, ref := range r.state.Given {
		if _, known := r.state.Entries[ref]; !known && r.client != nil && !slices.Contains(r.fetch, ref) {
			r.fetch = append(r.fetch, ref)
		}
	}
	return r
}

// Searching reports whether titles are looked up on TMDB: only with a token TMDB takes.
func (r *Resolver) Searching() bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.client != nil
}

func givenKey(kind Kind, account, id string) string { return string(kind) + "|" + account + "|" + id }

// Given is the title a provider's details said one of its copies is, empty when none did.
func (r *Resolver) Given(kind Kind, account, id string) Ref {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state.Given[givenKey(kind, account, id)]
}

// Found is the title looking a key up found, empty when nothing was or it was never looked up.
func (r *Resolver) Found(kind Kind, name string, year int) Ref {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.state.Found[Key{name, year}.of(kind)].Ref
}

// Entry is what TMDB says of a title, when it was read.
func (r *Resolver) Entry(ref Ref) (Entry, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	entry, found := r.state.Entries[ref]
	return entry, found
}

// Give keeps the TMDB id a provider's details give for one of its copies. A new one asks for the catalog to be built
// again, once the resolver has read the title, so that the copy joins the others of its title.
func (r *Resolver) Give(kind Kind, account, id, tmdbID string) {
	ref := NewRef(kind, tmdbID)
	if ref == "" || account == "" || id == "" {
		return
	}
	key := givenKey(kind, account, id)
	r.mu.Lock()
	if r.state.Given[key] == ref {
		r.mu.Unlock()
		return
	}
	r.state.Given[key] = ref
	r.version++
	r.changed = true
	if _, known := r.state.Entries[ref]; !known && r.client != nil && !slices.Contains(r.fetch, ref) {
		r.fetch = append(r.fetch, ref)
	}
	r.mu.Unlock()
	r.signal()
}

// Want replaces the titles to look up with these, in the order given, leaving out those looked up lately.
func (r *Resolver) Want(wants []Want) {
	now := time.Now()
	r.mu.Lock()
	if r.client == nil {
		r.mu.Unlock()
		return
	}
	queue := make([]Want, 0, len(wants))
	for _, w := range wants {
		if r.lookedUpLocked(w, now) {
			continue
		}
		if len(w.Names) > maxNames {
			w.Names = w.Names[:maxNames]
		}
		queue = append(queue, w)
	}
	r.queue = queue
	r.mu.Unlock()
	r.signal()
}

// lookedUpLocked reports whether a title was found already, which the next build shows, or every key of it was looked
// up without finding anything not long ago.
func (r *Resolver) lookedUpLocked(w Want, now time.Time) bool {
	if len(w.Keys) == 0 || len(w.Names) == 0 {
		return true
	}
	for _, key := range w.Keys {
		f, seen := r.state.Found[key.of(w.Kind)]
		if seen && f.Ref != "" {
			return true
		}
		if !seen || now.Sub(f.At) >= r.retry {
			return false
		}
	}
	return true
}

// Pending is how many titles wait to be looked up.
func (r *Resolver) Pending() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.queue) + len(r.fetch)
}

func (r *Resolver) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Resolve looks a title up, without keeping what it finds. Each name is searched alone, then, when the title has a year
// and nothing fits, with its year, for a name many titles share. When still nothing fits, the titles of the right years
// that came first are read with all the names TMDB knows them by, in every language and as alternative titles: a
// provider may name a film as Spain does while TMDB answers in another language.
func (r *Resolver) Resolve(ctx context.Context, w Want) (Candidate, bool, error) {
	if r.client == nil {
		return Candidate{}, false, errors.New("no TMDB token")
	}
	names, season := w.Names, 0
	if w.Kind == TV {
		names = make([]string, len(w.Names))
		for i, name := range w.Names {
			var marked int
			if names[i], marked = Season(name); marked > season {
				season = marked
			}
		}
	}
	queries := searchNames(names)
	years := spanOf(w.Year, season)
	searches := []int{0}
	// A season's year is not its series'.
	if years.year != 0 {
		searches = append(searches, years.year)
	}
	var near []Candidate
	for _, name := range queries {
		for _, year := range searches {
			candidates, err := r.client.search(ctx, w.Kind, name, year)
			if err != nil {
				return Candidate{}, false, err
			}
			if picked, ok := choose(candidates, name, years); ok {
				return picked, true, nil
			}
			near = appendNear(near, candidates, years)
		}
	}
	return r.verify(ctx, near, queries, years)
}

// maxVerified bounds the titles read with all their names, for each title looked up.
const maxVerified = 3

// appendNear adds the candidates from the title's span of years, up to maxVerified.
func appendNear(near, candidates []Candidate, years span) []Candidate {
	for _, c := range candidates {
		if len(near) == maxVerified {
			break
		}
		if !years.holds(c.Entry.Year) {
			continue
		}
		if !slices.ContainsFunc(near, func(known Candidate) bool { return known.Ref == c.Ref }) {
			near = append(near, c)
		}
	}
	return near
}

// verify takes the one candidate known by one of the names, as choose does: the one of the title's year when several
// are, none when that leaves more than one.
func (r *Resolver) verify(ctx context.Context, near []Candidate, queries []string, years span) (Candidate, bool, error) {
	wanted := make([]string, 0, len(queries))
	for _, query := range queries {
		wanted = append(wanted, comparable(query))
	}
	var known, sameYear []Candidate
	for _, c := range near {
		entry, names, err := r.client.names(ctx, c.Ref)
		if errors.Is(err, errNotFound) {
			continue
		}
		if err != nil {
			return Candidate{}, false, err
		}
		if slices.ContainsFunc(names, func(name string) bool { return name != "" && slices.Contains(wanted, comparable(name)) }) {
			c.Entry = entry
			known = append(known, c)
			if years.year != 0 && entry.Year == years.year {
				sameYear = append(sameYear, c)
			}
		}
	}
	switch {
	case len(known) == 1:
		return known[0], true, nil
	case len(sameYear) == 1:
		return sameYear[0], true, nil
	}
	return Candidate{}, false, nil
}

// maxQueries bounds the names one title is searched by.
const maxQueries = 3

// searchNames are the names to search: each name, then, for a name with a part in brackets, as "Muzzle (Ajuste de
// cuentas)" or one cut short as "Priest El sicario de Dios (2011", the part before the bracket and, when it has two words
// or more, the part in it: one word in brackets, as "(Karaoke)" or "(adultos", tells something else than a title.
func searchNames(names []string) []string {
	var queries, seen []string
	add := func(name string, words int) {
		name = strings.Trim(strings.TrimSpace(name), " -:|/")
		key := comparable(name)
		if len(queries) < maxQueries && key != "" && len(strings.Fields(key)) >= words && !slices.Contains(seen, key) {
			queries = append(queries, name)
			seen = append(seen, key)
		}
	}
	for _, name := range names {
		add(name, 1)
	}
	for _, name := range names {
		if before, inside, found := strings.Cut(name, "("); found {
			inside, _, _ = strings.Cut(inside, ")")
			add(before, 1)
			if strings.IndexFunc(inside, unicode.IsLetter) >= 0 {
				add(inside, 2)
			}
		}
		if before, after, found := strings.Cut(name, "//"); found {
			add(before, 1)
			add(after, 1)
		}
	}
	return queries
}

// Requests is how many requests were made to TMDB.
func (r *Resolver) Requests() int {
	if r.client == nil {
		return 0
	}
	return r.client.requests
}

// Run reads the titles providers gave ids for and looks up those wanted, until ctx ends. changed is called when what
// was found would change the catalog: when the titles to look up are done, and every few minutes until then.
func (r *Resolver) Run(ctx context.Context, changed func()) {
	saving := time.NewTicker(time.Minute)
	defer saving.Stop()
	defer r.save()
	noticed := time.Now()
	for {
		ref, w, work := r.next()
		if !work {
			r.flush(changed, &noticed, true)
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
			case <-saving.C:
			}
			continue
		}
		err := r.do(ctx, ref, w)
		if ctx.Err() != nil {
			return
		}
		switch {
		case errors.Is(err, ErrRefused):
			slog.Error("TMDB refused the token: titles are no longer looked up there until it changes and the server restarts")
			r.mu.Lock()
			r.client, r.queue, r.fetch = nil, nil, nil
			r.mu.Unlock()
		case err != nil:
			slog.Warn("looking titles up on TMDB failed: trying again in a minute", "error", err)
			r.putBack(ref, w)
			r.flush(changed, &noticed, false)
			if sleep(ctx, failurePause) != nil {
				return
			}
		}
		select {
		case <-saving.C:
			r.flush(changed, &noticed, false)
		default:
		}
	}
}

// next takes the next piece of work: an id given without its entry first, then a title to look up.
func (r *Resolver) next() (Ref, *Want, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return "", nil, false
	}
	if len(r.fetch) > 0 {
		ref := r.fetch[0]
		r.fetch = r.fetch[1:]
		return ref, nil, true
	}
	if len(r.queue) > 0 {
		w := r.queue[0]
		r.queue = r.queue[1:]
		return "", &w, true
	}
	return "", nil, false
}

func (r *Resolver) putBack(ref Ref, w *Want) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client == nil {
		return
	}
	if w != nil {
		r.queue = append([]Want{*w}, r.queue...)
	} else {
		r.fetch = append([]Ref{ref}, r.fetch...)
	}
}

func (r *Resolver) do(ctx context.Context, ref Ref, w *Want) error {
	if w == nil {
		entry, err := r.client.details(ctx, ref)
		if err != nil && !errors.Is(err, errNotFound) {
			return err
		}
		// A title TMDB does not have keeps an empty entry, so that it is not asked for again.
		r.mu.Lock()
		r.state.Entries[ref] = entry
		r.version++
		r.changed = true
		r.mu.Unlock()
		return nil
	}
	picked, ok, err := r.Resolve(ctx, *w)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, key := range w.Keys {
		r.state.Found[key.of(w.Kind)] = found{Ref: picked.Ref, At: now}
	}
	r.version++
	if ok {
		r.state.Entries[picked.Ref] = picked.Entry
		r.changed = true
	}
	return nil
}

// flush saves what changed, and calls changed when a build would show it: when the work is done, or every few minutes.
func (r *Resolver) flush(changed func(), noticed *time.Time, drained bool) {
	r.save()
	r.mu.Lock()
	notify := r.changed && (drained || time.Since(*noticed) >= r.notice)
	if notify {
		r.changed = false
	}
	r.mu.Unlock()
	if notify {
		*noticed = time.Now()
		changed()
	}
}

func (r *Resolver) load() error {
	file, err := os.Open(r.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return err
	}
	var read state
	if err := json.NewDecoder(reader).Decode(&read); err != nil {
		return err
	}
	if read.Entries != nil {
		r.state.Entries = read.Entries
	}
	if read.Given != nil {
		r.state.Given = read.Given
	}
	if read.Found != nil {
		r.state.Found = read.Found
	}
	return nil
}

// save writes the state when it changed. Lookups go on while it is written.
func (r *Resolver) save() {
	r.mu.RLock()
	version := r.version
	if version == r.saved {
		r.mu.RUnlock()
		return
	}
	var buffer bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	err := json.NewEncoder(writer).Encode(r.state)
	r.mu.RUnlock()
	if err == nil {
		err = writer.Close()
	}
	if err == nil {
		temporary := r.path + ".tmp"
		if err = os.WriteFile(temporary, buffer.Bytes(), 0o600); err == nil {
			err = os.Rename(temporary, r.path)
		}
	}
	if err != nil {
		slog.Error("saving the TMDB titles found", "error", err)
		return
	}
	r.mu.Lock()
	r.saved = max(r.saved, version)
	r.mu.Unlock()
}
