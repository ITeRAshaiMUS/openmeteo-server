package handlers

// Exported single-route handlers for the internal service APIs (internal/collectapi and
// internal/alertapi). They are the very same handler methods the public routes use, so the
// internal APIs answer with identical status codes and JSON shapes.

import (
	"net/http"

	"github.com/jackc/pgx/v5/pgxpool"
)

// CollectAllHandler is POST /collect-all.
func CollectAllHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&locRoutes{db: db}).collectAll)
}

// CollectLocationHandler is POST /locations/{id}/collect (body {pastDays?, forecastDays?}).
func CollectLocationHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&locRoutes{db: db}).collect)
}

func newFieldRoutes(db *pgxpool.Pool) *fieldRoutes {
	return &fieldRoutes{db: db, loc: &locRoutes{db: db}}
}

// FieldCollectHandler is POST /field/collect.
func FieldCollectHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle(newFieldRoutes(db).collect)
}

// FieldTileHandler is GET /field/{type}/{step}/{tx}/{ty} (register it with those path wildcards).
func FieldTileHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle(newFieldRoutes(db).tile)
}

// TidesHandler is GET /tides?lat=&lon=.
func TidesHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle(newFieldRoutes(db).tides)
}

// LocationTidesHandler is GET /locations/{id}/tides.
func LocationTidesHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle(newFieldRoutes(db).locationTides)
}

// HistoryCollectHandler is POST /history (body {date, before?, after?} → {start, end, fetched,
// fromCache}): fetches missing hours from Open-Meteo and stores them in weather_readings.
func HistoryCollectHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&historys{db: db}).create)
}

// RamusSyncHandler is POST /ramus/sync (202 {started:true}, 409 while a run is in progress,
// 400 without RAMUS_API_TOKEN).
func RamusSyncHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&ramusRoutes{db: db}).sync)
}

// CapIngestHandler is POST /alerts/ingest (cap.RunNow).
func CapIngestHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&alertsAPI{db: db}).ingest)
}

// NotificationsCheckHandler is POST /notifications/check (notify.CheckAll → {created: n}).
func NotificationsCheckHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle((&notifAPI{db: db}).check)
}

// Handle wraps an error-returning handler like the package's routes do: an *HTTPError answers
// {"error": message} with its status, any other error 500 {"error": err.Error()}.
func Handle(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc { return handle(fn) }

// WriteJSON writes v as JSON with the given status, like the package's routes.
func WriteJSON(w http.ResponseWriter, status int, v any) { writeJSON(w, status, v) }

// VoyageConfirmHandler is POST /voyages/stops/{id}/confirm (register it with that path wildcard).
func VoyageConfirmHandler(db *pgxpool.Pool) http.HandlerFunc {
	return handle(newVoyageAPI(db).confirmStop)
}
