package readapi

import (
	"net/http"

	"openmeteo-server/internal/readstore"
)

// registerStats adds the GET /read/... routes of readstore.StatsReader:
//
//	GET /read/stats/field   [{type, points, with_data, oldest, newest}]
//	GET /read/stats/tides   {looked_up_points, no_sea_points, stored_series, oldest, newest}
func registerStats(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/stats/field", handle(func(w http.ResponseWriter, req *http.Request) error {
		list, err := r.FieldStats(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/stats/tides", handle(func(w http.ResponseWriter, req *http.Request) error {
		s, err := r.TideStats(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, s)
	}))
}
