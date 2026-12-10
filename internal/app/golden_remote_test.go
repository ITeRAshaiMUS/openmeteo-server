//go:build golden

package app

import (
	"net/http/httptest"
	"testing"

	"openmeteo-server/handlers"
	"openmeteo-server/internal/collectapi"
	"openmeteo-server/internal/svcclient"

	"github.com/jackc/pgx/v5/pgxpool"
)

// MODE=backend: every collection read goes through a collector's Read API (httptest).
func init() {
	goldenModes["remote"] = func(t *testing.T, db *pgxpool.Pool) {
		srv := httptest.NewServer(svcclient.RequireToken("golden", collectapi.New(db)))
		t.Cleanup(srv.Close)
		c := svcclient.NewCollector(srv.URL, nil)
		c.SetToken("golden")
		handlers.SetReader(handlers.NewRemoteReader(c))
		t.Cleanup(func() { handlers.SetReader(nil) })
	}
}
