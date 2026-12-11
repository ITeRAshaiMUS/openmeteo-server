package voyage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/geo"
)

const (
	sourceRouter = "router" // from internal/eta
	sourceTrack  = "track"  // as sailed

	trackVoyages     = 5               // voyages of a pair before its route becomes a sailed track
	routeTimeout     = 2 * time.Minute // the router downloads depth tiles
	routeRetry       = 24 * time.Hour
	trackToleranceNm = 0.1
	trackMaxPoints   = 500

	offRouteNm   = 5.0              // further from the route than this, its distance says nothing
	searchNm     = 2.0              // how far past the ship's own movement to look ahead on the route
	leapPenalty  = 0.2              // nm of cost per nm of progress the ship's movement does not explain
	lostNm       = 2.0              // a later part this much nearer means the ship may have cut across to it...
	lostDuration = 30 * time.Minute // ...and after this long following it, it has
	lostMoveNm   = 0.5
)

// --- Distance to go -----------------------------------------------------------------------------

// refRoute is a reference route with the distance from its start to each point.
type refRoute struct {
	pts []geo.XY
	cum []float64
}

// newRefRoute returns nil for less than two points.
func newRefRoute(pts []geo.XY) *refRoute {
	if len(pts) < 2 {
		return nil
	}
	r := &refRoute{pts, make([]float64, len(pts))}
	for i := 1; i < len(pts); i++ {
		r.cum[i] = r.cum[i-1] + geo.NmXY(pts[i-1], pts[i])
	}
	return r
}

func (r *refRoute) length() float64 { return r.cum[len(r.cum)-1] }

// nearest finds the place nearest to p on the stretch lo..hi (nm from the start): how far along the
// route it is, and how far p is off. Progress past expect costs extra, so that of two passes
// through the same water the earlier one wins.
func (r *refRoute) nearest(p geo.XY, lo, hi, expect float64) (along, off float64) {
	along, off = lo, math.Inf(1)
	best := math.Inf(1)
	for i := 1; i < len(r.pts); i++ {
		from, to := r.cum[i-1], r.cum[i]
		if to < lo || from == to {
			continue
		}
		if from > hi {
			break
		}
		at := func(nm float64) geo.XY {
			t := (nm - from) / (to - from)
			a, b := r.pts[i-1], r.pts[i]
			return geo.XY{a[0] + (b[0]-a[0])*t, a[1] + (b[1]-a[1])*t}
		}
		start, end := max(from, lo), min(to, hi)
		a := at(start)
		pt, d := geo.ProjectOnSegment(p, a, at(end))
		s := min(start+geo.NmXY(a, pt), end)
		if cost := d + leapPenalty*max(0, s-expect); cost < best {
			best, along, off = cost, s, d
		}
	}
	return along, off
}

// progress follows one voyage along its route. The distance to go never grows: a route may pass the
// same place twice (into a river and out again), so only the part ahead, within reach of the ship's
// own movement, is considered.
type progress struct {
	route *refRoute
	along float64 // nm from the route's start
	prev  *geo.XY // last point
	moved float64 // nm sailed since the ship was last on the route

	// When the ship began following a later part of the route, and where on it.
	lostSince time.Time
	lostAlong float64
}

// toGo is the distance left from the next point, or nil off the route.
func (g *progress) toGo(p Point) *float64 {
	at := geo.XY{p.Lon, p.Lat}
	if g.prev != nil {
		g.moved += geo.NmXY(*g.prev, at)
	}
	g.prev = &at

	total := g.route.length()
	along, off := g.route.nearest(at, g.along, g.along+searchNm+2*g.moved, g.along+g.moved)
	lost := false
	if off > lostNm {
		far, farOff := g.route.nearest(at, g.along, total, total)
		if lost = farOff < off-lostNm; lost {
			switch {
			case g.lostSince.IsZero() || far < g.lostAlong: // sailing the other way is not following
				g.lostSince, g.lostAlong = p.Time, far
			case p.Time.Sub(g.lostSince) >= lostDuration && far > g.lostAlong+lostMoveNm:
				along, off, lost = far, farOff, false
			}
		}
	}
	if !lost {
		g.lostSince = time.Time{}
	}
	if off > offRouteNm {
		return nil
	}
	g.along, g.moved = along, 0
	left := max(0, total-along)
	return &left
}

