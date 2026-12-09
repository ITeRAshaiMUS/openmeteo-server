package handlers

// CAP alerts API (port of cap/routes.ts), mounted at /alerts.

import (
	"context"
	"log"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/cap"
)

// RegisterAlerts mounts the CAP alerts routes at /alerts.
func RegisterAlerts(mux *http.ServeMux, db *pgxpool.Pool) {
	Mount(mux, "/alerts", alertsRouter(db))
}

type alertsAPI struct{ db *pgxpool.Pool }

func alertsRouter(db *pgxpool.Pool) http.Handler {
	a := &alertsAPI{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", handle(a.list))
	mux.HandleFunc("GET /feeds", handle(a.feeds))
	mux.HandleFunc("GET /countries", handle(a.countries))
	mux.HandleFunc("PUT /countries", handle(a.saveCountries))
	mux.HandleFunc("POST /ingest", handle(a.ingest))
	mux.HandleFunc("GET /{id}", handle(a.get))
	return mux
}

// alertsQueryNumber mirrors Number(req.query[key]): missing → NaN, "" → 0.
func alertsQueryNumber(q url.Values, key string) float64 {
	if !q.Has(key) {
		return math.NaN()
	}
	v := q.Get(key)
	if strings.TrimSpace(v) == "" {
		return 0
	}
	return parseFloatJS(v)
}

func alertsFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// alertsISO is Date.prototype.toISOString.
func alertsISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// GET /alerts?south=&west=&north=&east=&at=&include=&unmapped=
// Active CAP alerts as GeoJSON. `at` (ISO) shows alerts in force at that time (default now).
// With a bounding box, only alerts whose polygons/circles overlap it are returned; alerts that
// only name areas by code (geometry null, e.g. most BoM warnings) are added with `unmapped=1`.
func (a *alertsAPI) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	atp, err := toDate(q.Get("at"))
	if err != nil {
		return err
	}
	at := time.Now()
	if atp != nil {
		at = *atp
	}
	south, west, north, east := alertsQueryNumber(q, "south"), alertsQueryNumber(q, "west"), alertsQueryNumber(q, "north"), alertsQueryNumber(q, "east")
	hasBox := alertsFinite(south) && alertsFinite(west) && alertsFinite(north) && alertsFinite(east)
	wholeWorld := hasBox && east-west >= 360
	includeTests := q.Get("include") == "all"
	unmapped := q.Get("unmapped") == "1" || !hasBox
	countries, err := cap.SelectedCountries(r.Context(), a.db)
	if err != nil {
		return err
	}

	rows, err := queryMaps(r.Context(), a.db,
		`SELECT id, feed_id, sender, identifier, sent, status, msg_type, event, urgency, severity, certainty,
		        headline, description, instruction, web, sender_name, onset, effective, expires, area_desc,
		        categories, parameters, geometry, source_url
		 FROM cap_alerts
		 WHERE superseded_by IS NULL AND NOT cancelled
		   -- Only monitored countries (feeds without a country, like GDACS cyclones, always count).
		   AND feed_id IN (SELECT id FROM cap_feeds WHERE country IS NULL OR country = ANY($10::text[]))
		   AND ($2 OR status = 'Actual')
		   AND COALESCE(onset, effective, sent) <= $1::timestamptz + interval '6 hours'   -- include imminent
		   AND COALESCE(expires, sent + interval '2 days') > $1::timestamptz
		   AND (CASE WHEN geometry IS NULL THEN $9::boolean
		             WHEN $3::boolean IS FALSE THEN true
		             ELSE bbox_north >= $4 AND bbox_south <= $5 AND ($8 OR (bbox_east >= $6 AND bbox_west <= $7)) END)
		 ORDER BY CASE severity WHEN 'Extreme' THEN 0 WHEN 'Severe' THEN 1 WHEN 'Moderate' THEN 2 WHEN 'Minor' THEN 3 ELSE 4 END,
		          sent DESC
		 LIMIT 1000`,
		at, includeTests, hasBox, south, north, west, east, wholeWorld, unmapped, countries)
	if err != nil {
		return err
	}

	type feature struct {
		Type       string         `json:"type"`
		ID         any            `json:"id"`
		Geometry   any            `json:"geometry"`
		Properties map[string]any `json:"properties"`
	}
	features := make([]feature, 0, len(rows))
	for _, row := range rows {
		geometry := row["geometry"]
		delete(row, "geometry")
		features = append(features, feature{Type: "Feature", ID: row["id"], Geometry: geometry, Properties: row})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"type":     "FeatureCollection",
		"at":       alertsISO(at),
		"features": features,
	})
	return nil
}

