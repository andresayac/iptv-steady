package httpapi_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/httpapi"
	"iptv-steady/internal/ranking"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/settings"
	"iptv-steady/internal/testkit"
)

type recorder struct {
	mu     sync.Mutex
	events []events.Event
}

func (r *recorder) Record(event events.Event) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recorder) has(kind events.Kind) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.ContainsFunc(r.events, func(e events.Event) bool { return e.Kind == kind })
}

type stand struct {
	t        *testing.T
	cfg      *config.Config
	pool     *accounts.Pool
	manager  *catalog.Manager
	recorder *recorder
	front    *httptest.Server
}

func newStand(t *testing.T, panels ...*testkit.Panel) *stand {
	t.Helper()
	cfg := testkit.Config(t, panels...)
	return standFor(t, cfg)
}

func standFor(t *testing.T, cfg *config.Config) *stand {
	t.Helper()
	pool := accounts.NewPool(cfg)
	manager, err := catalog.NewManager(cfg, pool)
	if err != nil {
		t.Fatal(err)
	}
	log := &recorder{}
	var ranker relay.Ranker
	if cfg.Ranking.Weight > 0 {
		ranker = ranking.New(cfg.Ranking)
	}
	engine := relay.NewEngine(cfg.File, cfg.Live, pool, log, ranker)
	store, err := settings.Open(cfg.DataDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(httpapi.New(cfg, manager, pool, engine, store).Handler())
	t.Cleanup(front.Close)
	return &stand{t: t, cfg: cfg, pool: pool, manager: manager, recorder: log, front: front}
}

func (s *stand) sync() {
	s.t.Helper()
	if err := s.manager.Sync(context.Background()); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stand) api(action string, extra ...string) string {
	values := url.Values{"username": {testkit.ViewerName}, "password": {testkit.ViewerPassword}}
	if action != "" {
		values.Set("action", action)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		values.Set(extra[i], extra[i+1])
	}
	return s.front.URL + "/player_api.php?" + values.Encode()
}

func (s *stand) get(address string) (int, http.Header, []byte) {
	s.t.Helper()
	response, err := http.Get(address)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		s.t.Fatal(err)
	}
	return response.StatusCode, response.Header, body
}

func (s *stand) guideURL() string {
	return fmt.Sprintf("%s/xmltv.php?username=%s&password=%s", s.front.URL, testkit.ViewerName, testkit.ViewerPassword)
}

func (s *stand) listings(action string, extra ...string) []map[string]any {
	s.t.Helper()
	_, _, body := s.get(s.api(action, extra...))
	var answer struct {
		Listings []map[string]any `json:"epg_listings"`
	}
	if err := json.Unmarshal(body, &answer); err != nil {
		s.t.Fatalf("%s: %v in %s", action, err, body)
	}
	return answer.Listings
}

func (s *stand) rows(action string, extra ...string) []map[string]any {
	s.t.Helper()
	_, _, body := s.get(s.api(action, extra...))
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		s.t.Fatalf("%s: %v in %s", action, err, body)
	}
	return rows
}

func (s *stand) streamURL(segment string, id any, extension string) string {
	return fmt.Sprintf("%s/%s/%s/%s/%v.%s", s.front.URL, segment, testkit.ViewerName, testkit.ViewerPassword, id, extension)
}

func id(value any) string {
	return fmt.Sprintf("%.0f", value.(float64))
}

func libraryPanel(t *testing.T, movieID string, content []byte) (*testkit.Panel, string) {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"},{"category_id":"2","category_name":"Adult Stuff"}]`)
	panel.SetList("get_vod_streams", fmt.Sprintf(`[
		{"name":"Up (2009)","stream_id":"%s","category_id":"1","container_extension":"mp4","plot":"long synopsis","added":"100"},
		{"name":"Hidden (2001)","stream_id":"99","category_id":"2","container_extension":"mp4"}]`, movieID))
	return panel, panel.AddMovie(movieID, "mp4", content)
}

func TestLoginHidesProviderAndRejectsBadPasswords(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)

	_, _, login := s.get(s.api(""))
	if strings.Contains(string(login), testkit.Password) || strings.Contains(string(login), panel.URL()) {
		t.Fatalf("login leaks provider details: %s", login)
	}
	if !strings.Contains(string(login), `"auth":1`) {
		t.Fatalf("login = %s", login)
	}
	_, _, rejected := s.get(s.front.URL + "/player_api.php?username=viewer&password=wrong")
	if !strings.Contains(string(rejected), `"auth":0`) {
		t.Fatalf("bad login = %s", rejected)
	}
}

func TestListsAreCompressedAndConditional(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	address := s.api("get_vod_streams")
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}

	request, _ := http.NewRequest(http.MethodGet, address, nil)
	request.Header.Set("Accept-Encoding", "gzip")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	compressed, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("headers = %v", response.Header)
	}
	reader, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal(err)
	}

	request.Header.Set("If-None-Match", response.Header.Get("ETag"))
	conditional, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	conditional.Body.Close()
	if conditional.StatusCode != http.StatusNotModified {
		t.Fatalf("status = %d", conditional.StatusCode)
	}
}

