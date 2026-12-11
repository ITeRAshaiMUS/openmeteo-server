package readstore

// Voyage plans: where a vessel is going (collection.voyage_plans). Unlike the rest of this package
// these are writes as well as reads: the one collection table the Mentari backend writes. The SQL
// lives here, with the collector's other queries, and the backend reaches it through the collector
// (handlers/voyageplans.go proxies /voyage-plans in MODE=backend).

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// VoyagePlan is one collection.voyage_plans row. Times are ISO strings.
type VoyagePlan struct {
	ID              int64    `json:"id"`
	AssetID         string   `json:"asset_id"`
	ToPortKey       *string  `json:"to_port_key"` // nil = a bare position
	ToName          *string  `json:"to_name"`
	ToLat           float64  `json:"to_lat"`
	ToLon           float64  `json:"to_lon"`
	PlannedDepartTs *string  `json:"planned_depart_ts"`
	DraftM          *float64 `json:"draft_m"`
	CreatedAt       string   `json:"created_at"`
	ClosedAt        *string  `json:"closed_at"` // nil = open
}

// NewVoyagePlan is a plan to insert.
type NewVoyagePlan struct {
	AssetID       string
	ToPortKey     *string
	ToName        *string
	ToLat, ToLon  float64
	PlannedDepart *time.Time
	DraftM        *float64
}

const voyagePlanCols = `id, asset_id, to_port_key, to_name, to_lat, to_lon, planned_depart_ts,
    round(draft_m::numeric, 2)::float8, created_at, closed_at`

func scanVoyagePlan(row pgx.CollectableRow) (VoyagePlan, error) {
	var p VoyagePlan
	var planned, closed *time.Time
	var created time.Time
	err := row.Scan(&p.ID, &p.AssetID, &p.ToPortKey, &p.ToName, &p.ToLat, &p.ToLon, &planned, &p.DraftM, &created, &closed)
	p.PlannedDepartTs, p.CreatedAt, p.ClosedAt = isoPtr(planned), JSISO(created), isoPtr(closed)
	return p, err
}

// VoyagePlans lists the plans of an asset (every asset when ""), only the open ones when openOnly,
// newest first; at most 500, never nil.
func VoyagePlans(ctx context.Context, db *pgxpool.Pool, assetID string, openOnly bool) ([]VoyagePlan, error) {
	rows, err := db.Query(ctx, `SELECT `+voyagePlanCols+` FROM collection.voyage_plans
		WHERE ($1 = '' OR asset_id = $1) AND (NOT $2 OR closed_at IS NULL)
		ORDER BY created_at DESC, id DESC LIMIT 500`, assetID, openOnly)
	if err != nil {
		return nil, err
	}
	return collectList(rows, scanVoyagePlan)
}

// CreateVoyagePlan closes the asset's open plan, if any, and inserts p, in one transaction.
func CreateVoyagePlan(ctx context.Context, db *pgxpool.Pool, p NewVoyagePlan) (*VoyagePlan, error) {
	var out VoyagePlan
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		// Two plans for one asset at once would trip the open-plan unique index: take turns.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('voyage_plans:' || $1))`, p.AssetID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx,
			`UPDATE collection.voyage_plans SET closed_at = now() WHERE asset_id = $1 AND closed_at IS NULL`, p.AssetID); err != nil {
			return err
		}
		rows, err := tx.Query(ctx,
			`INSERT INTO collection.voyage_plans (asset_id, to_port_key, to_name, to_lat, to_lon, planned_depart_ts, draft_m)
			 VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING `+voyagePlanCols,
			p.AssetID, p.ToPortKey, p.ToName, p.ToLat, p.ToLon, p.PlannedDepart, p.DraftM)
		if err != nil {
			return err
		}
		out, err = pgx.CollectOneRow(rows, scanVoyagePlan)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// CloseVoyagePlan sets closed_at = now on an open plan (a closed one keeps its time) and returns it;
// nil when there is no such plan.
func CloseVoyagePlan(ctx context.Context, db *pgxpool.Pool, id int64) (*VoyagePlan, error) {
	rows, err := db.Query(ctx,
		`UPDATE collection.voyage_plans SET closed_at = COALESCE(closed_at, now()) WHERE id = $1 RETURNING `+voyagePlanCols, id)
	if err != nil {
		return nil, err
	}
	p, err := pgx.CollectOneRow(rows, scanVoyagePlan)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}
