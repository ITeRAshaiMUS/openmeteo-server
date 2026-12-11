package ramus

// Nightly re-fetch of past days. Ships that lose their connection send data hours late; the ingest
// cursor only steps back 15 minutes (overlapS), so such data would never be stored.

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
	"openmeteo-server/internal/sched"
)

// reconcileHour is the local hour (RAMUS_TIMEZONE) of the nightly run.
const reconcileHour = 3

// ReconcileResult counts one nightly run.
type ReconcileResult struct {
	Windows int // asset-days fetched
	Rows    int
	Skipped string // why it stopped early ("" = complete)
}

// liveNeed is how many requests a day of normal ingest uses: the part of the quota Reconcile leaves.
func liveNeed(assets int, intervalMinutes float64) float64 {
	if !(intervalMinutes > 0) {
		return 0
	}
	return float64(assets) * math.Ceil(24*60/intervalMinutes)
}

// Reconcile fetches the days in RAMUS_RECONCILE_DAYS again for every ingested asset. It never moves
// the sync cursor, and stops when the remaining quota is needed for the day's normal ingest.
func Reconcile(ctx context.Context, db *pgxpool.Pool, now time.Time) (ReconcileResult, error) {
	var res ReconcileResult
	cfg := config.Get().Ramus
	c := newClient()
	ids, err := ingestAssetIDs(ctx, db, cfg.AssetIDs)
	if err != nil {
		return res, err
	}
	if err := refreshUsage(ctx, c, true); err != nil {
		return res, err
	}
	usage, base := LastUsage(), RequestCount()
	left := jsNumber(usage["remaining_quota"], usage["remaining_quota"] != nil)
	reserve := cfg.QuotaReserve + liveNeed(len(ids), cfg.IntervalMinutes)

	for _, daysAgo := range cfg.ReconcileDays {
		from := DayStart(float64(now.Unix()), float64(cfg.Timezone)) - float64(daysAgo)*86400
		to := from + 86400 - 1
		for _, id := range ids {
			if err := ctx.Err(); err != nil {
				return res, err
			}
			// An unknown quota (NaN) also stops here: this job is never worth starving the ingest.
			if !(left-float64(RequestCount()-base) > reserve) {
				res.Skipped = fmt.Sprintf("quota: %v left at start, %v reserved for normal ingest", left, reserve)
				return res, nil
			}
			n, err := fetchWindow(ctx, c, id, from, to, func(rows []Row) (int, error) {
				return storeReadings(ctx, db, id, rows)
			})
			if err != nil {
				var re *Error
				if errors.As(err, &re) && (re.Status == 401 || re.Status == 429) {
					return res, err
				}
				log.Printf("[ramus] reconcile %s: %v", id, err)
				continue
			}
			res.Windows++
			res.Rows += n
			buildPositions(ctx, db, id, from, to)
		}
	}
	return res, nil
}

// StartReconcileScheduler runs Reconcile every night (off without RAMUS_API_TOKEN or with an empty
// RAMUS_RECONCILE_DAYS).
func StartReconcileScheduler(ctx context.Context, db *pgxpool.Pool) {
	cfg := config.Get().Ramus
	if cfg.Token == "" || len(cfg.ReconcileDays) == 0 {
		log.Printf("RAMUS reconcile disabled")
		return
	}
	log.Printf("RAMUS reconcile every night at %02d:00 (UTC+%d), days back: %v", reconcileHour, cfg.Timezone, cfg.ReconcileDays)
	sched.Daily(ctx, "RAMUS reconcile", reconcileHour, cfg.Timezone, func(ctx context.Context) {
		r, err := Reconcile(ctx, db, time.Now())
		if err != nil {
			log.Printf("[ramus] reconcile stopped: %v", err)
		}
		if r.Skipped != "" {
			log.Printf("[ramus] reconcile stopped early (%s)", r.Skipped)
		}
		log.Printf("[ramus] reconcile: %d asset-day(s), %d row(s)", r.Windows, r.Rows)
	})
}
