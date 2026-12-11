package handlers

// Sea route and ETA for an asset (port of server/src/ramus/eta.ts; /api/eta → /eta):
//
//	GET /eta?asset=<id>&to=<lat>,<lon>[&speed=<knots>][&draft=<metres>][&fresh=1]
//	GET /eta/ports?q=<text>   (destination search: imported ports & anchorages, then ~1,600 world ports)
//	GET /eta/accuracy?route=&asset=&since=   (error of the stored predictions per model, after arrival)
//
// The routing itself is internal/eta (depth grid via internal/waterrouter, shipping lanes via
// internal/searoute). Speed: the one given, else the asset's current speed over ground, else its
// average moving speed over the last 6 hours, else 10 kn.
//
// The learned ETA (internal/etalearn) comes alongside as "learned", when past voyages give the
// asset enough to go on; it does not change the other fields.

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/text/collate"
	"golang.org/x/text/language"

	"openmeteo-server/internal/eta"
	"openmeteo-server/internal/etalearn"
	"openmeteo-server/internal/geo"
	"openmeteo-server/internal/readstore"
	"openmeteo-server/internal/searoute"
)

// etaFix is the latest position, current speed and 6 h average moving speed of an asset.
type etaFix = readstore.EtaFix

// etaLocalPort is an imported port or anchorage matching a destination search.
type etaLocalPort = readstore.EtaPort

type etaAPI struct {
	// latestFix returns nil when the asset has no stored position.
	latestFix  func(ctx context.Context, assetID string) (*etaFix, error)
	localPorts func(ctx context.Context, contains, prefix string) ([]etaLocalPort, error)
	// route is eta.Route (replaceable in tests).
	route func(ctx context.Context, assetID string, from, to eta.LonLat, minDepth float64, fresh bool) (*eta.Plan, time.Time, error)
	// learned is the reader's EtaLearned; nil: no learned ETA.
	learned func(ctx context.Context, assetID string, toLat, toLon float64) (*readstore.EtaLearned, error)
	// accuracy is the reader's EtaAccuracy.
	accuracy func(ctx context.Context, route, assetID string, since time.Time) ([]readstore.EtaAccuracy, error)
}

// RegisterETA registers GET /eta and GET /eta/ports on mux.
func RegisterETA(mux *http.ServeMux, db *pgxpool.Pool) {
	e := &etaAPI{
		latestFix: func(ctx context.Context, id string) (*etaFix, error) {
			return readerFor(db).EtaFix(ctx, id, eta.MinMovingKn)
		},
		localPorts: func(ctx context.Context, c, p string) ([]etaLocalPort, error) {
			return readerFor(db).EtaPorts(ctx, c, p)
		},
		route: eta.Route,
		learned: func(ctx context.Context, id string, lat, lon float64) (*readstore.EtaLearned, error) {
			return readerFor(db).EtaLearned(ctx, id, lat, lon)
		},
		accuracy: func(ctx context.Context, route, id string, since time.Time) ([]readstore.EtaAccuracy, error) {
			return readerFor(db).EtaAccuracy(ctx, route, id, since)
		},
	}
	go searoute.Warm() // parse the lane network now rather than on the first long route
	e.register(mux)
}

func (e *etaAPI) register(mux *http.ServeMux) {
	mux.HandleFunc("GET /eta", handle(e.eta))
	mux.HandleFunc("GET /eta/{$}", handle(e.eta))
	mux.HandleFunc("GET /eta/ports", handle(e.ports))
	mux.HandleFunc("GET /eta/ports/{$}", handle(e.ports))
	mux.HandleFunc("GET /eta/accuracy", handle(e.accuracyReport))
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
	// Learned is the ETA from past voyages; absent when there are too few of them.
	Learned *etaLearnedJSON `json:"learned,omitempty"`
}

