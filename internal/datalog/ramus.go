package datalog

// Data log source: vessel telemetry ingested from the RAMUS API (ramus_readings).

import (
	"context"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"openmeteo-server/internal/geo"
)

// noise: readings carry ids, timestamps and per-bucket statistics next to the values; those are left out.
var noise = regexp.MustCompile(`^(id|stats|dateTime|createdAt|updatedAt|timestamp|rounded_timestamp|dataSource|dataType|deviceUniqueId|polyline|.*Id)$`)

// keep: for known sections only these values are shown, in this order (per engine/meter for nested ones).
var keep = map[string][]string{
	"gps":       {"latitude", "longitude", "speed", "heading", "altitude", "distance"},
	"rpm":       {"rpm", "runningTime", "totalRpm", "totalRunningTime"},
	"ae":        {"runningTime", "fuelConsumption", "voltage", "ampere", "totalRunningTime", "totalFuelConsumption"},
	"flowmeter": {"volumeFlowrate", "massFlowrate", "temperature", "density", "volumeTotal", "totalFuelCons", "totalFuelConsVolume"},
}

var units = map[string]string{
	"speed":            "kn",
	"heading":          "°",
	"altitude":         "m",
	"rpm":              "rpm",
	"totalRpm":         "rpm",
	"runningTime":      "s",
	"totalRunningTime": "s",
	"temperature":      "°C",
	"voltage":          "V",
	"ampere":           "A",
}

var sectionOrderList = []string{"gps", "rpm", "ae", "flowmeter", "bunker", "gateway", "operation_mode"}

var sectionLabels = map[string]string{
	"gps":            "GPS",
	"rpm":            "Engine RPM",
	"ae":             "Auxiliary engines",
	"flowmeter":      "Flowmeters",
	"bunker":         "Bunker",
	"gateway":        "Gateway",
	"operation_mode": "Operation mode",
}

func isScalar(v any) bool {
	switch v.(type) {
	case nil, float64, string, bool:
		return true
	}
	return false
}

// FlattenReading turns one reading (decoded JSON) into flat "group.key" → value pairs without the noise.
func FlattenReading(section string, data any) Values {
	kp, hasKeep := keep[section]
	out := NewValues()
	var visit func(o *jsObject, prefix string)
	visit = func(o *jsObject, prefix string) {
		for _, k := range o.keys {
			v := o.m[k]
			if noise.MatchString(k) {
				continue
			}
			key := k
			if prefix != "" {
				key = prefix + "." + k
			}
			if obj, ok := v.(*jsObject); ok {
				visit(obj, key)
			} else if isScalar(v) {
				if hasKeep {
					if slices.Contains(kp, k) {
						out.Set(key, v)
					}
				} else if v != nil {
					out.Set(key, v)
				}
			}
		}
	}
	if o, ok := data.(*jsObject); ok {
		visit(o, "")
	}
	return out
}

// FlattenReadingJSON is FlattenReading for JSON text.
func FlattenReadingJSON(section string, data []byte) (Values, error) {
	v, err := parseJS(data)
	if err != nil {
		return Values{}, err
	}
	return FlattenReading(section, v), nil
}

func leaf(k string) string { return k[strings.LastIndex(k, ".")+1:] }

func group(k string) string {
	if i := strings.LastIndex(k, "."); i >= 0 {
		return k[:i]
	}
	return ""
}

var aeRE = regexp.MustCompile(`^Ae(\d)`)

