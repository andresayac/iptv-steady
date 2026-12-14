package relay_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/testkit"
)

// hedging waits long on a silent connection, so that only a hedge can repair it quickly, and treats every reserve as empty.
func hedging(after time.Duration) func(*config.Config) {
	return func(cfg *config.Config) {
		reserve := &cfg.File.Reserve
		cfg.File.StallTimeout, reserve.EmptyStallTimeout, reserve.FullStallTimeout = 3*time.Second, 3*time.Second, 3*time.Second
		reserve.Empty, reserve.Low, reserve.Full = time.Hour, 2*time.Hour, 3*time.Hour
		reserve.HedgeAfter = after
		cfg.File.ReopenTimeout, cfg.Upstream.HeaderTimeout = 3*time.Second, 5*time.Second
	}
}

func hedgedStalls(recorder *memoryRecorder) int {
	count := 0
	for _, event := range recorder.all() {
		if event.Kind == events.Stalled && strings.Contains(event.Detail, "opened beside it") {
			count++
		}
	}
	return count
}

func TestASilentConnectionIsReplacedByOneOpenedBesideIt(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	const stallAt = 1 << 20
	panel.Inject(path, testkit.Fault{Kind: testkit.Stall, At: stallAt})
	s := newStand(t, hedging(100*time.Millisecond), movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "")

	requireIntact(t, got, content)
	if got.elapsed > 2*time.Second {
		t.Fatalf("took %s; the silent connection was waited out instead of hedged", got.elapsed)
	}
	requests := panel.Requests(path)
	if want := fmt.Sprintf("bytes=%d-%d", stallAt, fileSize-1); len(requests) != 2 || requests[1].Range != want {
		t.Fatalf("requests = %+v; want a second one with %s", requests, want)
	}
	if hedgedStalls(s.recorder) != 1 {
		t.Fatalf("events = %v", s.recorder.all())
	}
	requireKinds(t, s.recorder, events.Recovered)
	eventually(t, "the silent connection to be released", func() bool {
		return panel.Active() == 0 && s.pool.Get(testkit.AccountName(0)).Open() == 0
	})
}

func TestAConnectionThatSendsAgainFirstPlaysOnAndTheHedgeIsClosed(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Inject(path,
		testkit.Fault{Kind: testkit.Gap, At: 1 << 20, Lasts: 300 * time.Millisecond},
		testkit.Fault{Kind: testkit.Late, Lasts: 5 * time.Second})
	s := newStand(t, hedging(50*time.Millisecond), movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "")

	requireIntact(t, got, content)
	if got.elapsed > 2*time.Second {
		t.Fatalf("took %s; the late hedge was waited for", got.elapsed)
	}
	if requests := panel.Requests(path); len(requests) != 2 {
		t.Fatalf("requests = %+v; want the hedge to have been tried", requests)
	}
	if slices.Contains(s.recorder.kinds(), events.Stalled) {
		t.Fatalf("events = %v; a connection that sent again was counted as stalled", s.recorder.kinds())
	}
	eventually(t, "the hedge to be closed", func() bool {
		return panel.Active() == 0 && s.pool.Get(testkit.AccountName(0)).Open() == 0
	})
}

func TestNoHedgeOnAnAccountWithoutAPlaceToSpare(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Inject(path, testkit.Fault{Kind: testkit.Stall, At: 1 << 20})
	s := newStand(t, func(cfg *config.Config) {
		hedging(50 * time.Millisecond)(cfg)
		cfg.File.Reserve.EmptyStallTimeout = 300 * time.Millisecond
		withPlaces(1, 0)(cfg)
	}, movie(source(0, "10", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)

	if hedgedStalls(s.recorder) != 0 {
		t.Fatalf("events = %v; a hedge took the account over its limit", s.recorder.all())
	}
	requireKinds(t, s.recorder, events.Stalled, events.Recovered)
}

func TestHedgingIsOffUnlessConfigured(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Inject(path, testkit.Fault{Kind: testkit.Gap, At: 1 << 20, Lasts: 300 * time.Millisecond})
	s := newStand(t, hedging(0), movie(source(0, "10", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)

	if requests := panel.Requests(path); len(requests) != 1 {
		t.Fatalf("requests = %+v; a second connection opened with hedge_after unset", requests)
	}
}

func TestNoHedgeWhileTheViewerHasVideoToSpare(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Inject(path, testkit.Fault{Kind: testkit.Gap, At: 1 << 20, Lasts: 300 * time.Millisecond})
	media := movie(source(0, "10", "mp4"))
	// At this length the file is a few hundred bytes a second, so the read-ahead holds minutes of it.
	media.Length = time.Hour
	s := newStand(t, func(cfg *config.Config) {
		hedging(50 * time.Millisecond)(cfg)
		cfg.File.Reserve.Empty, cfg.File.Reserve.Low, cfg.File.Reserve.Full = time.Second, 2*time.Second, 3*time.Second
	}, media, panel)

	requireIntact(t, s.fetchPaced(), content)

	if requests := panel.Requests(path); len(requests) != 1 {
		t.Fatalf("requests = %+v; a second connection opened while the viewer had video to spare", requests)
	}
}
