package handlers

// Notifications API (port of notifications.ts routes), mounted at /notifications: the notification
// history behind the bell, the notification settings and the user's alert rules. The checker itself
// lives in internal/notify.

import (
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/notify"
	"openmeteo-server/internal/notify/store"
	"openmeteo-server/internal/ramus"
	"openmeteo-server/internal/zone"
)

// RegisterNotifications mounts the notification routes at /notifications.
func RegisterNotifications(mux *http.ServeMux, db *pgxpool.Pool) {
	Mount(mux, "/notifications", notifRouter(db))
}

type notifAPI struct{ db *pgxpool.Pool }

func notifRouter(db *pgxpool.Pool) http.Handler {
	a := &notifAPI{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", handle(a.list))
	mux.HandleFunc("POST /{$}", handle(a.create))
	mux.HandleFunc("POST /read-all", handle(a.readAll))
	mux.HandleFunc("POST /check", handle(a.check))
	mux.HandleFunc("DELETE /{$}", handle(a.deleteAll))
	mux.HandleFunc("GET /settings", handle(a.getSettings))
	mux.HandleFunc("PUT /settings", handle(a.putSettings))
	mux.HandleFunc("GET /rules", handle(a.listRules))
	mux.HandleFunc("POST /rules", handle(a.createRule))
	mux.HandleFunc("PATCH /rules/{id}", handle(a.updateRule))
	mux.HandleFunc("DELETE /rules/{id}", handle(a.deleteRule))
	mux.HandleFunc("POST /{id}/read", handle(a.markRead))
	mux.HandleFunc("DELETE /{id}", handle(a.remove))
	return mux
}

// --- Validation ---------------------------------------------------------------------------------

func notifParseID(v string) (int64, error) {
	id, ok := parseIntPrefix(v)
	if !ok {
		return 0, badRequest("Invalid id")
	}
	return id, nil
}

// notifIsInteger is Number.isInteger(x) for a decoded JSON value.
func notifIsInteger(v any) bool {
	f, ok := v.(float64)
	return ok && !math.IsInf(f, 0) && math.Trunc(f) == f
}

// notifIntParam passes an integral JSON number to an integer column (out-of-range values stay
// float64, which the driver refuses, as PostgreSQL refuses them from node-pg).
func notifIntParam(v any) any {
	f, ok := v.(float64)
	if !ok {
		return v
	}
	if f >= -(1<<53) && f <= 1<<53 {
		return int64(f)
	}
	return f
}

// notifField is one validated rule field, kept in the order parseRule adds them.
type notifField struct {
	key   string
	value any
}

type notifRule []notifField

func (r notifRule) get(key string) (any, bool) {
	for _, f := range r {
		if f.key == key {
			return f.value, true
		}
	}
	return nil, false
}

func (r notifRule) getOr(key string, def any) any {
	if v, ok := r.get(key); ok && v != nil {
		return v
	}
	return def
}

// notifAllowed is the metric table of a scope ("" = any scope: METRICS, ZONE_METRICS, ASSET_METRICS
// merged), as the list of keys in Object.keys order.
func notifAllowed(scope string) []string {
	switch scope {
	case "zones":
		return zone.MetricOrder
	case "assets":
		return ramus.AssetMetricOrder
	case "cities":
		return notify.MetricOrder
	}
	out := slices.Clone(notify.MetricOrder)
	for _, list := range [][]string{zone.MetricOrder, ramus.AssetMetricOrder} {
		for _, k := range list {
			if !slices.Contains(out, k) {
				out = append(out, k)
			}
		}
	}
	return out
}

// notifParseRule is parseRule: validates a rule body; partial = PATCH (only the given fields).
func notifParseRule(body map[string]any, partial bool) (notifRule, error) {
	var out notifRule
	add := func(k string, v any) { out = append(out, notifField{k, v}) }

	if v, ok := body["name"]; !partial || ok {
		s, isStr := v.(string)
		if !isStr || fenceTrim(s) == "" {
			return nil, badRequest("name is required")
		}
		add("name", store.SliceUTF16(fenceTrim(s), 80))
	}
	scope := ""
	if v, ok := body["scope"]; ok {
		s, _ := v.(string)
		if s != "cities" && s != "zones" && s != "assets" {
			return nil, badRequest("scope must be cities, zones or assets")
		}
		add("scope", s)
		scope = s
	} else if !partial {
		scope = "cities"
	}
	// When editing without the scope, accept either kind of metric (the stored scope decides at check time).
	allowed := notifAllowed(scope)
	if v, ok := body["metric"]; !partial || ok {
		s, isStr := v.(string)
		if !isStr || !slices.Contains(allowed, s) {
			label := scope
			if label == "" {
				label = "this rule"
			}
			return nil, badRequest("metric for %s must be one of %s", label, strings.Join(allowed, ", "))
		}
		add("metric", s)
	}
	if v, ok := body["fence_id"]; ok {
		if v != nil && !notifIsInteger(v) {
			return nil, badRequest("fence_id must be a zone id or null")
		}
		add("fence_id", notifIntParam(v))
	}
	if v, ok := body["asset_id"]; ok {
		if _, isStr := v.(string); v != nil && !isStr {
			return nil, badRequest("asset_id must be an asset id or null")
		}
		add("asset_id", v)
	}
	if v, ok := body["op"]; ok {
		if v != ">=" && v != "<=" {
			return nil, badRequest("op must be >= or <=")
		}
		add("op", v)
	}
	if v, ok := body["threshold"]; ok {
		t := locNumberAny(v, true)
		if !locFinite(t) {
			return nil, badRequest("threshold must be a number")
		}
		add("threshold", t)
	}
	if v, ok := body["location_id"]; ok {
		if v != nil && !notifIsInteger(v) {
			return nil, badRequest("location_id must be a city id or null")
		}
		add("location_id", notifIntParam(v))
	}
	if v, ok := body["hours_ahead"]; ok {
		h := locNumberAny(v, true)
		if !locFinite(h) || math.Trunc(h) != h || h < 1 || h > 168 {
			return nil, badRequest("hours_ahead must be 1–168")
		}
		add("hours_ahead", int64(h))
	}
	if v, ok := body["enabled"]; ok {
		add("enabled", fenceTruthy(v))
	}
	return out, nil
}

// --- Routes -------------------------------------------------------------------------------------

// GET /notifications?limit=&after= → { items (newest first), unread, latestId }
func (a *notifAPI) list(w http.ResponseWriter, r *http.Request) error {
	limit := locQueryNumber(r, "limit")
	if math.IsNaN(limit) || limit == 0 {
		limit = 50
	}
	limit = math.Min(200, math.Max(1, limit))
	after := locQueryNumber(r, "after")
	if math.IsNaN(after) {
		after = 0
	}
	items, err := queryMaps(r.Context(), a.db, `SELECT * FROM notifications WHERE id > $1 ORDER BY id DESC LIMIT $2`, after, limit)
	if err != nil {
		return err
	}
	var unread, latest int64
	if err := a.db.QueryRow(r.Context(),
		`SELECT COUNT(*) FILTER (WHERE read_at IS NULL)::int AS unread, COALESCE(MAX(id), 0)::int AS latest FROM notifications`,
	).Scan(&unread, &latest); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items, "unread": unread, "latestId": latest})
	return nil
}

var notifColorRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// POST /notifications: notifications raised in the browser (entering/leaving a geofence), kept in the
// same history.
func (a *notifAPI) create(w http.ResponseWriter, r *http.Request) error {
	b, err := locBody(r)
	if err != nil {
		return err
	}
	if b["kind"] != "geofence" {
		return badRequest("Only geofence notifications can be posted")
	}
	title, ok := b["title"].(string)
	if !ok || fenceTrim(title) == "" {
		return badRequest("title is required")
	}
	num := func(v any) *float64 {
		if f, ok := v.(float64); ok && locFinite(f) {
			return &f
		}
		return nil
	}
	n := store.NewNotification{Kind: "geofence", Title: title, Lat: num(b["lat"]), Lon: num(b["lon"])}
	if s, ok := b["body"].(string); ok {
		n.Body = &s
	}
	if s, ok := b["color"].(string); ok && notifColorRE.MatchString(s) {
		n.Color = &s
	}
	if notifIsInteger(b["fence_id"]) {
		f := b["fence_id"].(float64)
		if f < math.MinInt32 || f > math.MaxInt32 {
			return httpError(http.StatusInternalServerError, "value \"%s\" is out of range for type integer", strconv.FormatFloat(f, 'f', -1, 64))
		}
		id := int(f)
		n.FenceID = &id
	}
	if err := store.InsertNotification(r.Context(), a.db, n); err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, map[string]any{"ok": true})
	return nil
}

