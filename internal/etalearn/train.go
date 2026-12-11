package etalearn

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/voyage"
)

// VoyageTraining is one usable arrived voyage and its points, as training and the backtest
// (cmd/eta-eval) need them. SOG, SOG60 and TimeToGoMin are parallel to Points.
type VoyageTraining struct {
	VoyageID                  int64
	AssetID, Route, ToPortKey string
	Depart, Arrive            time.Time
	Points                    []TrainPoint
	SOG                       []*float64 // features.sog
	SOG60                     []*float64 // features.sog_60
	TimeToGoMin               []float64
}

// LoadTraining reads the points of every usable arrived voyage, by voyage and in time order. Route
// is features.route, else the port pair of the voyage's calls.
func LoadTraining(ctx context.Context, q voyage.Querier) ([]VoyageTraining, error) {
	rows, err := q.Query(ctx,
		`SELECT v.id, v.asset_id, v.depart_ts, COALESCE(v.arrive_ts, v.depart_ts), fc.port_key, tc.port_key,
		        p.ts, p.dist_to_go_nm::float8, p.time_to_go_min::float8,
		        (p.features->>'wave_m')::float8, (p.features->>'wind_head_kn')::float8,
		        (p.features->>'sog')::float8, (p.features->>'sog_60')::float8, p.features->>'route'
		 FROM collection.voyage_points p
		 JOIN collection.voyages v ON v.id = p.voyage_id
		 JOIN collection.port_calls fc ON fc.id = v.from_call_id
		 LEFT JOIN collection.port_calls tc ON tc.id = v.to_call_id
		 WHERE v.status = 'arrived' AND v.usable
		 ORDER BY v.id, p.ts`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []VoyageTraining
	for rows.Next() {
		var (
			id                    int64
			asset                 string
			depart, arrive, ts    time.Time
			fromKey, toKey, route *string
			dist, wave, head      *float64
			sog, sog60            *float64
			toGo                  float64
		)
		if err := rows.Scan(&id, &asset, &depart, &arrive, &fromKey, &toKey,
			&ts, &dist, &toGo, &wave, &head, &sog, &sog60, &route); err != nil {
			return nil, err
		}
		if len(out) == 0 || out[len(out)-1].VoyageID != id {
			v := VoyageTraining{VoyageID: id, AssetID: asset, Depart: depart, Arrive: arrive,
				ToPortKey: deref(toKey), Route: RouteKey(deref(fromKey), deref(toKey))}
			if route != nil && *route != "" {
				v.Route = *route
			}
			out = append(out, v)
		}
		v := &out[len(out)-1]
		v.Points = append(v.Points, TrainPoint{Time: ts, DistToGo: dist, WaveM: wave, WindHeadKn: head})
		v.SOG = append(v.SOG, sog)
		v.SOG60 = append(v.SOG60, sog60)
		v.TimeToGoMin = append(v.TimeToGoMin, toGo)
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// LoadWaitSamples is every known port's berthed calls: zone entry (else first stop) to berth.
func LoadWaitSamples(ctx context.Context, q voyage.Querier) ([]WaitSample, error) {
	rows, err := q.Query(ctx,
		`SELECT port_key, asset_id, extract(epoch FROM berthed_ts - COALESCE(entered_ts, arrived_ts))::float8 / 60
		 FROM collection.port_calls WHERE berthed_ts IS NOT NULL AND port_key IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (s WaitSample, err error) {
		return s, r.Scan(&s.PortKey, &s.AssetID, &s.Minutes)
	})
}

// Rebuild relearns eta_speeds and port_waits from scratch. Both tables are replaced in one
// transaction, so predictions never see a half-written table.
func Rebuild(ctx context.Context, db *pgxpool.Pool) (speeds, waits int, err error) {
	running.Lock()
	defer running.Unlock()
	return rebuild(ctx, db)
}

func rebuild(ctx context.Context, db *pgxpool.Pool) (speeds, waits int, err error) {
	vs, err := LoadTraining(ctx, db)
	if err != nil {
		return 0, 0, fmt.Errorf("training points: %w", err)
	}
	var ws []Window
	for _, v := range vs {
		ws = append(ws, Windows(v.VoyageID, v.AssetID, v.Route, v.Points)...)
	}
	speedRows := Aggregate(ws)
	samples, err := LoadWaitSamples(ctx, db)
	if err != nil {
		return 0, 0, fmt.Errorf("port waits: %w", err)
	}
	waitRows := AggregateWaits(samples)

	tx, err := db.Begin(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `DELETE FROM collection.eta_speeds`); err != nil {
		return 0, 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM collection.port_waits`); err != nil {
		return 0, 0, err
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"collection", "eta_speeds"},
		[]string{"route", "asset_id", "wave_bin", "head_bin", "median_kn", "p25_kn", "p75_kn", "samples", "voyages"},
		pgx.CopyFromSlice(len(speedRows), func(i int) ([]any, error) {
			r := speedRows[i]
			return []any{r.Route, r.AssetID, int16(r.WaveBin), int16(r.HeadBin),
				float32(r.MedianKn), float32(r.P25Kn), float32(r.P75Kn), int32(r.Samples), int32(r.Voyages)}, nil
		})); err != nil {
		return 0, 0, fmt.Errorf("eta_speeds: %w", err)
	}
	if _, err := tx.CopyFrom(ctx, pgx.Identifier{"collection", "port_waits"},
		[]string{"port_key", "asset_id", "median_min", "p75_min", "samples"},
		pgx.CopyFromSlice(len(waitRows), func(i int) ([]any, error) {
			r := waitRows[i]
			return []any{r.PortKey, r.AssetID, float32(r.MedianMin), float32(r.P75Min), int32(r.Samples)}, nil
		})); err != nil {
		return 0, 0, fmt.Errorf("port_waits: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, 0, err
	}
	return len(speedRows), len(waitRows), nil
}