func TestListsApplyFiltersAndCategories(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()

	rows := s.rows("get_vod_streams")
	if len(rows) != 1 || rows[0]["name"] != "Up (2009)" {
		t.Fatalf("rows = %v", rows)
	}
	if _, found := rows[0]["plot"]; found {
		t.Fatal("slim lists should not include the plot")
	}
	categories := s.rows("get_vod_categories")
	if len(categories) != 1 {
		t.Fatalf("categories = %v", categories)
	}
	if got := s.rows("get_vod_streams", "category_id", categories[0]["category_id"].(string)); len(got) != 1 {
		t.Fatalf("category rows = %v", got)
	}
	if got := s.rows("get_vod_streams", "category_id", "12345"); len(got) != 0 {
		t.Fatalf("unknown category rows = %v", got)
	}
}

func TestMovieSurvivesProviderSilenceThroughTheAPI(t *testing.T) {
	content := testkit.Content(1 << 21)
	panel, path := libraryPanel(t, "10", content)
	panel.Inject(path, testkit.Fault{Kind: testkit.Stall, At: 1 << 20})
	s := newStand(t, panel)
	s.sync()
	movie := s.rows("get_vod_streams")[0]

	status, _, body := s.get(s.streamURL("movie", id(movie["stream_id"]), "mp4"))

	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
	if !s.recorder.has(events.Recovered) {
		t.Fatal("the rescue was not recorded")
	}
}

func TestDeadLinkMovesToTheSameTitleOnAnotherAccount(t *testing.T) {
	content := testkit.Content(1 << 18)
	first, path := libraryPanel(t, "10", content)
	first.Always(path, testkit.Fault{Kind: testkit.Status, Code: http.StatusNotFound})
	second, _ := libraryPanel(t, "20", content)
	s := newStand(t, first, second)
	s.sync()
	rows := s.rows("get_vod_streams")
	if len(rows) != 1 {
		t.Fatalf("the two copies should merge: %v", rows)
	}

	status, _, body := s.get(s.streamURL("movie", id(rows[0]["stream_id"]), "mp4"))

	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
}

func TestBrowsersMayReadListsAndPiecesOfFiles(t *testing.T) {
	content := testkit.Content(1 << 16)
	panel, _ := libraryPanel(t, "10", content)
	s := newStand(t, panel)
	s.sync()

	_, header, _ := s.get(s.api("get_vod_streams"))
	if header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("lists: allow origin = %q", header.Get("Access-Control-Allow-Origin"))
	}

	movie := s.streamURL("movie", id(s.rows("get_vod_streams")[0]["stream_id"]), "mp4")
	preflight, err := http.NewRequest(http.MethodOptions, movie, nil)
	if err != nil {
		t.Fatal(err)
	}
	preflight.Header.Set("Origin", "http://player.example")
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflight.Header.Set("Access-Control-Request-Headers", "range")
	answer, err := http.DefaultClient.Do(preflight)
	if err != nil {
		t.Fatal(err)
	}
	answer.Body.Close()
	if answer.StatusCode != http.StatusNoContent || !strings.Contains(answer.Header.Get("Access-Control-Allow-Headers"), "Range") {
		t.Fatalf("preflight: %d, allow headers %q", answer.StatusCode, answer.Header.Get("Access-Control-Allow-Headers"))
	}

	piece, err := http.NewRequest(http.MethodGet, movie, nil)
	if err != nil {
		t.Fatal(err)
	}
	piece.Header.Set("Range", "bytes=100-199")
	response, err := http.DefaultClient.Do(piece)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusPartialContent || !bytes.Equal(body, content[100:200]) {
		t.Fatalf("piece: %d, %d bytes", response.StatusCode, len(body))
	}
	if !strings.Contains(response.Header.Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Fatalf("piece: expose headers %q", response.Header.Get("Access-Control-Expose-Headers"))
	}
}

func TestStreamsRequireValidCredentialsAndKnownTitles(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	movie := id(s.rows("get_vod_streams")[0]["stream_id"])

	if status, _, _ := s.get(fmt.Sprintf("%s/movie/%s/wrong/%s.mp4", s.front.URL, testkit.ViewerName, movie)); status != http.StatusUnauthorized {
		t.Fatalf("bad password status = %d", status)
	}
	if status, _, _ := s.get(s.streamURL("movie", 1, "mp4")); status != http.StatusNotFound {
		t.Fatalf("unknown title status = %d", status)
	}
}

func TestPlayersAreAskedToComeBackWhileTheCatalogLoads(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)

	if _, _, login := s.get(s.api("")); !strings.Contains(string(login), `"auth":1`) {
		t.Fatalf("login before the catalog = %s", login)
	}
	playlist := fmt.Sprintf("%s/get.php?username=%s&password=%s&type=m3u_plus", s.front.URL, testkit.ViewerName, testkit.ViewerPassword)
	for _, address := range []string{
		s.api("get_vod_categories"), s.api("get_vod_streams"), s.api("get_series"), s.api("get_live_streams"),
		s.api("get_vod_info", "vod_id", "100001"), playlist, s.streamURL("movie", 100001, "mp4"), s.streamURL("live", 100001, "ts"),
	} {
		status, header, _ := s.get(address)
		if status != http.StatusServiceUnavailable || header.Get("Retry-After") == "" {
			t.Fatalf("%s before the catalog: status %d, Retry-After %q", address, status, header.Get("Retry-After"))
		}
	}
	if status, _, _ := s.get(fmt.Sprintf("%s/movie/%s/wrong/100001.mp4", s.front.URL, testkit.ViewerName)); status != http.StatusUnauthorized {
		t.Fatalf("bad password before the catalog: status %d", status)
	}

	s.sync()
	movie := id(s.rows("get_vod_streams")[0]["stream_id"])
	if status, _, _ := s.get(s.streamURL("movie", movie, "mp4")); status != http.StatusOK {
		t.Fatalf("movie once the catalog loaded: status %d", status)
	}
}

