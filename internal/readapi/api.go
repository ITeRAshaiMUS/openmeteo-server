// Package readapi is the collector's Read API: GET /read/... answers the reads of collection data
// (internal/readstore) as JSON, for the backend (MODE=backend, via svcclient). Internal network
// only; the collector wraps it in the INTERNAL_TOKEN check and gzip.
//
// Conventions shared by every route:
//   - Times in the query are RFC 3339 (svcclient sends RFC3339Nano); the caller works out
//     defaults such as "now" and sends them explicitly.
//   - A missing row is 200 with null, not 404: the backend owns the public error text.
//   - A failed query is 500 {"error": message}; a malformed parameter is 400 {"error": message}.
package readapi

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"openmeteo-server/internal/readstore"
)

// New returns the Read API handler; its routes start with /read/. When r also implements
// readstore.AlertReader (readstore.Store does), the alert service's routes are served too.
func New(r readstore.Reader) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /read/assets", handle(func(w http.ResponseWriter, req *http.Request) error {
		rows, err := r.Assets(req.Context())
		if err != nil {
			return err
		}
		return writeJSON(w, rows)
	}))
	registerWeather(mux, r)
	registerRamus(mux, r)
	registerPorts(mux, r)
	registerStats(mux, r)
	registerDatalog(mux, r)
	registerEta(mux, r)
	registerVoyages(mux, r)
	if ar, ok := r.(readstore.AlertReader); ok {
		registerAlerts(mux, ar)
	}
	return mux
}

// badParam is a 400 answer.
type badParam struct{ msg string }

func (e *badParam) Error() string { return e.msg }

// BadParam returns an error answered as 400 {"error": msg}.
func BadParam(msg string) error { return &badParam{msg} }

func handle(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			status := http.StatusInternalServerError
			var bp *badParam
			if errors.As(err, &bp) {
				status = http.StatusBadRequest
			} else {
				log.Printf("read %s: %v", r.URL.Path, err)
			}
			writeStatus(w, status, map[string]string{"error": err.Error()})
		}
	}
}

func writeJSON(w http.ResponseWriter, v any) error {
	writeStatus(w, http.StatusOK, v)
	return nil
}

func writeStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.Encode(v)
}

// timeParam reads an optional RFC 3339 time: nil when absent or empty.
func timeParam(q url.Values, key string) (*time.Time, error) {
	s := q.Get(key)
	if s == "" {
		return nil, nil
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return nil, BadParam(key + " must be an RFC 3339 time")
	}
	return &t, nil
}

// mustTime reads a required RFC 3339 time.
func mustTime(q url.Values, key string) (time.Time, error) {
	t, err := timeParam(q, key)
	if err != nil {
		return time.Time{}, err
	}
	if t == nil {
		return time.Time{}, BadParam(key + " is required")
	}
	return *t, nil
}

// intParam reads an optional integer, def when absent.
func intParam(q url.Values, key string, def int) (int, error) {
	s := q.Get(key)
	if s == "" {
		return def, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, BadParam(key + " must be an integer")
	}
	return n, nil
}

// floatParam reads an optional number, def when absent.
func floatParam(q url.Values, key string, def float64) (float64, error) {
	s := q.Get(key)
	if s == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, BadParam(key + " must be a number")
	}
	return f, nil
}

var (
	_ = timeParam
	_ = mustTime
	_ = intParam
	_ = floatParam
)
