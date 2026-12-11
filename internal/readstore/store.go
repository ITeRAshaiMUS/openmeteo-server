// Package readstore holds the SQL of every read of collection-owned data (weather readings, RAMUS
// telemetry, asset weather, ports, the field and tide grids). Two things implement Reader:
//
//   - *Store reads the database directly. The collector serves it as the Read API
//     (internal/readapi), and MODE=all uses it in-process.
//   - *svcclient.Collector calls that Read API over HTTP (MODE=backend), so the backend reads
//     collection data without touching the collection tables.
//
// The alert service's reads are a separate interface, AlertReader (alerts.go), implemented by the
// same two types (MODE=alerts picks the HTTP one through internal/alertsrc).
//
// Results are plain JSON values (rows as map[string]any with times already as ISO strings, or the
// typed structs in each domain file), so they arrive through the Read API unchanged.
package readstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Reader is every read of collection data. Each domain declares its part in its own file.
type Reader interface {
	AssetReader
	WeatherReader
	RamusReader
	PortReader
	StatsReader
	DatalogReader
	EtaReader
	VoyageReader
}

// Store is the database-backed Reader.
type Store struct {
	DB *pgxpool.Pool
}

// New returns the Reader that queries db directly.
func New(db *pgxpool.Pool) *Store { return &Store{DB: db} }

var _ Reader = (*Store)(nil)

// Row is one result row: column → value, times as ISO strings (see JSRow).
type Row = map[string]any

// QueryMaps runs a query and returns every row as a map (like `rows` from node-pg); never nil.
func QueryMaps(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) ([]Row, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToMap)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []map[string]any{}
	}
	for _, row := range list {
		JSRow(row)
	}
	return list, nil
}

// QueryMap returns the first row as a map, or nil when there is none.
func QueryMap(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) (Row, error) {
	list, err := QueryMaps(ctx, db, sql, args...)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}

// JSRow rewrites time values the way node-pg + JSON.stringify send them
// (Date.toISOString: UTC, milliseconds, "Z"), so clients get the same strings as from the TS server.
func JSRow(row map[string]any) map[string]any {
	for k, v := range row {
		if t, ok := v.(time.Time); ok {
			row[k] = JSISO(t)
		}
	}
	return row
}

// JSISO is Date.prototype.toISOString.
func JSISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }
