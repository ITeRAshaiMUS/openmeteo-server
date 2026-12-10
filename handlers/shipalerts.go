package handlers

// Ship alert routes (port of the router in server/src/ramus/shipAlerts.ts; /api/ship-alerts → /ship-alerts).
// The poller is ramus.StartShipAlertScheduler.

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify/store"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

type shipAlertsRoutes struct{ db *pgxpool.Pool }

// RegisterShipAlerts registers GET /ship-alerts and GET /ship-alerts/facets on mux.
func RegisterShipAlerts(mux *http.ServeMux, db *pgxpool.Pool) {
	sr := &shipAlertsRoutes{db: db}
	mux.HandleFunc("GET /ship-alerts", handle(sr.list))
	mux.HandleFunc("GET /ship-alerts/facets", handle(sr.facets))
}

// shipAlertsQuery is String(req.query[key]) for a present key (repeated keys are an array in
// Express, whose String() joins them with ","); present=false when missing.
func shipAlertsQuery(q url.Values, key string) (string, bool) {
	v, ok := q[key]
	if !ok {
		return "", false
	}
	return strings.Join(v, ","), true
}

// shipAlertsList: comma-separated, trimmed, empty entries dropped.
func shipAlertsList(s string) []string {
	out := []string{}
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

// shipAlertsWhere builds the WHERE clause and parameters of GET /ship-alerts, and returns the status.
func shipAlertsWhere(q url.Values) (status, whereSQL string, params []any) {
	status = "firing"
	if s, ok := shipAlertsQuery(q, "status"); ok {
		status = s
	}
	var where []string
	add := func(sql string, values ...any) {
		for _, v := range values {
			params = append(params, v)
			sql = strings.Replace(sql, "?", fmt.Sprintf("$%d", len(params)), 1)
		}
		where = append(where, sql)
	}
	if status != "all" {
		add("s.status = ?", status)
	}
	if v, _ := shipAlertsQuery(q, "asset"); v != "" {
		add("s.asset_id = ?", v)
	}
	if v, _ := shipAlertsQuery(q, "mine"); v == "1" {
		where = append(where, "s.asset_id IS NOT NULL")
	}
	lv, _ := shipAlertsQuery(q, "level")
	levels := shipAlertsList(lv)
	for i := range levels {
		levels[i] = strings.ToUpper(levels[i])
	}
	if len(levels) > 0 {
		add("s.level = ANY(?::text[])", levels)
	}
	kv, _ := shipAlertsQuery(q, "key")
	if keys := shipAlertsList(kv); len(keys) > 0 {
		add("s.alert_key = ANY(?::text[])", keys)
	}
	sv, _ := shipAlertsQuery(q, "ship")
	if ships := shipAlertsList(sv); len(ships) > 0 {
		add("s.client_id = ANY(?::text[])", ships)
	}
	// from/to select alerts active at any time in that range; unparsable dates are ignored.
	if v, _ := shipAlertsQuery(q, "from"); v != "" {
		if t, ok := ParseJSDate(v); ok {
			add("COALESCE(s.resolved_at, now()) >= ?", t)
		}
	}
	if v, _ := shipAlertsQuery(q, "to"); v != "" {
		if t, ok := ParseJSDate(v); ok {
			add("s.first_fired_at <= ?", t)
		}
	}
	if v, _ := shipAlertsQuery(q, "q"); v != "" {
		like := "%" + store.SliceUTF16(v, 80) + "%"
		add("(s.message ILIKE ? OR s.alert_key ILIKE ? OR s.client_id ILIKE ?)", like, like, like)
	}
	if len(where) > 0 {
		whereSQL = "WHERE " + strings.Join(where, " AND ")
	}
	return status, whereSQL, params
}

// shipAlertsIDs sends the BIGINT id as a string, as node-pg does.
func shipAlertsIDs(rows []map[string]any) {
	for _, row := range rows {
		if id, ok := row["id"].(int64); ok {
			row["id"] = fmt.Sprint(id)
		}
	}
}

// shipAlertsNames sets ship_name: the asset's display name, else client_id (asset names come from
// the collector, so this is done here rather than joined in SQL).
func shipAlertsNames(rows []map[string]any, names map[string]string) {
	for _, row := range rows {
		row["ship_name"] = row["client_id"]
		if id, ok := row["asset_id"].(string); ok {
			if n, ok := names[id]; ok {
				row["ship_name"] = n
			}
		}
	}
}

// shipFacetNames turns the per-ship rows (id, assets, mine, total, firing) into the facet entries:
// name is the greatest display name of the ship's assets (max() in SQL), else the ship id; ordered
// by mine first, then name (NULL last, as Postgres), then id so ties are stable.
func shipFacetNames(rows []map[string]any, names map[string]string) {
	for _, row := range rows {
		var name any
		var ids []string
		switch v := row["assets"].(type) {
		case []any:
			for _, id := range v {
				s, _ := id.(string)
				ids = append(ids, s)
			}
		case []string:
			ids = v
		}
		for _, id := range ids {
			if n, ok := names[id]; ok {
				if cur, ok := name.(string); !ok || geofence.CompareNames(n, cur) > 0 {
					name = n
				}
			}
		}
		if name == nil {
			name = row["id"]
		}
		delete(row, "assets")
		row["name"] = name
	}
	str := func(v any) string { s, _ := v.(string); return s }
	slices.SortStableFunc(rows, func(a, b map[string]any) int {
		if ma, mb := a["mine"] == true, b["mine"] == true; ma != mb {
			if ma {
				return -1
			}
			return 1
		}
		if na, nb := a["name"] == nil, b["name"] == nil; na != nb {
			if na {
				return 1
			}
			return -1
		}
		if d := geofence.CompareNames(str(a["name"]), str(b["name"])); d != 0 {
			return d
		}
		return strings.Compare(str(a["id"]), str(b["id"]))
	})
}

// GET /ship-alerts?status=firing|resolved|all&level=CRITICAL,WARNING&key=ONAC_OFF&ship=citra55&mine=1
//
//	&from=<date>&to=<date>&q=<text>&limit=&offset=
//
// Stored ship alerts, most severe/newest first.
func (sr *shipAlertsRoutes) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	status, whereSQL, params := shipAlertsWhere(q)
	lim, _ := shipAlertsQuery(q, "limit")
	off, _ := shipAlertsQuery(q, "offset")
	limit := toInt(lim, 50, 1, 500)
	offset := toInt(off, 0, 0, 1_000_000)
	order := ""
	if status == "firing" {
		order = "CASE s.level WHEN 'CRITICAL' THEN 0 WHEN 'WARNING' THEN 1 ELSE 2 END,"
	}
	var items []map[string]any
	var total int
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		items, err = queryMaps(ctx, sr.db, fmt.Sprintf(
			`SELECT s.* FROM ship_alerts s
			 %s
			 ORDER BY %s s.last_fired_at DESC, s.id DESC
			 LIMIT %d OFFSET %d`, whereSQL, order, limit, offset), params...)
		return
	})
	g.Go(func() error {
		return sr.db.QueryRow(ctx, `SELECT count(*)::int AS n FROM ship_alerts s `+whereSQL, params...).Scan(&total)
	})
	if err := g.Wait(); err != nil {
		return err
	}
	shipAlertsIDs(items)
	shipAlertsNames(items, assetNames(r.Context(), sr.db))
	lastSync, lastError := jobs().ShipAlertsState(r.Context())
	var source *string
	if u := config.Get().ShipAlerts.URL; u != "" {
		source = &u
	}
	writeJSON(w, http.StatusOK, struct {
		Items     []map[string]any `json:"items"`
		Total     int              `json:"total"`
		LastSync  *string          `json:"lastSync"`
		LastError *string          `json:"lastError"`
		Source    *string          `json:"source"`
	}{items, total, lastSync, lastError, source})
	return nil
}

