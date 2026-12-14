package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/testkit"
)

const pageOrigin = "https://player.example"

var pngImage = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{7}, 600)...)

// imageHost serves artwork as provider image hosts do: no CORS header, and sometimes no proper content type. It counts
// the requests for each path.
func imageHost(t *testing.T) (*httptest.Server, func(path string) int) {
	t.Helper()
	var mu sync.Mutex
	hits := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/logos/caracol.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngImage)
	})
	mux.HandleFunc("/public/images/d008", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/*")
		_, _ = w.Write(pngImage)
	})
	mux.HandleFunc("/page", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><script>alert(1)</script></html>")
	})
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(host.Close)
	return host, func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[path]
	}
}

// cuttingHost sends an image a piece of at most cut bytes at a time and then drops the connection, as some image hosts
// do while their cache does not hold it. With ranges it resumes where asked; without, it starts over each time.
func cuttingHost(t *testing.T, image []byte, cut int, ranges bool, pause time.Duration) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		start, status := 0, http.StatusOK
		header := w.Header()
		if ranges {
			header.Set("Accept-Ranges", "bytes")
			if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-", &start); err == nil {
				status = http.StatusPartialContent
				header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(image)-1, len(image)))
			}
		}
		header.Set("Content-Type", "image/jpg")
		header.Set("Content-Length", strconv.Itoa(len(image)-start))
		time.Sleep(pause)
		w.WriteHeader(status)
		// Returning short of the length closes the connection: the reader sees the image cut off.
		_, _ = w.Write(image[start:min(start+cut, len(image))])
	}))
	t.Cleanup(host.Close)
	return host, &requests
}

func artworkPanel(t *testing.T, images string) *testkit.Panel {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	panel.SetList("get_vod_streams", fmt.Sprintf(`[
		{"name":"Up (2009)","stream_id":"10","category_id":"1","container_extension":"mp4","stream_icon":"%[1]s/logos/caracol.png?v=fc21"},
		{"name":"Heat (1995)","stream_id":"11","category_id":"1","container_extension":"mp4","stream_icon":"%[1]s/public/images/d008"},
		{"name":"Alien (1979)","stream_id":"12","category_id":"1","container_extension":"mp4","stream_icon":"%[1]s/page"}]`, images))
	return panel
}

// artworkStand serves the panel's catalog at a public address, as behind a reverse proxy.
func artworkStand(t *testing.T, panel *testkit.Panel, adjust func(*config.Config)) *stand {
	t.Helper()
	cfg := testkit.Config(t, panel)
	if adjust != nil {
		adjust(cfg)
	}
	s := standFor(t, cfg)
	cfg.Server.PublicURL = s.front.URL
	s.sync()
	return s
}

func (s *stand) getFrom(address, origin string, headers ...string) (int, http.Header, []byte) {
	s.t.Helper()
	request, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if origin != "" {
		request.Header.Set("Origin", origin)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		request.Header.Set(headers[i], headers[i+1])
	}
	response, err := http.DefaultClient.Do(request)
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

func (s *stand) icons(origin string) ([]string, http.Header) {
	s.t.Helper()
	_, header, body := s.getFrom(s.api("get_vod_streams"), origin)
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		s.t.Fatalf("%v in %s", err, body)
	}
	var icons []string
	for _, row := range rows {
		icons = append(icons, row["stream_icon"].(string))
	}
	return icons, header
}

func led(s *stand, address string) string {
	scheme, rest, _ := strings.Cut(address, "://")
	return s.front.URL + "/art/" + scheme + "/" + rest
}

func TestWebPagesGetArtworkFromTheServer(t *testing.T) {
	images, hits := imageHost(t)
	s := artworkStand(t, artworkPanel(t, images.URL), nil)
	logo := images.URL + "/logos/caracol.png?v=fc21"

	direct, _ := s.icons("")
	if !slices.Contains(direct, logo) {
		t.Fatalf("players outside a browser should get the provider's address: %v", direct)
	}
	icons, header := s.icons(pageOrigin)
	if !slices.Contains(icons, led(s, logo)) || !slices.Contains(icons, led(s, images.URL+"/public/images/d008")) {
		t.Fatalf("web pages should get artwork on the server: %v", icons)
	}
	if !strings.Contains(strings.Join(header.Values("Vary"), ","), "Origin") {
		t.Fatalf("lists should vary by Origin: %v", header.Values("Vary"))
	}

	status, header, body := s.getFrom(led(s, logo), pageOrigin)
	if status != http.StatusOK || !bytes.Equal(body, pngImage) || header.Get("Content-Type") != "image/png" {
		t.Fatalf("logo: %d %q, %d bytes", status, header.Get("Content-Type"), len(body))
	}
	if header.Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(header.Get("Content-Security-Policy"), "sandbox") || !strings.Contains(header.Get("Cache-Control"), "max-age") {
		t.Fatalf("logo headers: %v", header)
	}
	if status, _, _ := s.getFrom(led(s, logo), pageOrigin, "If-None-Match", header.Get("ETag")); status != http.StatusNotModified {
		t.Fatalf("a logo the browser holds: %d", status)
	}
	if status, _, again := s.get(led(s, logo)); status != http.StatusOK || !bytes.Equal(again, pngImage) || hits("/logos/caracol.png") != 1 {
		t.Fatalf("a logo read before should come from the server's copy: %d, %d reads from its host", status, hits("/logos/caracol.png"))
	}
	status, header, body = s.get(led(s, images.URL+"/public/images/d008"))
	if status != http.StatusOK || header.Get("Content-Type") != "image/png" || !bytes.Equal(body, pngImage) {
		t.Fatalf("an image its host calls image/*: %d %q", status, header.Get("Content-Type"))
	}
	if status, _, _ := s.get(led(s, images.URL+"/page")); status != http.StatusBadGateway {
		t.Fatalf("a page is not an image: %d", status)
	}
	if status, _, _ := s.get(s.front.URL + "/art/https/elsewhere.example/a.png"); status != http.StatusNotFound {
		t.Fatalf("a host no artwork names: %d", status)
	}
}

func TestArtworkStaysWithItsHostWhenTheServerIsAskedTo(t *testing.T) {
	images, _ := imageHost(t)
	s := artworkStand(t, artworkPanel(t, images.URL), func(cfg *config.Config) { cfg.Server.ProxyImages = config.ImagesOff })
	if icons, _ := s.icons(pageOrigin); !slices.Contains(icons, images.URL+"/logos/caracol.png?v=fc21") {
		t.Fatalf("icons = %v", icons)
	}
}

func TestEveryPlayerCanGetArtworkFromTheServer(t *testing.T) {
	images, _ := imageHost(t)
	s := artworkStand(t, artworkPanel(t, images.URL), func(cfg *config.Config) { cfg.Server.ProxyImages = config.ImagesAll })
	logo := led(s, images.URL+"/logos/caracol.png?v=fc21")
	if icons, _ := s.icons(""); !slices.Contains(icons, logo) {
		t.Fatalf("icons = %v", icons)
	}
	_, _, body := s.get(fmt.Sprintf("%s/get.php?username=%s&password=%s&type=m3u_plus", s.front.URL, testkit.ViewerName, testkit.ViewerPassword))
	if !strings.Contains(string(body), `tvg-logo="`+logo+`"`) {
		t.Fatalf("playlist = %s", body)
	}
}

func TestDetailsNameTheirArtworkOnTheServerForWebPages(t *testing.T) {
	images, _ := imageHost(t)
	other, _ := imageHost(t)
	panel := artworkPanel(t, images.URL)
	panel.SetList("get_vod_info", fmt.Sprintf(`{"info":{"plot":"a plot","movie_image":"%s/public/images/d008","backdrop_path":["%s/logos/caracol.png"],"youtube_trailer":"abc","duration_secs":5400},"movie_data":{}}`, other.URL, images.URL))
	panel.SetList("get_series_categories", `[{"category_id":"1","category_name":"Series Drama"}]`)
	panel.SetList("get_series", `[{"name":"Dark (2017)","series_id":"5","category_id":"1"}]`)
	panel.SetSeries("5", fmt.Sprintf(`{"seasons":[{"season_number":1,"cover":"%[1]s/public/images/d008"}],"info":{"cover":"%[1]s/logos/caracol.png"},
		"episodes":{"1":[{"id":"100","episode_num":"1","season":1,"container_extension":"mp4","info":{"movie_image":"%[1]s/page"}}]}}`, images.URL))
	s := artworkStand(t, panel, nil)
	movie := id(s.rows("get_vod_streams")[0]["stream_id"])

	_, _, body := s.getFrom(s.api("get_vod_info", "vod_id", movie), pageOrigin)
	var film struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(body, &film); err != nil {
		t.Fatal(err)
	}
	poster := led(s, other.URL+"/public/images/d008")
	if film.Info["movie_image"] != poster || film.Info["backdrop_path"].([]any)[0] != led(s, images.URL+"/logos/caracol.png") {
		t.Fatalf("details = %s", body)
	}
	if film.Info["youtube_trailer"] != "abc" || film.Info["plot"] != "a plot" || film.Info["duration_secs"] != float64(5400) {
		t.Fatalf("details lost other fields: %s", body)
	}
	// Only the details named that host: the server serves it now.
	if status, _, image := s.get(poster); status != http.StatusOK || !bytes.Equal(image, pngImage) {
		t.Fatalf("poster: %d", status)
	}
	if _, _, plain := s.get(s.api("get_vod_info", "vod_id", movie)); !strings.Contains(string(plain), other.URL+"/public/images/d008") {
		t.Fatalf("players outside a browser should get the provider's address: %s", plain)
	}

	_, _, body = s.getFrom(s.api("get_series_info", "series_id", id(s.rows("get_series")[0]["series_id"])), pageOrigin)
	var show struct {
		Seasons  []map[string]any            `json:"seasons"`
		Info     map[string]any              `json:"info"`
		Episodes map[string][]map[string]any `json:"episodes"`
	}
	if err := json.Unmarshal(body, &show); err != nil {
		t.Fatal(err)
	}
	if show.Seasons[0]["cover"] != led(s, images.URL+"/public/images/d008") || show.Info["cover"] != led(s, images.URL+"/logos/caracol.png") ||
		show.Episodes["1"][0]["info"].(map[string]any)["movie_image"] != led(s, images.URL+"/page") {
		t.Fatalf("series = %s", body)
	}
}

func cutPanel(t *testing.T, icon string) *testkit.Panel {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	panel.SetList("get_vod_streams", fmt.Sprintf(`[{"name":"Up (2009)","stream_id":"10","category_id":"1","container_extension":"mp4","stream_icon":"%s"}]`, icon))
	return panel
}

func TestAnImageItsHostCutsOffIsResumedAndKept(t *testing.T) {
	image := append(slices.Clone(pngImage), bytes.Repeat([]byte{9}, 100_000)...)
	host, requests := cuttingHost(t, image, 30_000, true, 0)
	s := artworkStand(t, cutPanel(t, host.URL+"/public/images/0bb0"), nil)

	status, header, body := s.getFrom(led(s, host.URL+"/public/images/0bb0"), pageOrigin)
	if status != http.StatusOK || !bytes.Equal(body, image) || header.Get("Content-Type") != "image/png" {
		t.Fatalf("status %d, %d of %d bytes, %q", status, len(body), len(image), header.Get("Content-Type"))
	}
	read := requests.Load()
	if read < 4 {
		t.Fatalf("the image came in %d requests: it was not cut", read)
	}
	if status, _, body := s.get(led(s, host.URL+"/public/images/0bb0")); status != http.StatusOK || !bytes.Equal(body, image) || requests.Load() != read {
		t.Fatalf("the kept image: %d, read again from its host: %v", status, requests.Load() != read)
	}
}

func TestAnImageKeepsBeingReadWhenItsViewerLeaves(t *testing.T) {
	image := append(slices.Clone(pngImage), bytes.Repeat([]byte{9}, 100_000)...)
	host, requests := cuttingHost(t, image, 30_000, true, 100*time.Millisecond)
	s := artworkStand(t, cutPanel(t, host.URL+"/slow.jpg"), nil)

	impatient := &http.Client{Timeout: 50 * time.Millisecond}
	if response, err := impatient.Get(led(s, host.URL+"/slow.jpg")); err == nil {
		response.Body.Close()
		t.Fatal("the image should take longer than the viewer waits")
	}
	// The next viewer joins the reading under way, or finds the image kept.
	if status, _, body := s.get(led(s, host.URL+"/slow.jpg")); status != http.StatusOK || !bytes.Equal(body, image) {
		t.Fatalf("status %d, %d bytes", status, len(body))
	}
	if read := requests.Load(); read != 4 {
		t.Fatalf("the image took %d requests from its host, want one reading of 4 pieces", read)
	}
}

func TestAnImageThatCannotBeResumedIsRefusedWhole(t *testing.T) {
	image := append(slices.Clone(pngImage), bytes.Repeat([]byte{9}, 100_000)...)
	host, requests := cuttingHost(t, image, 30_000, false, 0)
	s := artworkStand(t, cutPanel(t, host.URL+"/a.jpg"), nil)

	if status, _, body := s.getFrom(led(s, host.URL+"/a.jpg"), pageOrigin); status != http.StatusBadGateway || len(body) > 100 {
		t.Fatalf("a page should get a clean refusal, not part of an image: %d, %d bytes", status, len(body))
	}
	// Nothing of it is kept, and it is refused for a while without asking its host again.
	before := requests.Load()
	if status, _, _ := s.get(led(s, host.URL+"/a.jpg")); status != http.StatusBadGateway || requests.Load() != before {
		t.Fatalf("status %d, the host asked again: %v", status, requests.Load() != before)
	}
	if kept, _ := os.ReadDir(filepath.Join(s.cfg.DataDir, "art")); len(kept) > 0 {
		t.Fatalf("kept %v", kept)
	}
}

func TestOnlyTheConfiguredSitesMayReadTheAnswers(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	cfg := testkit.Config(t, panel)
	cfg.Server.CORS = config.CORS{Origins: []string{"https://Player.Example", "https://*.tv.example"}, Credentials: true, Headers: []string{"X-Token"}, MaxAge: time.Hour}
	if problems := cfg.Server.CORS.Problems(); len(problems) > 0 {
		t.Fatal(problems)
	}
	s := standFor(t, cfg)
	s.sync()

	for origin, want := range map[string]string{pageOrigin: pageOrigin, "https://capy.tv.example": "https://capy.tv.example", "https://elsewhere.example": "", "": ""} {
		_, header, _ := s.getFrom(s.api("get_vod_streams"), origin)
		credentials := header.Get("Access-Control-Allow-Credentials") == "true"
		if header.Get("Access-Control-Allow-Origin") != want || credentials != (want != "") || !slices.Contains(header.Values("Vary"), "Origin") {
			t.Fatalf("from %q: %v", origin, header)
		}
	}

	ask := func(origin string) *http.Response {
		request, _ := http.NewRequest(http.MethodOptions, s.api(""), nil)
		request.Header.Set("Origin", origin)
		request.Header.Set("Access-Control-Request-Method", "POST")
		request.Header.Set("Access-Control-Request-Headers", "x-token")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		return response
	}
	answer := ask(pageOrigin)
	if answer.StatusCode != http.StatusNoContent || !strings.Contains(answer.Header.Get("Access-Control-Allow-Methods"), "POST") ||
		!strings.Contains(answer.Header.Get("Access-Control-Allow-Headers"), "X-Token") || answer.Header.Get("Access-Control-Max-Age") != "3600" {
		t.Fatalf("preflight: %d %v", answer.StatusCode, answer.Header)
	}
	if refused := ask("https://elsewhere.example"); refused.Header.Get("Access-Control-Allow-Origin") != "" || refused.Header.Get("Access-Control-Allow-Methods") != "" {
		t.Fatalf("a site not allowed got permission: %v", refused.Header)
	}
}

func TestCORSCanBeLeftToTheProxyInFront(t *testing.T) {
	panel, _ := libraryPanel(t, "10", testkit.Content(1024))
	cfg := testkit.Config(t, panel)
	cfg.Server.CORS.Off = true
	s := standFor(t, cfg)
	s.sync()
	if _, header, _ := s.getFrom(s.api("get_vod_streams"), pageOrigin); header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("headers = %v", header)
	}
}

func TestDetailsTakeTheTitlesArtworkOverAHostToAvoid(t *testing.T) {
	slow, other := testkit.NewPanel(t), testkit.NewPanel(t)
	for panel, icon := range map[*testkit.Panel]string{slow: "https://slow.example/public/images/up", other: "https://image.tmdb.org/t/p/w600/up.jpg"} {
		panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
		panel.SetList("get_vod_streams", fmt.Sprintf(`[{"name":"Up (2009)","stream_id":"10","category_id":"1","container_extension":"mp4","stream_icon":"%s"}]`, icon))
	}
	slow.SetList("get_vod_info", `{"info":{"plot":"a plot","movie_image":"https://slow.example/public/images/up","cover_big":"https://slow.example/big/up","backdrop_path":["https://slow.example/wide/up"]},"movie_data":{}}`)
	cfg := testkit.Config(t, slow, other)
	cfg.Catalog.AvoidArtworkHosts = []string{"slow.example"}
	s := standFor(t, cfg)
	s.sync()

	movies := s.rows("get_vod_streams")
	if len(movies) != 1 || movies[0]["stream_icon"] != "https://image.tmdb.org/t/p/w600/up.jpg" {
		t.Fatalf("movies = %v", movies)
	}
	_, _, body := s.get(s.api("get_vod_info", "vod_id", id(movies[0]["stream_id"])))
	var film struct {
		Info map[string]any `json:"info"`
	}
	if err := json.Unmarshal(body, &film); err != nil {
		t.Fatal(err)
	}
	if film.Info["movie_image"] != "https://image.tmdb.org/t/p/w600/up.jpg" || film.Info["cover_big"] != "https://image.tmdb.org/t/p/w600/up.jpg" {
		t.Fatalf("details = %s", body)
	}
	if backdrops, _ := film.Info["backdrop_path"].([]any); len(backdrops) != 1 || backdrops[0] != "https://slow.example/wide/up" {
		t.Fatalf("with no other backdrop the provider's stays: %s", body)
	}
}
