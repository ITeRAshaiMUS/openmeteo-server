// Package geofence is the domain side of geofences.ts: zones drawn on the map (polygons or circles),
// checked against active CAP alerts, tracked cities and watched assets. The geometry itself lives in
// internal/geo; this package loads fences and alerts and combines them.
package geofence

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"openmeteo-server/internal/cap"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/openmeteo"
)

// CheckAssetFences is set by the RAMUS fence watcher (ramus/fenceWatch.ts checkAssetFences). The zones
// API runs it after a zone's watch settings or shape change, so the zone shows who is inside straight
// away. Nil means no watcher (nothing runs).
var CheckAssetFences func(ctx context.Context, db *pgxpool.Pool) error

// Limits for drawn zones.
const (
	MaxPoints   = 500
	MaxRadiusKm = 3000
	// DefaultColor is the colour of a zone created without one.
	DefaultColor = "#38bdf8"
)

// JSTime marshals like a JavaScript Date in JSON (toISOString: UTC, milliseconds, "Z"), as node-pg
// rows do.
type JSTime time.Time

func (t JSTime) MarshalJSON() ([]byte, error) {
	return json.Marshal(openmeteo.ISOString(time.Time(t)))
}

// Time returns the time.Time.
func (t JSTime) Time() time.Time { return time.Time(t) }

// Fence is a geofences row (GeofenceRow), with the JSON keys and column order of `SELECT *`.
type Fence struct {
	ID       int          `json:"id"`
	Name     string       `json:"name"`
	Kind     string       `json:"kind"` // "polygon" | "circle"
	Points   []geo.LatLon `json:"points"`
	RadiusKm *float64     `json:"radius_km"`
	Color    string       `json:"color"`
	Visible  bool         `json:"visible"`
	Notify   bool         `json:"notify"`
	AreaKm2  float64      `json:"area_km2"`
	// Timestamps of the row.
	CreatedAt JSTime `json:"created_at"`
	UpdatedAt JSTime `json:"updated_at"`
	// Announce assets entering/leaving; WatchAssetIDs nil/empty = every asset.
	WatchAssets   bool     `json:"watch_assets"`
	WatchAssetIDs []string `json:"watch_asset_ids"`
	// Imported port/anchorage this zone belongs to (nil = drawn by you).
	PortID *int `json:"port_id"`
	// Shown on the Geofences page and checked like your own zones (ports start unlisted).
	Listed bool `json:"listed"`
}

// ToShape is the fence geometry for internal/geo.
func (f Fence) ToShape() geo.Shape {
	return geo.Shape{Kind: f.Kind, Points: f.Points, RadiusKm: f.RadiusKm}
}

// Columns is the column list matching Fence / ScanFence, for SELECT and RETURNING.
const Columns = `id, name, kind, points, radius_km, color, visible, notify, area_km2, created_at, updated_at,
	watch_assets, watch_asset_ids, port_id, listed`

// ScanFence scans one row selected with Columns.
func ScanFence(row pgx.CollectableRow) (Fence, error) {
	var f Fence
	var points []byte
	var radius *float64
	var portID *int32
	err := row.Scan(&f.ID, &f.Name, &f.Kind, &points, &radius, &f.Color, &f.Visible, &f.Notify, &f.AreaKm2,
		(*time.Time)(&f.CreatedAt), (*time.Time)(&f.UpdatedAt), &f.WatchAssets, &f.WatchAssetIDs, &portID, &f.Listed)
	if err != nil {
		return f, err
	}
	f.RadiusKm = radius
	if portID != nil {
		p := int(*portID)
		f.PortID = &p
	}
	if err := json.Unmarshal(points, &f.Points); err != nil {
		return f, err
	}
	if f.Points == nil {
		f.Points = []geo.LatLon{}
	}
	return f, nil
}

// Query runs `SELECT Columns FROM geofences <rest>` (rest: WHERE / ORDER BY ...); never nil.
func Query(ctx context.Context, db *pgxpool.Pool, rest string, args ...any) ([]Fence, error) {
	rows, err := db.Query(ctx, `SELECT `+Columns+` FROM geofences `+rest, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, ScanFence)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []Fence{}
	}
	return list, nil
}

// Listed is `SELECT * FROM geofences WHERE listed ORDER BY created_at` (the Geofences page).
func Listed(ctx context.Context, db *pgxpool.Pool) ([]Fence, error) {
	return Query(ctx, db, `WHERE listed ORDER BY created_at`)
}

