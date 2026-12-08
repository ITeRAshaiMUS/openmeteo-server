package ramus

// Weather for each asset, at the positions it actually reported, taken from the weather grid the app
// already stores for the map and geofences (field_points) — no separate Open-Meteo requests
// (port of ramus/weather.ts).
//
//   every ASSET_WEATHER_INTERVAL_MINUTES:
//     for each asset and hour in the last ASSET_WEATHER_LOOKBACK_HOURS that has a GPS fix:
//       take the asset's last position in that hour → read the 4 surrounding 0.5° grid points from
//       field_points → blend their values for that hour (closer points count more) → store in asset_weather.
//
// Grid points come from field.LoadFieldSeries, like geofence alerts: stored points are read from the
// database; a point that has never been stored is collected once by the shared grid collector.

import (
	"context"
	"fmt"
	"log"
	"math"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/sched"
)

const (
	awStep    = 0.5 // finest map grid
	awKmhToKn = 1 / 1.852
	// awMaxPoints: grid points per run at most (4 per distinct position); the rest next run.
	awMaxPoints = 400
)

type awScalar struct {
	col    string
	typ    field.SeriesType
	factor float64
}

type awVector struct {
	col, dirCol string
	typ         field.SeriesType
	factor      float64
}

// asset_weather column ← grid series (scalar values, blended)
var awScalars = []awScalar{
	{"temperature_2m", field.Temperature2m, 1},
	{"apparent_temperature", field.ApparentTemperature, 1},
	{"relative_humidity_2m", field.RelativeHumidity2m, 1},
	{"precipitation", field.Precipitation, 1},
	{"cloud_cover", field.CloudCover, 1},
	{"pressure_msl", field.PressureMSL, 1},
	{"visibility", field.Visibility, 1},
	{"wind_gusts_10m", field.WindGusts10m, awKmhToKn},
	{"sea_level_height_msl", field.SeaLevel, 1},
}

// columns (speed, direction) ← grid series with a direction (blended as vectors)
var awVectors = []awVector{
	{"wind_speed_10m", "wind_direction_10m", field.Wind, awKmhToKn},
	{"wave_height", "wave_direction", field.Waves, 1},
}

// awColumns: scalar columns, then each vector's (speed, direction), then weather_code (last).
var awColumns = func() []string {
	var cols []string
	for _, s := range awScalars {
		cols = append(cols, s.col)
	}
	for _, v := range awVectors {
		cols = append(cols, v.col, v.dirCol)
	}
	return append(cols, "weather_code")
}()

// awTypes: the series loaded per run, in the TS Set order.
var awTypes = func() []field.SeriesType {
	var out []field.SeriesType
	seen := map[field.SeriesType]bool{}
	add := func(t field.SeriesType) {
		if !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	for _, s := range awScalars {
		add(s.typ)
	}
	for _, v := range awVectors {
		add(v.typ)
	}
	add(field.WeatherCode)
	return out
}()

type awNeed struct {
	AssetID string
	Hour    time.Time
	Lat     float64
	Lon     float64
}

var awRunning atomic.Bool

func awLookbackParam(h float64) any {
	if h == math.Trunc(h) && math.Abs(h) < 1<<53 {
		return int64(h)
	}
	return h
}

// awFindNeeded: (asset, hour) pairs with a GPS fix that have no weather yet, or whose weather was
// taken before the hour ended.
func awFindNeeded(ctx context.Context, db *pgxpool.Pool) ([]awNeed, error) {
	rows, err := db.Query(ctx,
		`WITH fixes AS (
		   SELECT DISTINCT ON (r.asset_id, date_trunc('hour', r.time))
		          r.asset_id, date_trunc('hour', r.time) AS hour,
		          (r.data->>'latitude')::float8 AS lat, (r.data->>'longitude')::float8 AS lon
		   FROM ramus_readings r
		   WHERE r.section = 'gps' AND r.data ? 'latitude' AND r.data ? 'longitude'
		     AND r.time > now() - $1::int * interval '1 hour'
		   ORDER BY r.asset_id, date_trunc('hour', r.time), r.time DESC
		 )
		 SELECT f.asset_id, f.hour, f.lat, f.lon FROM fixes f
		 LEFT JOIN asset_weather w ON w.asset_id = f.asset_id AND w.time = f.hour
		 WHERE f.lat BETWEEN -85 AND 85 AND f.lon BETWEEN -180 AND 180
		   AND (w.asset_id IS NULL
		        OR (w.fetched_at < f.hour + interval '75 minutes' AND w.fetched_at < now() - interval '30 minutes'))
		 ORDER BY f.hour DESC`,
		awLookbackParam(config.Get().AssetWeather.LookbackHours))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (awNeed, error) {
		var n awNeed
		err := row.Scan(&n.AssetID, &n.Hour, &n.Lat, &n.Lon)
		return n, err
	})
}

