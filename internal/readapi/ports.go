package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerPorts adds the GET /read/... routes of readstore.PortsReader.
func registerPorts(mux *http.ServeMux, r readstore.Reader) {}
