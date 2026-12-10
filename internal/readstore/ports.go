package readstore

import (
	"context"

	"golang.org/x/sync/errgroup"
)

// PortList is the ports layer: every port and the latest import. The ports' zones live in the
// backend's geofences table, so the backend adds fence_id / listed / ring itself.
type PortList struct {
	// Ports: id, name, category, lat, lon, locode, wpi_number, cells; ordered by category DESC, name.
	Ports []Row `json:"ports"`
	// LastImport is the latest port_imports row (at, gfw_source, wpi_source, wpi_error), or nil.
	LastImport Row `json:"lastImport"`
}

// PortReader reads the ports & anchorages layer (ports, port_imports).
type PortReader interface {
	Ports(ctx context.Context) (PortList, error)
	// Port is the ports row (p.*) with that id, or nil.
	Port(ctx context.Context, id int64) (Row, error)
}

func (s *Store) Ports(ctx context.Context) (PortList, error) {
	var out PortList
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		out.Ports, err = QueryMaps(ctx, s.DB,
			`SELECT p.id, p.name, p.category, p.lat, p.lon, p.locode, p.wpi_number,
			        (p.gfw->>'cell_count')::int AS cells
			 FROM ports p
			 ORDER BY p.category DESC, p.name`)
		return err
	})
	g.Go(func() (err error) {
		out.LastImport, err = QueryMap(ctx, s.DB, `SELECT at, gfw_source, wpi_source, wpi_error FROM port_imports ORDER BY id DESC LIMIT 1`)
		return err
	})
	if err := g.Wait(); err != nil {
		return PortList{}, err
	}
	return out, nil
}

func (s *Store) Port(ctx context.Context, id int64) (Row, error) {
	return QueryMap(ctx, s.DB, `SELECT p.* FROM ports p WHERE p.id = $1`, id)
}
