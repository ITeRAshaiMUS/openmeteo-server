package handlers

// Core weather routes (port of server/src/routes.ts, minus /field/*, /tides* and /locations/{id}/tides).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // IANA zones for the stored-reading fallback of /current, even without system tzdata
	"unicode/utf16"

	"openmeteo-server/internal/collector"
	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/readstore"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

type locRoutes struct {
	db *pgxpool.Pool
}

// RegisterCore registers /health, /geocode, /locations*, /collect-all, /map and /point on mux.
func RegisterCore(mux *http.ServeMux, db *pgxpool.Pool) {
	l := &locRoutes{db: db}
	mux.HandleFunc("GET /health", handle(l.health))
	mux.HandleFunc("GET /geocode", handle(l.geocode))
	mux.HandleFunc("GET /locations", handle(l.list))
	mux.HandleFunc("POST /locations", handle(l.create))
	mux.HandleFunc("DELETE /locations/{id}", handle(l.delete))
	mux.HandleFunc("POST /locations/{id}/collect", handle(l.collect))
	mux.HandleFunc("POST /collect-all", handle(l.collectAll))
	mux.HandleFunc("GET /locations/{id}/runs", handle(l.runs))
	mux.HandleFunc("GET /locations/{id}/readings", handle(l.readings))
	mux.HandleFunc("GET /locations/{id}/daily", handle(l.daily))
	mux.HandleFunc("GET /locations/{id}/current", handle(l.current))
	mux.HandleFunc("GET /map", handle(l.mapData))
	mux.HandleFunc("GET /point", handle(l.point))
}

// ---------- helpers ----------

// locUpstream keeps the message of a non-HTTP error (Open-Meteo failures, rate limits), as the TS
// error handler answers 500 {"error": err.message}.
func locUpstream(err error) error {
	var he *HTTPError
	if err == nil || errors.As(err, &he) {
		return err
	}
	log.Printf("locations: %v", err)
	return &HTTPError{Status: http.StatusInternalServerError, Message: err.Error()}
}

func (l *locRoutes) getLocation(ctx context.Context, idParam string) (collector.Location, error) {
	id, ok := parseIntPrefix(idParam)
	if !ok || id > math.MaxInt32 || id < math.MinInt32 {
		if !ok {
			return collector.Location{}, badRequest("Invalid location id")
		}
		return collector.Location{}, notFound("Location not found")
	}
	rows, err := l.db.Query(ctx, `SELECT * FROM locations WHERE id = $1`, id)
	if err != nil {
		return collector.Location{}, err
	}
	list, err := collector.ScanLocations(rows)
	if err != nil {
		return collector.Location{}, err
	}
	if len(list) == 0 {
		return collector.Location{}, notFound("Location not found")
	}
	return list[0], nil
}

// locBody decodes a JSON body; anything but an object counts as {} (like req.body?.x).
func locBody(r *http.Request) (map[string]any, error) {
	var v any
	if err := decodeBody(r, &v); err != nil {
		return nil, err
	}
	m, _ := v.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

// locJSNumber mirrors Number(string): whitespace-only → 0, decimal / exponent / 0x 0o 0b / Infinity.
func locJSNumber(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			if n, err := strconv.ParseUint(s[2:], base, 64); err == nil {
				return float64(n)
			}
			return math.NaN()
		}
	}
	lower := strings.ToLower(s)
	if strings.ContainsAny(s, "_xXpP") || strings.Contains(lower, "inf") || strings.Contains(lower, "nan") {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		var ne *strconv.NumError
		if errors.As(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			return f // ±Inf or 0, as JS
		}
		return math.NaN()
	}
	return f
}

// locNumberAny mirrors Number(x) for a decoded JSON value; present=false is undefined.
func locNumberAny(v any, present bool) float64 {
	if !present {
		return math.NaN()
	}
	switch x := v.(type) {
	case nil:
		return 0
	case float64:
		return x
	case bool:
		if x {
			return 1
		}
		return 0
	case string:
		return locJSNumber(x)
	case []any:
		switch len(x) {
		case 0:
			return 0
		case 1:
			return locNumberAny(x[0], true)
		}
	}
	return math.NaN()
}

