package readapi

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"openmeteo-server/internal/readstore"
)

// registerEta adds the GET /read/... routes of readstore.EtaReader:
//
//	GET /read/eta/fix?asset=&minMovingKn=     the latest fix, or null
//	GET /read/eta/ports?contains=&prefix=     matching ports (LIKE patterns)
//	GET /read/eta/learned?asset=&to=lat,lon   what the learned ETA needs
//	GET /read/eta/accuracy?route=&asset=&since=   the scored predictions' error per model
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
	mux.HandleFunc("GET /read/eta/learned", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		asset := q.Get("asset")
		if asset == "" {
			return BadParam("asset is required")
		}
		lat, lon, ok := latLonParam(q.Get("to"))
		if !ok {
			return BadParam("to must be lat,lon")
		}
		l, err := r.EtaLearned(req.Context(), asset, lat, lon)
		if err != nil {
			return err
		}
		return writeJSON(w, l)
	}))
	mux.HandleFunc("GET /read/eta/accuracy", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		since, err := timeParam(q, "since")
		if err != nil {
			return err
		}
		var from time.Time
		if since != nil {
			from = *since
		}
		list, err := r.EtaAccuracy(req.Context(), q.Get("route"), q.Get("asset"), from)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
}

// latLonParam parses "lat,lon" within ±90 / ±180.
func latLonParam(s string) (lat, lon float64, ok bool) {
	a, b, found := strings.Cut(s, ",")
	if !found {
		return 0, 0, false
	}
	lat, err1 := strconv.ParseFloat(a, 64)
	lon, err2 := strconv.ParseFloat(b, 64)
	if err1 != nil || err2 != nil || math.IsNaN(lat) || math.IsNaN(lon) || math.Abs(lat) > 90 || math.Abs(lon) > 180 {
		return 0, 0, false
	}
	return lat, lon, true
}
