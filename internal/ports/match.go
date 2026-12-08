package ports

// Zones from GFW cells and their matching against the World Port Index and UN/LOCODE
// (the pure part of server/src/ports/import.ts).

import (
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"golang.org/x/text/collate"
	"golang.org/x/text/language"
	"golang.org/x/text/unicode/norm"

	"openmeteo-server/internal/geo"
)

const (
	clusterKm    = 4.0  // cells closer than this (chained) form one zone
	marginKm     = 0.6  // outline margin around the cell centres
	wpiNameKm    = 25.0 //
	wpiNearKm    = 8.0  //
	locodeNameKm = 40.0 // UN/LOCODE coordinates are rounded to 1′ and often the town, not the harbour
	locodeNearKm = 10.0 //
)

// stop words left out of names for matching.
var stop = map[string]bool{"PORT": true, "PELABUHAN": true, "PEL": true, "HARBOR": true, "HARBOUR": true,
	"ANCHORAGE": true, "ANCH": true, "OFFSHORE": true, "PP": true, "PPI": true, "PPN": true, "PPS": true,
	"ISLAND": true, "INDONESIA": true}

var (
	bracketsRE  = regexp.MustCompile(`\(.*?\)`)
	tgRE        = regexp.MustCompile(`\bTG\.?[` + jsSpace + `]`)
	nonTokenRE  = regexp.MustCompile(`[^A-Z0-9]+`)
	sublabelRE  = regexp.MustCompile(`(?i)[` + jsSpace + `,]+INDONESIA$`)
	placeholder = regexp.MustCompile(`(?i)^[A-Z]{3}-\d+$`) // GFW's name for a port it couldn't name: IDN-204
	titleRE     = regexp.MustCompile(`(^|[` + jsSpace + `\-(/.])([a-z])`)
	anchNamedRE = regexp.MustCompile(`(?i)\bANCH|ANCHORAGE|OFFSHORE\b`)
)

// locodeName drops the island after a comma and old spellings in brackets: "Cilacap (Tjilatjap)".
func locodeName(n string) string {
	first, _, _ := strings.Cut(n, ",")
	return bracketsRE.ReplaceAllString(first, " ")
}

// scorer compares names; it caches the tokens of each name (the TS recomputes them).
type scorer struct{ cache map[string][]string }

func newScorer() *scorer { return &scorer{cache: map[string][]string{}} }

// Tokens are the words of a name for matching: no accents, upper case, TG. → TANJUNG, no stop words.
func Tokens(name string) []string {
	var b strings.Builder
	for _, r := range norm.NFD.String(name) {
		if r >= 0x300 && r <= 0x36f {
			continue
		}
		b.WriteRune(r)
	}
	s := jsUpper(b.String())
	s = tgRE.ReplaceAllString(s, "TANJUNG ")
	s = nonTokenRE.ReplaceAllString(s, " ")
	out := []string{}
	for _, t := range strings.Split(s, " ") {
		if t != "" && !stop[t] {
			out = append(out, t)
		}
	}
	return out
}

func (sc *scorer) tokens(name string) []string {
	if t, ok := sc.cache[name]; ok {
		return t
	}
	t := Tokens(name)
	sc.cache[name] = t
	return t
}

// NameScore: 1 = same name, 0.8 = one name is part of the other, else the share of words in common.
func NameScore(a, b string) float64 { return newScorer().score(a, b) }

func (sc *scorer) score(a, b string) float64 {
	ta, tb := sc.tokens(a), sc.tokens(b)
	if len(ta) == 0 || len(tb) == 0 {
		return 0
	}
	if strings.Join(ta, " ") == strings.Join(tb, " ") {
		return 1
	}
	sa, sb := map[string]bool{}, map[string]bool{}
	for _, t := range ta {
		sa[t] = true
	}
	for _, t := range tb {
		sb[t] = true
	}
	common := 0
	for t := range sa {
		if sb[t] {
			common++
		}
	}
	if common == len(sa) || common == len(sb) {
		return 0.8
	}
	union := map[string]bool{}
	for _, t := range ta {
		union[t] = true
	}
	for _, t := range tb {
		union[t] = true
	}
	return float64(common) / float64(len(union))
}

// TitleCase: "TANJUNG PRIOK" → "Tanjung Priok" (names already in mixed case are kept).
func TitleCase(s string) string {
	if s != jsUpper(s) {
		return s
	}
	return titleRE.ReplaceAllStringFunc(strings.ToLower(s), func(m string) string {
		return m[:len(m)-1] + strings.ToUpper(m[len(m)-1:])
	})
}

// Zone is a group of same-named cells lying close together.
type Zone struct {
	Key      string
	Name     string
	Label    string
	Sublabel string
	Cells    []GfwAnchorage
	Centre   geo.LatLon
}

// localeCompare approximates String.prototype.localeCompare (ICU root collation) with x/text/collate.
type localeCompare struct{ c *collate.Collator }

func newLocaleCompare(numeric bool) localeCompare {
	if numeric {
		return localeCompare{collate.New(language.Und, collate.Numeric)}
	}
	return localeCompare{collate.New(language.Und)}
}

