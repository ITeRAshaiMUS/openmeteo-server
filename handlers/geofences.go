package handlers

// Geofences API (port of geofences.ts), mounted at /geofences: zones drawn on the map (polygons or
// circles), checked against active CAP alerts, tracked cities and watched assets.

import (
	"context"
	"fmt"
	"log"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/geofence"
	"openmeteo-server/internal/notify/store"
)

// RegisterGeofences mounts the zone routes at /geofences.
func RegisterGeofences(mux *http.ServeMux, db *pgxpool.Pool) {
	Mount(mux, "/geofences", fenceRouter(db))
}

type fenceAPI struct{ db *pgxpool.Pool }

func fenceRouter(db *pgxpool.Pool) http.Handler {
	a := &fenceAPI{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", handle(a.list))
	mux.HandleFunc("POST /{$}", handle(a.create))
	mux.HandleFunc("GET /status", handle(a.status))
	mux.HandleFunc("PATCH /{id}", handle(a.update))
	mux.HandleFunc("GET /{id}/log", handle(a.zoneLog))
	mux.HandleFunc("DELETE /{id}", handle(a.remove))
	return mux
}

// --- Validation ---------------------------------------------------------------------------------

var fenceColorRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// fenceTruthy is JavaScript Boolean(x) for a decoded JSON value.
func fenceTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case float64:
		return x != 0 && !math.IsNaN(x)
	case string:
		return x != ""
	}
	return true // arrays and objects
}

// fenceTrim is String.prototype.trim (Unicode white space except U+0085, plus the BOM).
func fenceTrim(s string) string {
	return strings.TrimFunc(s, func(r rune) bool { return (unicode.IsSpace(r) && r != 0x85) || r == 0xFEFF })
}

func fenceParseLatLon(p any, label string) (geo.LatLon, error) {
	arr, ok := p.([]any)
	if !ok || len(arr) != 2 {
		return geo.LatLon{}, badRequest("%s must be [lat, lon]", label)
	}
	lat := locNumberAny(arr[0], true)
	lon := locNumberAny(arr[1], true)
	if !locFinite(lat) || lat < -85 || lat > 85 {
		return geo.LatLon{}, badRequest("%s: invalid latitude", label)
	}
	if !locFinite(lon) || lon < -180 || lon > 180 {
		return geo.LatLon{}, badRequest("%s: invalid longitude", label)
	}
	return geo.LatLon{geo.JSRound(lat*1e6) / 1e6, geo.JSRound(lon*1e6) / 1e6}, nil
}

func fenceParseShape(body map[string]any) (geo.Shape, error) {
	kind, _ := body["kind"].(string)
	if kind != "polygon" && kind != "circle" {
		return geo.Shape{}, badRequest("kind must be polygon or circle")
	}
	points, ok := body["points"].([]any)
	if !ok {
		return geo.Shape{}, badRequest("points must be an array of [lat, lon]")
	}
	if kind == "circle" {
		if len(points) != 1 {
			return geo.Shape{}, badRequest("A circle needs exactly 1 point (its centre)")
		}
		rv, present := body["radius_km"]
		r := locNumberAny(rv, present)
		if !locFinite(r) || r < 0.05 || r > geofence.MaxRadiusKm {
			return geo.Shape{}, badRequest("radius_km must be 0.05–%d", geofence.MaxRadiusKm)
		}
		c, err := fenceParseLatLon(points[0], "Centre")
		if err != nil {
			return geo.Shape{}, err
		}
		radius := geo.JSRound(r*1000) / 1000
		return geo.Shape{Kind: kind, Points: []geo.LatLon{c}, RadiusKm: &radius}, nil
	}
	if len(points) < 3 {
		return geo.Shape{}, badRequest("A polygon needs at least 3 points")
	}
	if len(points) > geofence.MaxPoints {
		return geo.Shape{}, badRequest("At most %d points", geofence.MaxPoints)
	}
	out := make([]geo.LatLon, 0, len(points))
	for i, p := range points {
		ll, err := fenceParseLatLon(p, fmt.Sprintf("Point %d", i+1))
		if err != nil {
			return geo.Shape{}, err
		}
		out = append(out, ll)
	}
	return geo.Shape{Kind: kind, Points: out}, nil
}

func fenceParseName(v any) (string, error) {
	s, ok := v.(string)
	if !ok || fenceTrim(s) == "" {
		return "", badRequest("name is required")
	}
	return store.SliceUTF16(fenceTrim(s), 120), nil
}

func fenceParseColor(v any) (string, error) {
	s, ok := v.(string)
	if !ok || !fenceColorRE.MatchString(s) {
		return "", badRequest("color must be like #22c55e")
	}
	return strings.ToLower(s), nil
}

func fenceParseID(v string) (int64, error) {
	id, ok := parseIntPrefix(v)
	if !ok {
		return 0, badRequest("Invalid id")
	}
	return id, nil
}

// --- Routes -------------------------------------------------------------------------------------

// GET /geofences: the zones on your list.
func (a *fenceAPI) list(w http.ResponseWriter, r *http.Request) error {
	fences, err := geofence.Listed(r.Context(), a.db)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, fences)
	return nil
}

