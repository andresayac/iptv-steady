package probe

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
)

// richer is how much more bitrate makes another copy of the same quality worth noting.
const richer = 1.2

func writeTitle(out io.Writer, at, total int, title *catalog.Title, results []*result, window time.Duration) error {
	if _, err := fmt.Fprintf(out, "\n[%d/%d] %s\n", at, total, title.Name); err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "  account\tquality\tsize\tlength\tpicture\tbitrate\tserver\tanswer\tfirst %s\tafter\tspeed\tspeed/bitrate\t\n", window)
	for at, r := range results {
		fmt.Fprintf(table, "  %s\t%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.account, r.quality, gigabytes(r.size), runningTime(r),
			picture(r), megabits(r.bitrate()), server(r), answer(r), megabits(r.start), megabits(r.later), megabits(r.speed), ratio(r),
			note(r, at, results))
	}
	return table.Flush()
}

// note says why a copy failed, how it compares with the film it carries, and which other copies are the same file.
func note(r *result, at int, results []*result) string {
	if r.failure != "" {
		return r.failure
	}
	var notes []string
	if at == 0 {
		notes = append(notes, "first by quality and account order")
	}
	switch value := r.ratio(); {
	case r.small():
		notes = append(notes, "too small to be the film")
	case value == 0 && r.length < minLength:
		notes = append(notes, "no running time from the provider")
	case value > 0 && value < 1:
		notes = append(notes, "slower than the film")
	case value > 0 && value < smooth:
		notes = append(notes, "barely keeps up")
	}
	var same []string
	for _, other := range results {
		if other != r && sameFile(r, other) {
			same = append(same, other.account)
		}
	}
	if len(same) > 0 {
		notes = append(notes, "same file as "+strings.Join(same, ", "))
	}
	return strings.Join(notes, "; ")
}

func writeSummary(out io.Writer, probed []titleResult, pool *accounts.Pool, window time.Duration) error {
	if _, err := fmt.Fprintln(out, "\nAccounts"); err != nil {
		return err
	}
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintf(table, "  \tcopies\tfailed\ttoo small\tmedian answer\tmedian first %s\tmedian after\tmedian speed/bitrate\tplays smoothly\t\n", window)
	for _, account := range pool.All() {
		var copies, failed, small, smoothly, judged int
		var answers []time.Duration
		var ratios, starts, laters []float64
		for _, title := range probed {
			for _, r := range title.results {
				if r.account != account.Name {
					continue
				}
				copies++
				if r.failure != "" {
					failed++
					continue
				}
				answers = append(answers, r.answer)
				starts, laters = appendPositive(starts, r.start), appendPositive(laters, r.later)
				if r.small() {
					small++
					continue
				}
				if value := r.ratio(); value > 0 {
					judged++
					ratios = append(ratios, value)
					if r.smooth() {
						smoothly++
					}
				}
			}
		}
		if copies == 0 {
			continue
		}
		fmt.Fprintf(table, "  %s\t%d\t%d\t%d\t%s\t%s\t%s\t%s\t%d of %d\t\n", account.Name, copies, failed, small, medianAnswer(answers),
			megabits(median(starts)), megabits(median(laters)), medianRatio(ratios), smoothly, judged)
	}
	if err := table.Flush(); err != nil {
		return err
	}
	var same, rescued, richerCopy, unknown int
	for _, title := range probed {
		if hasSameFile(title.results) {
			same++
		}
		if len(title.results) == 0 {
			continue
		}
		first := title.results[0]
		if first.ratio() == 0 && first.failure == "" && !first.small() {
			unknown++
			continue
		}
		others := title.results[1:]
		if !first.smooth() && slices.ContainsFunc(others, (*result).smooth) {
			rescued++
		}
		if first.smooth() && slices.ContainsFunc(others, func(r *result) bool {
			return r.smooth() && r.quality == first.quality && r.bitrate() >= richer*first.bitrate()
		}) {
			richerCopy++
		}
	}
	_, err := fmt.Fprintf(out, `
Movies probed: %d
  the same file on more than one account: %d
  first copy failed or too slow, while another plays smoothly: %d
  first copy plays, and another of the same quality with %.0f%% more bitrate plays too: %d
  first copy not judged, without a running time: %d
A copy plays smoothly when it sends at least %.1f times its own bitrate, its size over its running time.
Bitrates and speeds are in Mbit/s. "first %s" and "after" split the reading, to show whether a provider speeds up.
"speed/bitrate" takes the speed after the start when it is lower: a provider that slows down after a burst stalls the film.
A copy under %.1f Mbit/s is too small to be the film. A * marks a running time taken from another account's copy.
`, len(probed), same, rescued, (richer-1)*100, richerCopy, unknown, smooth, window, tooSmall*8/1e6)
	return err
}

func appendPositive(values []float64, value float64) []float64 {
	if value > 0 {
		return append(values, value)
	}
	return values
}

func median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	slices.Sort(values)
	return values[len(values)/2]
}

func hasSameFile(results []*result) bool {
	for i, a := range results {
		for _, b := range results[i+1:] {
			if sameFile(a, b) {
				return true
			}
		}
	}
	return false
}

func medianAnswer(values []time.Duration) string {
	if len(values) == 0 {
		return "-"
	}
	slices.Sort(values)
	return fmt.Sprintf("%.2f s", values[len(values)/2].Seconds())
}

func medianRatio(values []float64) string {
	if len(values) == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1fx", median(values))
}

func gigabytes(size int64) string {
	if size <= 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f GB", float64(size)/1e9)
}

func runningTime(r *result) string {
	if r.length <= 0 {
		return "-"
	}
	minutes, mark := int(r.length.Minutes()), ""
	if r.borrowed {
		mark = "*"
	}
	if minutes < 60 {
		return fmt.Sprintf("%dm%s", minutes, mark)
	}
	return fmt.Sprintf("%dh%02dm%s", minutes/60, minutes%60, mark)
}

func picture(r *result) string {
	if r.width <= 0 || r.height <= 0 {
		return "-"
	}
	return fmt.Sprintf("%dx%d", r.width, r.height)
}

func megabits(bytesPerSecond float64) string {
	if bytesPerSecond <= 0 {
		return "-"
	}
	value := bytesPerSecond * 8 / 1e6
	if value < 1 {
		return fmt.Sprintf("%.2f", value)
	}
	return fmt.Sprintf("%.1f", value)
}

func server(r *result) string {
	if r.failure != "" || r.server == "" {
		return "-"
	}
	return r.server
}

func answer(r *result) string {
	if r.failure != "" {
		return "-"
	}
	return fmt.Sprintf("%.2f s", r.answer.Seconds())
}

func ratio(r *result) string {
	if value := r.ratio(); value > 0 && !r.small() {
		return fmt.Sprintf("%.1fx", value)
	}
	return "-"
}
