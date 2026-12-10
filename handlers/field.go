package handlers

// Wind / wave / sea-level tiles and tide routes (the /field/*, /tides* and /locations/{id}/tides
// routes of server/src/routes.ts).

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"openmeteo-server/internal/field"
	"openmeteo-server/internal/tides"

	"github.com/jackc/pgx/v5/pgxpool"
)

type fieldRoutes struct {
	db  *pgxpool.Pool
	loc *locRoutes
}

// RegisterField registers GET /field/{type}/{step}/{tx}/{ty}, POST /field/collect, GET /field/stats,
// GET /tides, GET /tides/stats and GET /locations/{id}/tides on mux. When the Jobs in use proxy to
// the collector (MODE=backend), the tile and tide reads are served by the collector.
func RegisterField(mux *http.ServeMux, db *pgxpool.Pool) {
	f := &fieldRoutes{db: db, loc: &locRoutes{db: db}}
	mux.HandleFunc("GET /field/{type}/{step}/{tx}/{ty}", proxiedToCollector(f.tile))
	mux.HandleFunc("POST /field/collect", handle(f.collect))
	mux.HandleFunc("GET /field/stats", handle(f.stats))
	mux.HandleFunc("GET /tides", proxiedToCollector(f.tides))
	mux.HandleFunc("GET /tides/stats", handle(f.tideStats))
	mux.HandleFunc("GET /locations/{id}/tides", proxiedToCollector(f.locationTides))
}

// fieldUpstream: non-HTTP errors answer 500 {"error": err.message}, like the TS error handler.
func fieldUpstream(err error) error {
	var he *HTTPError
	if err == nil || errors.As(err, &he) {
		return err
	}
	log.Printf("field: %v", err)
	return &HTTPError{Status: http.StatusInternalServerError, Message: err.Error()}
}

// One tile of the stored wind or wave field (animated layers).
func (f *fieldRoutes) tile(w http.ResponseWriter, r *http.Request) error {
	typ := r.PathValue("type")
	if !field.IsFieldType(typ) {
		return badRequest("type must be one of %s", strings.Join(field.FieldTypes, ", "))
	}
	tile, err := field.GetTile(r.Context(), f.db, typ,
		locJSNumber(r.PathValue("step")), locJSNumber(r.PathValue("tx")), locJSNumber(r.PathValue("ty")))
	if err != nil {
		var re *field.RangeError
		if errors.As(err, &re) {
			return badRequest("%s", re.Msg)
		}
		return fieldUpstream(err)
	}
	w.Header().Set("Cache-Control", "private, max-age=600") // let the browser reuse tiles for 10 min
	writeJSON(w, http.StatusOK, tile)
	return nil
}

// Collect the wind/wave grid now (normally runs on a schedule).
func (f *fieldRoutes) collect(w http.ResponseWriter, r *http.Request) error {
	res, err := jobs().FieldCollect(r.Context(), f.db)
	if err != nil {
		return fieldUpstream(err)
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// GET /field/stats: coverage of each stored grid.
func (f *fieldRoutes) stats(w http.ResponseWriter, r *http.Request) error {
	list, err := readerFor(f.db).FieldStats(r.Context())
	if err != nil {
		return err // a DB error answers 500 like fieldUpstream; Read API errors keep their status
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

// Tide prediction (sea level height, 15-min) for any point; uses the nearest sea cell if on land.
func (f *fieldRoutes) tides(w http.ResponseWriter, r *http.Request) error {
	lat := locQueryNumber(r, "lat")
	lon := locQueryNumber(r, "lon")
	if err := locCheckLatLon(lat, lon, "Invalid lat", "Invalid lon"); err != nil {
		return err
	}
	res, err := tides.GetTides(r.Context(), f.db, lat, lon)
	if err != nil {
		return fieldUpstream(err)
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}

// GET /tides/stats: coverage of the tide cache.
func (f *fieldRoutes) tideStats(w http.ResponseWriter, r *http.Request) error {
	s, err := readerFor(f.db).TideStats(r.Context())
	if err != nil {
		return err // a DB error answers 500 like fieldUpstream; Read API errors keep their status
	}
	writeJSON(w, http.StatusOK, s)
	return nil
}

func (f *fieldRoutes) locationTides(w http.ResponseWriter, r *http.Request) error {
	loc, err := f.loc.getLocation(r.Context(), r.PathValue("id"))
	if err != nil {
		return fieldUpstream(err)
	}
	res, err := tides.GetTides(r.Context(), f.db, loc.Latitude, loc.Longitude)
	if err != nil {
		return fieldUpstream(err)
	}
	writeJSON(w, http.StatusOK, res)
	return nil
}
