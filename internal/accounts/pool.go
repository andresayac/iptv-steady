package accounts

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/config"
	"iptv-steady/internal/xtream"
)

type Health struct {
	Status    xtream.Status
	CheckedAt time.Time
	Err       string
}

// Account tracks one provider login: open streams, health and a circuit breaker.
type Account struct {
	Name   string
	Client *xtream.Client

	configuredMax   int
	breakerFailures int32
	breakerCooldown time.Duration
	releaseLag      time.Duration
	liveReleaseLag  time.Duration

	open         atomic.Int32
	health       atomic.Pointer[Health]
	failures     atomic.Int32
	blockedUntil atomic.Int64
	busyUntil    atomic.Int64

	mu sync.Mutex
	// released holds when closed connections stop being counted by the provider, earliest first.
	released []time.Time
}

// Acquire takes one of the account's places for a connection, for a channel or for a file, and returns its release.
func (a *Account) Acquire(live bool) func() {
	lag := a.releaseLag
	if live && a.liveReleaseLag > 0 {
		lag = a.liveReleaseLag
	}
	a.open.Add(1)
	return sync.OnceFunc(func() {
		if lag > 0 {
			now := time.Now()
			free := now.Add(lag)
			a.mu.Lock()
			kept := a.counted(now)
			at, _ := slices.BinarySearchFunc(kept, free, time.Time.Compare)
			a.released = slices.Insert(kept, at, free)
			a.mu.Unlock()
		}
		a.open.Add(-1)
	})
}

func (a *Account) Open() int { return int(a.open.Load()) }

// counted drops the closed connections the provider no longer counts and returns the rest. The caller holds mu.
func (a *Account) counted(now time.Time) []time.Time {
	kept := a.released[:0]
	for _, free := range a.released {
		if now.Before(free) {
			kept = append(kept, free)
		}
	}
	a.released = kept
	return kept
}

func (a *Account) limit() int {
	if a.configuredMax > 0 {
		return a.configuredMax
	}
	if health := a.health.Load(); health != nil {
		return health.Status.Max
	}
	return 0
}

// Full reports that the account's places are taken, by open connections or by closed ones its provider still counts.
func (a *Account) Full() bool {
	limit := a.limit()
	if limit <= 0 {
		return false
	}
	a.mu.Lock()
	lingering := len(a.counted(time.Now()))
	a.mu.Unlock()
	return a.Open()+lingering >= limit
}

func (a *Account) Blocked() bool {
	return time.Now().UnixNano() < a.blockedUntil.Load()
}

// MarkBusy records that the provider refused a connection for now, and for how long to leave it alone.
func (a *Account) MarkBusy(wait time.Duration) {
	until := time.Now().Add(wait).UnixNano()
	for {
		current := a.busyUntil.Load()
		if current >= until || a.busyUntil.CompareAndSwap(current, until) {
			return
		}
	}
}

// Busy reports that the provider asked to be left alone for a moment.
func (a *Account) Busy() bool {
	return time.Now().UnixNano() < a.busyUntil.Load()
}

// readyAt is when a new connection stops being refused for a reason that passes with time: the provider asked to wait,
// or closed connections it still counts fill the places that open ones leave. Zero means now. Open connections are not
// waited for: they end when their viewers leave.
func (a *Account) readyAt(now time.Time) time.Time {
	var at time.Time
	if busy := time.Unix(0, a.busyUntil.Load()); now.Before(busy) {
		at = busy
	}
	limit, open := a.limit(), a.Open()
	if limit <= 0 || open >= limit {
		return at
	}
	a.mu.Lock()
	lingering := a.counted(now)
	if excess := open + len(lingering) - limit; excess >= 0 {
		if free := lingering[excess]; free.After(at) {
			at = free
		}
	}
	a.mu.Unlock()
	return at
}

// Wait holds a new connection back, at most for limit, while the account would only refuse it for a moment. It
// reports false when the account is still not ready, so that the caller can try anyway or elsewhere.
func (a *Account) Wait(ctx context.Context, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		now := time.Now()
		at := a.readyAt(now)
		if at.IsZero() || !at.After(now) {
			return true
		}
		if !now.Before(deadline) {
			return false
		}
		if deadline.Before(at) {
			at = deadline
		}
		timer := time.NewTimer(at.Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// Refused reports that the provider's last answer to the status check refused the login or showed it expired.
// A check that failed to get an answer proves nothing.
func (a *Account) Refused() bool {
	health := a.health.Load()
	if health == nil || health.Err != "" {
		return false
	}
	expires := health.Status.ExpiresAt
	return !health.Status.Authorized || (expires > 0 && time.Now().Unix() > expires)
}

func (a *Account) Failed() {
	if a.failures.Add(1) >= a.breakerFailures {
		a.failures.Store(0)
		a.blockedUntil.Store(time.Now().Add(a.breakerCooldown).UnixNano())
	}
}

func (a *Account) Succeeded() { a.failures.Store(0) }

func (a *Account) Health() *Health { return a.health.Load() }

func (a *Account) refresh(ctx context.Context, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status, err := a.Client.Status(ctx)
	health := &Health{Status: status, CheckedAt: time.Now().UTC()}
	previous := a.health.Load()
	if err != nil {
		health.Err = err.Error()
		if previous != nil {
			health.Status = previous.Status
		}
	} else if previous == nil || previous.Status.Active != status.Active || previous.Status.Max != status.Max {
		// What the provider counts, beside what this server holds, shows a line shared with others or slow to free places.
		slog.Info("account connections", "account", a.Name, "provider_counts", status.Active, "max", status.Max, "held_here", a.Open())
	}
	a.health.Store(health)
	return err
}

type Pool struct {
	upstream config.Upstream
	stream   *http.Client
	api      *http.Client
	accounts []*Account
	byName   map[string]*Account
}

// Stream connections are abandoned mid-body, so they are never reused or compressed.
func newTransport(cfg config.Upstream, headerTimeout time.Duration, reusable bool) *http.Transport {
	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: cfg.ConnectTimeout, KeepAlive: cfg.TCPKeepAlive}).DialContext,
		TLSHandshakeTimeout:   cfg.TLSTimeout,
		ResponseHeaderTimeout: headerTimeout,
		DisableCompression:    !reusable,
		DisableKeepAlives:     !reusable,
	}
}

