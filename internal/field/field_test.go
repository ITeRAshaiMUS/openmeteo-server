package field

import (
	"encoding/json"
	"os"
	"reflect"
	"strconv"
	"testing"
	"time"
)

// testdata/ts_gold.json was produced by running the original field.ts (getTile / tileGrid) under
// node with the database pool and fetch mocked (scratchpad script gold.mts).
type goldRow struct {
	Lat       float64    `json:"lat"`
	Lon       float64    `json:"lon"`
	StartTime float64    `json:"start_time"`
	Mag       []*float64 `json:"mag"`
	Dir       []*float64 `json:"dir"`
	HasData   bool       `json:"has_data"`
	FetchedAt string     `json:"fetched_at"`
}

type goldFile struct {
	TileCases []struct {
		Type string          `json:"type"`
		Step float64         `json:"step"`
		Tx   float64         `json:"tx"`
		Ty   float64         `json:"ty"`
		Rows []goldRow       `json:"rows"`
		Tile json.RawMessage `json:"tile"`
	} `json:"tileCases"`
	Grids []struct {
		Step float64 `json:"step"`
		Tx   int     `json:"tx"`
		Ty   int     `json:"ty"`
		Grid struct {
			Lat0   float64 `json:"lat0"`
			Lon0   float64 `json:"lon0"`
			Nx     int     `json:"nx"`
			Ny     int     `json:"ny"`
			Points []struct {
				K   int     `json:"k"`
				Lat float64 `json:"lat"`
				Lon float64 `json:"lon"`
			} `json:"points"`
		} `json:"grid"`
	} `json:"grids"`
	RangeErrors []struct {
		Step  string  `json:"step"`
		Tx    float64 `json:"tx"`
		Ty    float64 `json:"ty"`
		Error *string `json:"error"`
	} `json:"rangeErrors"`
}

func loadGold(t *testing.T) goldFile {
	t.Helper()
	b, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldFile
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestTileAgainstTS(t *testing.T) {
	g := loadGold(t)
	if len(g.TileCases) == 0 {
		t.Fatal("no cases")
	}
	for _, c := range g.TileCases {
		grid := TileGrid(c.Step, int(c.Tx), int(c.Ty))
		var wanted []GridPoint
		for _, p := range grid.Points {
			if eligible(c.Type, p.Lat) {
				wanted = append(wanted, p)
			}
		}
		var rows []*PointRow
		have := map[pkey]bool{}
		for _, r := range c.Rows {
			ft, err := time.Parse(time.RFC3339Nano, r.FetchedAt)
			if err != nil {
				t.Fatal(err)
			}
			rows = append(rows, &PointRow{Lat: r.Lat, Lon: r.Lon, StartTime: r.StartTime, Mag: r.Mag, Dir: r.Dir, HasData: r.HasData, FetchedAt: ft})
			have[keyOf(r.Lat, r.Lon)] = true
		}
		tile := PackTile(c.Type, c.Step, c.Tx, c.Ty, grid, wanted, rows)
		for _, p := range wanted {
			if !have[keyOf(p.Lat, p.Lon)] {
				tile.Partial = true
			}
		}
		got, _ := json.Marshal(tile)
		var gotV, wantV map[string]any
		json.Unmarshal(got, &gotV)
		json.Unmarshal(c.Tile, &wantV)
		if gotV["mag"] != wantV["mag"] || gotV["dir"] != wantV["dir"] {
			t.Errorf("%s %v/%v/%v: packed bytes differ", c.Type, c.Step, c.Tx, c.Ty)
		}
		if !reflect.DeepEqual(gotV, wantV) {
			delete(gotV, "mag")
			delete(gotV, "dir")
			delete(wantV, "mag")
			delete(wantV, "dir")
			t.Errorf("%s %v/%v/%v:\n got %v\nwant %v", c.Type, c.Step, c.Tx, c.Ty, gotV, wantV)
		}
	}
}

func TestTileGridAgainstTS(t *testing.T) {
	for _, c := range loadGold(t).Grids {
		g := TileGrid(c.Step, c.Tx, c.Ty)
		if g.Lat0 != c.Grid.Lat0 || g.Lon0 != c.Grid.Lon0 || g.Nx != c.Grid.Nx || g.Ny != c.Grid.Ny || len(g.Points) != len(c.Grid.Points) {
			t.Fatalf("grid %v/%d/%d header differs", c.Step, c.Tx, c.Ty)
		}
		for i, p := range c.Grid.Points {
			q := g.Points[i]
			if q.K != p.K || q.Lat != p.Lat || q.Lon != p.Lon {
				t.Errorf("grid %v/%d/%d point %d: got %+v want %+v", c.Step, c.Tx, c.Ty, i, q, p)
			}
		}
	}
}

func TestCheckTileAgainstTS(t *testing.T) {
	for _, c := range loadGold(t).RangeErrors {
		step, _ := strconv.ParseFloat(c.Step, 64)
		err := CheckTile(step, c.Tx, c.Ty)
		switch {
		case c.Error == nil && err != nil:
			t.Errorf("%v: unexpected %v", c, err)
		case c.Error != nil && (err == nil || err.Error() != *c.Error):
			t.Errorf("%s/%v/%v: got %v want %q", c.Step, c.Tx, c.Ty, err, *c.Error)
		}
	}
}

func TestParseSeries(t *testing.T) {
	body := []byte(`[{"hourly":{"time":[100,3700],"wind_speed_10m":[12.345,null],"wind_direction_10m":[359.6,null]}},
		{"hourly":{"time":[],"wind_speed_10m":[]}}]`)
	pts := []Point{{1, 2}, {3, 4}}
	outs := map[SeriesType]*outMap{Wind: newOutMap()}
	if err := parseSeries(body, []SeriesType{Wind}, pts, outs); err != nil {
		t.Fatal(err)
	}
	s := outs[Wind].vals[0]
	if s.Start != 100 || *s.Mag[0] != 12.3 || s.Mag[1] != nil || *s.Dir[0] != 360 || s.Dir[1] != nil {
		t.Fatalf("got %+v", s)
	}
	if s2 := outs[Wind].vals[1]; s2.Start != 0 || len(s2.Mag) != 0 {
		t.Fatalf("got %+v", s2)
	}
	// single object form; scalar dir = 0
	outs = map[SeriesType]*outMap{SeaLevel: newOutMap()}
	if err := parseSeries([]byte(`{"hourly":{"time":[5],"sea_level_height_msl":[-0.125]}}`), []SeriesType{SeaLevel}, pts[:1], outs); err != nil {
		t.Fatal(err)
	}
	if s := outs[SeaLevel].vals[0]; *s.Mag[0] != -0.12 || *s.Dir[0] != 0 {
		t.Fatalf("got %v %v", *s.Mag[0], *s.Dir[0])
	}
	if got := groupOf(WindGusts10m); len(got) != 9 || got[0] != Temperature2m {
		t.Fatalf("groupOf %v", got)
	}
	if pgArray([]*float64{outs[SeaLevel].vals[0].Mag[0], nil}) != "{-0.12,NULL}" || pgArray(nil) != "{}" {
		t.Fatal("pgArray")
	}
	if jsNum(-0.0*1) != "0" || jsNum(1e-7) != "1e-7" || jsNum(12.5) != "12.5" {
		t.Fatal("jsNum")
	}
	if toInt16(40000) != -25536 || toInt16(-40000) != 25536 || toInt16(-32768) != -32768 {
		t.Fatal("toInt16")
	}
}
