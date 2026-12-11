// Package app wires the server processes. One binary can run every part (MODE=all, the default and
// the behaviour of the original single process) or one service of the split deployment:
//
//	all        public HTTP API + every background job (collection and alerts)
//	backend    public HTTP API only, no schedulers
//	collector  collection schedulers + the internal collector API (internal/collectapi)
//	alerts     alert schedulers + the internal alert API (internal/alertapi)
package app

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"time"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/ais"
	"openmeteo-server/internal/alertapi"
	"openmeteo-server/internal/alertsrc"
	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/collectapi"
	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/etalearn"
	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/ports"
	"openmeteo-server/internal/positions"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/sched"
	"openmeteo-server/internal/svcclient"
	"openmeteo-server/internal/tides"
	"openmeteo-server/internal/voyage"
	"openmeteo-server/internal/zone"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/gzhttp"
	"github.com/rs/cors"
)

// Modes lists the valid MODE values.
var Modes = []string{"all", "backend", "collector", "alerts"}

// Run starts the process for mode and blocks until ctx is done or the server fails.
func Run(ctx context.Context, mode string) error {
	switch mode {
	case "", "all":
		return RunAll(ctx)
	case "backend":
		return RunBackend(ctx)
	case "collector":
		return RunCollector(ctx)
	case "alerts":
		return RunAlerts(ctx)
	}
	return fmt.Errorf("unknown MODE %q (want one of %v)", mode, Modes)
}

// RunAll is the single-process server: public API plus every background job.
func RunAll(ctx context.Context) error {
	cfg := config.Get()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ramus.ApplyRenames(ctx, db); err != nil {
		return err
	}
	handler := publicHandler(db, cfg)
	wireLocalFenceHooks()
	voyage.AfterEvents = func(ctx context.Context, db *pgxpool.Pool) {
		if _, err := notify.CheckVoyages(ctx, db); err != nil {
			log.Printf("[voyage] notifications: %v", err)
		}
	}
	srv := newServer(ctx, ":"+cfg.Port, handler)
	startCollectorJobs(ctx, db, cfg)
	startAlertJobs(ctx, db)
	log.Printf("API listening on http://localhost:%s", cfg.Port)
	return listen(srv)
}

// RunBackend serves the public API without any scheduler or in-process job: on-demand jobs and
// job state go to the collector (COLLECTOR_URL) and alert (ALERTS_URL) services, and the field
// tile / tide reads (which fetch and store) are reverse-proxied to the collector.
func RunBackend(ctx context.Context) error {
	cfg := config.Get()
	cc, ac := svcclient.NewCollector(cfg.CollectorURL, nil), svcclient.NewAlerts(cfg.AlertsURL, nil)
	cc.SetToken(cfg.InternalToken)
	ac.SetToken(cfg.InternalToken)
	remote, err := handlers.NewRemoteJobs(cc, ac)
	if err != nil {
		return fmt.Errorf("COLLECTOR_URL: %w", err)
	}
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	handlers.SetJobs(remote)
	handlers.SetReader(handlers.NewRemoteReader(cc))
	handler := publicHandler(db, cfg)
	srv := newServer(ctx, ":"+cfg.Port, handler)
	log.Printf("API (backend mode, no schedulers) listening on http://localhost:%s (collector %s, alerts %s)",
		cfg.Port, cfg.CollectorURL, cfg.AlertsURL)
	return listen(srv)
}

// RunCollector runs the collection jobs (weather, field, tides, RAMUS ingest + asset weather,
// port import) and the internal collector API on COLLECTOR_PORT. After each RAMUS ingest it tells
// the alert service (ALERTS_URL) via a webhook.
func RunCollector(ctx context.Context) error {
	cfg := config.Get()
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := ramus.ApplyRenames(ctx, db); err != nil {
		return err
	}
	ramus.AfterIngest = collectapi.IngestWebhook(cfg.AlertsURL, cfg.InternalToken, nil)
	voyage.AfterEvents = collectapi.VoyageWebhook(cfg.AlertsURL, cfg.InternalToken, nil)
	warnNoToken(cfg, "collector")
	srv := newServer(ctx, ":"+cfg.CollectorPort, svcclient.RequireToken(cfg.InternalToken, collectapi.New(db)))
	startCollectorJobs(ctx, db, cfg)
	log.Printf("Collector API listening on http://localhost:%s (alerts at %s)", cfg.CollectorPort, cfg.AlertsURL)
	return listen(srv)
}

// FenceFallbackInterval is how often the alert service checks asset zones on its own, so a lost
// "ramus ingested" webhook only delays crossings.
const FenceFallbackInterval = 10 * time.Minute