func (a *notifAPI) readAll(w http.ResponseWriter, r *http.Request) error {
	tag, err := a.db.Exec(r.Context(), `UPDATE notifications SET read_at = now() WHERE read_at IS NULL`)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated": tag.RowsAffected()})
	return nil
}

// POST /notifications/check: run the checks now (e.g. right after a rule is added).
func (a *notifAPI) check(w http.ResponseWriter, r *http.Request) error {
	n, err := jobs().NotificationsCheck(r.Context(), a.db)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"created": n})
	return nil
}

func (a *notifAPI) deleteAll(w http.ResponseWriter, r *http.Request) error {
	tag, err := a.db.Exec(r.Context(), `DELETE FROM notifications`)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": tag.RowsAffected()})
	return nil
}

func (a *notifAPI) getSettings(w http.ResponseWriter, r *http.Request) error {
	s, err := store.LoadSettings(r.Context(), a.db)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, s)
	return nil
}

// notifStrings returns v as a list of strings when it is an array of strings.
func notifStrings(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, ok := x.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func (a *notifAPI) putSettings(w http.ResponseWriter, r *http.Request) error {
	b, err := locBody(r)
	if err != nil {
		return err
	}
	next, err := store.LoadSettings(r.Context(), a.db)
	if err != nil {
		return err
	}
	if v, ok := b["capCities"]; ok {
		next.CapCities = fenceTruthy(v)
	}
	if v, ok := b["shipAlertShips"]; ok {
		if v == "all" || v == "mine" {
			next.ShipAlertShips = store.ShipSelection{Mode: v.(string)}
		} else if ids, ok := notifStrings(v); ok && len(ids) <= 500 {
			next.ShipAlertShips = store.ShipSelection{Mode: "list", IDs: ids}
		} else {
			return badRequest(`shipAlertShips must be "all", "mine" or a list of ship ids`)
		}
	}
	if v, ok := b["shipAlertMutedKeys"]; ok {
		keys, ok := notifStrings(v)
		if !ok || len(keys) > 200 {
			return badRequest("shipAlertMutedKeys must be a list of alert types")
		}
		next.ShipAlertMutedKeys = keys
	}
	if v, ok := b["shipAlertMinLevel"]; ok {
		s, _ := v.(string)
		if v == nil || !slices.Contains([]string{"CRITICAL", "WARNING", "INFO", "off"}, s) {
			return badRequest("shipAlertMinLevel must be CRITICAL, WARNING, INFO or off")
		}
		next.ShipAlertMinLevel = s
	}
	if v, ok := b["capMinSeverity"]; ok {
		s, isStr := v.(string)
		if _, known := notify.SeverityColors[s]; !isStr || !known {
			return badRequest("capMinSeverity must be Extreme, Severe, Moderate or Minor")
		}
		next.CapMinSeverity = s
	}
	if err := store.SaveSettings(r.Context(), a.db, next); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, next)
	return nil
}

