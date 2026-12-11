// Command voyage-backfill builds port calls and voyages from the tracks already stored in
// collection.positions (run positions-backfill first).
//
//	go run ./cmd/voyage-backfill                                 everything
//	go run ./cmd/voyage-backfill --asset <id> --from 2026-12-01
//
// It always runs up to the present: a voyage is only known once the next port call is. Safe to stop
// and run again. It expects a database the server has already migrated.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/voyage"
)

func main() {
	asset := flag.String("asset", "", "only this asset id")
	fromArg := flag.String("from", "", "first day, YYYY-MM-DD (UTC)")
	flag.Parse()

	var from time.Time
	if *fromArg != "" {
		var err error
		if from, err = time.Parse(time.DateOnly, *fromArg); err != nil {
			log.Fatalf("bad date %q: want YYYY-MM-DD", *fromArg)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.New(ctx, config.Get().DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	assets := []string{*asset}
	if *asset == "" {
		if assets, err = voyage.Assets(ctx, db); err != nil {
			log.Fatal(err)
		}
	}
	var failed error
	for _, id := range assets {
		r, err := voyage.RebuildAsset(ctx, db, id, from)
		if err != nil { // one bad vessel must not hold up the fleet
			log.Printf("%s: %v", id, err)
			failed = errors.Join(failed, err)
			if ctx.Err() != nil {
				break
			}
			continue
		}
		fmt.Printf("%s: %d port calls, %d voyages\n", id, r.Calls, r.Voyages)
	}
	if failed != nil {
		log.Fatal("backfill incomplete, see the errors above")
	}
}
