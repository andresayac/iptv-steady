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

// Account tracks one provider login: open streams, health and a circuit breaker. Its settings can change while it
// works; its connections and its record stay.
type Account struct {
	Name string

	client          atomic.Pointer[xtream.Client]
	configuredMax   atomic.Int64
	breakerFailures int32
	breakerCooldown time.Duration
	releaseLag      atomic.Int64
	liveReleaseLag  atomic.Int64
	publishesLive   atomic.Bool
	// settings is what the account was last given. Only the pool, holding its lock, reads it.
	settings config.Account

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
	lag := time.Duration(a.releaseLag.Load())
	if liveLag := time.Duration(a.liveReleaseLag.Load()); live && liveLag > 0 {
		lag = liveLag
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

// Client is what talks to the provider, with the account's current address and login.
func (a *Account) Client() *xtream.Client { return a.client.Load() }

// PublishesLive tells whether the account's channels are in the catalog.
func (a *Account) PublishesLive() bool { return a.publishesLive.Load() }

func (a *Account) limit() int {
	if configured := int(a.configuredMax.Load()); configured > 0 {
		return configured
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
	checking, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	status, err := a.Client().Status(checking)
	if ctx.Err() != nil {
		// Stopped, maybe because the login changed: what this check learned is about the old one.
		return ctx.Err()
	}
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
	members  atomic.Pointer[members]

	mu sync.Mutex
	// running is the context Run was given, nil while it does not run. watching stops each account's status checks.
	running  context.Context
	watching map[string]context.CancelFunc
	checks   sync.WaitGroup
}

// members are the accounts in order of preference. They are replaced whole, never changed.
type members struct {
	list   []*Account
	byName map[string]*Account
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

// NewPool holds the configuration's accounts, but the disabled ones.
func NewPool(cfg *config.Config) *Pool {
	api := &http.Client{Timeout: cfg.Upstream.CatalogTimeout, Transport: newTransport(cfg.Upstream, cfg.Upstream.CatalogHeaderTimeout, true)}
	pool := &Pool{
		upstream: cfg.Upstream,
		stream:   &http.Client{Transport: newTransport(cfg.Upstream, cfg.Upstream.HeaderTimeout, false)},
		api:      api,
		watching: map[string]context.CancelFunc{},
	}
	pool.members.Store(&members{byName: map[string]*Account{}})
	pool.Set(cfg.Accounts)
	return pool
}

// Set makes the pool hold these accounts, in this order, leaving out the disabled ones. An account that stays keeps its
// connections and its record; one whose address or login changed is checked again at once.
func (p *Pool) Set(accounts []config.Account) {
	p.mu.Lock()
	defer p.mu.Unlock()
	before := p.members.Load()
	next := &members{byName: map[string]*Account{}}
	var relogged []*Account
	for _, settings := range accounts {
		if settings.Disabled {
			continue
		}
		account := before.byName[settings.Name]
		if account == nil {
			account = &Account{Name: settings.Name, breakerFailures: int32(p.upstream.BreakerFailures), breakerCooldown: p.upstream.BreakerCooldown}
			relogged = append(relogged, account)
		} else if account.settings.URL != settings.URL || account.settings.Username != settings.Username || account.settings.Password != settings.Password {
			// What the old login's checks and failures said is not about the new one.
			account.health.Store(nil)
			account.failures.Store(0)
			account.blockedUntil.Store(0)
			account.busyUntil.Store(0)
			relogged = append(relogged, account)
		}
		if account.settings.URL != settings.URL || account.settings.Username != settings.Username || account.settings.Password != settings.Password {
			credentials := xtream.Credentials{Name: settings.Name, BaseURL: settings.URL, Username: settings.Username, Password: settings.Password}
			account.client.Store(xtream.NewClient(credentials, p.upstream.UserAgent, p.api))
		}
		account.configuredMax.Store(int64(settings.MaxConnections))
		account.releaseLag.Store(int64(settings.ReleaseLag))
		account.liveReleaseLag.Store(int64(settings.LiveReleaseLag))
		account.publishesLive.Store(len(settings.Sections) == 0 || slices.Contains(settings.Sections, string(xtream.Live)))
		account.settings = settings
		next.list = append(next.list, account)
		next.byName[settings.Name] = account
	}
	p.members.Store(next)
	if p.running == nil {
		return
	}
	for name, stop := range p.watching {
		if next.byName[name] == nil {
			stop()
			delete(p.watching, name)
		}
	}
	for _, account := range relogged {
		p.watchLocked(account)
	}
}

func (p *Pool) Get(name string) *Account { return p.members.Load().byName[name] }

// All returns the accounts in order of preference. The list is shared: never change it.
func (p *Pool) All() []*Account { return p.members.Load().list }

func (p *Pool) StreamClient() *http.Client { return p.stream }

func (p *Pool) APIClient() *http.Client { return p.api }

func (p *Pool) UserAgent() string { return p.upstream.UserAgent }

// BusyWait is how long a stream waits for an account that is busy for a while only.
func (p *Pool) BusyWait() time.Duration { return p.upstream.BusyWait }

// Run keeps account status fresh, waiting longer after each failure so a provider that is down or rate limiting is not
// pressed further. Accounts Set adds while it runs are checked at once.
func (p *Pool) Run(ctx context.Context) {
	p.mu.Lock()
	p.running = ctx
	for _, account := range p.All() {
		p.watchLocked(account)
	}
	p.mu.Unlock()
	<-ctx.Done()
	p.mu.Lock()
	p.running = nil
	clear(p.watching)
	p.mu.Unlock()
	p.checks.Wait()
}

// watchLocked starts the account's checks, stopping those it had. The caller holds mu, and Run runs.
func (p *Pool) watchLocked(account *Account) {
	if stop := p.watching[account.Name]; stop != nil {
		stop()
	}
	ctx, stop := context.WithCancel(p.running)
	p.watching[account.Name] = stop
	p.checks.Go(func() {
		defer stop()
		p.watch(ctx, account)
	})
}

func (p *Pool) watch(ctx context.Context, account *Account) {
	wait := p.upstream.StatusInterval
	for {
		if err := account.refresh(ctx, p.upstream.StatusTimeout); err != nil && ctx.Err() == nil {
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
