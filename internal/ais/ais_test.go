package ais

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5/pgxpool"
)

var now = time.Date(2026, 12, 11, 3, 5, 0, 0, time.UTC)

const (
	posMsg = `{"MessageType":"PositionReport","MetaData":{"MMSI":525100001,"time_utc":"2026-12-11 03:04:05.5 +0000 UTC"},
		"Message":{"PositionReport":{"UserID":525100001,"Latitude":-1.9,"Longitude":121.5,"Sog":7.5,"Cog":120.5,"TrueHeading":511,"NavigationalStatus":15}}}`
	staticMsg = `{"MessageType":"ShipStaticData","MetaData":{},"Message":{"ShipStaticData":{"UserID":525100001,"ImoNumber":9123456,
		"Name":"TB CITRA@@@","CallSign":"YB1 ","Type":52,"MaximumStaticDraught":3.5,"Destination":"MOROWALI  ",
		"Dimension":{"A":20,"B":10,"C":4,"D":5},"Eta":{"Month":12,"Day":13,"Hour":4,"Minute":30}}}}`
)

func TestParse(t *testing.T) {
	m, err := parse([]byte(posMsg), now)
	p, ok := m.(Position)
	if err != nil || !ok || p.MMSI != 525100001 || *p.SOG != 7.5 || *p.COG != 120.5 || p.Heading != nil || p.NavStatus != nil ||
		!p.Time.Equal(time.Date(2026, 12, 11, 3, 4, 5, 5e8, time.UTC)) {
		t.Fatalf("%+v %v", m, err)
	}
	m, err = parse([]byte(staticMsg), now)
	want := Vessel{MMSI: 525100001, IMO: 9123456, Name: "TB CITRA", CallSign: "YB1", ShipType: 52, Length: 30, Beam: 9,
		Draught: 3.5, Destination: "MOROWALI", ETA: "12-13 04:30"}
	if err != nil || m != want {
		t.Fatalf("%+v %v", m, err)
	}
	for name, bad := range map[string]string{
		"no position": strings.Replace(strings.Replace(posMsg, "-1.9", "91", 1), "121.5", "181", 1),
		"mmsi":        strings.ReplaceAll(posMsg, "525100001", "12345"),
		"other type":  `{"MessageType":"SubscriptionConfirmation","Message":{"CompressionEnabled":true}}`,
		"not json":    `hello`,
	} {
		if m, err := parse([]byte(bad), now); m != nil || err != nil {
			t.Errorf("%s: %+v %v", name, m, err)
		}
	}
	if _, err := parse([]byte(`{"error":"Api Key Is Not Valid"}`), now); err == nil {
		t.Error("service error not reported")
	}
	if got := messageTime("", now); !got.Equal(now) {
		t.Errorf("missing time = %v", got)
	}
}

func TestBuffer(t *testing.T) {
	b := newBuffer()
	at := func(mmsi int32, sec int) Position {
		return Position{MMSI: mmsi, Time: now.Add(time.Duration(sec) * time.Second)}
	}
	b.add(at(1, 0)) // type unknown yet
	b.add(Vessel{MMSI: 1, ShipType: 70})
	b.add(Vessel{MMSI: 2, ShipType: 30}) // fishing
	b.add(at(1, 1))
	b.add(at(1, 30)) // same minute
	b.add(at(1, 61))
	b.add(at(2, 5))
	b.add(Vessel{MMSI: 1}) // a later message without type
	b.add(at(1, 121))
	if len(b.positions) != 3 || len(b.vessels) != 1 {
		t.Fatalf("%d positions, %d vessels", len(b.positions), len(b.vessels))
	}
}

// fakeServer checks the subscription, sends msgs as binary frames and closes.
func fakeServer(t *testing.T, msgs ...string) *Stream {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		_, data, err := c.Read(r.Context())
		if err != nil {
			return
		}
		var sub struct {
			APIKey        string
			BoundingBoxes [][][2]float64
		}
		if json.Unmarshal(data, &sub) != nil || sub.APIKey != "key" || len(sub.BoundingBoxes) != 1 || sub.BoundingBoxes[0] != nil && sub.BoundingBoxes[0][1] != [2]float64{5, 131} {
			t.Errorf("subscription %s", data)
		}
		for _, m := range msgs {
			if c.Write(r.Context(), websocket.MessageBinary, []byte(m)) != nil {
				return
			}
		}
		c.Close(websocket.StatusNormalClosure, "")
	}))
	t.Cleanup(srv.Close)
	return &Stream{URL: "ws" + strings.TrimPrefix(srv.URL, "http"), APIKey: "key", BBox: [4]float64{-9, 100, 5, 131}}
}

func TestStream(t *testing.T) {
	var got []any
	err := fakeServer(t, staticMsg, posMsg, "junk").Run(context.Background(), func(m any) { got = append(got, m) })
	if err == nil || len(got) != 2 {
		t.Fatalf("%d messages, %v", len(got), err)
	}
}

// Needs a disposable, migrated database (RAMUS_TEST_DATABASE_URL; run the ramus tests first).
func TestFlush(t *testing.T) {
	dsn := os.Getenv("RAMUS_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("RAMUS_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	db, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !strings.Contains(db.Config().ConnConfig.Database, "test") {
		t.Fatal("the database name must contain \"test\"")
	}
	clean := func() {
		db.Exec(ctx, `DELETE FROM collection.ais_positions WHERE mmsi = 525100001`)
		db.Exec(ctx, `DELETE FROM collection.ais_vessels WHERE mmsi = 525100001`)
	}
	clean()
	defer clean()
	b := newBuffer()
	for _, m := range []string{staticMsg, posMsg} {
		msg, _ := parse([]byte(m), now)
		b.add(msg)
	}
	if err := b.flush(ctx, db, "test"); err != nil {
		t.Fatal(err)
	}
	b.add(Vessel{MMSI: 525100001}) // empty values must not erase known ones
	if err := b.flush(ctx, db, "test"); err != nil {
		t.Fatal(err)
	}
	var name string
	var typ, n int
	if err := db.QueryRow(ctx, `SELECT name, ship_type, (SELECT count(*)::int FROM collection.ais_positions p WHERE p.mmsi = v.mmsi)
		FROM collection.ais_vessels v WHERE mmsi = 525100001`).Scan(&name, &typ, &n); err != nil || name != "TB CITRA" || typ != 52 || n != 1 {
		t.Fatalf("%q %d %d %v", name, typ, n, err)
	}
	fresh := newBuffer()
	if err := fresh.loadTypes(ctx, db); err != nil || fresh.types[525100001] != 52 {
		t.Fatalf("types %v %v", fresh.types, err)
	}
}