func (l localeCompare) cmp(a, b string) int { return l.c.CompareString(a, b) }

// BuildZones groups cells by name, then splits each group where its cells lie apart (chains of cells
// within 4 km). The cells' sublabels are cleaned in place (", INDONESIA" dropped, placeholder labels
// replaced), as in the TS.
func BuildZones(cells []GfwAnchorage) []*Zone {
	lc := newLocaleCompare(false)
	type group struct{ cells []*GfwAnchorage }
	byName := map[string]*group{}
	var order []string
	for i := range cells {
		c := &cells[i]
		c.Sublabel = jsTrim(sublabelRE.ReplaceAllString(c.Sublabel, ""))
		if placeholder.MatchString(c.Label) && c.Sublabel != "" {
			c.Label = c.Sublabel // GFW couldn't name the port (IDN-204): use the anchorage's name
			c.Sublabel = ""
		}
		if jsUpper(c.Sublabel) == jsUpper(c.Label) {
			c.Sublabel = ""
		}
		k := c.Label + "\x00" + c.Sublabel
		g, ok := byName[k]
		if !ok {
			g = &group{}
			byName[k] = g
			order = append(order, k)
		}
		g.cells = append(g.cells, c)
	}
	zones := []*Zone{}
	for _, k := range order {
		grp := byName[k].cells
		sort.SliceStable(grp, func(i, j int) bool { return lc.cmp(grp[i].S2ID, grp[j].S2ID) < 0 })
		seen := make([]bool, len(grp))
		var clusters [][]*GfwAnchorage
		for i := range grp {
			if seen[i] {
				continue
			}
			seen[i] = true
			cl := []*GfwAnchorage{grp[i]}
			for q := 0; q < len(cl); q++ {
				for j := range grp {
					if !seen[j] && geo.KmLatLon(geo.LatLon{cl[q].Lat, cl[q].Lon}, geo.LatLon{grp[j].Lat, grp[j].Lon}) <= clusterKm {
						seen[j] = true
						cl = append(cl, grp[j])
					}
				}
			}
			clusters = append(clusters, cl)
		}
		sort.SliceStable(clusters, func(i, j int) bool {
			a, b := clusters[i], clusters[j]
			if len(a) != len(b) {
				return len(a) > len(b)
			}
			return lc.cmp(a[0].S2ID, b[0].S2ID) < 0
		})
		for i, cl := range clusters {
			label, sublabel, iso3 := cl[0].Label, cl[0].Sublabel, cl[0].ISO3
			// Busy cells count more for the zone's centre (where the marker goes).
			sw, slat, slon := 0.0, 0.0, 0.0
			w := make([]float64, len(cl))
			for k, c := range cl {
				w[k] = 1
				if c.TotalVisits != nil {
					w[k] = math.Max(1, *c.TotalVisits)
				}
				sw += w[k]
			}
			for k, c := range cl {
				slat += c.Lat * w[k]
			}
			for k, c := range cl {
				slon += c.Lon * w[k]
			}
			name := TitleCase(label)
			if sublabel != "" {
				name = TitleCase(label) + " – " + TitleCase(sublabel)
			}
			zc := make([]GfwAnchorage, len(cl))
			for k, c := range cl {
				zc[k] = *c
			}
			zones = append(zones, &Zone{
				Key:      "gfw:" + iso3 + ":" + label + ":" + sublabel + ":" + strconv.Itoa(i+1),
				Name:     name,
				Label:    label,
				Sublabel: sublabel,
				Cells:    zc,
				Centre:   geo.LatLon{slat / sw, slon / sw},
			})
		}
	}
	// The same name more than once (a port in several pieces): number them, biggest first.
	byLabel := map[string][]*Zone{}
	var labels []string
	for _, z := range zones {
		if _, ok := byLabel[z.Name]; !ok {
			labels = append(labels, z.Name)
		}
		byLabel[z.Name] = append(byLabel[z.Name], z)
	}
	for _, n := range labels {
		list := byLabel[n]
		if len(list) < 2 {
			continue
		}
		sort.SliceStable(list, func(i, j int) bool { return len(list[i].Cells) > len(list[j].Cells) })
		for i, z := range list {
			z.Name = z.Name + " (" + strconv.Itoa(i+1) + ")"
		}
	}
	return zones
}

// Outline is the zone's outline: the hull around its cells plus a 0.6 km margin, as [lat, lon].
func (z *Zone) Outline() []geo.LatLon {
	pts := make([]geo.LatLon, len(z.Cells))
	for i, c := range z.Cells {
		pts[i] = geo.LatLon{c.Lat, c.Lon}
	}
	return geo.Outline(pts, marginKm)
}

type wpiMatch struct {
	port *WpiPort
	how  string // name | nearest
}

