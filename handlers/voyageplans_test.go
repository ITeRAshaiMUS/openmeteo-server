package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/svcclient"
	"openmeteo-server/internal/voyage"
)

func planRequest(h http.Handler, method, path, body string) (int, string) {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec.Code, strings.TrimSpace(rec.Body.String())
}

func TestVoyagePlans(t *testing.T) {
	var listAsset string
	var listOpen bool
	var created *readstore.NewVoyagePlan
	var zoneCalls int
	var closedID int64
	fail := false
	a := &voyagePlanAPI{
		list: func(_ context.Context, asset string, open bool) ([]readstore.VoyagePlan, error) {
			listAsset, listOpen = asset, open
			return []readstore.VoyagePlan{}, nil
		},
		create: func(_ context.Context, p readstore.NewVoyagePlan) (*readstore.VoyagePlan, error) {
			created = &p
			if fail {
				return nil, errors.New("db down")
			}
			return &readstore.VoyagePlan{ID: 5, AssetID: p.AssetID, ToPortKey: p.ToPortKey, ToName: p.ToName, ToLat: p.ToLat, ToLon: p.ToLon,
				DraftM: p.DraftM, CreatedAt: "2026-12-01T00:00:00.000Z"}, nil
		},
		close: func(_ context.Context, id int64) (*readstore.VoyagePlan, error) {
			closedID = id
			if id == 9 {
				return nil, nil
			}
			c := "2026-12-02T00:00:00.000Z"
			return &readstore.VoyagePlan{ID: id, AssetID: "A", CreatedAt: "2026-12-01T00:00:00.000Z", ClosedAt: &c}, nil
		},
		zone: func(_ context.Context, lat, lon, maxKm float64) (*voyage.ZoneMatch, error) {
			zoneCalls++
			if maxKm != 5 {
				t.Errorf("maxKm %v", maxKm)
			}
			if lat == -6.1 {
				return &voyage.ZoneMatch{Key: "IDTPP", Name: "Tanjung Priok", Kind: "port"}, nil
			}
			return nil, nil
		},
	}
	mux := http.NewServeMux()
	a.register(mux)

	if code, body := planRequest(mux, "GET", "/voyage-plans?asset=A&open=1", ""); code != 200 || body != "[]" || listAsset != "A" || !listOpen {
		t.Fatalf("list: %d %s %q %v", code, body, listAsset, listOpen)
	}
	if code, _ := planRequest(mux, "GET", "/voyage-plans", ""); code != 200 || listAsset != "" || listOpen {
		t.Fatalf("list all: %d", code)
	}
	if code, _ := planRequest(mux, "GET", "/voyage-plans?open=maybe", ""); code != 400 {
		t.Fatalf("bad open: %d", code)
	}

	// Destination resolved to a zone; its name fills toName.
	code, body := planRequest(mux, "POST", "/voyage-plans",
		`{"assetId":" A ","to":{"lat":-6.1,"lon":106.88},"plannedDepart":"2026-12-03T08:00:00+07:00","draftM":6.5}`)
	if code != 200 || body != `{"id":5,"asset_id":"A","to_port_key":"IDTPP","to_name":"Tanjung Priok","to_lat":-6.1,"to_lon":106.88,"planned_depart_ts":null,"draft_m":6.5,"created_at":"2026-12-01T00:00:00.000Z","closed_at":null}` ||
		created.PlannedDepart == nil || !created.PlannedDepart.Equal(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC)) {
		t.Fatalf("create: %d %s %+v", code, body, created)
	}
	// A given key and name are kept, no lookup.
	zoneCalls = 0
	if code, _ := planRequest(mux, "POST", "/voyage-plans", `{"assetId":"A","to":{"lat":-6.1,"lon":106.88},"toPortKey":"extra:3","toName":"Jetty"}`); code != 200 ||
		zoneCalls != 0 || *created.ToPortKey != "extra:3" || *created.ToName != "Jetty" {
		t.Fatalf("given key: %d %d %+v", code, zoneCalls, created)
	}
	// A typed name wins over the zone's; no zone: a bare position.
	if code, _ := planRequest(mux, "POST", "/voyage-plans", `{"assetId":"A","to":{"lat":-6.1,"lon":106.88},"toName":"Priok"}`); code != 200 || *created.ToName != "Priok" || *created.ToPortKey != "IDTPP" {
		t.Fatalf("typed name: %d %+v", code, created)
	}
	if code, _ := planRequest(mux, "POST", "/voyage-plans", `{"assetId":"A","to":{"lat":1,"lon":2}}`); code != 200 || created.ToPortKey != nil || created.ToName != nil {
		t.Fatalf("bare: %d %+v", code, created)
	}

	created = nil
	for _, b := range []string{``, `nope`, `{}`, `{"assetId":"  ","to":{"lat":1,"lon":2}}`, `{"assetId":"A"}`, `{"assetId":"A","to":{"lat":1}}`,
		`{"assetId":"A","to":{"lat":91,"lon":2}}`, `{"assetId":"A","to":{"lat":1,"lon":-181}}`, `{"assetId":"A","to":{"lat":"1","lon":2}}`,
		`{"assetId":"A","to":{"lat":1,"lon":2},"draftM":0}`, `{"assetId":"A","to":{"lat":1,"lon":2},"draftM":31}`,
		`{"assetId":"A","to":{"lat":1,"lon":2},"plannedDepart":"tomorrow"}`,
		`{"assetId":"A","to":{"lat":1,"lon":2},"toName":"` + strings.Repeat("x", 101) + `"}`} {
		if code, out := planRequest(mux, "POST", "/voyage-plans", b); code != 400 {
			t.Errorf("%s: %d %s, want 400", b, code, out)
		}
	}
	if created != nil {
		t.Errorf("created on a bad request: %+v", created)
	}
	fail = true
	if code, _ := planRequest(mux, "POST", "/voyage-plans", `{"assetId":"A","to":{"lat":1,"lon":2}}`); code != 500 {
		t.Errorf("error: %d", code)
	}

	if code, body := planRequest(mux, "DELETE", "/voyage-plans/7", ""); code != 200 || closedID != 7 || !strings.Contains(body, `"closed_at":"2026-12-02T00:00:00.000Z"`) {
		t.Fatalf("close: %d %s", code, body)
	}
	if code, _ := planRequest(mux, "DELETE", "/voyage-plans/9", ""); code != 404 {
		t.Fatalf("unknown: %d", code)
	}
	if code, _ := planRequest(mux, "DELETE", "/voyage-plans/x", ""); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
}

// MODE=backend: the plans live in the collector's database, so every route goes there.
func TestVoyagePlansProxied(t *testing.T) {
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Method+" "+r.URL.RequestURI())
		w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	j, err := NewRemoteJobs(svcclient.NewCollector(srv.URL, nil), svcclient.NewAlerts(srv.URL, nil))
	if err != nil {
		t.Fatal(err)
	}
	SetJobs(j)
	defer SetJobs(nil)
	mux := http.NewServeMux()
	RegisterVoyages(mux, nil)
	api := http.StripPrefix("/api", mux)
	planRequest(api, "GET", "/api/voyage-plans?asset=A&open=1", "")
	planRequest(api, "POST", "/api/voyage-plans", `{}`)
	planRequest(api, "DELETE", "/api/voyage-plans/3", "")
	if strings.Join(got, "|") != "GET /voyage-plans?asset=A&open=1|POST /voyage-plans|DELETE /voyage-plans/3" {
		t.Fatalf("upstream %q", got)
	}
}
