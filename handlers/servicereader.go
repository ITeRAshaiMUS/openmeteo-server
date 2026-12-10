package handlers

// Reader: where the public routes read collection-owned data (weather readings, RAMUS telemetry,
// asset weather, ports, grid stats). MODE=all and the collector read the database in-process
// (readstore.Store); the backend (MODE=backend) reads through the collector's Read API
// (RemoteReader), so it never queries the collection tables.

import (
	"context"
	"log"
	"sync"
	"sync/atomic"
	"time"

	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/svcclient"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/singleflight"
)

type readerHolder struct{ readstore.Reader }

var currentReader atomic.Pointer[readerHolder]

// SetReader selects the Reader the routes use (nil: read the database directly). Call it before
// serving.
func SetReader(r readstore.Reader) {
	if r == nil {
		currentReader.Store(nil)
		return
	}
	currentReader.Store(&readerHolder{r})
}

// readerFor returns the Reader in use, or one over db when none was set.
func readerFor(db *pgxpool.Pool) readstore.Reader {
	if h := currentReader.Load(); h != nil {
		return h.Reader
	}
	return readstore.New(db)
}

// assetNames maps asset_id → display name. When the names cannot be read at all it logs and
// returns an empty map, so callers show asset ids instead.
func assetNames(ctx context.Context, db *pgxpool.Pool) map[string]string {
	rows, err := readerFor(db).Assets(ctx)
	if err != nil {
		log.Printf("asset names: %v", err)
		return map[string]string{}
	}
	return readstore.AssetNames(rows)
}

// AssetCacheTTL is how long the backend reuses the asset list (names change rarely).
const AssetCacheTTL = 2 * time.Minute

// RemoteReader is the Reader of MODE=backend: the collector's Read API, with the asset list
// cached for AssetCacheTTL. When the collector fails, the last list is served (stale) until it
// answers again.
type RemoteReader struct {
	*svcclient.Collector

	ttl   time.Duration
	now   func() time.Time
	group singleflight.Group
	mu    sync.Mutex
	rows  []readstore.Row
	at    time.Time
}

// NewRemoteReader returns the Read API reader of the collector c.
func NewRemoteReader(c *svcclient.Collector) *RemoteReader {
	return &RemoteReader{Collector: c, ttl: AssetCacheTTL, now: time.Now}
}

var _ readstore.Reader = (*RemoteReader)(nil)

// Assets returns the cached asset list, refreshing it (once for concurrent callers) when older
// than the TTL. A failed refresh serves the previous list, if there is one.
func (r *RemoteReader) Assets(ctx context.Context) ([]readstore.Row, error) {
	r.mu.Lock()
	rows, at := r.rows, r.at
	r.mu.Unlock()
	if rows != nil && r.now().Sub(at) < r.ttl {
		return rows, nil
	}
	v, err, _ := r.group.Do("assets", func() (any, error) {
		fresh, err := r.Collector.Assets(context.WithoutCancel(ctx))
		if err != nil {
			return nil, err
		}
		r.mu.Lock()
		r.rows, r.at = fresh, r.now()
		r.mu.Unlock()
		return fresh, nil
	})
	if err != nil {
		if rows != nil {
			log.Printf("asset list: %v (serving the copy from %s)", err, at.Format(time.RFC3339))
			return rows, nil
		}
		return nil, err
	}
	return v.([]readstore.Row), nil
}
