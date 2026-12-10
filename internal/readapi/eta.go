package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerEta adds the GET /read/... routes of readstore.EtaReader.
func registerEta(mux *http.ServeMux, r readstore.Reader) {}
