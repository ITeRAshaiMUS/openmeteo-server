// Package tides predicts tides from Open-Meteo's marine model (sea_level_height_msl, 15-minute
// steps) (port of server/src/tides.ts).
//
// The model value is sea level above mean sea level including tides, storm surge and ocean
// circulation. It's a coarse global model (~8 km cells), so it's good for seeing the tide pattern
// and approximate high/low times, but NOT a substitute for official tide tables for navigation.
package tides

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/openmeteo"
	"openmeteo-server/internal/sched"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
)

const (
	// StaleAfter: stored series older than this are refreshed (served immediately, updated in the background).
	StaleAfter = 3 * time.Hour
	staleMS    = 3 * 60 * 60_000
	// Budget is the max Open-Meteo calls per minute background tide collection may use.
	Budget     = 200
	directions = 8
	memoryTTL  = 10 * time.Minute
	memoryMax  = 500
)

// searchRings (degrees) are searched for the nearest sea cell when the point itself is on land.
var searchRings = []float64{0.1, 0.25, 0.5, 1}

// Extreme is a predicted high or low tide.
type Extreme struct {
	Time   string  `json:"time"`
	Height float64 `json:"height"` // metres above mean sea level
	Type   string  `json:"type"`   // high | low
}

type LatLon struct {
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
}

type Now struct {
	Height *float64 `json:"height"`
	Trend  *string  `json:"trend"` // rising | falling | steady | null
}

type Range struct {
	Min float64 `json:"min"`
	Max float64 `json:"max"`
}

// Tides is an available prediction.
type Tides struct {
	Available bool   `json:"available"` // always true
	Requested LatLon `json:"requested"`
	// The sea point the prediction is for.
	Latitude   float64 `json:"latitude"`
	Longitude  float64 `json:"longitude"`
	DistanceKm float64 `json:"distanceKm"`
	// Times are unix seconds, every 15 minutes from 1 day ago to 7 days ahead.
	Times    []float64  `json:"times"`
	Heights  []*float64 `json:"heights"`
	Extremes []Extreme  `json:"extremes"`
	Now      Now        `json:"now"`
	Range    *Range     `json:"range"`
}

// Result is Tides, or {available: false, reason} when there is no sea nearby.
type Result struct {
	Tides  *Tides // nil when unavailable
	Reason string
}

func (r *Result) MarshalJSON() ([]byte, error) {
	if r.Tides != nil {
		return json.Marshal(r.Tides)
	}
	return json.Marshal(struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
	}{false, r.Reason})
}

// Series is one sea cell's 15-minute sea level series.
type Series struct {
	Lat     float64
	Lon     float64
	Times   []float64
	Heights []*float64
}

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	return geo.HaversineKmTides(lat1, lon1, lat2, lon2)
}

// nz turns -0 into 0 (JSON.stringify(-0) is "0").
func nz(x float64) float64 {
	if x == 0 {
		return 0
	}
	return x
}

func jsNumKey(x float64) string {
	if x == 0 {
		return "0"
	}
	return strconv.FormatFloat(x, 'g', -1, 64)
}

func fetchSeries(ctx context.Context, points []Point) ([]*Series, error) {
	lats := make([]string, len(points))
	lons := make([]string, len(points))
	for i, p := range points {
		lats[i] = geo.ToFixedString(p.Lat, 4)
		lons[i] = geo.ToFixedString(p.Lon, 4)
	}
	q := url.Values{}
	q.Set("latitude", strings.Join(lats, ","))
	q.Set("longitude", strings.Join(lons, ","))
	q.Set("minutely_15", "sea_level_height_msl")
	q.Set("past_days", "1")
	q.Set("forecast_days", "7")
	q.Set("timezone", "GMT")
	q.Set("timeformat", "unixtime")

	openmeteo.NoteCalls(len(points))
	status, body, err := field.GetResponse(ctx, openmeteo.MarineURL+"?"+q.Encode(), 20*time.Second)
	if err != nil {
		return nil, err
	}
	if status == http.StatusTooManyRequests {
		openmeteo.MarkRateLimited()
		return nil, openmeteo.NewRateLimitError(openmeteo.RateLimitMessage)
	}
	if status < 200 || status > 299 {
		_, short := field.FailureReason(body, 200)
		return nil, fmt.Errorf("Open-Meteo marine request failed (%d): %s", status, short)
	}
	return parseSeries(body, points)
}

