package datalog

// Golden test against server/src/datalog/{ramus,types}.ts: testdata/ts_gold.json holds the TS
// flattenReading / columnsFor / labelFor results for the readings it lists.

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"
)

type dlGold struct {
	Readings [][2]string                `json:"readings"`
	Flats    [][2]json.RawMessage       `json:"flats"`
	Cols     map[string]json.RawMessage `json:"cols"`
	Labels   [][2]string                `json:"labels"`
}

func compact(t *testing.T, raw []byte) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestGolden(t *testing.T) {
	b, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g dlGold
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	bySection := map[string][]Values{}
	for i, r := range g.Readings {
		flat, err := FlattenReadingJSON(r[0], []byte(r[1]))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := json.Marshal(flat)
		if want := compact(t, g.Flats[i][1]); string(got) != want {
			t.Errorf("flatten %s:\n got %s\nwant %s", r[0], got, want)
		}
		bySection[r[0]] = append(bySection[r[0]], flat)
	}
	for s, want := range g.Cols {
		got, _ := json.Marshal(columnsFor(s, bySection[s]))
		if w := compact(t, want); string(got) != w {
			t.Errorf("columns %s:\n got %s\nwant %s", s, got, w)
		}
	}
	for _, l := range g.Labels {
		if got := LabelFor(l[0]); got != l[1] {
			t.Errorf("LabelFor(%q) = %q want %q", l[0], got, l[1])
		}
	}
}

func TestWeatherCodeName(t *testing.T) {
	for code, want := range map[float64]string{0: "Clear", 99: "Thunderstorm, hail", 4: "Code 4", 2.5: "Code 2.5"} {
		if got := WeatherCodeName(code); got != want {
			t.Errorf("%v: %q want %q", code, got, want)
		}
	}
}
