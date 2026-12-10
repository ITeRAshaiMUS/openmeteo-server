package handlers

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"openmeteo-server/internal/svcclient"

	"github.com/golang/geo/s2"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Saved distance measurements (ruler lines) drawn on the map.

const MaxPoints = 1000

var (
	colorRE    = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)
	lineStyles = []string{"solid", "dashed", "dotted", "dashdot"}
)

// ---------- Router ----------

type measurements struct {
	db *pgxpool.Pool
}

func MeasurementRouter(db *pgxpool.Pool) http.Handler {
	measurement := &measurements{db: db}
	mux := http.NewServeMux()

	mux.HandleFunc("GET /{$}", handle(measurement.list))
	mux.HandleFunc("POST /{$}", handle(measurement.create))
	mux.HandleFunc("PATCH /{id}", handle(measurement.update))
	mux.HandleFunc("DELETE /{$}", handle(measurement.deleteAll)) // Delete every saved measurement.
	mux.HandleFunc("DELETE /{id}", handle(measurement.delete))
	return mux
}

// ---------- Error handling (pengganti HttpError + error middleware Express) ----------

type HTTPError struct {
	Status  int
	Message string
}

func (e *HTTPError) Error() string { return e.Message }

func badRequest(format string, args ...any) error {
	return &HTTPError{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

var errNotFound = &HTTPError{Status: http.StatusNotFound, Message: "Measurement not found"}

// handle membungkus handler yang mengembalikan error,
// mirip "throw new HttpError(...)" di Express.
func handle(fn func(http.ResponseWriter, *http.Request) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeError(w, err)
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // like JSON.stringify: no \u003c / \u003e / \u0026
	enc.Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	var he *HTTPError
	if errors.As(err, &he) {
		writeJSON(w, he.Status, map[string]string{"error": he.Message})
		return
	}
	// The collector's Read API: its status and message, or 502 when it cannot be reached.
	var se *svcclient.StatusError
	if errors.As(err, &se) {
		writeJSON(w, se.Status, map[string]string{"error": se.Message})
		return
	}
	var ue *svcclient.UnavailableError
	if errors.As(err, &ue) {
		log.Printf("http: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": ue.Msg})
		return
	}
	// Like the Express errorHandler: log 5xx errors and send the message.
	log.Printf("http: %v", err)
	writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
}

// ---------- Geometry ----------

func haversineKm(lat1, lon1, lat2, lon2 float64) float64 {
	a := s2.LatLngFromDegrees(lat1, lon1)
	b := s2.LatLngFromDegrees(lat2, lon2)
	return a.Distance(b).Radians() * 6371.0088
}

// pts berbentuk datar: [lat0, lon0, lat1, lon1, ...]
func totalKm(pts []float64) float64 {
	total := 0.0
	for i := 0; i+3 < len(pts); i += 2 {
		total += haversineKm(pts[i], pts[i+1], pts[i+2], pts[i+3])
	}
	return total
}

func pointsJSON(pts []float64) string {
	pairs := make([][2]float64, 0, len(pts)/2)
	for i := 0; i+1 < len(pts); i += 2 {
		pairs = append(pairs, [2]float64{pts[i], pts[i+1]})
	}
	b, _ := json.Marshal(pairs)
	return string(b)
}

// ---------- Validasi input ----------

func parsePoints(raw [][]float64) ([]float64, error) {
	if len(raw) < 2 {
		return nil, badRequest("A measurement needs at least 2 points")
	}
	if len(raw) > MaxPoints {
		return nil, badRequest("At most %d points", MaxPoints)
	}

	round := func(x float64) float64 { return math.Round(x*1e6) / 1e6 }
	pts := make([]float64, 0, len(raw)*2)

	for i, p := range raw {
		if len(p) != 2 {
			return nil, badRequest("Point %d must be [lat, lon]", i+1)
		}
		lat, lon := p[0], p[1]
		if lat < -90 || lat > 90 {
			return nil, badRequest("Point %d: invalid latitude", i+1)
		}
		if lon < -180 || lon > 180 {
			return nil, badRequest("Point %d: invalid longitude", i+1)
		}
		pts = append(pts, round(lat), round(lon))
	}
	return pts, nil
}

func parseName(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", badRequest("name is required")
	}
	if r := []rune(v); len(r) > 120 {
		v = string(r[:120])
	}
	return v, nil
}

func parseColor(v string) (string, error) {
	if !colorRE.MatchString(v) {
		return "", badRequest("color must be like #22c55e")
	}
	return strings.ToLower(v), nil
}

func parseLineStyle(v string) (string, error) {
	if !slices.Contains(lineStyles, v) {
		return "", badRequest("line_style must be one of %s", strings.Join(lineStyles, ", "))
	}
	return v, nil
}

