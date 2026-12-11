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
//	POST /field/series                   field.LoadFieldSeries (body {type, points}) for the zone rules
//	POST /history                        {"start","end","fetched","fromCache"} (body {date, before?, after?})
//	POST /voyages/stops/{id}/confirm     {"extraPortId"} (body {name, radiusKm?}) | 404 {"error"}
//	POST /ramus/sync                     202 {"started": true} | 409 {"error"} | 400 {"error"}
//	GET  /field/{type}/{step}/{tx}/{ty}  one field tile
//	GET  /tides?lat=&lon=                tide series
//	GET  /locations/{id}/tides           tide series of a stored location
//	GET  /read/...                       the Read API (internal/readapi), gzip
package collectapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/field"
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
	mux.HandleFunc("POST /field/series", FieldSeriesHandler(func(ctx context.Context, t field.SeriesType, pts []field.Point) ([]field.PointSeries, error) {
		return field.LoadFieldSeries(ctx, db, t, pts)
	}))
	mux.HandleFunc("POST /history", handlers.HistoryCollectHandler(db))
	mux.HandleFunc("POST /ramus/sync", handlers.RamusSyncHandler(db))
	mux.HandleFunc("GET /field/{type}/{step}/{tx}/{ty}", handlers.FieldTileHandler(db))
	mux.HandleFunc("GET /tides", handlers.TidesHandler(db))
	mux.HandleFunc("GET /locations/{id}/tides", handlers.LocationTidesHandler(db))
	mux.HandleFunc("POST /voyages/stops/{id}/confirm", handlers.VoyageConfirmHandler(db))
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

// fieldSeriesMaxPoints bounds one POST /field/series request (a zone rule sends at most
// zone.MaxPoints), so a bad caller cannot start thousands of Open-Meteo fetches.
const fieldSeriesMaxPoints = 1000

// FieldSeriesHandler answers POST /field/series: body {"type": series, "points": [{lat, lon}]} →
// the stored hourly series of those grid points (load fetches missing ones from Open-Meteo and
// stores them in field_points). 400 on a bad body or an unknown type.
func FieldSeriesHandler(load func(ctx context.Context, t field.SeriesType, points []field.Point) ([]field.PointSeries, error)) http.HandlerFunc {
	return handlers.Handle(func(w http.ResponseWriter, r *http.Request) error {
		var body struct {
			Type   string        `json:"type"`
			Points []field.Point `json:"points"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return &handlers.HTTPError{Status: http.StatusBadRequest, Message: "Invalid JSON body: " + err.Error()}
		}
		if len(body.Points) > fieldSeriesMaxPoints {
			return &handlers.HTTPError{Status: http.StatusBadRequest, Message: fmt.Sprintf("too many points: %d (max %d)", len(body.Points), fieldSeriesMaxPoints)}
		}
		if !field.KnownSeries(body.Type) {
			return &handlers.HTTPError{Status: http.StatusBadRequest, Message: "unknown series type: " + body.Type}
		}
		series, err := load(r.Context(), body.Type, body.Points)
		if err != nil {
			return err
		}
		if series == nil {
			series = []field.PointSeries{}
		}
		handlers.WriteJSON(w, http.StatusOK, series)
		return nil
	})
}

// WebhookTimeout bounds a webhook call so an unreachable alert service never holds
// up a collection run for long.
const WebhookTimeout = 5 * time.Second

// IngestWebhook returns a ramus.AfterIngest hook that tells the alert service a RAMUS ingest just
// finished: POST {alertsURL}/events/ramus-ingested. Best effort: failures are logged, never
// returned (the alert service also polls as a fallback). token is INTERNAL_TOKEN ("" = none).
func IngestWebhook(alertsURL, token string, client *http.Client) func(ctx context.Context, db *pgxpool.Pool) {
	return webhook("[zones] ingest webhook", alertsURL+"/events/ramus-ingested", token, client)
}

// VoyageWebhook returns a voyage.AfterEvents hook that tells the alert service there are new voyage
// events: POST {alertsURL}/events/voyage. Best effort, like IngestWebhook.
func VoyageWebhook(alertsURL, token string, client *http.Client) func(ctx context.Context, db *pgxpool.Pool) {
	return webhook("[voyage] event webhook", alertsURL+"/events/voyage", token, client)
}

// webhook returns a hook that POSTs {} to url; name starts its log lines.
func webhook(name, url, token string, client *http.Client) func(ctx context.Context, db *pgxpool.Pool) {
	if client == nil {
		client = &http.Client{Timeout: WebhookTimeout}
	}
	return func(ctx context.Context, _ *pgxpool.Pool) {
		ctx, cancel := context.WithTimeout(ctx, WebhookTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader([]byte("{}")))
		if err != nil {
			log.Printf("%s: %v", name, err)
			return
		}
		req.Header.Set("Content-Type", "application/json")
		svcclient.SetAuth(req, token)
		res, err := client.Do(req)
		if err != nil {
			log.Printf("%s to %s failed: %v", name, url, err)
			return
		}
		res.Body.Close()
		if res.StatusCode >= 300 {
			log.Printf("%s to %s: HTTP %d", name, url, res.StatusCode)
		}
	}
}
