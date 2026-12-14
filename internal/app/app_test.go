package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/settings"
	"iptv-steady/internal/testkit"
)

func TestServeStopsWhenThePortIsTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Server.Listen = taken.Addr().String()
	instance, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer instance.Close()

	finished := make(chan error, 1)
	go func() { finished <- instance.Serve(context.Background()) }()

	select {
	case err := <-finished:
		if err == nil {
			t.Fatal("serving without a listener must be an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the process kept running without a listener")
	}
}

func TestAViewerOfAnHLSChannelCarriesOnThroughARestart(t *testing.T) {
	panel := testkit.NewPanel(t)
	panel.SetList("get_live_categories", `[{"category_id":"1","category_name":"News"}]`)
	panel.SetList("get_live_streams", `[{"name":"News One","stream_id":"7","category_id":"1"}]`)
	offered := panel.AddHLSChannel("7")
	cfg := testkit.Config(t, panel)
	cfg.Server.Listen = freeAddress(t)
	base := "http://" + cfg.Server.Listen
	login := fmt.Sprintf("%s/%s", testkit.ViewerName, testkit.ViewerPassword)

	stop := serve(t, cfg)
	var channels []struct {
		StreamID json.RawMessage `json:"stream_id"`
	}
	waitFor(t, "the channel list", func() bool {
		status, body := fetch(t, fmt.Sprintf("%s/player_api.php?username=%s&password=%s&action=get_live_streams", base, testkit.ViewerName, testkit.ViewerPassword))
		return status == http.StatusOK && json.Unmarshal(body, &channels) == nil && len(channels) == 1
	})
	channel := strings.Trim(string(channels[0].StreamID), `"`)
	_, master := fetch(t, fmt.Sprintf("%s/live/%s/%s.m3u8", base, login, channel))
	_, media := fetch(t, lastAddress(master))
	segment := lastAddress(media)
	stop()

	stop = serve(t, cfg)
	defer stop()
	waitFor(t, "the restarted proxy", func() bool {
		status, _ := fetch(t, base+"/healthz")
		return status == http.StatusOK
	})
	if status, body := fetch(t, segment); status != http.StatusOK || !bytes.Equal(body, offered.Segments[1]) {
		t.Fatalf("after a restart the segment answered %d with %d bytes", status, len(body))
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	return listener.Addr().String()
}

// serve runs the proxy until the returned function stops it.
func serve(t *testing.T, cfg *config.Config) func() {
	t.Helper()
	instance, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- instance.Serve(ctx) }()
	return func() {
		cancel()
		if err := <-finished; err != nil {
			t.Error(err)
		}
		instance.Close()
	}
}

func waitFor(t *testing.T, what string, ready func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if ready() {
			return
		}
	}
	t.Fatalf("waited too long for %s", what)
}

func fetch(t *testing.T, address string) (int, []byte) {
	t.Helper()
	response, err := http.Get(address)
	if err != nil {
		return 0, nil
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, body
}

// lastAddress is the last address a playlist lists.
func lastAddress(playlist []byte) string {
	address := ""
	for line := range strings.Lines(string(playlist)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			address = line
		}
	}
	return address
}

func TestTheFirstStartKeepsUsersAndAccountsInTheDataDirectory(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Server.Listen = freeAddress(t)
	base := "http://" + cfg.Server.Listen
	cfg.Catalog.ChannelTags = map[string]string{testkit.AccountName(0): "P"}
	cfg.Admin = config.Admin{Username: "admin", Password: "a-long-admin-password"}

	stop := serve(t, cfg)
	waitFor(t, "the proxy", func() bool {
		status, _ := fetch(t, base+"/healthz")
		return status == http.StatusOK
	})
	stop()

	for _, file := range []string{settings.UsersFile, settings.AccountsFile} {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, file)); err != nil {
			t.Fatalf("%s was not saved: %v", file, err)
		}
	}
	saved, err := settings.Open(cfg.DataDir, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if users, accounts := saved.Users(), saved.Accounts(); len(users) != 1 || users[0].Username != testkit.ViewerName || len(accounts) != 1 || accounts[0].Tag != "P" {
		t.Fatalf("users %+v, accounts %+v", users, accounts)
	}
	changed := *cfg
	changed.Users = []config.User{{Username: "from-config", Password: "ignored"}}
	stop = serve(t, &changed)
	defer stop()
	waitFor(t, "the restarted proxy", func() bool {
		status, _ := fetch(t, base+"/healthz")
		return status == http.StatusOK
	})
	login := func(username, password string) string {
		_, body := fetch(t, fmt.Sprintf("%s/player_api.php?username=%s&password=%s", base, username, password))
		return string(body)
	}
	if strings.Contains(login("from-config", "ignored"), `"auth":1`) || !strings.Contains(login(testkit.ViewerName, testkit.ViewerPassword), `"auth":1`) {
		t.Fatal("after the first start, logins should come from the data directory, not the configuration")
	}
}

func TestWithoutThePanelUsersComeFromTheConfigurationAtEveryStart(t *testing.T) {
	cfg := testkit.Config(t, testkit.NewPanel(t))
	cfg.Server.Listen = freeAddress(t)
	base := "http://" + cfg.Server.Listen
	login := func(username, password string) string {
		_, body := fetch(t, fmt.Sprintf("%s/player_api.php?username=%s&password=%s", base, username, password))
		return string(body)
	}
	started := func() {
		waitFor(t, "the proxy", func() bool {
			status, _ := fetch(t, base+"/healthz")
			return status == http.StatusOK
		})
	}

	stop := serve(t, cfg)
	started()
	stop()
	for _, file := range []string{settings.UsersFile, settings.AccountsFile} {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, file)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s was saved with no panel to change it: %v", file, err)
		}
	}
	changed := *cfg
	changed.Users = []config.User{{Username: "added-later", Password: "in-the-config"}}
	stop = serve(t, &changed)
	defer stop()
	started()
	if !strings.Contains(login("added-later", "in-the-config"), `"auth":1`) {
		t.Fatal("without the panel, a user added to the configuration should log in after a restart")
	}
}
