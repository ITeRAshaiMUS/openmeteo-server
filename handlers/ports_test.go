package handlers

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestPortsWpiSummary(t *testing.T) {
	var raw any
	_ = json.Unmarshal([]byte(`{"Harbor Size":"m","harborType":"CN","Shelter Afforded":"G","Channel Depth (m)":"10.50",
		"anDepth":0,"Tidal Range (m)":"1","Tugs - Assistance":"Y","suFuel":"n","Railway":"  ","chartNumber":71220,"Repairs":"x"}`), &raw)
	got, _ := json.Marshal(portsWpiSummary(raw))
	want := `[{"group":"Harbour","label":"Harbour size","value":"Medium"},{"group":"Harbour","label":"Harbour type","value":"CN"},` +
		`{"group":"Harbour","label":"Shelter","value":"G"},{"group":"Depths & limits","label":"Channel depth","value":"10.5 m"},` +
		`{"group":"Depths & limits","label":"Tidal range","value":"1 m"},{"group":"Services","label":"Tugs","value":"Yes"},` +
		`{"group":"Services","label":"Fuel oil","value":"No"},{"group":"Services","label":"Repairs","value":"x"},` +
		`{"group":"Reference","label":"Chart","value":"71220"}]`
	if g := strings.ReplaceAll(string(got), `\u0026`, "&"); g != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if s, _ := json.Marshal(portsWpiSummary(nil)); string(s) != "[]" {
		t.Errorf("nil: %s", s)
	}
}

func TestDlogCSVCell(t *testing.T) {
	for _, c := range []struct {
		v    any
		want string
	}{{nil, ""}, {"a,b", `"a,b"`}, {`x"y`, `"x""y"`}, {1.5, "1.5"}, {true, "true"}, {"l\nm", "\"l\nm\""}, {1e21, "1e+21"}} {
		if got := dlogCSVCell(c.v); got != c.want {
			t.Errorf("%v: %q want %q", c.v, got, c.want)
		}
	}
}