// ruleAssetNames sets asset_name (null when the rule has no asset or the asset has no name, as the
// former LEFT JOIN on ramus_assets_v gave).
func ruleAssetNames(rows []map[string]any, names map[string]string) {
	for _, row := range rows {
		row["asset_name"] = nil
		if id, ok := row["asset_id"].(string); ok {
			if n, ok := names[id]; ok {
				row["asset_name"] = n
			}
		}
	}
}

func (a *notifAPI) listRules(w http.ResponseWriter, r *http.Request) error {
	rows, err := queryMaps(r.Context(), a.db,
		`SELECT r.*, l.name AS location_name, g.name AS fence_name
		 FROM alert_rules r LEFT JOIN locations l ON l.id = r.location_id LEFT JOIN geofences g ON g.id = r.fence_id
		 ORDER BY r.created_at`)
	if err != nil {
		return err
	}
	ruleAssetNames(rows, assetNames(r.Context(), a.db))
	writeJSON(w, http.StatusOK, rows)
	return nil
}

func (a *notifAPI) createRule(w http.ResponseWriter, r *http.Request) error {
	body, err := locBody(r)
	if err != nil {
		return err
	}
	rule, err := notifParseRule(body, false)
	if err != nil {
		return err
	}
	scope := rule.getOr("scope", "cities")
	var locationID, fenceID, assetID any
	if scope == "cities" {
		locationID, _ = rule.get("location_id")
	}
	if scope == "zones" {
		fenceID, _ = rule.get("fence_id")
	}
	if scope == "assets" {
		assetID, _ = rule.get("asset_id")
	}
	name, _ := rule.get("name")
	metric, _ := rule.get("metric")
	row, err := queryMap(r.Context(), a.db,
		`INSERT INTO alert_rules (name, metric, op, threshold, location_id, hours_ahead, enabled, scope, fence_id, asset_id)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10) RETURNING *`,
		name, metric, rule.getOr("op", ">="), rule.getOr("threshold", 0.0), locationID, rule.getOr("hours_ahead", int64(24)),
		rule.getOr("enabled", true), scope, fenceID, assetID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, row)
	return nil
}

// notifForgetRule lets a changed or deleted rule be announced again.
func (a *notifAPI) notifForgetRule(r *http.Request, id int64) error {
	_, err := a.db.Exec(r.Context(), `DELETE FROM notify_seen WHERE key LIKE $1`, "rule:"+strconv.FormatInt(id, 10)+":%")
	return err
}

func (a *notifAPI) updateRule(w http.ResponseWriter, r *http.Request) error {
	id, err := notifParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	body, err := locBody(r)
	if err != nil {
		return err
	}
	rule, err := notifParseRule(body, true)
	if err != nil {
		return err
	}
	if len(rule) == 0 {
		return badRequest("Nothing to update")
	}
	sets := make([]string, len(rule))
	args := []any{id}
	for i, f := range rule {
		sets[i] = f.key + " = $" + strconv.Itoa(i+2)
		args = append(args, f.value)
	}
	row, err := queryMap(r.Context(), a.db, `UPDATE alert_rules SET `+strings.Join(sets, ", ")+` WHERE id = $1 RETURNING *`, args...)
	if err != nil {
		return err
	}
	if row == nil {
		return notFound("Rule not found")
	}
	// The condition changed: let it be announced again.
	if err := a.notifForgetRule(r, id); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, row)
	return nil
}

func (a *notifAPI) deleteRule(w http.ResponseWriter, r *http.Request) error {
	id, err := notifParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	tag, err := a.db.Exec(r.Context(), `DELETE FROM alert_rules WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return notFound("Rule not found")
	}
	if err := a.notifForgetRule(r, id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *notifAPI) markRead(w http.ResponseWriter, r *http.Request) error {
	id, err := notifParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := a.db.Exec(r.Context(), `UPDATE notifications SET read_at = COALESCE(read_at, now()) WHERE id = $1`, id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (a *notifAPI) remove(w http.ResponseWriter, r *http.Request) error {
	id, err := notifParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	if _, err := a.db.Exec(r.Context(), `DELETE FROM notifications WHERE id = $1`, id); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
