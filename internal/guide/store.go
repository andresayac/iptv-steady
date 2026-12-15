package guide

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/accounts"
)

// ErrNoGuide means no account holds a guide with programmes.
var ErrNoGuide = errors.New("no account holds a guide")

// Store keeps the joined guide and each account's last good guide, so an account failing for a while keeps its
// channels in the guide.
type Store struct {
	pool    *accounts.Pool
	every   time.Duration
	mu      sync.Mutex
	last    map[string]*parsed
	current atomic.Pointer[Guide]
	renew   chan struct{}
	// renewed is told of each guide built, when set.
	renewed func(*Guide)
}

// NewStore keeps the guide of the pool's accounts, renewed every so often.
func NewStore(pool *accounts.Pool, every time.Duration) *Store {
	return &Store{pool: pool, every: every, last: map[string]*parsed{}, renew: make(chan struct{}, 1)}
}

// Renew asks Run to read the guides again now, as when accounts changed.
func (s *Store) Renew() {
	select {
	case s.renew <- struct{}{}:
	default:
	}
}

// OnRenewed has f told of each guide built from now on. It is set before Run starts.
func (s *Store) OnRenewed(f func(*Guide)) { s.renewed = f }

// Current returns the joined guide without waiting, or nil before the first one is ready.
func (s *Store) Current() *Guide { return s.current.Load() }

// Get returns the joined guide, building it first when there is none yet.
func (s *Store) Get(ctx context.Context) (*Guide, error) {
	if g := s.current.Load(); g != nil {
		return g, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if g := s.current.Load(); g != nil {
		return g, nil
	}
	return s.refreshLocked(ctx)
}

// Run builds the guide at once and renews it until ctx ends.
func (s *Store) Run(ctx context.Context) {
	for {
		s.mu.Lock()
		if _, err := s.refreshLocked(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("guide unavailable", "error", err)
		}
		s.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(s.every):
		case <-s.renew:
		}
	}
}

func (s *Store) refreshLocked(ctx context.Context) (*Guide, error) {
	// An account whose channels are not published has no guide to give them.
	all := slices.DeleteFunc(slices.Clone(s.pool.All()), func(a *accounts.Account) bool { return !a.PublishesLive() })
	fetched := make([]*parsed, len(all))
	var group sync.WaitGroup
	for i, account := range all {
		group.Go(func() {
			guide, err := fetch(ctx, s.pool, account)
			if err != nil {
				slog.Warn("guide skipped", "account", account.Name, "error", account.Client().Sanitize(err))
				return
			}
			fetched[i] = guide
		})
	}
	group.Wait()
	var guides []*parsed
	kept := make(map[string]*parsed, len(all))
	for i, account := range all {
		if fetched[i] != nil {
			kept[account.Name] = fetched[i]
		} else if last := s.last[account.Name]; last != nil {
			kept[account.Name] = last
		}
		if guide := kept[account.Name]; guide != nil {
			guides = append(guides, guide)
		}
	}
	// The guides of accounts no longer in use go.
	s.last = kept
	if len(guides) == 0 {
		return nil, ErrNoGuide
	}
	g := combine(guides)
	s.current.Store(g)
	if s.renewed != nil {
		s.renewed(g)
	}
	return g, nil
}

func fetch(ctx context.Context, pool *accounts.Pool, account *accounts.Account) (*parsed, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, account.Client().GuideURL(), nil)
	if err != nil {
		return nil, err
	}
	request.Header.Set("User-Agent", pool.UserAgent())
	response, err := pool.APIClient().Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("guide: HTTP %d", response.StatusCode)
	}
	guide, err := parse(response.Body)
	if err != nil {
		return nil, fmt.Errorf("%w (%s)", err, response.Header.Get("Content-Type"))
	}
	return guide, nil
}
