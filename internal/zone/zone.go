// Package zone is zoneConditions.ts: forecast conditions inside a geofence (wind, waves, sea level,
// weather), from the stored map grid (internal/field).
//
// The grid points inside the zone are sampled at the finest resolution that keeps the count
// reasonable. Zones smaller than a grid cell are sampled at their own centre and edge instead.
package zone

import (
	"context"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geo"
)

// MaxPoints is the most grid points sampled for one zone (MAX_POINTS).
const MaxPoints = 80

// Metric is one ZONE_METRICS entry: the field_points series it reads, and how it is shown.
type Metric struct {
	Field field.SeriesType `json:"field"`
	Label string           `json:"label"`
	Unit  string           `json:"unit"`
}

// Metrics is ZONE_METRICS. Weather code 95–99 = thunderstorm; checked as "code ≥ 95".
var Metrics = map[string]Metric{
	"wind_speed_10m":       {Field: field.Wind, Label: "Wind", Unit: "km/h"},
	"wave_height":          {Field: field.Waves, Label: "Waves", Unit: "m"},
	"sea_level":            {Field: field.SeaLevel, Label: "Sea level", Unit: "m"},
	"precipitation":        {Field: field.Precipitation, Label: "Rain", Unit: "mm/h"},
	"temperature_2m":       {Field: field.Temperature2m, Label: "Temperature", Unit: "°C"},
	"apparent_temperature": {Field: field.ApparentTemperature, Label: "Feels like", Unit: "°C"},
	"relative_humidity_2m": {Field: field.RelativeHumidity2m, Label: "Humidity", Unit: "%"},
	"thunderstorm":         {Field: field.WeatherCode, Label: "Thunderstorm", Unit: ""},
}

// MetricOrder is Object.keys(ZONE_METRICS).
var MetricOrder = []string{"wind_speed_10m", "wave_height", "sea_level", "precipitation", "temperature_2m",
	"apparent_temperature", "relative_humidity_2m", "thunderstorm"}