func TestMovieDetailsUseProxyIdentifiers(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	movie := id(s.rows("get_vod_streams")[0]["stream_id"])

	_, _, body := s.get(s.api("get_vod_info", "vod_id", movie))

	var details struct {
		Info      map[string]any `json:"info"`
		MovieData map[string]any `json:"movie_data"`
	}
	if err := json.Unmarshal(body, &details); err != nil {
		t.Fatal(err)
	}
	if details.Info["plot"] != "a plot" || id(details.MovieData["stream_id"]) != movie {
		t.Fatalf("details = %s", body)
	}
}

func TestMovieDetailsTakeTheRunningTimeFromAnotherCopy(t *testing.T) {
	described, _ := libraryPanel(t, "10", testkit.Content(1024))
	described.SetList("get_vod_info", `{"info":{"plot":"a plot"}}`)
	timed, _ := libraryPanel(t, "20", testkit.Content(1024))
	timed.SetList("get_vod_info", `{"info":{"duration_secs":6420}}`)
	s := newStand(t, described, timed)
	s.sync()
	movie := id(s.rows("get_vod_streams")[0]["stream_id"])

	_, _, body := s.get(s.api("get_vod_info", "vod_id", movie))

	var details struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(body, &details); err != nil {
		t.Fatal(err)
	}
	if details.Info["plot"] != "a plot" || details.Info["duration"] != "01:47:00" || details.Info["duration_secs"] != 6420.0 {
		t.Fatalf("the synopsis should come with the other copy's running time: %s", body)
	}
}

func TestAFilmsProvidersNamingItsTMDBTitleJoinTheirCopies(t *testing.T) {
	english, _ := libraryPanel(t, "10", testkit.Content(1024))
	english.SetList("get_vod_info", `{"info":{"plot":"a plot","tmdb_id":"14160"}}`)
	spanish := testkit.NewPanel(t)
	spanish.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	spanish.SetList("get_vod_streams", `[{"name":"Altamente (2009)","stream_id":"20","category_id":"1","container_extension":"mp4"}]`)
	spanish.SetList("get_vod_info", `{"info":{"tmdb":14160}}`)
	s := newStand(t, english, spanish)
	s.sync()
	films := s.rows("get_vod_streams")
	if len(films) != 2 {
		t.Fatalf("films = %v, want the two names apart before any details are read", films)
	}

	for _, film := range films {
		s.get(s.api("get_vod_info", "vod_id", id(film["stream_id"])))
	}
	s.sync()

	films = s.rows("get_vod_streams")
	if len(films) != 1 || films[0]["tmdb"] != "14160" {
		t.Fatalf("films = %v, want one with TMDB id 14160", films)
	}
	_, _, body := s.get(s.api("get_vod_info", "vod_id", id(films[0]["stream_id"])))
	var details struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(body, &details); err != nil || details.Info["tmdb_id"] != "14160" {
		t.Fatalf("details = %s", body)
	}
}

func TestOpeningAMoviesPageMeasuresItsCopiesWithRankingOn(t *testing.T) {
	for _, on := range []bool{true, false} {
		first, firstPath := libraryPanel(t, "10", testkit.Content(1024))
		second, secondPath := libraryPanel(t, "20", testkit.Content(2048))
		cfg := testkit.Config(t, first, second)
		if on {
			cfg.Ranking = config.Ranking{Weight: 15, HalfLife: time.Hour, Trial: 1 << 30}
		}
		s := standFor(t, cfg)
		s.sync()
		movie := id(s.rows("get_vod_streams")[0]["stream_id"])

		s.get(s.api("get_vod_info", "vod_id", movie))

		measured := func() bool {
			for _, asked := range [][]testkit.Request{first.Requests(firstPath), second.Requests(secondPath)} {
				if len(asked) != 1 || asked[0].Range != "bytes=0-0" {
					return false
				}
			}
			return true
		}
		deadline := time.Now().Add(5 * time.Second)
		for on && !measured() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if on && !measured() {
			t.Fatal("opening the page of a film on two accounts did not ask each copy for its first byte")
		}
		if !on {
			time.Sleep(200 * time.Millisecond)
		}
		if !on && (len(first.Requests(firstPath)) != 0 || len(second.Requests(secondPath)) != 0) {
			t.Fatal("a film was asked for with ranking off")
		}
	}
}

func seriesPanel(t *testing.T, seriesID string, info string) *testkit.Panel {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_series_categories", `[{"category_id":"1","category_name":"Series Drama"}]`)
	panel.SetList("get_series", fmt.Sprintf(`[{"name":"Dark (2017)","series_id":"%s","category_id":"1"}]`, seriesID))
	panel.SetSeries(seriesID, info)
	return panel
}

