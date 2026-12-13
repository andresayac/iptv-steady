package probe_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/probe"
	"iptv-steady/internal/testkit"
)

// filmSize over a one-minute running time needs 140 KB/s, more than a crawling panel sends.
const filmSize = 8 << 20

func moviePanel(t *testing.T, content []byte) (*testkit.Panel, string) {
	t.Helper()
	panel := testkit.NewPanel(t)
	panel.SetList("get_vod_categories", `[{"category_id":"1","category_name":"Drama"}]`)
	panel.SetList("get_vod_streams", `[{"name":"Up (2009)","stream_id":"10","category_id":"1","container_extension":"mp4"}]`)
	panel.SetList("get_vod_info", `{"info":{"duration":"00:01:00","video":{"width":1920,"height":1080}}}`)
	return panel, panel.AddMovie("10", "mp4", content)
}

func probeAll(t *testing.T, panels ...*testkit.Panel) string {
	t.Helper()
	cfg := testkit.Config(t, panels...)
	pool := accounts.NewPool(cfg)
	manager, err := catalog.NewManager(cfg, pool)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := probe.Run(context.Background(), pool, manager.Current(), &out, probe.Options{Titles: 5, Seed: 1, Reading: 300 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func row(t *testing.T, out string, account int) string {
	t.Helper()
	for line := range strings.Lines(out) {
		if strings.HasPrefix(strings.TrimSpace(line), testkit.AccountName(account)+" ") {
			return line
		}
	}
	t.Fatalf("no row for %s:\n%s", testkit.AccountName(account), out)
	return ""
}

func TestProbeComparesEveryAccountsCopy(t *testing.T) {
	film, other := testkit.Content(filmSize), bytes.Repeat([]byte{7}, filmSize-1000)
	slow, slowPath := moviePanel(t, film)
	slow.Always(slowPath, testkit.Fault{Kind: testkit.Crawl, At: 0})
	fast, fastPath := moviePanel(t, film)
	different, _ := moviePanel(t, other)

	out := probeAll(t, slow, fast, different)

	if first := row(t, out, 0); !strings.Contains(first, "slower than the film") || !strings.Contains(first, "same file as "+testkit.AccountName(1)) {
		t.Fatalf("the crawling copy should be slower than the film and the same file as the fast one:\n%s", out)
	}
	if third := row(t, out, 2); strings.Contains(third, "same file") || !strings.Contains(third, "1920x1080") {
		t.Fatalf("a different file was taken for the same one:\n%s", out)
	}
	for _, want := range []string{"Seed 1", "the same file on more than one account: 1", "first copy failed or too slow, while another plays smoothly: 1"} {
		if !strings.Contains(out, want) {
			t.Fatalf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, testkit.Username) || strings.Contains(out, testkit.Password) {
		t.Fatalf("the output shows provider credentials:\n%s", out)
	}
	if requests := len(fast.Requests(fastPath)); requests != 2 {
		t.Fatalf("the fast copy was asked %d times; want its start and its end", requests)
	}
}

func TestProbeLeavesBusyAccountsAlone(t *testing.T) {
	film := testkit.Content(filmSize)
	free, _ := moviePanel(t, film)
	busy, busyPath := moviePanel(t, film)
	busy.SetInUse(3)

	out := probeAll(t, free, busy)

	if !strings.Contains(row(t, out, 1), "skipped: 3 of 3 connections in use") || len(busy.Requests(busyPath)) != 0 {
		t.Fatalf("an account with every connection in use was probed:\n%s", out)
	}
}

func TestProbeNeedsTitlesOnTwoAccounts(t *testing.T) {
	only, _ := moviePanel(t, testkit.Content(1<<20))
	cfg := testkit.Config(t, only)
	pool := accounts.NewPool(cfg)
	manager, _ := catalog.NewManager(cfg, pool)
	if err := manager.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := probe.Run(context.Background(), pool, manager.Current(), &bytes.Buffer{}, probe.Options{Titles: 3, Seed: 1, Reading: time.Second})
	if err == nil {
		t.Fatal("probing with a single account should say there is nothing to compare")
	}
}
