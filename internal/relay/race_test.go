package relay_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
)

const raceAfter = 100 * time.Millisecond

func racing(cfg *config.Config) { cfg.File.RaceAfter = raceAfter }

// lateAndPrompt is a title whose first account answers late and whose second answers at once.
func lateAndPrompt(t *testing.T, second relay.Source) (first, other *testkit.Panel, firstPath, secondPath string, content []byte, media relay.Media) {
	first, other = testkit.NewPanel(t), testkit.NewPanel(t)
	content = testkit.Content(fileSize)
	firstPath = first.AddMovie("10", "mp4", content)
	secondPath = other.AddMovie(second.ID, "mp4", content)
	first.Inject(firstPath, testkit.Fault{Kind: testkit.Late})
	return first, other, firstPath, secondPath, content, movie(source(0, "10", "mp4"), second)
}

func TestLateAnswerIsOutrunByAnotherAccount(t *testing.T) {
	first, second, _, _, content, media := lateAndPrompt(t, source(1, "20", "mp4"))
	s := newStand(t, racing, media, first, second)

	got := s.fetch(http.MethodGet, "")

	requireIntact(t, got, content)
	requireServedBy(t, s, 1)
	outrun := slices.IndexFunc(s.recorder.all(), func(event events.Event) bool { return event.Kind == events.Outrun })
	if outrun < 0 {
		t.Fatalf("events = %v; the late account was not charged", s.recorder.kinds())
	}
	if event := s.recorder.all()[outrun]; event.Account != testkit.AccountName(0) || event.DowntimeMS != raceAfter.Milliseconds() {
		t.Fatalf("outrun = %+v", event)
	}
	eventually(t, "the late connection to be released", func() bool {
		return first.Active() == 0 && s.pool.Get(testkit.AccountName(0)).Open() == 0
	})
}

func TestRaceNeverOpensAWorseCopy(t *testing.T) {
	cam := source(1, "20", "mp4")
	cam.Quality = -1000
	first, second, _, secondPath, content, media := lateAndPrompt(t, cam)
	s := newStand(t, racing, media, first, second)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	requireServedBy(t, s, 0)
	if len(second.Requests(secondPath)) != 0 {
		t.Fatal("a CAM copy was opened to race a better one")
	}
}

func TestRaceIsOffUnlessConfigured(t *testing.T) {
	first, second, _, secondPath, content, media := lateAndPrompt(t, source(1, "20", "mp4"))
	s := newStand(t, nil, media, first, second)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	if len(second.Requests(secondPath)) != 0 {
		t.Fatal("a second copy was opened with race_after unset")
	}
}

func TestReadingOnInAPlayingFileDoesNotRace(t *testing.T) {
	first, second := testkit.NewPanel(t), testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	firstPath := first.AddMovie("10", "mp4", content)
	secondPath := second.AddMovie("20", "mp4", content)
	s := newStand(t, racing, movie(source(0, "10", "mp4"), source(1, "20", "mp4")), first, second)
	requireIntact(t, s.fetch(http.MethodGet, ""), content)

	first.Inject(firstPath, testkit.Fault{Kind: testkit.Late})
	got := s.fetch(http.MethodGet, "bytes=1000-")

	if got.status != http.StatusPartialContent || string(got.body) != string(content[1000:]) {
		t.Fatalf("status %d, %d bytes", got.status, len(got.body))
	}
	if len(second.Requests(secondPath)) != 0 {
		t.Fatal("another file was opened while the viewer reads on in the one playing")
	}
}

func TestRaceNeedsAnotherAccount(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	latePath := panel.AddMovie("10", "mp4", content)
	otherPath := panel.AddMovie("11", "mp4", content)
	panel.Inject(latePath, testkit.Fault{Kind: testkit.Late})
	s := newStand(t, racing, movie(source(0, "10", "mp4"), source(0, "11", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	if len(panel.Requests(otherPath)) != 0 {
		t.Fatal("a second connection was opened on the same account")
	}
}