// --- Making routes ------------------------------------------------------------------------------

// routeLine makes one line from start to end out of a plan. Its approach legs need no sorting: each
// is a straight line between the path and either end (or, in a hybrid plan, a joint in the
// middle), so joining the path to both ends draws the same.
func routeLine(start geo.XY, plan *eta.Plan, end geo.XY) []geo.XY {
	out := []geo.XY{start}
	for _, p := range append(append([]geo.XY{}, plan.Path...), end) {
		if p != out[len(out)-1] {
			out = append(out, p)
		}
	}
	return out
}

// simplify drops the points that are within tolNm of the line without them (Douglas-Peucker).
func simplify(pts []geo.XY, tolNm float64) []geo.XY {
	if len(pts) < 3 {
		return pts
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true
	todo := [][2]int{{0, len(pts) - 1}}
	for len(todo) > 0 {
		a, b := todo[len(todo)-1][0], todo[len(todo)-1][1]
		todo = todo[:len(todo)-1]
		far, farD := 0, tolNm
		for i := a + 1; i < b; i++ {
			if _, d := geo.ProjectOnSegment(pts[i], pts[a], pts[b]); d > farD {
				far, farD = i, d
			}
		}
		if far > 0 {
			keep[far] = true
			todo = append(todo, [2]int{a, far}, [2]int{far, b})
		}
	}
	var out []geo.XY
	for i, p := range pts {
		if keep[i] {
			out = append(out, p)
		}
	}
	return out
}

// trackLine is a sailed track as a route.
func trackLine(pts []Point) []geo.XY {
	line := make([]geo.XY, len(pts))
	for i, p := range pts {
		line[i] = geo.XY{p.Lon, p.Lat}
	}
	for tol := trackToleranceNm; ; tol *= 2 {
		if out := simplify(line, tol); len(out) <= trackMaxPoints {
			return out
		}
	}
}

// --- Storage ------------------------------------------------------------------------------------

// loadRoute reads the reference route of a port pair; nil when there is none.
func loadRoute(ctx context.Context, q querier, from, to string) (*refRoute, error) {
	if from == "" || to == "" {
		return nil, nil
	}
	var data []byte
	err := q.QueryRow(ctx, `SELECT points FROM collection.routes WHERE from_key = $1 AND to_key = $2`, from, to).Scan(&data)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var pts []geo.XY
	if err := json.Unmarshal(data, &pts); err != nil {
		return nil, fmt.Errorf("route %s>%s: %w", from, to, err)
	}
	return newRefRoute(pts), nil
}

// storeRoute never puts a router route over a sailed one.
func storeRoute(ctx context.Context, db *pgxpool.Pool, from, to string, line []geo.XY, source string) error {
	rounded := make([]geo.XY, len(line))
	for i, p := range line {
		rounded[i] = geo.XY{math.Round(p[0]*1e5) / 1e5, math.Round(p[1]*1e5) / 1e5}
	}
	data, err := json.Marshal(rounded)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx,
		`INSERT INTO collection.routes AS r (from_key, to_key, points, length_nm, source) VALUES ($1, $2, $3::text::jsonb, $4, $5)
		 ON CONFLICT (from_key, to_key) DO UPDATE SET
		   points = EXCLUDED.points, length_nm = EXCLUDED.length_nm, source = EXCLUDED.source, updated_at = now()
		 WHERE r.source = 'router'`, from, to, string(data), geo.LineNmXY(rounded), source)
	return err
}

