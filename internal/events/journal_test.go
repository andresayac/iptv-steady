package events

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestJournalRoundTripAndReport(t *testing.T) {
	dir := t.TempDir()
	journal, err := Open(dir, 30)
	if err != nil {
		t.Fatal(err)
	}
	moment := time.Date(2026, 11, 8, 21, 30, 0, 0, time.Local)
	journal.Record(Event{Time: moment, Kind: Stalled, Account: "one", Player: "VLC", Title: "A Movie"})
	journal.Record(Event{Time: moment, Kind: Recovered, Account: "one", Player: "VLC", Title: "A Movie", DowntimeMS: 300})
	journal.Record(Event{Time: moment, Kind: GaveUp, Account: "two", Player: "VLC", Title: "Another"})
	journal.Close()

	recorded, err := Read(dir, moment.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 3 {
		t.Fatalf("events = %d", len(recorded))
	}
	var out bytes.Buffer
	if err := WriteReport(&out, recorded); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"interruptions: 1", "recovered: 1", "gave up: 1", "21:00", "one", "VLC"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestReportCountsPausesAndInterruptionsPerGigabyte(t *testing.T) {
	moment := time.Date(2026, 11, 8, 22, 5, 0, 0, time.Local)
	recorded := []Event{
		{Time: moment, Kind: Stalled, Account: "one"},
		{Time: moment, Kind: Stalled, Account: "one"},
		{Time: moment, Kind: Starved, Account: "one", DowntimeMS: 21_000},
		{Time: moment, Kind: Served, Account: "one", Bytes: 4_000_000_000},
		{Time: moment, Kind: Stalled, Account: "two"},
	}
	var out bytes.Buffer
	if err := WriteReport(&out, recorded); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Events: 4, interruptions: 3, recovered: 0, gave up: 0, dead links: 0, pauses: 1\n") {
		t.Fatalf("a served connection must not count as an event:\n%s", out.String())
	}
	for _, want := range []string{"1       21        4.0  0.5", "0       0         0.0  -"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestReadIgnoresOlderEvents(t *testing.T) {
	dir := t.TempDir()
	journal, err := Open(dir, 30)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	journal.Record(Event{Time: now.Add(-48 * time.Hour), Kind: Stalled})
	journal.Record(Event{Time: now, Kind: Stalled})
	journal.Close()

	recorded, err := Read(dir, now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 {
		t.Fatalf("events = %d", len(recorded))
	}
}

func TestOldFilesAreRemoved(t *testing.T) {
	dir := t.TempDir()
	journal, err := Open(dir, 1)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	journal.Record(Event{Time: now.AddDate(0, 0, -10), Kind: Stalled})
	journal.Record(Event{Time: now, Kind: Stalled})
	journal.Close()

	recorded, err := Read(dir, now.AddDate(0, 0, -30))
	if err != nil {
		t.Fatal(err)
	}
	if len(recorded) != 1 {
		t.Fatalf("events = %d", len(recorded))
	}
}

type collected []Event

func (c *collected) Record(event Event) { *c = append(*c, event) }

func TestTeeGivesEveryRecorderTheSameTime(t *testing.T) {
	var first, second collected
	Tee(&first, &second).Record(Event{Kind: Stalled})
	if len(first) != 1 || len(second) != 1 || first[0].Time.IsZero() || !first[0].Time.Equal(second[0].Time) {
		t.Fatalf("first = %+v, second = %+v", first, second)
	}
}

func TestReportShowsHowLongStartsTookByAccount(t *testing.T) {
	moment := time.Date(2026, 11, 8, 22, 5, 0, 0, time.Local)
	var recorded []Event
	for _, ms := range []int64{900, 1100, 1300, 1500, 9000} {
		recorded = append(recorded, Event{Time: moment, Kind: Started, Media: "vod", Account: "one", DowntimeMS: ms})
	}
	recorded = append(recorded, Event{Time: moment, Kind: Started, Media: "live", Account: "two", DowntimeMS: 2500})
	var out bytes.Buffer
	if err := WriteReport(&out, recorded); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Events: 0,") {
		t.Fatalf("a start is not a problem to count:\n%s", out.String())
	}
	for _, want := range []string{"Starts", "titles    one      5       1.3       9.0          9.0", "channels  two      1       2.5"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestReportShowsWhatEachUserReceived(t *testing.T) {
	moment := time.Date(2026, 11, 8, 22, 5, 0, 0, time.Local)
	recorded := []Event{
		{Time: moment, Kind: Watched, User: "ana", Media: "vod", Bytes: 1_500_000_000, DurationMS: 1_800_000},
		{Time: moment, Kind: Watched, User: "ana", Media: "vod", Bytes: 500_000_000, DurationMS: 1_800_000},
		{Time: moment, Kind: Watched, User: "luis", Media: "live", Bytes: 250_000_000, DurationMS: 7_200_000},
		{Time: moment, Kind: OverLimit, User: "luis", Media: "live"},
	}
	var out bytes.Buffer
	if err := WriteReport(&out, recorded); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out.String(), "Events: 0,") {
		t.Fatalf("viewing is not a problem to count:\n%s", out.String())
	}
	for _, want := range []string{"Viewers", "ana   vod    2         2.00         1.0    0", "luis  live   1         0.25         2.0    1"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report lacks %q:\n%s", want, out.String())
		}
	}
}
