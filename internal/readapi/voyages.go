package readapi

import (
	"net/http"
	"strconv"

	"openmeteo-server/internal/readstore"
)

// registerVoyages adds the GET /read/... routes of readstore.VoyageReader:
//
//	GET /read/voyages?asset=&from=&to=&status=&limit=
//	GET /read/voyages/stops                              unknown stops
//	GET /read/voyages/{id}                               the voyage, or null
//	GET /read/voyages/{id}/points
func registerVoyages(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/voyages", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		f := readstore.VoyageFilter{AssetID: q.Get("asset"), Status: q.Get("status")}
		var err error
		if f.From, err = timeParam(q, "from"); err != nil {
			return err
		}
		if f.To, err = timeParam(q, "to"); err != nil {
			return err
		}
		if f.Limit, err = intParam(q, "limit", 0); err != nil {
			return err
		}
		list, err := r.Voyages(req.Context(), f)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/voyages/stops", handle(func(w http.ResponseWriter, req *http.Request) error {
		list, err := r.UnknownStops(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/voyages/{id}", handle(func(w http.ResponseWriter, req *http.Request) error {
		id, err := voyageID(req)
		if err != nil {
			return err
		}
		v, err := r.Voyage(req.Context(), id)
		if err != nil {
			return err
		}
		return writeJSON(w, v)
	}))
	mux.HandleFunc("GET /read/voyages/{id}/points", handle(func(w http.ResponseWriter, req *http.Request) error {
		id, err := voyageID(req)
		if err != nil {
			return err
		}
		list, err := r.VoyagePoints(req.Context(), id)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
}

func voyageID(req *http.Request) (int64, error) {
	id, err := strconv.ParseInt(req.PathValue("id"), 10, 64)
	if err != nil {
		return 0, BadParam("id must be an integer")
	}
	return id, nil
}
