package ranking

import (
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
)

// WriteReport prints the points each account adds to its copies at every hour of the day, as they stand at a given time,
// and the speed each account usually sends films at.
func (b *Board) WriteReport(w io.Writer, accounts []string, now time.Time) error {
	if !b.Enabled() {
		return nil
	}
	if _, err := fmt.Fprintf(w, "\nRanking: points added to the quality of each account's copies, by hour (at most %d)\n", b.cfg.Weight); err != nil {
		return err
	}
	for _, class := range []struct {
		name string
		live bool
	}{{"Movies and episodes", false}, {"Channels", true}} {
		if err := b.writeClass(w, class.name, class.live, accounts, now); err != nil {
			return err
		}
	}
	return nil
}

func (b *Board) writeClass(w io.Writer, name string, live bool, accounts []string, now time.Time) error {
	if _, err := fmt.Fprintf(w, "\n%s\n", name); err != nil {
		return err
	}
	width := 0
	for _, account := range accounts {
		width = max(width, len(account))
	}
	table := tabwriter.NewWriter(w, 0, 0, 1, ' ', tabwriter.AlignRight)
	header := []string{strings.Repeat(" ", width), "recent GB", "wait s/GB"}
	if !live {
		header = append(header, "usual Mbit/s")
	}
	for hour := range 24 {
		header = append(header, fmt.Sprintf("%02d", hour))
	}
	fmt.Fprintln(table, strings.Join(header, "\t")+"\t")
	for _, account := range accounts {
		summary := b.Summary(account, live, now)
		cost := "-"
		if summary.Gigabytes > 0 {
			cost = fmt.Sprintf("%.1f", summary.Cost/summary.Gigabytes)
		}
		row := []string{fmt.Sprintf("%-*s", width, account), fmt.Sprintf("%.1f", summary.Gigabytes), cost}
		if !live {
			speed := "-"
			if bytesPerSecond, known := b.Speed(account); known {
				speed = fmt.Sprintf("%.1f", bytesPerSecond*8/1e6)
			}
			row = append(row, speed)
		}
		for hour := range 24 {
			row = append(row, fmt.Sprintf("%.0f", b.pointsAt(account, live, hour, now)))
		}
		fmt.Fprintln(table, strings.Join(row, "\t")+"\t")
	}
	return table.Flush()
}