// columnsFor orders a section's columns: nested groups first (port, starboard, ae1...), then totals;
// known keys in keep order.
func columnsFor(section string, rows []Values) []Column {
	var keys []string
	seen := map[string]bool{}
	for _, r := range rows {
		for _, k := range r.Keys() {
			if !seen[k] {
				seen[k] = true
				keys = append(keys, k)
			}
		}
	}
	kp := keep[section]
	rank := func(k string) int {
		if i := slices.Index(kp, leaf(k)); i >= 0 {
			return i
		}
		return len(kp)
	}
	numeric := collate.New(language.Und, collate.Numeric)
	plain := collate.New(language.Und)
	b2i := func(b bool) int {
		if b {
			return 1
		}
		return 0
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if d := b2i(group(a) == "") - b2i(group(b) == ""); d != 0 { // totals (top-level) after the per-engine/meter columns
			return d < 0
		}
		if d := numeric.CompareString(group(a), group(b)); d != 0 {
			return d < 0
		}
		if d := rank(a) - rank(b); d != 0 {
			return d < 0
		}
		return plain.CompareString(a, b) < 0
	})
	cols := make([]Column, len(keys))
	for i, k := range keys {
		cols[i] = Column{Key: k, Label: aeRE.ReplaceAllString(LabelFor(k), "AE${1}"), Unit: units[leaf(k)]}
	}
	return cols
}

func sectionOrder(s string) int {
	if i := slices.Index(sectionOrderList, s); i >= 0 {
		return i
	}
	return 99
}

// weatherColumns: weather at the asset's position (asset_weather, hourly), shown next to the
// telemetry of the same hour.
var weatherColumns = func() []Column {
	cols := []Column{
		{Key: "weather_code", Label: "Conditions"},
		{Key: "temperature_2m", Label: "Temperature", Unit: "°C"},
		{Key: "apparent_temperature", Label: "Feels like", Unit: "°C"},
		{Key: "relative_humidity_2m", Label: "Humidity", Unit: "%"},
		{Key: "precipitation", Label: "Precipitation", Unit: "mm"},
		{Key: "cloud_cover", Label: "Cloud cover", Unit: "%"},
		{Key: "pressure_msl", Label: "Pressure", Unit: "hPa"},
		{Key: "visibility", Label: "Visibility", Unit: "m"},
		{Key: "wind_speed_10m", Label: "Wind", Unit: "kn"},
		{Key: "wind_gusts_10m", Label: "Gusts", Unit: "kn"},
		{Key: "wind_direction_10m", Label: "Wind from", Unit: "°"},
		{Key: "wave_height", Label: "Waves", Unit: "m"},
		{Key: "wave_direction", Label: "Waves from", Unit: "°"},
		{Key: "sea_level_height_msl", Label: "Sea level", Unit: "m"},
	}
	for i := range cols {
		cols[i].Key = "weather." + cols[i].Key
		cols[i].Group = "Weather (hourly)"
	}
	return cols
}()

// WMO weather code names.
var WMO = map[int]string{
	0: "Clear", 1: "Mainly clear", 2: "Partly cloudy", 3: "Overcast", 45: "Fog", 48: "Rime fog",
	51: "Light drizzle", 53: "Drizzle", 55: "Heavy drizzle", 56: "Freezing drizzle", 57: "Freezing drizzle",
	61: "Light rain", 63: "Rain", 65: "Heavy rain", 66: "Freezing rain", 67: "Freezing rain",
	71: "Light snow", 73: "Snow", 75: "Heavy snow", 77: "Snow grains",
	80: "Light showers", 81: "Showers", 82: "Violent showers", 85: "Snow showers", 86: "Snow showers",
	95: "Thunderstorm", 96: "Thunderstorm, hail", 99: "Thunderstorm, hail",
}

// WeatherCodeName is WMO[code] ?? `Code ${code}`.
func WeatherCodeName(code float64) string {
	if code == math.Trunc(code) {
		if n, ok := WMO[int(code)]; ok {
			return n
		}
	}
	return "Code " + numString(code)
}

type assetSource struct{ db *pgxpool.Pool }

func (s *assetSource) Info() Info {
	return Info{
		ID:          "assets",
		Name:        "Assets",
		Description: "Asset telemetry (GPS, engines, generators, fuel flow) with the weather at the asset's position, one row per minute",
		EntityLabel: "Asset",
		GroupLabel:  "Company",
	}
}

