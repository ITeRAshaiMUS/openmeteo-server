package handlers

// "Data log" API (port of server/src/datalog/index.ts): one set of endpoints over every registered
// data source.
//
//	GET /datalog/sources
//	GET /datalog/{source}/entities
//	GET /datalog/{source}/rows?entity=id1,id2&from=&to=&limit=&offset=[&format=csv&day=YYYY-MM-DD]

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"openmeteo-server/internal/datalog"
)

// RegisterDatalog registers the Data log routes on mux.
func RegisterDatalog(mux *http.ServeMux, db *pgxpool.Pool) {
	d := &dlogAPI{sources: datalog.Sources(db, dlogStore{db})}
	mux.HandleFunc("GET /datalog/sources", handle(d.list))
	mux.HandleFunc("GET /datalog/{source}/entities", handle(d.entities))
	mux.HandleFunc("GET /datalog/{source}/rows", handle(d.rows))
}

// dlogStore reads the readings through the Reader in use at request time (readerFor), so the
// sources follow SetReader.
type dlogStore struct{ db *pgxpool.Pool }

func (s dlogStore) DatalogRows(ctx context.Context, source string, q datalog.RowQuery) (datalog.RowPage, error) {
	return readerFor(s.db).DatalogRows(ctx, source, q)
}

func (s dlogStore) DatalogAssetEntities(ctx context.Context) ([]datalog.Entity, error) {
	return readerFor(s.db).DatalogAssetEntities(ctx)
}

func (s dlogStore) DatalogWeatherLastTimes(ctx context.Context) (map[string]string, error) {
	return readerFor(s.db).DatalogWeatherLastTimes(ctx)
}

type dlogAPI struct{ sources []datalog.DataSource }

type dlogSourceInfo struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	EntityLabel string  `json:"entityLabel"`
	GroupLabel  *string `json:"groupLabel"`
}

func (d *dlogAPI) source(id string) (datalog.DataSource, error) {
	for _, s := range d.sources {
		if s.Info().ID == id {
			return s, nil
		}
	}
	return nil, notFound("Unknown data source: %s", id)
}

func (d *dlogAPI) list(w http.ResponseWriter, r *http.Request) error {
	out := make([]dlogSourceInfo, 0, len(d.sources))
	for _, s := range d.sources {
		in := s.Info()
		var gl *string
		if in.GroupLabel != "" {
			g := in.GroupLabel
			gl = &g
		}
		out = append(out, dlogSourceInfo{ID: in.ID, Name: in.Name, Description: in.Description, EntityLabel: in.EntityLabel, GroupLabel: gl})
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}

func (d *dlogAPI) entities(w http.ResponseWriter, r *http.Request) error {
	src, err := d.source(r.PathValue("source"))
	if err != nil {
		return err
	}
	list, err := src.Entities(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

// dlogCSVCell quotes a value when it holds a quote, comma or line break; null is empty.
func dlogCSVCell(v any) string {
	if v == nil {
		return ""
	}
	s := datalog.ToString(v)
	if strings.ContainsAny(s, "\",\n\r") {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

var (
	dlogDayRE      = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	dlogFileNameRE = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
)

func (d *dlogAPI) rows(w http.ResponseWriter, r *http.Request) error {
	src, err := d.source(r.PathValue("source"))
	if err != nil {
		return err
	}
	q := r.URL.Query()
	// String(req.query.entity ?? ""): a repeated parameter is joined with commas.
	var entityIDs []string
	for _, s := range strings.Split(strings.Join(q["entity"], ","), ",") {
		if s = strings.TrimSpace(s); s != "" {
			entityIDs = append(entityIDs, s)
		}
	}
	if len(entityIDs) > 500 {
		entityIDs = entityIDs[:500]
	}
	if len(entityIDs) == 0 {
		return badRequest("entity is required")
	}
	toP, err := toDate(q.Get("to"))
	if err != nil {
		return err
	}
	to := time.Now()
	if toP != nil {
		to = *toP
	}
	fromP, err := toDate(q.Get("from"))
	if err != nil {
		return err
	}
	from := to.Add(-24 * time.Hour)
	if fromP != nil {
		from = *fromP
	}
	csv := q.Get("format") == "csv" && len(q["format"]) == 1
	query := datalog.RowQuery{EntityIDs: entityIDs, From: from, To: to, Limit: 200_000, Offset: 0}
	if !csv {
		query.Limit = toInt(q.Get("limit"), 200, 1, 2000)
		query.Offset = toInt(q.Get("offset"), 0, 0, 10_000_000)
	}
	page, err := src.Rows(r.Context(), query)
	if err != nil {
		return err
	}
	if !csv {
		writeJSON(w, http.StatusOK, page)
		return nil
	}

	info := src.Info()
	ents, err := src.Entities(r.Context())
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, e := range ents {
		names[e.ID] = e.Name
	}
	nameOf := func(id string) string {
		if n, ok := names[id]; ok {
			return n
		}
		return id
	}
	entityLabel := strings.ToLower(info.EntityLabel)
	header := []any{"time", entityLabel}
	for _, c := range page.Columns {
		h := c.Label
		if c.Group != "" {
			h = c.Group + " · " + h
		}
		if c.Unit != "" {
			h += " (" + c.Unit + ")"
		}
		header = append(header, h)
	}
	lines := []string{dlogJoin(header)}
	// Oldest first in the file.
	for _, row := range slices.Backward(page.Rows) {
		cells := []any{row.Time, nameOf(row.EntityID)}
		for _, c := range page.Columns {
			v, _ := row.Values.Get(c.Key)
			cells = append(cells, v)
		}
		lines = append(lines, dlogJoin(cells))
	}
	who := nameOf(entityIDs[0])
	if len(entityIDs) != 1 {
		who = strconv.Itoa(len(entityIDs)) + "-" + entityLabel + "s"
	}
	// The client's local date (from/to are UTC instants, so their date can be the day before).
	day := datalog.ISO(from)[:10]
	if days := q["day"]; len(days) == 1 && dlogDayRE.MatchString(days[0]) {
		day = days[0]
	}
	name := dlogFileNameRE.ReplaceAllString(info.ID+"-"+who+"-"+day, "_")
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(strings.Join(lines, "\n")))
	return nil
}

func dlogJoin(cells []any) string {
	parts := make([]string, len(cells))
	for i, c := range cells {
		parts[i] = dlogCSVCell(c)
	}
	return strings.Join(parts, ",")
}
