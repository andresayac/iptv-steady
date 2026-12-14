package httpapi_test

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/testkit"
)

const (
	adminName     = "admin"
	adminPassword = "a long admin password"
)

func adminStand(t *testing.T, panels ...*testkit.Panel) *stand {
	t.Helper()
	return standFor(t, adminConfig(t, panels...))
}

func adminConfig(t *testing.T, panels ...*testkit.Panel) *config.Config {
	t.Helper()
	cfg := testkit.Config(t, panels...)
	cfg.Admin = config.Admin{Username: adminName, Password: adminPassword}
	cfg.Events.RetentionDays = 30
	return cfg
}

func (s *stand) admin(path, username, password string) (int, http.Header, []byte) {
	s.t.Helper()
	request, err := http.NewRequest(http.MethodGet, s.front.URL+path, nil)
	if err != nil {
		s.t.Fatal(err)
	}
	if username != "" {
		request.SetBasicAuth(username, password)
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

type adminState struct {
	Accounts []accounts.State     `json:"accounts"`
	Watching []relay.Watch        `json:"watching"`
	Channels []relay.ChannelState `json:"channels"`
}

func (s *stand) adminState() adminState {
	s.t.Helper()
	status, _, body := s.admin("/admin/state.json", adminName, adminPassword)
	var state adminState
	if err := json.Unmarshal(body, &state); status != http.StatusOK || err != nil {
		s.t.Fatalf("state.json: status %d, %v: %s", status, err, body)
	}
	return state
}

func TestThePanelIsOffWithoutAnAdminLogin(t *testing.T) {
	s := newStand(t, testkit.NewPanel(t))

	for _, path := range []string{"/admin", "/admin/state.json", "/admin/events.json"} {
		if status, _, _ := s.admin(path, testkit.ViewerName, testkit.ViewerPassword); status != http.StatusNotFound {
			t.Fatalf("%s: status %d without an admin login", path, status)
		}
	}
}

func TestThePanelAsksForTheAdminLogin(t *testing.T) {
	s := adminStand(t, testkit.NewPanel(t))

	status, header, _ := s.admin("/admin", "", "")
	if status != http.StatusUnauthorized || !strings.HasPrefix(header.Get("WWW-Authenticate"), "Basic") {
		t.Fatalf("without a login: status %d, %q", status, header.Get("WWW-Authenticate"))
	}
	if status, _, _ := s.admin("/admin/state.json", testkit.ViewerName, testkit.ViewerPassword); status != http.StatusUnauthorized {
		t.Fatalf("a viewer's login opened the panel: status %d", status)
	}
	status, header, body := s.admin("/admin", adminName, adminPassword)
	if status != http.StatusOK || !strings.Contains(string(body), "IPTV Steady") {
		t.Fatalf("status %d: %.80s", status, body)
	}
	if header.Get("Access-Control-Allow-Origin") != "" || header.Get("Cache-Control") != "no-store" || !strings.Contains(header.Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatalf("headers = %v", header)
	}
	if status, header, _ := s.admin("/admin/app.js", adminName, adminPassword); status != http.StatusOK || !strings.HasPrefix(header.Get("Content-Type"), "text/javascript") {
		t.Fatalf("app.js: status %d, %q", status, header.Get("Content-Type"))
	}
}

func TestThePanelShowsWhoWatchesWhatAndRecordsWhatTheyReceived(t *testing.T) {
	content := testkit.Content(1 << 21)
	panel, path := libraryPanel(t, "10", content)
	const stallAt = 1 << 19
	panel.Inject(path, testkit.Fault{Kind: testkit.Stall, At: stallAt})
	cfg := adminConfig(t, panel)
	// A silence long enough for the panel to see the request.
	cfg.File.StallTimeout, cfg.File.Reserve.EmptyStallTimeout, cfg.File.Reserve.FullStallTimeout = time.Second, time.Second, time.Second
	s := standFor(t, cfg)
	s.sync()
	address := s.streamURL("movie", id(s.rows("get_vod_streams")[0]["stream_id"]), "mp4")
	// The stall holds the request open while the panel looks at it.
	done := make(chan []byte)
	go func() {
		response, err := http.Get(address)
		if err != nil {
			done <- nil
			return
		}
		defer response.Body.Close()
		body, _ := io.ReadAll(response.Body)
		done <- body
	}()

	var watch relay.Watch
	deadline := time.Now().Add(5 * time.Second)
	for {
		state := s.adminState()
		if len(state.Watching) == 1 && state.Watching[0].Sent > 0 {
			watch = state.Watching[0]
			if len(state.Accounts) != 1 || state.Accounts[0].Name != testkit.AccountName(0) || state.Accounts[0].Open != 1 {
				t.Fatalf("accounts = %+v", state.Accounts)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the playing request never showed: %+v", state)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if watch.User != testkit.ViewerName || watch.Title != "Up (2009)" || watch.Media != "vod" || watch.Account != testkit.AccountName(0) || watch.Total != int64(len(content)) || watch.Offset != 0 {
		t.Fatalf("watch = %+v", watch)
	}

	if body := <-done; len(body) != len(content) {
		t.Fatalf("received %d of %d bytes", len(body), len(content))
	}
	deadline = time.Now().Add(5 * time.Second)
	for len(s.adminState().Watching) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("a finished request still shows as watching")
		}
		time.Sleep(20 * time.Millisecond)
	}
	var watched *events.Event
	s.recorder.mu.Lock()
	for i := range s.recorder.events {
		if s.recorder.events[i].Kind == events.Watched {
			watched = &s.recorder.events[i]
		}
	}
	s.recorder.mu.Unlock()
	if watched == nil || watched.Bytes != int64(len(content)) || watched.User != testkit.ViewerName || watched.DurationMS <= 0 || watched.Account != testkit.AccountName(0) {
		t.Fatalf("watched = %+v", watched)
	}
}

func TestThePanelReadsTheSavedEventsOfThePeriodAsked(t *testing.T) {
	s := adminStand(t, testkit.NewPanel(t))
	journal, err := events.Open(events.Dir(s.cfg.DataDir), 30)
	if err != nil {
		t.Fatal(err)
	}
	journal.Record(events.Event{Time: time.Now().Add(-72 * time.Hour), Kind: events.Stalled, User: "old"})
	journal.Record(events.Event{Kind: events.GaveUp, User: "recent"})
	journal.Close()

	read := func(query string) []events.Event {
		t.Helper()
		status, _, body := s.admin("/admin/events.json"+query, adminName, adminPassword)
		var recorded []events.Event
		if err := json.Unmarshal(body, &recorded); status != http.StatusOK || err != nil {
			t.Fatalf("%s: status %d, %v: %s", query, status, err, body)
		}
		return recorded
	}
	if recent := read("?days=1"); len(recent) != 1 || recent[0].User != "recent" {
		t.Fatalf("last day = %+v", recent)
	}
	if week := read(""); len(week) != 2 {
		t.Fatalf("last week = %+v", week)
	}
	s.cfg.Events.RetentionDays = 1
	if kept := read("?days=7"); len(kept) != 1 {
		t.Fatalf("asked beyond the days events are kept: %+v", kept)
	}
	if status, _, _ := s.admin("/admin/events.json?days=-2", adminName, adminPassword); status != http.StatusBadRequest {
		t.Fatalf("days=-2: status %d", status)
	}
}