// locQueryNumber mirrors Number(req.query.x): missing → NaN.
func locQueryNumber(r *http.Request, key string) float64 {
	q := r.URL.Query()
	if !q.Has(key) {
		return math.NaN()
	}
	return locJSNumber(q.Get(key))
}

// locTextParam is what node-pg sends for `value ?? null` into a TEXT column.
func locTextParam(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func locFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

func locCheckLatLon(lat, lon float64, latMsg, lonMsg string) error {
	if !locFinite(lat) || lat < -90 || lat > 90 {
		return badRequest("%s", latMsg)
	}
	if !locFinite(lon) || lon < -180 || lon > 180 {
		return badRequest("%s", lonMsg)
	}
	return nil
}

// ---------- handlers ----------

func (l *locRoutes) health(w http.ResponseWriter, r *http.Request) error {
	if _, err := l.db.Exec(r.Context(), "SELECT 1"); err != nil {
		return locUpstream(err)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	return nil
}

// --- Geocoding (proxy to Open-Meteo) ---

func (l *locRoutes) geocode(w http.ResponseWriter, r *http.Request) error {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if len(utf16.Encode([]rune(q))) < 2 {
		writeJSON(w, http.StatusOK, []any{})
		return nil
	}
	results, err := openmeteo.SearchPlaces(r.Context(), q, 15) // client ranks and keeps the best 8
	if err != nil {
		return locUpstream(err)
	}
	writeJSON(w, http.StatusOK, results)
	return nil
}

// --- Locations ---

func (l *locRoutes) list(w http.ResponseWriter, r *http.Request) error {
	rows, err := queryMaps(r.Context(), l.db, `SELECT * FROM locations ORDER BY name`)
	if err != nil {
		return err
	}
	// The reading counts come from the collector; without them the list still shows, with nulls.
	summary, err := readerFor(l.db).WeatherSummary(r.Context())
	if err != nil {
		log.Printf("locations: reading summary: %v", err)
		summary = nil
	}
	writeJSON(w, http.StatusOK, mergeLocationSummary(rows, summary))
	return nil
}

// mergeLocationSummary adds reading_count and last_fetched_at to each locations row: 0 and null
// for a location without readings, both null when summary is nil (the summary failed).
func mergeLocationSummary(rows []map[string]any, summary []readstore.WeatherSummary) []map[string]any {
	byID := make(map[int]readstore.WeatherSummary, len(summary))
	for _, s := range summary {
		byID[s.LocationID] = s
	}
	for _, row := range rows {
		if summary == nil {
			row["reading_count"], row["last_fetched_at"] = nil, nil
			continue
		}
		s := byID[locRowID(row)]
		row["reading_count"] = s.ReadingCount
		row["last_fetched_at"] = s.LastFetchedAt
	}
	return rows
}

// locRowID is the id of a locations row.
func locRowID(row map[string]any) int {
	id, _ := row["id"].(int32) // SERIAL
	return int(id)
}

func (l *locRoutes) create(w http.ResponseWriter, r *http.Request) error {
	body, err := locBody(r)
	if err != nil {
		return err
	}
	name, _ := body["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return badRequest("name is required")
	}
	latV, latOK := body["latitude"]
	lonV, lonOK := body["longitude"]
	lat, lon := locNumberAny(latV, latOK), locNumberAny(lonV, lonOK)
	if err := locCheckLatLon(lat, lon, "Invalid latitude", "Invalid longitude"); err != nil {
		return err
	}

	ctx := context.WithoutCancel(r.Context()) // the TS request keeps going if the client leaves
	rows, err := l.db.Query(ctx,
		`INSERT INTO locations (name, country, admin1, latitude, longitude, timezone)
     VALUES ($1, $2, $3, $4, $5, $6)
     ON CONFLICT (latitude, longitude) DO UPDATE SET name = EXCLUDED.name
     RETURNING *`,
		name, locTextParam(body["country"]), locTextParam(body["admin1"]), lat, lon, locTextParam(body["timezone"]),
	)
	if err != nil {
		return err
	}
	list, err := collector.ScanLocations(rows)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return errors.New("insert returned no row")
	}
	location := list[0]

	// Seed the new location with a week of history plus the forecast.
	var collected int64
	var collectError *string
	if n, err := jobs().CollectLocation(ctx, l.db, location, 7, 7); err != nil {
		msg := err.Error()
		collectError = &msg
	} else {
		collected = n
	}
	writeJSON(w, http.StatusCreated, struct {
		Location     collector.Location `json:"location"`
		Collected    int64              `json:"collected"`
		CollectError *string            `json:"collectError,omitempty"`
	}{location, collected, collectError})
	return nil
}

func (l *locRoutes) delete(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := l.db.Exec(r.Context(), `DELETE FROM locations WHERE id = $1`, location.ID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// --- Collecting ---

func (l *locRoutes) collect(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	body, err := locBody(r)
	if err != nil {
		return err
	}
	pastDays := toIntAny(body["pastDays"], 1, 0, 92)
	forecastDays := toIntAny(body["forecastDays"], 7, 1, 16)
	n, err := jobs().CollectLocation(context.WithoutCancel(r.Context()), l.db, location, pastDays, forecastDays)
	if err != nil {
		return locUpstream(err)
	}
	writeJSON(w, http.StatusOK, map[string]int64{"rows": n})
	return nil
}

func (l *locRoutes) collectAll(w http.ResponseWriter, r *http.Request) error {
	results, err := jobs().CollectAll(context.WithoutCancel(r.Context()), l.db)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, results)
	return nil
}

func (l *locRoutes) runs(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	rows, err := readerFor(l.db).CollectionRuns(r.Context(), location.ID, 20)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}

// --- Reading stored data ---

func (l *locRoutes) readings(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	from, err := toDate(r.URL.Query().Get("from"))
	if err != nil {
		return err
	}
	to, err := toDate(r.URL.Query().Get("to"))
	if err != nil {
		return err
	}
	rows, err := readerFor(l.db).WeatherReadings(r.Context(), location.ID, from, to)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}

func locTZ(location collector.Location) string {
	if location.Timezone != nil {
		return *location.Timezone
	}
	return "UTC"
}

func (l *locRoutes) daily(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	days := toInt(r.URL.Query().Get("days"), 14, 1, 365)
	rows, err := readerFor(l.db).WeatherDaily(r.Context(), location.ID, locTZ(location), days)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}

// Live conditions from Open-Meteo (cached 10 min). If Open-Meteo can't be
// reached (e.g. rate limited), fall back to the stored reading for this hour.
const locCurrentTTL = 10 * time.Minute

type locCurrentHit struct {
	at   time.Time
	data map[string]any
}

var locCurrentCache = struct {
	sync.Mutex
	m map[int]locCurrentHit
}{m: map[int]locCurrentHit{}}

func (l *locRoutes) current(w http.ResponseWriter, r *http.Request) error {
	location, err := l.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	locCurrentCache.Lock()
	hit, ok := locCurrentCache.m[location.ID]
	locCurrentCache.Unlock()
	if ok && time.Since(hit.at) < locCurrentTTL {
		writeJSON(w, http.StatusOK, hit.data)
		return nil
	}

	data, ferr := openmeteo.FetchCurrent(r.Context(), location.Latitude, location.Longitude)
	if ferr == nil {
		data["source"] = "live"
		locCurrentCache.Lock()
		locCurrentCache.m[location.ID] = locCurrentHit{at: time.Now(), data: data}
		locCurrentCache.Unlock()
		writeJSON(w, http.StatusOK, data)
		return nil
	}

	row, err := readerFor(l.db).WeatherNearest(r.Context(), location.ID)
	if err != nil {
		return err
	}
	if row == nil {
		return locUpstream(ferr)
	}
	tz := locTZ(location)
	zone, err := time.LoadLocation(tz)
	if err != nil {
		return locUpstream(fmt.Errorf("Invalid time zone specified: %s", tz))
	}
	isDay := 0
	if t, ok := row["time"].(time.Time); ok {
		if h := t.In(zone).Hour(); h >= 6 && h < 18 {
			isDay = 1
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"time":                 row["time"],
		"timezone":             tz,
		"temperature_2m":       row["temperature_2m"],
		"apparent_temperature": row["apparent_temperature"],
		"relative_humidity_2m": row["relative_humidity_2m"],
		"precipitation":        row["precipitation"],
		"wind_speed_10m":       row["wind_speed_10m"],
		"wind_direction_10m":   row["wind_direction_10m"],
		"weather_code":         row["weather_code"],
		"is_day":               isDay,
		"units": map[string]string{
			"temperature_2m":       "°C",
			"apparent_temperature": "°C",
			"relative_humidity_2m": "%",
			"precipitation":        "mm",
			"wind_speed_10m":       "km/h",
			"wind_direction_10m":   "°",
		},
		"source":  "stored",
		"warning": ferr.Error(),
	})
	return nil
}

// --- Map ---

// mapData: every location with its stored reading closest to `time` (default: now),
// plus the time span covered by stored data, for the timeline slider.
func (l *locRoutes) mapData(w http.ResponseWriter, r *http.Request) error {
	atp, err := toDate(r.URL.Query().Get("time"))
	if err != nil {
		return err
	}
	at := time.Now()
	if atp != nil {
		at = *atp
	}
	var (
		locations []map[string]any
		near      readstore.WeatherAt
	)
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		locations, err = queryMaps(ctx, l.db,
			`SELECT id, name, country, admin1, latitude, longitude, timezone FROM locations ORDER BY name`)
		return err
	})
	g.Go(func() (err error) {
		near, err = readerFor(l.db).WeatherAt(ctx, at)
		return err
	})
	if err := g.Wait(); err != nil {
		return err
	}
	mergeMapReadings(locations, near.Readings)
	rng := near.Range
	writeJSON(w, http.StatusOK, map[string]any{
		"time":      openmeteo.ISOString(at),
		"range":     rng,
		"locations": locations,
	})
	return nil
}

