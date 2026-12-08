// Command ports-import imports Indonesian ports and anchorages (Global Fishing Watch) as geofences,
// with UN/LOCODE codes and World Port Index details (port of server/src/ports-import.ts).
//
//	go run ./cmd/ports-import                                  public GFW subset + WPI from NGA
//	go run ./cmd/ports-import --gfw named_anchorages.csv       full GFW download (needs a GFW login)
//	go run ./cmd/ports-import --wpi UpdatedPub150.csv          WPI file downloaded from msi.nga.mil
//	go run ./cmd/ports-import --no-wpi-download                use the WPI copy saved by an earlier import
//
// Re-running is safe: zones keep their IDs, and zones you added to your Geofences keep their settings.
//
// Unlike the TS command this does not migrate the schema: it expects a database the server has
// already migrated (start the server once first).
package main

import (
	"context"
	"fmt"
	"os"
	"slices"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/ports"
)

func main() {
	args := os.Args[1:]
	opt := func(name string) string {
		i := slices.Index(args, name)
		if i >= 0 && i+1 < len(args) {
			return args[i+1]
		}
		return ""
	}
	if slices.Contains(args, "--help") {
		fmt.Println("Usage: ports:import [--gfw <named anchorages CSV>] [--wpi <World Port Index CSV/JSON>] [--no-wpi-download]")
		return
	}

	ctx := context.Background()
	code := 0
	db, err := pgxpool.New(ctx, config.Get().DatabaseURL)
	if err == nil {
		_, err = ports.ImportPorts(ctx, db, ports.Options{
			GfwFile:       opt("--gfw"),
			WpiFile:       opt("--wpi"),
			NoWpiDownload: slices.Contains(args, "--no-wpi-download"),
		})
		db.Close()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Import failed:", err.Error())
		code = 1
	}
	os.Exit(code)
}