// GET /alerts/feeds: feed health (last poll, errors, items, new alerts).
func (a *alertsAPI) feeds(w http.ResponseWriter, r *http.Request) error {
	feeds, registerError, err := cap.AllFeeds(r.Context(), a.db)
	if err != nil {
		return err
	}
	rows, err := queryMaps(r.Context(), a.db,
		`SELECT f.*, (SELECT COUNT(*)::int FROM cap_alerts a WHERE a.feed_id = f.id) AS stored_alerts
		 FROM cap_feeds f ORDER BY f.source, f.country NULLS FIRST, f.name`)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"configured": len(feeds), "registerError": registerError, "feeds": rows})
	return nil
}

// GET /alerts/countries: countries that can be monitored (register + BMKG) and which are selected.
func (a *alertsAPI) countries(w http.ResponseWriter, r *http.Request) error {
	var countries []cap.Country
	var registerError *string
	var selected []string
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() error {
		countries, registerError = jobs().CapAvailableCountries(ctx)
		return nil
	})
	g.Go(func() (err error) {
		selected, err = cap.SelectedCountries(ctx, a.db)
		return err
	})
	if err := g.Wait(); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"selected": selected, "countries": countries, "registerError": registerError})
	return nil
}

// PUT /alerts/countries { countries: ["IDN", "SGP", …] }: save the monitored countries. New ones
// are fetched right away.
func (a *alertsAPI) saveCountries(w http.ResponseWriter, r *http.Request) error {
	var body any
	if err := decodeBody(r, &body); err != nil {
		return err
	}
	var raw any
	if m, ok := body.(map[string]any); ok {
		raw = m["countries"]
	}
	items, ok := raw.([]any)
	list := make([]string, 0, len(items))
	if ok && len(items) <= 100 {
		for _, it := range items {
			s, isStr := it.(string)
			if !isStr {
				ok = false
				break
			}
			list = append(list, s)
		}
	}
	if !ok || len(items) > 100 {
		return badRequest("countries must be an array of ISO-3 codes")
	}

	countries, _ := jobs().CapAvailableCountries(r.Context())
	known := map[string]bool{}
	for _, c := range countries {
		known[c.Code] = true
	}
	var unknown []string
	for _, c := range list {
		if c = strings.ToUpper(c); !known[c] {
			unknown = append(unknown, c)
		}
	}
	if len(unknown) > 0 {
		return badRequest("Unknown country code(s): %s", strings.Join(unknown, ", "))
	}
	selected, err := cap.SaveSelectedCountries(r.Context(), a.db, list)
	if err != nil {
		return err
	}
	if err := jobs().CapRequestIngest(r.Context(), a.db); err != nil {
		log.Printf("[cap] request ingest: %v", err) // the countries are saved; the scheduler catches up
	}
	writeJSON(w, http.StatusOK, map[string]any{"selected": selected})
	return nil
}

// POST /alerts/ingest: run the ingester now (all feeds, ignoring poll intervals).
func (a *alertsAPI) ingest(w http.ResponseWriter, r *http.Request) error {
	// Like the TS, the run finishes even if the client goes away.
	res, err := jobs().CapIngest(context.WithoutCancel(r.Context()), a.db)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// GET /alerts/{id}: one alert, including the original CAP XML.
func (a *alertsAPI) get(w http.ResponseWriter, r *http.Request) error {
	id, ok := parseIntPrefix(r.PathValue("id"))
	if !ok {
		return badRequest("Invalid id")
	}
	row, err := queryMap(r.Context(), a.db, `SELECT * FROM cap_alerts WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if row == nil {
		return notFound("Alert not found")
	}
	writeJSON(w, http.StatusOK, row)
	return nil
}
