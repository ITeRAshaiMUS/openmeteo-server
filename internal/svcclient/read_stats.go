package svcclient

// Read API client for the stats reads (readstore.StatsReader).

import (
	"context"

	"openmeteo-server/internal/readstore"
)

// FieldStats is GET /read/stats/field.
func (c *Collector) FieldStats(ctx context.Context) ([]readstore.FieldStat, error) {
	var out []readstore.FieldStat
	if err := c.c.get(ctx, c.c.short, "/read/stats/field", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.FieldStat{}
	}
	return out, nil
}

// TideStats is GET /read/stats/tides.
func (c *Collector) TideStats(ctx context.Context) (readstore.TideStats, error) {
	var out readstore.TideStats
	if err := c.c.get(ctx, c.c.short, "/read/stats/tides", nil, &out); err != nil {
		return readstore.TideStats{}, err
	}
	return out, nil
}
