package handlers

// Voyages (internal/voyage): the vessels' trips from port to port.
//
//	GET  /voyages?asset=&from=&to=&status=&limit=   newest departure first
//	GET  /voyages/{id}
//	GET  /voyages/{id}/points                       the labelled points of an arrived voyage
//	GET  /voyages/stops                             long stops outside every known port
//	POST /voyages/stops/{id}/confirm                body {name, radiusKm?}: that stop is a port
//
// from/to filter the departure time and are RFC 3339 or YYYY-MM-DD (UTC; as "to", the whole day).

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/voyage"

	"github.com/jackc/pgx/v5/pgxpool"
)

type voyageAPI struct {
	db *pgxpool.Pool
	// confirm is voyage.ConfirmStop (replaceable in tests).
	confirm func(ctx context.Context, db *pgxpool.Pool, callID int64, name string, radiusKm float64) (int64, error)
}

func newVoyageAPI(db *pgxpool.Pool) *voyageAPI {
	return &voyageAPI{db: db, confirm: voyage.ConfirmStop}
}

// RegisterVoyages registers the /voyages and /voyage-plans (voyageplans.go) routes on mux.
// Confirming a stop rebuilds voyages, so with MODE=backend it runs on the collector, as do the
// voyage plans.
func RegisterVoyages(mux *http.ServeMux, db *pgxpool.Pool) {
	newVoyageAPI(db).register(mux)
	newVoyagePlanAPI(db).register(mux)
}

func (a *voyageAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /voyages", handle(a.list))
	mux.HandleFunc("GET /voyages/stops", handle(a.stops))
	mux.HandleFunc("GET /voyages/{id}", handle(a.get))
	mux.HandleFunc("GET /voyages/{id}/points", handle(a.points))
	mux.HandleFunc("POST /voyages/stops/{id}/confirm", proxiedToCollector(a.confirmStop))
}

// voyageTime reads an optional time; a plain date as endOfDay means the end of that day.
func voyageTime(r *http.Request, key string, endOfDay bool) (*time.Time, error) {
	s := r.URL.Query().Get(key)
	if s == "" {
		return nil, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return &t, nil
	}
	t, err := time.Parse(time.DateOnly, s)
	if err != nil {
		return nil, badRequest("%s must be an RFC 3339 time or YYYY-MM-DD", key)
	}
	if endOfDay {
		t = t.AddDate(0, 0, 1)
	}
	return &t, nil
}

func voyagePathID(r *http.Request) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return 0, badRequest("id must be an integer")
	}
	return id, nil
}

func (a *voyageAPI) list(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	f := readstore.VoyageFilter{AssetID: q.Get("asset"), Status: q.Get("status"), Limit: readstore.VoyageDefaultLimit}
	switch f.Status {
	case "", voyage.StatusUnderway, voyage.StatusArrived, voyage.StatusAbandoned:
	default:
		return badRequest("status must be underway, arrived or abandoned")
	}
	var err error
	if f.From, err = voyageTime(r, "from", false); err != nil {
		return err
	}
	if f.To, err = voyageTime(r, "to", true); err != nil {
		return err
	}
	if s := q.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 {
			return badRequest("limit must be a positive integer")
		}
		f.Limit = min(n, readstore.VoyageMaxLimit)
	}
	list, err := readerFor(a.db).Voyages(r.Context(), f)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (a *voyageAPI) stops(w http.ResponseWriter, r *http.Request) error {
	list, err := readerFor(a.db).UnknownStops(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

// find is the voyage of the request path, or a 404.
func (a *voyageAPI) find(r *http.Request) (*readstore.Voyage, error) {
	id, err := voyagePathID(r)
	if err != nil {
		return nil, err
	}
	v, err := readerFor(a.db).Voyage(r.Context(), id)
	if err != nil {
		return nil, err
	}
	if v == nil {
		return nil, notFound("Voyage not found")
	}
	return v, nil
}

func (a *voyageAPI) get(w http.ResponseWriter, r *http.Request) error {
	v, err := a.find(r)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (a *voyageAPI) points(w http.ResponseWriter, r *http.Request) error {
	v, err := a.find(r)
	if err != nil {
		return err
	}
	list, err := readerFor(a.db).VoyagePoints(r.Context(), v.ID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (a *voyageAPI) confirmStop(w http.ResponseWriter, r *http.Request) error {
	id, err := voyagePathID(r)
	if err != nil {
		return err
	}
	var body struct {
		Name     string   `json:"name"`
		RadiusKm *float64 `json:"radiusKm"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return badRequest("Invalid JSON body: %v", err)
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || utf8.RuneCountInString(name) > 100 {
		return badRequest("name is required (at most 100 characters)")
	}
	radius := 1.0
	if body.RadiusKm != nil {
		radius = *body.RadiusKm
	}
	if radius < 0.2 || radius > 10 {
		return badRequest("radiusKm must be between 0.2 and 10")
	}
	// The rebuild may take a while: finish it even if the client gives up.
	portID, err := a.confirm(context.WithoutCancel(r.Context()), a.db, id, name, radius)
	if errors.Is(err, voyage.ErrNotUnknownStop) {
		return notFound("No unknown stop with this id")
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]int64{"extraPortId": portID})
	return nil
}
