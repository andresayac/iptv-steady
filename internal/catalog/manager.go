package catalog

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/config"
	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/xtream"
)

// ErrSyncRunning reports that another sync is already in progress.
var ErrSyncRunning = errors.New("a catalog sync is already running")

// idsSaveSpacing is the least time between two saves of numbers handed out between syncs. The file holds every number
// ever given, so a player opening one series after another must not rewrite it for each.
const idsSaveSpacing = 5 * time.Second

// Manager keeps the last good catalog of every account on disk, so a provider failure never empties the published catalog.
type Manager struct {
	// accounts are those in use, in order of preference. They are replaced whole, never changed.
	accounts atomic.Pointer[[]config.Account]
	pool     *accounts.Pool
	builder  *Builder
	ids      *IDs
	// tmdb keeps the TMDB titles films and series are, and looks up those no provider tells.
	tmdb     *tmdb.Resolver
	rawDir   string
	interval time.Duration
	current  atomic.Pointer[Catalog]
	syncing  sync.Mutex
	// changed wakes Run when the accounts changed; pending names those to read from their providers then.
	changed chan struct{}
	mu      sync.Mutex
	rebuild bool
	pending map[string]bool
	reads   map[string]Read
}

// Read is how an account's catalog was last read from its provider.
type Read struct {
	Reading bool `json:"reading"`
	// FetchedAt is when the provider sent the catalog in use, zero before the first.
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	// FailedAt and Error tell of the last read that failed, if it came after the last that worked.
	FailedAt time.Time `json:"failed_at,omitzero"`
	Error    string    `json:"error,omitempty"`
}

func NewManager(cfg *config.Config, pool *accounts.Pool) (*Manager, error) {
	rawDir := filepath.Join(cfg.DataDir, "catalogs")
	if err := os.MkdirAll(rawDir, 0o700); err != nil {
		return nil, err
	}
	ids, err := LoadIDs(filepath.Join(cfg.DataDir, "ids.json"))
	if err != nil {
		return nil, err
	}
	builder, err := NewBuilder(cfg.Catalog, ids)
	if err != nil {
		return nil, err
	}
	resolver := tmdb.Open(filepath.Join(cfg.DataDir, "tmdb.json.gz"), tmdb.Options{
		Token: cfg.Catalog.TMDB.Token, Language: cfg.Catalog.TMDB.Language,
		RequestsPerSecond: cfg.Catalog.TMDB.RequestsPerSecond, RetryAfter: cfg.Catalog.TMDB.RetryAfter,
	})
	builder.SetTMDB(resolver)
	m := &Manager{pool: pool, builder: builder, ids: ids, tmdb: resolver, rawDir: rawDir, interval: cfg.Sync.Interval, changed: make(chan struct{}, 1), pending: map[string]bool{}, reads: map[string]Read{}}
	m.accounts.Store(enabled(cfg.Accounts))
	return m, nil
}

func enabled(all []config.Account) *[]config.Account {
	list := slices.DeleteFunc(slices.Clone(all), func(a config.Account) bool { return a.Disabled })
	return &list
}

// Apply takes the accounts after the panel changed them. Run builds the catalog again from what is saved, so that an
// account removed or switched off leaves it at once, then reads those named in fetch from their providers.
func (m *Manager) Apply(accounts []config.Account, fetch ...string) {
	m.accounts.Store(enabled(accounts))
	m.mu.Lock()
	m.rebuild = true
	m.mu.Unlock()
	m.Refresh(fetch...)
}

// SetGuide takes the channels the guide has programmes for. When they changed, Run builds the catalog again from what is
// saved, so that channels take the guide ids of the guide channels of their names.
func (m *Manager) SetGuide(channels []GuideChannel) {
	if m.builder.SetGuide(channels) {
		m.mu.Lock()
		m.rebuild = true
		m.mu.Unlock()
		m.Refresh()
	}
}

// Refresh has Run read these accounts' catalogs from their providers now.
func (m *Manager) Refresh(names ...string) {
	m.mu.Lock()
	for _, name := range names {
		m.pending[name] = true
		read := m.reads[name]
		read.Reading = true
		m.reads[name] = read
	}
	m.mu.Unlock()
	select {
	case m.changed <- struct{}{}:
	default:
	}
}

// Forget deletes the saved catalog of an account that is gone, so that another account given its name starts afresh.
func (m *Manager) Forget(account string) {
	m.mu.Lock()
	delete(m.reads, account)
	delete(m.pending, account)
	m.mu.Unlock()
	if err := os.Remove(m.rawPath(account)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("deleting the catalog of a removed account", "account", account, "error", err)
	}
}

