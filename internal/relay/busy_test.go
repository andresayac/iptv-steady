package relay_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/testkit"
)

func waitForBusyAccounts(wait time.Duration) func(*config.Config) {
	return func(cfg *config.Config) { cfg.Upstream.BusyWait = wait }
}

func eventsOf(recorder *memoryRecorder, kind events.Kind) []events.Event {
	return slices.DeleteFunc(recorder.all(), func(event events.Event) bool { return event.Kind != kind })
}

func TestAStartWaitsForAProviderThatAsksToWait(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.Inject(path, testkit.Fault{Kind: testkit.Status, Code: http.StatusTooManyRequests, RetryAfter: "1"})
	s := newStand(t, waitForBusyAccounts(3*time.Second), movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "")

	requireIntact(t, got, content)
	if slices.Contains(s.recorder.kinds(), events.GaveUp) {
		t.Fatalf("events = %v; a provider asking to wait must not end the start", s.recorder.kinds())
	}
	if got.elapsed < 900*time.Millisecond {
		t.Fatalf("played after %s; the provider asked for a second", got.elapsed)
	}
	if len(panel.Requests(path)) != 2 {
		t.Fatalf("requests = %d; the busy copy should be asked once more, after the wait", len(panel.Requests(path)))
	}
	rejected := eventsOf(s.recorder, events.Rejected)
	if len(rejected) != 1 || rejected[0].DowntimeMS == 0 || !strings.Contains(rejected[0].Detail, "429") {
		t.Fatalf("rejected = %+v; want the wait charged to the account", rejected)
	}
}

func TestWithoutBusyWaitAProviderAskingToWaitEndsTheStart(t *testing.T) {
	panel := testkit.NewPanel(t)
	path := panel.AddMovie("10", "mp4", testkit.Content(fileSize))
	panel.Inject(path, testkit.Fault{Kind: testkit.Status, Code: http.StatusTooManyRequests, RetryAfter: "1"})
	s := newStand(t, nil, movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "")

	if got.status != http.StatusBadGateway {
		t.Fatalf("status = %d", got.status)
	}
}

func TestAProviderAskingToWaitIsNotCountedAsFailing(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	refusals := make([]testkit.Fault, 4)
	for i := range refusals {
		refusals[i] = testkit.Fault{Kind: testkit.Status, Code: http.StatusServiceUnavailable, RetryAfter: "0"}
	}
	panel.Inject(path, refusals...)
	s := newStand(t, waitForBusyAccounts(3*time.Second), movie(source(0, "10", "mp4")), panel)

	got := s.fetch(http.MethodGet, "")

	requireIntact(t, got, content)
	if s.pool.Get(testkit.AccountName(0)).Blocked() {
		t.Fatalf("%d answers asking to wait opened the breaker, set at %d failures", len(refusals), s.cfg.Upstream.BreakerFailures)
	}
}

func TestABusyAccountWaitsBehindReadyOnes(t *testing.T) {
	first, second := testkit.NewPanel(t), testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	firstPath, secondPath := first.AddMovie("10", "mp4", content), second.AddMovie("11", "mp4", content)
	first.Inject(firstPath, testkit.Fault{Kind: testkit.Status, Code: http.StatusTooManyRequests, RetryAfter: "30"})
	s := newStand(t, waitForBusyAccounts(3*time.Second), movie(source(0, "10", "mp4"), source(1, "11", "mp4")), first, second)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	requireIntact(t, s.fetch(http.MethodGet, ""), content)

	if a, b := len(first.Requests(firstPath)), len(second.Requests(secondPath)); a != 1 || b != 2 {
		t.Fatalf("requests = %d and %d; the account that asked for 30 seconds should be left alone", a, b)
	}
}

// withPlaces gives every account this many places, which its provider keeps counting for lag after a connection closes.
func withPlaces(places int, lag time.Duration) func(*config.Config) {
	return func(cfg *config.Config) {
		cfg.Upstream.BusyWait = 3 * time.Second
		for i := range cfg.Accounts {
			cfg.Accounts[i].MaxConnections, cfg.Accounts[i].ReleaseLag = places, lag
		}
	}
}

