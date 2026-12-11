package voyage

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/geo"
)

const (
	courseSpan  = 10 * time.Minute // the course is the movement over this long
	courseMinNm = 0.1              // less than this is GPS noise
	cellDeg     = 0.5              // weather_snapshots grid
	knPerKmh    = 1 / 1.852
)

// features is voyage_points.features; null = unknown. There is no current: it is not collected.
type features struct {
	SOG        *float64 `json:"sog"`
	SOG15      *float64 `json:"sog_15"` // mean over the last 15 minutes
	SOG60      *float64 `json:"sog_60"`
	RPM        *float64 `json:"rpm"`
	Course     *float64 `json:"course"`
	WindKn     *float64 `json:"wind_kn"`
	WindHeadKn *float64 `json:"wind_head_kn"` // positive = from ahead
	GustKn     *float64 `json:"gust_kn"`
	WaveM      *float64 `json:"wave_m"`
	WaveHeadM  *float64 `json:"wave_head_m"` // positive = from ahead
	HourLocal  int      `json:"hour_local"`
	AssetID    string   `json:"asset_id"`
	Route      *string  `json:"route"`
}

// weather is the sea weather at a place and hour; directions are where it comes from.
type weather struct {
	windKn, windDir, gustKn, waveM, waveDir *float64
}

// writeVoyagePoints replaces the training points of an arrived voyage. pts are its good points from
// departure to arrival, in time order.
func writeVoyagePoints(ctx context.Context, tx pgx.Tx, v Voyage, pts []Point) error {
	if v.To == nil || v.Arrive == nil {
		return errors.New("writeVoyagePoints: the voyage has not arrived")
	}
	route, err := loadRoute(ctx, tx, v.From.PortKey, v.To.PortKey)
	if err != nil {
		return err
	}
	wx, err := loadWeather(ctx, tx, v.AssetID, pts)
	if err != nil {
		return err
	}
	var name *string
	if v.From.PortKey != "" && v.To.PortKey != "" {
		s := v.From.PortKey + ">" + v.To.PortKey
		name = &s
	}

	var onRoute *progress
	if route != nil {
		onRoute = &progress{route: route}
	}
	rows := make([][]any, len(pts))
	for i, p := range pts {
		f := pointFeatures(pts, i, wx.at(p))
		f.AssetID, f.Route = v.AssetID, name
		data, err := json.Marshal(f)
		if err != nil {
			return err
		}
		var dist *float64
		if onRoute != nil {
			dist = onRoute.toGo(p)
		}
		rows[i] = []any{v.ID, p.Time, dist, v.Arrive.Sub(p.Time).Minutes(), json.RawMessage(data)}
	}

	if _, err := tx.Exec(ctx, `DELETE FROM collection.voyage_points WHERE voyage_id = $1`, v.ID); err != nil {
		return err
	}
	_, err = tx.CopyFrom(ctx, pgx.Identifier{"collection", "voyage_points"},
		[]string{"voyage_id", "ts", "dist_to_go_nm", "time_to_go_min", "features"}, pgx.CopyFromRows(rows))
	return err
}

// pointFeatures is the features of pts[i], without asset and route.
func pointFeatures(pts []Point, i int, w weather) features {
	p := pts[i]
	course := courseAt(pts, i)
	return features{
		SOG: clean(p.SOG), SOG15: clean(meanSOG(pts, i, 15*time.Minute)), SOG60: clean(meanSOG(pts, i, time.Hour)),
		RPM: clean(p.RPM), Course: clean(course),
		WindKn: clean(w.windKn), WindHeadKn: clean(ahead(w.windKn, w.windDir, course)), GustKn: clean(w.gustKn),
		WaveM: clean(w.waveM), WaveHeadM: clean(ahead(w.waveM, w.waveDir, course)),
		HourLocal: p.Time.UTC().Add(time.Duration(utcOffset(p.Lon)) * time.Hour).Hour(),
	}
}

