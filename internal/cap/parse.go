package cap

// Generic CAP 1.2 parsing (port of cap/parse.ts).
//
// Turns any CAP <alert> (standalone document, or embedded in an RSS/Atom item like GDACS does)
// into one normalised record, and reads RSS/Atom feed indexes into items that either embed an
// alert or link to one.

import (
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LngLat is a GeoJSON position [lon, lat].
type LngLat = [2]float64

// Geometry is a GeoJSON MultiPolygon: polygons → rings → [lon, lat].
type Geometry struct {
	Type        string       `json:"type"`
	Coordinates [][][]LngLat `json:"coordinates"`
}

type Reference struct {
	Sender     string `json:"sender"`
	Identifier string `json:"identifier"`
}

type Geocode struct {
	ValueName string `json:"valueName"`
	Value     string `json:"value"`
}

// NormalizedAlert is one CAP alert. Optional text fields use "" for null (the TS text() helper
// never yields an empty string).
type NormalizedAlert struct {
	Identifier  string
	Sender      string
	Sent        time.Time
	Status      string // Actual | Exercise | System | Test | Draft
	MsgType     string // Alert | Update | Cancel | Ack | Error
	Scope       string
	References  []Reference
	Language    string
	Categories  []string
	Event       string
	Urgency     string
	Severity    string
	Certainty   string
	Headline    string
	Description string
	Instruction string
	Web         string
	SenderName  string
	Onset       *time.Time
	Effective   *time.Time
	Expires     *time.Time
	AreaDesc    string
	Geometry    *Geometry
	BBox        *[4]float64 // west, south, east, north
	Geocodes    []Geocode
	Parameters  map[string]string
}

// FeedItem is one RSS item / Atom entry.
type FeedItem struct {
	Embedded  *Node      // full CAP <alert> embedded in the item (e.g. GDACS), if any
	Links     []string   // link(s) to the CAP document, best first
	Published *time.Time // when the item was published/updated (used to skip old backlog)
	Title     string
}

// --- Helpers ---------------------------------------------------------------

// jsNumber mirrors Number(s) for the strings found in CAP coordinates.
func jsNumber(s string) float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return math.NaN()
	}
	return f
}

func finite(f float64) bool { return !math.IsNaN(f) && !math.IsInf(f, 0) }

// ParsePolygon: CAP polygon "lat,lon lat,lon …" → GeoJSON ring [[lon,lat]…] (closed); nil if < 3 points.
func ParsePolygon(s string) []LngLat {
	var ring []LngLat
	for _, pair := range strings.Fields(s) {
		parts := strings.Split(pair, ",")
		if len(parts) < 2 {
			continue
		}
		lat, lon := jsNumber(parts[0]), jsNumber(parts[1])
		if !finite(lat) || !finite(lon) || math.Abs(lat) > 90 || math.Abs(lon) > 180 {
			continue
		}
		ring = append(ring, LngLat{lon, lat})
	}
	if len(ring) < 3 {
		return nil
	}
	if f, l := ring[0], ring[len(ring)-1]; f != l {
		ring = append(ring, f)
	}
	return ring
}

var circleRE = regexp.MustCompile(`^(-?[\d.]+),(-?[\d.]+)\s+([\d.]+)$`)

func round5(f float64) float64 {
	r, _ := strconv.ParseFloat(strconv.FormatFloat(f, 'f', 5, 64), 64)
	return r
}

// ParseCircle: CAP circle "lat,lon radiusKm" → approximate 48-segment polygon ring (49 points, closed).
func ParseCircle(s string) []LngLat {
	m := circleRE.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return nil
	}
	lat, lon, r := jsNumber(m[1]), jsNumber(m[2]), jsNumber(m[3])
	if !finite(lat) || !finite(lon) || !(r >= 0) {
		return nil
	}
	radiusKm := math.Max(r, 0.5) // CAP allows radius 0 (a point); show a small disc
	dLat := radiusKm / 111.32
	dLon := radiusKm / (111.32 * math.Max(0.05, math.Cos(lat*math.Pi/180)))
	ring := make([]LngLat, 0, 49)
	for i := 0; i <= 48; i++ {
		a := float64(i) / 48 * 2 * math.Pi
		ring = append(ring, LngLat{round5(lon + dLon*math.Cos(a)), round5(lat + dLat*math.Sin(a))})
	}
	return ring
}

