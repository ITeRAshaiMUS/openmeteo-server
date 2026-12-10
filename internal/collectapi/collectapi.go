// Package collectapi is the internal HTTP API of the collector service (MODE=collector): it starts
// collection jobs on demand and serves the routes that fetch from Open-Meteo and write as they
// read (field tiles, tides). It is meant for the internal network only (no CORS); app wraps it in
// svcclient.RequireToken when INTERNAL_TOKEN is set.
//
// Routes (responses are the same as the backend's public routes of the same name):
//
//	GET  /health                         {"ok": true} (DB reachable)
//	GET  /status                         {"running": bool, "lastUsage": object|null, "enabled": bool,
//	                                      "intervalMinutes", "resolution", "timezone", "retentionDays"}
//	POST /collect-all                    collector.CollectAll results
//	POST /locations/{id}/collect         {"rows": n}
//	POST /field/collect                  field.CollectFields result
//	POST /history                        {"start","end","fetched","fromCache"} (body {date, before?, after?})
//	POST /ramus/sync                     202 {"started": true} | 409 {"error"} | 400 {"error"}
//	GET  /field/{type}/{step}/{tx}/{ty}  one field tile
//	GET  /tides?lat=&lon=                tide series
//	GET  /locations/{id}/tides           tide series of a stored location
//	GET  /read/...                       the Read API (internal/readapi), gzip
package collectapi

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"time"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/readapi"
	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/svcclient"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/klauspost/compress/gzhttp"
)

// State is what GET /status reports; the functions are swappable for tests.
type State struct {
	Running   func() bool
	LastUsage func() map[string]any
	Ramus     func() config.Ramus // the collector's RAMUS settings (the backend shows them)
}

// New returns the collector API handler backed by db.
func New(db *pgxpool.Pool) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", handlers.Handle(func(w http.ResponseWriter, r *http.Request) error {
		if _, err := db.Exec(r.Context(), "SELECT 1"); err != nil {
			return err
		}
		handlers.WriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
		return nil
	}))
	mux.HandleFunc("GET /status", StatusHandler(State{
		Running:   ramus.Running,
		LastUsage: ramus.LastUsage,
		Ramus:     func() config.Ramus { return config.Get().Ramus },
	}))
	mux.HandleFunc("POST /collect-all", handlers.CollectAllHandler(db))
	mux.HandleFunc("POST /locations/{id}/collect", handlers.CollectLocationHandler(db))
	mux.HandleFunc("POST /field/collect", handlers.FieldCollectHandler(db))
	mux.HandleFunc("POST /history", handlers.HistoryCollectHandler(db))
	mux.HandleFunc("POST /ramus/sync", handlers.RamusSyncHandler(db))
	mux.HandleFunc("GET /field/{type}/{step}/{tx}/{ty}", handlers.FieldTileHandler(db))
	mux.HandleFunc("GET /tides", handlers.TidesHandler(db))
	mux.HandleFunc("GET /locations/{id}/tides", handlers.LocationTidesHandler(db))
	mux.Handle("/read/", gzhttp.GzipHandler(readapi.New(readstore.New(db))))
	return mux
}

// StatusHandler answers GET /status: the RAMUS ingest state plus the settings GET /ramus/status
// shows ({"running", "lastUsage", "enabled", "intervalMinutes", "resolution", "timezone",
// "retentionDays"}).
func StatusHandler(s State) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var usage any
		if u := s.LastUsage(); u != nil {
			usage = u
		}
		cfg := s.Ramus()
		handlers.WriteJSON(w, http.StatusOK, map[string]any{
			"running":         s.Running(),
			"lastUsage":       usage,
			"enabled":         cfg.Token != "" && cfg.IntervalMinutes > 0,
			"intervalMinutes": cfg.IntervalMinutes,
			"resolution":      cfg.Resolution,
			"timezone":        cfg.Timezone,
			"retentionDays":   cfg.RetentionDays,
		})
	}
}

// WebhookTimeout bounds the "ramus ingested" webhook so an unreachable alert service never holds
// up an ingest run for long.
const WebhookTimeout = 5 * time.Second

// IngestWebhook returns a ramus.AfterIngest hook that tells the alert service a RAMUS ingest just
// finished: POST {alertsURL}/events/ramus-ingested. Best effort: failures are logged, never
// returned (the alert service also polls as a fallback). token is INTERNAL_TOKEN ("" = none).
func IngestWebhook(alertsURL, token string, client *http.Client) func(ctx context.Context, db *pgxpool.Pool) {
	if client == nil {
		client = &http.Client{Timeout: WebhookTimeout}
	}
	url := alertsURL + "/events/ramus-ingested"
	return func(ctx context.Context, _ *pgxpool.Pool) {
		ctx, cancel := context.WithTimeout(ctx, WebhookTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
		if err != nil {
			log.Printf("[zones] ingest webhook: %v", err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		svcclient.SetAuth(req, token)
		res, err := client.Do(req)
		if err != nil {
			log.Printf("[zones] ingest webhook to %s failed: %v", url, err)
			return
		}
		res.Body.Close()
		if res.StatusCode >= 300 {
			log.Printf("[zones] ingest webhook to %s: HTTP %d", url, res.StatusCode)
		}
	}
}
