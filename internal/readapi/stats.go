package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerStats adds the GET /read/... routes of readstore.StatsReader.
func registerStats(mux *http.ServeMux, r readstore.Reader) {}