// BBoxOf returns [west, south, east, north] of a geometry.
func BBoxOf(g *Geometry) [4]float64 {
	w, s, e, n := math.Inf(1), math.Inf(1), math.Inf(-1), math.Inf(-1)
	for _, poly := range g.Coordinates {
		for _, ring := range poly {
			for _, p := range ring {
				lon, lat := p[0], p[1]
				if lon < w {
					w = lon
				}
				if lon > e {
					e = lon
				}
				if lat < s {
					s = lat
				}
				if lat > n {
					n = lat
				}
			}
		}
	}
	return [4]float64{w, s, e, n}
}

// parseReferences: "sender,identifier,sent sender,identifier,sent" → references.
func parseReferences(s string) []Reference {
	out := []Reference{}
	for _, t := range strings.Fields(s) {
		p := strings.Split(t, ",")
		if len(p) >= 2 {
			out = append(out, Reference{Sender: p[0], Identifier: p[1]})
		}
	}
	return out
}

var enRE = regexp.MustCompile(`(?i)^en\b`)

// pickInfo prefers the English <info> block (CAP alerts can carry one per language).
func pickInfo(infos []*Node) *Node {
	if len(infos) == 0 {
		return nil
	}
	for _, i := range infos {
		if enRE.MatchString(i.ChildText("language")) {
			return i
		}
	}
	for _, i := range infos {
		if i.ChildText("language") == "" {
			return i
		}
	}
	return infos[0]
}

// --- CAP alert --------------------------------------------------------------

// FindAlert returns the <alert> element of a parsed document or item.
func FindAlert(n *Node) *Node { return n.One("alert") }

