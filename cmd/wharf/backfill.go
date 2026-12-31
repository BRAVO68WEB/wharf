package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/BRAVO68WEB/wharf/internal/analytics"
	"github.com/BRAVO68WEB/wharf/internal/config"
	"github.com/BRAVO68WEB/wharf/internal/db"
)

// runBackfill imports Wharf access logs into the pull and egress rollups.
// --file - reads stdin. --dry-run reports the same summary and writes nothing.
// Request ids already present in analytics_seen are skipped, so overlapping
// Dokploy exports can be imported more than once.
func runBackfill(args []string, stdout io.Writer) error {
	return runBackfillIO(args, stdout, os.Stdin)
}

func runBackfillIO(args []string, stdout io.Writer, stdin io.Reader) error {
	fs := flag.NewFlagSet("backfill-analytics", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	configPath := fs.String("config", "", "path to configuration file (required)")
	file := fs.String("file", "", "access log path, or - to read stdin")
	dryRun := fs.Bool("dry-run", false, "report what would be imported without writing")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: wharf backfill-analytics --config <path> --file <path|-> [--dry-run]\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *configPath == "" || *file == "" {
		fs.Usage()
		return fmt.Errorf("backfill-analytics: --config and --file are required")
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	sqlDB, err := db.OpenAndMigrate(context.Background(), cfg.Database.Path)
	if err != nil {
		return err
	}
	defer sqlDB.Close()

	var src io.ReadCloser
	if *file == "-" {
		src = io.NopCloser(stdin)
	} else {
		f, err := os.Open(*file)
		if err != nil {
			return fmt.Errorf("backfill-analytics: open log: %w", err)
		}
		src = f
	}
	defer src.Close()

	summary, err := analytics.Backfill(context.Background(), sqlDB, src, *dryRun)
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, summary.Format())
	return nil
}
