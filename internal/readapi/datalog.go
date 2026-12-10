package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerDatalog adds the GET /read/... routes of readstore.DatalogReader.
func registerDatalog(mux *http.ServeMux, r readstore.Reader) {}
