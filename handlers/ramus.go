package handlers

// RAMUS routes (port of server/src/ramus/routes.ts; /api/ramus → /ramus).

// The collection data (assets, sync state, telemetry, asset weather) is read through readerFor;
// timestamps arrive as Date JSON (toISOString), as node-pg + JSON.stringify send them.

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"strings"
	"time"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/svcclient"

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
// Read API errors pass through: writeError answers them with the collector's status (or 502).
func ramusFail(err error) error {
	var he *HTTPError
	var se *svcclient.StatusError
	var ue *svcclient.UnavailableError
	if err == nil || errors.As(err, &he) || errors.As(err, &se) || errors.As(err, &ue) {
		return err
	}
	log.Printf("ramus: %v", err)
	return &HTTPError{Status: http.StatusInternalServerError, Message: err.Error()}
}

// GET /ramus/status: whether ingest is on, quota, recent runs and per-asset sync state.
func (rr *ramusRoutes) status(w http.ResponseWriter, r *http.Request) error {
	syncState, err := readerFor(rr.db).RamusStatus(r.Context())
	if err != nil {
		return ramusFail(err)
	}
	st, err := jobs().RamusState(r.Context())
	if err != nil {
		log.Printf("ramus status: %v", err) // still answer from the DB, as not running
	}
	var usage any
	if st.LastUsage != nil {
		usage = st.LastUsage
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"enabled":         st.Enabled,
		"running":         st.Running,
		"intervalMinutes": st.IntervalMinutes,
		"resolution":      st.Resolution,
		"timezone":        st.Timezone,
		"retentionDays":   st.RetentionDays,
		"usage":           usage,
		"assets":          syncState.Assets,
		"runs":            syncState.Runs,
	})
	return nil
}

// POST /ramus/sync: start a run now (also refreshes assets/devices and quota).
func (rr *ramusRoutes) sync(w http.ResponseWriter, r *http.Request) error {
	started, err := jobs().RamusSync(r.Context(), rr.db)
	if err != nil {
		return err
	}
	if !started {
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
// Positions come from the Read API; the firing ship alerts are backend data, merged by asset_id.
func (rr *ramusRoutes) assets(w http.ResponseWriter, r *http.Request) error {
	atp, err := toDate(r.URL.Query().Get("at"))
	if err != nil {
		return err
	}
	at := time.Now()
	if atp != nil {
		at = *atp
	}
	var rows []map[string]any
	var alerts map[string]any
	g, gctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		rows, err = readerFor(rr.db).RamusPositions(gctx, at)
		return
	})
	g.Go(func() (err error) {
		alerts, err = rr.firingAlerts(gctx)
		return
	})
	if err := g.Wait(); err != nil {
		return ramusFail(err)
	}
	writeJSON(w, http.StatusOK, ramusAssetsOut(rows, alerts))
	return nil
}

// firingAlerts maps asset_id → its firing ship alerts as a JSON array, worst first (the same
// json_agg the position query had as a subselect, so `since` keeps PostgreSQL's time format).
func (rr *ramusRoutes) firingAlerts(ctx context.Context) (map[string]any, error) {
	rows, err := queryMaps(ctx, rr.db,
		`SELECT s.asset_id, json_agg(json_build_object('level', s.level, 'message', s.message, 'key', s.alert_key, 'since', s.first_fired_at)
		         ORDER BY CASE s.level WHEN 'CRITICAL' THEN 0 WHEN 'WARNING' THEN 1 ELSE 2 END, s.last_fired_at DESC) AS alerts
		 FROM ship_alerts s WHERE s.status = 'firing' AND s.asset_id IS NOT NULL
		 GROUP BY s.asset_id`)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(rows))
	for _, row := range rows {
		if id, ok := row["asset_id"].(string); ok {
			out[id] = row["alerts"]
		}
	}
	return out, nil
}

// ramusAssetsOut turns the position rows (with "fixes": last two GPS fixes, newest first) into
// the /ramus/assets answer: alerts merged (default []), position, speed and heading added.
func ramusAssetsOut(rows []map[string]any, alerts map[string]any) []map[string]any {
	out := make([]map[string]any, 0, len(rows))
	for _, a := range rows {
		id, _ := a["asset_id"].(string)
		if al, ok := alerts[id]; ok && al != nil {
			a["alerts"] = al
		} else {
			a["alerts"] = []any{}
		}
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
	return out
}

// GET /ramus/assets/{id}: asset, its devices, and the latest reading of each section.
func (rr *ramusRoutes) asset(w http.ResponseWriter, r *http.Request) error {
	a, err := readerFor(rr.db).RamusAsset(r.Context(), r.PathValue("id"))
	if err != nil {
		return ramusFail(err)
	}
	if a == nil {
		return notFound("Asset not found")
	}
	out := a.Asset
	out["devices"] = a.Devices
	out["latest"] = a.Latest
	out["sections"] = a.Sections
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
	rows, err := readerFor(rr.db).RamusReadings(r.Context(), r.PathValue("id"), sections, from, to, limit)
	if err != nil {
		return ramusFail(err)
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
	rows, err := readerFor(rr.db).RamusTrack(r.Context(), r.PathValue("id"), from, to)
	if err != nil {
		return ramusFail(err)
	}
	writeJSON(w, http.StatusOK, rows)
	return nil
}
