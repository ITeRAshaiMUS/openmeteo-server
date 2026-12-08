package ports

// Golden test against the TS implementation: testdata/ts_gold.json is produced by running
// server/src/ports/{sources,import}.ts (with its pure helpers exported) on the bundled CSVs and on
// the WPI fixtures in testdata.

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"os"
	"reflect"
	"testing"
)

type goldZone struct {
	Key      string       `json:"key"`
	Name     string       `json:"name"`
	Label    string       `json:"label"`
	Sublabel string       `json:"sublabel"`
	Centre   [2]float64   `json:"centre"`
	Cells    []string     `json:"cells"`
	Ring     [][2]float64 `json:"ring"`
}

type goldMatch struct {
	Key         string   `json:"key"`
	Locode      *string  `json:"locode"`
	LocodeName  *string  `json:"locode_name"`
	LocodeMatch *string  `json:"locode_match"`
	WpiNumber   *float64 `json:"wpi_number"`
	WpiMatch    *string  `json:"wpi_match"`
	Category    string   `json:"category"`
}

type goldWpi struct {
	Ports  []WpiPort `json:"ports"`
	Source string    `json:"source"`
}

type gold struct {
	CellCount  int               `json:"cellCount"`
	FirstCell  GfwAnchorage      `json:"firstCell"`
	Locodes    []Locode          `json:"locodes"`
	WpiCsv     goldWpi           `json:"wpiCsv"`
	WpiJSON    goldWpi           `json:"wpiJson"`
	Zones      []goldZone        `json:"zones"`
	MatchNoWpi []goldMatch       `json:"matchNoWpi"`
	MatchCsv   []goldMatch       `json:"matchCsv"`
	MatchJSON  []goldMatch       `json:"matchJson"`
	Tokens     [][2]any          `json:"tokens"`
	Scores     [][3]any          `json:"scores"`
	Titles     [][2]string       `json:"titles"`
	Coords     [][2]any          `json:"coords"`
	CSV        []json.RawMessage `json:"csv"`
}

