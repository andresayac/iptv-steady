package relay_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
	"iptv-steady/internal/xtream"
)

// keptFor keeps sessions for linger. A full read-ahead parks only after a minute, so a connection that closes was closed
// by the linger or for another stream.
func keptFor(linger time.Duration) func(*config.Config) {
	return func(cfg *config.Config) { cfg.File.Linger, cfg.File.ParkAfter = linger, time.Minute }
}

// watched waits until the stand recorded n requests as ended: by then each one's session is kept or closed.
func (s *stand) watched(n int) []events.Event {
	s.t.Helper()
	var ended []events.Event
	eventually(s.t, fmt.Sprintf("%d requests to end", n), func() bool {
		ended = ended[:0]
		for _, event := range s.recorder.all() {
			if event.Kind == events.Watched {
				ended = append(ended, event)
			}
		}
		return len(ended) >= n
	})
	return ended
}

func (s *stand) expectPiece(rangeHeader string, content []byte, first, last int) {
	s.t.Helper()
	got := s.fetch(http.MethodGet, rangeHeader)
	want := fmt.Sprintf("bytes %d-%d/%d", first, last, len(content))
	if got.status != http.StatusPartialContent || got.header.Get("Content-Range") != want || !bytes.Equal(got.body, content[first:last+1]) {
		s.t.Fatalf("%s: status %d, range %q, %d bytes", rangeHeader, got.status, got.header.Get("Content-Range"), len(got.body))
	}
	if length := got.header.Get("Content-Length"); length != fmt.Sprint(last-first+1) {
		s.t.Fatalf("%s: length %s", rangeHeader, length)
	}
}

func TestAPlayerReadingAFilmInPiecesUsesOneProviderConnection(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	s := newStand(t, keptFor(5*time.Second), movie(source(0, "10", "mp4")), panel)

	s.expectPiece("bytes=0-1", content, 0, 1)
	s.watched(1)
	s.expectPiece("bytes=0-262143", content, 0, 262143)
	s.watched(2)
	s.expectPiece("bytes=262144-524287", content, 262144, 524287)
	s.watched(3)
	s.expectPiece("bytes=524288-", content, 524288, fileSize-1)
	ended := s.watched(4)

	if asked := panel.Requests(path); len(asked) != 1 || asked[0].Range != "bytes=0-" {
		t.Fatalf("the provider was asked %+v", asked)
	}
	notes := make([]string, 0, len(ended))
	for _, event := range ended {
		notes = append(notes, fmt.Sprintf("%d %s", event.Position, event.Detail))
	}
	want := []string{"0 bytes=0-1", "0 bytes=0-262143, on a kept connection", "262144 bytes=262144-524287, on a kept connection", "524288 bytes=524288-, on a kept connection"}
	if strings.Join(notes, "; ") != strings.Join(want, "; ") {
		t.Fatalf("watched events: %q", notes)
	}
	if started := countKind(s.recorder.all(), events.Started); started != 1 {
		t.Fatalf("%d starts recorded for one start", started)
	}
}

func TestAPlayerThatLeftMidwayIsServedAgainFromWhatWasDelivered(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	s := newStand(t, keptFor(5*time.Second), movie(source(0, "10", "mp4")), panel)
	ctx, cancel := context.WithCancel(context.Background())
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.front.URL, nil)
	request.Header.Set("Range", "bytes=0-")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(response.Body, make([]byte, 300<<10)); err != nil {
		t.Fatal(err)
	}
	cancel()
	response.Body.Close()
	s.watched(1)

	s.expectPiece("bytes=200000-", content, 200000, fileSize-1)

	if asked := panel.Requests(path); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times", len(asked))
	}
}

func TestASeekFarAheadClosesTheKeptConnectionForANewOne(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	s := newStand(t, keptFor(5*time.Second), movie(source(0, "10", "mp4")), panel)

	s.expectPiece("bytes=0-1023", content, 0, 1023)
	s.watched(1)
	s.expectPiece("bytes=1500000-", content, 1500000, fileSize-1)
	s.watched(2)

	if asked := panel.Requests(path); len(asked) != 2 || asked[1].Range != "bytes=1500000-" {
		t.Fatalf("the provider was asked %+v", asked)
	}
	// The second session read to the end of the film and let go of its connection; the first was closed.
	eventually(t, "both provider connections to close", func() bool { return panel.Active() == 0 })
}

