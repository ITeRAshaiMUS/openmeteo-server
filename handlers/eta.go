package handlers

// Sea route and ETA for an asset (port of server/src/ramus/eta.ts; /api/eta → /eta):
//
//	GET /eta?asset=<id>&to=<lat>,<lon>[&speed=<knots>][&draft=<metres>][&fresh=1]
//	GET /eta/ports?q=<text>   (destination search: imported ports & anchorages, then ~1,600 world ports)
//
// The routing itself is internal/eta (depth grid via internal/waterrouter, shipping lanes via
// internal/searoute). Speed: the one given, else the asset's current speed over ground, else its
// average moving speed over the last 6 hours, else 10 kn.

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/searoute"
)

// etaFix is the latest position, current speed and 6 h average moving speed of an asset.
type etaFix struct {
	Time  time.Time
	Lat   float64
	Lon   float64
	Speed *float64
	Avg   *float64
	Name  string
}

type etaLocalPort struct {
	Name     string
	Category string
	Lat      float64
	Lon      float64
	Locode   *string
}

type etaAPI struct {
	// latestFix returns nil when the asset has no stored position.
	latestFix  func(ctx context.Context, assetID string) (*etaFix, error)
	localPorts func(ctx context.Context, contains, prefix string) ([]etaLocalPort, error)
	// route is eta.Route (replaceable in tests).
	route func(ctx context.Context, assetID string, from, to eta.LonLat, minDepth float64, fresh bool) (*eta.Plan, time.Time, error)
}

// RegisterETA registers GET /eta and GET /eta/ports on mux.
func RegisterETA(mux *http.ServeMux, db *pgxpool.Pool) {
	e := &etaAPI{
		latestFix:  func(ctx context.Context, id string) (*etaFix, error) { return etaQueryFix(ctx, db, id) },
		localPorts: func(ctx context.Context, c, p string) ([]etaLocalPort, error) { return etaQueryPorts(ctx, db, c, p) },
		route:      eta.Route,
	}
	go searoute.Warm() // parse the lane network now rather than on the first long route
	e.register(mux)
}

func (e *etaAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /eta", handle(e.eta))
	mux.HandleFunc("GET /eta/{$}", handle(e.eta))
	mux.HandleFunc("GET /eta/ports", handle(e.ports))
	mux.HandleFunc("GET /eta/ports/{$}", handle(e.ports))
}

