// Package tmdb finds the TMDB titles a catalog's films and series are, for their artwork and synopsis, and to join
// copies whose providers name them differently.
package tmdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Kind is what TMDB lists a title as.
type Kind string

const (
	Movie Kind = "movie"
	TV    Kind = "tv"
)

// Ref names one TMDB title, as "movie:603".
type Ref string

// NewRef is the reference of a title of kind with a TMDB id, empty when the id is none: providers write "", "0" or
// words where they have none.
func NewRef(kind Kind, id string) Ref {
	id = strings.TrimSpace(id)
	if n, err := strconv.ParseInt(id, 10, 64); err != nil || n <= 0 || kind == "" {
		return ""
	}
	return Ref(string(kind) + ":" + id)
}

// ID is the TMDB id alone.
func (r Ref) ID() string {
	_, id, _ := strings.Cut(string(r), ":")
	return id
}

// Entry is what the catalog takes from TMDB for a title.
type Entry struct {
	Title    string `json:"title,omitempty"`
	Original string `json:"original,omitempty"`
	Year     int    `json:"year,omitempty"`
	Poster   string `json:"poster,omitempty"`
	Backdrop string `json:"backdrop,omitempty"`
	Plot     string `json:"plot,omitempty"`
}

const imageBase = "https://image.tmdb.org/t/p/"

// PosterURL is the address of the title's poster, empty when TMDB has none.
func (e Entry) PosterURL() string { return imageURL("w500", e.Poster) }

// BackdropURL is the address of the title's backdrop, empty when TMDB has none.
func (e Entry) BackdropURL() string { return imageURL("w1280", e.Backdrop) }

func imageURL(size, path string) string {
	if !strings.HasPrefix(path, "/") {
		return ""
	}
	return imageBase + size + path
}

// Candidate is a title a search found.
type Candidate struct {
	Ref   Ref
	Entry Entry
}

var (
	// ErrRefused is TMDB refusing the token: nothing more can be looked up until it is changed.
	ErrRefused  = errors.New("TMDB refused the token")
	errNotFound = errors.New("TMDB has no such title")
)

// client asks TMDB's API, at most a set number of requests a second. Only one goroutine uses it.
type client struct {
	base, token, language string
	http                  *http.Client
	spacing               time.Duration
	next                  time.Time
	// backoff is the first wait before asking again after a failure; tests shorten it.
	backoff time.Duration
	// requests counts the requests made, for reports.
	requests int
}

func newClient(base, token, language string, perSecond float64) *client {
	return &client{
		base: strings.TrimRight(base, "/"), token: token, language: language,
		http:    &http.Client{Timeout: 20 * time.Second},
		spacing: time.Duration(float64(time.Second) / perSecond), backoff: time.Second,
	}
}

// maxAttempts bounds how often a request TMDB answered "too many requests" or failed with is asked again.
const maxAttempts = 4

func (c *client) get(ctx context.Context, path string, query url.Values, into any) error {
	query.Set("language", c.language)
	// An API read access token is a JWT; an API key is not, and goes in the address.
	bearer := strings.Count(c.token, ".") == 2
	if !bearer {
		query.Set("api_key", c.token)
	}
	address := c.base + path + "?" + query.Encode()
	for attempt := 1; ; attempt++ {
		if err := c.pace(ctx); err != nil {
			return err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
		if err != nil {
			return err
		}
		request.Header.Set("Accept", "application/json")
		if bearer {
			request.Header.Set("Authorization", "Bearer "+c.token)
		}
		c.requests++
		response, err := c.http.Do(request)
		if err != nil {
			if ctx.Err() != nil || attempt == maxAttempts {
				return fmt.Errorf("TMDB %s: %w", path, redact(err, c.token))
			}
			if err := sleep(ctx, time.Duration(attempt)*c.backoff); err != nil {
				return err
			}
			continue
		}
		status := response.StatusCode
		switch {
		case status == http.StatusOK:
			err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(into)
			response.Body.Close()
			if err != nil {
				return fmt.Errorf("TMDB %s: %w", path, err)
			}
			return nil
		case status == http.StatusUnauthorized:
			response.Body.Close()
			return ErrRefused
		case status == http.StatusNotFound:
			response.Body.Close()
			return errNotFound
		case (status == http.StatusTooManyRequests || status >= 500) && attempt < maxAttempts:
			wait := time.Duration(attempt) * c.backoff
			if seconds, err := strconv.Atoi(response.Header.Get("Retry-After")); err == nil && seconds >= 0 {
				wait = time.Duration(seconds) * time.Second
			}
			response.Body.Close()
			if err := sleep(ctx, wait); err != nil {
				return err
			}
		default:
			response.Body.Close()
			return fmt.Errorf("TMDB %s: HTTP %d", path, status)
		}
	}
}

// pace waits for the next request's turn.
func (c *client) pace(ctx context.Context) error {
	now := time.Now()
	if c.next.Before(now) {
		c.next = now
	}
	wait := c.next.Sub(now)
	c.next = c.next.Add(c.spacing)
	return sleep(ctx, wait)
}

func sleep(ctx context.Context, wait time.Duration) error {
	if wait <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// redact keeps an API key, which goes in the address, out of errors that quote the address.
func redact(err error, token string) error {
	if token == "" || !strings.Contains(err.Error(), token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), token, "***"))
}

