package svcclient

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestReadEtaLearned(t *testing.T) {
	var gotQuery string
	srv := server(t, func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.RawQuery
		switch r.URL.Path {
		case "/read/eta/learned":
			if r.URL.Query().Get("asset") == "none" {
				w.Write([]byte(`null`))
				return
			}
			w.Write([]byte(`{"to_port":null,"underway":{"voyage_id":3,"from_key":"A","from_name":"Port A","depart":"2026-11-20T13:00:00.5+07:00"},
				"route":"","route_length_nm":null,"dist_to_go_nm":null,"wave_m":1.2,"wind_head_kn":null,
				"speeds":[{"route":"*","asset_id":"a","wave_bin":1,"head_bin":-1,"median_kn":9,"p25_kn":8,"p75_kn":10,"samples":5,"voyages":3}],
				"waits":[{"port_key":"B","asset_id":"*","median_min":60,"p75_min":90,"samples":4}]}`))
		case "/read/eta/accuracy":
			w.Write([]byte(`null`))
		default:
			http.NotFound(w, r)
		}
	})
	c := NewCollector(srv.URL, nil)
	ctx := context.Background()

	l, err := c.EtaLearned(ctx, "a&1", -6.5, 106.25)
	if err != nil || l == nil || l.ToPort != nil || l.Underway == nil || !l.Underway.Depart.Equal(time.Date(2026, 11, 20, 6, 0, 0, 500_000_000, time.UTC)) ||
		l.WaveM == nil || *l.WaveM != 1.2 || len(l.Speeds) != 1 || len(l.Waits) != 1 {
		t.Fatalf("learned: %+v %v", l, err)
	}
	if gotQuery != "asset=a%261&to=-6.5%2C106.25" {
		t.Fatalf("learned query %q", gotQuery)
	}
	tb := l.Tables()
	if tb.Speeds[0].WaveBin != 1 || tb.Speeds[0].MedianKn != 9 || tb.Waits[0].PortKey != "B" || tb.Waits[0].Samples != 4 {
		t.Fatalf("tables %+v", tb)
	}
	if l, err := c.EtaLearned(ctx, "none", 0, 0); err != nil || l != nil {
		t.Fatalf("none: %v %v", l, err)
	}

	acc, err := c.EtaAccuracy(ctx, "A>B", "a", time.Date(2026, 11, 1, 7, 0, 0, 0, time.FixedZone("WIB", 7*3600)))
	if err != nil || acc == nil || gotQuery != "asset=a&route=A%3EB&since=2026-11-01T00%3A00%3A00Z" {
		t.Fatalf("accuracy: %v %v %q", acc, err, gotQuery)
	}
	if _, err := c.EtaAccuracy(ctx, "", "", time.Time{}); err != nil || gotQuery != "" {
		t.Fatalf("no filters: %v %q", err, gotQuery)
	}
}
