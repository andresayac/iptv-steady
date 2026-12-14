package relay_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
)

// pointsAndSpeeds ranks accounts by fixed points and gives them fixed usual speeds, in bytes per second.
type pointsAndSpeeds struct {
	fixedPoints
	speeds map[string]float64
}

func (p pointsAndSpeeds) Speed(account string) (float64, bool) {
	speed, found := p.speeds[account]
	return speed, found
}

// richerSecond is a one-minute film whose first account plays better and holds a smaller copy than the second: by
// points alone, the first account's copy would play.
func richerSecond(t *testing.T, tune func(*config.Config), speeds map[string]float64, firstSize, secondSize int) (s *stand, first, second *testkit.Panel, firstPath, secondPath string, secondContent []byte) {
	t.Helper()
	first, second = testkit.NewPanel(t), testkit.NewPanel(t)
	secondContent = testkit.Content(secondSize)
	firstPath = first.AddMovie("10", "mp4", testkit.Content(firstSize))
	secondPath = second.AddMovie("20", "mp4", secondContent)
	media := movie(source(0, "10", "mp4"), source(1, "20", "mp4"))
	media.Length = time.Minute
	ranker := pointsAndSpeeds{fixedPoints{testkit.AccountName(0): 15, testkit.AccountName(1): 0}, speeds}
	s = newRankedStand(t, tune, ranker, media, first, second)
	return s, first, second, firstPath, secondPath, secondContent
}

func TestTheRicherCopyPlaysOnceItsSizeIsKnown(t *testing.T) {
	s, _, second, _, secondPath, content := richerSecond(t, nil, nil, 1<<20, 2<<20)

	s.engine.Measure(context.Background(), s.media)

	if asked := second.Requests(secondPath); len(asked) != 1 || asked[0].Range != "bytes=0-0" {
		t.Fatalf("measuring asked %v; want the first byte only", asked)
	}
	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	requireServedBy(t, s, 1)
}

func TestWithoutSizesTheAccountsRecordDecides(t *testing.T) {
	s, _, _, _, _, _ := richerSecond(t, nil, nil, 1<<20, 2<<20)

	s.fetch(http.MethodGet, "")

	requireServedBy(t, s, 0)
}

func TestACopyTooRichForItsAccountGoesAfterOnesTheirAccountsCarry(t *testing.T) {
	// The second copy needs 35 KB/s, so its account must usually send 52 KB/s.
	for _, tc := range []struct {
		name  string
		speed float64
		want  int
	}{
		{"its account is too slow for it", 40_000, 0},
		{"its account carries it", 60_000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _, _, _, _ := richerSecond(t, nil, map[string]float64{testkit.AccountName(1): tc.speed}, 1<<20, 2<<20)
			s.engine.Measure(context.Background(), s.media)

			s.fetch(http.MethodGet, "")

			requireServedBy(t, s, tc.want)
		})
	}
}

func TestCopiesAboutAsRichAreLeftToTheAccountsRecord(t *testing.T) {
	s, _, _, _, _, _ := richerSecond(t, nil, nil, 2<<20-100<<10, 2<<20)
	s.engine.Measure(context.Background(), s.media)

	s.fetch(http.MethodGet, "")

	requireServedBy(t, s, 0)
}

func TestMeasuringFindsDeadLinksAndLeavesBusyAccountsAndWorseCopiesAlone(t *testing.T) {
	dead, busy, fine, cam := testkit.NewPanel(t), testkit.NewPanel(t), testkit.NewPanel(t), testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	deadPath := dead.AddMovie("10", "mp4", content)
	dead.Always(deadPath, testkit.Fault{Kind: testkit.Status, Code: http.StatusNotFound})
	busyPath := busy.AddMovie("20", "mp4", content)
	fine.AddMovie("30", "mp4", content)
	camPath := cam.AddMovie("40", "mp4", content)
	worse := source(3, "40", "mp4")
	worse.Quality = -1000
	media := movie(source(0, "10", "mp4"), source(1, "20", "mp4"), source(2, "30", "mp4"), worse)
	media.Length = time.Minute
	s := newRankedStand(t, func(cfg *config.Config) { cfg.Accounts[1].MaxConnections = 1 }, fixedPoints{}, media, dead, busy, fine, cam)
	release := s.pool.Get(testkit.AccountName(1)).Acquire(false)
	defer release()

	s.engine.Measure(context.Background(), media)

	if len(busy.Requests(busyPath)) != 0 || len(cam.Requests(camPath)) != 0 {
		t.Fatal("measuring asked an account with no connection to spare, or a copy that could not play first")
	}
	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	requireServedBy(t, s, 2)
	if asked := len(dead.Requests(deadPath)); asked != 1 {
		t.Fatalf("the dead link was asked %d times; measuring should have found it", asked)
	}
}

func TestServedEventsTellHowFastTheProviderSent(t *testing.T) {
	slow, fast := testkit.NewPanel(t), testkit.NewPanel(t)
	slowPath := slow.AddMovie("10", "mp4", testkit.Content(240<<10))
	slow.Always(slowPath, testkit.Fault{Kind: testkit.Crawl, At: 0})
	fast.AddMovie("20", "mp4", testkit.Content(fileSize))
	for at, panel := range []*testkit.Panel{slow, fast} {
		s := newStand(t, nil, movie(source(0, []string{"10", "20"}[at], "mp4")), panel)

		s.fetch(http.MethodGet, "")

		requireServedBy(t, s, 0)
		var speed int64
		for _, event := range s.recorder.all() {
			if event.Kind == events.Served {
				speed = event.Speed
			}
		}
		// Crawling sends 8 KiB every 100 ms; a fast copy of 2 MiB is sent too quickly to tell.
		if at == 0 && (speed < 60_000 || speed > 110_000) || at == 1 && speed != 0 {
			t.Fatalf("copy %d: speed = %d B/s", at, speed)
		}
	}
}

var _ relay.Ranker = pointsAndSpeeds{}

func TestAnUnmeasuredCopyKeepsItsPlace(t *testing.T) {
	s, _, _, _, _, _ := richerSecond(t, func(cfg *config.Config) { cfg.Accounts[0].MaxConnections = 1 }, nil, 1<<20, 2<<20)
	release := s.pool.Get(testkit.AccountName(0)).Acquire(false)
	s.engine.Measure(context.Background(), s.media)
	release()

	s.fetch(http.MethodGet, "")

	requireServedBy(t, s, 0)
}

func TestPoorerCopiesFollowTheRichestByBitrate(t *testing.T) {
	// By points the order is first, second, third; by bitrate, third, second, first. The third fails when played.
	first, second, third := testkit.NewPanel(t), testkit.NewPanel(t), testkit.NewPanel(t)
	first.AddMovie("10", "mp4", testkit.Content(1<<20))
	secondContent := testkit.Content(3 << 19)
	second.AddMovie("20", "mp4", secondContent)
	thirdPath := third.AddMovie("30", "mp4", testkit.Content(2<<20))
	media := movie(source(0, "10", "mp4"), source(1, "20", "mp4"), source(2, "30", "mp4"))
	media.Length = time.Minute
	points := fixedPoints{testkit.AccountName(0): 15, testkit.AccountName(1): 10, testkit.AccountName(2): 0}
	s := newRankedStand(t, nil, points, media, first, second, third)
	s.engine.Measure(context.Background(), media)
	third.Always(thirdPath, testkit.Fault{Kind: testkit.Status, Code: http.StatusServiceUnavailable})

	requireIntact(t, s.fetch(http.MethodGet, ""), secondContent)
	requireServedBy(t, s, 1)
}
