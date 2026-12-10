package readapi

import (
	"net/http"
	"strings"

	"openmeteo-server/internal/readstore"
)

// registerRamus adds the GET /read/ramus/... routes of readstore.RamusReader.
func registerRamus(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/ramus/status", handle(func(w http.ResponseWriter, req *http.Request) error {
		st, err := r.RamusStatus(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, st)
	}))
	// ?at= (required)
	mux.HandleFunc("GET /read/ramus/positions", handle(func(w http.ResponseWriter, req *http.Request) error {
		at, err := mustTime(req.URL.Query(), "at")
		if err != nil {
			return err
		}
		rows, err := r.RamusPositions(req.Context(), at)
		if err != nil {
			return err
		}
		return writeJSON(w, rows)
	}))
	mux.HandleFunc("GET /read/ramus/assets/{id}", handle(func(w http.ResponseWriter, req *http.Request) error {
		a, err := r.RamusAsset(req.Context(), req.PathValue("id"))
		if err != nil {
			return err
		}
		return writeJSON(w, a) // nil → null
	}))
	// ?section=a,b (optional) &from= &to= (required) &limit= (default 5000)
	mux.HandleFunc("GET /read/ramus/assets/{id}/readings", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		from, err := mustTime(q, "from")
		if err != nil {
			return err
		}
		to, err := mustTime(q, "to")
		if err != nil {
			return err
		}
		limit, err := intParam(q, "limit", 5000)
		if err != nil {
			return err
		}
		sections := []string{}
		for _, s := range strings.Split(strings.Join(q["section"], ","), ",") {
			if s = strings.TrimSpace(s); s != "" {
				sections = append(sections, s)
			}
		}
		rows, err := r.RamusReadings(req.Context(), req.PathValue("id"), sections, from, to, limit)
		if err != nil {
			return err
		}
		return writeJSON(w, rows)
	}))
	// ?from= &to= (required)
	mux.HandleFunc("GET /read/ramus/assets/{id}/track", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		from, err := mustTime(q, "from")
		if err != nil {
			return err
		}
		to, err := mustTime(q, "to")
		if err != nil {
			return err
		}
		rows, err := r.RamusTrack(req.Context(), req.PathValue("id"), from, to)
		if err != nil {
			return err
		}
		return writeJSON(w, rows)
	}))
}
