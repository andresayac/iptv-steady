package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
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
