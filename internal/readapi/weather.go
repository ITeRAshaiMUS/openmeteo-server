package readapi

import (
	"net/http"
	"net/url"
	"strconv"

	"openmeteo-server/internal/readstore"
)

// registerWeather adds the GET /read/... routes of readstore.WeatherReader.
func registerWeather(mux *http.ServeMux, r readstore.Reader) {
	mux.HandleFunc("GET /read/weather/summary", handle(func(w http.ResponseWriter, req *http.Request) error {
		out, err := r.WeatherSummary(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
	mux.HandleFunc("GET /read/collection-runs", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		id, err := weatherLocParam(q)
		if err != nil {
			return err
		}
		limit, err := intParam(q, "limit", 20)
		if err != nil {
			return err
		}
		out, err := r.CollectionRuns(req.Context(), id, limit)
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
	mux.HandleFunc("GET /read/weather/readings", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		id, err := weatherLocParam(q)
		if err != nil {
			return err
		}
		from, err := timeParam(q, "from")
		if err != nil {
			return err
		}
		to, err := timeParam(q, "to")
		if err != nil {
			return err
		}
		out, err := r.WeatherReadings(req.Context(), id, from, to)
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
	mux.HandleFunc("GET /read/weather/daily", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		id, err := weatherLocParam(q)
		if err != nil {
			return err
		}
		days, err := intParam(q, "days", 14)
		if err != nil {
			return err
		}
		// tz is passed as is: the query reports an unknown zone (500 with Postgres' message).
		out, err := r.WeatherDaily(req.Context(), id, q.Get("tz"), days)
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
	mux.HandleFunc("GET /read/weather/nearest", handle(func(w http.ResponseWriter, req *http.Request) error {
		id, err := weatherLocParam(req.URL.Query())
		if err != nil {
			return err
		}
		row, err := r.WeatherNearest(req.Context(), id)
		if err != nil {
			return err
		}
		return writeJSON(w, row) // nil → null
	}))
	mux.HandleFunc("GET /read/weather/at", handle(func(w http.ResponseWriter, req *http.Request) error {
		at, err := mustTime(req.URL.Query(), "at")
		if err != nil {
			return err
		}
		out, err := r.WeatherAt(req.Context(), at)
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
	mux.HandleFunc("GET /read/weather/days", handle(func(w http.ResponseWriter, req *http.Request) error {
		q := req.URL.Query()
		from, to := q.Get("from"), q.Get("to")
		if from == "" || to == "" {
			return BadParam("from and to are required")
		}
		// tz is passed as is (empty included): the query reports an unknown zone.
		out, err := r.WeatherDays(req.Context(), from, to, q.Get("tz"))
		if err != nil {
			return err
		}
		return writeJSON(w, out)
	}))
}

// weatherLocParam reads the required integer location id.
func weatherLocParam(q url.Values) (int, error) {
	s := q.Get("location")
	if s == "" {
		return 0, BadParam("location is required")
	}
	id, err := strconv.Atoi(s)
	if err != nil {
		return 0, BadParam("location must be an integer")
	}
	return id, nil
}