// clean rounds v to 3 decimals; NaN and infinity (not valid JSON) become unknown.
func clean(v *float64) *float64 {
	if !finite(v) {
		return nil
	}
	r := math.Round(*v*1000) / 1000
	return &r
}

func finite(v *float64) bool { return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) }

// meanSOG is the mean speed over the span up to and including pts[i].
func meanSOG(pts []Point, i int, span time.Duration) *float64 {
	sum, n := 0.0, 0
	for j := i; j >= 0 && pts[i].Time.Sub(pts[j].Time) < span; j-- {
		if finite(pts[j].SOG) {
			sum += *pts[j].SOG
			n++
		}
	}
	if n == 0 {
		return nil
	}
	sum /= float64(n)
	return &sum
}

// courseAt is the direction the ship moved in up to pts[i] (RAMUS sends no course).
func courseAt(pts []Point, i int) *float64 {
	j := i
	for j > 0 && pts[i].Time.Sub(pts[j-1].Time) <= courseSpan {
		j--
	}
	a, b := pts[j], pts[i]
	if geo.HaversineKm(a.Lat, a.Lon, b.Lat, b.Lon)/geo.KmPerNm < courseMinNm {
		return nil
	}
	c := geo.InitialBearing(a.Lat, a.Lon, b.Lat, b.Lon)
	return &c
}

// ahead is the part of v, coming from dir, that meets a ship on this course head on.
func ahead(v, dir, course *float64) *float64 {
	if v == nil || dir == nil || course == nil {
		return nil
	}
	x := *v * math.Cos((*dir-*course)*math.Pi/180)
	return &x
}

// utcOffset is Indonesian time (WIB, WITA, WIT) by longitude: an approximation, as the real zones
// follow province borders.
func utcOffset(lon float64) int {
	switch {
	case lon < 114.5:
		return 7
	case lon < 126:
		return 8
	}
	return 9
}

// --- Weather ------------------------------------------------------------------------------------

func hourOf(t time.Time) time.Time { return t.UTC().Round(time.Hour) }

// cell is a weather_snapshots row: grid point and hour.
type cell struct {
	lat, lon float64
	hour     int64
}

// corner is a grid point near a position, and its share in the blend.
type corner struct{ lat, lon, w float64 }

func corners(lat, lon float64) [4]corner {
	la, lo := math.Floor(lat/cellDeg)*cellDeg, math.Floor(lon/cellDeg)*cellDeg
	y, x := (lat-la)/cellDeg, (lon-lo)/cellDeg
	return [4]corner{
		{la, lo, (1 - y) * (1 - x)},
		{la, lo + cellDeg, (1 - y) * x},
		{la + cellDeg, lo, y * (1 - x)},
		{la + cellDeg, lo + cellDeg, y * x},
	}
}

// voyageWeather is the stored weather of a voyage.
type voyageWeather struct {
	asset map[int64]weather // asset_weather, by hour
	grid  map[cell]weather  // weather_snapshots, for the other hours
}

func (x voyageWeather) at(p Point) weather {
	hour := hourOf(p.Time).Unix()
	if w, ok := x.asset[hour]; ok {
		return w
	}
	return blend(corners(p.Lat, p.Lon), hour, x.grid)
}

