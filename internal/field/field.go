// Package field collects wind / wave / sea-level fields for the animated map layers into PostgreSQL
// (port of server/src/field.ts).
//
// The world is split into square tiles of TileCells x TileCells grid cells at a few fixed
// resolutions (Steps). Every grid point's hourly series (7 days back, 7 days ahead) is stored once
// in `field_points`, so:
//   - tiles are served straight from the database,
//   - Open-Meteo is only called for points that are missing,
//   - stale points (older than StaleAfter) are served immediately and refreshed in the background,
//   - a scheduler keeps a world-wide coarse grid and recently viewed points fresh.
package field

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/sched"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Budget is the max Open-Meteo calls per minute the map grid may use (of ~600), leaving room for live weather.
const Budget = 350

// SeriesType is anything stored per grid point in field_points (a map layer or zone-only weather).
type SeriesType = string

// Map layers served as tiles.
const (
	Wind     SeriesType = "wind"
	Waves    SeriesType = "waves"
	SeaLevel SeriesType = "sea_level"
)

// Zone-only weather, kept only for points that are asked for (geofences and assets).
const (
	Temperature2m       SeriesType = "temperature_2m"
	ApparentTemperature SeriesType = "apparent_temperature"
	Precipitation       SeriesType = "precipitation"
	RelativeHumidity2m  SeriesType = "relative_humidity_2m"
	WeatherCode         SeriesType = "weather_code"
	WindGusts10m        SeriesType = "wind_gusts_10m"
	PressureMSL         SeriesType = "pressure_msl"
	CloudCover          SeriesType = "cloud_cover"
	Visibility          SeriesType = "visibility"
)

// FieldTypes are the map layers served as tiles (FIELD_TYPES).
var FieldTypes = []string{Wind, Waves, SeaLevel}

// Steps are the grid resolutions in degrees (STEPS).
var Steps = []float64{0.5, 1, 2.5, 5, 15}

const (
	TileCells = 8
	// StaleAfter: stored series older than this are refreshed (STALE_MS).
	StaleAfter = 3 * time.Hour
	staleMS    = 3 * 60 * 60_000
	batch      = 100 // points per Open-Meteo request
	null16     = -32768
)

// IsFieldType reports whether t is one of FieldTypes.
func IsFieldType(t string) bool { return slices.Contains(FieldTypes, t) }

type source struct {
	url            string
	mag            string
	dir            string // "" for scalar fields
	scale          float64
	minLat, maxLat float64
	group          string // sources in the same group come from one request
	zoneOnly       bool
}

func zoneWeather(mag string, scale float64) source {
	return source{url: openmeteo.ForecastURL, mag: mag, scale: scale, minLat: -85, maxLat: 85, group: "weather", zoneOnly: true}
}

// sourceOrder is Object.keys(SOURCES) (groupOf keeps this order).
var sourceOrder = []SeriesType{Wind, Waves, SeaLevel, Temperature2m, ApparentTemperature, Precipitation,
	RelativeHumidity2m, WeatherCode, WindGusts10m, PressureMSL, CloudCover, Visibility}

var sources = map[SeriesType]source{
	Wind:     {url: openmeteo.ForecastURL, mag: "wind_speed_10m", dir: "wind_direction_10m", scale: 10, minLat: -85, maxLat: 85},
	Waves:    {url: openmeteo.MarineURL, mag: "wave_height", dir: "wave_direction", scale: 10, minLat: -80, maxLat: 85},
	SeaLevel: {url: openmeteo.MarineURL, mag: "sea_level_height_msl", scale: 100, minLat: -80, maxLat: 85},

	Temperature2m:       zoneWeather("temperature_2m", 10),
	ApparentTemperature: zoneWeather("apparent_temperature", 10),
	Precipitation:       zoneWeather("precipitation", 10),
	RelativeHumidity2m:  zoneWeather("relative_humidity_2m", 1),
	WeatherCode:         zoneWeather("weather_code", 1),
	WindGusts10m:        zoneWeather("wind_gusts_10m", 10),
	PressureMSL:         zoneWeather("pressure_msl", 10),
	CloudCover:          zoneWeather("cloud_cover", 1),
	Visibility:          zoneWeather("visibility", 1),
}

// IsSeriesType reports whether t can be stored in field_points.
func IsSeriesType(t string) bool { _, ok := sources[t]; return ok }

// Scale is the factor values of type t are multiplied by before packing into Int16.
func Scale(t SeriesType) float64 { return sources[t].scale }

