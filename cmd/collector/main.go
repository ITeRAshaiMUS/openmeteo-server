// Command collector runs the collector service (same as MODE=collector): collection schedulers and the internal collector API on COLLECTOR_PORT.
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
	config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := app.RunCollector(ctx); err != nil {
		log.Fatalf("Failed to start collector: %v", err)
	}
}