func TestANewConnectionWaitsForAPlaceTheProviderStillCounts(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.SetLimit(1)
	panel.SetReleaseLag(400 * time.Millisecond)
	s := newStand(t, withPlaces(1, 400*time.Millisecond), movie(source(0, "10", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	second := s.fetch(http.MethodGet, "")

	requireIntact(t, second, content)
	if n := len(panel.Requests(path)); n != 2 {
		t.Fatalf("requests = %d; the second should wait for the place instead of being refused", n)
	}
	if second.elapsed < 300*time.Millisecond {
		t.Fatalf("the second started after %s, before the provider freed the place", second.elapsed)
	}
}

func TestWithoutAReleaseLagTheProviderRefusesTheNextConnection(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	path := panel.AddMovie("10", "mp4", content)
	panel.SetLimit(1)
	panel.SetReleaseLag(400 * time.Millisecond)
	s := newStand(t, withPlaces(1, 0), movie(source(0, "10", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	second := s.fetch(http.MethodGet, "")

	if second.status != http.StatusBadGateway || len(panel.Requests(path)) != 2 {
		t.Fatalf("status = %d after %d requests; without the lag the provider refuses the second at once", second.status, len(panel.Requests(path)))
	}
}

func TestAClosedConnectionTakesAPlaceOnlyForTheLag(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	panel.AddMovie("10", "mp4", content)
	s := newStand(t, withPlaces(1, 300*time.Millisecond), movie(source(0, "10", "mp4")), panel)
	account := s.pool.Get(testkit.AccountName(0))

	requireIntact(t, s.fetch(http.MethodGet, ""), content)

	if !account.Full() {
		t.Fatal("right after closing, the provider still counts the connection")
	}
	eventually(t, "the place to be free", func() bool { return !account.Full() })
}

func TestLiveWaitsForAChannelThatAnswersNothing(t *testing.T) {
	panel := testkit.NewPanel(t)
	path := panel.AddChannel("7")
	panel.Inject(path, testkit.Fault{Kind: testkit.EmptyBody}, testkit.Fault{Kind: testkit.EmptyBody})
	s := newStand(t, nil, channel(source(0, "7", "ts")), panel)

	watch(t, s, 50_000)

	if slices.Contains(s.recorder.kinds(), events.GaveUp) {
		t.Fatalf("events = %v; an empty answer is a refusal for now, not an offline channel", s.recorder.kinds())
	}
	rejected := eventsOf(s.recorder, events.Rejected)
	if len(rejected) != 2 || rejected[0].Account != testkit.AccountName(0) {
		t.Fatalf("rejected = %+v; each failed open should be recorded with its account", rejected)
	}
}

func TestLiveRecordsWhichAccountsFailedToOpen(t *testing.T) {
	first, second := testkit.NewPanel(t), testkit.NewPanel(t)
	first.Always(first.AddChannel("7"), testkit.Fault{Kind: testkit.ErrorPage})
	second.AddChannel("8")
	s := newStand(t, nil, channel(source(0, "7", "ts"), source(1, "8", "ts")), first, second)

	watch(t, s, 50_000)

	dead := eventsOf(s.recorder, events.DeadLink)
	if len(dead) != 1 || dead[0].Account != testkit.AccountName(0) {
		t.Fatalf("dead links = %+v; want the offline account named", dead)
	}
}

func TestStartsAreTimed(t *testing.T) {
	panel := testkit.NewPanel(t)
	content := testkit.Content(fileSize)
	panel.Inject(panel.AddMovie("10", "mp4", content), testkit.Fault{Kind: testkit.Late})
	s := newStand(t, nil, movie(source(0, "10", "mp4")), panel)

	requireIntact(t, s.fetch(http.MethodGet, ""), content)
	requireIntact(t, s.fetch(http.MethodGet, "bytes=1000-"), content[1000:])

	started := eventsOf(s.recorder, events.Started)
	if len(started) != 1 {
		t.Fatalf("started = %+v; want one, for the request from the beginning", started)
	}
	if started[0].Account != testkit.AccountName(0) || started[0].DowntimeMS < 300 {
		t.Fatalf("started = %+v; want the account and the provider's late answer", started[0])
	}
}

func TestAChannelStartIsTimedOnce(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.Inject(panel.AddChannel("7"), testkit.Fault{Kind: testkit.Cut, At: 20_000})
	s := newStand(t, nil, channel(source(0, "7", "ts")), panel)

	watch(t, s, 100_000)

	requireKinds(t, s.recorder, events.Recovered)
	if started := eventsOf(s.recorder, events.Started); len(started) != 1 || started[0].Account != testkit.AccountName(0) {
		t.Fatalf("started = %+v; want one, with its account, even after reconnecting", started)
	}
}
