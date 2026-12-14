package relay_test

import (
	"net/http"
	"testing"
	"time"

	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
)

func watchedEvents(recorder *memoryRecorder) []events.Event {
	var out []events.Event
	for _, event := range recorder.all() {
		if event.Kind == events.Watched {
			out = append(out, event)
		}
	}
	return out
}

func TestViewersOfAChannelAreListedWithTheConnectionTheyShare(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.AddChannel("7")
	s := newStand(t, lingering(time.Minute, 0), channel(source(0, "7", "ts")), panel)

	first := tuneIn(t, s.front.URL)
	first.read(20_000)
	second := tuneIn(t, s.front.URL)
	second.read(20_000)

	var watching []relay.Watch
	eventually(t, "both viewers to be listed as playing", func() bool {
		watching = s.engine.Watching()
		return len(watching) == 2 && watching[0].State == "playing" && watching[1].State == "playing"
	})
	for _, watch := range watching {
		if watch.Viewers != 2 || watch.Account != testkit.AccountName(0) || watch.Media != "live" || watch.Sent < 20_000 {
			t.Fatalf("watch = %+v", watch)
		}
	}
	if channels := s.engine.Channels(); len(channels) != 1 || channels[0].Viewers != 2 || channels[0].Lingering {
		t.Fatalf("channels = %+v", channels)
	}

	first.leave()
	second.leave()
	eventually(t, "the channel to be kept for a viewer who comes back", func() bool {
		channels := s.engine.Channels()
		return len(s.engine.Watching()) == 0 && len(channels) == 1 && channels[0].Lingering && channels[0].Viewers == 0
	})
	eventually(t, "each viewer's share to be recorded", func() bool { return len(watchedEvents(s.recorder)) == 2 })
	for _, event := range watchedEvents(s.recorder) {
		if event.Bytes < 20_000 || event.DurationMS <= 0 || event.Account != testkit.AccountName(0) {
			t.Fatalf("watched = %+v", event)
		}
	}
}

func TestARequestThatReceivedNothingRecordsNoViewing(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Always(path, testkit.Fault{Kind: testkit.Status, Code: http.StatusNotFound})
	s := newStand(t, nil, movie(source(0, "10", "mp4")), panel)

	if got := s.fetch(http.MethodGet, ""); got.status != http.StatusBadGateway && got.status != http.StatusNotFound {
		t.Fatalf("status = %d", got.status)
	}
	if watched := watchedEvents(s.recorder); len(watched) != 0 || len(s.engine.Watching()) != 0 {
		t.Fatalf("watched = %+v", watched)
	}
}

func TestAFileRequestShowsWhereItIsAndRecordsWhatItSent(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	panel.AddMovie("10", "mp4", content)
	s := newStand(t, nil, movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "bytes=1000-")

	if got.status != http.StatusPartialContent {
		t.Fatalf("status = %d", got.status)
	}
	eventually(t, "the viewing to be recorded", func() bool { return len(watchedEvents(s.recorder)) == 1 })
	if event := watchedEvents(s.recorder)[0]; event.Bytes != int64(fileSize-1000) || event.User != "viewer" || event.Account != testkit.AccountName(0) {
		t.Fatalf("watched = %+v", event)
	}
	if len(s.engine.Watching()) != 0 {
		t.Fatal("a finished request is still listed")
	}
}