func awRound3(v float64) float64    { return geo.JSRound(v*1000) / 1000 }
func awWrapLon(lon float64) float64 { return math.Mod(math.Mod(lon+180, 360)+360, 360) - 180 }

// awKey is `${round3(lat)}|${round3(wrapLon(lon))}` (±0 are equal map keys, as String(-0) === "0").
type awKey struct{ lat, lon float64 }

func awKeyOf(lat, lon float64) awKey { return awKey{awRound3(lat), awRound3(awWrapLon(lon))} }

type awCorner struct{ Lat, Lon, W float64 }

// awCorners: the 4 grid points around a position, with bilinear weights (closer = heavier).
func awCorners(lat, lon float64) [4]awCorner {
	la0 := math.Floor(lat/awStep) * awStep
	lo0 := math.Floor(lon/awStep) * awStep
	fy := (lat - la0) / awStep
	fx := (lon - lo0) / awStep
	cs := [4]awCorner{
		{la0, lo0, (1 - fy) * (1 - fx)},
		{la0, lo0 + awStep, (1 - fy) * fx},
		{la0 + awStep, lo0, fy * (1 - fx)},
		{la0 + awStep, lo0 + awStep, fy * fx},
	}
	for i := range cs {
		cs[i].Lat = awRound3(cs[i].Lat)
		cs[i].Lon = awRound3(awWrapLon(cs[i].Lon))
	}
	return cs
}

// awAt is the value of arr at unix time t (series hour index rounded like Math.round), nil outside.
func awAt(s field.PointSeries, arr []*float64, t float64) *float64 {
	i := geo.JSRound((t - s.Start) / 3600)
	if i >= 0 && i < float64(len(arr)) {
		return arr[int(i)]
	}
	return nil
}

// awSelect caps the grid points per run (newest hours first): it returns the needs handled this
// run and their distinct grid points in first-seen order.
func awSelect(needed []awNeed) ([]awNeed, []field.Point) {
	seen := map[awKey]bool{}
	var pts []field.Point
	var take []awNeed
	for _, n := range needed {
		var fresh []awCorner
		for _, c := range awCorners(n.Lat, n.Lon) {
			if !seen[awKeyOf(c.Lat, c.Lon)] {
				fresh = append(fresh, c)
			}
		}
		// Like the TS filter-then-set: duplicates within one position's corners count twice in the
		// check but are added once.
		if len(pts)+len(fresh) > awMaxPoints {
			break
		}
		for _, c := range fresh {
			k := awKeyOf(c.Lat, c.Lon)
			if !seen[k] {
				seen[k] = true
				pts = append(pts, field.Point{Lat: c.Lat, Lon: c.Lon})
			}
		}
		take = append(take, n)
	}
	return take, pts
}

// awSeries is the loaded series per type, by grid point.
type awSeries map[field.SeriesType]map[awKey]field.PointSeries

func (s awSeries) get(t field.SeriesType, c awCorner) (field.PointSeries, bool) {
	ps, ok := s[t][awKeyOf(c.Lat, c.Lon)]
	return ps, ok
}

