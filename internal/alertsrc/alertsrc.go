// Package alertsrc picks where the alert jobs (notify rules, asset zone crossings, ship alerts)
// read collection data from: the database directly (default, MODE=all) or the collector's Read API
// (MODE=alerts sets a *svcclient.Collector at startup).
package alertsrc

import (
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/readstore"
)

type holder struct{ r readstore.AlertReader }

var remote atomic.Pointer[holder]

// Set makes For return r for every pool; nil goes back to reading the database.
func Set(r readstore.AlertReader) {
	if r == nil {
		remote.Store(nil)
		return
	}
	remote.Store(&holder{r})
}

// For returns the AlertReader to use: the one given to Set, else readstore.New(db).
func For(db *pgxpool.Pool) readstore.AlertReader {
	if h := remote.Load(); h != nil {
		return h.r
	}
	return readstore.New(db)
}