// etaLearnedJSON is etalearn.Result for the client. Times as "eta".
type etaLearnedJSON struct {
	ETA      string `json:"eta"` // arrival at the destination zone
	EarlyETA string `json:"earlyEta"`
	LateETA  string `json:"lateEta"`
	// BerthETA is ETA + the port's learned waiting time; nil when the port has too few calls.
	BerthETA        *string  `json:"berthEta"`
	SpeedKnots      float64  `json:"speedKnots"`
	SpeedLowKnots   float64  `json:"speedLowKnots"`
	SpeedHighKnots  float64  `json:"speedHighKnots"`
	Level           string   `json:"level"` // etalearn.Level*
	Samples         int      `json:"samples"`
	Voyages         int      `json:"voyages"`
	PortWaitMinutes *float64 `json:"portWaitMinutes"`
	WaitLevel       *string  `json:"waitLevel"` // port-vessel | port
	Route           *string  `json:"route"`     // "<from key>><to key>"; nil when either is unknown
	FromPort        *string  `json:"fromPort"`
	ToPort          *string  `json:"toPort"`
	DistanceNm      float64  `json:"distanceNm"`
	// DistanceSource: "route" = left along the voyage's reference route, "plan" = this route's distance.
	DistanceSource string `json:"distanceSource"`
}

// etaLearnedFor is the learned ETA from l and the planned distance, nil when Predict has none.
func etaLearnedFor(assetID string, fix *etaFix, l *readstore.EtaLearned, planNm float64) *etaLearnedJSON {
	dist, source := planNm, "plan"
	if l.DistToGoNm != nil {
		dist, source = *l.DistToGoNm, "route"
	}
	in := etalearn.Input{AssetID: assetID, Route: l.Route, DistToGoNm: dist, At: fix.Time, WaveM: l.WaveM, WindHeadKn: l.WindHeadKn}
	if l.ToPort != nil {
		in.ToPortKey = l.ToPort.Key
	}
	res := etalearn.Predict(in, l.Tables())
	if res == nil {
		return nil
	}
	round1 := func(f float64) float64 { return geo.JSRound(f*10) / 10 }
	out := &etaLearnedJSON{
		ETA: jsISO(res.ETA), EarlyETA: jsISO(res.EarlyETA), LateETA: jsISO(res.LateETA),
		SpeedKnots: round1(res.SpeedKn), SpeedLowKnots: round1(res.SpeedLowKn), SpeedHighKnots: round1(res.SpeedHighKn),
		Level: res.Level, Samples: res.Samples, Voyages: res.Voyages,
		DistanceNm: round1(dist), DistanceSource: source,
	}
	if res.BerthETA != nil {
		b := jsISO(*res.BerthETA)
		out.BerthETA = &b
	}
	if res.WaitMin != nil {
		m := geo.JSRound(*res.WaitMin)
		out.PortWaitMinutes = &m
		out.WaitLevel = &res.WaitLevel
	}
	if l.Route != "" {
		out.Route = &l.Route
	}
	if l.Underway != nil && l.Underway.FromName != "" {
		out.FromPort = &l.Underway.FromName
	}
	if l.ToPort != nil {
		out.ToPort = &l.ToPort.Name
	}
	return out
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
	// The learned ETA's reads run while the route is worked out.
	type learnedRead struct {
		l   *readstore.EtaLearned
		err error
	}
	var learnedCh chan learnedRead
	if e.learned != nil {
		learnedCh = make(chan learnedRead, 1)
		go func() {
			l, err := e.learned(r.Context(), assetID, toLat, toLon)
			learnedCh <- learnedRead{l, err}
		}()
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
	var learned *etaLearnedJSON
	if learnedCh != nil {
		if lr := <-learnedCh; lr.err != nil {
			log.Printf("[eta] learned: %v", lr.err)
		} else if lr.l != nil {
			learned = etaLearnedFor(assetID, fix, lr.l, distanceNm)
		}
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
		Learned:           learned,
	})
	return nil
}

// GET /eta/accuracy?route=&asset=&since=: per model, how far the predictions of arrived voyages
// were off. since is RFC 3339 or YYYY-MM-DD (UTC); without it every prediction counts.
func (e *etaAPI) accuracyReport(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	since, err := voyageTime(r, "since", false)
	if err != nil {
		return err
	}
	var from time.Time
	if since != nil {
		from = *since
	}
	list, err := e.accuracy(r.Context(), strings.TrimSpace(q.Get("route")), strings.TrimSpace(q.Get("asset")), from)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, list)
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
