package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"iptv-steady/internal/accounts"
	"iptv-steady/internal/catalog"
	"iptv-steady/internal/config"
	"iptv-steady/internal/events"
	"iptv-steady/internal/httpapi"
	"iptv-steady/internal/probe"
	"iptv-steady/internal/ranking"
	"iptv-steady/internal/relay"
	"iptv-steady/internal/settings"
	"iptv-steady/internal/tmdb"
	"iptv-steady/internal/xtream"
)

type App struct {
	store *settings.Store
	// panel is on when the configuration has an admin login: only then are users and accounts kept in the data directory.
	panel     bool
	dataDir   string
	eventsDir string
	journal   *events.Journal
	board     *ranking.Board
	pool      *accounts.Pool
	catalog   *catalog.Manager
	engine    *relay.Engine
	server    *httpapi.Server
}

func New(cfg *config.Config) (*App, error) {
	store, err := settings.Open(cfg.DataDir, cfg)
	if err != nil {
		return nil, err
	}
	// Users and accounts are those the panel keeps. The configuration's fill the data directory the first time the panel
	// runs, and are the ones in use for as long as it never has.
	running := *cfg
	running.Users, running.Accounts = store.Users(), store.Accounts()
	cfg = &running
	eventsDir := events.Dir(cfg.DataDir)
	journal, err := events.Open(eventsDir, cfg.Events.RetentionDays)
	if err != nil {
		return nil, err
	}
	pool := accounts.NewPool(cfg)
	manager, err := catalog.NewManager(cfg, pool)
	if err != nil {
		journal.Close()
		return nil, err
	}
	board := learnedBoard(cfg, eventsDir)
	engine := relay.NewEngine(cfg.File, cfg.Live, pool, events.Tee(journal, board), rankerOf(board))
	return &App{
		store: store, panel: cfg.Admin.Username != "", dataDir: cfg.DataDir, eventsDir: eventsDir, journal: journal, board: board, pool: pool, catalog: manager, engine: engine,
		server: httpapi.New(cfg, manager, pool, engine, store),
	}, nil
}

// learnedBoard starts the ranking from the events kept on disk, so a restart forgets nothing.
func learnedBoard(cfg *config.Config, eventsDir string) *ranking.Board {
	board := ranking.New(cfg.Ranking)
	if !board.Enabled() {
		return board
	}
	recorded, err := events.Read(eventsDir, time.Now().AddDate(0, 0, -cfg.Events.RetentionDays))
	if err != nil {
		slog.Warn("ranking starts without past events", "error", err)
	}
	board.Load(recorded)
	return board
}

func rankerOf(board *ranking.Board) relay.Ranker {
	if !board.Enabled() {
		return nil
	}
	return board
}

func (a *App) Close() { a.journal.Close() }

func (a *App) Serve(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Only serving reads the key, so a command run as another user never makes a file the service cannot read.
	if err := a.engine.KeepSealKey(filepath.Join(a.dataDir, "hls.key")); err != nil {
		slog.Warn("HLS channels will need opening again after a restart", "error", err)
	}
	// Without the panel nothing could change the saved lists, so the configuration's stay the ones read.
	if unsaved := a.store.Unsaved(); a.panel && len(unsaved) > 0 {
		if err := a.store.Keep(); err != nil {
			slog.Warn("users and accounts could not be saved in the data directory: the panel cannot change them", "error", err)
		} else {
			slog.Info("users and accounts saved in the data directory: the admin panel changes them, and those in the configuration are no longer read", "files", unsaved)
		}
	}
	var background sync.WaitGroup
	background.Go(func() { a.pool.Run(ctx) })
	// The port opens at once. Until the saved catalog is read, players are asked to come back in a few seconds.
	background.Go(func() {
		if a.catalog.Restore() {
			slog.Info("catalog restored from disk")
		}
		a.catalog.Run(ctx)
	})
	err := a.server.Run(ctx)
	cancel()
	background.Wait()
	// Numbers handed out while the last requests finished.
	a.catalog.SaveIDs()
	return err
}

