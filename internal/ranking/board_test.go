package ranking

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/xtream"
)

const gigabyte = 1_000_000_000

var settings = config.Ranking{Weight: 15, HalfLife: 7 * 24 * time.Hour, Trial: 2 * gigabyte}

// at is a fixed local time on a given day and hour.
func at(day, hour int) time.Time {
	return time.Date(2026, time.November, day, hour, 30, 0, 0, time.Local)
}

func served(account string, when time.Time, gigabytes float64) events.Event {
	return events.Event{Time: when, Kind: events.Served, Media: string(xtream.VOD), Account: account, Bytes: int64(gigabytes * gigabyte)}
}

func paused(account string, when time.Time, seconds int64) events.Event {
	return events.Event{Time: when, Kind: events.Starved, Media: string(xtream.VOD), Account: account, DowntimeMS: seconds * 1000}
}

func TestAccountWithoutRecordGetsFullPoints(t *testing.T) {
	board := New(settings)
	if got := board.Points("new", false, at(10, 3)); got != 15 {
		t.Fatalf("points = %v; a new account should be trusted", got)
	}
}

func TestPausesCostPointsAtTheirHour(t *testing.T) {
	board := New(settings)
	for day := 1; day <= 7; day++ {
		board.Record(served("night", at(day, 3), 1))
		board.Record(paused("night", at(day, 3), 60))
		board.Record(served("night", at(day, 15), 1))
	}
	now := at(8, 12)
	night, afternoon := board.pointsAt("night", false, 3, now), board.pointsAt("night", false, 15, now)
	if night >= 5 || afternoon < 3*night {
		t.Fatalf("points at 03:00 = %.1f, at 15:00 = %.1f; the bad hour should cost far more", night, afternoon)
	}
	// Bad nights still weigh a little on the account's other hours, so an account clean all day keeps the lead.
	board.Record(served("steady", at(7, 15), 7))
	if steady := board.pointsAt("steady", false, 15, now); steady <= afternoon {
		t.Fatalf("points at 15:00: steady %.1f, night %.1f", steady, afternoon)
	}
}

func TestOwnRecordReplacesTrustAfterTheTrial(t *testing.T) {
	board := New(settings)
	board.Record(served("fresh", at(1, 20), 0.1))
	board.Record(paused("fresh", at(1, 20), 10))
	early := board.Points("fresh", false, at(1, 21))
	for range 20 {
		board.Record(served("fresh", at(1, 20), 1))
		board.Record(paused("fresh", at(1, 20), 100))
	}
	late := board.Points("fresh", false, at(1, 21))
	if early < 7 || late > 2 {
		t.Fatalf("points after one pause = %.1f, after a long bad record = %.1f", early, late)
	}
}

func TestOldTroubleFades(t *testing.T) {
	board := New(settings)
	board.Record(served("recovered", at(1, 20), 2))
	board.Record(paused("recovered", at(1, 20), 300))
	soon := board.Points("recovered", false, at(2, 20))
	month := board.Points("recovered", false, at(29, 20))
	twoMonths := board.Points("recovered", false, at(1, 20).AddDate(0, 0, 56))
	if soon > 3 || month <= soon+2 || twoMonths < 12 {
		t.Fatalf("points a day later = %.1f, four weeks later = %.1f, eight weeks later = %.1f; old trouble should fade", soon, month, twoMonths)
	}
}

func TestChannelsAndFilesAreRankedApart(t *testing.T) {
	board := New(settings)
	board.Record(served("mixed", at(1, 20), 1))
	board.Record(paused("mixed", at(1, 20), 300))
	if got := board.Points("mixed", true, at(1, 20)); got != 15 {
		t.Fatalf("channel points = %v; trouble with films should not count against channels", got)
	}
}

func TestFirstWaitCountsOnlyTheAnsweringAccountsShare(t *testing.T) {
	board := New(settings)
	board.Record(served("second", at(1, 20), 1))
	board.Record(events.Event{Time: at(1, 20), Kind: events.Starved, Media: string(xtream.VOD), Account: "second", DowntimeMS: 9000, OpenMS: 500})
	if cost := board.CostPerGB("second", false, at(1, 20)); cost > 0.5 {
		t.Fatalf("cost = %.2f s/GB; the time lost on the account that failed first was charged to the one that answered", cost)
	}
}

