// Tests of the voyage builder against a real database. They run only with VOYAGE_TEST_DATABASE_URL
// set (a disposable database).
package voyage_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/config"
	"openmeteo-server/internal/voyage"
)

func buildDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("VOYAGE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("VOYAGE_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	pc, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pc.ConnConfig.Database, "test") && !strings.Contains(pc.ConnConfig.Database, "e2e") {
		t.Fatalf("refusing database %q: its name must contain \"test\" or \"e2e\"", pc.ConnConfig.Database)
	}
	db, err := pgxpool.NewWithConfig(ctx, pc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := handlers.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	config.C = &config.Config{Voyage: config.Voyage{IntervalMinutes: 5, GapMinutes: 30}}
	t.Cleanup(func() { config.C = nil })
	voyage.FeaturesForgetFailures()
	t.Cleanup(voyage.FeaturesSetRouter(straightRoute))
	clean := func() {
		for _, sql := range []string{
			`DELETE FROM collection.voyages WHERE asset_id LIKE 'bld-%'`, // and its points and events
			`DELETE FROM collection.port_calls WHERE asset_id LIKE 'bld-%'`,
			`DELETE FROM collection.positions WHERE asset_id LIKE 'bld-%'`,
			`DELETE FROM ramus_sync_state WHERE asset_id LIKE 'bld-%'`,
			`DELETE FROM ramus_assets WHERE asset_id LIKE 'bld-%'`,
			`DELETE FROM collection.routes WHERE from_key LIKE 'bld-%' OR from_key LIKE 'extra:%'`,
			`DELETE FROM collection.extra_ports WHERE name LIKE 'bld-%'`,
			`DELETE FROM ports WHERE key LIKE 'bld-%'`, // and their zones
		} {
			buildExec(t, db, sql)
		}
	}
	clean()
	t.Cleanup(clean)
	for _, p := range []struct {
		key, category string
		lon, km       float64
	}{{"bld-a", "port", 120, 0.6}, {"bld-b", "port", 120.5, 0.6}, {"bld-c", "port", 121, 0.6}, {"bld-anc", "anchorage", 120.4, 2}} {
		buildExec(t, db,
			`WITH p AS (INSERT INTO ports (key, name, category, country, lat, lon, gfw, source) VALUES ($1, upper($1), $2, 'IDN', 0, $3, '{}', 'gfw-full') RETURNING id)
			 INSERT INTO geofences (name, kind, points, radius_km, port_id, listed)
			 SELECT $1, 'circle', jsonb_build_array(jsonb_build_array(0, $3::float8)), $4, id, false FROM p`, p.key, p.category, p.lon, p.km)
	}
	return db
}

