package readapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"openmeteo-server/internal/readstore"
)

type portsEtaStatsReader struct {
	readstore.Reader
	portID   int64
	asset    string
	minKn    float64
	contains string
	prefix   string
	fix      *readstore.EtaFix
	fail     error
}

func (f *portsEtaStatsReader) Ports(context.Context) (readstore.PortList, error) {
	return readstore.PortList{Ports: []readstore.Row{{"id": 1, "name": "Priok"}}}, f.fail
}

func (f *portsEtaStatsReader) Port(_ context.Context, id int64) (readstore.Row, error) {
	f.portID = id
	if id == 1 {
		return readstore.Row{"id": 1}, nil
	}
	return nil, nil
}

func (f *portsEtaStatsReader) EtaFix(_ context.Context, asset string, minKn float64) (*readstore.EtaFix, error) {
	f.asset, f.minKn = asset, minKn
	return f.fix, f.fail
}

func (f *portsEtaStatsReader) EtaPorts(_ context.Context, contains, prefix string) ([]readstore.EtaPort, error) {
	f.contains, f.prefix = contains, prefix
	return []readstore.EtaPort{{Name: "Priok", Category: "port", Lat: -6, Lon: 106}}, nil
}

func (f *portsEtaStatsReader) FieldStats(context.Context) ([]readstore.FieldStat, error) {
	s := "2026-11-20T00:00:00.000Z"
	return []readstore.FieldStat{{Type: "wind", Points: 3, WithData: 2, Oldest: &s}}, f.fail
}

func (f *portsEtaStatsReader) TideStats(context.Context) (readstore.TideStats, error) {
	return readstore.TideStats{LookedUp: 4, NoSea: 1, Stored: 3}, f.fail
}

func TestPortsRoutes(t *testing.T) {
	f := &portsEtaStatsReader{}
	if code, body := get(t, f, "/read/ports"); code != 200 || body != `{"ports":[{"id":1,"name":"Priok"}],"lastImport":null}` {
		t.Fatalf("ports: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/ports/1"); code != 200 || body != `{"id":1}` {
		t.Fatalf("port: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/ports/9"); code != 200 || body != `null` || f.portID != 9 {
		t.Fatalf("missing port: %d %s", code, body)
	}
	if code, _ := get(t, f, "/read/ports/x"); code != 400 {
		t.Fatalf("bad id: %d", code)
	}
	f.fail = errors.New("db down")
	if code, body := get(t, f, "/read/ports"); code != 500 || body != `{"error":"db down"}` {
		t.Fatalf("ports error: %d %s", code, body)
	}
}

func TestEtaRoutes(t *testing.T) {
	f := &portsEtaStatsReader{}
	if code, body := get(t, f, "/read/eta/fix?asset=a1&minMovingKn=0.5"); code != 200 || body != `null` || f.asset != "a1" || f.minKn != 0.5 {
		t.Fatalf("no fix: %d %s %q %v", code, body, f.asset, f.minKn)
	}
	f.fix = &readstore.EtaFix{Time: time.Date(2026, 11, 20, 6, 0, 0, 123456789, time.UTC), Lat: -6, Lon: 106, Name: "KM"}
	if code, body := get(t, f, "/read/eta/fix?asset=a1"); code != 200 ||
		body != `{"time":"2026-11-20T06:00:00.123456789Z","lat":-6,"lon":106,"speed":null,"avg":null,"name":"KM"}` {
		t.Fatalf("fix: %d %s", code, body)
	}
	if code, _ := get(t, f, "/read/eta/fix"); code != 400 {
		t.Fatalf("no asset: %d", code)
	}
	if code, _ := get(t, f, "/read/eta/fix?asset=a1&minMovingKn=x"); code != 400 {
		t.Fatalf("bad minMovingKn: %d", code)
	}
	code, body := get(t, f, "/read/eta/ports?contains=%25pri%5C_%25&prefix=pri%25")
	if code != 200 || body != `[{"name":"Priok","category":"port","lat":-6,"lon":106,"locode":null}]` ||
		f.contains != `%pri\_%` || f.prefix != "pri%" {
		t.Fatalf("ports: %d %s %q %q", code, body, f.contains, f.prefix)
	}
}

func TestStatsRoutes(t *testing.T) {
	f := &portsEtaStatsReader{}
	if code, body := get(t, f, "/read/stats/field"); code != 200 ||
		body != `[{"type":"wind","points":3,"with_data":2,"oldest":"2026-11-20T00:00:00.000Z","newest":null}]` {
		t.Fatalf("field: %d %s", code, body)
	}
	if code, body := get(t, f, "/read/stats/tides"); code != 200 ||
		body != `{"looked_up_points":4,"no_sea_points":1,"stored_series":3,"oldest":null,"newest":null}` {
		t.Fatalf("tides: %d %s", code, body)
	}
	f.fail = errors.New("db down")
	if code, _ := get(t, f, "/read/stats/tides"); code != 500 {
		t.Fatalf("tides error: %d", code)
	}
}