// Reads tells how each account's catalog was last read.
func (m *Manager) Reads() map[string]Read {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.reads)
}

func (m *Manager) noteRead(account string, change func(*Read)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	read := m.reads[account]
	change(&read)
	m.reads[account] = read
}

func (m *Manager) Current() *Catalog { return m.current.Load() }

func (m *Manager) IDs() *IDs { return m.ids }

// TMDB keeps the TMDB titles films and series are.
func (m *Manager) TMDB() *tmdb.Resolver { return m.tmdb }

// tmdbChanged builds the catalog again from what is saved, with the TMDB titles found since the last build.
func (m *Manager) tmdbChanged() {
	m.mu.Lock()
	m.rebuild = true
	m.mu.Unlock()
	m.Refresh()
}

// Find locates a title by the ID a player knows, following merges.
func (m *Manager) Find(kind xtream.Kind, id int64) *Title {
	catalog := m.Current()
	if catalog == nil {
		return nil
	}
	return catalog.Section(kind).Lookup(m.ids.Resolve(id))
}

// Restore rebuilds the catalog from disk so a restart serves immediately.
func (m *Manager) Restore() bool { return m.restore(true) }

// Peek rebuilds the catalog from disk and never writes, so a command can run beside the proxy that owns the IDs.
func (m *Manager) Peek() bool { return m.restore(false) }

func (m *Manager) restore(save bool) bool {
	all := *m.accounts.Load()
	read := make([]*xtream.Catalog, len(all))
	var reading sync.WaitGroup
	for i, account := range all {
		reading.Go(func() { read[i], _ = m.readRaw(account.Name) })
	}
	reading.Wait()
	var sources []Source
	for i, account := range all {
		if read[i] != nil {
			sources = append(sources, source(account, read[i]))
			m.noteRead(account.Name, func(r *Read) { r.FetchedAt = read[i].FetchedAt })
		}
	}
	if len(sources) == 0 {
		return false
	}
	if !save {
		m.current.Store(m.builder.Build(sources))
		return true
	}
	m.publish(sources)
	return true
}

func (m *Manager) Sync(ctx context.Context) error {
	if !m.syncing.TryLock() {
		return ErrSyncRunning
	}
	defer m.syncing.Unlock()
	all := *m.accounts.Load()
	fetched := make([]*xtream.Catalog, len(all))
	failures := make([]error, len(all))
	var group sync.WaitGroup
	for i, account := range all {
		group.Go(func() { fetched[i], failures[i] = m.fetch(ctx, account.Name) })
	}
	group.Wait()

	var sources []Source
	for i, account := range all {
		data := fetched[i]
		if failures[i] != nil {
			slog.Warn("account sync failed, keeping its last good catalog", "error", failures[i])
			var err error
			if data, err = m.readRaw(account.Name); err != nil {
				continue
			}
		}
		sources = append(sources, source(account, data))
	}
	if len(sources) > 0 {
		m.publish(sources)
	}
	return errors.Join(failures...)
}

func source(account config.Account, data *xtream.Catalog) Source {
	return Source{Account: account.Name, Data: data, Sections: account.Sections, Tag: account.Tag}
}

// fetch reads an account's catalog from its provider and saves it.
func (m *Manager) fetch(ctx context.Context, name string) (*xtream.Catalog, error) {
	account := m.pool.Get(name)
	if account == nil {
		m.noteRead(name, func(r *Read) { r.Reading = false })
		return nil, fmt.Errorf("%s: the account is not in use", name)
	}
	m.noteRead(name, func(r *Read) { r.Reading = true })
	data, err := fetchUsable(ctx, account)
	if err == nil {
		if err := m.writeRaw(name, data); err != nil {
			slog.Error("saving account catalog", "account", name, "error", err)
		}
	}
	m.noteRead(name, func(r *Read) {
		r.Reading = false
		if err != nil {
			r.FailedAt, r.Error = time.Now().UTC(), account.Client().Sanitize(err).Error()
			return
		}
		r.FetchedAt, r.FailedAt, r.Error = data.FetchedAt, time.Time{}, ""
	})
	return data, err
}