// groupOf: the types fetched together with t (itself included).
func groupOf(t SeriesType) []SeriesType {
	g := sources[t].group
	if g == "" {
		return []SeriesType{t}
	}
	var out []SeriesType
	for _, k := range sourceOrder {
		if sources[k].group == g {
			out = append(out, k)
		}
	}
	return out
}

func groupKey(t SeriesType) string {
	if g := sources[t].group; g != "" {
		return g
	}
	return t
}

// Point is a grid point (lat/lon in degrees).
type Point struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

// GridPoint is a point of a tile; K is its index inside the tile.
type GridPoint struct {
	K   int
	Lat float64
	Lon float64
}

type pkey struct{ lat, lon float64 } // pointKey (== treats -0 and 0 alike, as String() does)

func keyOf(lat, lon float64) pkey { return pkey{lat, lon} }

// PointRow is one stored field_points row.
type PointRow struct {
	Lat       float64
	Lon       float64
	StartTime float64
	Mag       []*float64
	Dir       []*float64
	HasData   bool
	FetchedAt time.Time
}

// Series is one fetched hourly series.
type Series struct {
	Start float64
	Mag   []*float64
	Dir   []*float64
}

func round3(v float64) float64 { return geo.JSRound(v*1000) / 1000 }

// wrapLon is ((((lon + 180) % 360) + 360) % 360) - 180.
func wrapLon(lon float64) float64 { return math.Mod(math.Mod(lon+180, 360)+360, 360) - 180 }

// Grid is a tile's grid (tileGrid).
type Grid struct {
	Lat0, Lon0 float64
	Nx, Ny     int
	Points     []GridPoint
}

// TileGrid returns the (TileCells+1)² grid points of tile (tx, ty) at step degrees.
func TileGrid(step float64, tx, ty int) Grid {
	span := step * TileCells
	lat0 := -90 + float64(ty)*span
	lon0 := -180 + float64(tx)*span
	n := TileCells + 1
	pts := make([]GridPoint, 0, n*n)
	for j := 0; j < n; j++ {
		for i := 0; i < n; i++ {
			pts = append(pts, GridPoint{K: j*n + i, Lat: round3(lat0 + float64(j)*step), Lon: round3(wrapLon(lon0 + float64(i)*step))})
		}
	}
	return Grid{Lat0: lat0, Lon0: lon0, Nx: n, Ny: n, Points: pts}
}

// TileCounts is the number of tiles across (nTx) and down (nTy) at step degrees.
func TileCounts(step float64) (nTx, nTy float64) {
	span := step * TileCells
	return geo.JSRound(360 / span), math.Ceil(180 / span)
}

// KnownSeries reports whether t is a series stored in field_points.
func KnownSeries(t SeriesType) bool {
	_, ok := sources[t]
	return ok
}

func eligible(t SeriesType, lat float64) bool {
	s := sources[t]
	return lat >= s.minLat && lat <= s.maxLat
}

// jsNum formats a number like String(x) in JavaScript.
func jsNum(x float64) string {
	if x == 0 {
		return "0"
	}
	a := math.Abs(x)
	if a < 1e-6 || a >= 1e21 {
		s := strconv.FormatFloat(x, 'e', -1, 64)
		s = strings.Replace(s, "e-0", "e-", 1)
		s = strings.Replace(s, "e+0", "e+", 1)
		return s
	}
	return strconv.FormatFloat(x, 'f', -1, 64)
}

// f32 converts a REAL read by pgx to the number node-pg would give (parseFloat of PG's shortest text).
func f32(v *float32) *float64 {
	if v == nil {
		return nil
	}
	f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(*v), 'g', -1, 32), 64)
	return &f
}

// msTime truncates to milliseconds, as a JS Date does.
func msTime(t time.Time) time.Time { return t.Truncate(time.Millisecond) }

// --- Open-Meteo ------------------------------------------------------------

var httpClient = &http.Client{}

var noDataRE = regexp.MustCompile(`(?i)no data`)

// failureReason mirrors `JSON.parse(text).reason ?? text`.
func failureReason(body []byte) string {
	var parsed map[string]any
	if json.Unmarshal(body, &parsed) == nil && parsed != nil {
		if r, ok := parsed["reason"]; ok && r != nil {
			if s, ok := r.(string); ok {
				return s
			}
			b, _ := json.Marshal(r)
			return string(b)
		}
	}
	return string(body)
}