// AreaKm2 is ringAreaKm2(fenceRing(shape)).
func AreaKm2(s geo.Shape) float64 { return geo.RingAreaKm2(geo.FenceRing(s)) }

// ContainsPoint is fenceContainsPoint: is (lat, lon) inside the fence?
func (f Fence) ContainsPoint(lat, lon float64) bool {
	return geo.FenceContainsPoint(f.ToShape(), lat, lon)
}

// --- Active CAP alerts ---------------------------------------------------------------------------

// ActiveAlert is a CAP alert in force with mapped areas. JSON is publicAlert (without the rings).
type ActiveAlert struct {
	ID         int     `json:"id"`
	Event      *string `json:"event"`
	Headline   *string `json:"headline"`
	Severity   *string `json:"severity"`
	Urgency    *string `json:"urgency"`
	SenderName *string `json:"sender_name"`
	FeedID     string  `json:"feed_id"`
	Onset      *JSTime `json:"onset"`
	Effective  *JSTime `json:"effective"`
	Expires    *JSTime `json:"expires"`
	// Outer rings of the alert's areas, [lon, lat].
	Rings [][]geo.XY `json:"-"`
}

// LoadActiveAlerts returns the CAP alerts in force at `at` (monitored countries + GDACS) that have
// mapped areas.
func LoadActiveAlerts(ctx context.Context, db *pgxpool.Pool, at time.Time) ([]ActiveAlert, error) {
	countries, err := cap.SelectedCountries(ctx, db)
	if err != nil {
		return nil, err
	}
	if countries == nil {
		countries = []string{}
	}
	rows, err := db.Query(ctx,
		`SELECT id, event, headline, severity, urgency, sender_name, feed_id, onset, effective, expires, geometry
		 FROM cap_alerts
		 WHERE superseded_by IS NULL AND NOT cancelled AND status = 'Actual' AND geometry IS NOT NULL
		   AND feed_id IN (SELECT id FROM cap_feeds WHERE country IS NULL OR country = ANY($2::text[]))
		   AND COALESCE(onset, effective, sent) <= $1::timestamptz + interval '6 hours'
		   AND COALESCE(expires, sent + interval '2 days') > $1::timestamptz`,
		at, countries)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (ActiveAlert, error) {
		var a ActiveAlert
		var onset, effective, expires *time.Time
		var geometry []byte
		if err := row.Scan(&a.ID, &a.Event, &a.Headline, &a.Severity, &a.Urgency, &a.SenderName, &a.FeedID,
			&onset, &effective, &expires, &geometry); err != nil {
			return a, err
		}
		a.Onset, a.Effective, a.Expires = (*JSTime)(onset), (*JSTime)(effective), (*JSTime)(expires)
		a.Rings = OuterRings(geometry)
		return a, nil
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []ActiveAlert{}
	}
	return list, nil
}

// OuterRings takes a stored MultiPolygon geometry and returns each polygon's outer ring that has at
// least 3 points (geometry.coordinates.map(poly => poly[0]).filter(r => r && r.length >= 3)).
func OuterRings(geometry []byte) [][]geo.XY {
	out := [][]geo.XY{}
	var g struct {
		Coordinates []json.RawMessage `json:"coordinates"`
	}
	if len(geometry) == 0 || json.Unmarshal(geometry, &g) != nil {
		return out
	}
	for _, poly := range g.Coordinates {
		var rings []json.RawMessage
		if json.Unmarshal(poly, &rings) != nil || len(rings) == 0 {
			continue
		}
		var ring []geo.XY
		if json.Unmarshal(rings[0], &ring) != nil || len(ring) < 3 {
			continue
		}
		out = append(out, ring)
	}
	return out
}

// AlertsInFence returns the alerts whose areas overlap the fence, most severe first (stable).
func AlertsInFence(f geo.Shape, alerts []ActiveAlert) []ActiveAlert {
	ring := geo.FenceRing(f)
	box := geo.BBox(ring)
	out := []ActiveAlert{}
	for _, a := range alerts {
		for _, r := range a.Rings {
			if geo.OverlapsWrapped(ring, box, r) {
				out = append(out, a)
				break
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return geo.SeverityRank(out[i].Severity) < geo.SeverityRank(out[j].Severity) })
	return out
}

// AlertCovers reports whether an alert's area covers a point.
func AlertCovers(a ActiveAlert, lat, lon float64) bool { return geo.RingsCoverPoint(a.Rings, lat, lon) }

// --- Status ---------------------------------------------------------------------------------------

// LocationRef is a tracked city inside a zone.
type LocationRef struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

// AssetInside is a watched asset inside a zone at the last check.
type AssetInside struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Since JSTime `json:"since"`
}

