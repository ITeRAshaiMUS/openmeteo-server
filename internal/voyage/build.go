package voyage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/sched"
)

const (
	// nightlyHour is the local hour (RAMUS_TIMEZONE) of the nightly run, after positions.Nightly.
	nightlyHour = 6
	// nightlyDays is what the nightly run covers: one day more than positions.Nightly may rewrite.
	nightlyDays = 9

	maxVoyageGap = 12 * time.Hour // a voyage with a longer silence is not learned from
	maxBlindGap  = time.Hour      // nor with one this long that may hide when it left, stopped or arrived

	abandonAfter    = 30 * 24 * time.Hour // without any voyage from this port to compare with
	minAbandonAfter = 2 * 24 * time.Hour
)

// AfterEvents is called after a run that added voyage events, to tell the alert service. May be nil.
var AfterEvents func(ctx context.Context, db *pgxpool.Pool)

var errNoZones = errors.New("no port zones yet")

var (
	running sync.Mutex // Run skips when it is taken, Nightly waits for it
	// processed is the newest position each asset was last built from (guarded by running).
	processed = map[string]time.Time{}
)

// StartScheduler runs Run every few minutes and Nightly every night.
func StartScheduler(ctx context.Context, db *pgxpool.Pool) {
	minutes := config.Get().Voyage.IntervalMinutes
	if !(minutes > 0) { // also NaN
		log.Printf("voyage: disabled")
		return
	}
	sched.Every(ctx, "voyage", time.Minute, sched.Minutes(minutes), func(ctx context.Context) {
		if _, err := Run(ctx, db); err != nil {
			log.Printf("[voyage] run failed: %v", err)
		}
	})
	sched.Daily(ctx, "voyage nightly", nightlyHour, config.Get().Ramus.Timezone, func(ctx context.Context) {
		if err := Nightly(ctx, db); err != nil {
			log.Printf("[voyage] nightly run failed: %v", err)
		}
	})
}

