package readapi

import (
	"net/http"
	"strconv"
	"strings"

	"openmeteo-server/internal/readstore"
)

// registerAlerts adds the routes of readstore.AlertReader (the alert service's reads):
//
//	GET /read/weather/peaks?location=1&location=2 (or location=1,2)&metric=&op=&threshold=&from=&to=
//	GET /read/assets/values?metric=&asset=
//	GET /read/assets/identities
//	GET /read/ramus/assets/{id}/fixes?since=   (no since: the latest fix only)
//	GET /read/voyages/events?since=
func registerAlerts(mux *http.ServeMux, r readstore.AlertReader) {
	mux.HandleFunc("GET /read/weather/peaks", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		ids := []int{}
		for _, s := range strings.Split(strings.Join(q["location"], ","), ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			id, err := strconv.Atoi(s)
			if err != nil {
				return BadParam("location must be an integer")
			}
			ids = append(ids, id)
		}
		from, err := mustTime(q, "from")
		if err != nil {
			return err
		}
		to, err := mustTime(q, "to")
		if err != nil {
			return err
		}
		threshold, err := floatParam(q, "threshold", 0)
		if err != nil {
			return err
		}
		pq := readstore.PeakQuery{LocationIDs: ids, Metric: q.Get("metric"), Op: q.Get("op"),
			Threshold: threshold, From: from, To: to}
		if err := readstore.CheckPeakQuery(pq); err != nil {
			return BadParam(err.Error())
		}
		peaks, err := r.WeatherPeaks(req.Context(), pq)
		if err != nil {
			return err
		}
		return writeJSON(w, peaks)
	}))
	mux.HandleFunc("GET /read/assets/values", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		metric := q.Get("metric")
		if metric == "" {
			return BadParam("metric is required")
		}
		var asset *string
		if a := q.Get("asset"); a != "" {
			asset = &a
		}
		list, err := r.AssetMetricValues(req.Context(), metric, asset)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/assets/identities", handle(func(w http.ResponseWriter, req *http.Request) error {
		list, err := r.AssetIdentities(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/ramus/assets/{id}/fixes", handle(func(w http.ResponseWriter, req *http.Request) error {
		since, err := timeParam(req.URL.Query(), "since")
		if err != nil {
			return err
		}
		list, err := r.GPSFixes(req.Context(), req.PathValue("id"), since)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
	mux.HandleFunc("GET /read/voyages/events", handle(func(w http.ResponseWriter, req *http.Request) error {
		since, err := mustTime(req.URL.Query(), "since")
		if err != nil {
			return err
		}
		list, err := r.VoyageEvents(req.Context(), since)
		if err != nil {
			return err
		}
		return writeJSON(w, list)
	}))
}
