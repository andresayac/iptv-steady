package relay

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/ttlcache"
	"iptv-steady/internal/xtream"
)

// Source is one account's copy of a title. Quality is its score from the catalog's copy traits.
type Source struct {
	Account   string
	ID        string
	Extension string
	Quality   int
}

type Media struct {
	Kind    xtream.Kind
	TitleID int64
	Title   string
	Sources []Source
	// Length is the running time the provider gives, zero when unknown.
	Length time.Duration
}

type Viewer struct {
	User   string
	Player string
	// Parts is the address under which the viewer asks for what a relayed HLS playlist lists: a sealed name follows it.
	Parts string
}

type Recorder interface {
	Record(events.Event)
}

// Ranker gives the points an account adds to the quality of its copies, from how it has played lately at this hour.
type Ranker interface {
	Points(account string, live bool, at time.Time) float64
	// Weight is the most points an account can add.
	Weight() int
	// Speed is the account's usual speed for films in bytes per second, unknown until it has played a few.
	Speed(account string) (float64, bool)
}

type binding struct {
	source Source
	total  int64
}

type Engine struct {
	file     config.File
	live     config.Live
	pool     *accounts.Pool
	recorder Recorder
	ranker   Ranker
	bindings *ttlcache.Cache[binding]
	dead     *ttlcache.Cache[struct{}]
	sizes    *ttlcache.Cache[int64]
	// measuring holds the films whose copies are being measured, so that one is measured once at a time.
	measuring sync.Map
	// channels holds the channels being relayed, each shared by everyone watching it.
	channels channels
	watching watching
	// sealer hides the provider addresses that relayed HLS playlists list.
	sealer sealer
	// kept holds the movie sessions waiting for their player's next request.
	kept keptFiles
}

// NewEngine takes a nil ranker to keep the catalog's order: quality first, then accounts as configured.
func NewEngine(file config.File, live config.Live, pool *accounts.Pool, recorder Recorder, ranker Ranker) *Engine {
	return &Engine{
		file:     file,
		live:     live,
		pool:     pool,
		recorder: recorder,
		ranker:   ranker,
		bindings: ttlcache.New[binding](file.CacheEntries),
		dead:     ttlcache.New[struct{}](file.CacheEntries),
		sizes:    ttlcache.New[int64](file.CacheEntries),
		sealer:   newSealer(randomSealKey()),
	}
}

func sourceKey(kind xtream.Kind, source Source) string {
	return fmt.Sprintf("%s|%s|%s", kind, source.Account, source.ID)
}

func (e *Engine) markDead(kind xtream.Kind, source Source) {
	e.dead.Set(sourceKey(kind, source), struct{}{}, e.file.DeadLinkTTL)
}

func (e *Engine) isDead(kind xtream.Kind, source Source) bool {
	_, dead := e.dead.Get(sourceKey(kind, source))
	return dead
}

func (e *Engine) rememberSize(kind xtream.Kind, source Source, total int64) {
	if total >= 0 {
		e.sizes.Set(sourceKey(kind, source), total, e.file.StickyTTL)
	}
}

// holdsOtherFile saves asking a provider again for a copy already seen with a different size.
func (e *Engine) holdsOtherFile(kind xtream.Kind, source Source, total int64) bool {
	known, found := e.sizes.Get(sourceKey(kind, source))
	return found && total >= 0 && known != total
}

// ordered puts healthy accounts first, then full or busy ones, then failing or refused ones, and known dead links last.
// Within each group the best copy leads.
func (e *Engine) ordered(media Media, preferred *Source) []Source {
	var ready, busy, blocked, dead []Source
	for _, source := range media.Sources {
		account := e.pool.Get(source.Account)
		if account == nil {
			continue
		}
		switch {
		case e.isDead(media.Kind, source):
			dead = append(dead, source)
		case account.Blocked() || account.Refused():
			blocked = append(blocked, source)
		case account.Full() || account.Busy():
			busy = append(busy, source)
		default:
			ready = append(ready, source)
		}
	}
	order := slices.Concat(e.ranked(media, ready), e.ranked(media, busy), e.ranked(media, blocked), dead)
	if preferred != nil {
		if at := slices.Index(order, *preferred); at > 0 {
			order = slices.Insert(slices.Delete(order, at, at+1), 0, *preferred)
		}
	}
	return order
}

// ranked orders copies by their quality plus the points their account has earned, keeping the catalog's order on ties.
// The points are bounded, so an account that plays better can overturn a small difference in quality but never a large one such as a CAM copy.
// Copies of a film that share a quality are then ordered by what they carry: see richestCarried.
func (e *Engine) ranked(media Media, sources []Source) []Source {
	if e.ranker == nil || len(sources) < 2 {
		return sources
	}
	now, live := time.Now(), media.Kind == xtream.Live
	value := map[Source]float64{}
	for _, source := range sources {
		value[source] = float64(source.Quality) + e.ranker.Points(source.Account, live, now)
	}
	slices.SortStableFunc(sources, func(a, b Source) int { return cmp.Compare(value[b], value[a]) })
	if !live {
		classes := map[int][]int{}
		for at, source := range sources {
			classes[source.Quality] = append(classes[source.Quality], at)
		}
		for _, places := range classes {
			if len(places) > 1 {
				e.richestCarried(media, sources, places)
			}
		}
	}
	return sources
}