// GridPoints is zoneGridPoints: the grid points ([lat, lon]) to sample for a zone. Longitudes may run
// past ±180 for a zone across the antimeridian (the field loader wraps them).
func GridPoints(f geo.Shape) []geo.LatLon {
	b := geo.FenceBounds(f)
	for _, step := range field.Steps {
		lat0 := math.Ceil((b.South+90)/step)*step - 90
		lon0 := math.Ceil((b.West+180)/step)*step - 180
		nLat := math.Floor((b.North-lat0)/step) + 1
		nLon := math.Floor((b.East-lon0)/step) + 1
		if nLat*nLon > MaxPoints*4 {
			continue // too many candidates: try a coarser grid
		}
		inside := []geo.LatLon{}
		for i := 0; float64(i) < nLat; i++ {
			for j := 0; float64(j) < nLon; j++ {
				lat := lat0 + float64(i)*step
				lon := lon0 + float64(j)*step
				if geo.FenceContainsPoint(f, lat, lon) {
					inside = append(inside, geo.LatLon{lat, lon})
				}
			}
		}
		if len(inside) == 0 {
			break // smaller than a grid cell
		}
		if len(inside) <= MaxPoints {
			return inside
		}
	}
	// Small zone: its centre plus points on its edge (circle: 8 around; polygon: its corners).
	// Rounded to 0.01° so repeated checks reuse the same stored points.
	var edge []geo.LatLon
	if f.Kind == "circle" {
		var r float64
		if f.RadiusKm != nil {
			r = *f.RadiusKm
		}
		for _, brg := range []float64{0, 45, 90, 135, 180, 225, 270, 315} {
			edge = append(edge, geo.Destination(f.Points[0], brg, r))
		}
	} else {
		edge = f.Points[:min(12, len(f.Points))]
	}
	r2 := func(p geo.LatLon) geo.LatLon {
		return geo.LatLon{geo.JSRound(p[0]*100) / 100, geo.JSRound(p[1]*100) / 100}
	}
	// p.join() treats -0 and 0 alike, as float map keys (==) do.
	seen := map[geo.LatLon]bool{}
	out := []geo.LatLon{}
	for _, p := range append([]geo.LatLon{geo.FenceCentre(f)}, edge...) {
		p = r2(p)
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// Hit is ZoneHit: when a rule is first met, and its most extreme value while met (when and where).
type Hit struct {
	First    time.Time
	Peak     float64
	PeakTime time.Time
	PeakAt   geo.LatLon
}

// SeriesLoader loads the hourly series of grid points (field.LoadFieldSeries, which may fetch and
// store missing points).
type SeriesLoader = func(ctx context.Context, db *pgxpool.Pool, t field.SeriesType, points []field.Point) ([]field.PointSeries, error)

// loadSeries and now are replaced in tests.
var (
	loadSeries SeriesLoader = field.LoadFieldSeries
	now                     = time.Now
)

// SetSeriesLoader replaces how RuleHit loads grid series. The alert service (MODE=alerts) sets the
// collector's POST /field/series, so it never fetches Open-Meteo or writes field_points itself.
// Call it at startup, before any check runs.
func SetSeriesLoader(l SeriesLoader) { loadSeries = l }

// RuleHit is zoneRuleHit: check a zone against "metric op threshold" over the next `hours`. Any
// sampled point counts. Returns (nil, false) when not met or the metric is unknown, and noData=true
// when the zone has no data for this metric (e.g. waves on land).
func RuleHit(ctx context.Context, db *pgxpool.Pool, f geo.Shape, metric, op string, threshold float64, hours float64) (hit *Hit, noData bool, err error) {
	m, ok := Metrics[metric]
	if !ok {
		return nil, false, nil
	}
	if metric == "thunderstorm" {
		op = ">="
		threshold = 95
	}
	cells := GridPoints(f)
	points := make([]field.Point, len(cells))
	for i, c := range cells {
		points[i] = field.Point{Lat: c[0], Lon: c[1]}
	}
	series, err := loadSeries(ctx, db, m.Field, points)
	if err != nil {
		return nil, false, err
	}
	if len(series) == 0 {
		return nil, true, nil
	}
	from := math.Floor(float64(now().UnixMilli())/3_600_000) * 3600
	to := from + hours*3600
	return HitFromSeries(series, op, threshold, from, to), false, nil
}

// jsDate is new Date(seconds * 1000) (whole milliseconds).
func jsDate(sec float64) time.Time { return time.UnixMilli(int64(math.Trunc(sec * 1000))).UTC() }

// HitFromSeries is the scan of zoneRuleHit over loaded series for hours t with from <= t < to
// (unix seconds). Returns nil when the rule is never met.
func HitFromSeries(series []field.PointSeries, op string, threshold, from, to float64) *Hit {
	var hit *Hit
	var firstMS float64
	ge := op == ">="
	for _, s := range series {
		for h, vp := range s.Values {
			t := s.Start + float64(h)*3600
			if t < from || t >= to {
				continue
			}
			if vp == nil {
				continue
			}
			v := *vp
			if ge && v < threshold || !ge && v > threshold {
				continue
			}
			if hit == nil {
				hit = &Hit{First: jsDate(t), Peak: v, PeakTime: jsDate(t), PeakAt: geo.LatLon{s.Lat, s.Lon}}
				firstMS = float64(hit.First.UnixMilli())
				continue
			}
			if t*1000 < firstMS {
				hit.First = jsDate(t)
				firstMS = float64(hit.First.UnixMilli())
			}
			if ge && v > hit.Peak || !ge && v < hit.Peak {
				hit.Peak = v
				hit.PeakTime = jsDate(t)
				hit.PeakAt = geo.LatLon{s.Lat, s.Lon}
			}
		}
	}
	return hit
}