// GET /ship-alerts/facets: the ships and alert types seen so far (for filter pickers).
func (sr *shipAlertsRoutes) facets(w http.ResponseWriter, r *http.Request) error {
	var ships, keys []map[string]any
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		ships, err = queryMaps(ctx, sr.db,
			`SELECT client_id AS id, array_agg(DISTINCT asset_id) FILTER (WHERE asset_id IS NOT NULL) AS assets,
			        bool_or(asset_id IS NOT NULL) AS mine,
			        count(*)::int AS total, count(*) FILTER (WHERE status = 'firing')::int AS firing
			 FROM ship_alerts GROUP BY client_id`)
		return
	})
	g.Go(func() (err error) {
		keys, err = queryMaps(ctx, sr.db,
			`SELECT alert_key AS key, (array_agg(message ORDER BY last_fired_at DESC))[1] AS example,
			        (array_agg(level ORDER BY last_fired_at DESC))[1] AS level, count(*)::int AS total
			 FROM ship_alerts GROUP BY alert_key ORDER BY alert_key`)
		return
	})
	if err := g.Wait(); err != nil {
		return err
	}
	shipFacetNames(ships, assetNames(r.Context(), sr.db))
	writeJSON(w, http.StatusOK, struct {
		Ships []map[string]any `json:"ships"`
		Keys  []map[string]any `json:"keys"`
	}{ships, keys})
	return nil
}
