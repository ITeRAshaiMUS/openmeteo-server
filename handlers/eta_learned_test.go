package handlers

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/readstore"
)

func TestETALearned(t *testing.T) {
	ptrf := func(f float64) *float64 { return &f }
	fixTime := time.Date(2026, 11, 30, 3, 4, 5, 678_901_000, time.UTC)
	var learned *readstore.EtaLearned
	var learnedErr error
	var gotAsset string
	var gotLat, gotLon float64
	e := &etaAPI{
		latestFix: func(context.Context, string) (*etaFix, error) {
			return &etaFix{Time: fixTime, Lat: -6, Lon: 106, Speed: ptrf(7), Name: "Kapal"}, nil
		},
		route: func(_ context.Context, _ string, from, to eta.LonLat, _ float64, _ bool) (*eta.Plan, time.Time, error) {
			return &eta.Plan{Path: []eta.LonLat{from, to}, Approach: [][]eta.LonLat{}, Passages: []string{}, Method: "detailed"}, fixTime, nil
		},
		learned: func(_ context.Context, asset string, lat, lon float64) (*readstore.EtaLearned, error) {
			gotAsset, gotLat, gotLon = asset, lat, lon
			return learned, learnedErr
		},
	}
	mux := etaTestMux(e)
	full := func() *readstore.EtaLearned {
		return &readstore.EtaLearned{
			ToPort:     &readstore.EtaZone{Key: "B", Name: "Port B", Kind: "port"},
			Underway:   &readstore.EtaUnderway{VoyageID: 3, FromKey: "A", FromName: "Port A", Depart: fixTime.Add(-time.Hour)},
			Route:      "A>B",
			DistToGoNm: ptrf(50),
			Speeds: []readstore.EtaSpeed{
				{Route: "A>B", AssetID: "*", WaveBin: -1, HeadBin: -1, MedianKn: 10, P25Kn: 8, P75Kn: 12, Samples: 40, Voyages: 5},
				{Route: "A>B", AssetID: "X", WaveBin: -1, HeadBin: -1, MedianKn: 20, P25Kn: 20, P75Kn: 20, Samples: 4, Voyages: 2}, // too few voyages
			},
			Waits: []readstore.EtaWait{{PortKey: "B", AssetID: "*", MedianMin: 120, P75Min: 200, Samples: 4}},
		}
	}

	learned = full()
	status, raw := etaGet(t, mux, "/eta?asset=X&to=-5,106")
	body := raw.(map[string]any)
	want := map[string]any{
		"eta": "2026-11-30T08:04:05.678Z", "earlyEta": "2026-11-30T07:14:05.678Z", "lateEta": "2026-11-30T09:19:05.678Z",
		"berthEta": "2026-11-30T10:04:05.678Z", "speedKnots": 10.0, "speedLowKnots": 8.0, "speedHighKnots": 12.0,
		"level": "route", "samples": 40.0, "voyages": 5.0, "portWaitMinutes": 120.0, "waitLevel": "port",
		"route": "A>B", "fromPort": "Port A", "toPort": "Port B", "distanceNm": 50.0, "distanceSource": "route",
	}
	if status != 200 || gotAsset != "X" || gotLat != -5 || gotLon != 106 {
		t.Fatalf("%d %v (%q %v %v)", status, body, gotAsset, gotLat, gotLon)
	}
	if d := etaSame(want, body["learned"], "learned"); d != "" {
		t.Fatalf("learned: %s", d)
	}
	// The other fields keep today's speed chain.
	if body["speedKnots"] != 7.0 || body["speedSource"] != "current" {
		t.Fatalf("baseline changed: %v", body)
	}

	// No route distance: the plan's; no known ports, no wait.
	learned = full()
	learned.DistToGoNm, learned.ToPort, learned.Route = nil, nil, ""
	learned.Speeds = append(learned.Speeds, readstore.EtaSpeed{Route: "*", AssetID: "X", WaveBin: -1, HeadBin: -1, MedianKn: 6, P25Kn: 5, P75Kn: 7, Samples: 9, Voyages: 3})
	_, raw = etaGet(t, mux, "/eta?asset=X&to=-5,106")
	body = raw.(map[string]any)
	l, _ := body["learned"].(map[string]any)
	if l == nil || l["distanceSource"] != "plan" || l["distanceNm"] != body["distanceNm"] || l["level"] != "vessel" ||
		l["route"] != nil || l["toPort"] != nil || l["berthEta"] != nil || l["portWaitMinutes"] != nil || l["waitLevel"] != nil || l["fromPort"] != "Port A" {
		t.Fatalf("plan distance: %v", body["learned"])
	}

	// Too few voyages, nothing learned, or a failed read: no "learned" at all.
	for _, c := range []struct {
		l   *readstore.EtaLearned
		err error
	}{
		{&readstore.EtaLearned{Route: "A>B", Speeds: []readstore.EtaSpeed{}, Waits: []readstore.EtaWait{}}, nil},
		{nil, nil},
		{nil, errors.New("collector down")},
	} {
		learned, learnedErr = c.l, c.err
		status, raw := etaGet(t, mux, "/eta?asset=X&to=-5,106")
		if _, ok := raw.(map[string]any)["learned"]; status != 200 || ok {
			t.Errorf("%+v: %d %v", c, status, raw)
		}
	}
}