// RunAlerts runs the alert jobs (CAP ingest, notifications, ship alerts, zone checks) and the
// internal alert API on ALERTS_PORT. Collection data (forecasts, telemetry, the map grid) is read
// through the collector (COLLECTOR_URL); a collector that is down fails the job run, which logs it.
func RunAlerts(ctx context.Context) error {
	cfg := config.Get()
	cc, err := alertCollector(cfg)
	if err != nil {
		return err
	}
	alertsrc.Set(cc)
	zone.SetSeriesLoader(func(ctx context.Context, _ *pgxpool.Pool, t field.SeriesType, points []field.Point) ([]field.PointSeries, error) {
		return cc.FieldSeries(ctx, t, points)
	})
	db, err := openDB(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	wireLocalFenceHooks()
	warnNoToken(cfg, "alerts")
	srv := newServer(ctx, ":"+cfg.AlertsPort, svcclient.RequireToken(cfg.InternalToken, alertapi.New(alertapi.Default(ctx, db))))
	startAlertJobs(ctx, db)
	sched.Every(ctx, "[zones] fallback check", time.Minute, FenceFallbackInterval, func(ctx context.Context) {
		checkFences(ctx, db)
	})
	log.Printf("Alerts API listening on http://localhost:%s (collector %s)", cfg.AlertsPort, cfg.CollectorURL)
	return listen(srv)
}

// alertCollector is the collector client of the alert service (COLLECTOR_URL, INTERNAL_TOKEN).
func alertCollector(cfg *config.Config) (*svcclient.Collector, error) {
	u, err := url.Parse(cfg.CollectorURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("COLLECTOR_URL must be absolute, e.g. http://localhost:8091 (got %q)", cfg.CollectorURL)
	}
	cc := svcclient.NewCollector(cfg.CollectorURL, nil)
	cc.SetToken(cfg.InternalToken)
	return cc, nil
}

// ---------- shared wiring ----------

// warnNoToken logs that an internal API is open to anyone who can reach its port.
func warnNoToken(cfg *config.Config, service string) {
	if cfg.InternalToken == "" {
		log.Printf("WARNING: INTERNAL_TOKEN is not set: the %s API accepts unauthenticated requests (internal network only)", service)
	}
}

func openDB(ctx context.Context) (*pgxpool.Pool, error) {
	db := handlers.MustDBPool(ctx)
	if !config.Get().Migrate {
		log.Printf("MIGRATE=false: skipping schema migration")
		return db, nil
	}
	if err := handlers.Migrate(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return db, nil
}

// checkFences runs the asset zone check and logs the outcome (the TS "[zones]" messages).
func checkFences(ctx context.Context, db *pgxpool.Pool) {
	n, err := ramus.CheckAssetFences(ctx, db)
	if err != nil {
		log.Printf("[zones] asset check failed: %v", err)
		return
	}
	if n > 0 {
		log.Printf("[zones] %d asset zone crossing(s)", n)
	}
}

// wireLocalFenceHooks: zone watching in-process, after each RAMUS ingest and when a zone's watch
// settings change (hooks instead of the TS dynamic imports, which would be import cycles in Go).
func wireLocalFenceHooks() {
	ramus.AfterIngest = checkFences
	geofence.CheckAssetFences = func(ctx context.Context, db *pgxpool.Pool) error {
		_, err := ramus.CheckAssetFences(ctx, db)
		return err
	}
}

// publicHandler is the public API: every route, the built client, the /api prefix strip, CORS and gzip.
func publicHandler(db *pgxpool.Pool, cfg *config.Config) http.Handler {
	mux := http.NewServeMux()
	handlers.Mount(mux, "/measurements", handlers.MeasurementRouter(db))
	handlers.Mount(mux, "/history", handlers.HistoryRouter(db))
	handlers.RegisterAlerts(mux, db)
	handlers.RegisterTiles(mux)
	handlers.RegisterGeofences(mux, db)
	handlers.RegisterRamus(mux, db)
	handlers.RegisterShipAlerts(mux, db)
	handlers.RegisterPorts(mux, db)
	handlers.RegisterETA(mux, db) // /eta, /eta/ports
	handlers.RegisterVoyages(mux, db)
	handlers.RegisterDatalog(mux, db)
	handlers.RegisterNotifications(mux, db)
	handlers.RegisterField(mux, db) // /field/*, /tides*, /locations/{id}/tides
	handlers.RegisterCore(mux, db)  // /health, /geocode, /locations, /collect-all, /map, /point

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

	return gzhttp.GzipHandler(cors.New(cors.Options{
		AllowedOrigins: []string{cfg.ClientOrigin},
		AllowedMethods: []string{"GET", "HEAD", "PUT", "PATCH", "POST", "DELETE"},
		AllowedHeaders: []string{"*"},
	}).Handler(root))
}

// startCollectorJobs starts the collection schedulers (same first delays / intervals as the TS
// server) and the one-off port import.
func startCollectorJobs(ctx context.Context, db *pgxpool.Pool, cfg *config.Config) {
	collector.StartScheduler(ctx, db, cfg.CollectIntervalMinutes)
	field.StartScheduler(ctx, db, cfg.FieldCollectIntervalMinutes)
	tides.StartScheduler(ctx, db, cfg.FieldCollectIntervalMinutes)
	ramus.StartScheduler(ctx, db)
	ramus.StartAssetWeatherScheduler(ctx, db)
	ramus.StartReconcileScheduler(ctx, db)
	positions.StartScheduler(ctx, db)
	voyage.StartScheduler(ctx, db)
	etalearn.StartScheduler(ctx, db)
	ais.Start(ctx, db, cfg.AIS)
	go func() {
		if err := ports.ImportPortsIfEmpty(ctx, db); err != nil {
			log.Printf("[ports] %v", err)
		}
	}()
}

// startAlertJobs starts the alert schedulers: CAP ingest, user notifications (10 min), ship alerts.
func startAlertJobs(ctx context.Context, db *pgxpool.Pool) {
	cap.StartScheduler(ctx, db)
	notify.StartScheduler(ctx, db, 10)
	ramus.StartShipAlertScheduler(ctx, db)
}

func newServer(ctx context.Context, addr string, h http.Handler) *http.Server {
	srv := &http.Server{Addr: addr, Handler: h}
	go func() {
		<-ctx.Done()
		srv.Shutdown(context.Background())
	}()
	return srv
}

func listen(srv *http.Server) error {
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