// awBlend computes the asset_weather values (in awColumns order) for one asset-hour. ok=false when
// every value is null (nothing stored for this hour yet).
func awBlend(n awNeed, series awSeries) (values []*float64, ok bool) {
	t := float64(n.Hour.UnixMilli()) / 1000
	cs := awCorners(n.Lat, n.Lon)
	byCol := map[string]*float64{}

	for _, sc := range awScalars {
		var sum, wsum float64
		for _, c := range cs {
			s, has := series.get(sc.typ, c)
			if !has {
				continue
			}
			v := awAt(s, s.Values, t)
			if v == nil {
				continue
			}
			sum += *v * c.W
			wsum += c.W
		}
		if wsum > 0 {
			x := (sum / wsum) * sc.factor
			byCol[sc.col] = &x
		}
	}

	for _, vc := range awVectors {
		var mag, u, v, wsum float64
		for _, c := range cs {
			s, has := series.get(vc.typ, c)
			if !has {
				continue
			}
			m := awAt(s, s.Values, t)
			d := awAt(s, s.Dirs, t)
			if m == nil || d == nil {
				continue
			}
			mag += *m * c.W
			u += math.Sin((*d*math.Pi)/180) * c.W
			v += math.Cos((*d*math.Pi)/180) * c.W
			wsum += c.W
		}
		if wsum > 0 {
			x := (mag / wsum) * vc.factor
			dir := geo.JSRound(math.Mod((math.Atan2(u, v)*180)/math.Pi+360, 360))
			byCol[vc.col] = &x
			byCol[vc.dirCol] = &dir
		}
	}

	// Weather code: from the nearest grid point that has one (codes can't be averaged).
	near := cs
	sort.SliceStable(near[:], func(i, j int) bool { return near[i].W > near[j].W })
	for _, c := range near {
		s, has := series.get(field.WeatherCode, c)
		if !has {
			continue
		}
		if code := awAt(s, s.Values, t); code != nil {
			x := geo.JSRound(*code)
			byCol["weather_code"] = &x
			break
		}
	}

	values = make([]*float64, len(awColumns))
	for i, col := range awColumns {
		values[i] = byCol[col]
		if values[i] != nil {
			ok = true
		}
	}
	return values, ok
}

// awInsertSQL is the asset_weather upsert ($1..$4: asset, hour, lat, lon; then awColumns).
var awInsertSQL = func() string {
	ph := make([]string, len(awColumns))
	set := make([]string, len(awColumns))
	for k, c := range awColumns {
		ph[k] = fmt.Sprintf("$%d", k+5)
		set[k] = c + " = EXCLUDED." + c
	}
	return `INSERT INTO asset_weather (asset_id, time, latitude, longitude, ` + strings.Join(awColumns, ", ") + `, fetched_at)
	 VALUES ($1, $2, $3, $4, ` + strings.Join(ph, ", ") + `, now())
	 ON CONFLICT (asset_id, time) DO UPDATE SET latitude = EXCLUDED.latitude, longitude = EXCLUDED.longitude,
	   ` + strings.Join(set, ", ") + `, fetched_at = now()`
}()

// CollectAssetWeather runs once and returns how many asset-hours were stored (0 while a run is in progress).
func CollectAssetWeather(ctx context.Context, db *pgxpool.Pool) (int, error) {
	if !awRunning.CompareAndSwap(false, true) {
		return 0, nil
	}
	defer awRunning.Store(false)

	needed, err := awFindNeeded(ctx, db)
	if err != nil || len(needed) == 0 {
		return 0, err
	}
	needed, pts := awSelect(needed)

	// Stored grid series per type (types fetched together are read from the database after the first).
	series := awSeries{}
	for _, t := range awTypes {
		list, err := field.LoadFieldSeries(ctx, db, t, pts)
		if err != nil {
			return 0, err
		}
		m := map[awKey]field.PointSeries{}
		for _, s := range list {
			m[awKeyOf(s.Lat, s.Lon)] = s
		}
		series[t] = m
	}

	stored := 0
	for _, n := range needed {
		values, ok := awBlend(n, series)
		if !ok {
			continue
		}
		args := []any{n.AssetID, n.Hour, n.Lat, n.Lon}
		for i, v := range values {
			switch {
			case v == nil:
				args = append(args, nil)
			case awColumns[i] == "weather_code":
				args = append(args, int64(*v))
			default:
				args = append(args, *v)
			}
		}
		if _, err := db.Exec(ctx, awInsertSQL, args...); err != nil {
			return stored, err
		}
		stored++
	}
	return stored, nil
}

// StartAssetWeatherScheduler runs CollectAssetWeather 45 s after start (after the first telemetry
// run) and then every ASSET_WEATHER_INTERVAL_MINUTES (off when not positive).
func StartAssetWeatherScheduler(ctx context.Context, db *pgxpool.Pool) {
	minutes := config.Get().AssetWeather.IntervalMinutes
	if !(minutes > 0) {
		log.Printf("Asset weather disabled")
		return
	}
	run := func(ctx context.Context) {
		n, err := CollectAssetWeather(ctx, db)
		if err != nil {
			log.Printf("[asset-weather] failed: %v", err)
			return
		}
		if n > 0 {
			log.Printf("[asset-weather] stored %d asset-hour(s) from the weather grid", n)
		}
	}
	log.Printf("Asset weather from the stored weather grid every %s minute(s)", jsNumberString(minutes))
	sched.Every(ctx, "Asset weather", 45*time.Second, sched.Minutes(minutes), run)
}
