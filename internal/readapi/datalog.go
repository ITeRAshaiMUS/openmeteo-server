package readapi

import (
	"net/http"

	"openmeteo-server/internal/datalog"
	"openmeteo-server/internal/readstore"
)

// registerDatalog adds the GET /read/... routes of readstore.DatalogReader.
//
//	GET /read/datalog/{source}/rows?entity=id&entity=...&from=&to=&limit=&offset=
//	GET /read/datalog/assets/entities
//	GET /read/datalog/weather/last-times
func registerDatalog(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/datalog/{source}/rows", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		from, err := mustTime(q, "from")
		if err != nil {
			return err
		}
		to, err := mustTime(q, "to")
		if err != nil {
			return err
		}
		// The backend clamps limit/offset (the CSV export asks for up to 200 000 rows).
		limit, err := intParam(q, "limit", 200)
		if err != nil {
			return err
		}
		offset, err := intParam(q, "offset", 0)
		if err != nil {
			return err
		}
		source := req.PathValue("source")
		if source != datalog.SourceWeather && source != datalog.SourceAssets {
			return BadParam("unknown data source: " + source)
		}
		page, err := r.DatalogRows(req.Context(), source,
			datalog.RowQuery{EntityIDs: q["entity"], From: from, To: to, Limit: limit, Offset: offset})
		if err != nil {
			return err
		}
		return writeJSON(w, page)
	}))
	mux.HandleFunc("GET /read/datalog/assets/entities", handle(func(w http.ResponseWriter, req *http.Request) error {
		list, err := r.DatalogAssetEntities(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/datalog/weather/last-times", handle(func(w http.ResponseWriter, req *http.Request) error {
		last, err := r.DatalogWeatherLastTimes(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, last)
	}))
}