// Sync fetches every account once and prints the resulting catalog.
func (a *App) Sync(ctx context.Context, out io.Writer) error {
	a.catalog.Restore()
	err := a.catalog.Sync(ctx)
	if current := a.catalog.Current(); current != nil {
		writeCatalogSummary(out, current)
	}
	return err
}

func writeCatalogSummary(out io.Writer, current *catalog.Catalog) {
	table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "section\taccount\trows\ttitles\texclusive")
	for _, kind := range xtream.Kinds {
		section := current.Section(kind)
		stats := section.Stats
		fmt.Fprintf(table, "%s\t(all)\t%d\t%d\t%d multi-account, %d blocked, %d categories\n", kind, stats.RawRows, stats.Titles, stats.MultiAccount, stats.BlockedRows, len(section.Categories))
		for account, values := range stats.Accounts {
			fmt.Fprintf(table, "\t%s\t%d\t%d\t%d\n", account, values.Rows, values.Titles, values.Exclusive)
		}
	}
	table.Flush()
}

// Probe measures every account's copy of random movies from the saved catalog.
func (a *App) Probe(ctx context.Context, out io.Writer, options probe.Options) error {
	if !a.catalog.Peek() {
		return errors.New("no saved catalog: run sync first")
	}
	return probe.Run(ctx, a.pool, a.catalog.Current(), out, options)
}

// Report prints playback events from the last days, then how the accounts rank now.
func (a *App) Report(out io.Writer, days int) error {
	recorded, err := events.Read(a.eventsDir, time.Now().AddDate(0, 0, -days))
	if err != nil {
		return err
	}
	if err := events.WriteReport(out, recorded); err != nil {
		return err
	}
	names := make([]string, 0, len(a.pool.All()))
	for _, account := range a.pool.All() {
		names = append(names, account.Name)
	}
	return a.board.WriteReport(out, names, time.Now())
}

// LookUp looks random films and series of the saved catalog up on TMDB, those whose TMDB id is not known, and prints
// what each was found to be, without keeping anything: to see how many are found, and whether rightly, before the
// server looks them all up.
func (a *App) LookUp(ctx context.Context, out io.Writer, titles int, seed uint64) error {
	if !a.catalog.Peek() {
		return errors.New("no saved catalog: run sync first")
	}
	resolver := a.catalog.TMDB()
	if !resolver.Searching() {
		return errors.New("catalog.tmdb.token is not set")
	}
	wants := a.catalog.Current().Wants()
	if seed == 0 {
		seed = rand.Uint64()
	}
	random := rand.New(rand.NewPCG(seed, seed))
	random.Shuffle(len(wants), func(i, j int) { wants[i], wants[j] = wants[j], wants[i] })
	wants = wants[:min(titles, len(wants))]
	fmt.Fprintf(out, "Looking up %d titles without a TMDB id. Seed %d: run again with -seed %d for the same titles.\n", len(wants), seed, seed)
	started := time.Now()
	found := map[tmdb.Kind]int{}
	asked := map[tmdb.Kind]int{}
	for _, want := range wants {
		picked, ok, err := resolver.Resolve(ctx, want)
		if err != nil {
			return err
		}
		asked[want.Kind]++
		name := fmt.Sprintf("%s %q", want.Kind, strings.Join(want.Names, " | "))
		if want.Year > 0 {
			name += fmt.Sprintf(" (%d)", want.Year)
		}
		if !ok {
			fmt.Fprintf(out, "  none   %s\n", name)
			continue
		}
		found[want.Kind]++
		fmt.Fprintf(out, "  found  %s -> %q / %q (%d) %s\n", name, picked.Entry.Title, picked.Entry.Original, picked.Entry.Year, picked.Ref)
	}
	for _, kind := range []tmdb.Kind{tmdb.Movie, tmdb.TV} {
		if asked[kind] > 0 {
			fmt.Fprintf(out, "%s: %d of %d found (%.0f%%)\n", kind, found[kind], asked[kind], 100*float64(found[kind])/float64(asked[kind]))
		}
	}
	fmt.Fprintf(out, "%d requests in %s; %d titles wait to be looked up in all.\n", resolver.Requests(), time.Since(started).Round(time.Second), len(a.catalog.Current().Wants()))
	return nil
}