// mapReadingCols are the reading columns /map adds to each location.
var mapReadingCols = []string{
	"time", "temperature_2m", "apparent_temperature", "relative_humidity_2m",
	"precipitation", "wind_speed_10m", "wind_direction_10m", "weather_code",
}

// mergeMapReadings adds the reading columns of each location's reading to its row; a location
// without one gets them all null (the LEFT JOIN of the single-database query).
func mergeMapReadings(locations []map[string]any, readings []readstore.Row) {
	byID := make(map[int]readstore.Row, len(readings))
	for _, rd := range readings {
		if id, ok := locNumberID(rd["location_id"]); ok {
			byID[id] = rd
		}
	}
	for _, loc := range locations {
		rd := byID[locRowID(loc)]
		for _, k := range mapReadingCols {
			loc[k] = rd[k]
		}
	}
}

// locNumberID reads location_id of a reading: int32 from the database, float64 through JSON.
func locNumberID(v any) (int, bool) {
	switch x := v.(type) {
	case int32:
		return int(x), true
	case float64:
		return int(x), true
	}
	return 0, false
}

// point: live weather + place name for any clicked point on the map.
func (l *locRoutes) point(w http.ResponseWriter, r *http.Request) error {
	lat, lon := locQueryNumber(r, "lat"), locQueryNumber(r, "lon")
	if err := locCheckLatLon(lat, lon, "Invalid lat", "Invalid lon"); err != nil {
		return err
	}
	var (
		current map[string]any
		place   *openmeteo.Place
		waves   *openmeteo.Waves
	)
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		current, err = openmeteo.FetchCurrent(ctx, lat, lon)
		return err
	})
	g.Go(func() error { place = openmeteo.ReverseGeocode(ctx, lat, lon); return nil })
	g.Go(func() error { waves = openmeteo.FetchCurrentWaves(ctx, lat, lon); return nil })
	if err := g.Wait(); err != nil {
		return locUpstream(err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"latitude":  lat,
		"longitude": lon,
		"place":     place,
		"current":   current,
		"waves":     waves,
	})
	return nil
}
