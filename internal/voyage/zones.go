package voyage

import (
	"context"
	"encoding/json"

	"github.com/jackc/pgx/v5"

	"openmeteo-server/internal/geo"
)

// loadZones reads the outlines of the imported ports and anchorages (whether or not they are shown
// on the Geofences page) and the places confirmed as a port.
func loadZones(ctx context.Context, q querier) ([]Zone, error) {
	rows, err := q.Query(ctx,
		`SELECT p.key, p.name, p.category, p.lat, p.lon, g.kind, g.points, g.radius_km
		 FROM geofences g JOIN ports p ON p.id = g.port_id
		 UNION ALL
		 SELECT 'extra:' || id, name, 'port', lat, lon, 'circle', jsonb_build_array(jsonb_build_array(lat, lon)), radius_km
		 FROM collection.extra_ports`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (z Zone, err error) {
		var s geo.Shape
		var points []byte
		if err := r.Scan(&z.Key, &z.Name, &z.Kind, &z.Lat, &z.Lon, &s.Kind, &points, &s.RadiusKm); err != nil {
			return z, err
		}
		if err := json.Unmarshal(points, &s.Points); err != nil {
			return z, err
		}
		z.Ring = geo.FenceRing(s)
		z.Box = geo.BBox(z.Ring)
		z.AreaKm2 = geo.RingAreaKm2(z.Ring)
		return z, nil
	})
}
