package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerRamus adds the GET /read/... routes of readstore.RamusReader.
func registerRamus(mux *http.ServeMux, r readstore.Reader) {}
