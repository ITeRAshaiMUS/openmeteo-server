package readstore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/etalearn"
	"openmeteo-server/internal/voyage"
)

// EtaLearnedZoneKm: a destination within this distance of a port or anchorage centre is that zone.
const EtaLearnedZoneKm = 5

// etaSeaWindow is how far back the sea state looks from the last point.
const etaSeaWindow = 90 * time.Minute

// EtaZone is the port or anchorage a destination lies in (DistanceKm 0) or next to.
type EtaZone struct {
	Key        string  `json:"key"`
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	DistanceKm float64 `json:"distance_km"`
}

// EtaUnderway is the asset's voyage in progress. FromKey is "" when it left an unknown place.
type EtaUnderway struct {
	VoyageID int64     `json:"voyage_id"`
	FromKey  string    `json:"from_key"`
	FromName string    `json:"from_name"`
	Depart   time.Time `json:"depart"`
}

// EtaSpeed is one collection.eta_speeds row (etalearn.SpeedRow).
type EtaSpeed struct {
	Route    string  `json:"route"`
	AssetID  string  `json:"asset_id"`
	WaveBin  int     `json:"wave_bin"`
	HeadBin  int     `json:"head_bin"`
	MedianKn float64 `json:"median_kn"`
	P25Kn    float64 `json:"p25_kn"`
	P75Kn    float64 `json:"p75_kn"`
	Samples  int     `json:"samples"`
	Voyages  int     `json:"voyages"`
}

// EtaWait is one collection.port_waits row (etalearn.WaitRow).
type EtaWait struct {
	PortKey   string  `json:"port_key"`
	AssetID   string  `json:"asset_id"`
	MedianMin float64 `json:"median_min"`
	P75Min    float64 `json:"p75_min"`
	Samples   int     `json:"samples"`
}

// EtaLearned is what the learned ETA (etalearn.Predict) needs about an asset heading to a position.
// Speeds and Waits are never nil.
type EtaLearned struct {
	ToPort   *EtaZone     `json:"to_port"`  // nil: the destination is no known zone
	Underway *EtaUnderway `json:"underway"` // nil: in port
	// Route is etalearn.RouteKey of the voyage's origin and ToPort; "" when either is unknown.
	Route         string   `json:"route"`
	RouteLengthNm *float64 `json:"route_length_nm"`
	// DistToGoNm is along the stored reference route, from the voyage's points; nil without one.
	DistToGoNm *float64   `json:"dist_to_go_nm"`
	WaveM      *float64   `json:"wave_m"`
	WindHeadKn *float64   `json:"wind_head_kn"`
	Speeds     []EtaSpeed `json:"speeds"`
	Waits      []EtaWait  `json:"waits"`
}

// Tables is the learned speeds and waits as etalearn.Predict takes them.
func (l *EtaLearned) Tables() etalearn.Tables {
	t := etalearn.Tables{Speeds: make([]etalearn.SpeedRow, len(l.Speeds)), Waits: make([]etalearn.WaitRow, len(l.Waits))}
	for i, s := range l.Speeds {
		t.Speeds[i] = etalearn.SpeedRow{Route: s.Route, AssetID: s.AssetID, WaveBin: s.WaveBin, HeadBin: s.HeadBin,
			MedianKn: s.MedianKn, P25Kn: s.P25Kn, P75Kn: s.P75Kn, Samples: s.Samples, Voyages: s.Voyages}
	}
	for i, w := range l.Waits {
		t.Waits[i] = etalearn.WaitRow{PortKey: w.PortKey, AssetID: w.AssetID, MedianMin: w.MedianMin, P75Min: w.P75Min, Samples: w.Samples}
	}
	return t
}

// EtaAccuracy is how far one model's scored predictions were off, in minutes. Error = predicted -
// actual arrival, so a positive bias means the model expects the vessel later than it comes.
type EtaAccuracy struct {
	Model        string       `json:"model"`
	Count        int          `json:"count"`
	MAEMin       float64      `json:"mae_min"`
	MedianAbsMin float64      `json:"median_abs_min"`
	BiasMin      float64      `json:"bias_min"`
	ByHorizon    []EtaHorizon `json:"by_horizon"`
}

// EtaHorizon is the error of the predictions made a given time before arrival (actual - run).
type EtaHorizon struct {
	Horizon string   `json:"horizon"` // 0-6h | 6-24h | >24h
	Count   int      `json:"count"`
	MAEMin  *float64 `json:"mae_min"` // nil without predictions
}

// EtaHorizons are the horizon buckets of EtaAccuracy.ByHorizon, in order.
var EtaHorizons = []string{"0-6h", "6-24h", ">24h"}