// Run brings every asset with new positions up to date; changed is how many assets changed.
func Run(ctx context.Context, db *pgxpool.Pool) (changed int, err error) {
	if !running.TryLock() {
		return 0, nil
	}
	defer running.Unlock()
	list, err := newestPositions(ctx, db)
	if err != nil {
		return 0, err
	}
	var errs []error
	events := 0
	for _, a := range list {
		if processed[a.id].Equal(a.newest) {
			continue
		}
		// A vessel that stays where it is, or has no call yet, must not cost its whole history each run.
		seen := processed[a.id]
		if still, err := stillThere(ctx, db, a.id, seen); err != nil {
			log.Printf("[voyage] %s: %v", a.id, err) // rebuild, then
		} else if still {
			processed[a.id] = a.newest
			continue
		}
		var floor time.Time
		if !seen.IsZero() {
			floor = seen.Add(-24 * time.Hour)
		}
		r, err := rebuild(ctx, db, a.id, secondLatest, floor, false)
		if errors.Is(err, errNoZones) { // the port import is still running
			log.Printf("[voyage] %v", err)
			return 0, nil
		}
		if err != nil {
			log.Printf("[voyage] %s: %v", a.id, err)
			errs = append(errs, fmt.Errorf("%s: %w", a.id, err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		processed[a.id] = a.newest
		events += r.Events
		if r.changed {
			changed++
		}
	}
	gaps, err := addGapEvents(ctx, db)
	if err != nil {
		errs = append(errs, err)
	}
	announce(ctx, db, events+gaps)
	if _, err := PlanRoutes(ctx, db, 2); err != nil {
		log.Printf("[voyage] routes: %v", err)
	}
	return changed, errors.Join(errs...)
}

// Nightly rebuilds the last days of every asset: positions are rewritten for up to 8 days.
func Nightly(ctx context.Context, db *pgxpool.Pool) error {
	running.Lock()
	defer running.Unlock()
	assets, err := Assets(ctx, db)
	if err != nil {
		return err
	}
	from := time.Now().AddDate(0, 0, -nightlyDays)
	var errs []error
	events := 0
	for _, id := range assets {
		r, err := rebuild(ctx, db, id, latestBy(from), time.Time{}, true)
		if err != nil {
			log.Printf("[voyage] %s: %v", id, err)
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			if ctx.Err() != nil {
				break
			}
			continue
		}
		events += r.Events
	}
	announce(ctx, db, events)
	if _, err := PlanRoutes(ctx, db, 20); err != nil {
		log.Printf("[voyage] routes: %v", err)
	}
	return errors.Join(errs...)
}

func announce(ctx context.Context, db *pgxpool.Pool, events int) {
	if events > 0 && AfterEvents != nil {
		AfterEvents(ctx, db)
	}
}

// Result is what a rebuild covered: port calls, voyages, and events added.
type Result struct{ Calls, Voyages, Events int }

// RebuildAsset rebuilds one asset from the call it was in at from, or its last one before that
// (zero = everything).
func RebuildAsset(ctx context.Context, db *pgxpool.Pool, assetID string, from time.Time) (Result, error) {
	r, err := rebuild(ctx, db, assetID, latestBy(from), time.Time{}, true)
	return r.Result, err
}

type assetNewest struct {
	id     string
	newest time.Time
}

// newestPositions lists the assets with positions and the time of the newest one.
func newestPositions(ctx context.Context, db *pgxpool.Pool) ([]assetNewest, error) {
	rows, err := db.Query(ctx,
		`SELECT a.asset_id, p.ts FROM ramus_assets a
		 CROSS JOIN LATERAL (SELECT ts FROM collection.positions WHERE asset_id = a.asset_id ORDER BY ts DESC LIMIT 1) p
		 ORDER BY a.asset_id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (a assetNewest, err error) {
		return a, r.Scan(&a.id, &a.newest)
	})
}

// Assets lists the assets with positions.
func Assets(ctx context.Context, db *pgxpool.Pool) ([]string, error) {
	list, err := newestPositions(ctx, db)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(list))
	for i, a := range list {
		ids[i] = a.id
	}
	return ids, nil
}

// secondLatest starts at the call before the latest, which the latest may still merge with.
func secondLatest(calls []Call) int {
	if len(calls) == 0 {
		return -1
	}
	return max(len(calls)-2, 0)
}

// stillThere reports whether the asset is in a call and every point since the last run (seen) is
// too: then there is nothing to update.
func stillThere(ctx context.Context, db *pgxpool.Pool, assetID string, seen time.Time) (bool, error) {
	if seen.IsZero() {
		return false, nil
	}
	calls, err := loadCalls(ctx, db, assetID)
	if err != nil || len(calls) == 0 || calls[len(calls)-1].Departed != nil {
		return false, err
	}
	c := calls[len(calls)-1]
	pts, err := loadPoints(ctx, db, assetID, seen, time.Time{})
	if err != nil {
		return false, err
	}
	zones, err := loadZones(ctx, db)
	if err != nil {
		return false, err
	}
	zones = byPriority(zones)
	for _, p := range pts {
		key := ""
		if z := findZone(zones, p.Lat, p.Lon); z != noZone {
			key = zones[z].Key
		}
		if key != c.PortKey || key == "" && pointKm(Point{Lat: c.Lat, Lon: c.Lon}, p) > UnknownKm {
			return false, nil
		}
	}
	return true, nil
}

// latestBy starts at the latest call that had begun by t.
func latestBy(t time.Time) func([]Call) int {
	return func(calls []Call) int {
		return sort.Search(len(calls), func(i int) bool { return calls[i].Arrived.After(t) }) - 1
	}
}

type outcome struct {
	Result
	changed bool
}

// rebuild detects one asset's calls again, from the stored call that anchor picks (an index; -1 =
// from the first position, or from floor when there are no calls), and stores what changed. rewrite refreshes the points of every voyage
// in that window, not only of the changed ones.
func rebuild(ctx context.Context, db *pgxpool.Pool, assetID string, anchor func([]Call) int, floor time.Time, rewrite bool) (out outcome, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return out, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	if err := lockAsset(ctx, tx, assetID); err != nil {
		return out, err
	}
	zones, err := loadZones(ctx, tx)
	if err != nil {
		return out, err
	}
	if len(zones) == 0 { // every port call would turn into an unknown stop
		return out, errNoZones
	}
	stored, err := loadCalls(ctx, tx, assetID)
	if err != nil {
		return out, err
	}

	var from, loadFrom time.Time
	var before []Call // the call before the window: the window may change where its voyage ends
	if i := anchor(stored); i >= 0 {
		from = stored[i].Entered
		loadFrom = from
		if i > 0 {
			before = stored[i-1 : i]
			if d := before[0].Departed; d != nil && d.Before(from) {
				loadFrom = *d
			}
		}
		stored = stored[i:]
	} else if len(stored) == 0 {
		from, loadFrom = floor, floor
	}
	pts, err := loadTrack(ctx, tx, assetID, loadFrom)
	if err != nil {
		return out, err
	}
	calls := detectFrom(pts, from, zones)
	gone := match(stored, calls)
	callsChanged, relabelled, err := saveCalls(ctx, tx, assetID, stored, calls, gone)
	if err != nil {
		return out, err
	}

	s := voyageSaver{tx: tx, assetID: assetID, pts: pts, rewrite: rewrite, relabelled: relabelled, now: time.Now()}
	if err := s.save(ctx, append(slices.Clone(before), calls...), gone); err != nil {
		return out, err
	}
	out.Calls, out.Voyages, out.Events = len(calls), s.voyages, s.events
	out.changed = callsChanged || s.changed
	return out, tx.Commit(ctx)
}

// loadTrack reads the good points since from (zero = all), plus enough before it to derive a speed.
func loadTrack(ctx context.Context, tx pgx.Tx, assetID string, from time.Time) ([]Point, error) {
	if !from.IsZero() {
		var t time.Time
		err := tx.QueryRow(ctx, `SELECT ts FROM collection.positions WHERE asset_id = $1 AND qc_flags = 0 AND ts <= $2 ORDER BY ts DESC LIMIT 1`,
			assetID, from.Add(-speedSpan)).Scan(&t)
		if err == nil {
			from = t
		} else if errors.Is(err, pgx.ErrNoRows) {
			from = time.Time{}
		} else {
			return nil, err
		}
	}
	return loadPoints(ctx, tx, assetID, from, time.Time{})
}

// since is the index of the first point at or after t.
func since(pts []Point, t time.Time) int {
	return sort.Search(len(pts), func(i int) bool { return !pts[i].Time.Before(t) })
}

// detectFrom runs Detect on the points since from. The first points without SOG get the speed
// derived from the points before, as in a run over the whole track.
func detectFrom(pts []Point, from time.Time, zones []Zone) []Call {
	i := since(pts, from)
	window := slices.Clone(pts[i:])
	for k := range window {
		if window[k].Time.Sub(window[0].Time) > speedSpan {
			break
		}
		if window[k].SOG == nil {
			if kn, ok := derivedSpeed(pts, i+k); ok {
				window[k].SOG = &kn
			}
		}
	}
	return Detect(window, zones)
}

func loadCalls(ctx context.Context, q querier, assetID string) ([]Call, error) {
	rows, err := q.Query(ctx,
		`SELECT id, kind, COALESCE(port_key, ''), COALESCE(port_name, ''), lat, lon, entered_ts, arrived_ts, anchored_ts, berthed_ts, departed_ts
		 FROM collection.port_calls WHERE asset_id = $1 ORDER BY arrived_ts`, assetID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (c Call, err error) {
		return c, r.Scan(&c.ID, &c.Kind, &c.PortKey, &c.PortName, &c.Lat, &c.Lon, &c.Entered, &c.Arrived, &c.Anchored, &c.Berthed, &c.Departed)
	})
}

// match gives each detected call the id of the stored call it overlaps most with in time, so ids
// survive when late data shifts a call. It returns the ids of the stored calls left over.
func match(stored, calls []Call) (gone []int64) {
	type pair struct {
		overlap time.Duration
		s, c    int
	}
	var pairs []pair
	for si, s := range stored {
		for ci, c := range calls {
			start, end := s.Entered, leftAt(s)
			if c.Entered.After(start) {
				start = c.Entered
			}
			if t := leftAt(c); t.Before(end) {
				end = t
			}
			if d := end.Sub(start); d > 0 {
				pairs = append(pairs, pair{d, si, ci})
			}
		}
	}
	slices.SortStableFunc(pairs, func(a, b pair) int { return cmp.Compare(b.overlap, a.overlap) })
	taken := make([]bool, len(stored))
	for _, p := range pairs {
		if !taken[p.s] && calls[p.c].ID == 0 {
			taken[p.s], calls[p.c].ID = true, stored[p.s].ID
		}
	}
	for i, s := range stored {
		if !taken[i] {
			gone = append(gone, s.ID)
		}
	}
	return gone
}

// leftAt is the end of a call; the far future while the vessel is still there.
func leftAt(c Call) time.Time {
	if c.Departed == nil {
		return time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return *c.Departed
}

func sameCall(a, b Call) bool {
	return a.Kind == b.Kind && a.PortKey == b.PortKey && a.PortName == b.PortName && a.Lat == b.Lat && a.Lon == b.Lon &&
		a.Entered.Equal(b.Entered) && a.Arrived.Equal(b.Arrived) &&
		sameTime(a.Anchored, b.Anchored) && sameTime(a.Berthed, b.Berthed) && sameTime(a.Departed, b.Departed)
}

func sameTime(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Equal(*b)
}

// saveCalls makes the stored calls equal to calls (matched by id; new ones get theirs here).
// relabelled holds the ids of the calls that are now at another port.
func saveCalls(ctx context.Context, tx pgx.Tx, assetID string, stored, calls []Call, gone []int64) (changed bool, relabelled map[int64]bool, err error) {
	old := map[int64]Call{}
	for _, c := range stored {
		old[c.ID] = c
	}
	relabelled = map[int64]bool{}
	var update []int64
	for _, c := range calls {
		if o, ok := old[c.ID]; ok && !sameCall(o, c) {
			update = append(update, c.ID)
			relabelled[c.ID] = o.PortKey != c.PortKey
		}
	}
	if len(gone) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM collection.voyages WHERE from_call_id = ANY($1)`, gone); err != nil {
			return false, nil, err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM collection.port_calls WHERE id = ANY($1)`, gone); err != nil {
			return false, nil, err
		}
	}
	if len(update) > 0 { // out of the way first: one row's new arrived_ts may be another's old one
		if _, err := tx.Exec(ctx, `UPDATE collection.port_calls SET arrived_ts = arrived_ts - interval '1000 years' WHERE id = ANY($1)`, update); err != nil {
			return false, nil, err
		}
	}
	for i := range calls {
		c := &calls[i]
		args := []any{assetID, c.Kind, c.PortKey, c.PortName, c.Lat, c.Lon, c.Entered, c.Arrived, c.Anchored, c.Berthed, c.Departed}
		switch {
		case c.ID == 0:
			changed = true
			err = tx.QueryRow(ctx,
				`INSERT INTO collection.port_calls (asset_id, kind, port_key, port_name, lat, lon, entered_ts, arrived_ts, anchored_ts, berthed_ts, departed_ts)
				 VALUES ($1, $2, NULLIF($3, ''), NULLIF($4, ''), $5, $6, $7, $8, $9, $10, $11) RETURNING id`, args...).Scan(&c.ID)
		case slices.Contains(update, c.ID):
			_, err = tx.Exec(ctx,
				`UPDATE collection.port_calls SET asset_id = $1, kind = $2, port_key = NULLIF($3, ''), port_name = NULLIF($4, ''), lat = $5, lon = $6,
				   entered_ts = $7, arrived_ts = $8, anchored_ts = $9, berthed_ts = $10, departed_ts = $11 WHERE id = $12`, append(args, c.ID)...)
		}
		if err != nil {
			return false, nil, err
		}
	}
	return changed || len(gone)+len(update) > 0, relabelled, nil
}

// voyageSaver stores the voyages between one asset's calls, with their points and events.
type voyageSaver struct {
	tx         pgx.Tx
	assetID    string
	pts        []Point
	rewrite    bool
	relabelled map[int64]bool
	now        time.Time

	voyages, events int
	changed         bool
}

// storedVoyage is what is already stored of a voyage.
type storedVoyage struct {
	id       int64
	status   string
	departed *time.Time // its events
	arrived  *time.Time
}

func (s *voyageSaver) save(ctx context.Context, calls []Call, gone []int64) error {
	ids := make([]int64, len(calls))
	var still []int64 // calls that start no voyage
	for i, c := range calls {
		ids[i] = c.ID
		if c.Departed == nil {
			still = append(still, c.ID)
		}
	}
	tag, err := s.tx.Exec(ctx, `DELETE FROM collection.voyages WHERE from_call_id = ANY($1)`, still)
	if err != nil {
		return err
	}
	s.changed = tag.RowsAffected() > 0
	stored, err := s.load(ctx, ids)
	if err != nil {
		return err
	}
	for i, c := range calls {
		if c.Departed == nil {
			continue
		}
		v := Voyage{AssetID: s.assetID, From: c, Depart: *c.Departed}
		if i+1 < len(calls) {
			v.To, v.Arrive = &calls[i+1], &calls[i+1].Arrived
		}
		if err := s.saveVoyage(ctx, v, stored[c.ID]); err != nil {
			return err
		}
		s.voyages++
	}
	return nil
}

// load reads the stored voyages that start at the given calls, by call id.
func (s *voyageSaver) load(ctx context.Context, callIDs []int64) (map[int64]storedVoyage, error) {
	rows, err := s.tx.Query(ctx,
		`SELECT v.from_call_id, v.id, v.status,
		        (SELECT max(ts) FROM collection.voyage_events WHERE voyage_id = v.id AND kind = 'departed'),
		        (SELECT max(ts) FROM collection.voyage_events WHERE voyage_id = v.id AND kind = 'arrived')
		 FROM collection.voyages v WHERE v.from_call_id = ANY($1)`, callIDs)
	if err != nil {
		return nil, err
	}
	out := map[int64]storedVoyage{}
	var from int64
	var v storedVoyage
	_, err = pgx.ForEachRow(rows, []any{&from, &v.id, &v.status, &v.departed, &v.arrived}, func() error {
		out[from] = v
		return nil
	})
	return out, err
}

func (s *voyageSaver) saveVoyage(ctx context.Context, v Voyage, old storedVoyage) error {
	leg, distance, gap, blind := s.leg(v)
	status, usable, reason := StatusUnderway, false, ""
	var to *int64
	if v.To != nil {
		to = &v.To.ID
		status = StatusArrived
		usable, reason = usability(v, gap, blind)
	} else {
		limit, err := s.abandonLimit(ctx, v)
		if err != nil {
			return err
		}
		if s.now.Sub(v.Depart) > limit {
			status = StatusAbandoned
		}
	}

	v.ID = old.id
	args := []any{s.assetID, v.From.ID, to, v.Depart, v.Arrive, distance, status, gap.Minutes(), usable, reason}
	changed := true
	if old.id == 0 {
		if err := s.tx.QueryRow(ctx,
			`INSERT INTO collection.voyages (asset_id, from_call_id, to_call_id, depart_ts, arrive_ts, distance_nm, status, max_gap_min, usable, unusable_reason)
			 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, NULLIF($10, '')) RETURNING id`, args...).Scan(&v.ID); err != nil {
			return err
		}
	} else {
		tag, err := s.tx.Exec(ctx,
			`UPDATE collection.voyages SET to_call_id = $3, depart_ts = $4, arrive_ts = $5, distance_nm = $6, status = $7,
			   max_gap_min = $8, usable = $9, unusable_reason = NULLIF($10, '')
			 WHERE asset_id = $1 AND from_call_id = $2
			   AND (to_call_id, depart_ts, arrive_ts, distance_nm, status, max_gap_min, usable, unusable_reason) IS DISTINCT FROM
			       ($3::bigint, $4::timestamptz, $5::timestamptz, $6::real, $7::text, $8::real, $9::boolean, NULLIF($10, ''))`, args...)
		if err != nil {
			return err
		}
		changed = tag.RowsAffected() > 0
	}
	s.changed = s.changed || changed

	if status == StatusArrived {
		if s.rewrite || changed || s.relabelled[v.From.ID] || s.relabelled[v.To.ID] {
			if err := writeVoyagePoints(ctx, s.tx, v, leg); err != nil {
				return err
			}
		}
	} else if old.status == StatusArrived {
		if _, err := s.tx.Exec(ctx, `DELETE FROM collection.voyage_points WHERE voyage_id = $1`, v.ID); err != nil {
			return err
		}
	}
	departed := &v.Depart
	if s.mayMerge(v) {
		departed = nil
	}
	if err := s.saveEvent(ctx, "departed", v.ID, old.departed, departed); err != nil {
		return err
	}
	return s.saveEvent(ctx, "arrived", v.ID, old.arrived, v.Arrive)
}

// mayMerge reports whether the vessel may only be shifting from the anchorage to its berth, or
// turning back: announcing a departure would be premature.
func (s *voyageSaver) mayMerge(v Voyage) bool {
	if v.To != nil || len(s.pts) == 0 {
		return false
	}
	last := s.pts[len(s.pts)-1]
	away := last.Time.Sub(v.Depart)
	if v.From.Kind == KindAnchorage {
		return away <= MergeWithin && pointKm(Point{Lat: v.From.Lat, Lon: v.From.Lon}, last) <= MergeKm
	}
	return v.From.Kind == KindPort && away < SameMergeGap
}

// leg is the voyage's points (to now while underway), the distance sailed in nm, and the longest
// silence, counting the one before departure. blind: a silence may hide when it really left or
// arrived, or a call on the way (it hardly moved meanwhile).
func (s *voyageSaver) leg(v Voyage) (leg []Point, distance float64, gap time.Duration, blind bool) {
	lo, hi := since(s.pts, v.Depart), len(s.pts)
	if v.Arrive != nil {
		hi = since(s.pts, v.Arrive.Add(time.Nanosecond))
	}
	for i := max(lo, 1); i < hi; i++ {
		silence, nm := s.pts[i].Time.Sub(s.pts[i-1].Time), pointNM(s.pts[i-1], s.pts[i])
		gap = max(gap, silence)
		if i > lo {
			distance += nm
		}
		atEnd := i == lo || v.Arrive != nil && i == hi-1
		if silence > maxBlindGap && (atEnd || nm/silence.Hours() < StopKn) {
			blind = true
		}
	}
	return s.pts[lo:hi], distance, gap, blind
}

// usability tells whether an arrived voyage is good enough to learn from, and if not, why.
func usability(v Voyage, gap time.Duration, blind bool) (usable bool, reason string) {
	switch {
	case v.From.Kind == KindUnknown || v.To.Kind == KindUnknown:
		return false, "unknown_port"
	case v.From.PortKey == v.To.PortKey:
		return false, "same_port"
	case gap > maxVoyageGap || blind:
		return false, "gap"
	}
	return true, ""
}

// abandonLimit is how long a voyage may take: twice the longest one so far from the same port.
func (s *voyageSaver) abandonLimit(ctx context.Context, v Voyage) (time.Duration, error) {
	var longest *float64
	if err := s.tx.QueryRow(ctx,
		`SELECT max(extract(epoch FROM v.arrive_ts - v.depart_ts))::float8
		 FROM collection.voyages v JOIN collection.port_calls c ON c.id = v.from_call_id
		 WHERE v.status = 'arrived' AND c.port_key = $1`, v.From.PortKey).Scan(&longest); err != nil {
		return 0, err
	}
	if longest == nil {
		return abandonAfter, nil
	}
	return max(2*sched.Seconds(*longest), minAbandonAfter), nil
}

// saveEvent keeps at most one event of a kind per voyage; at nil = it has not happened.
func (s *voyageSaver) saveEvent(ctx context.Context, kind string, voyageID int64, old, at *time.Time) error {
	if sameTime(old, at) {
		return nil
	}
	s.changed = true
	var err error
	switch {
	case at == nil:
		_, err = s.tx.Exec(ctx, `DELETE FROM collection.voyage_events WHERE voyage_id = $1 AND kind = $2`, voyageID, kind)
	case old == nil:
		s.events++
		_, err = s.tx.Exec(ctx, `INSERT INTO collection.voyage_events (kind, asset_id, voyage_id, ts) VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`,
			kind, s.assetID, voyageID, at)
	default:
		_, err = s.tx.Exec(ctx, `UPDATE collection.voyage_events SET ts = $3 WHERE voyage_id = $1 AND kind = $2`, voyageID, kind, at)
	}
	return err
}

// addGapEvents records which underway vessels went silent: RAMUS was asked, but has had no good
// position for a while.
func addGapEvents(ctx context.Context, db *pgxpool.Pool) (int, error) {
	minutes := config.Get().Voyage.GapMinutes
	if !(minutes > 0) {
		return 0, nil
	}
	tag, err := db.Exec(ctx,
		`INSERT INTO collection.voyage_events (kind, asset_id, voyage_id, ts)
		 SELECT 'gap', v.asset_id, v.id, p.ts
		 FROM collection.voyages v
		 JOIN ramus_sync_state s ON s.asset_id = v.asset_id
		 CROSS JOIN LATERAL (SELECT ts FROM collection.positions WHERE asset_id = v.asset_id AND qc_flags = 0 ORDER BY ts DESC LIMIT 1) p
		 WHERE v.status = 'underway' AND s.last_time - p.ts >= $1 * interval '1 minute'
		 ON CONFLICT DO NOTHING`, minutes)
	return int(tag.RowsAffected()), err
}
