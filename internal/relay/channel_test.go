package relay_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
	"iptv-steady/internal/xtream"
)

// tuning is one viewer's open channel.
type tuning struct {
	t        *testing.T
	response *http.Response
	cancel   context.CancelFunc
}

func tuneIn(t *testing.T, url string) *tuning {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		cancel()
		t.Fatalf("status = %d", response.StatusCode)
	}
	return &tuning{t: t, response: response, cancel: cancel}
}

func (v *tuning) read(n int) []byte {
	v.t.Helper()
	data := make([]byte, n)
	if _, err := io.ReadFull(v.response.Body, data); err != nil {
		v.t.Fatalf("the viewer lost the stream: %v", err)
	}
	return data
}

func (v *tuning) leave() {
	v.cancel()
	v.response.Body.Close()
}

func lingering(linger time.Duration, backlog config.ByteSize) func(*config.Config) {
	return func(cfg *config.Config) { cfg.Live.Linger, cfg.Live.Backlog = linger, backlog }
}

func TestViewersOfAChannelShareOneProviderConnection(t *testing.T) {
	panel := testkit.NewPanel(t)
	path := panel.AddChannel("7")
	s := newStand(t, nil, channel(source(0, "7", "ts")), panel)

	first := tuneIn(t, s.front.URL)
	defer first.leave()
	first.read(20_000)
	second := tuneIn(t, s.front.URL)
	defer second.leave()
	second.read(20_000)
	first.read(20_000)

	if n, active := len(panel.Requests(path)), panel.Active(); n != 1 || active != 1 {
		t.Fatalf("requests = %d, open = %d; two viewers of a channel need one provider connection", n, active)
	}
}

func TestAViewerWhoComesBackWithinTheLingerStartsAtOnceOnTheSameConnection(t *testing.T) {
	panel := testkit.NewPanel(t)
	path := panel.AddChannel("7")
	s := newStand(t, lingering(time.Second, 64<<10), channel(source(0, "7", "ts")), panel)

	first := tuneIn(t, s.front.URL)
	first.read(50_000)
	first.leave()
	time.Sleep(100 * time.Millisecond)
	began := time.Now()
	again := tuneIn(t, s.front.URL)
	again.read(64 << 10)
	took := time.Since(began)
	again.leave()

	if n := len(panel.Requests(path)); n != 1 {
		t.Fatalf("requests = %d; coming back within the linger should reuse the connection", n)
	}
	// The provider sends about 650 KB/s here: without the backlog, 64 KiB would take about 100 ms.
	if took > 60*time.Millisecond {
		t.Fatalf("the returning viewer waited %s for what the backlog holds", took)
	}
}

func TestALingeringChannelClosesAfterTheLinger(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.AddChannel("7")
	s := newStand(t, lingering(300*time.Millisecond, 0), channel(source(0, "7", "ts")), panel)
	account := s.pool.Get(testkit.AccountName(0))

	viewer := tuneIn(t, s.front.URL)
	viewer.read(20_000)
	viewer.leave()

	time.Sleep(100 * time.Millisecond)
	if panel.Active() != 1 {
		t.Fatal("the channel should still be open during the linger")
	}
	eventually(t, "the provider connection to close", func() bool { return panel.Active() == 0 && account.Open() == 0 })
}

// twoChannels serves channel a at /a and channel b at /b from one engine.
func twoChannels(t *testing.T, tune func(*config.Config), a, b relay.Media, panels ...*testkit.Panel) (*httptest.Server, *accounts.Pool) {
	t.Helper()
	cfg := testkit.Config(t, panels...)
	tune(cfg)
	pool := accounts.NewPool(cfg)
	engine := relay.NewEngine(cfg.File, cfg.Live, pool, &memoryRecorder{}, nil)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		media := a
		if r.URL.Path == "/b" {
			media = b
		}
		engine.ServeLive(w, r, relay.Viewer{User: "viewer"}, media, "ts")
	}))
	t.Cleanup(front.Close)
	return front, pool
}

func TestALingeringChannelGivesItsPlaceToAnotherChannel(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.AddChannel("7")
	pathB := panel.AddChannel("8")
	panel.SetLimit(1)
	one := relay.Media{Kind: xtream.Live, TitleID: 5, Title: "One", Sources: []relay.Source{source(0, "7", "ts")}}
	other := relay.Media{Kind: xtream.Live, TitleID: 6, Title: "Other", Sources: []relay.Source{source(0, "8", "ts")}}
	front, _ := twoChannels(t, func(cfg *config.Config) {
		lingering(time.Minute, 0)(cfg)
		// The panel, like a provider, notices a closed connection a moment after it closes.
		withPlaces(1, 100*time.Millisecond)(cfg)
	}, one, other, panel)

	first := tuneIn(t, front.URL+"/a")
	first.read(20_000)
	first.leave()
	time.Sleep(50 * time.Millisecond)
	second := tuneIn(t, front.URL+"/b")
	defer second.leave()
	second.read(20_000)

	if n := len(panel.Requests(pathB)); n != 1 {
		t.Fatalf("requests = %d; the idle channel should have given its place before the other one opened", n)
	}
}

func TestAReconnectionNeverCutsAPacket(t *testing.T) {
	panel := testkit.NewPanel(t)
	const cutInsideAPacket = 20_000
	panel.Inject(panel.AddChannel("7"), testkit.Fault{Kind: testkit.Cut, At: cutInsideAPacket})
	s := newStand(t, nil, channel(source(0, "7", "ts")), panel)

	viewer := tuneIn(t, s.front.URL)
	defer viewer.leave()
	data := viewer.read(100_000)

	for at := 0; at+188 <= len(data); at += 188 {
		if data[at] != 0x47 {
			t.Fatalf("byte %d starts no packet: the packet cut at %d reached the viewer", at, cutInsideAPacket)
		}
	}
}