// NormalizeAlert normalises a parsed CAP <alert>; nil if identifier, sender or sent is missing.
func NormalizeAlert(alert *Node) *NormalizedAlert {
	if alert == nil {
		return nil
	}
	identifier := alert.ChildText("identifier")
	sender := alert.ChildText("sender")
	sent := parseDate(alert.ChildText("sent"))
	if identifier == "" || sender == "" || sent == nil {
		return nil
	}

	info := pickInfo(alert.All("info"))
	var rings [][][]LngLat
	var areaDescs []string
	geocodes := []Geocode{}

	for _, area := range info.All("area") {
		if desc := area.ChildText("areaDesc"); desc != "" {
			areaDescs = append(areaDescs, desc)
		}
		for _, p := range area.All("polygon") {
			if ring := ParsePolygon(p.Text()); ring != nil {
				rings = append(rings, [][]LngLat{ring})
			}
		}
		for _, c := range area.All("circle") {
			if ring := ParseCircle(c.Text()); ring != nil {
				rings = append(rings, [][]LngLat{ring})
			}
		}
		for _, g := range area.All("geocode") {
			valueName, value := g.ChildText("valueName"), g.ChildText("value")
			if valueName != "" && value != "" {
				geocodes = append(geocodes, Geocode{ValueName: valueName, Value: value})
			}
		}
	}

	parameters := map[string]string{}
	for _, p := range info.All("parameter") {
		k, v := p.ChildText("valueName"), p.ChildText("value")
		if k != "" && v != "" {
			parameters[k] = v
		}
	}

	categories := []string{}
	for _, c := range info.All("category") {
		if t := c.Text(); t != "" {
			categories = append(categories, t)
		}
	}

	a := &NormalizedAlert{
		Identifier:  identifier,
		Sender:      sender,
		Sent:        *sent,
		Status:      or(alert.ChildText("status"), "Actual"),
		MsgType:     or(alert.ChildText("msgType"), "Alert"),
		Scope:       alert.ChildText("scope"),
		References:  parseReferences(alert.ChildText("references")),
		Language:    info.ChildText("language"),
		Categories:  categories,
		Event:       info.ChildText("event"),
		Urgency:     info.ChildText("urgency"),
		Severity:    info.ChildText("severity"),
		Certainty:   info.ChildText("certainty"),
		Headline:    info.ChildText("headline"),
		Description: info.ChildText("description"),
		Instruction: info.ChildText("instruction"),
		Web:         info.ChildText("web"),
		SenderName:  info.ChildText("senderName"),
		Onset:       parseDate(info.ChildText("onset")),
		Effective:   parseDate(info.ChildText("effective")),
		Expires:     parseDate(info.ChildText("expires")),
		Geocodes:    geocodes,
		Parameters:  parameters,
	}
	if len(areaDescs) > 0 {
		var uniq []string
		for _, d := range areaDescs {
			if !slices.Contains(uniq, d) {
				uniq = append(uniq, d)
			}
		}
		a.AreaDesc = strings.Join(uniq, "; ")
	}
	if len(rings) > 0 {
		a.Geometry = &Geometry{Type: "MultiPolygon", Coordinates: rings}
		bbox := BBoxOf(a.Geometry)
		a.BBox = &bbox
	}
	return a
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// --- Feed indexes (RSS 2.0 / Atom) --------------------------------------------

// escapedAlertRE spots a CAP alert carried as (HTML-escaped or CDATA) text.
var escapedAlertRE = regexp.MustCompile(`<(?:[\w.-]+:)?alert[\s>]`)

// alertInText parses a CAP alert carried as text inside an item (escaped markup or CDATA), which
// fast-xml-parser leaves as a string. Extension over the TS, which only sees element children.
func alertInText(nodes ...*Node) *Node {
	for _, n := range nodes {
		t := n.Text()
		if t == "" || !escapedAlertRE.MatchString(t) {
			continue
		}
		if doc, err := parseString(stripInvalidXMLChars(t)); err == nil {
			if a := FindAlert(doc); a != nil {
				return a
			}
		}
	}
	return nil
}

// ParseFeed reads an RSS or Atom feed into items. A standalone CAP document becomes one embedded item.
func ParseFeed(doc *Node) []FeedItem {
	// A bare CAP document (some "feeds" are a single alert).
	if bare := FindAlert(doc); bare != nil {
		return []FeedItem{{Embedded: bare, Links: []string{}, Published: parseDate(bare.ChildText("sent"))}}
	}

	if channel := doc.One("rss").One("channel"); channel != nil {
		items := []FeedItem{}
		for _, it := range channel.All("item") {
			var links []string
			for _, l := range it.All("link") {
				href := l.Attr("href")
				if href == "" {
					href = l.Text()
				}
				if href != "" {
					links = append(links, href)
				}
			}
			if enc := it.One("enclosure").Attr("url"); enc != "" {
				links = append([]string{enc}, links...)
			}
			embedded := FindAlert(it)
			if embedded == nil {
				embedded = alertInText(it.One("description"), it.One("encoded"), it.One("content"))
			}
			items = append(items, FeedItem{
				Embedded:  embedded,
				Links:     rankLinks(links),
				Published: firstDate(it.ChildText("pubDate"), it.ChildText("date"), it.ChildText("updated")),
				Title:     it.ChildText("title"),
			})
		}
		return items
	}

	if feed := doc.One("feed"); feed != nil {
		type link struct{ href, typ, rel string }
		score := func(l link) int {
			s := 0
			if capXMLRE.MatchString(l.typ) {
				s += 4
			}
			if capLinkRE.MatchString(l.href) {
				s += 2
			}
			if l.rel == "alternate" {
				s++
			}
			return s
		}
		items := []FeedItem{}
		for _, en := range feed.All("entry") {
			var links []link
			for _, l := range en.All("link") {
				href := l.Attr("href")
				if href == "" {
					href = l.Text()
				}
				if href != "" {
					links = append(links, link{href: href, typ: l.Attr("type"), rel: or(l.Attr("rel"), "alternate")})
				}
			}
			// CAP-specific links first, then alternates.
			slices.SortStableFunc(links, func(a, b link) int { return score(b) - score(a) })
			hrefs := make([]string, len(links))
			for i, l := range links {
				hrefs[i] = l.href
			}
			content := en.One("content")
			embedded := FindAlert(en)
			if embedded == nil && content != nil {
				embedded = FindAlert(content)
			}
			if embedded == nil {
				embedded = alertInText(content, en.One("summary"))
			}
			items = append(items, FeedItem{
				Embedded:  embedded,
				Links:     rankLinks(hrefs),
				Published: firstDate(en.ChildText("updated"), en.ChildText("published")),
				Title:     en.ChildText("title"),
			})
		}
		return items
	}
	return []FeedItem{}
}

var (
	capLinkRE = regexp.MustCompile(`(?i)\.xml(\?|$)|cap`)
	capXMLRE  = regexp.MustCompile(`(?i)cap\+xml`)
)

// rankLinks puts likely-CAP links (…xml, …cap…) first and drops duplicates.
func rankLinks(links []string) []string {
	uniq := []string{}
	for _, l := range links {
		if !slices.Contains(uniq, l) {
			uniq = append(uniq, l)
		}
	}
	slices.SortStableFunc(uniq, func(a, b string) int { return b2i(capLinkRE.MatchString(b)) - b2i(capLinkRE.MatchString(a)) })
	return uniq
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// --- Dates (new Date(s) for the forms feeds use) ------------------------------

func firstDate(values ...string) *time.Time {
	for _, v := range values {
		if t := parseDate(v); t != nil {
			return t
		}
	}
	return nil
}

var (
	zoneAbbrRE = regexp.MustCompile(`\s+([A-Za-z]{1,5})$`)
	zoneAbbrs  = map[string]string{
		"UT": "+0000", "UTC": "+0000", "GMT": "+0000", "Z": "+0000",
		"EST": "-0500", "EDT": "-0400", "CST": "-0600", "CDT": "-0500",
		"MST": "-0700", "MDT": "-0600", "PST": "-0800", "PDT": "-0700",
	}
	isoLayouts = []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04Z0700",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999Z0700",
	}
	localLayouts = []string{ // no zone: local time, like JS
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04",
	}
	rfcLayouts = []string{ // RSS pubDate (RFC 822/1123), zone already numeric
		"Mon, _2 Jan 2006 15:04:05 -0700",
		"Mon, _2 Jan 2006 15:04 -0700",
		"_2 Jan 2006 15:04:05 -0700",
		"_2 Jan 2006 15:04 -0700",
		"Mon, _2 January 2006 15:04:05 -0700",
		"Mon, _2 Jan 06 15:04:05 -0700",
	}
)

// parseDate mirrors `new Date(s)` for the date forms CAP and RSS/Atom feeds use; nil if invalid.
func parseDate(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	for _, l := range isoLayouts {
		if t, err := time.Parse(l, s); err == nil {
			return &t
		}
	}
	for _, l := range localLayouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return &t
		}
	}
	if t, err := time.Parse("2006-01-02", s); err == nil { // date-only is UTC in JS
		return &t
	}
	// RFC 822 dates: replace a zone abbreviation by its offset (Go would read unknown ones as UTC).
	r := s
	if m := zoneAbbrRE.FindStringSubmatchIndex(s); m != nil {
		off, ok := zoneAbbrs[strings.ToUpper(s[m[2]:m[3]])]
		if !ok {
			return nil
		}
		r = s[:m[2]] + off
	}
	for _, l := range rfcLayouts {
		if t, err := time.Parse(l, r); err == nil {
			return &t
		}
	}
	return nil
}