func (s *assetSource) Entities(ctx context.Context) ([]Entity, error) {
	return queryEntities(ctx, s.db,
		`SELECT a.asset_id AS id, COALESCE(a.name, a.asset_id) AS name, a.asset_type AS subtitle,
		        a.company_name AS "group",
		        (SELECT max(time) FROM ramus_readings r WHERE r.asset_id = a.asset_id) AS "lastTime",
		        (g.data->>'latitude')::float8 AS lat, (g.data->>'longitude')::float8 AS lon
		 FROM ramus_assets_v a
		 LEFT JOIN LATERAL (
		   SELECT data FROM ramus_readings r
		   WHERE r.asset_id = a.asset_id AND r.section = 'gps' AND r.data ? 'latitude'
		   ORDER BY time DESC LIMIT 1
		 ) g ON true
		 ORDER BY a.company_name NULLS LAST, a.name NULLS LAST, a.asset_id`)
}

// queryEntities scans rows of id, name, subtitle, group, lastTime, lat, lon (by column name).
func queryEntities(ctx context.Context, db *pgxpool.Pool, sql string) ([]Entity, error) {
	rows, err := db.Query(ctx, sql)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Entity, error) {
		var e Entity
		var last *time.Time
		dest := map[string]any{"id": &e.ID, "name": &e.Name, "subtitle": &e.Subtitle, "group": &e.Group,
			"lastTime": &last, "lat": &e.Lat, "lon": &e.Lon}
		fields := row.FieldDescriptions()
		ptrs := make([]any, len(fields))
		for i, f := range fields {
			ptrs[i] = dest[f.Name]
		}
		if err := row.Scan(ptrs...); err != nil {
			return e, err
		}
		if last != nil {
			t := JSTime(*last)
			e.LastTime = &t
		}
		return e, nil
	})
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []Entity{}
	}
	return list, nil
}