func buildExec(t *testing.T, db *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := db.Exec(context.Background(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

type fix struct {
	ts            time.Time
	lat, lon, sog float64
}

// trip builds positions, one a minute, along the equator unless lat is set.
type trip struct {
	now      time.Time
	lat, lon float64
	fixes    []fix
}

func (r *trip) stay(minutes int) *trip {
	for range minutes {
		r.fixes = append(r.fixes, fix{r.now, r.lat, r.lon, 0.1})
		r.now = r.now.Add(time.Minute)
	}
	return r
}

// sail goes to lon at 10 kn (0.5° is 30 nm: 3 hours).
func (r *trip) sail(lon float64) *trip {
	steps := int(math.Round(math.Abs(lon-r.lon) * 360))
	from := r.lon
	for i := 1; i <= steps; i++ {
		r.lon = from + (lon-from)*float64(i)/float64(steps)
		r.fixes = append(r.fixes, fix{r.now, r.lat, r.lon, 10})
		r.now = r.now.Add(time.Minute)
	}
	r.lon = lon
	return r
}

func startTrip(ago time.Duration) *trip {
	return &trip{now: time.Now().UTC().Truncate(time.Minute).Add(-ago), lon: 120}
}

func put(t *testing.T, db *pgxpool.Pool, asset string, fixes []fix) {
	t.Helper()
	buildExec(t, db, `INSERT INTO ramus_assets (asset_id, active) VALUES ($1, true) ON CONFLICT DO NOTHING`, asset)
	if _, err := db.CopyFrom(context.Background(), pgx.Identifier{"collection", "positions"},
		[]string{"asset_id", "ts", "received_ts", "lat", "lon", "sog"},
		pgx.CopyFromSlice(len(fixes), func(i int) ([]any, error) {
			f := fixes[i]
			return []any{asset, f.ts, f.ts, f.lat, f.lon, float32(f.sog)}, nil
		})); err != nil {
		t.Fatal(err)
	}
}

func rebuildAsset(t *testing.T, db *pgxpool.Pool, asset string) voyage.Result {
	t.Helper()
	r, err := voyage.RebuildAsset(context.Background(), db, asset, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func runBuild(t *testing.T, db *pgxpool.Pool) int {
	t.Helper()
	n, err := voyage.Run(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func text(t *testing.T, db *pgxpool.Pool, sql string, args ...any) string {
	t.Helper()
	var s *string
	if err := db.QueryRow(context.Background(), sql, args...).Scan(&s); err != nil {
		t.Fatal(err)
	}
	if s == nil {
		return ""
	}
	return *s
}

// legs is "from>to status reason" of an asset's voyages.
func legs(t *testing.T, db *pgxpool.Pool, asset string) string {
	t.Helper()
	return text(t, db, `SELECT string_agg(concat_ws(' ', COALESCE(f.port_key, '?') || '>' || CASE WHEN v.to_call_id IS NULL THEN '' ELSE COALESCE(c.port_key, '?') END,
		v.status, CASE WHEN v.usable THEN 'usable' END, v.unusable_reason), ', ' ORDER BY v.depart_ts)
		FROM collection.voyages v JOIN collection.port_calls f ON f.id = v.from_call_id LEFT JOIN collection.port_calls c ON c.id = v.to_call_id
		WHERE v.asset_id = $1`, asset)
}

// everything is all that is stored of an asset, with or without the ids.
func everything(t *testing.T, db *pgxpool.Pool, asset string, ids bool) string {
	t.Helper()
	drop := "'{asset_id,id,from_call_id,to_call_id,voyage_id,created_at}'::text[]"
	if ids {
		drop = "'{}'::text[]"
	}
	return text(t, db, `SELECT concat_ws(E'\n',
		(SELECT string_agg((to_jsonb(x) - `+drop+`)::text, E'\n' ORDER BY arrived_ts) FROM collection.port_calls x WHERE asset_id = $1),
		(SELECT string_agg((to_jsonb(x) - `+drop+`)::text, E'\n' ORDER BY depart_ts) FROM collection.voyages x WHERE asset_id = $1),
		(SELECT string_agg((to_jsonb(x) - `+drop+`)::text, E'\n' ORDER BY ts, kind) FROM collection.voyage_events x WHERE asset_id = $1),
		(SELECT count(*) || ' points ' || sum(p.time_to_go_min) FROM collection.voyage_points p JOIN collection.voyages v ON v.id = p.voyage_id WHERE v.asset_id = $1))`, asset)
}

func events(t *testing.T, db *pgxpool.Pool, asset string) string {
	t.Helper()
	return text(t, db, `SELECT string_agg(kind, ' ' ORDER BY ts, id) FROM collection.voyage_events WHERE asset_id = $1`, asset)
}

func expect(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

func TestBuildTrip(t *testing.T) {
	db := buildDB(t)
	put(t, db, "bld-trip", startTrip(20*time.Hour).stay(60).sail(120.5).stay(120).sail(121).stay(60).fixes)
	if r := rebuildAsset(t, db, "bld-trip"); r != (voyage.Result{Calls: 3, Voyages: 2, Events: 4}) {
		t.Errorf("%+v", r)
	}
	expect(t, "voyages", legs(t, db, "bld-trip"), "bld-a>bld-b arrived usable, bld-b>bld-c arrived usable")
	expect(t, "events", events(t, db, "bld-trip"), "departed arrived departed arrived")
	expect(t, "distances", text(t, db, `SELECT string_agg(round(distance_nm::numeric)::text, ' ') FROM collection.voyages WHERE asset_id = 'bld-trip'`), "30 30")
	// From the first point outside A to the first stopped one at B.
	expect(t, "points", text(t, db, `SELECT string_agg(n || ' ' || mx || ' ' || mn, ', ') FROM (
		SELECT count(*) n, max(time_to_go_min) mx, min(time_to_go_min) mn FROM collection.voyage_points p JOIN collection.voyages v ON v.id = p.voyage_id
		WHERE v.asset_id = 'bld-trip' GROUP BY v.id ORDER BY v.id) x`), "180 179 0, 180 179 0")

	// Nothing new: nothing changes, in any kind of run. The first one also makes the routes.
	runBuild(t, db)
	before := everything(t, db, "bld-trip", true)
	xmin := func() string {
		return text(t, db, `SELECT (SELECT string_agg(xmin::text, ' ' ORDER BY id) FROM collection.port_calls WHERE asset_id = 'bld-trip') || '/' ||
			(SELECT string_agg(xmin::text, ' ' ORDER BY id) FROM collection.voyages WHERE asset_id = 'bld-trip')`)
	}
	rows := xmin()
	if n := runBuild(t, db); n != 0 {
		t.Errorf("%d assets changed", n)
	}
	if r := rebuildAsset(t, db, "bld-trip"); r != (voyage.Result{Calls: 3, Voyages: 2}) {
		t.Errorf("%+v", r)
	}
	if err := voyage.Nightly(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	expect(t, "after repeats", everything(t, db, "bld-trip", true), before)
	expect(t, "rows rewritten", xmin(), rows)
}

func TestBuildIncremental(t *testing.T) {
	db := buildDB(t)
	r := startTrip(40 * time.Hour).stay(45).sail(120.2).stay(150).sail(120.4).stay(90).sail(120.5).stay(130).sail(120.55).sail(120.5).stay(40)
	r.now = r.now.Add(2 * time.Hour) // silence
	r.stay(30).sail(121).stay(60).sail(120.7).stay(20).sail(120).stay(30).sail(120.1)
	put(t, db, "bld-full", r.fixes)
	rebuildAsset(t, db, "bld-full")
	for left := r.fixes; len(left) > 0; {
		n := min(7, len(left))
		put(t, db, "bld-inc", left[:n])
		left = left[n:]
		runBuild(t, db)
	}
	expect(t, "voyages", legs(t, db, "bld-inc"),
		"bld-a>? arrived unknown_port, ?>bld-b arrived unknown_port, bld-b>bld-c arrived usable, bld-c>bld-a arrived usable, bld-a> underway")
	expect(t, "step by step", everything(t, db, "bld-inc", false), everything(t, db, "bld-full", false))
}

func TestBuildLateData(t *testing.T) {
	db := buildDB(t)
	r := startTrip(20 * time.Hour).stay(60).sail(120.5).stay(120).sail(121).stay(60)
	// The first hour at B (from minute 230) comes late: it seems to arrive at minute 300.
	var now, late []fix
	start := r.fixes[0].ts
	for _, f := range r.fixes {
		if m := f.ts.Sub(start).Minutes(); m >= 230 && m < 300 {
			late = append(late, f)
		} else {
			now = append(now, f)
		}
	}
	put(t, db, "bld-late", now)
	runBuild(t, db)
	const ids = `SELECT (SELECT string_agg(id::text, ' ' ORDER BY id) FROM collection.port_calls WHERE asset_id = 'bld-late') || '/' ||
		(SELECT string_agg(id::text, ' ' ORDER BY id) FROM collection.voyages WHERE asset_id = 'bld-late') || '/' ||
		(SELECT string_agg(id::text, ' ' ORDER BY id) FROM collection.voyage_events WHERE asset_id = 'bld-late')`
	const facts = `SELECT extract(epoch FROM v.arrive_ts - $1)::int / 60 || ' ' || (SELECT extract(epoch FROM ts - $1)::int / 60 FROM collection.voyage_events WHERE voyage_id = v.id AND kind = 'arrived')
		|| ' ' || (SELECT max(time_to_go_min) FROM collection.voyage_points WHERE voyage_id = v.id) || ' ' || max_gap_min
		FROM collection.voyages v WHERE asset_id = 'bld-late' ORDER BY depart_ts LIMIT 1`
	before := text(t, db, ids)
	expect(t, "before", text(t, db, facts, start), "300 300 239 71")
	put(t, db, "bld-late", late)
	rebuildAsset(t, db, "bld-late")
	expect(t, "after", text(t, db, facts, start), "240 240 179 1")
	expect(t, "ids", text(t, db, ids), before)

	// The stop at B turns out not to have happened: one voyage A → C is left, the same one.
	buildExec(t, db, `UPDATE collection.positions SET qc_flags = 2 WHERE asset_id = 'bld-late' AND ts >= $1 AND ts < $2`,
		start.Add(235*time.Minute), start.Add(370*time.Minute))
	rebuildAsset(t, db, "bld-late")
	expect(t, "without B", legs(t, db, "bld-late"), "bld-a>bld-c arrived usable")

	// Nor did it arrive at all: no arrival, no points.
	buildExec(t, db, `DELETE FROM collection.positions WHERE asset_id = 'bld-late' AND ts >= $1`, start.Add(400*time.Minute))
	rebuildAsset(t, db, "bld-late")
	expect(t, "not arrived", legs(t, db, "bld-late"), "bld-a> underway")
	expect(t, "events", events(t, db, "bld-late"), "departed")
	expect(t, "points", text(t, db, `SELECT count(*)::text FROM collection.voyage_points p JOIN collection.voyages v ON v.id = p.voyage_id WHERE v.asset_id = 'bld-late'`), "0")
}

func TestBuildGap(t *testing.T) {
	db := buildDB(t)
	ctx := context.Background()
	calls := 0
	voyage.AfterEvents = func(context.Context, *pgxpool.Pool) { calls++ }
	defer func() { voyage.AfterEvents = nil }()
	r := startTrip(5 * time.Hour).stay(60).sail(120.2)
	put(t, db, "bld-gap", r.fixes)
	last := r.fixes[len(r.fixes)-1].ts
	for i, step := range []struct {
		fetched time.Duration
		events  string
		calls   int
	}{{29 * time.Minute, "departed", 1}, {30 * time.Minute, "departed gap", 2}, {time.Hour, "departed gap", 2}} {
		buildExec(t, db, `INSERT INTO ramus_sync_state (asset_id, last_time) VALUES ('bld-gap', $1) ON CONFLICT (asset_id) DO UPDATE SET last_time = EXCLUDED.last_time`, last.Add(step.fetched))
		if _, err := voyage.Run(ctx, db); err != nil {
			t.Fatal(err)
		}
		if got := events(t, db, "bld-gap"); got != step.events || calls != step.calls {
			t.Errorf("step %d: %s, %d calls", i, got, calls)
		}
	}
	expect(t, "ts", text(t, db, `SELECT (ts = $1)::text FROM collection.voyage_events WHERE asset_id = 'bld-gap' AND kind = 'gap'`, last), "true")
}

func TestBuildAbandoned(t *testing.T) {
	db := buildDB(t)
	// 29 days out with nothing to compare with: still underway. 31 days: abandoned.
	put(t, db, "bld-29", startTrip(29*24*time.Hour+2*time.Hour).stay(60).sail(120.2).fixes)
	put(t, db, "bld-31", startTrip(31*24*time.Hour+2*time.Hour).stay(60).sail(120.2).fixes)
	rebuildAsset(t, db, "bld-29")
	rebuildAsset(t, db, "bld-31")
	expect(t, "29 days", legs(t, db, "bld-29"), "bld-a> underway")
	expect(t, "31 days", legs(t, db, "bld-31"), "bld-a> abandoned")

	// Once a voyage from A has been seen (3 hours), 29 days is too long as well.
	r := startTrip(90 * time.Hour).stay(60).sail(120.5).stay(60).sail(120).stay(60).sail(120.2)
	put(t, db, "bld-fast", r.fixes)
	rebuildAsset(t, db, "bld-fast")
	rebuildAsset(t, db, "bld-29")
	expect(t, "3 days", legs(t, db, "bld-fast"), "bld-a>bld-b arrived usable, bld-b>bld-a arrived usable, bld-a> abandoned")
	expect(t, "29 days", legs(t, db, "bld-29"), "bld-a> abandoned")

	// It shows up after all.
	id := text(t, db, `SELECT max(id)::text FROM collection.voyages WHERE asset_id = 'bld-fast'`)
	n := len(r.fixes)
	r.now = r.now.Add(60 * time.Hour)
	put(t, db, "bld-fast", r.sail(120.5).stay(30).fixes[n:])
	runBuild(t, db)
	expect(t, "arrived", legs(t, db, "bld-fast"), "bld-a>bld-b arrived usable, bld-b>bld-a arrived usable, bld-a>bld-b arrived gap")
	expect(t, "id", text(t, db, `SELECT max(id)::text FROM collection.voyages WHERE asset_id = 'bld-fast'`), id)
}

func TestConfirmStop(t *testing.T) {
	db := buildDB(t)
	ctx := context.Background()
	put(t, db, "bld-x", startTrip(30*time.Hour).stay(60).sail(120.2).stay(180).sail(120.5).stay(60).sail(120.2).stay(180).fixes)
	put(t, db, "bld-y", startTrip(30*24*time.Hour).stay(60).sail(120.2).stay(180).sail(120.5).stay(60).fixes)
	rebuildAsset(t, db, "bld-x")
	rebuildAsset(t, db, "bld-y")
	expect(t, "before", legs(t, db, "bld-x"), "bld-a>? arrived unknown_port, ?>bld-b arrived unknown_port, bld-b>? arrived unknown_port")
	ids := func() string {
		return text(t, db, `SELECT string_agg(id::text, ' ' ORDER BY id) FROM collection.port_calls WHERE asset_id = 'bld-x'`)
	}
	before := ids()

	var stop, port int64
	if err := db.QueryRow(ctx, `SELECT max(id) FILTER (WHERE kind = 'unknown'), min(id) FILTER (WHERE kind = 'port') FROM collection.port_calls WHERE asset_id = 'bld-x'`).Scan(&stop, &port); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{port, -1} {
		if _, err := voyage.ConfirmStop(ctx, db, id, "bld-x", 0.6); !errors.Is(err, voyage.ErrNotUnknownStop) {
			t.Errorf("call %d: %v", id, err)
		}
	}
	extra, err := voyage.ConfirmStop(ctx, db, stop, "bld-jetty", 0.6)
	if err != nil {
		t.Fatal(err)
	}
	e := fmt.Sprintf("extra:%d", extra)
	expect(t, "after", legs(t, db, "bld-x"), "bld-a>"+e+" arrived usable, "+e+">bld-b arrived usable, bld-b>"+e+" arrived usable")
	expect(t, "another vessel", legs(t, db, "bld-y"), "bld-a>"+e+" arrived usable, "+e+">bld-b arrived usable")
	expect(t, "ids", ids(), before)
	expect(t, "name", text(t, db, `SELECT string_agg(DISTINCT port_name, ' ') FROM collection.port_calls WHERE port_key = $1`, e), "bld-jetty")
	expect(t, "label", text(t, db, `SELECT string_agg(DISTINCT features->>'route', ' ') FROM collection.voyage_points p JOIN collection.voyages v ON v.id = p.voyage_id WHERE v.asset_id = 'bld-y' AND v.to_call_id IN (SELECT id FROM collection.port_calls WHERE port_key = $1)`, e), "bld-a>"+e)
	if _, err := voyage.ConfirmStop(ctx, db, stop, "bld-again", 0.6); !errors.Is(err, voyage.ErrNotUnknownStop) {
		t.Errorf("confirmed twice: %v", err)
	}
}

func TestBuildWithoutZones(t *testing.T) {
	db := buildDB(t)
	put(t, db, "bld-none", startTrip(20*time.Hour).stay(60).sail(120.5).stay(60).fixes)
	rebuildAsset(t, db, "bld-none")
	before := everything(t, db, "bld-none", true)
	buildExec(t, db, `DELETE FROM ports WHERE key LIKE 'bld-%'`)
	if n := runBuild(t, db); n != 0 {
		t.Errorf("%d changed", n)
	}
	if _, err := voyage.RebuildAsset(context.Background(), db, "bld-none", time.Time{}); err == nil {
		t.Error("rebuilt without zones")
	}
	expect(t, "untouched", everything(t, db, "bld-none", true), before)
}

func TestBuildBlind(t *testing.T) {
	db := buildDB(t)
	silent := func(r *trip, d time.Duration) *trip { r.now = r.now.Add(d); return r }
	for _, c := range []struct {
		name string
		trip *trip
		want string
	}{
		{"at sea", silent(startTrip(30*time.Hour).stay(60).sail(120.2), 70*time.Minute), "bld-a>bld-b arrived usable"},
		{"may have stopped", silent(startTrip(30*time.Hour).stay(60).sail(120.2), 8*time.Hour), "bld-a>bld-b arrived gap"},
		{"at departure", silent(startTrip(30*time.Hour).stay(60), 2*time.Hour), "bld-a>bld-b arrived gap"},
	} {
		id := "bld-" + c.name
		r := c.trip
		if c.name == "at sea" {
			r.lon = 120.35 // sailed on at about 8 kn
		}
		if c.name == "at departure" {
			r.lon = 120.1
		}
		put(t, db, id, r.sail(120.5).stay(30).fixes)
		rebuildAsset(t, db, id)
		expect(t, c.name, legs(t, db, id), c.want)
	}
}

// Shifting from the anchorage to the berth must not be announced as a departure.
func TestBuildDepartedWithheld(t *testing.T) {
	db := buildDB(t)
	r := startTrip(30 * time.Hour)
	r.lon = 120.4
	r.stay(60).sail(120.46)
	put(t, db, "bld-dep", r.fixes)
	rebuildAsset(t, db, "bld-dep")
	expect(t, "shifting", events(t, db, "bld-dep"), "")
	n := len(r.fixes)
	r.sail(120.5).stay(30)
	put(t, db, "bld-dep", r.fixes[n:])
	rebuildAsset(t, db, "bld-dep")
	expect(t, "berthed", events(t, db, "bld-dep"), "")
	n = len(r.fixes)
	r.sail(120.8)
	put(t, db, "bld-dep", r.fixes[n:])
	rebuildAsset(t, db, "bld-dep")
	expect(t, "sailed", events(t, db, "bld-dep"), "departed")

	// From an anchorage: once it is too far away for that.
	r = startTrip(30 * time.Hour)
	r.lon = 120.4
	put(t, db, "bld-dep2", r.stay(60).sail(120.1).fixes)
	rebuildAsset(t, db, "bld-dep2")
	expect(t, "sailed from the anchorage", events(t, db, "bld-dep2"), "departed")
}

func TestConfirmStopAgain(t *testing.T) {
	db := buildDB(t)
	ctx := context.Background()
	put(t, db, "bld-z", startTrip(30*time.Hour).stay(60).sail(120.2).stay(180).sail(120.5).stay(60).fixes)
	rebuildAsset(t, db, "bld-z")
	var stop, port int64
	// The port of a confirm whose rebuild failed.
	if err := db.QueryRow(ctx, `INSERT INTO collection.extra_ports (name, lat, lon, radius_km) VALUES ('bld-old', 0, 120.201, 1) RETURNING id`).Scan(&port); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(ctx, `SELECT id FROM collection.port_calls WHERE asset_id = 'bld-z' AND kind = 'unknown'`).Scan(&stop); err != nil {
		t.Fatal(err)
	}
	if got, err := voyage.ConfirmStop(ctx, db, stop, "bld-new", 0.5); err != nil || got != port {
		t.Errorf("port %d, want %d (%v)", got, port, err)
	}
	expect(t, "port", text(t, db, `SELECT name || ' ' || radius_km FROM collection.extra_ports WHERE id = $1`, port), "bld-new 1")
	expect(t, "voyages", legs(t, db, "bld-z"), fmt.Sprintf("bld-a>extra:%d arrived usable, extra:%d>bld-b arrived usable", port, port))
}