func (sc *scorer) matchWpi(z *Zone, wpi []WpiPort) *wpiMatch {
	var best, nearest *WpiPort
	var bestScore, bestD, nearestD float64
	for i := range wpi {
		p := &wpi[i]
		d := geo.KmLatLon(z.Centre, geo.LatLon{p.Lat, p.Lon})
		if d > wpiNameKm {
			continue
		}
		s := sc.score(z.Label, p.Name)
		if alt := p.altName(); p.AltName != nil && p.AltName != false && p.AltName != 0.0 && alt != "" {
			s = math.Max(s, sc.score(z.Label, alt))
		}
		if z.Sublabel != "" {
			s = math.Max(s, sc.score(z.Sublabel, p.Name))
		}
		if s >= 0.5 && (best == nil || s > bestScore || (s == bestScore && d < bestD)) {
			best, bestScore, bestD = p, s, d
		}
		if d <= wpiNearKm && (nearest == nil || d < nearestD) {
			nearest, nearestD = p, d
		}
	}
	if best != nil {
		return &wpiMatch{best, "name"}
	}
	if nearest != nil {
		return &wpiMatch{nearest, "nearest"}
	}
	return nil
}

type locodeMatch struct {
	loc *Locode
	how string // name | nearest
}

func (sc *scorer) matchLocode(z *Zone, list []Locode) *locodeMatch {
	// The anchorage's own name first (Batam – Sekupang → Sekupang), then the port's.
	for _, name := range []string{z.Sublabel, z.Label} {
		if name == "" {
			continue
		}
		var best *Locode
		var bestScore, bestD float64
		type cand struct {
			loc   *Locode
			score float64
		}
		var noCoords []cand
		for i := range list {
			l := &list[i]
			s := sc.score(name, locodeName(l.Name))
			if s < 0.6 {
				continue
			}
			// A port-function entry wins a tie with a town of the same name.
			sco := s
			if l.IsPort {
				sco = s + 0.05
			}
			if l.Lat == nil || l.Lon == nil {
				if l.IsPort && s >= 0.8 {
					noCoords = append(noCoords, cand{l, sco})
				}
				continue
			}
			d := geo.KmLatLon(z.Centre, geo.LatLon{*l.Lat, *l.Lon})
			if d <= locodeNameKm && (best == nil || sco > bestScore || (sco == bestScore && d < bestD)) {
				best, bestScore, bestD = l, sco, d
			}
		}
		if best != nil {
			return &locodeMatch{best, "name"}
		}
		// Many entries have no coordinates: take the port of that name if there's only one.
		top := math.Inf(-1)
		for _, c := range noCoords {
			top = math.Max(top, c.score)
		}
		var tops []cand
		for _, c := range noCoords {
			if c.score == top {
				tops = append(tops, c)
			}
		}
		if len(tops) == 1 {
			return &locodeMatch{tops[0].loc, "name"}
		}
	}
	var nearest *Locode
	var nearestD float64
	for i := range list {
		l := &list[i]
		if !l.IsPort || l.Lat == nil || l.Lon == nil {
			continue
		}
		d := geo.KmLatLon(z.Centre, geo.LatLon{*l.Lat, *l.Lon})
		if d <= locodeNearKm && (nearest == nil || d < nearestD) {
			nearest, nearestD = l, d
		}
	}
	if nearest != nil {
		return &locodeMatch{nearest, "nearest"}
	}
	return nil
}

// Classified is what the import stores for a zone besides its cells and outline.
type Classified struct {
	Category    string   // port | anchorage
	Locode      *string  // UN/LOCODE
	LocodeName  *string  // its UN/LOCODE entry's name
	LocodeMatch *string  // wpi | name | nearest
	Wpi         *WpiPort // matched World Port Index entry
	WpiMatch    *string  // name | nearest
}

// classify matches a zone against the WPI and UN/LOCODE and decides whether it is a port: a "port"
// matches a WPI port, a UN/LOCODE port or a KKP fisheries port and isn't named as an anchorage.
func (sc *scorer) classify(z *Zone, wpi []WpiPort, locodes []Locode) Classified {
	var out Classified
	var w *wpiMatch
	if len(wpi) > 0 {
		w = sc.matchWpi(z, wpi)
	}
	var lc *locodeMatch
	if w == nil || w.port.Locode == nil {
		lc = sc.matchLocode(z, locodes)
	}
	switch {
	case w != nil && w.port.Locode != nil:
		out.Locode = w.port.Locode
		s := "wpi"
		out.LocodeMatch = &s
	case lc != nil:
		code := lc.loc.Code
		out.Locode = &code
		how := lc.how
		out.LocodeMatch = &how
	}
	var entry *Locode
	if out.Locode != nil {
		for i := range locodes {
			if locodes[i].Code == *out.Locode {
				entry = &locodes[i]
				break
			}
		}
	}
	if entry != nil {
		n := entry.Name
		out.LocodeName = &n
	}
	if w != nil {
		out.Wpi = w.port
		how := w.how
		out.WpiMatch = &how
	}
	named := anchNamedRE.MatchString(z.Label + " " + z.Sublabel)
	isKkp := false
	for _, c := range z.Cells {
		if c.LabelSource != nil && jsUpper(*c.LabelSource) == "KKP" {
			isKkp = true
			break
		}
	}
	out.Category = "anchorage"
	if !named && (w != nil || (entry != nil && entry.IsPort) || isKkp) {
		out.Category = "port"
	}
	return out
}
