package voyage

// Helpers for the learned ETA (internal/etalearn): the same zones, routes and weather the voyage
// builder uses, so live predictions see what the training points saw.

import (
	"context"
	"math"
	"time"

	"openmeteo-server/internal/geo"
)

// Querier is a *pgxpool.Pool or a pgx.Tx.
type Querier = querier

// LoadPoints reads the good points of an asset with from <= ts <= to, in time order.
func LoadPoints(ctx context.Context, q Querier, assetID string, from, to time.Time) ([]Point, error) {
	return loadPoints(ctx, q, assetID, from, to)
}

// ZoneMatch is the port or anchorage a position lies in (or is nearest to).
type ZoneMatch struct {
	Key, Name, Kind string
	Lat, Lon        float64
	DistanceKm      float64 // 0 = inside
}

// FindZone is the zone containing lat/lon (by the builder's priority), else the nearest zone centre
// within maxKm; nil when there is none.
func FindZone(ctx context.Context, q Querier, lat, lon, maxKm float64) (*ZoneMatch, error) {
	zones, err := loadZones(ctx, q)
	if err != nil {
		return nil, err
	}
	zones = byPriority(zones)
	if i := findZone(zones, lat, lon); i != noZone {
		z := zones[i]
		return &ZoneMatch{z.Key, z.Name, z.Kind, z.Lat, z.Lon, 0}, nil
	}
	best, bestKm := -1, math.Inf(1)
	for i, z := range zones {
		if d := geo.HaversineKm(lat, lon, z.Lat, z.Lon); d < bestKm {
			best, bestKm = i, d
		}
	}
	if best < 0 || bestKm > maxKm {
		return nil, nil
	}
	z := zones[best]
	return &ZoneMatch{z.Key, z.Name, z.Kind, z.Lat, z.Lon, bestKm}, nil
}

// RouteLengthNm is the length of the stored reference route of a port pair; nil when there is none.
func RouteLengthNm(ctx context.Context, q Querier, fromKey, toKey string) (*float64, error) {
	r, err := loadRoute(ctx, q, fromKey, toKey)
	if err != nil || r == nil {
		return nil, err
	}
	l := r.length()
	return &l, nil
}

// DistToGo follows pts (a voyage's points so far, in time order) along the stored reference route of
// fromKey>toKey and returns the distance left from the last one; nil without a route or off it.
func DistToGo(ctx context.Context, q Querier, fromKey, toKey string, pts []Point) (*float64, error) {
	r, err := loadRoute(ctx, q, fromKey, toKey)
	if err != nil || r == nil || len(pts) == 0 {
		return nil, err
	}
	g := &progress{route: r}
	var left *float64
	for _, p := range pts {
		left = g.toGo(p)
	}
	return left, nil
}

// SeaState is the weather met by the last of a vessel's points, as voyage_points.features has it.
type SeaState struct {
	Course     *float64 // degrees, from the last 10 minutes of movement
	SOG15      *float64
	SOG60      *float64
	WindKn     *float64
	WindHeadKn *float64 // positive = from ahead
	WaveM      *float64
	WaveHeadM  *float64
}

// SeaStateAt is the sea state of the last of pts (in time order, the last hour or so is enough), from
// the asset's weather or the stored grid.
func SeaStateAt(ctx context.Context, q Querier, assetID string, pts []Point) (SeaState, error) {
	if len(pts) == 0 {
		return SeaState{}, nil
	}
	last := pts[len(pts)-1:]
	wx, err := loadWeather(ctx, q, assetID, last)
	if err != nil {
		return SeaState{}, err
	}
	f := pointFeatures(pts, len(pts)-1, wx.at(last[0]))
	return SeaState{Course: f.Course, SOG15: f.SOG15, SOG60: f.SOG60, WindKn: f.WindKn,
		WindHeadKn: f.WindHeadKn, WaveM: f.WaveM, WaveHeadM: f.WaveHeadM}, nil
}