func TestEventsWithoutAccountAreIgnored(t *testing.T) {
	board := New(settings)
	board.Record(events.Event{Time: at(1, 20), Kind: events.GaveUp, Media: string(xtream.VOD)})
	if len(board.records) != 0 {
		t.Fatal("an event that names no account was charged to one")
	}
}

func TestDisabledBoardGivesNoPoints(t *testing.T) {
	board := New(config.Ranking{})
	board.Record(served("any", at(1, 20), 1))
	if board.Points("any", false, at(1, 20)) != 0 || board.Enabled() {
		t.Fatal("ranking with no weight should do nothing")
	}
	var out bytes.Buffer
	if err := board.WriteReport(&out, []string{"any"}, at(1, 20)); err != nil || out.Len() != 0 {
		t.Fatalf("report = %q, %v; want nothing", out.String(), err)
	}
}

func TestReportShowsEveryAccountByHour(t *testing.T) {
	board := New(settings)
	board.Record(served("slow", at(1, 3), 1))
	board.Record(paused("slow", at(1, 3), 120))
	for range minSpeedSamples {
		board.Record(sent("slow", xtream.VOD, 625_000))
	}
	var out bytes.Buffer
	if err := board.WriteReport(&out, []string{"slow", "untested"}, at(1, 12)); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{"Movies and episodes", "Channels", "untested", "120.0", "22 23", "usual Mbit/s", " 5.0 "} {
		if !strings.Contains(text, want) {
			t.Fatalf("report lacks %q:\n%s", want, text)
		}
	}
}

func TestRefusalsCountOnlyWhenTheAccountIsToBlame(t *testing.T) {
	board := New(settings)
	board.Record(events.Event{Time: at(1, 20), Kind: events.Rejected, Media: string(xtream.VOD), Account: "other-file", Detail: "copy is not the same file"})
	board.Record(events.Event{Time: at(1, 20), Kind: events.Rejected, Media: string(xtream.VOD), Account: "silent", DowntimeMS: 8000})
	if board.CostPerGB("other-file", false, at(1, 20)) != 0 || board.CostPerGB("silent", false, at(1, 20)) == 0 {
		t.Fatal("only a refusal that kept the viewer waiting should count")
	}
}

func TestLosingTheStartCostsTheTimeItHeldUp(t *testing.T) {
	board := New(settings)
	board.Record(events.Event{Time: at(1, 20), Kind: events.Outrun, Media: string(xtream.VOD), Account: "late", DowntimeMS: 1500})
	// Over the 2 GB trial, 1.5 s is 0.75 s/GB on any hour, and its own hour counts it once more.
	there, elsewhere := board.CostPerGB("late", false, at(1, 20)), board.CostPerGB("late", false, at(1, 8))
	if there != 1.5 || elsewhere != 0.75 {
		t.Fatalf("cost at 20:00 = %.2f s/GB, at 08:00 = %.2f s/GB", there, elsewhere)
	}
}

func sent(account string, media xtream.Kind, speed int64) events.Event {
	return events.Event{Time: at(10, 3), Kind: events.Served, Media: string(media), Account: account, Bytes: 1, Speed: speed}
}

func TestSpeedIsTheMedianOfTheLatestFilmConnections(t *testing.T) {
	board := New(settings)
	board.Record(sent("capped", xtream.VOD, 600_000))
	board.Record(sent("capped", xtream.VOD, 625_000))
	if _, known := board.Speed("capped"); known {
		t.Fatal("two connections should not tell an account's speed")
	}
	board.Record(sent("capped", xtream.VOD, 100_000_000))
	board.Record(sent("capped", xtream.Live, 1))
	board.Record(sent("capped", xtream.VOD, 0))
	if speed, known := board.Speed("capped"); !known || speed != 625_000 {
		t.Fatalf("speed = %.0f, %v; one fast connection should not lift the usual speed, nor a channel lower it", speed, known)
	}
	for range speedSamples {
		board.Record(sent("capped", xtream.VOD, 12_000_000))
	}
	if speed, _ := board.Speed("capped"); speed != 12_000_000 {
		t.Fatalf("speed = %.0f; only the latest connections should count", speed)
	}
}

func TestSpeedIsUnknownWithRankingOff(t *testing.T) {
	board := New(config.Ranking{})
	for range minSpeedSamples {
		board.Record(sent("any", xtream.VOD, 625_000))
	}
	if _, known := board.Speed("any"); known {
		t.Fatal("a board that is off learned a speed")
	}
}
