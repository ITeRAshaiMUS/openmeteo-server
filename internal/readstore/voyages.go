package readstore

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// VoyageDefaultLimit and VoyageMaxLimit bound the voyage list.
const (
	VoyageDefaultLimit = 200
	VoyageMaxLimit     = 1000
)

// VoyageFilter selects voyages; zero fields do not filter.
type VoyageFilter struct {
	AssetID  string
	From, To *time.Time // From <= depart_ts < To
	Status   string     // underway | arrived | abandoned
	Limit    int        // 0 = VoyageDefaultLimit; at most VoyageMaxLimit
}

// VoyageCall is the port call at one end of a voyage. PortKey and PortName are nil at an unknown
// place.
type VoyageCall struct {
	CallID   int64   `json:"call_id"`
	Kind     string  `json:"kind"` // port | anchorage | unknown
	PortKey  *string `json:"port_key"`
	PortName *string `json:"port_name"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
}

// Voyage is one leg of an asset. Times are ISO strings.
type Voyage struct {
	ID             int64       `json:"id"`
	AssetID        string      `json:"asset_id"`
	AssetName      string      `json:"asset_name"` // the id when it has no name
	From           VoyageCall  `json:"from"`
	To             *VoyageCall `json:"to"` // nil until arrived
	DepartTs       string      `json:"depart_ts"`
	ArriveTs       *string     `json:"arrive_ts"`
	DistanceNm     *float64    `json:"distance_nm"`
	DurationMin    *float64    `json:"duration_min"` // arrived only
	Status         string      `json:"status"`
	MaxGapMin      float64     `json:"max_gap_min"`
	Usable         bool        `json:"usable"`
	UnusableReason *string     `json:"unusable_reason"`
	// QueueMin is the wait from anchoring to berthing at the destination, nil unless it did both.
	QueueMin *float64 `json:"queue_min"`
}

// VoyagePoint is one labelled point of an arrived voyage.
type VoyagePoint struct {
	Ts          string          `json:"ts"`
	DistToGoNm  *float64        `json:"dist_to_go_nm"`
	TimeToGoMin float64         `json:"time_to_go_min"`
	Features    json.RawMessage `json:"features"`
}

// UnknownStop is a long stop outside every known zone, waiting to be confirmed as a port.
type UnknownStop struct {
	CallID     int64   `json:"call_id"`
	AssetID    string  `json:"asset_id"`
	AssetName  string  `json:"asset_name"`
	Lat        float64 `json:"lat"`
	Lon        float64 `json:"lon"`
	ArrivedTs  string  `json:"arrived_ts"`
	DepartedTs *string `json:"departed_ts"` // nil = still there
}

// VoyageReader: the reads of the voyage routes. Lists are never nil.
type VoyageReader interface {
	// Voyages lists voyages, newest departure first.
	Voyages(ctx context.Context, f VoyageFilter) ([]Voyage, error)
	// Voyage is one voyage, nil when there is none.
	Voyage(ctx context.Context, id int64) (*Voyage, error)
	// VoyagePoints is a voyage's points in time order (empty until it has arrived).
	VoyagePoints(ctx context.Context, id int64) ([]VoyagePoint, error)
	// UnknownStops lists the latest 500 unknown stops, newest first.
	UnknownStops(ctx context.Context) ([]UnknownStop, error)
}

// REAL columns are rounded through numeric, so 12.3 does not come out as 12.300000190734863.
const voyageSQL = `SELECT v.id, v.asset_id, COALESCE(a.name, v.asset_id),
    f.id, f.kind, f.port_key, f.port_name, f.lat, f.lon,
    t.id, t.kind, t.port_key, t.port_name, t.lat, t.lon,
    v.depart_ts, v.arrive_ts, round(v.distance_nm::numeric, 1)::float8,
    CASE WHEN v.status = 'arrived' THEN round(extract(epoch FROM v.arrive_ts - v.depart_ts) / 60, 1)::float8 END,
    v.status, round(v.max_gap_min::numeric, 1)::float8, v.usable, v.unusable_reason,
    CASE WHEN t.berthed_ts >= t.anchored_ts THEN round(extract(epoch FROM t.berthed_ts - t.anchored_ts) / 60, 1)::float8 END
  FROM collection.voyages v
  JOIN collection.port_calls f ON f.id = v.from_call_id
  LEFT JOIN collection.port_calls t ON t.id = v.to_call_id
  LEFT JOIN ramus_assets_v a ON a.asset_id = v.asset_id `

func scanVoyage(row pgx.CollectableRow) (Voyage, error) {
	var v Voyage
	var depart time.Time
	var arrive *time.Time
	var to struct {
		id                      *int64
		kind, portKey, portName *string
		lat, lon                *float64
	}
	err := row.Scan(&v.ID, &v.AssetID, &v.AssetName,
		&v.From.CallID, &v.From.Kind, &v.From.PortKey, &v.From.PortName, &v.From.Lat, &v.From.Lon,
		&to.id, &to.kind, &to.portKey, &to.portName, &to.lat, &to.lon,
		&depart, &arrive, &v.DistanceNm, &v.DurationMin, &v.Status, &v.MaxGapMin, &v.Usable, &v.UnusableReason, &v.QueueMin)
	if err != nil {
		return v, err
	}
	v.DepartTs, v.ArriveTs = JSISO(depart), isoPtr(arrive)
	if to.id != nil {
		v.To = &VoyageCall{CallID: *to.id, Kind: *to.kind, PortKey: to.portKey, PortName: to.portName, Lat: *to.lat, Lon: *to.lon}
	}
	return v, nil
}

func isoPtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := JSISO(*t)
	return &s
}

func (s *Store) Voyages(ctx context.Context, f VoyageFilter) ([]Voyage, error) {
	limit := f.Limit
	if limit <= 0 {
		limit = VoyageDefaultLimit
	}
	rows, err := s.DB.Query(ctx, voyageSQL+`
		WHERE ($1 = '' OR v.asset_id = $1) AND ($2 = '' OR v.status = $2)
		  AND ($3::timestamptz IS NULL OR v.depart_ts >= $3) AND ($4::timestamptz IS NULL OR v.depart_ts < $4)
		ORDER BY v.depart_ts DESC, v.id DESC LIMIT $5`,
		f.AssetID, f.Status, f.From, f.To, min(limit, VoyageMaxLimit))
	if err != nil {
		return nil, err
	}
	return collectList(rows, scanVoyage)
}

func (s *Store) Voyage(ctx context.Context, id int64) (*Voyage, error) {
	rows, err := s.DB.Query(ctx, voyageSQL+`WHERE v.id = $1`, id)
	if err != nil {
		return nil, err
	}
	v, err := pgx.CollectOneRow(rows, scanVoyage)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (s *Store) VoyagePoints(ctx context.Context, id int64) ([]VoyagePoint, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT ts, round(dist_to_go_nm::numeric, 2)::float8, round(time_to_go_min::numeric, 1)::float8, features
		 FROM collection.voyage_points WHERE voyage_id = $1 ORDER BY ts`, id)
	if err != nil {
		return nil, err
	}
	return collectList(rows, func(row pgx.CollectableRow) (VoyagePoint, error) {
		var p VoyagePoint
		var ts time.Time
		err := row.Scan(&ts, &p.DistToGoNm, &p.TimeToGoMin, &p.Features)
		p.Ts = JSISO(ts)
		return p, err
	})
}

