package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerEta adds the GET /read/... routes of readstore.EtaReader:
//
//	GET /read/eta/fix?asset=&minMovingKn=     the latest fix, or null
//	GET /read/eta/ports?contains=&prefix=     matching ports (LIKE patterns)
func registerEta(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/eta/fix", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		asset := q.Get("asset")
		if asset == "" {
			return BadParam("asset is required")
		}
		minKn, err := floatParam(q, "minMovingKn", 0)
		if err != nil {
			return err
		}
		fix, err := r.EtaFix(req.Context(), asset, minKn)
		if err != nil {
			return err
		}
		return writeJSON(w, fix)
	}))
	mux.HandleFunc("GET /read/eta/ports", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		list, err := r.EtaPorts(req.Context(), q.Get("contains"), q.Get("prefix"))
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
}
