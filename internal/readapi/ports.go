package readapi

import (
	"net/http"
	"strconv"

	"openmeteo-server/internal/readstore"
)

// registerPorts adds the GET /read/... routes of readstore.PortReader:
//
//	GET /read/ports        {ports: [...], lastImport: row | null}
//	GET /read/ports/{id}   the ports row, or null
func registerPorts(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/ports", handle(func(w http.ResponseWriter, req *http.Request) error {
		list, err := r.Ports(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/ports/{id}", handle(func(w http.ResponseWriter, req *http.Request) error {
		id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
		if err != nil {
			return BadParam("id must be an integer")
		}
		row, err := r.Port(req.Context(), id)
		if err != nil {
			return err
		}
		return writeJSON(w, row)
	}))
}
