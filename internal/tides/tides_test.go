package tides

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
)

// testdata/ts_gold.json was produced by running the original tides.ts (findExtremes, and getTides with
// the database pool mocked and Date.now fixed) under node.
type goldFile struct {
	Extremes []struct {
		Times    []float64       `json:"times"`
		Heights  []*float64      `json:"heights"`
		Extremes json.RawMessage `json:"extremes"`
	} `json:"extremes"`
	TideCases []struct {
		Lat       float64         `json:"lat"`
		Lon       float64         `json:"lon"`
		SeaLat    float64         `json:"seaLat"`
		SeaLon    float64         `json:"seaLon"`
		StartTime float64         `json:"startTime"`
		Heights   []*float64      `json:"heights"`
		NowMs     float64         `json:"nowMs"`
		Result    json.RawMessage `json:"result"`
	} `json:"tideCases"`
}

func sameJSON(t *testing.T, name string, got any, want json.RawMessage) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var g, w any
	json.Unmarshal(b, &g)
	json.Unmarshal(want, &w)
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s:\n got %s\nwant %s", name, b, want)
	}
}

func TestAgainstTS(t *testing.T) {
	b, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g goldFile
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	for _, c := range g.Extremes {
		sameJSON(t, "extremes", FindExtremes(c.Times, c.Heights), c.Extremes)
	}
	for _, c := range g.TideCases {
		row := &seriesRow{seaLat: c.SeaLat, seaLon: c.SeaLon, startTime: c.StartTime, stepSeconds: 900, heights: c.Heights}
		sameJSON(t, "getTides", BuildResult(c.Lat, c.Lon, rowToSeries(row), c.NowMs/1000), c.Result)
	}
	if len(g.Extremes) == 0 || len(g.TideCases) == 0 {
		t.Fatal("no cases")
	}
}

func TestUnavailableAndKeys(t *testing.T) {
	b, _ := json.Marshal(BuildResult(1, 2, nil, 0))
	if string(b) != `{"available":false,"reason":"No sea within about 110 km, so there's no tide prediction here."}` {
		t.Fatal(string(b))
	}
	if requestKey(-0.004, 103.125) != "-0.00,103.13" || requestKey(0, -0.0) != "0.00,0.00" {
		t.Fatal(requestKey(-0.004, 103.125))
	}
	if n := len(RingCandidates(0, 0)); n != 32 {
		t.Fatal(n)
	}
	for _, p := range RingCandidates(10, 179.95) {
		if p.Lon < -180 || p.Lon >= 180 {
			t.Fatal(p)
		}
	}
}

func TestMemoryOrder(t *testing.T) {
	memClear()
	for i := 0; i < memoryMax; i++ {
		memSet(string(rune('a'+i%26))+string(rune(i)), &Result{})
	}
	memSet(string(rune('a'))+string(rune(0)), &Result{}) // re-set keeps position
	memSet("new", &Result{})                             // evicts the first inserted key
	if _, ok := memory.m["a"+string(rune(0))]; ok || len(memory.m) != memoryMax {
		t.Fatalf("eviction: %d", len(memory.m))
	}
	memClear()
}
