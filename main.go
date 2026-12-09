// Command openmeteo-server runs the Mentari API. MODE selects what this process runs:
// all (default: public API + every background job), backend (public API only), collector or alerts.
package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"openmeteo-server/internal/app"
	"openmeteo-server/internal/config"
)

func main() {
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.Run(ctx, cfg.Mode); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}