// blend is the weather between four grid points, closer ones counting more; a point without a value
// (waves on land) leaves its share to the others.
func blend(cs [4]corner, hour int64, grid map[cell]weather) weather {
	mean := func(get func(weather) *float64) *float64 {
		sum, total := 0.0, 0.0
		for _, c := range cs {
			if v := get(grid[cell{c.lat, c.lon, hour}]); v != nil {
				sum += *v * c.w
				total += c.w
			}
		}
		if total == 0 {
			return nil
		}
		sum /= total
		return &sum
	}
	// Averaged as vectors: between 350 and 10 degrees lies 0, not 180.
	direction := func(get func(weather) *float64) *float64 {
		x, y := 0.0, 0.0
		for _, c := range cs {
			if d := get(grid[cell{c.lat, c.lon, hour}]); d != nil {
				x += math.Sin(*d*math.Pi/180) * c.w
				y += math.Cos(*d*math.Pi/180) * c.w
			}
		}
		if math.Hypot(x, y) < 1e-9 {
			return nil
		}
		d := math.Mod(math.Atan2(x, y)*180/math.Pi+360, 360)
		return &d
	}
	return weather{
		windKn:  mean(func(w weather) *float64 { return w.windKn }),
		windDir: direction(func(w weather) *float64 { return w.windDir }),
		gustKn:  mean(func(w weather) *float64 { return w.gustKn }),
		waveM:   mean(func(w weather) *float64 { return w.waveM }),
		waveDir: direction(func(w weather) *float64 { return w.waveDir }),
	}
}

// loadWeather reads the weather of every hour of pts: as stored for the asset, or else from the map
// grid around it.
func loadWeather(ctx context.Context, q querier, assetID string, pts []Point) (voyageWeather, error) {
	x := voyageWeather{asset: map[int64]weather{}, grid: map[cell]weather{}}
	if len(pts) == 0 {
		return x, nil
	}
	first, last := hourOf(pts[0].Time), hourOf(pts[len(pts)-1].Time)
	var hour time.Time
	var w weather
	into := []any{&hour, &w.windKn, &w.windDir, &w.gustKn, &w.waveM, &w.waveDir}

	// Already in knots.
	rows, err := q.Query(ctx,
		`SELECT time, wind_speed_10m::float8, wind_direction_10m::float8, wind_gusts_10m::float8,
		        wave_height::float8, wave_direction::float8
		 FROM asset_weather
		 WHERE asset_id = $1 AND time BETWEEN $2 AND $3
		   AND (wind_speed_10m IS NOT NULL OR wave_height IS NOT NULL)`, assetID, first, last)
	if err != nil {
		return x, err
	}
	// pgx allocates the pointers anew for every row.
	if _, err := pgx.ForEachRow(rows, into, func() error {
		x.asset[hour.Unix()] = w
		return nil
	}); err != nil {
		return x, err
	}

	var lats, lons []float64
	var hours []time.Time
	seen := map[cell]bool{}
	for _, p := range pts {
		h := hourOf(p.Time)
		if _, ok := x.asset[h.Unix()]; ok {
			continue
		}
		for _, c := range corners(p.Lat, p.Lon) {
			if k := (cell{c.lat, c.lon, h.Unix()}); !seen[k] {
				seen[k] = true
				lats, lons, hours = append(lats, c.lat), append(lons, c.lon), append(hours, h)
			}
		}
	}
	if len(hours) == 0 {
		return x, nil
	}
	// The time range lets TimescaleDB skip the other chunks.
	rows, err = q.Query(ctx,
		`SELECT s.lat, s.lon, s.valid_ts, s.wind_speed::float8, s.wind_dir::float8, s.wind_gust::float8,
		        s.wave_height::float8, s.wave_dir::float8
		 FROM unnest($1::float8[], $2::float8[], $3::timestamptz[]) AS c(lat, lon, ts)
		 JOIN collection.weather_snapshots s ON s.lat = c.lat AND s.lon = c.lon AND s.valid_ts = c.ts
		 WHERE s.valid_ts BETWEEN $4 AND $5`, lats, lons, hours, first, last)
	if err != nil {
		return x, err
	}
	var lat, lon float64
	_, err = pgx.ForEachRow(rows, append([]any{&lat, &lon}, into...), func() error {
		g := w
		g.windKn, g.gustKn = toKn(w.windKn), toKn(w.gustKn)
		x.grid[cell{lat, lon, hour.Unix()}] = g
		return nil
	})
	return x, err
}

func toKn(kmh *float64) *float64 {
	if kmh == nil {
		return nil
	}
	kn := *kmh * knPerKmh
	return &kn
}