func TestETAAccuracy(t *testing.T) {
	var gotRoute, gotAsset string
	var gotSince time.Time
	fail := false
	e := &etaAPI{accuracy: func(_ context.Context, route, asset string, since time.Time) ([]readstore.EtaAccuracy, error) {
		gotRoute, gotAsset, gotSince = route, asset, since
		if fail {
			return nil, errors.New("db down")
		}
		mae := 12.5
		return []readstore.EtaAccuracy{{Model: "learned-v1", Count: 3, MAEMin: 12.5, MedianAbsMin: 10, BiasMin: -2,
			ByHorizon: []readstore.EtaHorizon{{Horizon: "0-6h", Count: 3, MAEMin: &mae}, {Horizon: "6-24h"}, {Horizon: ">24h"}}}}, nil
	}}
	mux := etaTestMux(e)
	code, body := serve(t, mux, "/eta/accuracy?route=A%3EB&asset=X&since=2026-11-01")
	if code != 200 || gotRoute != "A>B" || gotAsset != "X" || !gotSince.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) ||
		body != `[{"model":"learned-v1","count":3,"mae_min":12.5,"median_abs_min":10,"bias_min":-2,"by_horizon":[{"horizon":"0-6h","count":3,"mae_min":12.5},{"horizon":"6-24h","count":0,"mae_min":null},{"horizon":">24h","count":0,"mae_min":null}]}]` {
		t.Fatalf("%d %s (%q %q %v)", code, body, gotRoute, gotAsset, gotSince)
	}
	if code, _ := serve(t, mux, "/eta/accuracy"); code != 200 || !gotSince.IsZero() || gotRoute != "" {
		t.Fatalf("no filters: %d %v", code, gotSince)
	}
	if code, _ := serve(t, mux, "/eta/accuracy?since=yesterday"); code != 400 {
		t.Fatalf("bad since: %d", code)
	}
	fail = true
	if code, _ := serve(t, mux, "/eta/accuracy"); code != 500 {
		t.Fatalf("error: %d", code)
	}
}

// MODE=backend: the learned ETA and the accuracy come from the collector's Read API.
func TestETALearnedThroughReadAPI(t *testing.T) {
	var learnedQuery, accQuery string
	remoteReader(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/read/eta/fix":
			w.Write([]byte(`{"time":"2026-11-30T03:00:00Z","lat":-6,"lon":106,"speed":7,"avg":null,"name":"K"}`))
		case "/read/eta/learned":
			learnedQuery = r.URL.RawQuery
			w.Write([]byte(`{"to_port":{"key":"B","name":"Port B","kind":"port","distance_km":0},"underway":null,"route":"","route_length_nm":null,
				"dist_to_go_nm":null,"wave_m":null,"wind_head_kn":null,
				"speeds":[{"route":"*","asset_id":"X","wave_bin":-1,"head_bin":-1,"median_kn":10,"p25_kn":9,"p75_kn":11,"samples":8,"voyages":4}],"waits":[]}`))
		case "/read/eta/accuracy":
			accQuery = r.URL.RawQuery
			w.Write([]byte(`null`))
		default:
			http.NotFound(w, r)
		}
	})
	e := &etaAPI{
		latestFix: func(ctx context.Context, id string) (*etaFix, error) {
			return readerFor(nil).EtaFix(ctx, id, eta.MinMovingKn)
		},
		route: func(_ context.Context, _ string, from, to eta.LonLat, _ float64, _ bool) (*eta.Plan, time.Time, error) {
			return &eta.Plan{Path: []eta.LonLat{from, to}, Approach: [][]eta.LonLat{}, Method: "lanes"}, time.Now(), nil
		},
		learned: func(ctx context.Context, id string, lat, lon float64) (*readstore.EtaLearned, error) {
			return readerFor(nil).EtaLearned(ctx, id, lat, lon)
		},
		accuracy: func(ctx context.Context, route, id string, since time.Time) ([]readstore.EtaAccuracy, error) {
			return readerFor(nil).EtaAccuracy(ctx, route, id, since)
		},
	}
	mux := etaTestMux(e)
	status, raw := etaGet(t, mux, "/eta?asset=X&to=-5.5,106.25")
	l, _ := raw.(map[string]any)["learned"].(map[string]any)
	if status != 200 || learnedQuery != "asset=X&to=-5.5%2C106.25" || l == nil || l["level"] != "vessel" || l["toPort"] != "Port B" || l["speedKnots"] != 10.0 {
		t.Fatalf("%d %v (query %q)", status, raw, learnedQuery)
	}
	if code, body := serve(t, mux, "/eta/accuracy?asset=X&since=2026-11-01T07:00:00%2B07:00"); code != 200 || body != "[]" ||
		accQuery != "asset=X&since=2026-11-01T00%3A00%3A00Z" {
		t.Fatalf("accuracy: %d %s (query %q)", code, body, accQuery)
	}
}
