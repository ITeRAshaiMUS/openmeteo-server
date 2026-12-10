package handlers

// Ports & anchorages layer (port of server/src/ports/routes.ts): imported from Global Fishing Watch,
// tagged with UN/LOCODE and the World Port Index. Routes: GET /ports, GET /ports/{id},
// POST /ports/{id}/zone.

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/sync/errgroup"

	"openmeteo-server/internal/ports"
	"openmeteo-server/internal/readstore"
)

// RegisterPorts registers the ports routes on mux.
func RegisterPorts(mux *http.ServeMux, db *pgxpool.Pool) {
	p := &portsAPI{db: db}
	mux.HandleFunc("GET /ports", handle(p.list))
	mux.HandleFunc("GET /ports/{$}", handle(p.list))
	mux.HandleFunc("GET /ports/{id}", handle(p.get))
	mux.HandleFunc("POST /ports/{id}/zone", handle(p.zone))
}

type portsAPI struct{ db *pgxpool.Pool }

// portsWpiField is one WPI field shown in the popup: label, column names in the CSV and JSON
// releases, unit.
type portsWpiField struct {
	group, label string
	keys         []string
	unit         string
	size         bool
}

var portsWpiFields = []portsWpiField{
	{group: "Harbour", label: "Region", keys: []string{"Region Name", "regionName"}},
	{group: "Harbour", label: "Water body", keys: []string{"World Water Body", "dodWaterBody"}},
	{group: "Harbour", label: "Harbour size", keys: []string{"Harbor Size", "harborSize"}, size: true},
	{group: "Harbour", label: "Harbour type", keys: []string{"Harbor Type", "harborType"}},
	{group: "Harbour", label: "Harbour use", keys: []string{"Harbor Use", "harborUse"}},
	{group: "Harbour", label: "Shelter", keys: []string{"Shelter Afforded", "shelter"}},
	{group: "Depths & limits", label: "Channel depth", keys: []string{"Channel Depth (m)", "chDepth", "channelDepth"}, unit: "m"},
	{group: "Depths & limits", label: "Anchorage depth", keys: []string{"Anchorage Depth (m)", "anDepth", "anchorageDepth"}, unit: "m"},
	{group: "Depths & limits", label: "Cargo pier depth", keys: []string{"Cargo Pier Depth (m)", "cpDepth", "cargoPierDepth"}, unit: "m"},
	{group: "Depths & limits", label: "Oil terminal depth", keys: []string{"Oil Terminal Depth (m)", "otDepth", "oilTerminalDepth"}, unit: "m"},
	{group: "Depths & limits", label: "LNG terminal depth", keys: []string{"Liquified Natural Gas Terminal Depth (m)", "lngTerminalDepth"}, unit: "m"},
	{group: "Depths & limits", label: "Tidal range", keys: []string{"Tidal Range (m)", "tide", "tidalRange"}, unit: "m"},
	{group: "Depths & limits", label: "Max vessel length", keys: []string{"Maximum Vessel Length (m)", "maxVesselLength"}, unit: "m"},
	{group: "Depths & limits", label: "Max vessel beam", keys: []string{"Maximum Vessel Beam (m)", "maxVesselBeam"}, unit: "m"},
	{group: "Depths & limits", label: "Max vessel draft", keys: []string{"Maximum Vessel Draft (m)", "maxVesselDraft"}, unit: "m"},
	{group: "Services", label: "Pilotage compulsory", keys: []string{"Pilotage - Compulsory", "ptCompulsory", "pilotageCompulsory"}},
	{group: "Services", label: "Pilotage available", keys: []string{"Pilotage - Available", "ptAvailable", "pilotageAvailable"}},
	{group: "Services", label: "Tugs", keys: []string{"Tugs - Assistance", "tugsAssist", "tugsAssistance"}},
	{group: "Services", label: "Fuel oil", keys: []string{"Supplies - Fuel Oil", "suFuel", "suppliesFuelOil"}},
	{group: "Services", label: "Diesel", keys: []string{"Supplies - Diesel Oil", "suDiesel", "suppliesDieselOil"}},
	{group: "Services", label: "Drinking water", keys: []string{"Supplies - Potable Water", "suWater", "suppliesPotableWater"}},
	{group: "Services", label: "Provisions", keys: []string{"Supplies - Provisions", "suProvisions", "suppliesProvisions"}},
	{group: "Services", label: "Repairs", keys: []string{"Repairs", "repairCode"}},
	{group: "Services", label: "Dry dock", keys: []string{"Dry Dock", "drydock", "dryDock"}},
	{group: "Services", label: "Medical", keys: []string{"Medical Facilities", "medFacilities"}},
	{group: "Services", label: "Garbage disposal", keys: []string{"Garbage Disposal", "garbageDisposal"}},
	{group: "Services", label: "Railway", keys: []string{"Railway", "railway"}},
	{group: "Reference", label: "Sailing directions", keys: []string{"Sailing Direction or Publication", "publicationNumber"}},
	{group: "Reference", label: "Chart", keys: []string{"Standard Nautical Chart", "chartNumber"}},
}

var portsSize = map[string]string{"L": "Large", "M": "Medium", "S": "Small", "V": "Very small"}
var portsYNU = map[string]string{"Y": "Yes", "N": "No", "U": "Unknown"}
var portsNumRE = regexp.MustCompile(`^-?\d+(\.\d+)?$`)

type portsWpiItem struct {
	Group string `json:"group"`
	Label string `json:"label"`
	Value string `json:"value"`
}

// portsJSString is String(v) for a decoded jsonb value.
func portsJSString(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case float64:
		return portsNumString(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if e != nil {
				parts[i] = portsJSString(e)
			}
		}
		return strings.Join(parts, ",")
	case map[string]any:
		return "[object Object]"
	}
	return ""
}

// portsNumString is String(number).
func portsNumString(f float64) string {
	if f == 0 {
		return "0"
	}
	if a := math.Abs(f); a >= 1e21 || a < 1e-6 {
		s := strconv.FormatFloat(f, 'e', -1, 64)
		mant, exp, _ := strings.Cut(s, "e")
		digits := strings.TrimLeft(exp[1:], "0")
		return mant + "e" + exp[:1] + digits
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// portsWpiSummary is the popup's WPI section: known fields in order, codes spelled out.
func portsWpiSummary(raw any) []portsWpiItem {
	out := []portsWpiItem{}
	obj, ok := raw.(map[string]any)
	if !ok {
		return out
	}
	// Object.entries order of a parsed jsonb object: shorter keys first, then bytewise (jsonb's
	// storage order); later keys win when two normalise alike.
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if len(keys[i]) != len(keys[j]) {
			return len(keys[i]) < len(keys[j])
		}
		return keys[i] < keys[j]
	})
	byKey := map[string]any{}
	has := map[string]bool{}
	for _, k := range keys {
		byKey[ports.NormKey(k)] = obj[k]
		has[ports.NormKey(k)] = true
	}
	for _, f := range portsWpiFields {
		var v any
		found := false
		for _, k := range f.keys {
			x := byKey[ports.NormKey(k)]
			if has[ports.NormKey(k)] && x != nil && strings.TrimSpace(portsJSString(x)) != "" {
				v, found = x, true
				break
			}
		}
		if !found {
			continue
		}
		s := strings.TrimSpace(portsJSString(v))
		up := strings.ToUpper(s)
		if f.size {
			if n, ok := portsSize[up]; ok {
				s = n
			}
		} else if n, ok := portsYNU[up]; ok {
			s = n
		}
		if f.unit != "" && portsNumRE.MatchString(s) {
			n, _ := strconv.ParseFloat(s, 64)
			if n == 0 {
				continue // 0 = not given
			}
			s = portsNumString(n) + " " + f.unit
		}
		out = append(out, portsWpiItem{Group: f.group, Label: f.label, Value: s})
	}
	return out
}

// portsKey is a port id as read from a row: int32 from the database, float64 through the Read API.
func portsKey(v any) (int64, bool) {
	switch x := v.(type) {
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		return int64(x), true
	}
	return 0, false
}

// portsFences maps port id → its zone (id, port_id, listed, points) from the backend's geofences.
func portsFences(ctx context.Context, db *pgxpool.Pool) (map[int64]map[string]any, error) {
	rows, err := queryMaps(ctx, db, `SELECT id, port_id, listed, points FROM geofences WHERE port_id IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]map[string]any, len(rows))
	for _, r := range rows {
		if id, ok := portsKey(r["port_id"]); ok {
			out[id] = r
		}
	}
	return out, nil
}

// portsWithFences adds fence_id, listed and ring to each port, null when it has no zone: the old
// ports LEFT JOIN geofences (port_id is unique, so still one row per port, in the same order).
func portsWithFences(ports []map[string]any, fences map[int64]map[string]any) []map[string]any {
	for _, p := range ports {
		p["fence_id"], p["listed"], p["ring"] = nil, nil, nil
		id, ok := portsKey(p["id"])
		if !ok {
			continue
		}
		if f := fences[id]; f != nil {
			p["fence_id"], p["listed"], p["ring"] = f["id"], f["listed"], f["points"]
		}
	}
	return ports
}

// list: every port/anchorage with its outline, for the map layer.
func (p *portsAPI) list(w http.ResponseWriter, r *http.Request) error {
	var list readstore.PortList
	var fences map[int64]map[string]any
	g, ctx := errgroup.WithContext(r.Context())
	g.Go(func() (err error) {
		list, err = readerFor(p.db).Ports(ctx)
		return err
	})
	g.Go(func() (err error) {
		fences, err = portsFences(ctx, p.db)
		return err
	})
	if err := g.Wait(); err != nil {
		return err
	}
	var lastImport any // null without an import
	if list.LastImport != nil {
		lastImport = list.LastImport
	}
	writeJSON(w, http.StatusOK, map[string]any{"ports": portsWithFences(list.Ports, fences), "lastImport": lastImport})
	return nil
}

// portsID is Number.parseInt(req.params.id, 10): 400 when it isn't a number; an id outside the
// INTEGER range fails in Postgres as it does from node-pg.
func portsID(r *http.Request) (int64, error) {
	id, ok := parseIntPrefix(r.PathValue("id"))
	if !ok {
		return 0, badRequest("Invalid id")
	}
	if id > math.MaxInt32 || id < math.MinInt32 {
		return 0, httpError(http.StatusInternalServerError, `value "%d" is out of range for type integer`, id)
	}
	return id, nil
}

// get: one port with its GFW, UN/LOCODE and WPI details.
func (p *portsAPI) get(w http.ResponseWriter, r *http.Request) error {
	id, err := portsID(r)
	if err != nil {
		return err
	}
	row, err := readerFor(p.db).Port(r.Context(), id)
	if err != nil {
		return err
	}
	if row == nil {
		return notFound("Port not found")
	}
	fence, err := queryMap(r.Context(), p.db, `SELECT id, listed FROM geofences WHERE port_id = $1`, id)
	if err != nil {
		return err
	}
	row["fence_id"], row["listed"] = nil, nil // as from ports LEFT JOIN geofences
	if fence != nil {
		row["fence_id"], row["listed"] = fence["id"], fence["listed"]
	}
	row["wpi_summary"] = portsWpiSummary(row["wpi"])
	writeJSON(w, http.StatusOK, row)
	return nil
}

// zone: add the port's zone to your Geofences (monitored like your own zones).
func (p *portsAPI) zone(w http.ResponseWriter, r *http.Request) error {
	id, err := portsID(r)
	if err != nil {
		return err
	}
	row, err := queryMap(r.Context(), p.db,
		`UPDATE geofences SET listed = true, notify = CASE WHEN listed THEN notify ELSE true END, updated_at = now()
		 WHERE port_id = $1 RETURNING *`, id)
	if err != nil {
		return err
	}
	if row == nil {
		return notFound("Port not found")
	}
	writeJSON(w, http.StatusOK, row)
	return nil
}