// Rows merges every device section into one row per vessel and minute.
func (s *assetSource) Rows(ctx context.Context, q RowQuery) (RowPage, error) {
	const keys = `SELECT DISTINCT asset_id, time FROM ramus_readings
	              WHERE asset_id = ANY($1::text[]) AND time BETWEEN $2 AND $3`
	type reading struct {
		assetID, section string
		time             time.Time
		data             []byte
	}
	var page []reading
	var total int
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		rows, err := s.db.Query(gctx,
			`WITH k AS (`+keys+` ORDER BY time DESC, asset_id LIMIT $4 OFFSET $5)
			 SELECT r.asset_id, r.time, r.section, r.data::text
			 FROM ramus_readings r JOIN k USING (asset_id, time)
			 ORDER BY r.time DESC, r.asset_id`,
			q.EntityIDs, q.From, q.To, q.Limit, q.Offset)
		if err != nil {
			return err
		}
		page, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (reading, error) {
			var r reading
			var data string
			err := row.Scan(&r.assetID, &r.time, &r.section, &data)
			r.data = []byte(data)
			return r, err
		})
		return err
	})
	g.Go(func() error {
		return s.db.QueryRow(gctx, `SELECT count(*)::int AS n FROM (`+keys+`) x`, q.EntityIDs, q.From, q.To).Scan(&total)
	})
	if err := g.Wait(); err != nil {
		return RowPage{}, err
	}

	var order []string
	rows := map[string]*Row{}
	var sections []string
	bySection := map[string][]Values{}
	for _, r := range page {
		t := ISO(r.time)
		id := r.assetID + "|" + t
		row, ok := rows[id]
		if !ok {
			row = &Row{Time: t, EntityID: r.assetID, Values: NewValues()}
			rows[id] = row
			order = append(order, id)
		}
		flat, err := FlattenReadingJSON(r.section, r.data)
		if err != nil {
			return RowPage{}, err
		}
		if _, ok := bySection[r.section]; !ok {
			sections = append(sections, r.section)
		}
		bySection[r.section] = append(bySection[r.section], flat)
		for _, k := range flat.Keys() {
			v, _ := flat.Get(k)
			row.Values.Set(r.section+"."+k, v)
		}
	}

	// Columns: device sections in a fixed order (GPS, RPM, AE, flowmeters, others), each under its header.
	plain := collate.New(language.Und)
	sort.SliceStable(sections, func(i, j int) bool {
		a, b := sections[i], sections[j]
		if d := sectionOrder(a) - sectionOrder(b); d != 0 {
			return d < 0
		}
		return plain.CompareString(a, b) < 0
	})
	columns := []Column{}
	for _, section := range sections {
		label, ok := sectionLabels[section]
		if !ok {
			label = LabelFor(section)
		}
		for _, c := range columnsFor(section, bySection[section]) {
			c.Key = section + "." + c.Key
			c.Group = label
			columns = append(columns, c)
		}
	}

	// Weather at the asset's position for the hour of each row.
	out := make([]Row, 0, len(order))
	for _, id := range order {
		out = append(out, *rows[id])
	}
	if len(out) > 0 {
		times := make([]string, len(out))
		for i, r := range out {
			times[i] = r.Time
		}
		sort.Strings(times)
		first, _ := time.Parse(time.RFC3339Nano, times[0])
		last, _ := time.Parse(time.RFC3339Nano, times[len(times)-1])
		wrows, err := s.db.Query(ctx,
			`SELECT * FROM asset_weather
			 WHERE asset_id = ANY($1::text[]) AND time BETWEEN date_trunc('hour', $2::timestamptz) AND $3`,
			q.EntityIDs, first, last)
		if err != nil {
			return RowPage{}, err
		}
		wx, err := pgx.CollectRows(wrows, pgx.RowToMap)
		if err != nil {
			return RowPage{}, err
		}
		byHour := map[string]map[string]any{}
		for _, w := range wx {
			aid, _ := w["asset_id"].(string)
			t, _ := w["time"].(time.Time)
			byHour[aid+"|"+ISO(t)] = w
		}
		anyWx := false
		for i := range out {
			r := &out[i]
			hour, _ := time.Parse(time.RFC3339Nano, r.Time)
			hour = hour.UTC().Truncate(time.Hour)
			w, ok := byHour[r.EntityID+"|"+ISO(hour)]
			if !ok {
				continue
			}
			anyWx = true
			for _, c := range weatherColumns {
				k := strings.TrimPrefix(c.Key, "weather.")
				v, present := w[k]
				if !present {
					continue // undefined: left out, as JSON.stringify does
				}
				n, isNum := jsNumberValue(v)
				switch {
				case k == "weather_code":
					if v == nil {
						r.Values.Set(c.Key, nil)
					} else if isNum {
						r.Values.Set(c.Key, WeatherCodeName(n))
					} else {
						r.Values.Set(c.Key, "Code "+toString(v))
					}
				case isNum:
					r.Values.Set(c.Key, geo.JSRound(n*100)/100)
				default:
					r.Values.Set(c.Key, v)
				}
			}
		}
		// Right after GPS, so position and conditions read together.
		if anyWx {
			gpsCount := 0
			for _, c := range columns {
				if strings.HasPrefix(c.Key, "gps.") {
					gpsCount++
				}
			}
			merged := make([]Column, 0, len(columns)+len(weatherColumns))
			merged = append(merged, columns[:gpsCount]...)
			merged = append(merged, weatherColumns...)
			merged = append(merged, columns[gpsCount:]...)
			columns = merged
		}
	}
	return RowPage{Columns: columns, Rows: out, Total: total}, nil
}

// jsNumberValue reports whether a value node-pg would hand over as a JS number (real, double,
// integer columns) and returns it; float4 values are read as their shortest decimal, as node-pg
// parses the text Postgres sends.
func jsNumberValue(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
		return f, true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	}
	return 0, false
}