func TestAKeptConnectionClosesWhenThePlayerDoesNotComeBack(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	panel.AddMovie("10", "mp4", content)
	s := newStand(t, keptFor(300*time.Millisecond), movie(source(0, "10", "mp4")), panel)

	s.expectPiece("bytes=0-1023", content, 0, 1023)
	s.watched(1)
	if panel.Active() != 1 {
		t.Fatalf("%d provider connections open while the player may come back", panel.Active())
	}

	account := s.pool.Get(testkit.AccountName(0))
	eventually(t, "the kept connection to close", func() bool { return panel.Active() == 0 && account.Open() == 0 })
}

func TestAHeadRequestHandsItsConnectionToThePlayersNextRequest(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	s := newStand(t, keptFor(5*time.Second), movie(source(0, "10", "mp4")), panel)

	if got := s.fetch(http.MethodHead, ""); got.status != http.StatusOK || got.header.Get("Content-Length") != fmt.Sprint(fileSize) {
		t.Fatalf("HEAD = %d, length %q", got.status, got.header.Get("Content-Length"))
	}
	eventually(t, "the HEAD request to end", func() bool { return len(s.engine.Watching()) == 0 })
	got := s.fetch(http.MethodGet, "")
	if got.status != http.StatusOK || !bytes.Equal(got.body, content) {
		t.Fatalf("GET = %d, %d bytes", got.status, len(got.body))
	}

	if asked := panel.Requests(path); len(asked) != 1 {
		t.Fatalf("the provider was asked %d times", len(asked))
	}
}

func TestAKeptConnectionGivesItsPlaceToAnotherFilm(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetLimit(1)
	first, second := testkit.Content(fileSize), testkit.Content(fileSize/2)
	panel.AddMovie("10", "mp4", first)
	panel.AddMovie("11", "mp4", second)
	cfg := testkit.Config(t, panel)
	keptFor(5 * time.Second)(cfg)
	cfg.Accounts[0].MaxConnections = 1
	pool := accounts.NewPool(cfg)
	engine := relay.NewEngine(cfg.File, cfg.Live, pool, &memoryRecorder{}, nil)
	films := map[string]relay.Media{
		"/10": {Kind: xtream.VOD, TitleID: 10, Title: "First", Sources: []relay.Source{source(0, "10", "mp4")}},
		"/11": {Kind: xtream.VOD, TitleID: 11, Title: "Second", Sources: []relay.Source{source(0, "11", "mp4")}},
	}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		engine.ServeFile(w, r, relay.Viewer{User: "viewer", Player: "test-player"}, films[r.URL.Path])
	}))
	t.Cleanup(front.Close)
	get := func(path, rangeHeader string) (int, []byte) {
		request, _ := http.NewRequest(http.MethodGet, front.URL+path, nil)
		request.Header.Set("Range", rangeHeader)
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		return response.StatusCode, body
	}

	if status, body := get("/10", "bytes=0-1023"); status != http.StatusPartialContent || !bytes.Equal(body, first[:1024]) {
		t.Fatalf("first film: status %d, %d bytes", status, len(body))
	}
	eventually(t, "the first request to end", func() bool { return len(engine.Watching()) == 0 })
	if panel.Active() != 1 {
		t.Fatalf("%d provider connections open while the player may come back", panel.Active())
	}
	if status, body := get("/11", ""); status != http.StatusOK || !bytes.Equal(body, second) {
		t.Fatalf("second film on the only place: status %d, %d bytes", status, len(body))
	}
}

func countKind(recorded []events.Event, kind events.Kind) int {
	n := 0
	for _, event := range recorded {
		if event.Kind == kind {
			n++
		}
	}
	return n
}
