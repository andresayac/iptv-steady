package relay

import (
	"math"
	"time"

	"iptv-steady/internal/config"
)

// reserveGauge reads buffered bytes as seconds of video: at the film's bitrate when its length is known, otherwise at the
// pace the viewer drains the buffer. The viewer's pace alone misleads once the buffer is empty, since a viewer then
// receives only what a slow provider sends.
type reserveGauge struct {
	cfg     config.Reserve
	window  time.Duration
	bitrate float64

	started  time.Time
	queued   int64
	received int64

	pace     float64
	measured bool
}

// restart opens a new measuring window, so the gap of a reconnection never counts as a provider falling behind.
func (g *reserveGauge) restart(now time.Time, buffered int64) {
	g.started, g.queued, g.received = now, buffered, 0
}

// observe closes a window once it is long enough and reports whether the provider supplied too little with few seconds left.
func (g *reserveGauge) observe(now time.Time, received int, buffered int64) bool {
	g.received += int64(received)
	elapsed := now.Sub(g.started)
	if elapsed < g.window {
		return false
	}
	consumed := float64(max(g.received-(buffered-g.queued), 0))
	g.pace, g.measured = consumed/elapsed.Seconds(), true
	behind := float64(g.received) < g.cfg.MinSupply*consumed && g.seconds(buffered) < g.cfg.Low.Seconds()
	g.restart(now, buffered)
	return behind
}

// seconds assumes an endless reserve while the viewer is not consuming, and nothing buffered while neither the film's
// bitrate nor the viewer's pace is known.
func (g *reserveGauge) seconds(buffered int64) float64 {
	switch {
	case buffered == 0:
		return 0
	case g.measured && g.pace <= 0:
		return math.Inf(1)
	case g.bitrate > 0:
		return float64(buffered) / g.bitrate
	case !g.measured:
		return 0
	}
	return float64(buffered) / g.pace
}

const (
	// maxBitrate is above any real film, 100 Mbit/s: a higher figure means the provider's length is wrong.
	maxBitrate = 12_500_000
	// minLength rules out the placeholder lengths some panels give.
	minLength = time.Minute
)

// filmBitrate is the bytes per second of video a whole file needs, or zero when its size or length cannot be trusted.
func filmBitrate(total int64, length time.Duration) float64 {
	if total <= 0 || length < minLength {
		return 0
	}
	if rate := float64(total) / length.Seconds(); rate <= maxBitrate {
		return rate
	}
	return 0
}

func (g *reserveGauge) stallTimeout(buffered int64, normal time.Duration) time.Duration {
	switch seconds := g.seconds(buffered); {
	case seconds < g.cfg.Empty.Seconds():
		return g.cfg.EmptyStallTimeout
	case seconds >= g.cfg.Full.Seconds():
		return g.cfg.FullStallTimeout
	}
	return normal
}
