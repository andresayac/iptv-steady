package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"iptv-steady/internal/config"
)

func TestArtworkIsNeverFetchedFromTheServersOwnNetwork(t *testing.T) {
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n"))
	}))
	t.Cleanup(host.Close)
	upstream := config.Upstream{ConnectTimeout: time.Second, TLSTimeout: time.Second, HeaderTimeout: time.Second}

	_, err := newArtwork(upstream, t.TempDir(), func() bool { return false }).client.Get(host.URL + "/a.png")
	if !errors.Is(err, errLocalAddress) {
		t.Fatalf("a local address should be refused: %v", err)
	}
	response, err := newArtwork(upstream, t.TempDir(), func() bool { return true }).client.Get(host.URL + "/a.png")
	if err != nil {
		t.Fatalf("a local address should be fetched when a provider is local too: %v", err)
	}
	response.Body.Close()
}

func preflight(handler http.Handler, origin, headers string) http.Header {
	request := httptest.NewRequest(http.MethodOptions, "/player_api.php", nil)
	request.Header.Set("Origin", origin)
	request.Header.Set("Access-Control-Request-Method", "POST")
	request.Header.Set("Access-Control-Request-Headers", headers)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder.Header()
}

func TestCORSCanAllowAnyHeaderAPageAsksFor(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Fatal("a preflight should be answered by CORS") })
	header := preflight(newCORS(config.CORS{Headers: []string{"*"}}).handler(next), "https://player.example", "authorization, x-trace")
	if header.Get("Access-Control-Allow-Headers") != "authorization, x-trace" || header.Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("headers = %v", header)
	}
	if !strings.Contains(header.Get("Access-Control-Allow-Methods"), "POST") {
		t.Fatalf("POST should be allowed: %v", header)
	}
}

func TestCORSWithCredentialsNamesThePageInsteadOfAnySite(t *testing.T) {
	c := newCORS(config.CORS{Credentials: true})
	if c.allowed("https://player.example") != "https://player.example" || c.allowed("") != "" {
		t.Fatalf("allowed = %q", c.allowed("https://player.example"))
	}
	sub := newCORS(config.CORS{Origins: []string{"https://*.tv.example"}})
	for origin, want := range map[string]string{
		"https://capy.tv.example":     "https://capy.tv.example",
		"https://a.b.tv.example":      "https://a.b.tv.example",
		"https://tv.example":          "",
		"http://capy.tv.example":      "",
		"https://capy.tv.example:444": "",
		"https://eviltv.example":      "",
	} {
		if got := sub.allowed(origin); got != want {
			t.Errorf("allowed(%q) = %q, want %q", origin, got, want)
		}
	}
}

func TestContentRangeTellsWhereAPieceStarts(t *testing.T) {
	for value, want := range map[string][3]int64{
		"bytes 450560-2390513/2390514": {450560, 2390514, 1},
		"bytes 0-99/*":                 {0, -1, 1},
		"bytes */1000":                 {0, 0, 0},
		"":                             {0, 0, 0},
	} {
		start, total, ok := contentRange(value)
		if got := [3]int64{start, total, map[bool]int64{true: 1, false: 0}[ok]}; got != want {
			t.Errorf("contentRange(%q) = %v, want %v", value, got, want)
		}
	}
}

// slowImages serves a PNG at any path after pause, or answers status when it is not 200; it counts the requests.
func slowImages(t *testing.T, pause time.Duration, status int) (*artwork, string, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	host := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		time.Sleep(pause)
		if status != http.StatusOK {
			w.WriteHeader(status)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("\x89PNG\r\n\x1a\n" + strings.Repeat("\x07", 600)))
	}))
	t.Cleanup(host.Close)
	upstream := config.Upstream{ConnectTimeout: time.Second, TLSTimeout: time.Second, HeaderTimeout: 5 * time.Second}
	a := newArtwork(upstream, t.TempDir(), func() bool { return true })
	a.perHost = 1
	return a, host.URL, &requests
}

func TestAViewerWaitsForTheReadingAheadOfIt(t *testing.T) {
	a, base, requests := slowImages(t, 150*time.Millisecond, http.StatusOK)
	errs := make(chan error, 2)
	for _, name := range []string{"/a.png", "/b.png"} {
		go func() {
			_, err := a.image(t.Context(), "images", base+name)
			errs <- err
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("a viewer behind another reading should get its image: %v", err)
		}
	}
	if requests.Load() != 2 {
		t.Fatalf("requests = %d", requests.Load())
	}
}

func TestAViewerWhoLeavesWhileWaitingStartsNoReading(t *testing.T) {
	a, base, requests := slowImages(t, 300*time.Millisecond, http.StatusOK)
	go func() { _, _ = a.image(context.Background(), "images", base+"/a.png") }()
	for requests.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := a.image(ctx, "images", base+"/b.png"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	a.queueWait = 20 * time.Millisecond
	if _, err := a.image(t.Context(), "images", base+"/c.png"); !errors.Is(err, errArtBusy) {
		t.Fatalf("a viewer who waited long enough should be told to come back: %v", err)
	}
	time.Sleep(400 * time.Millisecond)
	if requests.Load() != 1 {
		t.Fatalf("only the first image should have been read: %d requests", requests.Load())
	}
}

func TestAnImageThatCouldNotBeReadIsRefusedWithoutAskingAgain(t *testing.T) {
	a, base, requests := slowImages(t, 0, http.StatusNotFound)
	for range 3 {
		if _, err := a.image(t.Context(), "images", base+"/gone.png"); !errors.Is(err, errArtGone) {
			t.Fatalf("err = %v", err)
		}
	}
	if requests.Load() != 1 {
		t.Fatalf("the host was asked %d times", requests.Load())
	}

	busy := cutOff(fmt.Errorf("attempt: %w", errArtBusy))
	if !errors.Is(busy, errArtCut) || !errors.Is(busy, errArtBusy) || !fromHost(busy) || fromHost(os.ErrPermission) {
		t.Fatalf("causes: %v", busy)
	}
	a.remember("busy", busy)
	a.remember("cut", cutOff(nil))
	if until := a.failed["busy"].until; time.Until(until) > artBusyMemory {
		t.Fatalf("a busy host's image is refused until %v", until)
	}
	if until := a.failed["cut"].until; time.Until(until) < artFailureMemory-time.Minute {
		t.Fatalf("a cut image is refused until %v", until)
	}
}
