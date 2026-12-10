package svcclient

import (
	"context"

	"openmeteo-server/internal/readstore"
)

// The Collector implements readstore.Reader through the collector's Read API (GET /read/...).
var _ readstore.Reader = (*Collector)(nil)

// Assets is GET /read/assets.
func (c *Collector) Assets(ctx context.Context) ([]readstore.Row, error) {
	var out []readstore.Row
	if err := c.c.get(ctx, c.c.short, "/read/assets", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.Row{}
	}
	return out, nil
}