func TestSeriesMergesSeasonsAndEpisodesFailOver(t *testing.T) {
	content := testkit.Content(1 << 16)
	first := seriesPanel(t, "5", `{"seasons":[],"info":{"plot":"p"},"episodes":{"1":[{"id":"100","episode_num":"1","season":1,"container_extension":"mp4","direct_source":"http://leak"}]}}`)
	second := seriesPanel(t, "9", `{"seasons":[],"info":{},"episodes":[[{"id":"200","episode_num":1,"season":1,"container_extension":"mkv"}],[{"id":"201","episode_num":1,"season":2,"container_extension":"mkv"}]]}`)
	dead := first.AddEpisode("100", "mp4", content)
	first.Always(dead, testkit.Fault{Kind: testkit.Status, Code: http.StatusNotFound})
	second.AddEpisode("200", "mkv", content)
	second.AddEpisode("201", "mkv", content)
	s := newStand(t, first, second)
	s.sync()
	series := s.rows("get_series")
	if len(series) != 1 {
		t.Fatalf("series = %v", series)
	}

	_, _, body := s.get(s.api("get_series_info", "series_id", id(series[0]["series_id"])))

	if strings.Contains(string(body), "http://leak") {
		t.Fatalf("provider address leaked: %s", body)
	}
	var details struct {
		Episodes map[string][]map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(body, &details); err != nil {
		t.Fatal(err)
	}
	if len(details.Episodes["1"]) != 1 || len(details.Episodes["2"]) != 1 {
		t.Fatalf("episodes = %v", details.Episodes)
	}
	for _, season := range []string{"1", "2"} {
		status, _, played := s.get(s.streamURL("series", details.Episodes[season][0]["id"], "mp4"))
		if status != http.StatusOK || !bytes.Equal(played, content) {
			t.Fatalf("season %s: status %d, %d bytes", season, status, len(played))
		}
	}
}

func TestSeasonsListedAsSeriesShowAsOneSeries(t *testing.T) {
	// One provider lists each season as a series, and gives the whole series for each.
	whole := testkit.NewPanel(t)
	whole.SetList("get_series_categories", `[{"category_id":"1","category_name":"Series Drama"}]`)
	whole.SetList("get_series", `[{"name":"Ozark T1","year":"2017","series_id":"1","category_id":"1"},{"name":"Ozark T2","year":"2018","series_id":"2","category_id":"1"},{"name":"Ozark T3","year":"2020","series_id":"3","category_id":"1"}]`)
	for _, series := range []string{"1", "2", "3"} {
		whole.SetSeries(series, `{"seasons":[],"info":{},"episodes":{"1":[{"id":"11","episode_num":1,"season":1}],"2":[{"id":"21","episode_num":1,"season":2}],"3":[{"id":"31","episode_num":1,"season":3}]}}`)
	}
	// Another gives each season's episodes alone, numbered as the first season.
	alone := testkit.NewPanel(t)
	alone.SetList("get_series_categories", `[{"category_id":"1","category_name":"Series Drama"}]`)
	alone.SetList("get_series", `[{"name":"Ozark Temporada 1","year":"2017","series_id":"7","category_id":"1"},{"name":"Ozark Temporada 2","year":"2017","series_id":"8","category_id":"1"}]`)
	alone.SetSeries("7", `{"seasons":[{"season_number":1,"name":"Temporada 1"}],"info":{},"episodes":{"1":[{"id":"71","episode_num":1,"season":1},{"id":"72","episode_num":2,"season":1}]}}`)
	alone.SetSeries("8", `{"seasons":[{"season_number":1,"name":"Temporada 2"}],"info":{},"episodes":{"1":[{"id":"81","episode_num":1,"season":1}]}}`)
	s := newStand(t, whole, alone)
	s.sync()
	series := s.rows("get_series")
	if len(series) != 1 || series[0]["name"] != "Ozark (2017)" {
		t.Fatalf("series = %v, want one Ozark (2017)", series)
	}

	_, _, body := s.get(s.api("get_series_info", "series_id", id(series[0]["series_id"])))

	var details struct {
		Seasons  []map[string]any            `json:"seasons"`
		Episodes map[string][]map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(body, &details); err != nil {
		t.Fatal(err)
	}
	if len(details.Episodes["1"]) != 2 || len(details.Episodes["2"]) != 1 || len(details.Episodes["3"]) != 1 || len(details.Seasons) != 3 {
		t.Fatalf("seasons = %v, episodes = %v; want 2, 1 and 1 episodes in seasons 1 to 3", details.Seasons, details.Episodes)
	}
	if name := details.Seasons[1]["name"]; name != "Temporada 2" {
		t.Fatalf("the second season is named %v, want the name its copy gave", name)
	}
	asked := whole.SeriesAsked("1") + whole.SeriesAsked("2") + whole.SeriesAsked("3")
	if asked != 1 || alone.SeriesAsked("7") != 1 || alone.SeriesAsked("8") != 1 {
		t.Fatalf("the copies of a provider giving the whole series were asked %d times, want once", asked)
	}
}

func TestEpisodeNumbersHandedOutBetweenSyncsSurviveARestart(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_series_categories", `[{"category_id":"1","category_name":"Series Drama"}]`)
	panel.SetList("get_series", `[{"name":"Dark (2017)","series_id":"5","category_id":"1"},{"name":"Lost (2004)","series_id":"6","category_id":"1"}]`)
	for series, episode := range map[string]string{"5": "100", "6": "200"} {
		panel.SetSeries(series, fmt.Sprintf(`{"seasons":[],"info":{},"episodes":{"1":[{"id":"%s","episode_num":"1","season":1,"container_extension":"mp4"}]}}`, episode))
	}
	dark, lost := testkit.Content(1<<16), testkit.Content(1<<15)
	panel.AddEpisode("100", "mp4", dark)
	panel.AddEpisode("200", "mp4", lost)
	s := newStand(t, panel)
	s.sync()
	ctx, stop := context.WithCancel(context.Background())
	running := make(chan struct{})
	go func() {
		defer close(running)
		s.manager.Run(ctx)
	}()
	t.Cleanup(func() {
		stop()
		<-running
	})

	saved := filepath.Join(s.cfg.DataDir, "ids.json")
	synced, err := os.Stat(saved)
	if err != nil {
		t.Fatal(err)
	}

	episode := s.firstEpisode("Dark (2017)")

	// The proxy may be killed at any moment: only what is on disk counts. The file is only read once written, because
	// Windows refuses to replace a file that is open.
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if now, err := os.Stat(saved); err == nil && !now.ModTime().Equal(synced.ModTime()) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("an episode number handed out to a player was not saved")
		}
	}
	restarted := standFor(t, s.cfg)
	if !restarted.manager.Restore() {
		t.Fatal("a restart should restore the catalog from disk")
	}
	restarted.firstEpisode("Lost (2004)")

	status, _, body := restarted.get(restarted.streamURL("series", episode, "mp4"))
	if status != http.StatusOK || !bytes.Equal(body, dark) {
		t.Fatalf("after a restart the episode a player kept plays something else: status %d, %d bytes", status, len(body))
	}
}

