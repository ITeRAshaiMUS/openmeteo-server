package voyage

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/geo"
)

// For the database tests, which are outside the package because they need handlers.Migrate.

func FeaturesWrite(ctx context.Context, tx pgx.Tx, v Voyage, from, to time.Time) error {
	pts, err := loadPoints(ctx, tx, v.AssetID, from, to)
	if err != nil {
		return err
	}
	return writeVoyagePoints(ctx, tx, v, pts)
}

func FeaturesSetRouter(f func(ctx context.Context, from, to geo.XY, minDepth float64) (*eta.Plan, error)) (restore func()) {
	old := calculate
	calculate = f
	return func() { calculate = old }
}

func FeaturesForgetFailures() {
	routeBackoffMu.Lock()
	defer routeBackoffMu.Unlock()
	clear(routeBackoff)
}
