package httpapi_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/testkit"
)

// filmPanel is a provider whose films are named, each played from its own number.
func filmPanel(t *testing.T, films map[string]string) *testkit.Panel {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	var rows []string
	for id, name := range films {
		rows = append(rows, fmt.Sprintf(`{"name":%q,"stream_id":%q,"category_id":"1","container_extension":"mp4"}`, name, id))
		panel.AddMovie(id, "mp4", testkit.Content(64<<10))
	}
	panel.SetList("get_vod_streams", "["+strings.Join(rows, ",")+"]")
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[]`)
	return panel
}

func (s *stand) apiAs(username, password, action string, extra ...string) string {
	values := url.Values{"username": {username}, "password": {password}}
	if action != "" {
		values.Set("action", action)
	}
	for i := 0; i+1 < len(extra); i += 2 {
		values.Set(extra[i], extra[i+1])
	}
	return s.front.URL + "/player_api.php?" + values.Encode()
}

func (s *stand) rowsAs(username, password, action string) []map[string]any {
	s.t.Helper()
	_, _, body := s.get(s.apiAs(username, password, action))
	var rows []map[string]any
	if err := json.Unmarshal(body, &rows); err != nil {
		s.t.Fatalf("%s: %v in %s", action, err, body)
	}
	return rows
}

// numbers maps the names of a list's rows to their numbers.
func numbers(rows []map[string]any, field string) map[string]string {
	out := map[string]string{}
	for _, row := range rows {
		out[row["name"].(string)] = id(row[field])
	}
	return out
}

func sortedKeys(values map[string]string) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestAUserLimitedToAnAccountSeesAndPlaysOnlyWhatItCarries(t *testing.T) {
	first := filmPanel(t, map[string]string{"10": "Up (2009)", "11": "Only First (2001)"})
	second := filmPanel(t, map[string]string{"20": "Up (2009)", "21": "Only Second (2002)"})
	cfg := testkit.Config(t, first, second)
	cfg.Users = append(cfg.Users, config.User{Username: "family", Password: "family-secret", Accounts: []string{testkit.AccountName(1)}})
	s := standFor(t, cfg)
	s.sync()
	everyone := numbers(s.rows("get_vod_streams"), "stream_id")

	limited := numbers(s.rowsAs("family", "family-secret", "get_vod_streams"), "stream_id")

	if got := sortedKeys(limited); !slices.Equal(got, []string{"Only Second (2002)", "Up (2009)"}) {
		t.Fatalf("films = %v", got)
	}
	for name, number := range limited {
		if everyone[name] != number {
			t.Fatalf("%s is number %s for the limited user and %s for everyone", name, number, everyone[name])
		}
	}
	movie := func(number string) string {
		return fmt.Sprintf("%s/movie/family/family-secret/%s.mp4", s.front.URL, number)
	}
	status, _, body := s.get(movie(limited["Up (2009)"]))
	if status != http.StatusOK || len(body) != 64<<10 {
		t.Fatalf("Up: status %d, %d bytes", status, len(body))
	}
	if asked := len(first.Requests("/movie/provider-user/provider-secret/10.mp4")); asked != 0 {
		t.Fatalf("the first account was asked %d times for a user who may not use it", asked)
	}
	if status, _, _ := s.get(movie(everyone["Only First (2001)"])); status != http.StatusNotFound {
		t.Fatalf("a film only the first account carries: status %d", status)
	}
	_, _, details := s.get(s.apiAs("family", "family-secret", "get_vod_info", "vod_id", everyone["Only First (2001)"]))
	if strings.Contains(string(details), "Only First") {
		t.Fatalf("details of a film the user cannot see: %s", details)
	}
}

func TestAUserSeesOnlyTheirSections(t *testing.T) {
	panel := filmPanel(t, map[string]string{"10": "Up (2009)"})
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
	panel.AddChannel("7")
	cfg := testkit.Config(t, panel)
	cfg.Users = append(cfg.Users, config.User{Username: "tv", Password: "tv-secret", Sections: []string{"live"}})
	s := standFor(t, cfg)
	s.sync()
	film := id(s.rows("get_vod_streams")[0]["stream_id"])

	if rows := s.rowsAs("tv", "tv-secret", "get_vod_streams"); len(rows) != 0 {
		t.Fatalf("films = %v", rows)
	}
	if rows := s.rowsAs("tv", "tv-secret", "get_vod_categories"); len(rows) != 0 {
		t.Fatalf("film categories = %v", rows)
	}
	if rows := s.rowsAs("tv", "tv-secret", "get_live_streams"); len(rows) != 1 {
		t.Fatalf("channels = %v", rows)
	}
	if status, _, _ := s.get(fmt.Sprintf("%s/movie/tv/tv-secret/%s.mp4", s.front.URL, film)); status != http.StatusNotFound {
		t.Fatalf("a film for a user who sees live TV only: status %d", status)
	}
	status, _, playlist := s.get(s.front.URL + "/get.php?username=tv&password=tv-secret")
	if status != http.StatusOK || strings.Contains(string(playlist), "/movie/") || !strings.Contains(string(playlist), "/live/") {
		t.Fatalf("playlist: status %d\n%s", status, playlist)
	}
}

func TestADisabledOrExpiredLoginIsRefusedAndSaysWhy(t *testing.T) {
	panel := filmPanel(t, map[string]string{"10": "Up (2009)"})
	cfg := testkit.Config(t, panel)
	cfg.Users = append(cfg.Users,
		config.User{Username: "off", Password: "off-secret", Disabled: true},
		config.User{Username: "late", Password: "late-secret", ExpiresAt: time.Now().Add(-time.Minute)},
		config.User{Username: "paid", Password: "paid-secret", ExpiresAt: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)},
	)
	s := standFor(t, cfg)
	s.sync()
	film := id(s.rows("get_vod_streams")[0]["stream_id"])

	for _, refused := range []struct{ name, status string }{{"off", "Disabled"}, {"late", "Expired"}} {
		_, _, body := s.get(s.apiAs(refused.name, refused.name+"-secret", ""))
		var login struct {
			UserInfo map[string]any `json:"user_info"`
		}
		if err := json.Unmarshal(body, &login); err != nil || login.UserInfo["auth"] != float64(0) || login.UserInfo["status"] != refused.status {
			t.Fatalf("%s: %s", refused.name, body)
		}
		if _, _, films := s.get(s.apiAs(refused.name, refused.name+"-secret", "get_vod_streams")); strings.Contains(string(films), "Up") {
			t.Fatalf("%s listed films: %s", refused.name, films)
		}
		status, _, _ := s.get(fmt.Sprintf("%s/movie/%s/%s-secret/%s.mp4", s.front.URL, refused.name, refused.name, film))
		if status != http.StatusForbidden {
			t.Fatalf("%s played: status %d", refused.name, status)
		}
	}
	_, _, body := s.get(s.apiAs("paid", "paid-secret", ""))
	if !strings.Contains(string(body), fmt.Sprintf(`"exp_date":"%d"`, time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC).Unix())) {
		t.Fatalf("a login with an end should show it: %s", body)
	}
}

// change sends a change to the panel as its page does, or from another site when crossSite.
func (s *stand) change(method, path string, body any, crossSite bool) (int, []byte) {
	s.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			s.t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequest(method, s.front.URL+path, reader)
	if err != nil {
		s.t.Fatal(err)
	}
	request.SetBasicAuth(adminName, adminPassword)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Sec-Fetch-Site", "same-origin")
	if crossSite {
		request.Header.Set("Sec-Fetch-Site", "cross-site")
		request.Header.Set("Origin", "https://elsewhere.example")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		s.t.Fatal(err)
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(response.Body)
	return response.StatusCode, answer
}

func TestThePanelAddsAndChangesUsers(t *testing.T) {
	panel := filmPanel(t, map[string]string{"10": "Up (2009)"})
	s := adminStand(t, panel)
	s.sync()
	newcomer := map[string]any{"username": "newcomer", "password": "new-secret", "max_connections": 1, "note": "Neighbour"}

	if status, _ := s.change(http.MethodPost, "/admin/users", newcomer, true); status != http.StatusForbidden {
		t.Fatalf("a change from another site: status %d", status)
	}
	if _, _, login := s.get(s.apiAs("newcomer", "new-secret", "")); !strings.Contains(string(login), `"auth":0`) {
		t.Fatalf("the change from another site was made: %s", login)
	}
	if status, body := s.change(http.MethodPost, "/admin/users", newcomer, false); status != http.StatusCreated {
		t.Fatalf("status %d: %s", status, body)
	}
	if rows := s.rowsAs("newcomer", "new-secret", "get_vod_streams"); len(rows) != 1 {
		t.Fatalf("the new user sees %d films", len(rows))
	}
	if status, _ := s.change(http.MethodPost, "/admin/users", newcomer, false); status != http.StatusConflict {
		t.Fatalf("a second user of the same name: status %d", status)
	}
	if status, body := s.change(http.MethodPost, "/admin/users", map[string]any{"username": "x", "password": "y", "admin": true}, false); status != http.StatusBadRequest {
		t.Fatalf("an unknown field: status %d: %s", status, body)
	}
	renamed := map[string]any{"username": "other", "password": "new-secret"}
	if status, _ := s.change(http.MethodPut, "/admin/users/newcomer", renamed, false); status != http.StatusBadRequest {
		t.Fatalf("a rename: status %d", status)
	}
	newcomer["disabled"] = true
	if status, body := s.change(http.MethodPut, "/admin/users/newcomer", newcomer, false); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}
	status, _, body := s.admin("/admin/users.json", adminName, adminPassword)
	var users []map[string]any
	if err := json.Unmarshal(body, &users); status != http.StatusOK || err != nil {
		t.Fatalf("users.json: status %d, %v", status, err)
	}
	if len(users) != 2 || users[1]["status"] != "disabled" || users[1]["note"] != "Neighbour" || users[1]["password"] != "new-secret" {
		t.Fatalf("users = %v", users)
	}
	if status, _ := s.change(http.MethodDelete, "/admin/users/newcomer", nil, false); status != http.StatusNoContent {
		t.Fatalf("delete: status %d", status)
	}
	if status, _ := s.change(http.MethodDelete, "/admin/users/newcomer", nil, false); status != http.StatusNotFound {
		t.Fatalf("a second delete: status %d", status)
	}
	if status, _ := s.change(http.MethodPost, "/admin/users", newcomer, false); status != http.StatusCreated {
		t.Fatal("a deleted name could not be given again")
	}
}

func TestDisablingAUserStopsWhatTheyPlayAtOnce(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
	panel.AddChannel("7")
	s := adminStand(t, panel)
	s.sync()
	response, err := http.Get(s.streamURL("live", id(s.rows("get_live_streams")[0]["stream_id"]), "ts"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if _, err := io.ReadFull(response.Body, make([]byte, 10_000)); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, response.Body)
		ended <- err
	}()

	disabled := map[string]any{"username": testkit.ViewerName, "password": testkit.ViewerPassword, "max_connections": 2, "disabled": true}
	if status, body := s.change(http.MethodPut, "/admin/users/"+testkit.ViewerName, disabled, false); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}

	select {
	case <-ended:
	case <-time.After(2 * time.Second):
		t.Fatal("the channel still plays for a disabled user")
	}
}

func TestThePanelNeverShowsAnAccountsPassword(t *testing.T) {
	panel := filmPanel(t, map[string]string{"10": "Up (2009)"})
	s := adminStand(t, panel)
	s.sync()

	status, _, body := s.admin("/admin/accounts.json", adminName, adminPassword)

	var listed []map[string]any
	if err := json.Unmarshal(body, &listed); status != http.StatusOK || err != nil || len(listed) != 1 {
		t.Fatalf("accounts.json: status %d, %v: %s", status, err, body)
	}
	if strings.Contains(string(body), testkit.Password) {
		t.Fatalf("the account's password left the server: %s", body)
	}
	if titles := listed[0]["titles"].(map[string]any); titles["vod"] != float64(1) {
		t.Fatalf("titles = %v", titles)
	}
	if read := listed[0]["read"].(map[string]any); read["fetched_at"] == nil {
		t.Fatalf("read = %v", read)
	}
}

// eventually waits for a condition the server reaches in the background.
func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAccountsAddedOrSwitchedOffInThePanelChangeTheCatalogWhileItRuns(t *testing.T) {
	first := filmPanel(t, map[string]string{"10": "Only First (2001)"})
	second := filmPanel(t, map[string]string{"20": "Only Second (2002)"})
	s := adminStand(t, first)
	s.sync()
	go s.manager.Run(t.Context())
	films := func() []string { return sortedKeys(numbers(s.rows("get_vod_streams"), "stream_id")) }
	before := numbers(s.rows("get_vod_streams"), "stream_id")
	added := map[string]any{"name": "second", "url": second.URL(), "username": testkit.Username, "password": testkit.Password, "tag": "S"}

	if status, body := s.change(http.MethodPost, "/admin/accounts", added, false); status != http.StatusCreated {
		t.Fatalf("status %d: %s", status, body)
	}

	eventually(t, "the new account's films", func() bool { return slices.Equal(films(), []string{"Only First (2001)", "Only Second (2002)"}) })
	if s.pool.Get("second") == nil {
		t.Fatal("the new account is not in the pool")
	}
	if after := numbers(s.rows("get_vod_streams"), "stream_id"); after["Only First (2001)"] != before["Only First (2001)"] {
		t.Fatalf("adding an account renumbered a film: %v, then %v", before, after)
	}
	status, _, _ := s.get(fmt.Sprintf("%s/movie/%s/%s/%s.mp4", s.front.URL, testkit.ViewerName, testkit.ViewerPassword, numbers(s.rows("get_vod_streams"), "stream_id")["Only Second (2002)"]))
	if status != http.StatusOK {
		t.Fatalf("a film of the new account: status %d", status)
	}

	off := map[string]any{"name": testkit.AccountName(0), "url": first.URL(), "username": testkit.Username, "disabled": true}
	if status, body := s.change(http.MethodPut, "/admin/accounts/"+testkit.AccountName(0), off, false); status != http.StatusOK {
		t.Fatalf("status %d: %s", status, body)
	}

	eventually(t, "the account switched off to leave the catalog", func() bool { return slices.Equal(films(), []string{"Only Second (2002)"}) })
	if s.pool.Get(testkit.AccountName(0)) != nil {
		t.Fatal("an account switched off is still in the pool")
	}
	if status, body := s.change(http.MethodDelete, "/admin/accounts/second", nil, false); status != http.StatusNoContent {
		t.Fatalf("delete: status %d: %s", status, body)
	}
	eventually(t, "the deleted account to leave the catalog", func() bool { return len(films()) == 0 })
}

func TestAUserLimitedToAnAccountNeverJoinsAChannelOpenOnAnother(t *testing.T) {
	newsPanel := func() *testkit.Panel {
		panel := testkit.NewPanel(t)
		panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
		panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
		panel.AddChannel("7")
		return panel
	}
	first, second := newsPanel(), newsPanel()
	cfg := testkit.Config(t, first, second)
	cfg.Users = append(cfg.Users, config.User{Username: "family", Password: "family-secret", Accounts: []string{testkit.AccountName(1)}})
	s := standFor(t, cfg)
	s.sync()
	channel := id(s.rows("get_live_streams")[0]["stream_id"])
	watch := func(address string) {
		t.Helper()
		response, err := http.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { response.Body.Close() })
		if _, err := io.ReadFull(response.Body, make([]byte, 10_000)); err != nil {
			t.Fatal(err)
		}
	}
	watch(s.streamURL("live", channel, "ts"))

	watch(fmt.Sprintf("%s/live/family/family-secret/%s.ts", s.front.URL, channel))

	if len(second.Requests("/live/provider-user/provider-secret/7.ts")) == 0 {
		t.Fatal("the limited user joined the channel open on an account they may not use")
	}
}

func TestAUserLimitedToAnAccountSeesOnlyTheEpisodesItHolds(t *testing.T) {
	content := testkit.Content(1 << 16)
	first := seriesPanel(t, "5", `{"seasons":[],"info":{},"episodes":{"1":[{"id":"100","episode_num":"1","season":1,"container_extension":"mp4"}]}}`)
	second := seriesPanel(t, "9", `{"seasons":[],"info":{},"episodes":[[{"id":"200","episode_num":1,"season":1,"container_extension":"mkv"}],[{"id":"201","episode_num":1,"season":2,"container_extension":"mkv"}]]}`)
	first.AddEpisode("100", "mp4", content)
	second.AddEpisode("200", "mkv", content)
	second.AddEpisode("201", "mkv", content)
	cfg := testkit.Config(t, first, second)
	cfg.Users = append(cfg.Users, config.User{Username: "family", Password: "family-secret", Accounts: []string{testkit.AccountName(0)}})
	s := standFor(t, cfg)
	s.sync()
	series := id(s.rows("get_series")[0]["series_id"])
	episodes := func(username, password string) map[string][]map[string]any {
		t.Helper()
		_, _, body := s.get(s.apiAs(username, password, "get_series_info", "series_id", series))
		var details struct {
			Seasons  []map[string]any            `json:"seasons"`
			Episodes map[string][]map[string]any `json:"episodes"`
		}
		if err := json.Unmarshal(body, &details); err != nil {
			t.Fatal(err)
		}
		if len(details.Seasons) != len(details.Episodes) {
			t.Fatalf("%d seasons for episodes in %d: %s", len(details.Seasons), len(details.Episodes), body)
		}
		return details.Episodes
	}
	everyone := episodes(testkit.ViewerName, testkit.ViewerPassword)

	limited := episodes("family", "family-secret")

	if len(everyone) != 2 || len(limited) != 1 || limited["1"][0]["id"] != everyone["1"][0]["id"] {
		t.Fatalf("everyone %v, limited %v", everyone, limited)
	}
	other := fmt.Sprintf("%s/series/family/family-secret/%s.mkv", s.front.URL, everyone["2"][0]["id"])
	if status, _, _ := s.get(other); status != http.StatusNotFound {
		t.Fatalf("an episode only another account holds: status %d", status)
	}
	status, _, played := s.get(fmt.Sprintf("%s/series/family/family-secret/%s.mp4", s.front.URL, limited["1"][0]["id"]))
	if status != http.StatusOK || !bytes.Equal(played, content) || len(second.Requests("/series/provider-user/provider-secret/200.mkv")) != 0 {
		t.Fatalf("the episode the account holds: status %d, %d bytes, or it came from the other account", status, len(played))
	}
}
