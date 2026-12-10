package svcclient

// Read API client for the datalog reads (readstore, GET /read/...): one method per readstore method,
// using c.c.get with c.c.short (c.c.long for big answers such as tracks and data logs).

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"openmeteo-server/internal/datalog"
)

// DatalogRows is GET /read/datalog/{source}/rows (long timeout: the CSV export reads up to
// 200 000 rows).
func (c *Collector) DatalogRows(ctx context.Context, source string, q datalog.RowQuery) (datalog.RowPage, error) {
	v := url.Values{
		"entity": q.EntityIDs,
		"from":   {q.From.UTC().Format(time.RFC3339Nano)},
		"to":     {q.To.UTC().Format(time.RFC3339Nano)},
		"limit":  {strconv.Itoa(q.Limit)},
		"offset": {strconv.Itoa(q.Offset)},
	}
	var out datalog.RowPage
	if err := c.c.get(ctx, c.c.long, "/read/datalog/"+url.PathEscape(source)+"/rows", v, &out); err != nil {
		return datalog.RowPage{}, err
	}
	if out.Columns == nil {
		out.Columns = []datalog.Column{}
	}
	if out.Rows == nil {
		out.Rows = []datalog.Row{}
	}
	return out, nil
}

// DatalogAssetEntities is GET /read/datalog/assets/entities.
func (c *Collector) DatalogAssetEntities(ctx context.Context) ([]datalog.Entity, error) {
	var out []datalog.Entity
	if err := c.c.get(ctx, c.c.short, "/read/datalog/assets/entities", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []datalog.Entity{}
	}
	return out, nil
}

// DatalogWeatherLastTimes is GET /read/datalog/weather/last-times.
func (c *Collector) DatalogWeatherLastTimes(ctx context.Context) (map[string]string, error) {
	var out map[string]string
	if err := c.c.get(ctx, c.c.short, "/read/datalog/weather/last-times", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = map[string]string{}
	}
	return out, nil
}
