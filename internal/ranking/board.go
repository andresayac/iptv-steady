// Package ranking learns from playback how well each account plays at each hour of the day, and turns it into points that order the copies of a title after their quality.
package ranking

import (
	"math"
	"sync"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/xtream"
)

const (
	bytesPerGB = 1e9
	// An interruption repaired in time costs the viewer nothing yet, but it is the risk of the next pause.
	interruptionCost = 1.0
	// A stream lost midway sends the viewer back to the menu.
	lostStreamCost = 60.0
	// An account that makes viewers wait this many seconds per GB earns half the points.
	halfPointsCost = 10.0
)

// Board is safe for concurrent use.
type Board struct {
	cfg config.Ranking

	mu      sync.Mutex
	records map[key]*record
}

type key struct {
	account string
	live    bool
}

// record holds what an account delivered and what it cost viewers, by hour of the day.
type record struct {
	hours [24]bucket
}

// bucket fades with age: after each half-life, what it holds counts half as much.
type bucket struct {
	gigabytes float64
	cost      float64
	at        time.Time
}

func (b *bucket) add(gigabytes, cost float64, at time.Time, halfLife time.Duration) {
	b.gigabytes, b.cost = b.faded(at, halfLife)
	b.gigabytes += gigabytes
	b.cost += cost
	if at.After(b.at) {
		b.at = at
	}
}

func (b *bucket) faded(at time.Time, halfLife time.Duration) (gigabytes, cost float64) {
	if b.at.IsZero() || !at.After(b.at) {
		return b.gigabytes, b.cost
	}
	factor := math.Exp2(-float64(at.Sub(b.at)) / float64(halfLife))
	return b.gigabytes * factor, b.cost * factor
}

func New(cfg config.Ranking) *Board {
	return &Board{cfg: cfg, records: map[key]*record{}}
}

func (b *Board) Enabled() bool { return b.cfg.Weight > 0 }

// Weight is the most points an account can add to a copy.
func (b *Board) Weight() int { return b.cfg.Weight }

// Record learns from a playback event. Events must carry their time.
func (b *Board) Record(event events.Event) {
	if !b.Enabled() || event.Account == "" {
		return
	}
	gigabytes, cost, counts := measure(event)
	if !counts {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	k := key{event.Account, event.Media == string(xtream.Live)}
	if b.records[k] == nil {
		b.records[k] = &record{}
	}
	b.records[k].hours[event.Time.Local().Hour()].add(gigabytes, cost, event.Time, b.cfg.HalfLife)
}

// measure returns the video an event delivered and the seconds of waiting it stands for.
func measure(event events.Event) (gigabytes, cost float64, counts bool) {
	switch event.Kind {
	case events.Served:
		return float64(event.Bytes) / bytesPerGB, 0, true
	case events.Starved:
		waited := event.DowntimeMS
		if event.OpenMS > 0 {
			waited = event.OpenMS
		}
		return 0, seconds(waited), true
	case events.Stalled, events.Slow, events.Dropped:
		return 0, interruptionCost, true
	case events.GaveUp:
		return 0, lostStreamCost, true
	case events.Rejected:
		// Without a time, the account was not to blame: the copy was another file, or the provider ignored a range.
		return 0, max(seconds(event.DowntimeMS), interruptionCost), event.DowntimeMS > 0
	case events.Outrun:
		return 0, seconds(event.DowntimeMS), event.DowntimeMS > 0
	}
	return 0, 0, false
}

func seconds(ms int64) float64 { return float64(ms) / 1000 }

// Load learns from recorded events, oldest first.
func (b *Board) Load(recorded []events.Event) {
	for _, event := range recorded {
		b.Record(event)
	}
}

// Points is what an account adds to the quality of its copies at a given time: the full weight while viewers never wait on it, half at halfPointsCost.
func (b *Board) Points(account string, live bool, at time.Time) float64 {
	return b.pointsAt(account, live, at.Local().Hour(), at)
}

func (b *Board) pointsAt(account string, live bool, hour int, now time.Time) float64 {
	if !b.Enabled() {
		return 0
	}
	return float64(b.cfg.Weight) / (1 + b.costPerGB(account, live, hour, now)/halfPointsCost)
}

// CostPerGB estimates the seconds viewers wait per GB on an account at the hour of a given time.
func (b *Board) CostPerGB(account string, live bool, at time.Time) float64 {
	return b.costPerGB(account, live, at.Local().Hour(), at)
}

// costPerGB counts the hour fully and the hours beside it half. Where they hold little video, the account's whole day fills in,
// and where that holds little, a clean record does: an account is trusted until it has played about the trial amount.
func (b *Board) costPerGB(account string, live bool, hour int, now time.Time) float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	r := b.records[key{account, live}]
	if r == nil {
		return 0
	}
	trial := float64(b.cfg.Trial) / bytesPerGB
	var dayGB, dayCost, nearGB, nearCost float64
	for h := range r.hours {
		gigabytes, cost := r.hours[h].faded(now, b.cfg.HalfLife)
		dayGB += gigabytes
		dayCost += cost
		weight := nearness(h, hour)
		nearGB += weight * gigabytes
		nearCost += weight * cost
	}
	day := dayCost / (dayGB + trial)
	return (nearCost + day*trial) / (nearGB + trial)
}

func nearness(h, hour int) float64 {
	switch (h - hour + 24) % 24 {
	case 0:
		return 1
	case 1, 23:
		return 0.5
	}
	return 0
}

// Summary is an account's record over the whole day, faded to a given time.
type Summary struct {
	Gigabytes float64
	Cost      float64
}

func (b *Board) Summary(account string, live bool, at time.Time) Summary {
	b.mu.Lock()
	defer b.mu.Unlock()
	var s Summary
	if r := b.records[key{account, live}]; r != nil {
		for h := range r.hours {
			gigabytes, cost := r.hours[h].faded(at, b.cfg.HalfLife)
			s.Gigabytes += gigabytes
			s.Cost += cost
		}
	}
	return s
}