func etaQueryFix(ctx context.Context, db *pgxpool.Pool, assetID string) (*etaFix, error) {
	var f etaFix
	err := db.QueryRow(ctx,
		`SELECT g.time, (g.data->>'latitude')::float8 AS lat, (g.data->>'longitude')::float8 AS lon,
		        (g.data->>'speed')::float8 AS speed,
		        (SELECT avg((r.data->>'speed')::float8) FROM ramus_readings r
		         WHERE r.asset_id = $1 AND r.section = 'gps' AND r.time > g.time - interval '6 hours'
		           AND (r.data->>'speed')::float8 >= $2) AS avg,
		        COALESCE(a.name, $1) AS name
		 FROM ramus_readings g LEFT JOIN ramus_assets_v a ON a.asset_id = g.asset_id
		 WHERE g.asset_id = $1 AND g.section = 'gps' AND g.data ? 'latitude' AND g.data ? 'longitude'
		 ORDER BY g.time DESC LIMIT 1`,
		assetID, eta.MinMovingKn,
	).Scan(&f.Time, &f.Lat, &f.Lon, &f.Speed, &f.Avg, &f.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &f, nil
}

func etaQueryPorts(ctx context.Context, db *pgxpool.Pool, contains, prefix string) ([]etaLocalPort, error) {
	rows, err := db.Query(ctx,
		`SELECT name, category, lat, lon, locode FROM ports
		 WHERE name ILIKE $1 OR locode_name ILIKE $1 OR locode ILIKE $2
		 ORDER BY (name ILIKE $2) DESC, category = 'port' DESC, (gfw->>'cell_count')::int DESC, name
		 LIMIT 8`,
		contains, prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []etaLocalPort{}
	for rows.Next() {
		var p etaLocalPort
		if err := rows.Scan(&p.Name, &p.Category, &p.Lat, &p.Lon, &p.Locode); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// etaQuery is String(req.query[key] ?? "") under Express' query parser: repeated keys join with ",".
func etaQuery(q url.Values, key string) (string, bool) {
	v, ok := q[key]
	return strings.Join(v, ","), ok
}

// etaNumber is Number(req.query[key]): NaN when absent.
func etaNumber(q url.Values, key string) float64 {
	s, ok := etaQuery(q, key)
	if !ok {
		return math.NaN()
	}
	return locJSNumber(s)
}

func etaFinite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

type etaAssetJSON struct {
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Lat            float64  `json:"lat"`
	Lon            float64  `json:"lon"`
	PositionTime   string   `json:"positionTime"`
	CurrentSpeed   *float64 `json:"currentSpeed"`
	AverageSpeed6h *float64 `json:"averageSpeed6h"`
}

type etaLatLon struct {
	Lat float64 `json:"lat"`
	Lon float64 `json:"lon"`
}

type etaResponse struct {
	Asset         etaAssetJSON `json:"asset"`
	To            etaLatLon    `json:"to"`
	SpeedKnots    float64      `json:"speedKnots"`
	SpeedSource   string       `json:"speedSource"`
	DistanceNm    float64      `json:"distanceNm"`
	DurationHours float64      `json:"durationHours"`
	// ETA is the arrival time, counted from the last position fix.
	ETA      string   `json:"eta"`
	Passages []string `json:"passages"`
	// Method: coastline/depth grid ("detailed"), lanes + grid at both ends ("hybrid"), lanes only.
	Method string `json:"method"`
	// DetailMeters is the grid cell size near the start/end, when the depth grid was used.
	DetailMeters *float64 `json:"detailMeters"`
	DraftMeters  *float64 `json:"draftMeters"`
	Warning      *string  `json:"warning"`
	// RouteCalculatedAt: the route is followed from the asset's position until then + 30 min.
	RouteCalculatedAt string `json:"routeCalculatedAt"`
	// Route and Approach are [lat, lon] lists for the map.
	Route    [][2]float64   `json:"route"`
	Approach [][][2]float64 `json:"approach"`
}

func etaLatLonList(pts []eta.LonLat) [][2]float64 {
	out := make([][2]float64, len(pts))
	for i, p := range pts {
		out[i] = [2]float64{p[1], p[0]}
	}
	return out
}

// GET /eta: route, distance and ETA from the asset's latest position.
func (e *etaAPI) eta(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	assetID, _ := etaQuery(q, "asset")
	toRaw, _ := etaQuery(q, "to")
	parts := strings.Split(toRaw, ",")
	toLat := locJSNumber(parts[0])
	toLon := math.NaN()
	if len(parts) > 1 {
		toLon = locJSNumber(parts[1])
	}
	if assetID == "" {
		return badRequest("asset is required")
	}
	if !etaFinite(toLat) || !etaFinite(toLon) || math.Abs(toLat) > 90 || math.Abs(toLon) > 180 {
		return badRequest("to must be lat,lon")
	}

	fix, err := e.latestFix(r.Context(), assetID)
	if err != nil {
		return err
	}
	if fix == nil {
		return notFound("No position stored for this asset yet")
	}

	asked := etaNumber(q, "speed")
	var speed float64
	var speedSource string
	switch {
	case etaFinite(asked) && asked > 0:
		speed, speedSource = asked, "manual"
	case fix.Speed != nil && *fix.Speed >= eta.MinMovingKn:
		speed, speedSource = *fix.Speed, "current"
	case fix.Avg != nil && *fix.Avg >= eta.MinMovingKn:
		speed, speedSource = *fix.Avg, "average"
	default:
		speed, speedSource = eta.FallbackKn, "default"
	}

	from := eta.LonLat{fix.Lon, fix.Lat}
	to := eta.LonLat{toLon, toLat}
	draft := etaNumber(q, "draft")
	minDepth := 0.0
	if etaFinite(draft) && draft > 0 {
		minDepth = draft
	}
	freshVals := q["fresh"]
	fresh := len(freshVals) == 1 && freshVals[0] == "1"
	plan, calculatedAt, err := e.route(r.Context(), assetID, from, to, minDepth, fresh)
	if err != nil {
		var ee *eta.Error
		if errors.As(err, &ee) {
			return httpError(ee.Status, "%s", ee.Message)
		}
		return err
	}

	distanceNm := eta.LineNm(plan.Path)
	for _, leg := range plan.Approach {
		distanceNm += eta.LineNm(leg)
	}
	hours := distanceNm / speed
	arrival := time.UnixMilli(int64(math.Trunc(float64(fix.Time.UnixMilli()) + hours*3_600_000)))

	approach := make([][][2]float64, len(plan.Approach))
	for i, leg := range plan.Approach {
		approach[i] = etaLatLonList(leg)
	}
	var draftMeters *float64
	if minDepth != 0 {
		draftMeters = &minDepth
	}
	passages := plan.Passages
	if passages == nil {
		passages = []string{}
	}
	writeJSON(w, http.StatusOK, etaResponse{
		Asset: etaAssetJSON{
			ID: assetID, Name: fix.Name, Lat: fix.Lat, Lon: fix.Lon,
			PositionTime: jsISO(fix.Time), CurrentSpeed: fix.Speed, AverageSpeed6h: fix.Avg,
		},
		To:                etaLatLon{toLat, toLon},
		SpeedKnots:        geo.JSRound(speed*10) / 10,
		SpeedSource:       speedSource,
		DistanceNm:        geo.JSRound(distanceNm*10) / 10,
		DurationHours:     geo.JSRound(hours*100) / 100,
		ETA:               jsISO(arrival),
		Passages:          passages,
		Method:            plan.Method,
		DetailMeters:      plan.DetailMeters,
		DraftMeters:       draftMeters,
		Warning:           plan.Warning,
		RouteCalculatedAt: jsISO(calculatedAt),
		Route:             etaLatLonList(plan.Path),
		Approach:          approach,
	})
	return nil
}

type etaImportedPort struct {
	Code     string  `json:"code"`
	Name     string  `json:"name"`
	Country  string  `json:"country"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
	Category string  `json:"category"`
}

type etaWorldPort struct {
	Code    string  `json:"code"`
	Name    string  `json:"name"`
	Country string  `json:"country"`
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
}

// GET /eta/ports?q=: the imported ports & anchorages (Ports layer) first, then the world port list.
func (e *etaAPI) ports(w http.ResponseWriter, r *http.Request) error {
	raw, _ := etaQuery(r.URL.Query(), "q")
	q := strings.ToLower(strings.TrimSpace(raw))
	if len(utf16.Encode([]rune(q))) < 2 {
		writeJSON(w, http.StatusOK, []any{})
		return nil
	}
	// Imported zones: their centre is where ships actually anchor, so they make good destinations.
	esc := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) // typed % and _ are plain characters
	local, err := e.localPorts(r.Context(), "%"+esc+"%", esc+"%")
	if err != nil {
		return err
	}
	out := make([]any, 0, 10)
	seen := map[string]bool{}
	for _, p := range local {
		code := ""
		if p.Locode != nil {
			code = *p.Locode
		}
		if code != "" {
			seen[code] = true
		}
		out = append(out, etaImportedPort{Code: code, Name: p.Name, Country: "ID", Lat: p.Lat, Lon: p.Lon, Category: p.Category})
	}

	type ranked struct {
		searoute.PortEntry
		rank float64
	}
	var world []ranked
	for _, p := range searoute.PortList() {
		name := strings.ToLower(p.Name)
		code := strings.ToLower(p.Code)
		if !strings.Contains(name, q) && !strings.HasPrefix(code, q) {
			continue
		}
		rank := 1.0
		if strings.HasPrefix(name, q) || code == q {
			rank = 0
		}
		if !strings.HasPrefix(p.Code, "ID") {
			rank += 0.5
		}
		world = append(world, ranked{p, rank})
	}
	col := collate.New(language.Und) // localeCompare
	sort.SliceStable(world, func(i, j int) bool {
		if world[i].rank != world[j].rank {
			return world[i].rank < world[j].rank
		}
		return col.CompareString(world[i].Name, world[j].Name) < 0
	})
	limit := max(3, 10-len(local))
	n := 0
	for _, p := range world {
		if n >= limit {
			break
		}
		if seen[p.Code] { // already listed from the imported ports
			continue
		}
		out = append(out, etaWorldPort{Code: p.Code, Name: p.Name, Country: p.Country, Lat: p.Coordinates[1], Lon: p.Coordinates[0]})
		n++
	}
	writeJSON(w, http.StatusOK, out)
	return nil
}