// trackMaxGap (minutes): a track with a longer silence is drawn straight across it, maybe over land.
const trackMaxGap = 60.0

// --- PlanRoutes ---------------------------------------------------------------------------------

// calculate makes a sea route; a variable so that tests need no network.
var calculate = eta.Calculate

// routeBackoff holds when a failed attempt (from, to, source) may be repeated.
var (
	routeBackoffMu sync.Mutex
	routeBackoff   = map[[3]string]time.Time{}
)

func routeWaiting(key [3]string) bool {
	routeBackoffMu.Lock()
	defer routeBackoffMu.Unlock()
	return time.Now().Before(routeBackoff[key])
}

func routeFailed(key [3]string) {
	routeBackoffMu.Lock()
	defer routeBackoffMu.Unlock()
	routeBackoff[key] = time.Now().Add(routeRetry)
}

// PlanRoutes stores the missing reference routes of up to limit port pairs, and returns how many it
// stored: from the sea router first, from the tracks once a pair has enough voyages. The training
// points of the pair's voyages are rewritten with the new route.
func PlanRoutes(ctx context.Context, db *pgxpool.Pool, limit int) (int, error) {
	type pair struct {
		from, to string
		voyages  int // with a track complete enough to be a route
	}
	rows, err := db.Query(ctx,
		`SELECT f.port_key, t.port_key, (count(*) FILTER (WHERE v.max_gap_min <= $2::float8))::int
		 FROM collection.voyages v
		 JOIN collection.port_calls f ON f.id = v.from_call_id
		 JOIN collection.port_calls t ON t.id = v.to_call_id
		 LEFT JOIN collection.routes r ON r.from_key = f.port_key AND r.to_key = t.port_key
		 WHERE v.status = 'arrived' AND v.usable AND f.port_key <> t.port_key
		 GROUP BY f.port_key, t.port_key, r.source
		 HAVING r.source IS NULL OR (r.source = 'router' AND count(*) FILTER (WHERE v.max_gap_min <= $2::float8) >= $1)
		 ORDER BY max(v.arrive_ts) DESC`, trackVoyages, trackMaxGap)
	if err != nil {
		return 0, err
	}
	pairs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (p pair, err error) {
		return p, r.Scan(&p.from, &p.to, &p.voyages)
	})
	if err != nil {
		return 0, err
	}

	stored, tried := 0, 0
	for _, p := range pairs {
		if tried >= limit {
			break
		}
		source := sourceRouter
		if p.voyages >= trackVoyages {
			source = sourceTrack
		}
		key := [3]string{p.from, p.to, source}
		if routeWaiting(key) {
			continue
		}
		tried++
		line, err := makeRoute(ctx, db, p.from, p.to, source)
		if err != nil {
			if ctx.Err() != nil {
				return stored, ctx.Err()
			}
			log.Printf("[voyage] no %s route %s > %s, next try in %s: %v", source, p.from, p.to, routeRetry, err)
			routeFailed(key)
			continue
		}
		if err := storeRoute(ctx, db, p.from, p.to, line, source); err != nil {
			return stored, err
		}
		stored++
		if err := relabel(ctx, db, p.from, p.to); err != nil {
			// Without the route the pair is planned, and its points rewritten, again.
			_, derr := db.Exec(context.WithoutCancel(ctx), `DELETE FROM collection.routes WHERE from_key = $1 AND to_key = $2`, p.from, p.to)
			return stored - 1, errors.Join(err, derr)
		}
	}
	return stored, nil
}

