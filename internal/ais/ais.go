// Package ais records other vessels' AIS positions (collection.ais_positions, ais_vessels). It is
// off until AIS_PROVIDER is set. Providers sit behind one interface, so the source can change
// without touching the rest.
package ais

import (
	"context"
	"log"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/config"
)

// Position is one position report. Nil values were "not available".
type Position struct {
	MMSI              int32
	Time              time.Time
	Lat, Lon          float64
	SOG, COG, Heading *float64
	NavStatus         *int16
}

// Vessel is the static and voyage data of a vessel. Zero values were "not available".
type Vessel struct {
	MMSI, IMO             int32
	Name, CallSign        string
	ShipType              int16
	Length, Beam, Draught float64
	Destination, ETA      string
}

// Provider is a source of AIS messages. Run delivers messages until the connection ends or ctx is
// done; each message is a Position or a Vessel.
type Provider interface {
	Name() string
	Run(ctx context.Context, deliver func(msg any)) error
}

const (
	flushEvery = 5 * time.Second
	minBackoff = 5 * time.Second
	maxBackoff = 5 * time.Minute
)

// Start records AIS in the background until ctx is done (nothing when AIS is off).
func Start(ctx context.Context, db *pgxpool.Pool, cfg config.AIS) {
	var p Provider
	switch cfg.Provider {
	case "":
		return
	case "aisstream":
		p = &Stream{URL: cfg.URL, APIKey: cfg.APIKey, BBox: cfg.BBox}
	default:
		log.Printf("[ais] unknown AIS_PROVIDER %q: AIS is off", cfg.Provider)
		return
	}
	if cfg.APIKey == "" {
		log.Printf("[ais] AIS_API_KEY is not set: AIS is off")
		return
	}
	log.Printf("[ais] recording from %s, area %v", p.Name(), cfg.BBox)
	go Record(ctx, db, p)
}

// Record stores p's messages, reconnecting with a growing delay, until ctx is done.
func Record(ctx context.Context, db *pgxpool.Pool, p Provider) {
	b := newBuffer()
	if err := b.loadTypes(ctx, db); err != nil {
		log.Printf("[ais] known vessels: %v", err)
	}
	msgs := make(chan any, 1000)
	go func() {
		backoff := minBackoff
		for ctx.Err() == nil {
			started := time.Now()
			err := p.Run(ctx, func(msg any) {
				select {
				case msgs <- msg:
				default: // storing cannot keep up: drop, the next report is minutes away
				}
			})
			if ctx.Err() != nil {
				return
			}
			if time.Since(started) > maxBackoff { // it worked for a while
				backoff = minBackoff
			}
			log.Printf("[ais] connection ended, retrying in %s: %v", backoff, err)
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, maxBackoff)
		}
	}()
	tick := time.NewTicker(flushEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-msgs:
			b.add(m)
		case <-tick.C:
			if err := b.flush(ctx, db, p.Name()); err != nil {
				log.Printf("[ais] store: %v", err)
			}
		}
	}
}

// wantedType: cargo, tanker, tug and passenger ships.
func wantedType(t int16) bool {
	return t >= 60 && t <= 89 || t == 31 || t == 32 || t == 52
}

type minuteKey struct {
	mmsi int32
	min  int64
}

// buffer holds messages between flushes. Positions of a vessel are kept once its type is known to
// be wanted (static data comes every 6 minutes), and at most one per minute.
type buffer struct {
	types     map[int32]int16
	seen      map[minuteKey]bool
	positions []Position
	vessels   map[int32]Vessel
}

func newBuffer() *buffer {
	return &buffer{types: map[int32]int16{}, seen: map[minuteKey]bool{}, vessels: map[int32]Vessel{}}
}

func (b *buffer) loadTypes(ctx context.Context, db *pgxpool.Pool) error {
	rows, err := db.Query(ctx, `SELECT mmsi, ship_type FROM collection.ais_vessels WHERE ship_type IS NOT NULL`)
	if err != nil {
		return err
	}
	var mmsi int32
	var typ int16
	_, err = pgx.ForEachRow(rows, []any{&mmsi, &typ}, func() error {
		b.types[mmsi] = typ
		return nil
	})
	return err
}

func (b *buffer) add(msg any) {
	switch m := msg.(type) {
	case Vessel:
		if m.ShipType != 0 {
			b.types[m.MMSI] = m.ShipType
		}
		if wantedType(b.types[m.MMSI]) {
			b.vessels[m.MMSI] = m
		}
	case Position:
		if !wantedType(b.types[m.MMSI]) {
			return
		}
		m.Time = m.Time.Truncate(time.Minute)
		k := minuteKey{m.MMSI, m.Time.Unix() / 60}
		if b.seen[k] {
			return
		}
		b.seen[k] = true
		b.positions = append(b.positions, m)
	}
}

// flush stores and empties the buffer. On an error the batch is dropped: AIS repeats itself.
func (b *buffer) flush(ctx context.Context, db *pgxpool.Pool, source string) error {
	positions, vessels := b.positions, b.vessels
	b.positions, b.vessels = nil, map[int32]Vessel{}
	old := time.Now().Add(-10*time.Minute).Unix() / 60
	for k := range b.seen {
		if k.min < old {
			delete(b.seen, k)
		}
	}
	if len(positions) == 0 && len(vessels) == 0 {
		return nil
	}
	batch := &pgx.Batch{}
	for _, v := range vessels {
		batch.Queue(`INSERT INTO collection.ais_vessels AS a (mmsi, imo, name, call_sign, ship_type, length, beam, draught, destination, reported_eta)
			VALUES ($1, NULLIF($2::int, 0), NULLIF($3, ''), NULLIF($4, ''), NULLIF($5::smallint, 0), NULLIF($6::real, 0),
			        NULLIF($7::real, 0), NULLIF($8::real, 0), NULLIF($9, ''), NULLIF($10, ''))
			ON CONFLICT (mmsi) DO UPDATE SET
			  imo = COALESCE(EXCLUDED.imo, a.imo), name = COALESCE(EXCLUDED.name, a.name),
			  call_sign = COALESCE(EXCLUDED.call_sign, a.call_sign), ship_type = COALESCE(EXCLUDED.ship_type, a.ship_type),
			  length = COALESCE(EXCLUDED.length, a.length), beam = COALESCE(EXCLUDED.beam, a.beam),
			  draught = COALESCE(EXCLUDED.draught, a.draught), destination = COALESCE(EXCLUDED.destination, a.destination),
			  reported_eta = COALESCE(EXCLUDED.reported_eta, a.reported_eta), updated_at = now()`,
			v.MMSI, v.IMO, v.Name, v.CallSign, v.ShipType, v.Length, v.Beam, v.Draught, v.Destination, v.ETA)
	}
	for _, p := range positions {
		batch.Queue(`INSERT INTO collection.ais_positions (mmsi, ts, lat, lon, sog, cog, heading, nav_status, source)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9) ON CONFLICT (mmsi, ts) DO NOTHING`,
			p.MMSI, p.Time, p.Lat, p.Lon, p.SOG, p.COG, p.Heading, p.NavStatus, source)
	}
	return db.SendBatch(ctx, batch).Close()
}
