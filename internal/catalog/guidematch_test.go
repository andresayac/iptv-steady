package catalog

import (
	"maps"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/xtream"
)

func TestChannelsTakeTheGuideOfTheirNameWithinTheirCountry(t *testing.T) {
	index := newGuideIndex([]GuideChannel{
		{ID: "Discovery.Kids.co", Names: []string{"DISCOVERY KIDS FHD"}},
		{ID: "Canal.1.co", Names: []string{"Canal 1"}},
		{ID: "CNN.Chile.cl", Names: []string{"CNN CHILE HD"}},
		{ID: "Canal13.cl", Names: []string{"Canal 13"}},
		{ID: "Canal13.gt", Names: []string{"GUATEMALA / CANAL 13 guatemala"}},
		{ID: "Canal7.gt", Names: []string{"Canal 7"}},
		{ID: "France.24.Espanol.fr", Names: []string{"FRANCE 24"}},
		{ID: "tcm.es", Names: []string{"TCM"}},
		{ID: "Neox", Names: []string{"Neox ES"}},
		{ID: "Canal.Mega.(Chile).sv", Names: []string{"Mega"}},
		{ID: "Discovery.Science.Latinoamerica", Names: []string{"Discovery Science"}},
		{ID: "Telemundo.PR", Names: []string{"TELEMUNDO PUERTO RICO"}},
		{ID: "WinSports.co", Names: []string{"Win Sports"}},
		{ID: "WinSportsPlus.co", Names: []string{"WIN SPORTS PLUS"}},
		{ID: "TNT.Sports.1.HD.ie", Names: []string{"TNT Sports 1 HD"}},
	})
	for _, c := range []struct {
		name, category, want string
	}{
		{"Discovery Kids HD", "", "Discovery.Kids.co"},
		{"Discovery Kids op2", "Infantiles", "Discovery.Kids.co"},
		{"Canal 1 (Costa Rica)", "", ""},
		{"CNN", "", ""},
		{"Canal 13 (Chile)", "", "Canal13.cl"},
		{"Canal 13", "Guatemala", "Canal13.gt"},
		{"Canal 7", "", ""},
		{"Canal 7", "Guatemala", "Canal7.gt"},
		{"+24", "", ""},
		{"FRANCE 24", "", "France.24.Espanol.fr"},
		{"TCM", "", ""},
		{"Spain: TCM", "", "tcm.es"},
		{"ES | TCM HD", "", "tcm.es"},
		{"Neox (ES)", "", "Neox"},
		{"Mega (Puerto Rico)", "", ""},
		{"Discovery Science", "", "Discovery.Science.Latinoamerica"},
		{"Spain: Discovery Science", "", ""},
		{"Telemundo (Puerto Rico)", "", "Telemundo.PR"},
		{"Win Sports+", "", "WinSportsPlus.co"},
		{"Win Sports", "", "WinSports.co"},
		{"TNT Sports 1 HD (CL)", "", ""},
	} {
		var categories []string
		if c.category != "" {
			categories = []string{c.category}
		}
		if got := index.match([]string{c.name}, categories); got != c.want {
			t.Errorf("%q in %q took %q, want %q", c.name, c.category, got, c.want)
		}
	}
}

func TestChannelsWithoutAGuideOfTheirOwnTakeTheOneOfTheirName(t *testing.T) {
	channel := func(id, name, category, guide string) xtream.Stream {
		stream := movie(id, name, category)
		stream.EPG = xtream.Text(guide)
		return stream
	}
	all := []Source{{Account: "a", Data: &xtream.Catalog{
		FetchedAt:  time.Now(),
		Categories: map[xtream.Kind][]xtream.Category{xtream.Live: {{ID: "1", Name: "Colombia"}}},
		Streams: map[xtream.Kind][]xtream.Stream{xtream.Live: {
			channel("10", "Discovery Kids HD", "1", ""),
			channel("11", "Win Sports", "1", "Dubai.ae"),
			channel("12", "Cali TV", "1", ""),
			channel("13", "Canal Regional", "1", "Telecaribe.co"),
			channel("14", "Nobody Knows", "1", "nobody.co"),
		}},
	}}}
	builder, _ := newTestBuilder(t, func(cfg *config.Catalog) {
		cfg.GuideIDs = []config.GuideID{{Pattern: `\bcali\s*tv`, ID: ""}}
	})
	guide := []GuideChannel{
		{ID: "Discovery.Kids.co", Names: []string{"DISCOVERY KIDS"}},
		{ID: "WinSports.co", Names: []string{"Win Sports"}},
		{ID: "CaliTV.co", Names: []string{"Cali TV"}},
		{ID: "Telecaribe.co", Names: []string{"Telecaribe"}},
	}
	if !builder.SetGuide(guide) {
		t.Fatal("a first guide changed nothing")
	}
	if builder.SetGuide([]GuideChannel{{ID: "Discovery.Kids.co", Names: []string{"DISCOVERY KIDS"}}, guide[1], guide[2], guide[3]}) {
		t.Fatal("the same guide again changed something")
	}

	section := builder.Build(all).Section(xtream.Live)

	guides := map[string]string{}
	for _, title := range section.Titles {
		guides[title.Name] = title.EPG
	}
	want := map[string]string{
		// Without a guide id, and with one the guide has no programmes for.
		"Discovery Kids HD": "Discovery.Kids.co", "Win Sports": "WinSports.co",
		// A rule says this channel has no guide; one the guide has programmes for is kept; with no name in the guide,
		// the provider's stays.
		"Cali TV": "", "Canal Regional": "Telecaribe.co", "Nobody Knows": "nobody.co",
	}
	if !maps.Equal(guides, want) {
		t.Fatalf("guide ids = %v, want %v", guides, want)
	}
	if section.Stats.GuideByName != 2 {
		t.Fatalf("channels given the guide of their name = %d, want 2", section.Stats.GuideByName)
	}
	if !builder.SetGuide(guide[1:]) {
		t.Fatal("a guide without a channel changed nothing")
	}
}