// result is a title as TMDB's searches and details give it: films have a title and a release date, series a name and
// a first air date.
type result struct {
	ID            int64  `json:"id"`
	Title         string `json:"title"`
	Name          string `json:"name"`
	OriginalTitle string `json:"original_title"`
	OriginalName  string `json:"original_name"`
	ReleaseDate   string `json:"release_date"`
	FirstAirDate  string `json:"first_air_date"`
	PosterPath    string `json:"poster_path"`
	BackdropPath  string `json:"backdrop_path"`
	Overview      string `json:"overview"`
}

func (r result) entry() Entry {
	date := r.ReleaseDate
	if date == "" {
		date = r.FirstAirDate
	}
	year, _ := strconv.Atoi(strings.SplitN(date, "-", 2)[0])
	return Entry{
		Title: firstOf(r.Title, r.Name), Original: firstOf(r.OriginalTitle, r.OriginalName), Year: year,
		Poster: r.PosterPath, Backdrop: r.BackdropPath, Plot: strings.TrimSpace(r.Overview),
	}
}

func firstOf(values ...string) string {
	for _, value := range values {
		if value = strings.TrimSpace(value); value != "" {
			return value
		}
	}
	return ""
}

// search finds titles of kind by name, from year when it is not zero.
func (c *client) search(ctx context.Context, kind Kind, name string, year int) ([]Candidate, error) {
	query := url.Values{"query": {name}, "include_adult": {"false"}}
	if year > 0 {
		if kind == TV {
			query.Set("first_air_date_year", strconv.Itoa(year))
		} else {
			query.Set("year", strconv.Itoa(year))
		}
	}
	var answer struct {
		Results []result `json:"results"`
	}
	if err := c.get(ctx, "/search/"+string(kind), query, &answer); err != nil {
		return nil, err
	}
	candidates := make([]Candidate, 0, len(answer.Results))
	for _, r := range answer.Results {
		if ref := NewRef(kind, strconv.FormatInt(r.ID, 10)); ref != "" {
			candidates = append(candidates, Candidate{Ref: ref, Entry: r.entry()})
		}
	}
	return candidates, nil
}

// titled is a title with every name TMDB knows it by: its alternative titles, and its name in each translation.
type titled struct {
	result
	AlternativeTitles struct {
		Titles  []struct{ Title string } `json:"titles"`
		Results []struct{ Title string } `json:"results"`
	} `json:"alternative_titles"`
	Translations struct {
		Translations []struct {
			Data struct{ Title, Name string } `json:"data"`
		} `json:"translations"`
	} `json:"translations"`
}

// names reads one title, with every name it is known by.
func (c *client) names(ctx context.Context, ref Ref) (Entry, []string, error) {
	kind, id, _ := strings.Cut(string(ref), ":")
	var answer titled
	if err := c.get(ctx, "/"+kind+"/"+id, url.Values{"append_to_response": {"alternative_titles,translations"}}, &answer); err != nil {
		return Entry{}, nil, err
	}
	entry := answer.entry()
	names := []string{entry.Title, entry.Original}
	for _, alternative := range append(answer.AlternativeTitles.Titles, answer.AlternativeTitles.Results...) {
		names = append(names, alternative.Title)
	}
	for _, translation := range answer.Translations.Translations {
		names = append(names, translation.Data.Title, translation.Data.Name)
	}
	return entry, names, nil
}

// details reads one title.
func (c *client) details(ctx context.Context, ref Ref) (Entry, error) {
	kind, id, _ := strings.Cut(string(ref), ":")
	var answer result
	if err := c.get(ctx, "/"+kind+"/"+id, url.Values{}, &answer); err != nil {
		return Entry{}, err
	}
	return answer.entry(), nil
}