const (
	// carryMargin is how much faster than a copy's bitrate its account must usually send for it to play smoothly: the
	// bitrate is an average, and a film's busy scenes need more.
	carryMargin = 1.5
	// asRich is the share of the richest bitrate that counts as just as rich, leaving small gaps to the accounts' record.
	asRich = 0.8
)

// richestCarried reorders the copies at the given places, which share a quality. First come those about as rich as the
// richest copy its account can carry, in their order; then the other copies their accounts can carry, richest first;
// last, the copies their accounts usually send slower than they need. A copy's bitrate is its size over the film's
// running time; while any is unknown, copies keep their order, except those known to be too much for their account.
func (e *Engine) richestCarried(media Media, sources []Source, places []int) {
	type measure struct {
		bitrate float64
		carried bool
	}
	members := make([]Source, len(places))
	measures := map[Source]measure{}
	known, richest := true, 0.0
	for at, place := range places {
		source := sources[place]
		members[at] = source
		m := measure{carried: true}
		if total, found := e.sizes.Get(sourceKey(media.Kind, source)); found {
			m.bitrate = filmBitrate(total, media.Length)
		}
		if speed, found := e.ranker.Speed(source.Account); found && m.bitrate > 0 {
			m.carried = speed >= carryMargin*m.bitrate
		}
		if m.bitrate == 0 {
			known = false
		}
		if m.carried {
			richest = max(richest, m.bitrate)
		}
		measures[source] = m
	}
	tier := func(source Source) int {
		switch m := measures[source]; {
		case !m.carried:
			return 2
		case !known || m.bitrate >= asRich*richest:
			return 0
		}
		return 1
	}
	slices.SortStableFunc(members, func(a, b Source) int {
		if order := cmp.Compare(tier(a), tier(b)); order != 0 || tier(a) != 1 {
			return order
		}
		return cmp.Compare(measures[b].bitrate, measures[a].bitrate)
	})
	for at, place := range places {
		sources[place] = members[at]
	}
}

// Measure learns the size of each copy of a film that could play first, so that its next playback can compare them
// before choosing. It asks each for its first byte only, one at a time, on accounts with a connection to spare, and
// remembers the dead links it finds. With ranking off, nothing compares them, so it does nothing.
func (e *Engine) Measure(ctx context.Context, media Media) {
	if e.ranker == nil || media.Kind == xtream.Live || len(media.Sources) < 2 {
		return
	}
	key := fmt.Sprintf("%s|%d", media.Kind, media.TitleID)
	if _, busy := e.measuring.LoadOrStore(key, true); busy {
		return
	}
	defer e.measuring.Delete(key)
	best := slices.MaxFunc(media.Sources, func(a, b Source) int { return cmp.Compare(a.Quality, b.Quality) }).Quality
	for _, source := range media.Sources {
		if ctx.Err() != nil {
			return
		}
		if _, found := e.sizes.Get(sourceKey(media.Kind, source)); found || source.Quality+e.qualityMargin() < best || !e.available(media.Kind, source) {
			continue
		}
		up, err := e.open(ctx, openRequest{
			kind: media.Kind, source: source, extension: source.Extension, rangeHeader: "bytes=0-0",
			timeout: e.file.OpenTimeout, bufferSize: sniffBytes,
		})
		if err == nil {
			up.close()
		} else if errors.Is(err, errDeadLink) {
			e.markDead(media.Kind, source)
		}
	}
}

// qualityMargin is how much lower in quality a copy can be and still be put first by its account's record.
func (e *Engine) qualityMargin() int {
	if e.ranker == nil {
		return 0
	}
	return e.ranker.Weight()
}

// available reports whether a copy can be opened now without waiting for its account.
func (e *Engine) available(kind xtream.Kind, source Source) bool {
	account := e.pool.Get(source.Account)
	return account != nil && !account.Blocked() && !account.Refused() && !account.Full() && !account.Busy() && !e.isDead(kind, source)
}

func (e *Engine) streamURL(kind xtream.Kind, source Source, extension string) string {
	return e.pool.Get(source.Account).Client.StreamURL(kind, source.ID, extension)
}

func sleep(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func delayFor(delays []time.Duration, attempt int) time.Duration {
	return delays[min(attempt, len(delays)-1)]
}

// playback carries what every event of a stream has in common.
type playback struct {
	engine *Engine
	viewer Viewer
	media  Media
}

// TurnAway records a device refused before anything played, because its user already played on as many devices as
// allowed.
func (e *Engine) TurnAway(viewer Viewer, media Media, detail string) {
	p := playback{engine: e, viewer: viewer, media: media}
	p.record(events.Event{Kind: events.OverLimit, Detail: detail})
}

func (p *playback) record(event events.Event) {
	event.User, event.Player = p.viewer.User, p.viewer.Player
	event.Media, event.TitleID, event.Title = string(p.media.Kind), p.media.TitleID, p.media.Title
	p.engine.recorder.Record(event)
}

func (p *playback) recordServed(account string, bytes, speed int64) {
	if bytes > 0 {
		p.record(events.Event{Kind: events.Served, Account: account, Bytes: bytes, Speed: speed})
	}
}
