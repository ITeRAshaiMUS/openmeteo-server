package svcclient

// Read API client for the weather reads (readstore.WeatherReader, GET /read/weather/... and
// /read/collection-runs).

import (
	"context"
	"net/url"
	"strconv"
	"time"

	"openmeteo-server/internal/readstore"
)

func weatherLocQuery(id int) url.Values {
	return url.Values{"location": {strconv.Itoa(id)}}
}

// weatherRows decodes a row list from GET path; never nil.
func (c *Collector) weatherRows(ctx context.Context, path string, q url.Values) ([]readstore.Row, error) {
	var out []readstore.Row
	if err := c.c.get(ctx, c.c.short, path, q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.Row{}
	}
	return out, nil
}

// WeatherSummary is GET /read/weather/summary.
func (c *Collector) WeatherSummary(ctx context.Context) ([]readstore.WeatherSummary, error) {
	var out []readstore.WeatherSummary
	if err := c.c.get(ctx, c.c.short, "/read/weather/summary", nil, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.WeatherSummary{}
	}
	return out, nil
}

// CollectionRuns is GET /read/collection-runs?location=&limit=.
func (c *Collector) CollectionRuns(ctx context.Context, locationID, limit int) ([]readstore.Row, error) {
	q := weatherLocQuery(locationID)
	q.Set("limit", strconv.Itoa(limit))
	return c.weatherRows(ctx, "/read/collection-runs", q)
}

// WeatherReadings is GET /read/weather/readings?location=&from=&to= (bounds omitted when nil).
func (c *Collector) WeatherReadings(ctx context.Context, locationID int, from, to *time.Time) ([]readstore.Row, error) {
	q := weatherLocQuery(locationID)
	if from != nil {
		q.Set("from", from.UTC().Format(time.RFC3339Nano))
	}
	if to != nil {
		q.Set("to", to.UTC().Format(time.RFC3339Nano))
	}
	return c.weatherRows(ctx, "/read/weather/readings", q)
}

// WeatherDaily is GET /read/weather/daily?location=&tz=&days=.
func (c *Collector) WeatherDaily(ctx context.Context, locationID int, tz string, days int) ([]readstore.Row, error) {
	q := weatherLocQuery(locationID)
	q.Set("tz", tz)
	q.Set("days", strconv.Itoa(days))
	return c.weatherRows(ctx, "/read/weather/daily", q)
}

// WeatherNearest is GET /read/weather/nearest?location=; null → nil.
func (c *Collector) WeatherNearest(ctx context.Context, locationID int) (readstore.Row, error) {
	var out readstore.Row
	if err := c.c.get(ctx, c.c.short, "/read/weather/nearest", weatherLocQuery(locationID), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// WeatherAt is GET /read/weather/at?at=.
func (c *Collector) WeatherAt(ctx context.Context, at time.Time) (readstore.WeatherAt, error) {
	var out readstore.WeatherAt
	q := url.Values{"at": {at.UTC().Format(time.RFC3339Nano)}}
	if err := c.c.get(ctx, c.c.short, "/read/weather/at", q, &out); err != nil {
		return readstore.WeatherAt{}, err
	}
	if out.Readings == nil {
		out.Readings = []readstore.Row{}
	}
	return out, nil
}

// WeatherDays is GET /read/weather/days?from=&to=&tz=.
func (c *Collector) WeatherDays(ctx context.Context, from, to, tz string) ([]readstore.WeatherDay, error) {
	var out []readstore.WeatherDay
	q := url.Values{"from": {from}, "to": {to}, "tz": {tz}}
	if err := c.c.get(ctx, c.c.short, "/read/weather/days", q, &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []readstore.WeatherDay{}
	}
	return out, nil
}
