// Package datalog is the "Data log" panel's data (port of server/src/datalog/*.ts): one set of
// endpoints over every registered data source.
//
// A data source has entities (a vessel, a city, ...), optionally grouped (company, country), and
// stores time-stamped readings for them. The panel shows the readings of one or more entities for a
// day as a single table: one row per entity and time, with every device/section side by side (columns
// carry a group label for the table header). Add a source by implementing DataSource and listing it
// in Sources.
package datalog

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Value is a cell value: float64, string, bool or nil.
type Value = any

// Column is one column of the table.
type Column struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Unit  string `json:"unit,omitempty"`
	// Header group the column sits under (device or section, e.g. "GPS", "Engine RPM").
	Group string `json:"group,omitempty"`
}

// JSTime marshals like a JavaScript Date (toISOString).
type JSTime time.Time

// MarshalJSON writes the time as toISOString does.
func (t JSTime) MarshalJSON() ([]byte, error) { return json.Marshal(ISO(time.Time(t))) }

// ISO is Date.prototype.toISOString.
func ISO(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// Entity is one thing readings are stored for.
type Entity struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Subtitle *string `json:"subtitle"`
	// Group the entity belongs to (company, country...), used for filtering.
	Group *string `json:"group"`
	// Newest stored reading.
	LastTime *JSTime `json:"lastTime"`
	// Latest known position, so the map can fly to / highlight it.
	Lat *float64 `json:"lat"`
	Lon *float64 `json:"lon"`
}

// RowQuery selects rows: entities, a time range and a page.
type RowQuery struct {
	EntityIDs []string
	From, To  time.Time
	Limit     int
	Offset    int
}

// Row is one entity at one time.
type Row struct {
	Time     string `json:"time"`
	EntityID string `json:"entityId"`
	Values   Values `json:"values"`
}

// RowPage is a page of rows, newest first.
type RowPage struct {
	Columns []Column `json:"columns"`
	Rows    []Row    `json:"rows"`
	// Rows (entity + time) in the whole range, for "load more".
	Total int `json:"total"`
}

// Info describes a source.
type Info struct {
	ID          string
	Name        string
	Description string
	// What one entity is called ("Vessel", "City").
	EntityLabel string
	// What an entity group is called ("Company", "Country"); "" if entities aren't grouped.
	GroupLabel string
}

// DataSource is one source of the Data log.
type DataSource interface {
	Info() Info
	Entities(ctx context.Context) ([]Entity, error)
	Rows(ctx context.Context, q RowQuery) (RowPage, error)
}

// Sources are the registered sources, in the order the panel lists them.
func Sources(db *pgxpool.Pool) []DataSource {
	return []DataSource{&assetSource{db: db}, &weatherSource{db: db}}
}

// Values is a row's values with the keys in insertion order (a JavaScript object).
type Values struct {
	keys []string
	m    map[string]Value
}

// NewValues returns an empty Values.
func NewValues() Values { return Values{m: map[string]Value{}} }

// Set sets a value; an existing key keeps its place.
func (v *Values) Set(k string, x Value) {
	if v.m == nil {
		v.m = map[string]Value{}
	}
	if _, ok := v.m[k]; !ok {
		v.keys = append(v.keys, k)
	}
	v.m[k] = x
}

// Get returns a value and whether the key is set.
func (v Values) Get(k string) (Value, bool) {
	x, ok := v.m[k]
	return x, ok
}

// Keys returns the keys in order.
func (v Values) Keys() []string { return v.keys }

// MarshalJSON writes the object in key order.
func (v Values) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range v.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, _ := json.Marshal(k)
		b.Write(kb)
		b.WriteByte(':')
		x := v.m[k]
		if f, ok := x.(float64); ok && (math.IsNaN(f) || math.IsInf(f, 0)) {
			x = nil // JSON.stringify writes null
		}
		xb, err := json.Marshal(x)
		if err != nil {
			return nil, err
		}
		b.Write(xb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

var camelRE = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// LabelFor: "port.volumeFlowrate" → "Port · volume flowrate".
func LabelFor(key string) string {
	parts := strings.Split(key, ".")
	for i, p := range parts {
		p = strings.ToLower(camelRE.ReplaceAllString(strings.ReplaceAll(p, "_", " "), "${1} ${2}"))
		if i == 0 && p != "" {
			r, n := utf8.DecodeRuneInString(p)
			p = string(unicode.ToUpper(r)) + p[n:]
		}
		parts[i] = p
	}
	return strings.Join(parts, " · ")
}
