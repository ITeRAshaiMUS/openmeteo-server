package ramus

import (
	"testing"
	"time"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/notify/store"
)

func TestSaNorm(t *testing.T) {
	for in, want := range map[string]string{"Citra 55": "citra55", "citra55": "citra55", "MEGAWATI-114 (TB)": "megawati114tb", "Ünï": "n", "": ""} {
		if got := saNorm(in); got != want {
			t.Errorf("saNorm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSaClientMap(t *testing.T) {
	s := func(v string) *string { return &v }
	rows := []saAssetName{
		{AssetID: "1", Name: s("Citra 55"), Display: s("Citra 55")},
		{AssetID: "2", Name: s("MV Old"), Display: s("Megawati 114")},
		{AssetID: "3", Name: nil, Display: nil},
		{AssetID: "4", Name: s(""), Display: s("Kapal Empat")},
	}
	m := saClientMap(rows, []config.Rename{{From: "mw-114", To: "megawati114"}, {From: "X1", To: "3"}, {From: "Ghost", To: "nowhere"}})
	want := map[string]string{"citra55": "1", "mvold": "2", "megawati114": "2", "kapalempat": "4", "mw114": "2", "x1": "3", "ghost": "nowhere"}
	if len(m) != len(want) {
		t.Fatalf("map %v", m)
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s → %q, want %q (%v)", k, m[k], v, m)
		}
	}
}

func TestSaMerge(t *testing.T) {
	a := func(id float64, msg string) saRemoteAlert { return saRemoteAlert{ID: id, Message: msg} }
	out := saMerge([]saRemoteAlert{a(3, "r3"), a(2, "r2")}, []saRemoteAlert{a(5, "f5"), a(3, "f3")}, []saRemoteAlert{a(2, "o2"), a(1, "o1")})
	want := []struct {
		id      float64
		msg     string
		history bool
	}{{3, "f3", false}, {2, "r2", false}, {5, "f5", false}, {1, "o1", true}}
	if len(out) != len(want) {
		t.Fatalf("%+v", out)
	}
	for i, w := range want {
		if out[i].ID != w.id || out[i].Message != w.msg || out[i].history != w.history {
			t.Errorf("%d: %+v want %+v", i, out[i], w)
		}
	}
}

func TestSaShouldAnnounce(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	asset := "7"
	base := saRemoteAlert{AlertKey: "ONAC_OFF", ClientID: "citra55", Level: "warning", Status: "firing", FirstFiredAt: "2026-01-01T10:00:00Z"}
	f := store.ShipAlertFilter{MinLevel: "WARNING", Ships: store.ShipSelection{Mode: "all"}, MutedKeys: []string{}}
	if !saShouldAnnounce(base, true, &asset, f, now) {
		t.Fatal("base not announced")
	}
	cases := []struct {
		name string
		mod  func(a *saRemoteAlert, f *store.ShipAlertFilter, isNew *bool, id **string)
		want bool
	}{
		{"not new", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { *n = false }, false},
		{"history", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.history = true }, false},
		{"resolved", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.Status = "resolved" }, false},
		{"info below warning", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.Level = "INFO" }, false},
		{"critical", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.Level = "Critical" }, true},
		{"unknown level", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.Level = "DEBUG" }, false},
		{"off", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { f.MinLevel = "off" }, false},
		{"min info", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			f.MinLevel = "info"
			a.Level = "INFO"
		}, true},
		{"old", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			a.FirstFiredAt = "2026-01-01T05:59:00Z"
		}, false},
		{"bad date", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { a.FirstFiredAt = "garbage" }, true},
		{"muted", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			f.MutedKeys = []string{"ONAC_OFF"}
		}, false},
		{"mine unmatched", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			f.Ships.Mode = "mine"
			*id = nil
		}, false},
		{"mine matched", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) { f.Ships.Mode = "mine" }, true},
		{"list miss", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			f.Ships = store.ShipSelection{Mode: "list", IDs: []string{"x"}}
		}, false},
		{"list hit", func(a *saRemoteAlert, f *store.ShipAlertFilter, n *bool, id **string) {
			f.Ships = store.ShipSelection{Mode: "list", IDs: []string{"citra55"}}
		}, true},
	}
	for _, c := range cases {
		a, ff, n, id := base, f, true, &asset
		c.mod(&a, &ff, &n, &id)
		if got := saShouldAnnounce(a, n, id, ff, now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