// firstEpisode opens a series as a player does and returns the number of its first episode.
func (s *stand) firstEpisode(name string) string {
	s.t.Helper()
	for _, series := range s.rows("get_series") {
		if series["name"] != name {
			continue
		}
		_, _, body := s.get(s.api("get_series_info", "series_id", id(series["series_id"])))
		var details struct {
			Episodes map[string][]struct {
				ID string `json:"id"`
			} `json:"episodes"`
		}
		if err := json.Unmarshal(body, &details); err != nil {
			s.t.Fatal(err)
		}
		if len(details.Episodes["1"]) == 0 {
			s.t.Fatalf("%s has no episodes: %s", name, body)
		}
		return details.Episodes["1"][0].ID
	}
	s.t.Fatalf("%s is not in the catalog", name)
	return ""
}

func TestProviderOutageKeepsItsLastGoodCatalog(t *testing.T) {
	first, _ := libraryPanel(t, "10", testkit.Content(1024))
	second := testkit.NewPanel(t)
	second.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	second.SetList("get_vod_streams", `[{"name":"Coco (2017)","stream_id":"70","category_id":"1","container_extension":"mp4"}]`)
	s := newStand(t, first, second)
	s.sync()
	second.SetBroken(true)

	if err := s.manager.Sync(context.Background()); err == nil {
		t.Fatal("the outage should be reported")
	}
	if rows := s.rows("get_vod_streams"); len(rows) != 2 {
		t.Fatalf("rows = %v", rows)
	}

	restarted := standFor(t, s.cfg)
	if !restarted.manager.Restore() {
		t.Fatal("a restart should restore the catalog from disk")
	}
	if rows := restarted.rows("get_vod_streams"); len(rows) != 2 {
		t.Fatalf("rows after restart = %v", rows)
	}
}

func TestPeekingAtTheSavedCatalogWritesNothing(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	ids := filepath.Join(s.cfg.DataDir, "ids.json")
	if err := os.Remove(ids); err != nil {
		t.Fatal(err)
	}

	beside := standFor(t, s.cfg)
	if !beside.manager.Peek() {
		t.Fatal("the saved catalog should be read")
	}
	if rows := beside.rows("get_vod_streams"); len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
	if _, err := os.Stat(ids); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("peeking wrote the IDs the proxy owns: %v", err)
	}
}

func TestEmptyAnswerNeverReplacesACatalog(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	panel.SetList("get_vod_streams", `[]`)

	if err := s.manager.Sync(context.Background()); err == nil {
		t.Fatal("an empty catalog should be reported")
	}
	if rows := s.rows("get_vod_streams"); len(rows) != 1 {
		t.Fatalf("rows = %v", rows)
	}
}

func TestPlaylistPointsToTheProxy(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	s := newStand(t, panel)
	s.sync()
	address := fmt.Sprintf("%s/get.php?username=%s&password=%s&type=m3u_plus", s.front.URL, testkit.ViewerName, testkit.ViewerPassword)

	status, _, body := s.get(address)

	text := string(body)
	if status != http.StatusOK || !strings.HasPrefix(text, "#EXTM3U") || !strings.Contains(text, s.front.URL+"/movie/") {
		t.Fatalf("status %d: %s", status, text)
	}
	if strings.Contains(text, testkit.Password) || strings.Contains(text, panel.URL()) {
		t.Fatalf("playlist leaks provider details: %s", text)
	}
}

