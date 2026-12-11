package etalearn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/sched"
	"openmeteo-server/internal/voyage"
)

const (
	// rebuildHour is the local hour of the nightly relearning, after the voyage nightly run (06:00)
	// has rewritten the last days' voyages.
	rebuildHour = 7
	// minGap: a model is not predicted again for a voyage within this much position time.
	minGap = 30 * time.Minute
	// routerTimeout bounds the water router when the port pair has no stored route.
	routerTimeout = 2 * time.Minute
)

// running serialises RunOnce (skips when taken) and Rebuild (waits).
var running sync.Mutex

// StartScheduler predicts and scores every few minutes and relearns the tables every night (and
// once at startup while they are empty).
func StartScheduler(ctx context.Context, db *pgxpool.Pool) {
	minutes := config.Get().Voyage.EtaIntervalMinutes
	if !(minutes > 0) { // also NaN
		log.Printf("eta learn: disabled")
		return
	}
	go func() {
		var n int
		if err := db.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM collection.eta_speeds LIMIT 1) s`).Scan(&n); err != nil {
			log.Printf("[etalearn] %v", err)
			return
		}
		if n == 0 {
			rebuildLogged(ctx, db)
		}
	}()
	sched.Every(ctx, "eta learn", 2*time.Minute, sched.Minutes(minutes), func(ctx context.Context) {
		if _, err := RunOnce(ctx, db); err != nil {
			log.Printf("[etalearn] run failed: %v", err)
		}
	})
	sched.Daily(ctx, "eta learn nightly", rebuildHour, config.Get().Ramus.Timezone, func(ctx context.Context) {
		rebuildLogged(ctx, db)
	})
}

func rebuildLogged(ctx context.Context, db *pgxpool.Pool) {
	speeds, waits, err := Rebuild(ctx, db)
	if err != nil {
		log.Printf("[etalearn] rebuild failed: %v", err)
		return
	}
	log.Printf("[etalearn] learned %d speed rows, %d port waits", speeds, waits)
}

// plan is an open collection.voyage_plans row.
type plan struct {
	id            int64
	assetID       string
	toKey, toName *string
	toLat, toLon  float64
	plannedDepart *time.Time
	createdAt     time.Time
}

// RunOnce scores the predictions of arrived voyages, then predicts every planned voyage under way
// by each model; predicted is how many predictions were written.
func RunOnce(ctx context.Context, db *pgxpool.Pool) (predicted int, err error) {
	if !running.TryLock() {
		return 0, nil
	}
	defer running.Unlock()
	// A failed score must not stop today's predictions; it is retried next tick.
	var errs []error
	if _, err := Score(ctx, db); err != nil {
		errs = append(errs, fmt.Errorf("score: %w", err))
	}
	rows, err := db.Query(ctx,
		`SELECT id, asset_id, to_port_key, to_name, to_lat, to_lon, planned_depart_ts, created_at
		 FROM collection.voyage_plans WHERE closed_at IS NULL ORDER BY id`)
	if err != nil {
		return 0, errors.Join(append(errs, err)...)
	}
	plans, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (p plan, err error) {
		return p, r.Scan(&p.id, &p.assetID, &p.toKey, &p.toName, &p.toLat, &p.toLon, &p.plannedDepart, &p.createdAt)
	})
	if err != nil {
		return 0, errors.Join(append(errs, err)...)
	}
	for _, p := range plans {
		n, err := predictPlan(ctx, db, p)
		predicted += n
		if err != nil {
			errs = append(errs, fmt.Errorf("plan %d (%s): %w", p.id, p.assetID, err))
			if ctx.Err() != nil {
				break
			}
		}
	}
	return predicted, errors.Join(errs...)
}

func predictPlan(ctx context.Context, db *pgxpool.Pool, p plan) (int, error) {
	u, err := LoadUnderway(ctx, db, p.assetID)
	if err != nil || u == nil {
		return 0, err
	}
	// A plan is entered around departure, before or after it; a voyage that left well before is an
	// earlier leg.
	since := p.createdAt
	if p.plannedDepart != nil && p.plannedDepart.Before(since) {
		since = *p.plannedDepart
	}
	if u.Depart.Before(since.Add(-24 * time.Hour)) {
		return 0, nil
	}
	pts, err := voyage.LoadPoints(ctx, db, p.assetID, u.Depart, time.Time{})
	if err != nil || len(pts) == 0 {
		return 0, err
	}
	last := pts[len(pts)-1]
	runTS := last.Time
	toKey := deref(p.toKey)

	dist, distSource, err := distToGo(ctx, db, u, p, pts)
	if err != nil {
		log.Printf("[etalearn] %s: distance to go: %v", p.assetID, err) // the AIS benchmark needs none
	}

	var preds []prediction
	if dist != nil {
		sog := last.SOG
		kn, source := BaselineSpeed(sog, avgMoving(pts, 6*time.Hour, eta.MinMovingKn), eta.MinMovingKn, eta.FallbackKn)
		preds = append(preds, prediction{model: ModelBaseline, dist: dist, speed: &kn,
			eta: after(runTS, *dist, kn), details: map[string]any{"speed_source": source, "dist_source": distSource}})

		recent := pts
		for len(recent) > 1 && runTS.Sub(recent[0].Time) > time.Hour {
			recent = recent[1:]
		}
		sea, err := voyage.SeaStateAt(ctx, db, p.assetID, recent)
		if err != nil {
			return 0, fmt.Errorf("sea state: %w", err)
		}
		route := RouteKey(u.FromKey, toKey)
		t, err := LoadTables(ctx, db, route, p.assetID, toKey)
		if err != nil {
			return 0, fmt.Errorf("tables: %w", err)
		}
		if r := Predict(Input{AssetID: p.assetID, Route: route, ToPortKey: toKey, DistToGoNm: *dist, At: runTS,
			WaveM: sea.WaveM, WindHeadKn: sea.WindHeadKn}, t); r != nil {
			d := map[string]any{"level": r.Level, "samples": r.Samples, "voyages": r.Voyages,
				"wave_bin": r.WaveBin, "head_bin": r.HeadBin, "early_eta": r.EarlyETA, "late_eta": r.LateETA,
				"speed_low_kn": r.SpeedLowKn, "speed_high_kn": r.SpeedHighKn, "dist_source": distSource,
				"wave_m": sea.WaveM, "wind_head_kn": sea.WindHeadKn}
			if r.WaitMin != nil {
				d["wait_level"], d["wait_samples"], d["berth_eta"] = r.WaitLevel, r.WaitSamples, r.BerthETA
			}
			kn := r.SpeedKn
			preds = append(preds, prediction{model: ModelLearned, dist: dist, speed: &kn, wait: r.WaitMin,
				eta: r.ETA, details: d})
		}
	}
	if a, err := aisPrediction(ctx, db, p.assetID, u.Depart, runTS); err != nil {
		log.Printf("[etalearn] %s: AIS ETA: %v", p.assetID, err)
	} else if a != nil {
		a.dist = dist
		preds = append(preds, *a)
	}

	// One failed insert (e.g. the voyage was rebuilt meanwhile) must not drop the other models.
	n := 0
	var errs []error
	for _, pr := range preds {
		ok, err := insertPrediction(ctx, db, p, u.VoyageID, runTS, pr)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", pr.model, err))
			continue
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// distToGo is the distance left along the stored route of the port pair, else along a route from
// the water router; nil when neither is known.
func distToGo(ctx context.Context, db *pgxpool.Pool, u *Underway, p plan, pts []voyage.Point) (*float64, string, error) {
	if u.FromKey != "" && p.toKey != nil {
		d, err := voyage.DistToGo(ctx, db, u.FromKey, *p.toKey, pts)
		if err != nil {
			return nil, "", err
		}
		if d != nil {
			return d, "route", nil
		}
	}
	last := pts[len(pts)-1]
	rctx, cancel := context.WithTimeout(ctx, routerTimeout)
	defer cancel()
	r, _, err := eta.Route(rctx, p.assetID, eta.LonLat{last.Lon, last.Lat}, eta.LonLat{p.toLon, p.toLat}, 0, false)
	if err != nil {
		return nil, "", err
	}
	d := eta.LineNm(r.Path)
	for _, leg := range r.Approach {
		d += eta.LineNm(leg)
	}
	return &d, "router", nil
}

// avgMoving is the mean SOG of the points of the last span (before the last point) at or above
// minMoving, as handlers/eta.go's 6 h average; nil when there are none.
func avgMoving(pts []voyage.Point, span time.Duration, minMoving float64) *float64 {
	if len(pts) == 0 {
		return nil
	}
	from := pts[len(pts)-1].Time.Add(-span)
	sum, n := 0.0, 0
	for _, p := range pts {
		if p.Time.After(from) && p.SOG != nil && *p.SOG >= minMoving {
			sum += *p.SOG
			n++
		}
	}
	if n == 0 {
		return nil
	}
	avg := sum / float64(n)
	return &avg
}

// aisPrediction is the ETA the crew typed into AIS, if the asset is linked to an MMSI and it is set
// and not older than this voyage.
func aisPrediction(ctx context.Context, db *pgxpool.Pool, assetID string, depart, now time.Time) (*prediction, error) {
	var reported, dest *string
	var updated time.Time
	err := db.QueryRow(ctx,
		`SELECT a.reported_eta, a.destination, a.updated_at
		 FROM collection.vessel_links l JOIN collection.ais_vessels a ON a.mmsi = l.mmsi
		 WHERE l.asset_id = $1`, assetID).Scan(&reported, &dest, &updated)
	if errors.Is(err, pgx.ErrNoRows) || reported == nil {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t, ok := ParseReportedETA(*reported, now)
	if !ok || updated.Before(depart) || t.Before(depart) {
		return nil, nil
	}
	return &prediction{model: ModelAIS, eta: t,
		details: map[string]any{"reported_eta": *reported, "destination": dest, "updated_at": updated}}, nil
}

// ParseReportedETA reads an AIS ETA ("MM-DD HH:MM" UTC, no year) in the year that puts it nearest to
// now; false for the "not available" values (month or day 0, hour 24, minute 60).
func ParseReportedETA(s string, now time.Time) (time.Time, bool) {
	t, err := time.Parse("01-02 15:04", s)
	if err != nil {
		return time.Time{}, false
	}
	now = now.UTC()
	var best time.Time
	for _, y := range []int{now.Year() - 1, now.Year(), now.Year() + 1} {
		c := time.Date(y, t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
		if c.Month() != t.Month() { // 29 Feb in a common year
			continue
		}
		if best.IsZero() || absDur(c.Sub(now)) < absDur(best.Sub(now)) {
			best = c
		}
	}
	return best, !best.IsZero()
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

type prediction struct {
	model       string
	dist, speed *float64
	wait        *float64
	eta         time.Time
	details     map[string]any
}

// insertPrediction writes pr unless the voyage already has one by the model from less than minGap
// of position time ago; false when nothing was written.
func insertPrediction(ctx context.Context, db *pgxpool.Pool, p plan, voyageID int64, runTS time.Time, pr prediction) (bool, error) {
	details, err := json.Marshal(pr.details)
	if err != nil {
		return false, err
	}
	tag, err := db.Exec(ctx,
		`INSERT INTO collection.eta_predictions
		   (asset_id, voyage_id, plan_id, run_ts, model, dist_to_go_nm, speed_kn, wait_min, eta_ts, details)
		 SELECT $1, $2, $3, $4, $5, $6, $7, $8, $9, $10
		 WHERE NOT EXISTS (SELECT 1 FROM collection.eta_predictions
		                   WHERE voyage_id = $2 AND model = $5 AND run_ts > $4::timestamptz - $11::interval
		                     AND run_ts <= $4)
		 ON CONFLICT DO NOTHING`,
		p.assetID, voyageID, p.id, runTS, pr.model, pr.dist, pr.speed, pr.wait, pr.eta, details, minGap)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}
