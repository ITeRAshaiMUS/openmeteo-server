// Command alerts runs the alert service (same as MODE=alerts): CAP, notification, ship-alert and zone jobs and the internal alert API on ALERTS_PORT.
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
	if err := app.RunAlerts(ctx); err != nil {
		log.Fatalf("Failed to start alerts: %v", err)
	}
}
