package httpapi

import (
	"encoding/json"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/testkit"
)

func newTestDetails(t *testing.T) *Details {
	t.Helper()
	cfg := testkit.Config(t)
	pool := accounts.NewPool(cfg)
	manager, err := catalog.NewManager(cfg, pool)
	if err != nil {
		t.Fatal(err)
	}
	return newDetails(cfg.Details, manager, pool)
}

func TestMovieLengthComesFromItsDetails(t *testing.T) {
	d := newTestDetails(t)
	body, _ := json.Marshal(map[string]any{"info": map[string]any{"duration": "01:30:00"}})
	d.movies.Set(cacheKey(7), body, time.Hour)
	if got := d.movieLength(&catalog.Title{ID: 7}); got != 90*time.Minute {
		t.Fatalf("length = %s", got)
	}
}

func TestEpisodesKeepTheirOwnLength(t *testing.T) {
	d := newTestDetails(t)
	title := &catalog.Title{ID: 3, Name: "A Show"}
	slots := map[[2]int]*episodeSlot{
		{1, 1}: {season: 1, number: 1, data: map[string]any{"info": map[string]any{"duration_secs": "2700"}}},
		{1, 2}: {season: 1, number: 2, data: map[string]any{"info": []any{}}},
	}
	entry, err := d.assemble(title, slots, map[string]any{}, map[int]map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	first, second := d.catalog.IDs().AssignEpisode(3, 1, 1), d.catalog.IDs().AssignEpisode(3, 1, 2)
	if entry.lengths[first] != 45*time.Minute || entry.lengths[second] != 0 {
		t.Fatalf("lengths = %v", entry.lengths)
	}
}