func (s *Store) EtaLearned(ctx context.Context, assetID string, toLat, toLon float64) (*EtaLearned, error) {
	out := &EtaLearned{Speeds: []EtaSpeed{}, Waits: []EtaWait{}}
	z, err := voyage.FindZone(ctx, s.DB, toLat, toLon, EtaLearnedZoneKm)
	if err != nil {
		return nil, err
	}
	toKey := ""
	if z != nil {
		out.ToPort = &EtaZone{Key: z.Key, Name: z.Name, Kind: z.Kind, DistanceKm: z.DistanceKm}
		toKey = z.Key
	}
	u, err := etalearn.LoadUnderway(ctx, s.DB, assetID)
	if err != nil {
		return nil, err
	}
	fromKey := ""
	now := time.Now()
	from := now.Add(-6 * time.Hour) // in port: just the latest points, for the sea state
	if u != nil {
		out.Underway = &EtaUnderway{VoyageID: u.VoyageID, FromKey: u.FromKey, FromName: u.FromName, Depart: u.Depart}
		fromKey, from = u.FromKey, u.Depart
	}
	out.Route = etalearn.RouteKey(fromKey, toKey)

	pts, err := voyage.LoadPoints(ctx, s.DB, assetID, from, now)
	if err != nil {
		return nil, err
	}
	if out.Route != "" {
		if out.RouteLengthNm, err = voyage.RouteLengthNm(ctx, s.DB, fromKey, toKey); err != nil {
			return nil, err
		}
		if u != nil {
			if out.DistToGoNm, err = voyage.DistToGo(ctx, s.DB, fromKey, toKey, pts); err != nil {
				return nil, err
			}
		}
	}
	if len(pts) > 0 {
		cut := pts[len(pts)-1].Time.Add(-etaSeaWindow)
		i := len(pts) - 1
		for i > 0 && !pts[i-1].Time.Before(cut) {
			i--
		}
		sea, err := voyage.SeaStateAt(ctx, s.DB, assetID, pts[i:])
		if err != nil {
			return nil, err
		}
		out.WaveM, out.WindHeadKn = sea.WaveM, sea.WindHeadKn
	}

	t, err := etalearn.LoadTables(ctx, s.DB, out.Route, assetID, toKey)
	if err != nil {
		return nil, err
	}
	for _, r := range t.Speeds {
		out.Speeds = append(out.Speeds, EtaSpeed{r.Route, r.AssetID, r.WaveBin, r.HeadBin, r.MedianKn, r.P25Kn, r.P75Kn, r.Samples, r.Voyages})
	}
	for _, w := range t.Waits {
		out.Waits = append(out.Waits, EtaWait{w.PortKey, w.AssetID, w.MedianMin, w.P75Min, w.Samples})
	}
	return out, nil
}

// EtaAccuracy scores the predictions whose voyage has arrived. route ("<from key>><to key>") and
// assetID filter when not empty; only predictions made at or after since count (zero: all).
func (s *Store) EtaAccuracy(ctx context.Context, route, assetID string, since time.Time) ([]EtaAccuracy, error) {
	rows, err := s.DB.Query(ctx,
		`WITH p AS (
		   SELECT p.model, extract(epoch FROM p.eta_ts - p.actual_ts) / 60 AS err,
		          extract(epoch FROM p.actual_ts - p.run_ts) / 3600 AS h
		   FROM collection.eta_predictions p
		   JOIN collection.voyages v ON v.id = p.voyage_id
		   JOIN collection.port_calls f ON f.id = v.from_call_id
		   LEFT JOIN collection.port_calls t ON t.id = v.to_call_id
		   WHERE p.actual_ts IS NOT NULL AND p.run_ts >= $3
		     AND ($1 = '' OR f.port_key || '>' || t.port_key = $1) AND ($2 = '' OR p.asset_id = $2))
		 SELECT model, count(*)::int,
		        round(avg(abs(err))::numeric, 1)::float8,
		        round((percentile_cont(0.5) WITHIN GROUP (ORDER BY abs(err)))::numeric, 1)::float8,
		        round(avg(err)::numeric, 1)::float8,
		        (count(*) FILTER (WHERE h < 6))::int, round((avg(abs(err)) FILTER (WHERE h < 6))::numeric, 1)::float8,
		        (count(*) FILTER (WHERE h >= 6 AND h < 24))::int, round((avg(abs(err)) FILTER (WHERE h >= 6 AND h < 24))::numeric, 1)::float8,
		        (count(*) FILTER (WHERE h >= 24))::int, round((avg(abs(err)) FILTER (WHERE h >= 24))::numeric, 1)::float8
		 FROM p GROUP BY model ORDER BY model`,
		route, assetID, since)
	if err != nil {
		return nil, err
	}
	return collectList(rows, func(row pgx.CollectableRow) (EtaAccuracy, error) {
		var a EtaAccuracy
		b := make([]EtaHorizon, len(EtaHorizons))
		for i, h := range EtaHorizons {
			b[i].Horizon = h
		}
		err := row.Scan(&a.Model, &a.Count, &a.MAEMin, &a.MedianAbsMin, &a.BiasMin,
			&b[0].Count, &b[0].MAEMin, &b[1].Count, &b[1].MAEMin, &b[2].Count, &b[2].MAEMin)
		a.ByHorizon = b
		return a, err
	})
}
