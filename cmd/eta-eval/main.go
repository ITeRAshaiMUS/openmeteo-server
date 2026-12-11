// Command eta-eval backtests the learned ETA (internal/etalearn) against today's baseline on the
// voyages already built (run voyage-backfill first). Leave one voyage out: each voyage is predicted
// with speeds learned from all the others, at points at least -every apart, and compared with its
// real time to go (arrival at the destination zone). The port wait is scored on its own, each port
// call against the other calls.
//
//	go run ./cmd/eta-eval                                  every voyage
//	go run ./cmd/eta-eval --asset <id> --route <from>><to> --every 30m
//	go run ./cmd/eta-eval --json > eval.json
//
// It only reads. It expects a database the server has already migrated.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/etalearn"
)

func main() {
	asset := flag.String("asset", "", "only voyages of this asset id")
	route := flag.String("route", "", `only voyages of this route, "<from key>><to key>"`)
	every := flag.Duration("every", time.Hour, "minimum time between scored points of a voyage")
	asJSON := flag.Bool("json", false, "print JSON instead of tables")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := pgxpool.New(ctx, config.Get().DatabaseURL)
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	voyages, err := etalearn.LoadTraining(ctx, db)
	if err != nil {
		log.Fatal(err)
	}
	samples, err := etalearn.LoadWaitSamples(ctx, db)
	if err != nil {
		log.Fatal(err)
	}

	out := struct {
		Options  Options    `json:"options"`
		Training int        `json:"training_voyages"`
		Arrival  Report     `json:"arrival"`
		Wait     WaitReport `json:"wait"`
	}{Options{*asset, *route, *every}, len(voyages),
		Evaluate(voyages, Options{*asset, *route, *every}), EvaluateWaits(samples, *asset)}

	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			log.Fatal(err)
		}
		return
	}
	fmt.Printf("%d training voyages, %d scored (every %s, min %d voyages per level)\n\n",
		out.Training, out.Arrival.Voyages, *every, etalearn.MinVoyages)
	fmt.Println("ETA to the destination zone (minutes):")
	printTable(os.Stdout, "", []Group{{"all", out.Arrival.Overall}})
	printTable(os.Stdout, "horizon", out.Arrival.Horizons)
	printTable(os.Stdout, "route", out.Arrival.Routes)
	fmt.Println("Learned levels used:")
	for _, l := range []string{etalearn.LevelRouteVesselSea, etalearn.LevelRouteSea, etalearn.LevelRouteVessel,
		etalearn.LevelRoute, etalearn.LevelVesselSea, etalearn.LevelVessel, "fallback"} {
		if n := out.Arrival.Levels[l]; n > 0 {
			fmt.Printf("  %-18s %d\n", l, n)
		}
	}
	fmt.Println("\nWait from zone to berth (minutes; baseline = no wait):")
	printTable(os.Stdout, "", []Group{{"all", out.Wait.Overall}})
	printTable(os.Stdout, "port", out.Wait.Ports)
}

func printTable(w io.Writer, title string, gs []Group) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
	fmt.Fprintf(tw, "%s\tn\tMAE base\tMAE learned\tbetter %%\tcoverage %%\tbias base\tbias learned\t\n", title)
	for _, g := range gs {
		fmt.Fprintf(tw, "%s\t%d\t%.0f\t%.0f\t%.1f\t%.0f\t%+.0f\t%+.0f\t\n", g.Name, g.N, g.MAEBaseline,
			g.MAELearned, g.ImprovementPct, g.CoveragePct, g.BiasBaseline, g.BiasLearned)
	}
	tw.Flush()
	fmt.Fprintln(w)
}
