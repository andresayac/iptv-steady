package guide

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/testkit"
)

func refresh(t *testing.T, s *Store) *Guide {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	g, err := s.refreshLocked(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestAnAccountWhoseGuideFailsKeepsItsChannelsInTheGuide(t *testing.T) {
	one, two := testkit.NewPanel(t), testkit.NewPanel(t)
	one.SetGuide(`<tv><programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="one.co"><title>One</title></programme></tv>`)
	two.SetGuide(`<tv><programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="two.co"><title>Two</title></programme></tv>`)
	s := NewStore(accounts.NewPool(testkit.Config(t, one, two)), time.Hour)
	refresh(t, s)

	two.SetGuide("")
	g := refresh(t, s)

	if !g.Has("one.co") || !g.Has("two.co") {
		t.Fatalf("guide lost a channel when its account failed: %s", g.Document())
	}
	if s.Current() != g {
		t.Fatal("the renewed guide is not the current one")
	}
}

func TestNoGuideAtAllIsAnError(t *testing.T) {
	s := NewStore(accounts.NewPool(testkit.Config(t, testkit.NewPanel(t))), time.Hour)

	if _, err := s.Get(context.Background()); !errors.Is(err, ErrNoGuide) {
		t.Fatalf("error = %v, want ErrNoGuide", err)
	}
}

func TestAGuideCutShortKeepsWhatCameBeforeTheCut(t *testing.T) {
	g, err := parse(strings.NewReader(`<tv><programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="one.co"><title>Whole</title></programme><programme channel="one.co"><title>Cut`))
	if err != nil {
		t.Fatal(err)
	}
	if programmes := g.programmes["one.co"]; len(programmes) != 1 || programmes[0].Title != "Whole" {
		t.Fatalf("programmes = %+v", programmes)
	}
}

func TestAnswersThatAreNoGuideAreRefused(t *testing.T) {
	for text, want := range map[string]error{
		`<html><body>EPG_FILE_MISSING</body></html>`: errNotGuide,
		`not xml at all`: errNotGuide,
		`<tv><channel id="a"><display-name>A</display-name></channel></tv>`: errNoProgrammes,
	} {
		if _, err := parse(strings.NewReader(text)); !errors.Is(err, want) {
			t.Fatalf("%q: error = %v, want %v", text, err, want)
		}
	}
}

func TestNextSkipsEndedProgrammesAndStopsAtTheLimit(t *testing.T) {
	now := time.Date(2026, 12, 14, 2, 30, 0, 0, time.UTC)
	hour := func(h int) time.Time { return time.Date(2026, 12, 14, h, 0, 0, 0, time.UTC) }
	g := &Guide{programmes: map[string][]Programme{"one.co": {
		{Title: "Ended", Start: hour(1), Stop: hour(2)}, {Title: "Now", Start: hour(2), Stop: hour(3)},
		{Title: "Next", Start: hour(3), Stop: hour(4)}, {Title: "Later", Start: hour(4), Stop: hour(5)},
	}}}

	titles := func(programmes []Programme) string {
		var out []string
		for _, p := range programmes {
			out = append(out, p.Title)
		}
		return strings.Join(out, ",")
	}
	if got := titles(g.Next("one.co", now, 2)); got != "Now,Next" {
		t.Fatalf("next 2 = %s", got)
	}
	if got := titles(g.Next("one.co", now, 0)); got != "Now,Next,Later" {
		t.Fatalf("next without a limit = %s", got)
	}
}

func TestTheGuideListsItsChannelsWithTheNamesOfTheGuideTheirProgrammesComeFrom(t *testing.T) {
	one, two := testkit.NewPanel(t), testkit.NewPanel(t)
	one.SetGuide(`<tv><channel id="one.co"><display-name>One HD</display-name><display-name> One </display-name><display-name>One HD</display-name></channel>` +
		`<channel id="idle.co"><display-name>Idle</display-name></channel>` +
		`<programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="one.co"><title>One</title></programme></tv>`)
	two.SetGuide(`<tv><channel id="two.co"><display-name>Two</display-name></channel>` +
		`<programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="two.co"><title>Two</title></programme></tv>`)
	g := refresh(t, NewStore(accounts.NewPool(testkit.Config(t, one, two)), time.Hour))

	names := map[string][]string{}
	for _, channel := range g.Channels() {
		names[channel.ID] = channel.Names
	}
	if len(names) != 2 || !slices.Equal(names["one.co"], []string{"One HD", "One"}) || !slices.Equal(names["two.co"], []string{"Two"}) {
		t.Fatalf("channels = %v, want one.co [One HD One] and two.co [Two]; a channel without programmes is left out", names)
	}
}

func TestAnAccountThatPublishesNoChannelsGivesNothingToTheGuide(t *testing.T) {
	live, films := testkit.NewPanel(t), testkit.NewPanel(t)
	live.SetGuide(`<tv><programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="one.co"><title>One</title></programme></tv>`)
	films.SetGuide(`<tv><programme start="20261214020000 +0000" stop="20261214030000 +0000" channel="two.co"><title>Two</title></programme></tv>`)
	cfg := testkit.Config(t, live, films)
	cfg.Accounts[1].Sections = []string{"vod", "series"}
	var renewed *Guide
	s := NewStore(accounts.NewPool(cfg), time.Hour)
	s.OnRenewed(func(g *Guide) { renewed = g })

	g := refresh(t, s)

	if !g.Has("one.co") || g.Has("two.co") {
		t.Fatalf("guide of an account without channels was used: %s", g.Document())
	}
	if renewed != g {
		t.Fatal("the renewed guide was not handed on")
	}
}
