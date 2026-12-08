package ramus

import (
	"encoding/json"
	"math"
	"os"
	"slices"
	"testing"
	"time"

	"openmeteo-server/internal/field"
)

// testdata/weather_gold.json was produced by running the original ramus/weather.ts
// (collectAssetWeather) under node with the database pool mocked: the needed asset-hours, the
// field_points rows loadFieldSeries read, and the parameters of every asset_weather upsert.
type awGoldRow struct {
	Lat       float64    `json:"lat"`
	Lon       float64    `json:"lon"`
	StartTime float64    `json:"start_time"`
	Mag       []*float64 `json:"mag"`
	Dir       []*float64 `json:"dir"`
	HasData   bool       `json:"has_data"`
}

type awGold struct {
	Needs []struct {
		AssetID string  `json:"asset_id"`
		Hour    string  `json:"hour"`
		Lat     float64 `json:"lat"`
		Lon     float64 `json:"lon"`
	} `json:"needs"`
	Rows    map[string][]awGoldRow `json:"rows"`
	Inserts [][]any                `json:"inserts"`
	Stored  int                    `json:"stored"`
}

func TestAssetWeatherGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/weather_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g awGold
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	var needs []awNeed
	for _, n := range g.Needs {
		h, err := time.Parse(time.RFC3339, n.Hour)
		if err != nil {
			t.Fatal(err)
		}
		needs = append(needs, awNeed{n.AssetID, h, n.Lat, n.Lon})
	}
	take, pts := awSelect(needs)

	// The points requested per type must be the TS ones (eligible points of pts, same order).
	series := awSeries{}
	for _, typ := range awTypes {
		rows := g.Rows[typ]
		var want []field.Point
		for _, p := range pts {
			if p.Lat >= -80 || (typ != field.Waves && typ != field.SeaLevel) {
				want = append(want, p)
			}
		}
		if len(rows) != len(want) {
			t.Fatalf("%s: %d points requested by TS, %d here", typ, len(rows), len(want))
		}
		m := map[awKey]field.PointSeries{}
		for i, r := range rows {
			if r.Lat != want[i].Lat || r.Lon != want[i].Lon {
				t.Fatalf("%s point %d: TS %v,%v Go %v", typ, i, r.Lat, r.Lon, want[i])
			}
			// loadFieldSeries drops points without data
			if !r.HasData || !slices.ContainsFunc(r.Mag, func(v *float64) bool { return v != nil }) {
				continue
			}
			m[awKeyOf(r.Lat, r.Lon)] = field.PointSeries{Lat: r.Lat, Lon: r.Lon, Start: r.StartTime, Values: r.Mag, Dirs: r.Dir}
		}
		series[typ] = m
	}

	var got [][]any
	for _, n := range take {
		values, ok := awBlend(n, series)
		if !ok {
			continue
		}
		row := []any{n.AssetID, n.Hour.UTC().Format("2006-01-02T15:04:05.000Z"), n.Lat, n.Lon}
		for _, v := range values {
			if v == nil {
				row = append(row, nil)
			} else {
				row = append(row, *v)
			}
		}
		got = append(got, row)
	}
	if len(got) != len(g.Inserts) || len(got) != g.Stored {
		t.Fatalf("stored %d, TS %d (%d inserts)", len(got), g.Stored, len(g.Inserts))
	}
	for i, want := range g.Inserts {
		if len(want) != len(got[i]) {
			t.Fatalf("insert %d: %d params, TS %d", i, len(got[i]), len(want))
		}
		for k, w := range want {
			gv := got[i][k]
			switch wv := w.(type) {
			case nil:
				if gv != nil {
					t.Errorf("insert %d param %d: got %v, TS null", i, k, gv)
				}
			case float64:
				f, ok := gv.(float64)
				col := ""
				if k >= 4 {
					col = awColumns[k-4]
				}
				exact := col == "weather_code" || col == "wind_direction_10m" || col == "wave_direction"
				if !ok || (exact && f != wv) || (!exact && math.Abs(f-wv) > 1e-9*math.Max(1, math.Abs(wv))) {
					t.Errorf("insert %d param %d (%s): got %v, TS %v", i, k, col, gv, wv)
				}
			default:
				if gv != w {
					t.Errorf("insert %d param %d: got %v, TS %v", i, k, gv, w)
				}
			}
		}
	}
}

func TestAssetWeatherCorners(t *testing.T) {
	cs := awCorners(10.2, 179.9)
	want := [4]awCorner{{10, 179.5, 0}, {10, -180, 0}, {10.5, 179.5, 0}, {10.5, -180, 0}}
	var wsum float64
	for i, c := range cs {
		if c.Lat != want[i].Lat || c.Lon != want[i].Lon {
			t.Errorf("corner %d: %v", i, c)
		}
		wsum += c.W
	}
	if math.Abs(wsum-1) > 1e-12 {
		t.Errorf("weights sum %v", wsum)
	}
	if len(awColumns) != 14 || awColumns[13] != "weather_code" || len(awTypes) != 12 {
		t.Errorf("columns %v types %v", awColumns, awTypes)
	}
}
