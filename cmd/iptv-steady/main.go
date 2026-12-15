package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"iptv-steady/internal/app"
	"iptv-steady/internal/config"
	"iptv-steady/internal/probe"
)

const usage = `iptv-steady serves several Xtream accounts as one stable service.

Usage: iptv-steady [-config config.yaml] [-days 7] [-titles 10 -reading 20s -seed N] <command>

  serve    Start the proxy (default)
  sync     Download every catalog once and print a summary
  report   Summarize playback interruptions and recoveries
  probe    Open every account's copy of random movies, one at a time, and compare them
  tmdb     Look random films and series up on TMDB, without keeping anything, and show what each was found to be
`

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", "config.yaml", "configuration file")
	days := flag.Int("days", 7, "days covered by the report")
	titles := flag.Int("titles", 10, "movies the probe opens, or titles the tmdb command looks up")
	reading := flag.Duration("reading", 20*time.Second, "how long the probe reads each copy")
	seed := flag.Uint64("seed", 0, "picks the probe's movies; 0 picks new ones")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	instance, err := app.New(cfg)
	if err != nil {
		return err
	}
	defer instance.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	command := "serve"
	if flag.NArg() > 0 {
		command = flag.Arg(0)
	}
	switch command {
	case "serve":
		return instance.Serve(ctx)
	case "sync":
		return instance.Sync(ctx, os.Stdout)
	case "report":
		return instance.Report(os.Stdout, *days)
	case "probe":
		return instance.Probe(ctx, os.Stdout, probe.Options{Titles: *titles, Seed: *seed, Reading: *reading})
	case "tmdb":
		return instance.LookUp(ctx, os.Stdout, *titles, *seed)
	}
	flag.Usage()
	return errors.New("unknown command: " + command)
}
