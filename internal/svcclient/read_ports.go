package svcclient

// Read API client for the ports reads (readstore.PortReader).

import (
	"context"
	"strconv"

	"openmeteo-server/internal/readstore"
)

// Ports is GET /read/ports.
func (c *Collector) Ports(ctx context.Context) (readstore.PortList, error) {
	var out readstore.PortList
	if err := c.c.get(ctx, c.c.short, "/read/ports", nil, &out); err != nil {
		return readstore.PortList{}, err
	}
	if out.Ports == nil {
		out.Ports = []readstore.Row{}
	}
	return out, nil
}

// Port is GET /read/ports/{id}: nil when there is no such port.
func (c *Collector) Port(ctx context.Context, id int64) (readstore.Row, error) {
	var out readstore.Row
	if err := c.c.get(ctx, c.c.short, "/read/ports/"+strconv.FormatInt(id, 10), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}
