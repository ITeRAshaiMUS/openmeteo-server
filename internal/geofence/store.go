package geofence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/geo"
)

// Create inserts a drawn zone (POST /geofences) and returns the stored row.
func Create(ctx context.Context, db *pgxpool.Pool, name string, shape geo.Shape, color string, notify bool) (Fence, error) {
	points, err := json.Marshal(shape.Points)
	if err != nil {
		return Fence{}, err
	}
	rows, err := db.Query(ctx,
		`INSERT INTO geofences (name, kind, points, radius_km, color, notify, area_km2)
		 VALUES ($1, $2, $3::jsonb, $4, $5, $6, $7) RETURNING `+Columns,
		name, shape.Kind, string(points), shape.RadiusKm, color, notify, AreaKm2(shape))
	if err != nil {
		return Fence{}, err
	}
	return pgx.CollectOneRow(rows, ScanFence)
}

// Update describes a PATCH; nil fields are left alone. WatchAssetIDs set with an empty/nil Value
// stores NULL (every asset).
type Update struct {
	Name          *string
	Color         *string
	Visible       *bool
	Notify        *bool
	WatchAssets   *bool
	WatchAssetIDs *struct{ Value []string }
	Shape         *geo.Shape
}

// Empty reports whether the update changes nothing.
func (u Update) Empty() bool {
	return u.Name == nil && u.Color == nil && u.Visible == nil && u.Notify == nil && u.WatchAssets == nil &&
		u.WatchAssetIDs == nil && u.Shape == nil
}

// ResetsWatch reports whether asset tracking starts afresh (watch settings or shape changed).
func (u Update) ResetsWatch() bool {
	return u.WatchAssets != nil || u.WatchAssetIDs != nil || u.Shape != nil
}

// Apply runs the UPDATE (with updated_at = now()); found is false when no zone has the id.
func Apply(ctx context.Context, db *pgxpool.Pool, id int64, u Update) (f Fence, found bool, err error) {
	var sets []string
	var params []any
	set := func(col string, value any, cast string) {
		params = append(params, value)
		sets = append(sets, fmt.Sprintf("%s = $%d%s", col, len(params), cast))
	}
	if u.Name != nil {
		set("name", *u.Name, "")
	}
	if u.Color != nil {
		set("color", *u.Color, "")
	}
	if u.Visible != nil {
		set("visible", *u.Visible, "")
	}
	if u.Notify != nil {
		set("notify", *u.Notify, "")
	}
	if u.WatchAssets != nil {
		set("watch_assets", *u.WatchAssets, "")
	}
	if u.WatchAssetIDs != nil {
		var ids any
		if len(u.WatchAssetIDs.Value) > 0 {
			ids = u.WatchAssetIDs.Value
		}
		set("watch_asset_ids", ids, "::text[]")
	}
	if u.Shape != nil {
		points, err := json.Marshal(u.Shape.Points)
		if err != nil {
			return Fence{}, false, err
		}
		set("kind", u.Shape.Kind, "")
		set("points", string(points), "::jsonb")
		set("radius_km", u.Shape.RadiusKm, "")
		set("area_km2", AreaKm2(*u.Shape), "")
	}
	if len(sets) == 0 {
		return Fence{}, false, errors.New("geofence: nothing to update")
	}
	params = append(params, id)
	rows, err := db.Query(ctx,
		fmt.Sprintf(`UPDATE geofences SET %s, updated_at = now() WHERE id = $%d RETURNING %s`, strings.Join(sets, ", "), len(params), Columns),
		params...)
	if err != nil {
		return Fence{}, false, err
	}
	f, err = pgx.CollectOneRow(rows, ScanFence)
	if errors.Is(err, pgx.ErrNoRows) {
		return Fence{}, false, nil
	}
	return f, err == nil, err
}

// ResetWatch forgets where assets were relative to the zone (no announcements for the change itself).
func ResetWatch(ctx context.Context, db *pgxpool.Pool, id int64) error {
	_, err := db.Exec(ctx, `DELETE FROM asset_fence_state WHERE fence_id = $1`, id)
	return err
}

// Remove deletes a zone. A port's zone goes back to the Ports layer instead (off your list,
// monitoring off, asset state and zone rules cleared). found is false when no zone has the id.
func Remove(ctx context.Context, db *pgxpool.Pool, id int64) (found bool, err error) {
	tag, err := db.Exec(ctx,
		`UPDATE geofences SET listed = false, notify = false, watch_assets = false, watch_asset_ids = NULL, updated_at = now()
		 WHERE id = $1 AND port_id IS NOT NULL RETURNING id`, id)
	if err != nil {
		return false, err
	}
	if tag.RowsAffected() > 0 {
		if err := ResetWatch(ctx, db, id); err != nil {
			return true, err
		}
		_, err := db.Exec(ctx, `DELETE FROM alert_rules WHERE fence_id = $1`, id)
		return true, err
	}
	tag, err = db.Exec(ctx, `DELETE FROM geofences WHERE id = $1`, id)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// LogItem is one notification in a zone's log.
type LogItem struct {
	ID        int      `json:"id"`
	CreatedAt JSTime   `json:"created_at"`
	Kind      string   `json:"kind"`
	Title     string   `json:"title"`
	Body      *string  `json:"body"`
	Severity  *string  `json:"severity"`
	Color     *string  `json:"color"`
	Lat       *float64 `json:"lat"`
	Lon       *float64 `json:"lon"`
}

// Log is the GET /geofences/{id}/log response.
type Log struct {
	Items []LogItem `json:"items"`
	Total int       `json:"total"`
}

// LoadLog returns everything announced for one zone (optionally only some kinds), newest first.
func LoadLog(ctx context.Context, db *pgxpool.Pool, id int64, kinds []string, limit, offset int) (Log, error) {
	if kinds == nil {
		kinds = []string{}
	}
	const where = `fence_id = $1 AND (cardinality($2::text[]) = 0 OR kind = ANY($2::text[]))`
	out := Log{Items: []LogItem{}}
	g, gctx := errgroup.WithContext(ctx)
	g.Go(func() error {
		rows, err := db.Query(gctx,
			`SELECT id, created_at, kind, title, body, severity, color, lat, lon FROM notifications
			 WHERE `+where+` ORDER BY created_at DESC, id DESC LIMIT $3 OFFSET $4`,
			id, kinds, limit, offset)
		if err != nil {
			return err
		}
		items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (LogItem, error) {
			var it LogItem
			err := row.Scan(&it.ID, (*time.Time)(&it.CreatedAt), &it.Kind, &it.Title, &it.Body, &it.Severity, &it.Color, &it.Lat, &it.Lon)
			return it, err
		})
		if err == nil && items != nil {
			out.Items = items
		}
		return err
	})
	g.Go(func() error {
		return db.QueryRow(gctx, `SELECT count(*)::int AS n FROM notifications WHERE `+where, id, kinds).Scan(&out.Total)
	})
	if err := g.Wait(); err != nil {
		return Log{}, err
	}
	return out, nil
}
