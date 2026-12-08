package handlers

// RAMUS routes (port of server/src/ramus/routes.ts; /api/ramus → /ramus).

import (
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/ramus"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

type ramusRoutes struct{ db *pgxpool.Pool }

// RegisterRamus registers /ramus/status, POST /ramus/sync and /ramus/assets* on mux.
func RegisterRamus(mux *http.ServeMux, db *pgxpool.Pool) {
	rr := &ramusRoutes{db: db}
	mux.HandleFunc("GET /ramus/status", handle(rr.status))
	mux.HandleFunc("POST /ramus/sync", handle(rr.sync))
	mux.HandleFunc("GET /ramus/assets", handle(rr.assets))
	mux.HandleFunc("GET /ramus/assets/{id}", handle(rr.asset))
	mux.HandleFunc("GET /ramus/assets/{id}/readings", handle(rr.readings))
	mux.HandleFunc("GET /ramus/assets/{id}/track", handle(rr.track))
}

// ramusFail keeps the message of a non-HTTP error, as the TS error handler answers 500 {"error": err.message}.
func ramusFail(err error) error {
	var he *HTTPError
	if err == nil || errors.As(err, &he) {
		return err
	}
	log.Printf("ramus: %v", err)
	return &HTTPError{Status: http.StatusInternalServerError, Message: err.Error()}
}

// ramusISO turns timestamp columns into Date JSON (toISOString), as node-pg + JSON.stringify do.
func ramusISO(rows []map[string]any) []map[string]any {
	for _, row := range rows {
		for k, v := range row {
			if t, ok := v.(time.Time); ok {
				row[k] = openmeteo.ISOString(t)
			}
		}
	}
	return rows
}

func (rr *ramusRoutes) queryRows(r *http.Request, sql string, args ...any) ([]map[string]any, error) {
	rows, err := queryMaps(r.Context(), rr.db, sql, args...)
	if err != nil {
		return nil, ramusFail(err)
	}
	return ramusISO(rows), nil
}

// GET /ramus/status: whether ingest is on, quota, recent runs and per-asset sync state.
func (rr *ramusRoutes) status(w http.ResponseWriter, r *http.Request) error {
	var runs, state []map[string]any
	g, _ := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		runs, err = rr.queryRows(r, `SELECT * FROM ramus_runs ORDER BY id DESC LIMIT 20`)
		return
	})
	g.Go(func() (err error) {
		state, err = rr.queryRows(r,
			`SELECT a.asset_id, a.name, a.active, s.last_time, s.last_run_at, s.last_status, s.last_error, s.cooldown_until
			 FROM ramus_assets_v a LEFT JOIN ramus_sync_state s USING (asset_id)
			 ORDER BY a.name NULLS LAST, a.asset_id`)
		return
	})
	if err := g.Wait(); err != nil {
		return err
	}
	cfg := config.Get().Ramus
	var usage any
	if u := ramus.LastUsage(); u != nil {
		usage = u
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":         cfg.Token != "" && cfg.IntervalMinutes > 0,
		"running":         ramus.Running(),
		"intervalMinutes": cfg.IntervalMinutes,
		"resolution":      cfg.Resolution,
		"timezone":        cfg.Timezone,
		"retentionDays":   cfg.RetentionDays,
		"usage":           usage,
		"assets":          state,
		"runs":            runs,
	})
	return nil
}

// POST /ramus/sync: start a run now (also refreshes assets/devices and quota).
func (rr *ramusRoutes) sync(w http.ResponseWriter, r *http.Request) error {
	if config.Get().Ramus.Token == "" {
		return badRequest("RAMUS_API_TOKEN is not set")
	}
	if !ramus.StartSync(rr.db) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "A RAMUS ingest run is already in progress"})
		return nil
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": true})
	return nil
}