// named fills Name from names, falling back to the asset id.
func (a AssetInside) named(names map[string]string) AssetInside {
	a.Name = a.ID
	if n, ok := names[a.ID]; ok {
		a.Name = n
	}
	return a
}

// compareInside: by name, then asset id.
func compareInside(a, b AssetInside) int {
	if d := CompareNames(a.Name, b.Name); d != 0 {
		return d
	}
	return strings.Compare(a.ID, b.ID)
}

// FenceStatus is one entry of GET /geofences/status.
type FenceStatus struct {
	ID        int           `json:"id"`
	Alerts    []ActiveAlert `json:"alerts"`
	Worst     *string       `json:"worst"`
	Locations []LocationRef `json:"locations"`
	// Watched assets inside the zone at the last check.
	Assets []AssetInside `json:"assets"`
}

// Status is the GET /geofences/status response.
type Status struct {
	At     string        `json:"at"`
	Fences []FenceStatus `json:"fences"`
}

type location struct {
	id       int
	name     string
	lat, lon float64
}

// CompareNames orders display names like Postgres ORDER BY on text under a linguistic collation
// (case-insensitive first, then case; ties broken bytewise so the order is total). Names now come
// from the collector, so sorting by them happens in Go.
func CompareNames(a, b string) int {
	if d := collate.New(language.Und).CompareString(a, b); d != 0 {
		return d
	}
	return strings.Compare(a, b)
}

// LoadStatus computes, for each listed geofence, the active CAP alerts (monitored countries + GDACS)
// whose areas overlap it, the tracked cities inside it and the watched assets inside it. names maps
// asset_id → display name (an asset without one shows its id).
func LoadStatus(ctx context.Context, db *pgxpool.Pool, at time.Time, names map[string]string) (Status, error) {
	fences, err := Listed(ctx, db)
	if err != nil {
		return Status{}, err
	}
	alerts, err := LoadActiveAlerts(ctx, db, at)
	if err != nil {
		return Status{}, err
	}
	rows, err := db.Query(ctx, `SELECT id, name, latitude, longitude FROM locations`)
	if err != nil {
		return Status{}, err
	}
	locations, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (location, error) {
		var l location
		err := row.Scan(&l.id, &l.name, &l.lat, &l.lon)
		return l, err
	})
	if err != nil {
		return Status{}, err
	}
	rows, err = db.Query(ctx,
		`SELECT s.fence_id, s.asset_id AS id, s.since
		 FROM asset_fence_state s JOIN geofences g ON g.id = s.fence_id AND g.watch_assets
		 WHERE s.inside`)
	if err != nil {
		return Status{}, err
	}
	type assetRow struct {
		fenceID int
		AssetInside
	}
	assets, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (assetRow, error) {
		var a assetRow
		err := row.Scan(&a.fenceID, &a.ID, (*time.Time)(&a.Since))
		return a, err
	})
	if err != nil {
		return Status{}, err
	}
	for i := range assets {
		assets[i].AssetInside = assets[i].AssetInside.named(names)
	}
	slices.SortStableFunc(assets, func(a, b assetRow) int { return compareInside(a.AssetInside, b.AssetInside) })

	out := Status{At: openmeteo.ISOString(at), Fences: make([]FenceStatus, 0, len(fences))}
	for _, f := range fences {
		shape := f.ToShape()
		st := FenceStatus{ID: f.ID, Alerts: AlertsInFence(shape, alerts), Locations: []LocationRef{}, Assets: []AssetInside{}}
		if len(st.Alerts) > 0 {
			st.Worst = st.Alerts[0].Severity
		}
		for _, l := range locations {
			if geo.FenceContainsPoint(shape, l.lat, l.lon) {
				st.Locations = append(st.Locations, LocationRef{ID: l.id, Name: l.name})
			}
		}
		for _, a := range assets {
			if a.fenceID == f.ID {
				st.Assets = append(st.Assets, a.AssetInside)
			}
		}
		out.Fences = append(out.Fences, st)
	}
	return out, nil
}
