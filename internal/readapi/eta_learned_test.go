package readapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

type etaLearnedReader struct {
	readstore.Reader
	asset    string
	lat, lon float64
	route    string
	since    time.Time
	fail     error
}

func (f *etaLearnedReader) EtaLearned(_ context.Context, asset string, lat, lon float64) (*readstore.EtaLearned, error) {
	f.asset, f.lat, f.lon = asset, lat, lon
	if f.fail != nil {
		return nil, f.fail
	}
	d := 12.5
	return &readstore.EtaLearned{
		ToPort:     &readstore.EtaZone{Key: "B", Name: "Port B", Kind: "port", DistanceKm: 1.5},
		Underway:   &readstore.EtaUnderway{VoyageID: 3, FromKey: "A", FromName: "Port A", Depart: time.Date(2026, 11, 20, 6, 0, 0, 123456789, time.UTC)},
		Route:      "A>B",
		DistToGoNm: &d,
		Speeds:     []readstore.EtaSpeed{{Route: "A>B", AssetID: "*", WaveBin: -1, HeadBin: -1, MedianKn: 9, P25Kn: 8, P75Kn: 10, Samples: 5, Voyages: 3}},
		Waits:      []readstore.EtaWait{},
	}, nil
}

func (f *etaLearnedReader) EtaAccuracy(_ context.Context, route, asset string, since time.Time) ([]readstore.EtaAccuracy, error) {
	f.route, f.asset, f.since = route, asset, since
	return []readstore.EtaAccuracy{}, f.fail
}

func TestEtaLearnedRoutes(t *testing.T) {
	f := &etaLearnedReader{}
	code, body := get(t, f, "/read/eta/learned?asset=a1&to=-6.1,106.88")
	if code != 200 || f.asset != "a1" || f.lat != -6.1 || f.lon != 106.88 ||
		body != `{"to_port":{"key":"B","name":"Port B","kind":"port","distance_km":1.5},`+
			`"underway":{"voyage_id":3,"from_key":"A","from_name":"Port A","depart":"2026-11-20T06:00:00.123456789Z"},`+
			`"route":"A>B","route_length_nm":null,"dist_to_go_nm":12.5,"wave_m":null,"wind_head_kn":null,`+
			`"speeds":[{"route":"A>B","asset_id":"*","wave_bin":-1,"head_bin":-1,"median_kn":9,"p25_kn":8,"p75_kn":10,"samples":5,"voyages":3}],"waits":[]}` {
		t.Fatalf("learned: %d %s", code, body)
	}
	for _, path := range []string{"/read/eta/learned?to=1,2", "/read/eta/learned?asset=a1", "/read/eta/learned?asset=a1&to=1",
		"/read/eta/learned?asset=a1&to=91,2", "/read/eta/learned?asset=a1&to=1,x", "/read/eta/learned?asset=a1&to=NaN,1"} {
		if code, _ := get(t, f, path); code != 400 {
			t.Errorf("%s: %d", path, code)
		}
	}

	if code, body := get(t, f, "/read/eta/accuracy?route=A%3EB&asset=a2&since=2026-11-01T00:00:00Z"); code != 200 || body != "[]" ||
		f.route != "A>B" || f.asset != "a2" || !f.since.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("accuracy: %d %s %q %q %v", code, body, f.route, f.asset, f.since)
	}
	if code, _ := get(t, f, "/read/eta/accuracy"); code != 200 || !f.since.IsZero() || f.route != "" {
		t.Fatalf("no filter: %d", code)
	}
	if code, _ := get(t, f, "/read/eta/accuracy?since=x"); code != 400 {
		t.Fatalf("bad since: %d", code)
	}
	f.fail = errors.New("db down")
	if code, body := get(t, f, "/read/eta/learned?asset=a1&to=1,2"); code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("error: %d %s", code, body)
	}
}