// ramusNum: v == null || v === "" || !isFinite(Number(v)) ? null : Number(v). present=false is undefined.
func ramusNum(v any, present bool) *float64 {
	if !present || v == nil {
		return nil
	}
	var f float64
	switch x := v.(type) {
	case string:
		if x == "" {
			return nil
		}
		f = locJSNumber(x)
	case float64:
		f = x
	case bool:
		if x {
			f = 1
		}
	case []any:
		switch {
		case len(x) == 0:
			f = 0
		case len(x) == 1 && x[0] == nil:
			f = 0
		case len(x) == 1:
			if s, ok := x[0].(string); ok {
				f = locJSNumber(s)
			} else if n, ok := x[0].(float64); ok {
				f = n
			} else {
				return nil
			}
		default:
			return nil
		}
	default:
		return nil
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	return &f
}

// ramusFix is one element of the "fixes" JSON array: {time, data}.
func ramusFix(fixes any, i int) (t any, data map[string]any, ok bool) {
	list, _ := fixes.([]any)
	if i >= len(list) {
		return nil, nil, false
	}
	m, _ := list[i].(map[string]any)
	if m == nil {
		return nil, nil, false
	}
	data, _ = m["data"].(map[string]any)
	if data == nil {
		data = map[string]any{}
	}
	return m["time"], data, true
}

// ramusField is cur?.data.<key> (present=false when cur or the key is missing).
func ramusField(data map[string]any, key string) (any, bool) {
	if data == nil {
		return nil, false
	}
	v, ok := data[key]
	return v, ok
}

// GET /ramus/assets?at=: every asset with its GPS position at `at` (latest at or before it;
// default now) and a heading: from the GPS data if it has one, otherwise from the previous fix.
func (rr *ramusRoutes) assets(w http.ResponseWriter, r *http.Request) error {
	atp, err := toDate(r.URL.Query().Get("at"))
	if err != nil {
		return err
	}
	at := time.Now()
	if atp != nil {
		at = *atp
	}
	rows, err := rr.queryRows(r,
		`SELECT a.asset_id, a.name, a.status, a.active, a.asset_type, a.asset_category, a.company_name, a.device_count,
		        g.fixes, to_jsonb(w) - 'asset_id' AS weather,
		        (SELECT COALESCE(json_agg(json_build_object('level', s.level, 'message', s.message, 'key', s.alert_key, 'since', s.first_fired_at)
		                 ORDER BY CASE s.level WHEN 'CRITICAL' THEN 0 WHEN 'WARNING' THEN 1 ELSE 2 END, s.last_fired_at DESC), '[]'::json)
		         FROM ship_alerts s WHERE s.asset_id = a.asset_id AND s.status = 'firing') AS alerts
		 FROM ramus_assets_v a
		 LEFT JOIN LATERAL (
		   SELECT json_agg(json_build_object('time', time, 'data', data) ORDER BY time DESC) AS fixes
		   FROM (
		     SELECT time, data FROM ramus_readings r
		     WHERE r.asset_id = a.asset_id AND r.section = 'gps' AND r.data ? 'latitude' AND r.time <= $1
		     ORDER BY time DESC LIMIT 2
		   ) last2
		 ) g ON true
		 LEFT JOIN LATERAL (
		   SELECT * FROM asset_weather aw WHERE aw.asset_id = a.asset_id AND aw.time <= $1
		   ORDER BY aw.time DESC LIMIT 1
		 ) w ON true
		 ORDER BY a.name NULLS LAST, a.asset_id`,
		at)
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		fixes := a["fixes"]
		delete(a, "fixes")
		curTime, cur, hasCur := ramusFix(fixes, 0)
		_, prev, _ := ramusFix(fixes, 1)

		lat := ramusNum(ramusField(cur, "latitude"))
		lon := ramusNum(ramusField(cur, "longitude"))
		// cur?.data.heading ?? cur?.data.course ?? cur?.data.cog
		var hv any // all nullish → null (num gives null either way)
		for _, k := range []string{"heading", "course", "cog"} {
			if v, _ := ramusField(cur, k); v != nil {
				hv = v
				break
			}
		}
		heading := ramusNum(hv, true)
		pLat := ramusNum(ramusField(prev, "latitude"))
		pLon := ramusNum(ramusField(prev, "longitude"))
		if heading == nil && lat != nil && lon != nil && pLat != nil && pLon != nil && (*pLat != *lat || *pLon != *lon) {
			h := geo.JSRound(geo.InitialBearing(*pLat, *pLon, *lat, *lon))
			heading = &h
		}
		speed := ramusNum(ramusField(cur, "speed"))

		var positionTime, gps any
		if hasCur {
			positionTime = curTime
			gps = cur
		}
		a["position_time"] = positionTime
		a["latitude"] = lat
		a["longitude"] = lon
		a["speed"] = speed
		a["heading"] = heading
		a["gps"] = gps
		out = append(out, a)
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// GET /ramus/assets/{id}: asset, its devices, and the latest reading of each section.
func (rr *ramusRoutes) asset(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	assets, err := rr.queryRows(r, `SELECT * FROM ramus_assets_v WHERE asset_id = $1`, id)
	if err != nil {
		return err
	}
	if len(assets) == 0 {
		return notFound("Asset not found")
	}
	var devices, latest, sections []map[string]any
	g, _ := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		devices, err = rr.queryRows(r, `SELECT * FROM ramus_devices WHERE asset_id = $1 ORDER BY device_type_name, name`, id)
		return
	})
	g.Go(func() (err error) {
		latest, err = rr.queryRows(r,
			`SELECT DISTINCT ON (section) section, time, data FROM ramus_readings WHERE asset_id = $1 ORDER BY section, time DESC`, id)
		return
	})
	g.Go(func() (err error) {
		sections, err = rr.queryRows(r,
			`SELECT section, count(*)::int AS rows, min(time) AS first, max(time) AS last
			 FROM ramus_readings WHERE asset_id = $1 GROUP BY section ORDER BY section`, id)
		return
	})
	if err := g.Wait(); err != nil {
		return err
	}
	out := assets[0]
	out["devices"] = devices
	out["latest"] = latest
	out["sections"] = sections
	writeJSON(w, http.StatusOK, out)
	return nil
}