// sliceUTF16 is String.prototype.slice(0, n).
func sliceUTF16(s string, n int) string {
	units := 0
	for i, r := range s {
		w := 1
		if r >= 0x10000 {
			w = 2
		}
		if units+w > n {
			return s[:i]
		}
		units += w
	}
	return s
}

// GetResponse fetches u with a timeout and returns status and body (shared by field and tides).
func GetResponse(ctx context.Context, u string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, err
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return res.StatusCode, body, err
}

// FailureReason is `JSON.parse(text).reason ?? text` sliced to n UTF-16 units.
func FailureReason(body []byte, n int) (full, sliced string) {
	r := failureReason(body)
	return r, sliceUTF16(r, n)
}

// SplitResults decodes a multi-location response: an array, or a single object for one location.
func SplitResults(body []byte) ([]json.RawMessage, error) {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var list []json.RawMessage
		if err := json.Unmarshal(trimmed, &list); err != nil {
			return nil, err
		}
		return list, nil
	}
	var one json.RawMessage
	if err := json.Unmarshal(trimmed, &one); err != nil {
		return nil, err
	}
	return []json.RawMessage{one}, nil
}

type outMap struct {
	idx  map[pkey]int
	keys []Point
	vals []*Series // nil = outside the source's coverage
}

func newOutMap() *outMap { return &outMap{idx: map[pkey]int{}} }

func (o *outMap) set(p Point, s *Series) {
	k := keyOf(p.Lat, p.Lon)
	if i, ok := o.idx[k]; ok {
		o.vals[i] = s
		return
	}
	o.idx[k] = len(o.keys)
	o.keys = append(o.keys, p)
	o.vals = append(o.vals, s)
}

// buildURL is the request URL of fetchSeries.
func buildURL(types []SeriesType, points []Point) string {
	src := sources[types[0]]
	var vars []string
	for _, t := range types {
		s := sources[t]
		vars = append(vars, s.mag)
		if s.dir != "" {
			vars = append(vars, s.dir)
		}
	}
	lats := make([]string, len(points))
	lons := make([]string, len(points))
	for i, p := range points {
		lats[i] = jsNum(p.Lat)
		lons[i] = jsNum(p.Lon)
	}
	q := url.Values{}
	q.Set("latitude", strings.Join(lats, ","))
	q.Set("longitude", strings.Join(lons, ","))
	q.Set("hourly", strings.Join(vars, ","))
	q.Set("past_days", "7")
	q.Set("forecast_days", "7")
	q.Set("timezone", "GMT")
	q.Set("timeformat", "unixtime")
	return src.url + "?" + q.Encode()
}

// fetchSeries fetches series for points, for every type in types (all from the same API) in one request.
func fetchSeries(ctx context.Context, types []SeriesType, points []Point, outs map[SeriesType]*outMap) error {
	if len(points) == 0 {
		return nil
	}
	typ := strings.Join(types, "+")
	openmeteo.NoteCalls(len(points))
	status, body, err := GetResponse(ctx, buildURL(types, points), 30*time.Second)
	if err != nil {
		return err
	}
	if status == http.StatusTooManyRequests {
		openmeteo.MarkRateLimited()
		return openmeteo.NewRateLimitError("Open-Meteo rate limit reached while loading " + typ)
	}
	if status < 200 || status > 299 {
		reason, short := FailureReason(body, 200)
		// One uncovered point fails the whole batch: split until it's isolated.
		if status == 400 && noDataRE.MatchString(reason) {
			if len(points) == 1 {
				for _, t := range types {
					outs[t].set(points[0], nil)
				}
				return nil
			}
			mid := (len(points) + 1) / 2
			if err := fetchSeries(ctx, types, points[:mid], outs); err != nil {
				return err
			}
			return fetchSeries(ctx, types, points[mid:], outs)
		}
		return fmt.Errorf("Open-Meteo %s request failed (%d): %s", typ, status, short)
	}
	return parseSeries(body, types, points, outs)
}

