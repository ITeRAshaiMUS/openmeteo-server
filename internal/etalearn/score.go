package etalearn

import (
	"context"

	"github.com/jackc/pgx/v5/pgxpool"
)

// planMatch is true when the arrival call c is the plan pl's destination: the same port, or for a
// plan to a bare position, a stop within 10 km of it.
const planMatch = `(CASE WHEN pl.to_port_key IS NOT NULL THEN c.port_key IS NOT DISTINCT FROM pl.to_port_key
	ELSE 2 * 6371 * asin(least(1, sqrt(power(sin(radians(c.lat - pl.to_lat) / 2), 2)
	     + cos(radians(pl.to_lat)) * cos(radians(c.lat)) * power(sin(radians(c.lon - pl.to_lon) / 2), 2)))) <= 10 END)`

// Score sets actual_ts and error_min of the predictions whose voyage arrived at the plan's
// destination; the predictions of voyages that ended elsewhere (an unplanned stop, abandoned) are
// deleted, since they predicted an arrival that never came. It also closes the plans whose
// destination has been reached. scored is how many predictions were scored.
func Score(ctx context.Context, db *pgxpool.Pool) (scored int, err error) {
	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx)
	tag, err := tx.Exec(ctx,
		`UPDATE collection.eta_predictions p
		 SET actual_ts = v.arrive_ts, error_min = extract(epoch FROM p.eta_ts - v.arrive_ts) / 60
		 FROM collection.voyages v
		 JOIN collection.port_calls c ON c.id = v.to_call_id,
		      collection.voyage_plans pl
		 WHERE p.actual_ts IS NULL AND v.id = p.voyage_id AND v.status = 'arrived' AND v.arrive_ts IS NOT NULL
		   AND pl.id = p.plan_id AND `+planMatch)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM collection.eta_predictions p USING collection.voyages v
		 WHERE p.actual_ts IS NULL AND v.id = p.voyage_id AND v.status IN ('arrived', 'abandoned')`); err != nil {
		return 0, err
	}
	// The first arrival there after the plan was made closes it.
	if _, err := tx.Exec(ctx,
		`UPDATE collection.voyage_plans u SET closed_at = a.arrive_ts
		 FROM (SELECT pl.id, min(v.arrive_ts) AS arrive_ts
		       FROM collection.voyage_plans pl
		       JOIN collection.voyages v ON v.asset_id = pl.asset_id
		       JOIN collection.port_calls c ON c.id = v.to_call_id
		       WHERE pl.closed_at IS NULL AND v.status = 'arrived' AND v.arrive_ts > pl.created_at AND `+planMatch+`
		       GROUP BY pl.id) a
		 WHERE u.id = a.id`); err != nil {
		return 0, err
	}
	return int(tag.RowsAffected()), tx.Commit(ctx)
}
