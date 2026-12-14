package relay

import (
	"context"
	"errors"
	"slices"
	"time"

	"iptv-steady/internal/events"
)

// attempt is one copy being opened for the start of a request.
type attempt struct {
	source Source
	began  time.Time
	cancel context.CancelFunc
	up     *upstream
	err    error
}

// race opens the candidates in order and returns the first that answers. When the newest attempt has not answered after
// file.race_after, the next copy that may race opens beside it, so a slow provider holds the viewer up that long instead of
// until it answers. The copies that lose are closed, and each slow one that started before the winner is charged the wait.
func (s *fileSession) race(ctx context.Context, candidates []Source, mustMatch bool, total int64) (*upstream, error) {
	e := s.engine
	candidates = slices.Clone(candidates)
	results := make(chan *attempt, len(candidates))
	var running []*attempt
	var latest time.Time
	launch := func(at int) {
		source := candidates[at]
		candidates = slices.Delete(candidates, at, at+1)
		opening, cancel := context.WithCancel(ctx)
		a := &attempt{source: source, began: time.Now(), cancel: cancel}
		running, latest = append(running, a), a.began
		go func() {
			a.up, a.err = e.open(opening, s.firstRequest(source))
			if a.err == nil && mustMatch && a.up.total != total {
				a.up.close()
				a.up, a.err = nil, errDifferentFile
			}
			results <- a
		}()
	}
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	var last error = errNoSources
	for {
		if len(running) == 0 {
			if len(candidates) == 0 {
				return nil, last
			}
			launch(0)
		}
		var due <-chan time.Time
		next, canRace := s.nextRacer(candidates, running, mustMatch)
		if canRace {
			timer.Reset(time.Until(latest.Add(e.file.RaceAfter)))
			due = timer.C
		}
		select {
		case <-ctx.Done():
			abandon(running, results)
			return nil, ctx.Err()
		case <-due:
			launch(next)
		case done := <-results:
			timer.Stop()
			running = slices.DeleteFunc(running, func(a *attempt) bool { return a == done })
			if done.err == nil {
				s.answered = done.began
				s.chargeOutrun(running, done)
				abandon(running, results)
				return done.up, nil
			}
			done.cancel()
			if ctx.Err() != nil || errors.Is(done.err, errUnsatisfiable) {
				abandon(running, results)
				return nil, done.err
			}
			// A copy that only asked to wait is the one worth waiting for, whatever failed after it.
			if !errors.Is(last, errBusy) || errors.Is(done.err, errBusy) {
				last = done.err
			}
			s.noteOpenFailure(done.source, done.err, time.Since(done.began))
		}
	}
}

// nextRacer finds the first candidate that may open beside the running attempts: on an account with none running and room
// for one more connection, and of a quality its account's record could have put first. A viewer reading on in a file
// already playing waits for that file, so nothing races then.
func (s *fileSession) nextRacer(candidates []Source, running []*attempt, mustMatch bool) (int, bool) {
	e := s.engine
	if e.file.RaceAfter <= 0 || mustMatch || len(running) == 0 {
		return 0, false
	}
	best := running[0].source.Quality
	for _, a := range running {
		best = max(best, a.source.Quality)
	}
	for at, source := range candidates {
		taken := slices.ContainsFunc(running, func(a *attempt) bool { return a.source.Account == source.Account })
		if !taken && source.Quality+e.qualityMargin() >= best && e.available(s.media.Kind, source) {
			return at, true
		}
	}
	return 0, false
}

// chargeOutrun records the copies that started before the winner and had not answered: each held the start up for race_after.
func (s *fileSession) chargeOutrun(running []*attempt, winner *attempt) {
	for _, a := range running {
		if a.began.Before(winner.began) {
			s.record(events.Event{Kind: events.Outrun, Account: a.source.Account, DowntimeMS: s.engine.file.RaceAfter.Milliseconds(), Detail: "another copy answered first, on " + winner.source.Account})
		}
	}
}

// abandon stops the attempts still running and closes any that answers anyway, releasing its account's connection.
func abandon(running []*attempt, results <-chan *attempt) {
	for _, a := range running {
		a.cancel()
	}
	if len(running) == 0 {
		return
	}
	go func() {
		for range len(running) {
			if a := <-results; a.up != nil {
				a.up.close()
			}
		}
	}()
}