func parseSeries(body []byte, types []SeriesType, points []Point, outs map[SeriesType]*outMap) error {
	results, err := SplitResults(body)
	if err != nil {
		return err
	}
	for i, raw := range results {
		if i >= len(points) {
			return errors.New("Open-Meteo returned more results than requested points")
		}
		var r struct {
			Hourly map[string][]*float64 `json:"hourly"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return err
		}
		if r.Hourly == nil {
			return errors.New("Open-Meteo response has no hourly data")
		}
		p := points[i]
		var start float64
		if t := r.Hourly["time"]; len(t) > 0 && t[0] != nil {
			start = *t[0]
		}
		for _, t := range types {
			s := sources[t]
			magIn := r.Hourly[s.mag]
			mag := make([]*float64, len(magIn))
			for h, v := range magIn {
				if v != nil {
					x := geo.JSRound(*v*s.scale) / s.scale
					mag[h] = &x
				}
			}
			var dir []*float64
			if s.dir != "" {
				dirIn := r.Hourly[s.dir]
				dir = make([]*float64, len(dirIn))
				for h, v := range dirIn {
					if v != nil {
						x := geo.JSRound(*v)
						dir[h] = &x
					}
				}
			} else {
				// Scalar fields have no direction: store 0 so the hour still counts as having data.
				dir = make([]*float64, len(magIn))
				for h, v := range magIn {
					if v != nil {
						x := 0.0
						dir[h] = &x
					}
				}
			}
			outs[t].set(p, &Series{Start: start, Mag: mag, Dir: dir})
		}
	}
	return nil
}

// pgArray renders a number array as a PostgreSQL array literal (what node-pg sends).
func pgArray(vals []*float64) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		if v == nil {
			b.WriteString("NULL")
		} else {
			b.WriteString(jsNum(*v))
		}
	}
	b.WriteByte('}')
	return b.String()
}

// PGArray is pgArray for other packages (tides).
func PGArray(vals []*float64) string { return pgArray(vals) }

func storeSeries(ctx context.Context, db *pgxpool.Pool, t SeriesType, o *outMap) error {
	for i := 0; i < len(o.keys); i += batch {
		end := min(i+batch, len(o.keys))
		params := []any{t}
		values := make([]string, 0, end-i)
		for j := i; j < end; j++ {
			p, s := o.keys[j], o.vals[j]
			start := 0.0
			mag, dir := []*float64{}, []*float64{}
			if s != nil {
				start, mag, dir = s.Start, s.Mag, s.Dir
			}
			params = append(params, p.Lat, p.Lon, start, pgArray(mag), pgArray(dir), s != nil)
			b := len(params) - 6
			values = append(values, fmt.Sprintf("($1, $%d, $%d, $%d, $%d::text::real[], $%d::text::smallint[], $%d)", b+1, b+2, b+3, b+4, b+5, b+6))
		}
		_, err := db.Exec(ctx, `INSERT INTO field_points (type, lat, lon, start_time, mag, dir, has_data)
       VALUES `+strings.Join(values, ",")+`
       ON CONFLICT (type, lat, lon) DO UPDATE SET
         start_time = EXCLUDED.start_time, mag = EXCLUDED.mag, dir = EXCLUDED.dir,
         has_data = EXCLUDED.has_data, fetched_at = now()`, params...)
		if err != nil {
			return err
		}
	}
	if err := storeSnapshots(ctx, db, t, o, time.Now()); err != nil {
		log.Printf("[field] weather snapshot (%s): %v", t, err) // the map data itself is stored
	}
	return nil
}

// Points currently being fetched, so concurrent requests share one call.
type job struct {
	done chan struct{}
	err  error
}

var (
	inflightMu sync.Mutex
	inflight   = map[string]*job{}
)

func inflightKey(gk string, p Point) string { return gk + "|" + jsNum(p.Lat) + "|" + jsNum(p.Lon) }

// sleepCtx waits d or until ctx is done.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// refreshPoints fetches points from Open-Meteo and stores them. Shares in-flight fetches and stays
// within Budget: with wait it pauses until budget frees up (background collection); without it,
// points that don't fit are skipped for now. Fetches keep running if ctx is cancelled.
func refreshPoints(ctx context.Context, db *pgxpool.Pool, t SeriesType, points []Point, wait bool) error {
	types := groupOf(t)
	gk := groupKey(t)
	var waits []*job
	seen := map[*job]bool{}
	addWait := func(j *job) {
		if !seen[j] {
			seen[j] = true
			waits = append(waits, j)
		}
	}
	var todo []Point
	inflightMu.Lock()
	for _, p := range points {
		if j := inflight[inflightKey(gk, p)]; j != nil {
			addWait(j)
		} else {
			todo = append(todo, p)
		}
	}
	inflightMu.Unlock()

	bg := context.WithoutCancel(ctx)
	for i := 0; i < len(todo); i += batch {
		chunk := todo[i:min(i+batch, len(todo))]
		if !openmeteo.HasBudget(len(chunk), Budget) {
			if !wait {
				break
			}
			for !openmeteo.HasBudget(len(chunk), Budget) {
				if err := sleepCtx(ctx, 5*time.Second); err != nil {
					return err
				}
			}
		}
		j := &job{done: make(chan struct{})}
		keys := make([]string, len(chunk))
		inflightMu.Lock()
		for k, p := range chunk {
			keys[k] = inflightKey(gk, p)
			inflight[keys[k]] = j
		}
		inflightMu.Unlock()
		go func(chunk []Point) {
			defer func() {
				if r := recover(); r != nil {
					j.err = fmt.Errorf("panic: %v", r)
				}
				inflightMu.Lock()
				for _, k := range keys {
					if inflight[k] == j {
						delete(inflight, k)
					}
				}
				inflightMu.Unlock()
				close(j.done)
			}()
			outs := map[SeriesType]*outMap{}
			for _, t := range types {
				outs[t] = newOutMap()
			}
			if err := fetchSeries(bg, types, chunk, outs); err != nil {
				j.err = err
				return
			}
			for _, t := range types {
				if err := storeSeries(bg, db, t, outs[t]); err != nil {
					j.err = err
					return
				}
			}
		}(chunk)
		addWait(j)
	}
	return waitAll(ctx, waits)
}

// waitAll is Promise.all: the first job to fail (in completion order) fails the wait.
func waitAll(ctx context.Context, jobs []*job) error {
	if len(jobs) == 0 {
		return nil
	}
	results := make(chan error, len(jobs))
	for _, j := range jobs {
		go func(j *job) { <-j.done; results <- j.err }(j)
	}
	for range jobs {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-results:
			if err != nil {
				return err
			}
		}
	}
	return nil
}

// --- Database ----------------------------------------------------------------

// pointRows is loadPoints' result: rows in database order plus a lookup by point.
type pointRows struct {
	list []*PointRow
	by   map[pkey]*PointRow
}

func (r pointRows) get(lat, lon float64) *PointRow { return r.by[keyOf(lat, lon)] }

func latLons(points []Point) ([]float64, []float64) {
	lats := make([]float64, len(points))
	lons := make([]float64, len(points))
	for i, p := range points {
		lats[i], lons[i] = p.Lat, p.Lon
	}
	return lats, lons
}

func loadPoints(ctx context.Context, db *pgxpool.Pool, t SeriesType, points []Point) (pointRows, error) {
	out := pointRows{by: map[pkey]*PointRow{}}
	if len(points) == 0 {
		return out, nil
	}
	lats, lons := latLons(points)
	rows, err := db.Query(ctx, `SELECT lat, lon, start_time, mag, dir, has_data, fetched_at
     FROM field_points
     WHERE type = $1 AND (lat, lon) IN (SELECT * FROM unnest($2::float8[], $3::float8[]))`, t, lats, lons)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var r PointRow
		var mag []*float32
		var dir []*int16
		if err := rows.Scan(&r.Lat, &r.Lon, &r.StartTime, &mag, &dir, &r.HasData, &r.FetchedAt); err != nil {
			return out, err
		}
		r.Mag = make([]*float64, len(mag))
		for i, v := range mag {
			r.Mag[i] = f32(v)
		}
		r.Dir = make([]*float64, len(dir))
		for i, v := range dir {
			if v != nil {
				x := float64(*v)
				r.Dir[i] = &x
			}
		}
		r.FetchedAt = msTime(r.FetchedAt)
		k := keyOf(r.Lat, r.Lon)
		if old, ok := out.by[k]; ok { // Map.set keeps the first position
			*old = r
			continue
		}
		out.by[k] = &r
		out.list = append(out.list, &r)
	}
	return out, rows.Err()
}

// touchPoints marks points as in use (fire and forget).
func touchPoints(ctx context.Context, db *pgxpool.Pool, t SeriesType, points []Point) {
	lats, lons := latLons(points)
	go func() {
		_, err := db.Exec(context.WithoutCancel(ctx), `UPDATE field_points SET used_at = now()
       WHERE type = $1 AND used_at < now() - interval '10 minutes'
         AND (lat, lon) IN (SELECT * FROM unnest($2::float8[], $3::float8[]))`, t, lats, lons)
		if err != nil {
			log.Printf("[field] touch failed: %v", err)
		}
	}()
}

// --- Public API -----------------------------------------------------------

// RangeError is a bad tile request (step or index out of range); answered with 400.
type RangeError struct{ Msg string }

func (e *RangeError) Error() string { return e.Msg }

// Tile is one tile of a stored field (FieldTile).
type Tile struct {
	Type string  `json:"type"`
	Step float64 `json:"step"`
	Tx   float64 `json:"tx"`
	Ty   float64 `json:"ty"`
	Lat0 float64 `json:"lat0"`
	Lon0 float64 `json:"lon0"`
	Nx   int     `json:"nx"`
	Ny   int     `json:"ny"`
	// T0 is unix seconds of hour 0.
	T0 float64 `json:"t0"`
	Nt int     `json:"nt"`
	// Mag is base64 Int16 LE [hour][row][col] of value x Scale; -32768 = no data.
	Mag string `json:"mag"`
	// Dir is base64 Int16 LE, degrees the flow comes from; -32768 = no data.
	Dir string `json:"dir"`
	// CollectedAt is when the oldest point in this tile was collected.
	CollectedAt *string `json:"collectedAt"`
	// Partial: some points aren't collected yet (rate limit); ask again shortly.
	Partial bool    `json:"partial"`
	Scale   float64 `json:"scale"`
}

func isInteger(x float64) bool { return !math.IsInf(x, 0) && !math.IsNaN(x) && math.Trunc(x) == x }

func stepsText() string {
	s := make([]string, len(Steps))
	for i, v := range Steps {
		s[i] = jsNum(v)
	}
	return strings.Join(s, ", ")
}

// CheckTile validates a tile request like getTile does (RangeError on failure).
func CheckTile(step, tx, ty float64) error {
	nTx, nTy := TileCounts(step)
	if !slices.Contains(Steps, step) {
		return &RangeError{"step must be one of " + stepsText()}
	}
	if !isInteger(tx) || !isInteger(ty) || tx < 0 || tx >= nTx || ty < 0 || ty >= nTy {
		return &RangeError{"tile index out of range"}
	}
	return nil
}

// GetTile serves one tile from the database, fetching missing points within the rate budget.
func GetTile(ctx context.Context, db *pgxpool.Pool, t SeriesType, step, tx, ty float64) (*Tile, error) {
	if err := CheckTile(step, tx, ty); err != nil {
		return nil, err
	}
	grid := TileGrid(step, int(tx), int(ty))
	var wanted []GridPoint
	var wantedPts []Point
	for _, p := range grid.Points {
		if eligible(t, p.Lat) {
			wanted = append(wanted, p)
			wantedPts = append(wantedPts, Point{p.Lat, p.Lon})
		}
	}

	rows, err := loadPoints(ctx, db, t, wantedPts)
	if err != nil {
		return nil, err
	}
	var missing []Point
	for _, p := range wantedPts {
		if rows.get(p.Lat, p.Lon) == nil {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		if err := refreshPoints(ctx, db, t, missing, false); err != nil && !openmeteo.IsRateLimit(err) {
			// Rate limited: serve what we have; the client retries partial tiles later.
			return nil, err
		}
		if rows, err = loadPoints(ctx, db, t, wantedPts); err != nil {
			return nil, err
		}
	}
	partial := false
	for _, p := range wantedPts {
		if rows.get(p.Lat, p.Lon) == nil {
			partial = true
		}
	}

	// Serve stale data now, refresh it in the background.
	now := time.Now()
	var stale []Point
	for _, p := range wantedPts {
		if r := rows.get(p.Lat, p.Lon); r != nil && now.Sub(r.FetchedAt) > StaleAfter {
			stale = append(stale, p)
		}
	}
	if len(stale) > 0 {
		bg := context.WithoutCancel(ctx)
		go func() {
			if err := refreshPoints(bg, db, t, stale, false); err != nil {
				log.Printf("[field] background refresh failed: %v", err)
			}
		}()
	}
	touchPoints(ctx, db, t, wantedPts)

	tile := PackTile(t, step, tx, ty, grid, wanted, rows.list)
	tile.Partial = partial
	return tile, nil
}

// PackTile packs stored rows into a tile on a common hourly time axis (Partial left false).
// rows are the loaded rows of the tile's points (any order is fine except for ties of collectedAt).
func PackTile(t SeriesType, step, tx, ty float64, grid Grid, wanted []GridPoint, rows []*PointRow) *Tile {
	by := map[pkey]*PointRow{}
	t0, tEnd := math.Inf(1), math.Inf(-1)
	var oldest *time.Time
	for _, r := range rows {
		by[keyOf(r.Lat, r.Lon)] = r
		if oldest == nil || r.FetchedAt.Before(*oldest) {
			ft := r.FetchedAt
			oldest = &ft
		}
		if !r.HasData || len(r.Mag) == 0 {
			continue
		}
		t0 = math.Min(t0, r.StartTime)
		tEnd = math.Max(tEnd, r.StartTime+float64(len(r.Mag)-1)*3600)
	}
	n := grid.Nx * grid.Ny
	nt := 0
	finite := !math.IsInf(t0, 0) && !math.IsNaN(t0)
	if finite {
		nt = int(geo.JSRound((tEnd-t0)/3600)) + 1
	}
	mag := make([]int16, nt*n)
	dir := make([]int16, nt*n)
	for i := range mag {
		mag[i], dir[i] = null16, null16
	}
	scale := sources[t].scale
	for _, p := range wanted {
		r := by[keyOf(p.Lat, p.Lon)]
		if r == nil || !r.HasData {
			continue
		}
		offset := int(geo.JSRound((r.StartTime - t0) / 3600))
		for h := range r.Mag {
			m := r.Mag[h]
			var d *float64
			if h < len(r.Dir) {
				d = r.Dir[h]
			}
			if m == nil || d == nil {
				continue
			}
			idx := (offset+h)*n + p.K
			if idx < 0 || idx >= len(mag) {
				continue // typed arrays ignore out-of-range writes
			}
			mag[idx] = toInt16(geo.JSRound(*m * scale))
			dir[idx] = toInt16(*d)
		}
	}
	tile := &Tile{
		Type: t, Step: step, Tx: tx, Ty: ty,
		Lat0: grid.Lat0, Lon0: grid.Lon0, Nx: grid.Nx, Ny: grid.Ny,
		Nt:    nt,
		Mag:   int16Base64(mag),
		Dir:   int16Base64(dir),
		Scale: scale,
	}
	if finite {
		tile.T0 = t0
	}
	if oldest != nil {
		s := openmeteo.ISOString(*oldest)
		tile.CollectedAt = &s
	}
	return tile
}

// toInt16 is the Int16Array element conversion (ToInt16: truncate, wrap modulo 2^16).
func toInt16(x float64) int16 {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	return int16(int64(math.Mod(math.Trunc(x), 65536)))
}

func int16Base64(v []int16) string {
	buf := make([]byte, 2*len(v))
	for i, x := range v {
		binary.LittleEndian.PutUint16(buf[2*i:], uint16(x))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// PointSeries is one grid point's stored hourly series (values in real units; nil = no data that hour).
type PointSeries struct {
	Lat    float64
	Lon    float64
	Start  float64 // unix seconds of hour 0
	Values []*float64
	// Dirs is the direction per hour for wind/waves (degrees the flow comes from); zeros for scalar fields.
	Dirs []*float64
}

// LoadFieldSeries returns hourly series for specific grid points (e.g. those inside a geofence),
// fetching missing or stale ones within the rate budget (waiting for budget). Points outside the
// source's coverage (e.g. waves on land) are left out. Marks the points as in use so the scheduler
// keeps them fresh. Never nil.
func LoadFieldSeries(ctx context.Context, db *pgxpool.Pool, t SeriesType, points []Point) ([]PointSeries, error) {
	var wanted []Point
	for _, p := range points {
		if eligible(t, p.Lat) {
			wanted = append(wanted, Point{round3(p.Lat), round3(wrapLon(p.Lon))})
		}
	}
	rows, err := loadPoints(ctx, db, t, wanted)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var todo []Point
	for _, p := range wanted {
		r := rows.get(p.Lat, p.Lon)
		if r == nil || now.Sub(r.FetchedAt) > StaleAfter {
			todo = append(todo, p)
		}
	}
	if len(todo) > 0 {
		if err := refreshPoints(ctx, db, t, todo, true); err != nil && !openmeteo.IsRateLimit(err) {
			return nil, err // rate limited: use what's stored
		}
		if rows, err = loadPoints(ctx, db, t, wanted); err != nil {
			return nil, err
		}
	}
	touchPoints(ctx, db, t, wanted)
	out := []PointSeries{}
	for _, r := range rows.list {
		if !r.HasData || !slices.ContainsFunc(r.Mag, func(v *float64) bool { return v != nil }) {
			continue // e.g. sea level inland: all empty
		}
		out = append(out, PointSeries{Lat: r.Lat, Lon: r.Lon, Start: r.StartTime, Values: r.Mag, Dirs: r.Dir})
	}
	return out, nil
}

// CollectResult is the number of grid points refreshed per map layer.
type CollectResult struct {
	Wind     int `json:"wind"`
	Waves    int `json:"waves"`
	SeaLevel int `json:"sea_level"`
}

func queryPoints(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) ([]Point, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Point, error) {
		var p Point
		err := row.Scan(&p.Lat, &p.Lon)
		return p, err
	})
}

// CollectFields is the background collection: world grid at the coarsest step + stale points viewed in the last day.
func CollectFields(ctx context.Context, db *pgxpool.Pool) (CollectResult, error) {
	var result CollectResult
	coarse := Steps[len(Steps)-1]
	nTx, nTy := TileCounts(coarse)

	for _, t := range FieldTypes {
		world := newOrderedPoints()
		for ty := 0; float64(ty) < nTy; ty++ {
			for tx := 0; float64(tx) < nTx; tx++ {
				for _, p := range TileGrid(coarse, tx, ty).Points {
					if eligible(t, p.Lat) {
						world.set(Point{p.Lat, p.Lon})
					}
				}
			}
		}
		stored, err := loadPoints(ctx, db, t, world.list)
		if err != nil {
			return result, err
		}
		todo := newOrderedPoints()
		for _, p := range world.list {
			r := stored.get(p.Lat, p.Lon)
			if r == nil || time.Since(r.FetchedAt) > StaleAfter {
				todo.set(p)
			}
		}
		recent, err := queryPoints(ctx, db, `SELECT lat, lon FROM field_points
       WHERE type = $1 AND used_at > now() - interval '1 day' AND fetched_at < now() - $2::float8 * interval '1 millisecond'
       ORDER BY used_at DESC LIMIT 1500`, t, float64(staleMS))
		if err != nil {
			return result, err
		}
		for _, p := range recent {
			todo.set(p)
		}
		if err := refreshPoints(ctx, db, t, todo.list, true); err != nil {
			return result, err
		}
		switch t {
		case Wind:
			result.Wind = len(todo.list)
		case Waves:
			result.Waves = len(todo.list)
		case SeaLevel:
			result.SeaLevel = len(todo.list)
		}
	}

	// Zone-only weather (one request per point for the whole group): keep geofence points fresh.
	zonePts, err := queryPoints(ctx, db, `SELECT lat, lon FROM field_points
     WHERE type = 'temperature_2m' AND used_at > now() - interval '1 day' AND fetched_at < now() - $1::float8 * interval '1 millisecond'
     ORDER BY used_at DESC LIMIT 1500`, float64(staleMS))
	if err != nil {
		return result, err
	}
	if err := refreshPoints(ctx, db, Temperature2m, zonePts, true); err != nil {
		return result, err
	}
	return result, nil
}

// orderedPoints is a Map keyed by pointKey (insertion order, later sets replace the value in place).
type orderedPoints struct {
	idx  map[pkey]int
	list []Point
}

func newOrderedPoints() *orderedPoints { return &orderedPoints{idx: map[pkey]int{}} }

func (o *orderedPoints) set(p Point) {
	k := keyOf(p.Lat, p.Lon)
	if i, ok := o.idx[k]; ok {
		o.list[i] = p
		return
	}
	o.idx[k] = len(o.list)
	o.list = append(o.list, p)
}

// StartScheduler collects the grid 5 s after start, then every intervalMinutes (<= 0 disables).
func StartScheduler(ctx context.Context, db *pgxpool.Pool, intervalMinutes float64) {
	if !(intervalMinutes > 0) {
		log.Print("Scheduled wind/wave collection disabled")
		return
	}
	log.Printf("Scheduled wind/wave collection every %s minute(s)", jsNum(intervalMinutes))
	sched.Every(ctx, "[field]", 5*time.Second, sched.Minutes(intervalMinutes), func(ctx context.Context) {
		r, err := CollectFields(ctx, db)
		if err != nil {
			log.Printf("[field] collection failed: %v", err)
			return
		}
		log.Printf("[field] collected %d wind, %d wave and %d sea level grid points", r.Wind, r.Waves, r.SeaLevel)
	})
}