// applyChanges builds the catalog again for the accounts in use now, reads the accounts pending from their providers,
// and builds it once more with what they sent.
func (m *Manager) applyChanges(ctx context.Context) {
	m.syncing.Lock()
	defer m.syncing.Unlock()
	m.mu.Lock()
	rebuild := m.rebuild
	m.rebuild = false
	names := slices.Collect(maps.Keys(m.pending))
	clear(m.pending)
	m.mu.Unlock()
	if rebuild && !m.restore(true) && m.Current() != nil {
		// No account has a catalog: the last one is no longer true.
		m.publish(nil)
	}
	if len(names) == 0 {
		return
	}
	failures := make([]error, len(names))
	var group sync.WaitGroup
	for i, name := range names {
		group.Go(func() { _, failures[i] = m.fetch(ctx, name) })
	}
	group.Wait()
	if err := errors.Join(failures...); err != nil {
		slog.Warn("reading the catalog of a changed account failed", "error", err)
	}
	if slices.Contains(failures, nil) {
		m.restore(true)
	}
}

func fetchUsable(ctx context.Context, account *accounts.Account) (*xtream.Catalog, error) {
	data, err := account.Client().FetchCatalog(ctx)
	if err != nil {
		return nil, err
	}
	for _, kind := range xtream.Kinds {
		if len(data.Streams[kind]) > 0 {
			return data, nil
		}
	}
	return nil, fmt.Errorf("%s: the provider returned an empty catalog", account.Name)
}

func (m *Manager) publish(sources []Source) {
	built := m.builder.Build(sources)
	m.current.Store(built)
	m.SaveIDs()
	if live := built.Section(xtream.Live); live != nil && live.Stats.GuideByName > 0 {
		slog.Info("channels given the guide of their name", "channels", live.Stats.GuideByName)
	}
	if series := built.Section(xtream.Series); series != nil && series.Stats.SeasonMerges > 0 {
		slog.Info("series joined from their seasons", "joins", series.Stats.SeasonMerges)
	}
	m.tmdb.Want(built.Wants())
	films, series := built.Section(xtream.VOD), built.Section(xtream.Series)
	if films != nil && series != nil && (films.Stats.TMDBTitles+series.Stats.TMDBTitles > 0 || m.tmdb.Searching()) {
		slog.Info("titles known on TMDB", "films", films.Stats.TMDBTitles, "series", series.Stats.TMDBTitles,
			"joined", films.Stats.TMDBMerges+series.Stats.TMDBMerges, "posters", films.Stats.TMDBArtwork+series.Stats.TMDBArtwork,
			"to_look_up", m.tmdb.Pending())
	}
}

// SaveIDs writes the numbers handed out since the last save, such as those of episodes opened since the last sync.
func (m *Manager) SaveIDs() {
	if err := m.ids.Save(); err != nil {
		slog.Error("saving IDs", "error", err)
	}
}

func (m *Manager) Run(ctx context.Context) {
	if ctx.Err() != nil {
		// Stopped while the saved catalog was being read: no sync starts only to be cut short.
		return
	}
	var resolving sync.WaitGroup
	resolving.Go(func() { m.tmdb.Run(ctx, m.tmdbChanged) })
	defer resolving.Wait()
	if catalog := m.Current(); catalog == nil || time.Since(catalog.FetchedAt) > m.interval {
		m.syncAndLog(ctx)
	}
	ticker := time.NewTicker(m.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.syncAndLog(ctx)
		case <-m.changed:
			m.applyChanges(ctx)
		case <-m.ids.Handed():
			// Saved at once, so that a crash loses none of the numbers players were given.
			m.SaveIDs()
			spacing := time.NewTimer(idsSaveSpacing)
			select {
			case <-ctx.Done():
				spacing.Stop()
				return
			case <-spacing.C:
			}
		}
	}
}

func (m *Manager) syncAndLog(ctx context.Context) {
	if err := m.Sync(ctx); err != nil {
		slog.Warn("catalog sync finished with errors", "error", err)
	}
}

func (m *Manager) rawPath(account string) string {
	return filepath.Join(m.rawDir, account+".json.gz")
}

func (m *Manager) writeRaw(account string, data *xtream.Catalog) error {
	var buffer bytes.Buffer
	writer, _ := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	if err := json.NewEncoder(writer).Encode(data); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return writeAtomic(m.rawPath(account), buffer.Bytes())
}

func (m *Manager) readRaw(account string) (*xtream.Catalog, error) {
	file, err := os.Open(m.rawPath(account))
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader, err := gzip.NewReader(file)
	if err != nil {
		return nil, err
	}
	data := &xtream.Catalog{}
	if err := json.NewDecoder(reader).Decode(data); err != nil {
		return nil, err
	}
	return data, nil
}
