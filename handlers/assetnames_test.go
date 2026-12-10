package handlers

// The ship alert, facet and rule routes fill asset names in Go (from the collector in MODE=backend);
// these check the merge, the ordering and the degrade to ids when no names can be read.

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
)

func TestShipAlertsNames(t *testing.T) {
	rows := []map[string]any{
		{"client_id": "satu01", "asset_id": "a1"},
		{"client_id": "x", "asset_id": "a3"}, // asset without a name
		{"client_id": "other99", "asset_id": nil},
		{"client_id": nil, "asset_id": nil},
	}
	shipAlertsNames(rows, map[string]string{"a1": "KM Satu"})
	want := []any{"KM Satu", "x", "other99", nil}
	for i, row := range rows {
		if row["ship_name"] != want[i] {
			t.Errorf("row %d ship_name %v, want %v", i, row["ship_name"], want[i])
		}
	}
}

func TestShipFacetNames(t *testing.T) {
	rows := []map[string]any{
		{"id": "other99", "assets": nil, "mine": false, "total": 1, "firing": 1},
		{"id": "tiga03", "assets": []any{"zz"}, "mine": true, "total": 1, "firing": 1},
		{"id": "satu01", "assets": []any{"a1"}, "mine": true, "total": 2, "firing": 2},
		{"id": "dua02", "assets": []string{"a2", "a1"}, "mine": true, "total": 1, "firing": 0},
		{"id": "abc", "assets": nil, "mine": false, "total": 1, "firing": 0},
	}
	shipFacetNames(rows, map[string]string{"a1": "KM Satu", "a2": "TB Dua Baru"})
	b, _ := json.Marshal(rows)
	// dua02 takes the greatest of its names (max() in SQL); tiga03 (lower case) sorts after "TB".
	want := `[{"firing":2,"id":"satu01","mine":true,"name":"KM Satu","total":2},` +
		`{"firing":0,"id":"dua02","mine":true,"name":"TB Dua Baru","total":1},` +
		`{"firing":1,"id":"tiga03","mine":true,"name":"tiga03","total":1},` +
		`{"firing":0,"id":"abc","mine":false,"name":"abc","total":1},` +
		`{"firing":1,"id":"other99","mine":false,"name":"other99","total":1}]`
	if string(b) != want {
		t.Fatalf("facets\n got %s\nwant %s", b, want)
	}
}

func TestRuleAssetNames(t *testing.T) {
	rows := []map[string]any{{"asset_id": "a1"}, {"asset_id": "gone"}, {"asset_id": nil}}
	ruleAssetNames(rows, map[string]string{"a1": "KM Satu"})
	if rows[0]["asset_name"] != "KM Satu" || rows[1]["asset_name"] != nil || rows[2]["asset_name"] != nil {
		t.Fatalf("asset_name %v", rows)
	}
	if _, ok := rows[2]["asset_name"]; !ok {
		t.Fatal("asset_name must be present (null)")
	}
}

// With the collector failing and no cached copy, names degrade to ids / null, never an error.
func TestAssetNamesDegrade(t *testing.T) {
	var calls atomic.Int32
	var fail atomic.Bool
	fail.Store(true)
	SetReader(NewRemoteReader(assetServer(t, &calls, &fail)))
	t.Cleanup(func() { SetReader(nil) })
	names := assetNames(context.Background(), nil)

	alerts := []map[string]any{{"client_id": "satu01", "asset_id": "a1"}}
	shipAlertsNames(alerts, names)
	facets := []map[string]any{{"id": "satu01", "assets": []any{"a1"}, "mine": true}}
	shipFacetNames(facets, names)
	rules := []map[string]any{{"asset_id": "a1"}}
	ruleAssetNames(rules, names)
	if alerts[0]["ship_name"] != "satu01" || facets[0]["name"] != "satu01" || rules[0]["asset_name"] != nil {
		t.Fatalf("degraded: %v %v %v", alerts, facets, rules)
	}

	// Collector answering: the names come from it.
	fail.Store(false)
	SetReader(NewRemoteReader(assetServer(t, &calls, &fail)))
	names = assetNames(context.Background(), nil)
	shipAlertsNames(alerts, names)
	if alerts[0]["ship_name"] != "KM Satu" {
		t.Fatalf("remote names: %v", alerts)
	}
}