// makeRoute works out the route of a port pair from its usable voyages.
func makeRoute(ctx context.Context, db *pgxpool.Pool, from, to, source string) ([]geo.XY, error) {
	// The newest voyage, or the one of median length.
	order, skip, maxGap := `v.arrive_ts DESC`, `0`, math.Inf(1)
	if source == sourceTrack {
		order, skip, maxGap = `v.distance_nm`, `(SELECT (count(*) - 1) / 2 FROM pair)`, trackMaxGap
	}
	var asset string
	var depart, arrive time.Time
	err := db.QueryRow(ctx,
		`WITH pair AS (
		   SELECT v.* FROM collection.voyages v
		   JOIN collection.port_calls f ON f.id = v.from_call_id
		   JOIN collection.port_calls t ON t.id = v.to_call_id
		   WHERE v.status = 'arrived' AND v.usable AND f.port_key = $1 AND t.port_key = $2 AND v.max_gap_min <= $3::float8
		 )
		 SELECT v.asset_id, v.depart_ts, v.arrive_ts FROM pair v
		 ORDER BY `+order+`, v.id LIMIT 1 OFFSET `+skip, from, to, maxGap).Scan(&asset, &depart, &arrive)
	if err != nil {
		return nil, err
	}
	pts, err := loadPoints(ctx, db, asset, depart, arrive)
	if err != nil {
		return nil, err
	}
	if len(pts) < 2 {
		return nil, errors.New("the voyage has no positions")
	}
	if source == sourceTrack {
		return trackLine(pts), nil
	}
	start, end := pts[0], pts[len(pts)-1]
	a, b := geo.XY{start.Lon, start.Lat}, geo.XY{end.Lon, end.Lat}
	ctx, cancel := context.WithTimeout(ctx, routeTimeout)
	defer cancel()
	plan, err := calculate(ctx, a, b, 0) // no draft is known: any water will do, as in GET /eta
	if err != nil {
		return nil, err
	}
	line := routeLine(a, plan, b)
	if len(line) < 2 {
		return nil, errors.New("the route has no length")
	}
	return line, nil
}

// relabel rewrites the points of every arrived voyage of a port pair.
func relabel(ctx context.Context, db *pgxpool.Pool, from, to string) error {
	type ref struct {
		id    int64
		asset string
	}
	rows, err := db.Query(ctx,
		`SELECT v.id, v.asset_id FROM collection.voyages v
		 JOIN collection.port_calls f ON f.id = v.from_call_id
		 JOIN collection.port_calls t ON t.id = v.to_call_id
		 WHERE v.status = 'arrived' AND f.port_key = $1 AND t.port_key = $2 ORDER BY v.id`, from, to)
	if err != nil {
		return err
	}
	refs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (x ref, err error) {
		return x, r.Scan(&x.id, &x.asset)
	})
	if err != nil {
		return err
	}
	var errs []error
	for _, x := range refs {
		if err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error { return relabelVoyage(ctx, tx, x.id, x.asset) }); err != nil {
			errs = append(errs, fmt.Errorf("voyage %d: %w", x.id, err)) // the others still count
		}
	}
	return errors.Join(errs...)
}

func relabelVoyage(ctx context.Context, tx pgx.Tx, id int64, asset string) error {
	if err := lockAsset(ctx, tx, asset); err != nil {
		return err
	}
	// Read again under the lock: it may have changed while the route was calculated.
	v := Voyage{ID: id, AssetID: asset, To: &Call{}}
	err := tx.QueryRow(ctx,
		`SELECT v.depart_ts, v.arrive_ts, coalesce(f.port_key, ''), coalesce(t.port_key, '')
		 FROM collection.voyages v
		 JOIN collection.port_calls f ON f.id = v.from_call_id
		 JOIN collection.port_calls t ON t.id = v.to_call_id
		 WHERE v.id = $1 AND v.status = 'arrived' AND v.arrive_ts IS NOT NULL`, id).
		Scan(&v.Depart, &v.Arrive, &v.From.PortKey, &v.To.PortKey)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	pts, err := loadPoints(ctx, tx, asset, v.Depart, *v.Arrive)
	if err != nil {
		return err
	}
	return writeVoyagePoints(ctx, tx, v, pts)
}