func parseSeries(body []byte, points []Point) ([]*Series, error) {
	list, err := field.SplitResults(body)
	if err != nil {
		return nil, err
	}
	out := make([]*Series, 0, len(list))
	for i, raw := range list {
		if i >= len(points) {
			return nil, errors.New("Open-Meteo returned more results than requested points")
		}
		var r struct {
			M15 *struct {
				Time    []float64  `json:"time"`
				Heights []*float64 `json:"sea_level_height_msl"`
			} `json:"minutely_15"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		s := &Series{Lat: points[i].Lat, Lon: points[i].Lon, Times: []float64{}, Heights: []*float64{}}
		if r.M15 != nil {
			if r.M15.Time != nil {
				s.Times = r.M15.Time
			}
			if r.M15.Heights != nil {
				s.Heights = r.M15.Heights
			}
		}
		out = append(out, s)
	}
	return out, nil
}

// Point is a coordinate in degrees.
type Point struct{ Lat, Lon float64 }

func hasData(s *Series) bool {
	for _, h := range s.Heights {
		if h != nil {
			return true
		}
	}
	return false
}

// RingCandidates are the points searched around (lat, lon) for the nearest sea cell.
func RingCandidates(lat, lon float64) []Point {
	var out []Point
	lonScale := 1 / math.Max(0.2, math.Cos(lat*math.Pi/180))
	for _, r := range searchRings {
		for k := 0; k < directions; k++ {
			a := float64(k) / directions * 2 * math.Pi
			cLat := lat + r*math.Cos(a)
			if cLat < -80 || cLat > 85 {
				continue
			}
			out = append(out, Point{cLat, math.Mod(lon+r*math.Sin(a)*lonScale+540, 360) - 180})
		}
	}
	return out
}

// findSeaSeries: the point itself if it's covered, otherwise the nearest covered point on the search rings.
func findSeaSeries(ctx context.Context, lat, lon float64) (*Series, error) {
	own, err := fetchSeries(ctx, []Point{{lat, lon}})
	if err != nil {
		return nil, err
	}
	if len(own) > 0 && hasData(own[0]) {
		return own[0], nil
	}
	results, err := fetchSeries(ctx, RingCandidates(lat, lon))
	if err != nil {
		return nil, err
	}
	var best *Series
	bestKm := math.Inf(1)
	for _, s := range results {
		if !hasData(s) {
			continue
		}
		if km := haversineKm(lat, lon, s.Lat, s.Lon); km < bestKm {
			best, bestKm = s, km
		}
	}
	return best, nil
}

// FindExtremes returns local highs and lows, refined between samples with a parabola, alternating high/low.
func FindExtremes(times []float64, heights []*float64) []Extreme {
	const w = 4 // ±1 hour window at 15-minute steps
	type rawExt struct {
		t, h float64
		high bool
	}
	var raw []rawExt
	for i := w; i < len(heights)-w; i++ {
		if heights[i] == nil {
			continue
		}
		h := *heights[i]
		isMax, isMin := true, true
		for j := i - w; j <= i+w; j++ {
			if j == i {
				continue
			}
			if heights[j] == nil {
				isMax, isMin = false, false
				break
			}
			v := *heights[j]
			// Ties: only the first sample of a flat top/bottom counts.
			if (j < i && v >= h) || (j > i && v > h) {
				isMax = false
			}
			if (j < i && v <= h) || (j > i && v < h) {
				isMin = false
			}
		}
		if !isMax && !isMin {
			continue
		}
		a := *heights[i-1]
		c := *heights[i+1]
		denom := a - 2*h + c
		offset := 0.0
		if denom != 0 {
			offset = math.Max(-0.5, math.Min(0.5, (0.5*(a-c))/denom))
		}
		var step float64
		if i+1 < len(times) {
			step = times[i+1] - times[i]
		} else {
			step = math.NaN()
		}
		raw = append(raw, rawExt{t: at(times, i) + offset*step, h: h - 0.25*(a-c)*offset, high: isMax})
	}

	// Enforce alternation (keep the more extreme of two same-type neighbours) and drop tiny wiggles.
	var out []rawExt
	for _, e := range raw {
		if len(out) > 0 {
			prev := out[len(out)-1]
			if prev.high == e.high {
				if (e.high && e.h > prev.h) || (!e.high && e.h < prev.h) {
					out[len(out)-1] = e
				}
				continue
			}
			if math.Abs(e.h-prev.h) < 0.03 {
				continue
			}
		}
		out = append(out, e)
	}
	res := make([]Extreme, 0, len(out))
	for _, e := range out {
		typ := "low"
		if e.high {
			typ = "high"
		}
		res = append(res, Extreme{
			Time:   jsISO(geo.JSRound(e.t) * 1000),
			Height: nz(geo.JSRound(e.h*100) / 100),
			Type:   typ,
		})
	}
	return res
}

func at(times []float64, i int) float64 {
	if i < len(times) {
		return times[i]
	}
	return math.NaN()
}

// jsISO is new Date(ms).toISOString() (ms an integer number of milliseconds).
func jsISO(ms float64) string {
	if math.IsNaN(ms) || math.IsInf(ms, 0) {
		return "Invalid Date" // JS would throw a RangeError; never happens with real series
	}
	return openmeteo.ISOString(time.UnixMilli(int64(ms)))
}

// Current interpolates the height and trend at nowSec (unix seconds).
func Current(times []float64, heights []*float64, nowSec float64) Now {
	i := -1
	for k, t := range times {
		if t > nowSec {
			i = k
			break
		}
	}
	if i <= 0 || i >= len(heights) || heights[i-1] == nil || heights[i] == nil {
		return Now{}
	}
	h0, h1 := *heights[i-1], *heights[i]
	f := (nowSec - times[i-1]) / (times[i] - times[i-1])
	diff := h1 - h0
	height := nz(geo.JSRound((h0+diff*f)*100) / 100)
	trend := "steady"
	if diff > 0.005 {
		trend = "rising"
	} else if diff < -0.005 {
		trend = "falling"
	}
	return Now{Height: &height, Trend: &trend}
}

// --- Database cache ----------------------------------------------------------

func round4(v float64) float64 { return geo.JSRound(v*10_000) / 10_000 }

func requestKey(lat, lon float64) string {
	return geo.ToFixedString(lat, 2) + "," + geo.ToFixedString(lon, 2)
}

type seriesRow struct {
	seaLat, seaLon float64
	startTime      float64
	stepSeconds    int32
	heights        []*float64
	fetchedAt      time.Time
}

// loadSeaPoint: the nearest sea cell for a requested point: found=false = not looked up yet, nil = no sea nearby.
func loadSeaPoint(ctx context.Context, db *pgxpool.Pool, key string) (sea *Point, found bool, err error) {
	var lat, lon *float64
	err = db.QueryRow(ctx, `SELECT sea_lat, sea_lon FROM tide_sea_points WHERE key = $1`, key).Scan(&lat, &lon)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if lat == nil || lon == nil {
		return nil, true, nil
	}
	return &Point{*lat, *lon}, true, nil
}

func saveSeaPoint(ctx context.Context, db *pgxpool.Pool, key string, sea *Point) error {
	var lat, lon *float64
	if sea != nil {
		lat, lon = &sea.Lat, &sea.Lon
	}
	_, err := db.Exec(ctx, `INSERT INTO tide_sea_points (key, sea_lat, sea_lon) VALUES ($1, $2, $3)
     ON CONFLICT (key) DO UPDATE SET sea_lat = EXCLUDED.sea_lat, sea_lon = EXCLUDED.sea_lon, found_at = now()`, key, lat, lon)
	return err
}

func loadSeries(ctx context.Context, db *pgxpool.Pool, lat, lon float64) (*seriesRow, error) {
	var r seriesRow
	var heights []*float32
	err := db.QueryRow(ctx, `UPDATE tide_series SET used_at = now() WHERE sea_lat = $1 AND sea_lon = $2
     RETURNING sea_lat, sea_lon, start_time, step_seconds, heights, fetched_at`, lat, lon).
		Scan(&r.seaLat, &r.seaLon, &r.startTime, &r.stepSeconds, &heights, &r.fetchedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.heights = make([]*float64, len(heights))
	for i, v := range heights {
		if v != nil {
			// What node-pg gives: parseFloat of PostgreSQL's shortest text for the REAL.
			f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(*v), 'g', -1, 32), 64)
			r.heights[i] = &f
		}
	}
	r.fetchedAt = r.fetchedAt.Truncate(time.Millisecond)
	return &r, nil
}

func saveSeries(ctx context.Context, db *pgxpool.Pool, list []*Series) error {
	for _, s := range list {
		if len(s.Times) == 0 {
			continue
		}
		step := 900.0
		if len(s.Times) > 1 {
			if d := s.Times[1] - s.Times[0]; d != 0 && !math.IsNaN(d) {
				step = d
			}
		}
		_, err := db.Exec(ctx, `INSERT INTO tide_series (sea_lat, sea_lon, start_time, step_seconds, heights)
       VALUES ($1, $2, $3, $4, $5::text::real[])
       ON CONFLICT (sea_lat, sea_lon) DO UPDATE SET
         start_time = EXCLUDED.start_time, step_seconds = EXCLUDED.step_seconds,
         heights = EXCLUDED.heights, fetched_at = now()`,
			round4(s.Lat), round4(s.Lon), s.Times[0], stepParam(step), field.PGArray(s.Heights))
		if err != nil {
			return err
		}
	}
	return nil
}

// stepParam sends a whole step as an integer (a fractional one fails in PostgreSQL, as with node-pg).
func stepParam(step float64) any {
	if step == math.Trunc(step) && math.Abs(step) < 1<<53 {
		return int64(step)
	}
	return strconv.FormatFloat(step, 'f', -1, 64)
}

func rowToSeries(r *seriesRow) *Series {
	times := make([]float64, len(r.heights))
	for i := range r.heights {
		times[i] = r.startTime + float64(i)*float64(r.stepSeconds)
	}
	return &Series{Lat: r.seaLat, Lon: r.seaLon, Times: times, Heights: r.heights}
}

// Sea cells currently being refreshed, so concurrent requests share one call.
var refreshing singleflight.Group

func refreshSeries(ctx context.Context, db *pgxpool.Pool, lat, lon float64) (*Series, error) {
	k := jsNumKey(lat) + "," + jsNumKey(lon)
	bg := context.WithoutCancel(ctx)
	ch := refreshing.DoChan(k, func() (any, error) {
		list, err := fetchSeries(bg, []Point{{lat, lon}})
		if err != nil {
			return nil, err
		}
		if len(list) == 0 {
			return nil, errors.New("Open-Meteo returned no results")
		}
		s := list[0]
		s.Lat, s.Lon = lat, lon
		if err := saveSeries(bg, db, []*Series{s}); err != nil {
			return nil, err
		}
		return s, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*Series), nil
	}
}

// --- Public API -----------------------------------------------------------

// Results are also kept in memory briefly, so popups and panels don't recompute highs/lows each time.
// The map keeps JS Map semantics: re-setting a key keeps its position; the oldest inserted key is evicted.
type memEntry struct {
	at   time.Time
	data *Result
	gen  uint64
}

type orderKey struct {
	key string
	gen uint64
}

var memory = struct {
	sync.Mutex
	m     map[string]memEntry
	order []orderKey
	gen   uint64
}{m: map[string]memEntry{}}

func memGet(key string) (*Result, bool) {
	memory.Lock()
	defer memory.Unlock()
	e, ok := memory.m[key]
	if ok && time.Since(e.at) < memoryTTL {
		return e.data, true
	}
	return nil, false
}

func memSet(key string, data *Result) {
	memory.Lock()
	defer memory.Unlock()
	if e, ok := memory.m[key]; ok {
		memory.m[key] = memEntry{at: time.Now(), data: data, gen: e.gen}
	} else {
		memory.gen++
		memory.m[key] = memEntry{at: time.Now(), data: data, gen: memory.gen}
		memory.order = append(memory.order, orderKey{key, memory.gen})
	}
	if len(memory.m) > memoryMax {
		for len(memory.order) > 0 {
			first := memory.order[0]
			memory.order = memory.order[1:]
			if e, ok := memory.m[first.key]; ok && e.gen == first.gen {
				delete(memory.m, first.key)
				break
			}
		}
	}
}

func memDelete(key string) {
	memory.Lock()
	defer memory.Unlock()
	delete(memory.m, key)
	compactOrderLocked()
}

func memClear() {
	memory.Lock()
	defer memory.Unlock()
	memory.m = map[string]memEntry{}
	memory.order = nil
}

// compactOrderLocked drops stale order entries once they outnumber live ones.
func compactOrderLocked() {
	if len(memory.order) <= 2*len(memory.m)+16 {
		return
	}
	kept := memory.order[:0]
	for _, o := range memory.order {
		if e, ok := memory.m[o.key]; ok && e.gen == o.gen {
			kept = append(kept, o)
		}
	}
	memory.order = kept
}

const noSeaReason = "No sea within about 110 km, so there's no tide prediction here."

// BuildResult turns a series into the API result (nowSec: unix seconds for the current height).
func BuildResult(lat, lon float64, series *Series, nowSec float64) *Result {
	if series == nil || !hasData(series) {
		return &Result{Reason: noSeaReason}
	}
	heights := make([]*float64, len(series.Heights))
	var rng *Range
	for i, h := range series.Heights {
		if h == nil {
			continue
		}
		x := nz(geo.JSRound(*h*1000) / 1000)
		heights[i] = &x
		if rng == nil {
			rng = &Range{Min: *h, Max: *h}
		} else {
			rng.Min = math.Min(rng.Min, *h)
			rng.Max = math.Max(rng.Max, *h)
		}
	}
	if rng != nil {
		rng.Min, rng.Max = nz(rng.Min), nz(rng.Max)
	}
	times := series.Times
	if times == nil {
		times = []float64{}
	}
	return &Result{Tides: &Tides{
		Available:  true,
		Requested:  LatLon{nz(lat), nz(lon)},
		Latitude:   nz(series.Lat),
		Longitude:  nz(series.Lon),
		DistanceKm: geo.JSRound(haversineKm(lat, lon, series.Lat, series.Lon)*10) / 10,
		Times:      times,
		Heights:    heights,
		Extremes:   FindExtremes(series.Times, series.Heights),
		Now:        Current(series.Times, series.Heights, nowSec),
		Range:      rng,
	}}
}

// GetTides returns the tide prediction for a point, served from PostgreSQL when possible:
//   - the nearest-sea lookup is done once per point and stored,
//   - each sea cell's series is stored; stale series (older than StaleAfter) are returned
//     immediately and refreshed in the background,
//   - Open-Meteo is only called for points never seen before.
func GetTides(ctx context.Context, db *pgxpool.Pool, lat, lon float64) (*Result, error) {
	key := requestKey(lat, lon)
	if hit, ok := memGet(key); ok {
		return hit, nil
	}

	sea, looked, err := loadSeaPoint(ctx, db, key)
	if err != nil {
		return nil, err
	}
	var series *Series

	if !looked {
		// Never looked up: find the nearest sea cell (one-off) and store both mapping and series.
		found, err := findSeaSeries(ctx, lat, lon)
		if err != nil {
			return nil, err
		}
		if found != nil {
			sea = &Point{round4(found.Lat), round4(found.Lon)}
		}
		if err := saveSeaPoint(ctx, db, key, sea); err != nil {
			return nil, err
		}
		if found != nil {
			found.Lat, found.Lon = sea.Lat, sea.Lon
			if err := saveSeries(ctx, db, []*Series{found}); err != nil {
				return nil, err
			}
			series = found
		}
	} else if sea != nil {
		row, err := loadSeries(ctx, db, sea.Lat, sea.Lon)
		if err != nil {
			return nil, err
		}
		if row == nil {
			if series, err = refreshSeries(ctx, db, sea.Lat, sea.Lon); err != nil {
				return nil, err
			}
		} else {
			series = rowToSeries(row)
			if time.Since(row.fetchedAt) > StaleAfter {
				s := *sea
				bg := context.WithoutCancel(ctx)
				go func() {
					if _, err := refreshSeries(bg, db, s.Lat, s.Lon); err != nil {
						log.Printf("[tides] background refresh failed: %v", err)
						return
					}
					memDelete(key)
				}()
			}
		}
	}

	data := BuildResult(lat, lon, series, float64(time.Now().UnixMilli())/1000)
	memSet(key, data)
	return data, nil
}

// CollectTides is the background collection: tides for every tracked location + stale series viewed in the last day.
func CollectTides(ctx context.Context, db *pgxpool.Pool) (int, error) {
	rows, err := db.Query(ctx, `SELECT latitude, longitude FROM locations`)
	if err != nil {
		return 0, err
	}
	locations, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Point, error) {
		var p Point
		err := row.Scan(&p.Lat, &p.Lon)
		return p, err
	})
	if err != nil {
		return 0, err
	}
	// Make sure every tracked location has its sea point looked up (cheap after the first time).
	for _, l := range locations {
		for !openmeteo.HasBudget(40, Budget) {
			if err := sleepCtx(ctx, 5*time.Second); err != nil {
				return 0, err
			}
		}
		if _, err := GetTides(ctx, db, l.Lat, l.Lon); err != nil {
			log.Printf("[tides] lookup failed: %v", err)
		}
	}

	// (Tracked locations' series were just refreshed by GetTides above if stale.)
	rows, err = db.Query(ctx, `SELECT sea_lat, sea_lon FROM tide_series
     WHERE fetched_at < now() - $1::float8 * interval '1 millisecond'
       AND used_at > now() - interval '1 day'
     ORDER BY used_at DESC
     LIMIT 500`, float64(staleMS))
	if err != nil {
		return 0, err
	}
	stale, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Point, error) {
		var p Point
		err := row.Scan(&p.Lat, &p.Lon)
		return p, err
	})
	if err != nil {
		return 0, err
	}
	for i := 0; i < len(stale); i += 50 {
		chunk := stale[i:min(i+50, len(stale))]
		for !openmeteo.HasBudget(len(chunk), Budget) {
			if err := sleepCtx(ctx, 5*time.Second); err != nil {
				return 0, err
			}
		}
		fetched, err := fetchSeries(ctx, chunk)
		if err != nil {
			return 0, err
		}
		for j, s := range fetched {
			s.Lat, s.Lon = chunk[j].Lat, chunk[j].Lon
		}
		if err := saveSeries(ctx, db, fetched); err != nil {
			return 0, err
		}
	}
	memClear()
	return len(stale), nil
}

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

// StartScheduler refreshes tides 20 s after start (after the map grid warm-up), then every
// intervalMinutes (FIELD_COLLECT_INTERVAL_MINUTES); <= 0 disables it silently.
func StartScheduler(ctx context.Context, db *pgxpool.Pool, intervalMinutes float64) {
	if !(intervalMinutes > 0) {
		return
	}
	sched.Every(ctx, "[tides]", 20*time.Second, sched.Minutes(intervalMinutes), func(ctx context.Context) {
		n, err := CollectTides(ctx, db)
		if err != nil {
			log.Printf("[tides] collection failed: %v", err)
			return
		}
		log.Printf("[tides] refreshed %d tide series", n)
	})
}