func TestGuideJoinsTheGuidesOfEveryAccount(t *testing.T) {
	const (
		missing  = `<html><head><title>XC_VM - Debug Mode</title></head><body><div class="notfound-404"><h1>XC_VM</h1><h2>EPG_FILE_MISSING</h2></div><p>Cached EPG files are missing.</p></body></html>`
		channels = `<?xml version="1.0" encoding="utf-8" ?><!DOCTYPE tv SYSTEM "xmltv.dtd"><tv generator-info-name="panel"><channel id=""><display-name>RTK 1</display-name></channel></tv>`
		full     = `<?xml version="1.0" encoding="utf-8" ?><tv><channel id="one.co"><display-name>One</display-name></channel><programme start="20261114120000 +0000" stop="20261114130000 +0000" channel="one.co"><title>News</title><category>Noticias</category></programme></tv>`
		latin1   = "<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>\n<tv><channel id=\"es\"><display-name>Espa\xf1a & Co</display-name></channel><programme channel=\"es\"><title>Noticias</title></programme></tv>"
		first    = `<tv><channel id="shared.co"><display-name>Shared</display-name></channel><programme start="20261114120000 +0000" stop="20261114130000 +0000" channel="shared.co"><title>First</title></programme></tv>`
		second   = `<tv><channel id="shared.co"><display-name>Shared</display-name></channel><channel id="two.co"><display-name>Two</display-name></channel><programme start="20261114120000 +0000" stop="20261114130000 +0000" channel="shared.co"><title>Second</title></programme><programme start="20261114120000 +0000" stop="20261114130000 +0000" channel="two.co"><title>Other</title></programme></tv>`
	)
	cases := []struct {
		name    string
		guides  []string // an empty guide answers 404
		want    []string // nothing wanted expects no guide at all
		without []string
	}{
		{"error pages and guides without programmes are skipped", []string{"", missing, channels, full, latin1},
			[]string{`<channel id="one.co"><display-name>One</display-name></channel>`, `<category>Noticias</category>`, "España", "<title>Noticias</title>"}, []string{"RTK 1", "XC_VM"}},
		{"a compressed guide is read", []string{channels, gzipText(t, full)}, []string{"<title>News</title>"}, nil},
		{"a channel takes its programmes from the first guide that has them", []string{first, second},
			[]string{"<title>First</title>", "<title>Other</title>", `<channel id="two.co">`}, []string{"<title>Second</title>"}},
		{"no account holds a guide", []string{"", missing, channels}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var panels []*testkit.Panel
			for _, guide := range c.guides {
				panel := testkit.NewPanel(t)
				panel.SetGuide(guide)
				panels = append(panels, panel)
			}
			s := newStand(t, panels...)

			status, _, body := s.get(s.guideURL())

			text := string(body)
			if len(c.want) == 0 {
				if status != http.StatusBadGateway {
					t.Fatalf("status %d, want 502: %q", status, text)
				}
				return
			}
			if status != http.StatusOK || !strings.HasPrefix(text, `<?xml version="1.0" encoding="UTF-8"?>`) {
				t.Fatalf("status %d: %q", status, text)
			}
			for _, want := range c.want {
				if strings.Count(text, want) != 1 {
					t.Fatalf("guide should hold %q once: %s", want, text)
				}
			}
			for _, unwanted := range c.without {
				if strings.Contains(text, unwanted) {
					t.Fatalf("guide should not hold %q: %s", unwanted, text)
				}
			}
		})
	}
}

func TestPlayersAskingForAChannelsNextProgrammesGetThemFromTheJoinedGuide(t *testing.T) {
	now := time.Now().UTC()
	at := func(offset time.Duration) string { return now.Add(offset).Format("20060102150405 -0700") }
	programme := func(title string, from, to time.Duration) string {
		return fmt.Sprintf(`<programme start="%s" stop="%s" channel="caracol.co"><title lang="es">%s</title><desc>About %s</desc></programme>`, at(from), at(to), title, title)
	}
	withGuide, withoutGuide := testkit.NewPanel(t), testkit.NewPanel(t)
	withGuide.SetGuide(`<tv><channel id="caracol.co"><display-name>Caracol</display-name></channel>` +
		programme("Ended", -2*time.Hour, -time.Hour) + programme("Now", -30*time.Minute, 30*time.Minute) +
		programme("Next", 30*time.Minute, 90*time.Minute) + programme("Later", 90*time.Minute, 150*time.Minute) + `</tv>`)
	withGuide.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	withGuide.SetList("get_live_streams", `[{"name":"Other","stream_id":"9","category_id":"1"}]`)
	// This account has no guide, and its own channel names a guide id only the other account's guide holds.
	withoutGuide.SetList("get_live_categories", `[{"category_id":"1","category_name":"Colombia"}]`)
	withoutGuide.SetList("get_live_streams", `[{"name":"Caracol","stream_id":"7","category_id":"1","epg_channel_id":"caracol.co"}]`)
	s := newStand(t, withoutGuide, withGuide)
	s.sync()
	var channel string
	for _, row := range s.rows("get_live_streams") {
		if row["name"] == "Caracol" {
			channel = id(row["stream_id"])
		}
	}
	if status, _, _ := s.get(s.guideURL()); status != http.StatusOK {
		t.Fatalf("guide status %d", status)
	}

	short := s.listings("get_short_epg", "stream_id", channel, "limit", "2")

	var titles []string
	for _, listing := range short {
		title, _ := base64.StdEncoding.DecodeString(listing["title"].(string))
		titles = append(titles, string(title))
	}
	if !slices.Equal(titles, []string{"Now", "Next"}) {
		t.Fatalf("short guide = %v, want the programme on now and the next one", titles)
	}
	if start := listing(t, short[0], "start_timestamp"); start != strconv.FormatInt(now.Add(-30*time.Minute).Unix(), 10) {
		t.Fatalf("start_timestamp = %s", start)
	}
	table := s.listings("get_simple_data_table", "stream_id", channel)
	playing := 0
	for _, listing := range table {
		if listing["now_playing"] == float64(1) {
			playing++
		}
	}
	if len(table) != 4 || playing != 1 {
		t.Fatalf("data table has %d programmes, %d playing now; want all 4, one playing", len(table), playing)
	}
}