func NewPool(cfg *config.Config) *Pool {
	api := &http.Client{Timeout: cfg.Upstream.CatalogTimeout, Transport: newTransport(cfg.Upstream, cfg.Upstream.CatalogHeaderTimeout, true)}
	pool := &Pool{
		upstream: cfg.Upstream,
		stream:   &http.Client{Transport: newTransport(cfg.Upstream, cfg.Upstream.HeaderTimeout, false)},
		api:      api,
		byName:   map[string]*Account{},
	}
	for _, a := range cfg.Accounts {
		credentials := xtream.Credentials{Name: a.Name, BaseURL: a.URL, Username: a.Username, Password: a.Password}
		account := &Account{
			Name:            a.Name,
			Client:          xtream.NewClient(credentials, cfg.Upstream.UserAgent, api),
			configuredMax:   a.MaxConnections,
			breakerFailures: int32(cfg.Upstream.BreakerFailures),
			breakerCooldown: cfg.Upstream.BreakerCooldown,
			releaseLag:      a.ReleaseLag,
			liveReleaseLag:  a.LiveReleaseLag,
		}
		pool.accounts = append(pool.accounts, account)
		pool.byName[a.Name] = account
	}
	return pool
}

func (p *Pool) Get(name string) *Account { return p.byName[name] }

func (p *Pool) All() []*Account { return p.accounts }

func (p *Pool) StreamClient() *http.Client { return p.stream }

func (p *Pool) APIClient() *http.Client { return p.api }

func (p *Pool) UserAgent() string { return p.upstream.UserAgent }

// BusyWait is how long a stream waits for an account that is busy for a while only.
func (p *Pool) BusyWait() time.Duration { return p.upstream.BusyWait }

// Run keeps account status fresh, waiting longer after each failure so a provider that is down or rate limiting is not pressed further.
func (p *Pool) Run(ctx context.Context) {
	var group sync.WaitGroup
	for _, account := range p.accounts {
		group.Go(func() { p.watch(ctx, account) })
	}
	group.Wait()
}

func (p *Pool) watch(ctx context.Context, account *Account) {
	wait := p.upstream.StatusInterval
	for {
		if err := account.refresh(ctx, p.upstream.StatusTimeout); err != nil {
			slog.Warn("account check failed", "error", err)
			wait = min(wait*2, p.upstream.StatusMaxBackoff)
		} else {
			wait = p.upstream.StatusInterval
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// State is what the admin panel shows of an account.
type State struct {
	Name string `json:"name"`
	// Limit is the account's places: its max_connections, or what its provider reports.
	Limit int `json:"limit"`
	// Open is the connections this server holds; Lingering, the closed ones the provider may still count.
	Open      int `json:"open"`
	Lingering int `json:"lingering"`
	// ProviderActive and ProviderMax are what the provider reported at its last status check.
	ProviderActive int       `json:"provider_active"`
	ProviderMax    int       `json:"provider_max"`
	ProviderState  string    `json:"provider_state,omitempty"`
	Authorized     bool      `json:"authorized"`
	Refused        bool      `json:"refused"`
	ExpiresAt      int64     `json:"expires_at,omitempty"`
	CheckedAt      time.Time `json:"checked_at,omitzero"`
	CheckError     string    `json:"check_error,omitempty"`
	BusyUntil      time.Time `json:"busy_until,omitzero"`
	BlockedUntil   time.Time `json:"blocked_until,omitzero"`
	Failures       int       `json:"failures"`
}

func (a *Account) State() State {
	now := time.Now()
	a.mu.Lock()
	lingering := len(a.counted(now))
	a.mu.Unlock()
	state := State{Name: a.Name, Limit: a.limit(), Open: a.Open(), Lingering: lingering, Refused: a.Refused(), Failures: int(a.failures.Load())}
	if health := a.health.Load(); health != nil {
		status := health.Status
		state.ProviderActive, state.ProviderMax, state.ProviderState = status.Active, status.Max, status.State
		state.Authorized, state.ExpiresAt = status.Authorized, status.ExpiresAt
		state.CheckedAt, state.CheckError = health.CheckedAt, health.Err
	}
	if busy := time.Unix(0, a.busyUntil.Load()); now.Before(busy) {
		state.BusyUntil = busy.UTC()
	}
	if blocked := time.Unix(0, a.blockedUntil.Load()); now.Before(blocked) {
		state.BlockedUntil = blocked.UTC()
	}
	return state
}
