package datalog

// Data log source: hourly Open-Meteo readings stored for tracked cities (weather_readings).

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"
)

// Source ids (DataSource.Info().ID), as Store.DatalogRows takes them.
const (
	SourceWeather = "weather"
	SourceAssets  = "assets"
)

// CityColumns are the weather source's columns: the weather_readings columns of the same names.
var CityColumns = func() []Column {
	cols := []Column{
		{Key: "temperature_2m", Label: "Temperature", Unit: "°C"},
		{Key: "apparent_temperature", Label: "Feels like", Unit: "°C"},
		{Key: "relative_humidity_2m", Label: "Humidity", Unit: "%"},
		{Key: "precipitation", Label: "Precipitation", Unit: "mm"},
		{Key: "wind_speed_10m", Label: "Wind speed", Unit: "km/h"},
		{Key: "wind_direction_10m", Label: "Wind direction", Unit: "°"},
		{Key: "weather_code", Label: "Weather code"},
	}
	for i := range cols {
		cols[i].Group = "Weather"
	}
	return cols
}()

type weatherSource struct {
	db *pgxpool.Pool // locations (backend-owned)
	rd Store
}

func (s *weatherSource) Info() Info {
	return Info{
		ID:          SourceWeather,
		Name:        "City weather",
		Description: "Hourly weather readings stored for tracked cities (includes forecast hours)",
		EntityLabel: "City",
		GroupLabel:  "Country",
	}
}

// Entities are the locations, each with the time of its newest stored reading.
func (s *weatherSource) Entities(ctx context.Context) ([]Entity, error) {
	var list []Entity
	var last map[string]string
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		list, err = queryEntities(gctx, s.db,
			`SELECT l.id::text AS id, l.name, l.admin1 AS subtitle, l.country AS "group", l.latitude AS lat, l.longitude AS lon
			 FROM locations l ORDER BY l.country NULLS LAST, l.name`)
		return err
	})
	g.Go(func() (err error) {
		last, err = s.rd.DatalogWeatherLastTimes(gctx)
		return err
	})
	if err := g.Wait(); err != nil {
		return nil, err
	}
	for i := range list {
		iso, ok := last[list[i].ID]
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, iso)
		if err != nil {
			return nil, err
		}
		jt := JSTime(t)
		list[i].LastTime = &jt
	}
	return list, nil
}

// CityIDs is q.entityIds.map(Number).filter(Number.isInteger), failing like Postgres' int cast
// when one is out of range.
func CityIDs(entityIDs []string) ([]int64, error) {
	ids := make([]int64, 0, len(entityIDs))
	for _, n := range cityIDs(entityIDs) {
		if n > math.MaxInt32 || n < math.MinInt32 {
			return nil, fmt.Errorf(`value "%s" is out of range for type integer`, numString(n))
		}
		ids = append(ids, int64(n))
	}
	return ids, nil
}

func cityIDs(ids []string) []float64 {
	out := []float64{}
	for _, s := range ids {
		if n := jsNumber(s); !math.IsNaN(n) && !math.IsInf(n, 0) && n == math.Trunc(n) {
			out = append(out, n)
		}
	}
	return out
}

func (s *weatherSource) Rows(ctx context.Context, q RowQuery) (RowPage, error) {
	return s.rd.DatalogRows(ctx, SourceWeather, q)
}

// CityValues are a weather_readings row's values, in column order.
func CityValues(temp, app, hum, prec, wind, dir *float64, code *int32) Values {
	v := NewValues()
	for _, kv := range []struct {
		k string
		p *float64
	}{{"temperature_2m", temp}, {"apparent_temperature", app}, {"relative_humidity_2m", hum},
		{"precipitation", prec}, {"wind_speed_10m", wind}, {"wind_direction_10m", dir}} {
		if kv.p == nil {
			v.Set(kv.k, nil)
		} else {
			v.Set(kv.k, *kv.p)
		}
	}
	if code == nil {
		v.Set("weather_code", nil)
	} else {
		v.Set("weather_code", float64(*code))
	}
	return v
}

// --- JavaScript conversions ------------------------------------------------------------------------

// numString is String(number).
func numString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	if a := math.Abs(f); a >= 1e21 || a < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		digits := strings.TrimLeft(exp[1:], "0")
		if digits == "" {
			digits = "0"
		}
		return mant + "e" + exp[:1] + digits
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// toString is String(v) for a cell value ("" for null/undefined is the caller's business).
func toString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	}
	if n, ok := jsNumberValue(v); ok {
		return numString(n)
	}
	return fmt.Sprint(v)
}

// ToString is String(v) for a cell value, as the CSV export writes it.
func ToString(v Value) string { return toString(v) }

// jsNumber is Number(string) for entity ids.
func jsNumber(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	if len(s) > 2 && s[0] == '0' && strings.ContainsRune("xXoObB", rune(s[1])) {
		base := map[byte]int{'x': 16, 'X': 16, 'o': 8, 'O': 8, 'b': 2, 'B': 2}[s[1]]
		n, err := strconv.ParseUint(s[2:], base, 64)
		if err != nil {
			return math.NaN()
		}
		return float64(n)
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || strings.ContainsRune(".eE+-", r)) {
			return math.NaN()
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange {
			return f
		}
		return math.NaN()
	}
	return f
}