func TestAChannelWithoutAGuideIDGetsTheGuideOfItsName(t *testing.T) {
	now := time.Now().UTC()
	at := func(offset time.Duration) string { return now.Add(offset).Format("20060102150405 -0700") }
	withGuide, withoutGuide := testkit.NewPanel(t), testkit.NewPanel(t)
	withGuide.SetGuide(fmt.Sprintf(`<tv><channel id="caracol.co"><display-name>CARACOL FHD</display-name></channel>`+
		`<programme start="%s" stop="%s" channel="caracol.co"><title>Now</title></programme></tv>`, at(-30*time.Minute), at(30*time.Minute)))
	withGuide.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	withGuide.SetList("get_live_streams", `[{"name":"Other","stream_id":"9","category_id":"1"}]`)
	withoutGuide.SetList("get_live_categories", `[{"category_id":"1","category_name":"Colombia"}]`)
	withoutGuide.SetList("get_live_streams", `[{"name":"Caracol HD","stream_id":"7","category_id":"1"}]`)
	s := newStand(t, withoutGuide, withGuide)
	s.sync()
	if status, _, _ := s.get(s.guideURL()); status != http.StatusOK {
		t.Fatalf("guide status %d", status)
	}
	// The renewed guide asks for the catalog to be built again; a sync builds it here.
	s.sync()

	var channel string
	for _, row := range s.rows("get_live_streams") {
		if row["name"] == "Caracol HD" {
			channel = id(row["stream_id"])
			if row["epg_channel_id"] != "caracol.co" {
				t.Fatalf("epg_channel_id = %v, want caracol.co", row["epg_channel_id"])
			}
		}
	}
	short := s.listings("get_short_epg", "stream_id", channel)
	if len(short) != 1 {
		t.Fatalf("short guide = %v, want the programme on now", short)
	}
}

func listing(t *testing.T, entry map[string]any, field string) string {
	t.Helper()
	value, ok := entry[field].(string)
	if !ok {
		t.Fatalf("listing has no %s: %v", field, entry)
	}
	return value
}

func gzipText(t *testing.T, text string) string {
	t.Helper()
	var packed bytes.Buffer
	writer := gzip.NewWriter(&packed)
	if _, err := writer.Write([]byte(text)); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return packed.String()
}

