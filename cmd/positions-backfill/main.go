// Command positions-backfill fills collection.positions from the telemetry already stored in
// ramus_readings.
//
//	go run ./cmd/positions-backfill                                  everything
//	go run ./cmd/positions-backfill --asset <id> --from 2026-12-01 --to 2026-12-31
//
// Safe to stop and run again. It expects a database the server has already migrated.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/positions"
)

func main() {
	asset := flag.String("asset", "", "only this asset id")
	fromArg := flag.String("from", "", "first day, YYYY-MM-DD (UTC)")
	toArg := flag.String("to", "", "last day, YYYY-MM-DD (UTC)")
	flag.Parse()

	day := func(s string) time.Time {
		if s == "" {
			return time.Time{}
		}
		t, err := time.Parse(time.DateOnly, s)
		if err != nil {
			log.Fatalf("bad date %q: want YYYY-MM-DD", s)
		}
		return t
	}
	from, to := day(*fromArg), day(*toArg)
	if !to.IsZero() {
		to = to.Add(24*time.Hour - time.Microsecond)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.New(ctx, config.Get().DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if err := positions.RebuildRange(ctx, db, *asset, from, to, func(id string, n int) {
		fmt.Printf("%s: %d points\n", id, n)
	}); err != nil {
		log.Fatalf("backfill stopped: %v", err)
	}
}
