package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/ports"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/tides"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/gzhttp"
	"github.com/rs/cors"
)

func main() {
	cfg := config.Load()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	//create db
	db := handlers.MustDBPool(ctx)
	defer db.Close()
	if err := handlers.Migrate(ctx, db); err != nil {
		log.Fatalf("Failed to start server: migrate: %v", err)
	}
	if err := ramus.ApplyRenames(ctx, db); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}

	mux := http.NewServeMux()
	//route
	handlers.Mount(mux, "/measurements", handlers.MeasurementRouter(db))
	handlers.Mount(mux, "/history", handlers.HistoryRouter(db))
	handlers.RegisterAlerts(mux, db)
	handlers.RegisterTiles(mux)
	handlers.RegisterGeofences(mux, db)
	handlers.RegisterRamus(mux, db)
	handlers.RegisterShipAlerts(mux, db)
	handlers.RegisterPorts(mux, db)
	handlers.RegisterETA(mux, db) // /eta, /eta/ports
	handlers.RegisterDatalog(mux, db)
	handlers.RegisterNotifications(mux, db)

	// Zone watching: after each RAMUS ingest and when a zone's watch settings change
	// (hooks instead of the TS dynamic imports, which would be import cycles in Go).
	ramus.AfterIngest = func(ctx context.Context, db *pgxpool.Pool) {
		n, err := ramus.CheckAssetFences(ctx, db)
		if err != nil {
			log.Printf("[zones] asset check failed: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[zones] %d asset zone crossing(s)", n)
		}
	}
	geofence.CheckAssetFences = func(ctx context.Context, db *pgxpool.Pool) error {
		_, err := ramus.CheckAssetFences(ctx, db)
		return err
	}
	handlers.RegisterField(mux, db) // /field/*, /tides*, /locations/{id}/tides
	handlers.RegisterCore(mux, db) // /health, /geocode, /locations, /collect-all, /map, /point

	// Serve the built React app (client/dist) when it exists, e.g. in the Docker image.
	clientDist := os.Getenv("CLIENT_DIST")
	if clientDist == "" {
		clientDist = "client/dist"
	}
	if static := handlers.Static(clientDist); static != nil {
		mux.Handle("/", static)
	}

	// The client calls /api/... (like the TS server's app.use("/api", ...)): strip the prefix
	// and route the rest through mux. Paths without /api (static files, curl) still work.
	root := http.NewServeMux()
	root.Handle("/api/", http.StripPrefix("/api", mux))
	root.Handle("/", mux)

	handler := gzhttp.GzipHandler(cors.New(cors.Options{
		AllowedOrigins: []string{cfg.ClientOrigin},
		AllowedMethods: []string{"GET", "HEAD", "PUT", "PATCH", "POST", "DELETE"},
		AllowedHeaders: []string{"*"},
	}).Handler(root))

	srv := &http.Server{Addr: ":" + cfg.Port, Handler: handler}
	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
	}()
	// Background jobs (same first delays / intervals as the TS server).
	collector.StartScheduler(ctx, db, cfg.CollectIntervalMinutes)
	field.StartScheduler(ctx, db, cfg.FieldCollectIntervalMinutes)
	tides.StartScheduler(ctx, db, cfg.FieldCollectIntervalMinutes)
	cap.StartScheduler(ctx, db)
	notify.StartScheduler(ctx, db, 10)
	ramus.StartScheduler(ctx, db)
	ramus.StartAssetWeatherScheduler(ctx, db)
	ramus.StartShipAlertScheduler(ctx, db)
	go func() {
		if err := ports.ImportPortsIfEmpty(ctx, db); err != nil {
			log.Printf("[ports] %v", err)
		}
	}()

	log.Printf("API listening on http://localhost:%s", cfg.Port)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}