func TestLiveChannelsPlayThroughTheAPI(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
	panel.AddChannel("7")
	s := newStand(t, panel)
	s.sync()
	channel := id(s.rows("get_live_streams")[0]["stream_id"])

	response, err := http.Get(s.streamURL("live", channel, "ts"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.ReadFull(response.Body, make([]byte, 20_000)); err != nil {
		t.Fatal(err)
	}
}

func TestChannelsOfferedAsHLSAreRelayedWithoutTheProviderAddress(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
	offered := panel.AddHLSChannel("7")
	cfg := testkit.Config(t, panel)
	cfg.Users = append(cfg.Users, config.User{Username: "neighbour", Password: "neighbour-secret"})
	s := standFor(t, cfg)
	s.sync()
	channel := id(s.rows("get_live_streams")[0]["stream_id"])
	provider := []string{testkit.Username, testkit.Password, strings.TrimPrefix(panel.URL(), "http://"), "session-token"}

	for _, extension := range []string{"m3u8", "ts"} {
		t.Run("asked as "+extension, func(t *testing.T) {
			master := relayedPlaylist(t, s.streamURL("live", channel, extension), provider)
			media := relayedPlaylist(t, listedIn(master)[0], provider)

			parts := listedIn(media)
			want := [][]byte{offered.Key, offered.Segments[0], offered.Segments[1]}
			if len(parts) != len(want) {
				t.Fatalf("listed %v in %s", parts, media)
			}
			for i, address := range parts {
				status, _, body := s.get(address)
				if status != http.StatusOK || !bytes.Equal(body, want[i]) {
					t.Fatalf("%s: status %d, %d bytes", address, status, len(body))
				}
			}
			at := strings.LastIndex(parts[1], "/") + 1
			swapped := byte('A')
			if parts[1][at] == swapped {
				swapped = 'B'
			}
			tampered := parts[1][:at] + string(swapped) + parts[1][at+1:]
			if status, _, _ := s.get(tampered); status != http.StatusNotFound {
				t.Fatalf("a name the proxy did not give answered %d", status)
			}
			stranger := strings.Replace(parts[1], "/"+testkit.ViewerPassword+"/", "/wrong/", 1)
			if status, _, _ := s.get(stranger); status != http.StatusUnauthorized {
				t.Fatalf("a segment asked without the viewer's login answered %d", status)
			}
			neighbour := strings.Replace(parts[1], "/"+testkit.ViewerName+"/"+testkit.ViewerPassword+"/", "/neighbour/neighbour-secret/", 1)
			if status, _, _ := s.get(neighbour); status != http.StatusNotFound {
				t.Fatalf("a name given to one viewer answered another with %d", status)
			}
		})
	}
}

// relayedPlaylist reads a playlist the proxy relays, which must name nothing of the provider and must not send the
// player to it.
func relayedPlaylist(t *testing.T, address string, provider []string) string {
	t.Helper()
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Get(address)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "#EXTM3U") {
		t.Fatalf("%s: status %d, location %q, body %s", address, response.StatusCode, response.Header.Get("Location"), body)
	}
	if kind := response.Header.Get("Content-Type"); kind != "application/vnd.apple.mpegurl" {
		t.Fatalf("content type %q", kind)
	}
	for _, secret := range provider {
		if strings.Contains(string(body), secret) {
			t.Fatalf("the playlist names the provider (%s): %s", secret, body)
		}
	}
	return string(body)
}

// listedIn returns the addresses a playlist lists, in order: those of tags, then of lines.
func listedIn(playlist string) []string {
	var addresses []string
	attribute := regexp.MustCompile(`URI="([^"]*)"`)
	for line := range strings.Lines(playlist) {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#"):
			for _, match := range attribute.FindAllStringSubmatch(line, -1) {
				addresses = append(addresses, match[1])
			}
		default:
			addresses = append(addresses, line)
		}
	}
	return addresses
}

func TestALoginPlaysOnNoMoreDevicesThanItsMaxConnections(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"},{"name":"News Two","stream_id":"8","category_id":"1"}]`)
	panel.AddChannel("7")
	panel.AddChannel("8")
	cfg := testkit.Config(t, panel)
	cfg.Users[0].MaxConnections = 1
	s := standFor(t, cfg)
	s.sync()
	channels := s.rows("get_live_streams")
	watch := func(channel any, address, player string) *http.Response {
		t.Helper()
		request, err := http.NewRequest(http.MethodGet, s.streamURL("live", id(channel), "ts"), nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("X-Real-IP", address)
		request.Header.Set("User-Agent", player)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		return response
	}

	tv := watch(channels[0]["stream_id"], "203.0.113.7", "tv")
	if _, err := io.ReadFull(tv.Body, make([]byte, 10_000)); tv.StatusCode != http.StatusOK || err != nil {
		t.Fatalf("the first device: status %d, %v", tv.StatusCode, err)
	}

	if phone := watch(channels[1]["stream_id"], "198.51.100.4", "phone"); phone.StatusCode != http.StatusForbidden {
		t.Fatalf("a second device on a login that allows one: status %d", phone.StatusCode)
	}
	if !s.recorder.has(events.OverLimit) {
		t.Fatal("the device turned away was not recorded")
	}
	if zap := watch(channels[1]["stream_id"], "203.0.113.7", "tv"); zap.StatusCode != http.StatusOK {
		t.Fatalf("the device already playing could not open another channel: status %d", zap.StatusCode)
	}
	_, _, body := s.get(s.api(""))
	var login struct {
		UserInfo struct {
			ActiveConnections string `json:"active_cons"`
		} `json:"user_info"`
	}
	if err := json.Unmarshal(body, &login); err != nil || login.UserInfo.ActiveConnections != "1" {
		t.Fatalf("login reports %q active connections (%v)", login.UserInfo.ActiveConnections, err)
	}
}

func TestMovieTooSlowForItsBitrateMovesToAnIdenticalCopy(t *testing.T) {
	content := testkit.Content(8 << 20)
	first, path := libraryPanel(t, "10", content)
	first.Inject(path, testkit.Fault{Kind: testkit.Crawl, At: 1 << 20})
	second, _ := libraryPanel(t, "20", content)
	for _, panel := range []*testkit.Panel{first, second} {
		panel.SetList("get_vod_info", `{"info":{"plot":"a plot","duration":"00:01:00"},"movie_data":{}}`)
	}
	cfg := testkit.Config(t, first, second)
	cfg.File.Reserve.Low, cfg.File.Reserve.Full = time.Hour, 2*time.Hour
	s := standFor(t, cfg)
	s.sync()
	movie := s.rows("get_vod_streams")[0]
	s.get(s.api("get_vod_info", "vod_id", id(movie["stream_id"])))

	status, _, body := s.get(s.streamURL("movie", id(movie["stream_id"]), "mp4"))

	if status != http.StatusOK || !bytes.Equal(body, content) {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
	if !s.recorder.has(events.Slow) || !s.recorder.has(events.SwitchedCopy) {
		t.Fatal("a provider sending less than the film needs kept the viewer")
	}
}