func parseID(v string) (int64, error) {
	id, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, badRequest("Invalid id")
	}
	return id, nil
}

// Body request. Field pointer = opsional (nil artinya tidak dikirim, sama seperti undefined di TS).
type measurementInput struct {
	Name      *string     `json:"name"`
	Points    [][]float64 `json:"points"`
	Color     *string     `json:"color"`
	LineStyle *string     `json:"line_style"`
	Visible   *bool       `json:"visible"`
}

// Body kosong dianggap {} (seperti "req.body ?? {}").
func decodeBody(r *http.Request, dst any) error {
	err := json.NewDecoder(r.Body).Decode(dst)
	if err == nil || errors.Is(err, io.EOF) {
		return nil
	}
	return badRequest("Invalid JSON body: %v", err)
}

// ---------- Query helpers ----------

// queryOne menjalankan query "... RETURNING *" dan mengembalikan satu baris sebagai map,
// jadi tidak perlu mendefinisikan struct untuk setiap kolom (mirip rows[0] di node-pg).
func (measurement *measurements) queryOne(r *http.Request, sql string, args ...any) (map[string]any, error) {
	rows, err := measurement.db.Query(r.Context(), sql, args...)
	if err != nil {
		return nil, err
	}
	row, err := pgx.CollectOneRow(rows, pgx.RowToMap)
	if err != nil {
		return nil, err
	}
	return jsRow(row), nil
}

// ---------- Handlers ----------

func (measurement *measurements) list(w http.ResponseWriter, r *http.Request) error {
	list, err := queryMaps(r.Context(), measurement.db, `SELECT * FROM measurements ORDER BY updated_at DESC`)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
	return nil
}

func (measurement *measurements) create(w http.ResponseWriter, r *http.Request) error {
	var in measurementInput
	if err := decodeBody(r, &in); err != nil {
		return err
	}

	pts, err := parsePoints(in.Points)
	if err != nil {
		return err
	}

	name := ""
	if in.Name != nil {
		name = *in.Name
	}
	name, err = parseName(name)
	if err != nil {
		return err
	}

	color := "#facc15"
	if in.Color != nil {
		if color, err = parseColor(*in.Color); err != nil {
			return err
		}
	}

	lineStyle := "solid"
	if in.LineStyle != nil {
		if lineStyle, err = parseLineStyle(*in.LineStyle); err != nil {
			return err
		}
	}

	row, err := measurement.queryOne(r,
		`INSERT INTO measurements (name, points, color, line_style, distance_km)
		 VALUES ($1, $2::jsonb, $3, $4, $5) RETURNING *`,
		name, pointsJSON(pts), color, lineStyle, totalKm(pts),
	)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, row)
	return nil
}

func (measurement *measurements) update(w http.ResponseWriter, r *http.Request) error {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return err
	}

	var in measurementInput
	if err := decodeBody(r, &in); err != nil {
		return err
	}

	var sets []string
	var params []any
	set := func(col string, value any, cast string) {
		params = append(params, value)
		sets = append(sets, fmt.Sprintf("%s = $%d%s", col, len(params), cast))
	}

	if in.Name != nil {
		name, err := parseName(*in.Name)
		if err != nil {
			return err
		}
		set("name", name, "")
	}
	if in.Color != nil {
		color, err := parseColor(*in.Color)
		if err != nil {
			return err
		}
		set("color", color, "")
	}
	if in.Visible != nil {
		set("visible", *in.Visible, "")
	}
	if in.LineStyle != nil {
		lineStyle, err := parseLineStyle(*in.LineStyle)
		if err != nil {
			return err
		}
		set("line_style", lineStyle, "")
	}
	if in.Points != nil {
		pts, err := parsePoints(in.Points)
		if err != nil {
			return err
		}
		set("points", pointsJSON(pts), "::jsonb")
		set("distance_km", totalKm(pts), "")
	}

	if len(sets) == 0 {
		return badRequest("Nothing to update")
	}

	params = append(params, id)
	sql := fmt.Sprintf(
		`UPDATE measurements SET %s, updated_at = now() WHERE id = $%d RETURNING *`,
		strings.Join(sets, ", "), len(params),
	)

	row, err := measurement.queryOne(r, sql, params...)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, row)
	return nil
}

func (measurement *measurements) deleteAll(w http.ResponseWriter, r *http.Request) error {
	tag, err := measurement.db.Exec(r.Context(), `DELETE FROM measurements`)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]int64{"deleted": tag.RowsAffected()})
	return nil
}

func (measurement *measurements) delete(w http.ResponseWriter, r *http.Request) error {
	id, err := parseID(r.PathValue("id"))
	if err != nil {
		return err
	}
	tag, err := measurement.db.Exec(r.Context(), `DELETE FROM measurements WHERE id = $1`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errNotFound
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