func loadGold(t *testing.T) gold {
	t.Helper()
	b, err := os.ReadFile("testdata/ts_gold.json")
	if err != nil {
		t.Fatal(err)
	}
	var g gold
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func bundled(t *testing.T) ([]GfwAnchorage, []Locode) {
	t.Helper()
	gt, err := BundledFile(PublicGfwFile)
	if err != nil {
		t.Fatal(err)
	}
	lt, err := BundledFile(LocodeFile)
	if err != nil {
		t.Fatal(err)
	}
	return ParseGfw(string(gt), "IDN"), ParseLocodes(string(lt), "ID")
}

func jsonEq(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	var gv, wv any
	_ = json.Unmarshal(g, &gv)
	_ = json.Unmarshal(w, &wv)
	if !reflect.DeepEqual(gv, wv) {
		t.Errorf("%s:\n got %s\nwant %s", what, g, w)
	}
}

func TestSourcesGolden(t *testing.T) {
	g := loadGold(t)
	cells, locodes := bundled(t)
	if len(cells) != g.CellCount {
		t.Fatalf("cells: got %d want %d", len(cells), g.CellCount)
	}
	jsonEq(t, "first cell", cells[0], g.FirstCell)
	jsonEq(t, "locodes", locodes, g.Locodes)
	for _, c := range []struct {
		file string
		want goldWpi
	}{{"testdata/wpi-fixture.csv", g.WpiCsv}, {"testdata/wpi-fixture.json", g.WpiJSON}} {
		ports, source, err := ReadWpi(context.Background(), c.file, nil)
		if err != nil {
			t.Fatal(err)
		}
		if source != c.file {
			t.Errorf("source %q", source)
		}
		jsonEq(t, c.file, ports, c.want.Ports)
		// Raw keeps the published key order.
		for i, p := range ports {
			if i < len(c.want.Ports) && len(p.Raw) == len(c.want.Ports[i].Raw) {
				for k := range p.Raw {
					if p.Raw[k].Key != c.want.Ports[i].Raw[k].Key {
						t.Errorf("%s raw key order %d: %q vs %q", c.file, i, p.Raw[k].Key, c.want.Ports[i].Raw[k].Key)
					}
				}
			}
		}
	}
	for _, c := range g.Coords {
		got := ParseCoord(c[0].(string))
		if c[1] == nil {
			if got != nil {
				t.Errorf("ParseCoord(%q) = %v, want null", c[0], *got)
			}
		} else if got == nil || *got != c[1].(float64) {
			t.Errorf("ParseCoord(%q) = %v, want %v", c[0], got, c[1])
		}
	}
	rows := ParseCSV("\ufeffa, b ,c\r\n1,\"x,\"\"y\"\"\",3\n\n\"q\"w,e\r\n,\n")
	if len(rows) != len(g.CSV) {
		t.Fatalf("csv rows %d want %d", len(rows), len(g.CSV))
	}
	for i, r := range rows {
		b, _ := json.Marshal(r)
		var want bytes.Buffer
		_ = json.Compact(&want, g.CSV[i])
		if string(b) != want.String() {
			t.Errorf("csv row %d: %s want %s", i, b, g.CSV[i])
		}
	}
}

func TestNamesGolden(t *testing.T) {
	g := loadGold(t)
	for _, c := range g.Tokens {
		jsonEq(t, "tokens "+c[0].(string), Tokens(c[0].(string)), c[1])
	}
	for _, c := range g.Scores {
		if got := NameScore(c[0].(string), c[1].(string)); got != c[2].(float64) {
			t.Errorf("NameScore(%q, %q) = %v want %v", c[0], c[1], got, c[2])
		}
	}
	for _, c := range g.Titles {
		if got := TitleCase(c[0]); got != c[1] {
			t.Errorf("TitleCase(%q) = %q want %q", c[0], got, c[1])
		}
	}
}

func TestZonesGolden(t *testing.T) {
	g := loadGold(t)
	cells, locodes := bundled(t)
	zones := BuildZones(cells)
	if len(zones) != len(g.Zones) {
		t.Fatalf("zones: got %d want %d", len(zones), len(g.Zones))
	}
	for i, z := range zones {
		w := g.Zones[i]
		if z.Key != w.Key || z.Name != w.Name || z.Label != w.Label || z.Sublabel != w.Sublabel {
			t.Errorf("zone %d: got %q %q %q %q want %q %q %q %q", i, z.Key, z.Name, z.Label, z.Sublabel, w.Key, w.Name, w.Label, w.Sublabel)
		}
		if math.Abs(z.Centre[0]-w.Centre[0]) > 1e-12 || math.Abs(z.Centre[1]-w.Centre[1]) > 1e-12 {
			t.Errorf("zone %s centre %v want %v", z.Key, z.Centre, w.Centre)
		}
		ids := make([]string, len(z.Cells))
		for k, c := range z.Cells {
			ids[k] = c.S2ID
		}
		jsonEq(t, "cells "+z.Key, ids, w.Cells)
		jsonEq(t, "ring "+z.Key, z.Outline(), w.Ring)
	}
	gt, _ := readWpiFixture(t, "testdata/wpi-fixture.csv")
	gj, _ := readWpiFixture(t, "testdata/wpi-fixture.json")
	for _, c := range []struct {
		name string
		wpi  []WpiPort
		want []goldMatch
	}{{"no wpi", nil, g.MatchNoWpi}, {"wpi csv", gt, g.MatchCsv}, {"wpi json", gj, g.MatchJSON}} {
		sc := newScorer()
		for i, z := range zones {
			m := sc.classify(z, c.wpi, locodes)
			got := goldMatch{Key: z.Key, Locode: m.Locode, LocodeName: m.LocodeName, LocodeMatch: m.LocodeMatch, WpiMatch: m.WpiMatch, Category: m.Category}
			if m.Wpi != nil {
				got.WpiNumber = m.Wpi.Number
			}
			jsonEq(t, c.name+" "+z.Key, got, c.want[i])
		}
	}
}

func readWpiFixture(t *testing.T, file string) ([]WpiPort, string) {
	t.Helper()
	p, s, err := ReadWpi(context.Background(), file, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p, s
}
