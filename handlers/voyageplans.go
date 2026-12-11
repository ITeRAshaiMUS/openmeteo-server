package handlers

// Voyage plans: where a vessel is going, typed in Mentari (collection.voyage_plans).
//
//	GET    /voyage-plans?asset=&open=1   newest first; open=1: only plans not closed
//	POST   /voyage-plans                 body {assetId, to:{lat,lon}, toName?, toPortKey?, plannedDepart?, draftM?}
//	DELETE /voyage-plans/{id}            close the plan (closed_at = now)
//
// An asset has at most one open plan: a new one closes the previous one. Without toPortKey the
// destination is matched to a port or anchorage within 5 km. With MODE=backend every route is
// served by the collector, which owns the table (the backend's one write, through the collector).

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/voyage"

	"github.com/jackc/pgx/v5/pgxpool"
)

type voyagePlanAPI struct {
	list   func(ctx context.Context, assetID string, openOnly bool) ([]readstore.VoyagePlan, error)
	create func(ctx context.Context, p readstore.NewVoyagePlan) (*readstore.VoyagePlan, error)
	// close returns nil when there is no such plan.
	close func(ctx context.Context, id int64) (*readstore.VoyagePlan, error)
	// zone is voyage.FindZone (replaceable in tests).
	zone func(ctx context.Context, lat, lon, maxKm float64) (*voyage.ZoneMatch, error)
}

func newVoyagePlanAPI(db *pgxpool.Pool) *voyagePlanAPI {
	return &voyagePlanAPI{
		list: func(ctx context.Context, assetID string, openOnly bool) ([]readstore.VoyagePlan, error) {
			return readstore.VoyagePlans(ctx, db, assetID, openOnly)
		},
		create: func(ctx context.Context, p readstore.NewVoyagePlan) (*readstore.VoyagePlan, error) {
			return readstore.CreateVoyagePlan(ctx, db, p)
		},
		close: func(ctx context.Context, id int64) (*readstore.VoyagePlan, error) {
			return readstore.CloseVoyagePlan(ctx, db, id)
		},
		zone: func(ctx context.Context, lat, lon, maxKm float64) (*voyage.ZoneMatch, error) {
			return voyage.FindZone(ctx, db, lat, lon, maxKm)
		},
	}
}

func (a *voyagePlanAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /voyage-plans", proxiedToCollector(a.get))
	mux.HandleFunc("POST /voyage-plans", proxiedToCollector(a.post))
	mux.HandleFunc("DELETE /voyage-plans/{id}", proxiedToCollector(a.remove))
}

func (a *voyagePlanAPI) get(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	open := false
	switch q.Get("open") {
	case "", "0", "false":
	case "1", "true":
		open = true
	default:
		return badRequest("open must be 1 or 0")
	}
	list, err := a.list(r.Context(), strings.TrimSpace(q.Get("asset")), open)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (a *voyagePlanAPI) post(w http.ResponseWriter, r *http.Request) error {
	var body struct {
		AssetID string `json:"assetId"`
		To      *struct {
			Lat *float64 `json:"lat"`
			Lon *float64 `json:"lon"`
		} `json:"to"`
		ToName        *string  `json:"toName"`
		ToPortKey     *string  `json:"toPortKey"`
		PlannedDepart *string  `json:"plannedDepart"`
		DraftM        *float64 `json:"draftM"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return badRequest("Invalid JSON body: %v", err)
	}
	p := readstore.NewVoyagePlan{AssetID: strings.TrimSpace(body.AssetID)}
	if p.AssetID == "" {
		return badRequest("assetId is required")
	}
	if body.To == nil || body.To.Lat == nil || body.To.Lon == nil ||
		math.Abs(*body.To.Lat) > 90 || math.Abs(*body.To.Lon) > 180 {
		return badRequest("to must be {lat, lon}")
	}
	p.ToLat, p.ToLon = *body.To.Lat, *body.To.Lon
	if body.ToName != nil {
		name := strings.TrimSpace(*body.ToName)
		if utf8.RuneCountInString(name) > 100 {
			return badRequest("toName must be at most 100 characters")
		}
		if name != "" {
			p.ToName = &name
		}
	}
	if body.ToPortKey != nil {
		if key := strings.TrimSpace(*body.ToPortKey); key != "" {
			if len(key) > 100 {
				return badRequest("toPortKey must be at most 100 characters")
			}
			p.ToPortKey = &key
		}
	}
	if body.PlannedDepart != nil && *body.PlannedDepart != "" {
		t, err := time.Parse(time.RFC3339, *body.PlannedDepart)
		if err != nil {
			return badRequest("plannedDepart must be an RFC 3339 time")
		}
		p.PlannedDepart = &t
	}
	if body.DraftM != nil {
		if !(*body.DraftM > 0 && *body.DraftM <= 30) {
			return badRequest("draftM must be between 0 and 30")
		}
		p.DraftM = body.DraftM
	}
	if p.ToPortKey == nil {
		z, err := a.zone(r.Context(), p.ToLat, p.ToLon, readstore.EtaLearnedZoneKm)
		if err != nil {
			return err
		}
		if z != nil {
			p.ToPortKey = &z.Key
			if p.ToName == nil {
				p.ToName = &z.Name
			}
		}
	}
	plan, err := a.create(r.Context(), p)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, plan)
	return nil
}

func (a *voyagePlanAPI) remove(w http.ResponseWriter, r *http.Request) error {
	id, err := voyagePathID(r)
	if err != nil {
		return err
	}
	plan, err := a.close(r.Context(), id)
	if err != nil {
		return err
	}
	if plan == nil {
		return notFound("Voyage plan not found")
	}
	writeJSON(w, http.StatusOK, plan)
	return nil
}