func (s *Store) UnknownStops(ctx context.Context) ([]UnknownStop, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT c.id, c.asset_id, COALESCE(a.name, c.asset_id), c.lat, c.lon, c.arrived_ts, c.departed_ts
		 FROM collection.port_calls c LEFT JOIN ramus_assets_v a ON a.asset_id = c.asset_id
		 WHERE c.kind = 'unknown' ORDER BY c.arrived_ts DESC, c.id DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	return collectList(rows, func(row pgx.CollectableRow) (UnknownStop, error) {
		var u UnknownStop
		var arrived time.Time
		var departed *time.Time
		err := row.Scan(&u.CallID, &u.AssetID, &u.AssetName, &u.Lat, &u.Lon, &arrived, &departed)
		u.ArrivedTs, u.DepartedTs = JSISO(arrived), isoPtr(departed)
		return u, err
	})
}

// VoyageEvent is one collection.voyage_events row with what a notification needs.
type VoyageEvent struct {
	ID        int64     `json:"id"`
	Kind      string    `json:"kind"` // departed | arrived | gap
	VoyageID  int64     `json:"voyage_id"`
	AssetID   string    `json:"asset_id"`
	AssetName string    `json:"asset_name"` // the id when it has no name
	Ts        time.Time `json:"ts"`
	FromName  *string   `json:"from_name"` // nil = unknown place
	ToName    *string   `json:"to_name"`   // nil = unknown place, or not arrived
	// Lat/Lon is where the vessel lay: the departure call (departed), the destination call
	// (arrived), nil for a gap.
	Lat         *float64 `json:"lat"`
	Lon         *float64 `json:"lon"`
	DurationMin *float64 `json:"duration_min"` // arrived voyages only
	DistanceNm  *float64 `json:"distance_nm"`
}

func (s *Store) VoyageEvents(ctx context.Context, since time.Time) ([]VoyageEvent, error) {
	rows, err := s.DB.Query(ctx,
		`SELECT e.id, e.kind, e.voyage_id, e.asset_id, COALESCE(a.name, e.asset_id), e.ts, f.port_name, t.port_name,
		        CASE e.kind WHEN 'departed' THEN f.lat WHEN 'arrived' THEN t.lat END,
		        CASE e.kind WHEN 'departed' THEN f.lon WHEN 'arrived' THEN t.lon END,
		        CASE WHEN v.status = 'arrived' THEN round(extract(epoch FROM v.arrive_ts - v.depart_ts) / 60, 1)::float8 END,
		        round(v.distance_nm::numeric, 1)::float8
		 FROM collection.voyage_events e
		 JOIN collection.voyages v ON v.id = e.voyage_id
		 LEFT JOIN collection.port_calls f ON f.id = v.from_call_id
		 LEFT JOIN collection.port_calls t ON t.id = v.to_call_id
		 LEFT JOIN ramus_assets_v a ON a.asset_id = e.asset_id
		 WHERE e.ts >= $1 ORDER BY e.ts, e.id`, since)
	if err != nil {
		return nil, err
	}
	return collectList(rows, func(row pgx.CollectableRow) (VoyageEvent, error) {
		var e VoyageEvent
		err := row.Scan(&e.ID, &e.Kind, &e.VoyageID, &e.AssetID, &e.AssetName, &e.Ts, &e.FromName, &e.ToName,
			&e.Lat, &e.Lon, &e.DurationMin, &e.DistanceNm)
		return e, err
	})
}

// collectList is pgx.CollectRows, never nil.
func collectList[T any](rows pgx.Rows, fn pgx.RowToFunc[T]) ([]T, error) {
	list, err := pgx.CollectRows(rows, fn)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []T{}
	}
	return list, nil
}
