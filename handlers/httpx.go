package handlers

// Shared HTTP helpers for the ported routers (http.ts: HttpError, toInt, toDate).
// The helpers history.go relies on (handle, decodeBody, writeJSON, writeError, HTTPError,
// badRequest) live in measurements.go and keep their names and signatures.

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// httpError builds an *HTTPError with any status (new HttpError(status, message)).
func httpError(status int, format string, args ...any) error {
	return &HTTPError{Status: status, Message: fmt.Sprintf(format, args...)}
}

func notFound(format string, args ...any) error {
	return httpError(http.StatusNotFound, format, args...)
}

// toInt mirrors http.ts toInt: parseInt(value) or fallback, clamped to [min, max].
func toInt(value string, fallback, min, max int) int {
	n, ok := parseIntPrefix(value)
	if !ok {
		return fallback
	}
	return int(math.Min(float64(max), math.Max(float64(min), float64(n))))
}

// toIntAny is toInt for a JSON body value (number, string or missing).
func toIntAny(value any, fallback, min, max int) int {
	switch v := value.(type) {
	case nil:
		return fallback
	case float64:
		return toInt(strconv.FormatFloat(math.Trunc(v), 'f', -1, 64), fallback, min, max)
	case string:
		return toInt(v, fallback, min, max)
	default:
		return toInt(fmt.Sprint(v), fallback, min, max)
	}
}

// parseIntPrefix behaves like JS parseInt(s, 10): leading whitespace, optional sign, leading digits.
func parseIntPrefix(s string) (int64, bool) {
	s = strings.TrimSpace(s)
	i := 0
	if i < len(s) && (s[i] == '+' || s[i] == '-') {
		i++
	}
	j := i
	for j < len(s) && s[j] >= '0' && s[j] <= '9' {
		j++
	}
	if j == i {
		return 0, false
	}
	n, err := strconv.ParseInt(s[:j], 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// toDate mirrors http.ts toDate: "" → nil, unparsable → 400.
func toDate(value string) (*time.Time, error) {
	if value == "" {
		return nil, nil
	}
	t, ok := ParseJSDate(value)
	if !ok {
		return nil, badRequest("Invalid date: %s", value)
	}
	return &t, nil
}

// ParseJSDate accepts the date strings `new Date(x)` accepts in practice: ISO 8601 / RFC 3339
// (with or without zone, seconds or fractions), plain dates, and unix milliseconds.
func ParseJSDate(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04",
		time.RFC1123,
		time.RFC1123Z,
	}
	for _, l := range layouts {
		loc := time.Local
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, true
		}
	}
	// Date-only forms are UTC in JS.
	if t, err := time.Parse("2006-01-02", s); err == nil {
		return t, true
	}
	if ms, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.UnixMilli(ms), true
	}
	return time.Time{}, false
}

// parseFloatJS mirrors Number(x) for query strings: "" → 0 is NOT wanted here, so "" → NaN.
func parseFloatJS(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return math.NaN()
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

// queryMaps runs a query and returns every row as a map (like `rows` from node-pg); never nil.
func queryMaps(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) ([]map[string]any, error) {
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToMap)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []map[string]any{}
	}
	for _, row := range list {
		jsRow(row)
	}
	return list, nil
}

// jsRow rewrites time values the way node-pg + JSON.stringify send them
// (Date.toISOString: UTC, milliseconds, "Z"), so clients get the same strings as from the TS server.
func jsRow(row map[string]any) map[string]any {
	for k, v := range row {
		if t, ok := v.(time.Time); ok {
			row[k] = jsISO(t)
		}
	}
	return row
}

func jsISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// queryMap returns the first row as a map, or nil when there is none.
func queryMap(ctx context.Context, db *pgxpool.Pool, sql string, args ...any) (map[string]any, error) {
	list, err := queryMaps(ctx, db, sql, args...)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return list[0], nil
}