// POST /geofences {name, kind, points, radius_km?, color?, notify?}
func (a *fenceAPI) create(w http.ResponseWriter, r *http.Request) error {
	body, err := locBody(r)
	if err != nil {
		return err
	}
	shape, err := fenceParseShape(body)
	if err != nil {
		return err
	}
	name, err := fenceParseName(body["name"])
	if err != nil {
		return err
	}
	color := geofence.DefaultColor
	if v, ok := body["color"]; ok {
		if color, err = fenceParseColor(v); err != nil {
			return err
		}
	}
	notify := true
	if v, ok := body["notify"]; ok {
		notify = fenceTruthy(v)
	}
	f, err := geofence.Create(r.Context(), a.db, name, shape, color, notify)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, f)
	return nil
}

// PATCH /geofences/{id}: any of name, color, visible, notify, watch_assets, watch_asset_ids, or a new
// shape (kind + points [+ radius_km]).
func (a *fenceAPI) update(w http.ResponseWriter, r *http.Request) error {
	id, err := fenceParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	body, err := locBody(r)
	if err != nil {
		return err
	}
	var u geofence.Update
	if v, ok := body["name"]; ok {
		name, err := fenceParseName(v)
		if err != nil {
			return err
		}
		u.Name = &name
	}
	if v, ok := body["color"]; ok {
		color, err := fenceParseColor(v)
		if err != nil {
			return err
		}
		u.Color = &color
	}
	if v, ok := body["visible"]; ok {
		b := fenceTruthy(v)
		u.Visible = &b
	}
	if v, ok := body["notify"]; ok {
		b := fenceTruthy(v)
		u.Notify = &b
	}
	if v, ok := body["watch_assets"]; ok {
		b := fenceTruthy(v)
		u.WatchAssets = &b
	}
	if v, ok := body["watch_asset_ids"]; ok {
		var ids []string
		if v != nil {
			arr, isArr := v.([]any)
			valid := isArr && len(arr) <= 500
			for _, x := range arr {
				s, isStr := x.(string)
				if !isStr {
					valid = false
					break
				}
				ids = append(ids, s)
			}
			if !valid {
				return badRequest("watch_asset_ids must be a list of asset IDs or null")
			}
		}
		u.WatchAssetIDs = &struct{ Value []string }{ids}
	}
	_, hasPoints := body["points"]
	_, hasKind := body["kind"]
	_, hasRadius := body["radius_km"]
	if hasPoints || hasKind || hasRadius {
		shape, err := fenceParseShape(body)
		if err != nil {
			return err
		}
		u.Shape = &shape
	}
	if u.Empty() {
		return badRequest("Nothing to update")
	}
	f, found, err := geofence.Apply(r.Context(), a.db, id, u)
	if err != nil {
		return err
	}
	if !found {
		return notFound("Geofence not found")
	}
	// Watch settings or shape changed: start asset tracking afresh (no announcements for the change itself).
	if u.ResetsWatch() {
		if err := geofence.ResetWatch(r.Context(), a.db, id); err != nil {
			return err
		}
		// Work out who is inside now, so the zone shows it straight away (awaited; failures only logged).
		if check := geofence.CheckAssetFences; check != nil {
			if err := check(context.WithoutCancel(r.Context()), a.db); err != nil {
				log.Printf("[zones] %v", err)
			}
		}
	}
	writeJSON(w, http.StatusOK, f)
	return nil
}

// GET /geofences/{id}/log?kind=asset-fence,cap-fence&limit=&offset=
// Everything announced for one zone, newest first. The bell history keeps 60 days.
func (a *fenceAPI) zoneLog(w http.ResponseWriter, r *http.Request) error {
	id, err := fenceParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	q := r.URL.Query()
	kinds := []string{}
	// A repeated ?kind= arrives as an array in Express; String(array) joins it with commas.
	for _, k := range strings.Split(strings.Join(q["kind"], ","), ",") {
		if k = fenceTrim(k); k != "" {
			kinds = append(kinds, k)
		}
	}
	limit := toInt(q.Get("limit"), 50, 1, 500)
	offset := toInt(q.Get("offset"), 0, 0, 10_000_000)
	out, err := geofence.LoadLog(r.Context(), a.db, id, kinds, limit, offset)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

// DELETE /geofences/{id}: a port's zone goes back to the Ports layer instead of being deleted.
func (a *fenceAPI) remove(w http.ResponseWriter, r *http.Request) error {
	id, err := fenceParseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	found, err := geofence.Remove(r.Context(), a.db, id)
	if err != nil {
		return err
	}
	if !found {
		return notFound("Geofence not found")
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// GET /geofences/status?at=
// For each zone: the active CAP alerts (monitored countries + GDACS) whose areas overlap it, the
// tracked cities inside it and the watched assets inside it. Alerts that only name areas by code
// (no polygon) can't be placed.
func (a *fenceAPI) status(w http.ResponseWriter, r *http.Request) error {
	atp, err := toDate(r.URL.Query().Get("at"))
	if err != nil {
		return err
	}
	at := time.Now()
	if atp != nil {
		at = *atp
	}
	out, err := geofence.LoadStatus(r.Context(), a.db, at)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