// ramusRange reads ?from=&to= (default: the 24 hours before `to`, which defaults to now).
func ramusRange(r *http.Request) (from, to time.Time, err error) {
	q := r.URL.Query()
	tp, err := toDate(q.Get("to"))
	if err != nil {
		return
	}
	to = time.Now()
	if tp != nil {
		to = *tp
	}
	fp, err := toDate(q.Get("from"))
	if err != nil {
		return
	}
	from = to.Add(-24 * time.Hour)
	if fp != nil {
		from = *fp
	}
	return
}

// GET /ramus/assets/{id}/readings?section=gps,rpm&from=&to=&limit=
// Stored telemetry, oldest first. Defaults to the last 24 hours, every section.
func (rr *ramusRoutes) readings(w http.ResponseWriter, r *http.Request) error {
	from, to, err := ramusRange(r)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	limit := toInt(q.Get("limit"), 5000, 1, 50000)
	sections := []string{}
	for _, s := range strings.Split(strings.Join(q["section"], ","), ",") {
		if s = strings.TrimSpace(s); s != "" {
			sections = append(sections, s)
		}
	}
	rows, err := rr.queryRows(r,
		`SELECT section, time, data FROM ramus_readings
		 WHERE asset_id = $1 AND time BETWEEN $2 AND $3 AND (cardinality($4::text[]) = 0 OR section = ANY($4::text[]))
		 ORDER BY time, section LIMIT $5`,
		r.PathValue("id"), from, to, sections, limit)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}

// GET /ramus/assets/{id}/track?from=&to=: GPS points, oldest first (default last 24 hours).
func (rr *ramusRoutes) track(w http.ResponseWriter, r *http.Request) error {
	from, to, err := ramusRange(r)
	if err != nil {
		return err
	}
	rows, err := rr.queryRows(r,
		`SELECT time, (data->>'latitude')::float8 AS latitude, (data->>'longitude')::float8 AS longitude,
		        (data->>'speed')::float8 AS speed
		 FROM ramus_readings
		 WHERE asset_id = $1 AND section = 'gps' AND time BETWEEN $2 AND $3
		   AND data ? 'latitude' AND data ? 'longitude'
		 ORDER BY time LIMIT 50000`,
		r.PathValue("id"), from, to)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}
