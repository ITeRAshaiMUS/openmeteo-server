package cap

import (
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

func load(t *testing.T, name string) *Node {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := ParseXML(b)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return doc
}

func wantTime(t *testing.T, what string, got *time.Time, want string) {
	t.Helper()
	w, _ := time.Parse(time.RFC3339, want)
	if got == nil || !got.Equal(w) {
		t.Errorf("%s = %v, want %s", what, got, want)
	}
}

func TestParseRSS(t *testing.T) {
	items := ParseFeed(load(t, "rss.xml"))
	if len(items) != 3 {
		t.Fatalf("got %d items", len(items))
	}
	if got := items[0].Links; !slices.Equal(got, []string{"https://example.org/cap/1.xml", "https://example.org/alerts/page/1"}) {
		t.Errorf("item 0 links = %v", got)
	}
	if items[0].Title != "Heavy rain in Jakarta" || items[0].Embedded != nil {
		t.Errorf("item 0 = %+v", items[0])
	}
	wantTime(t, "item 0 published", items[0].Published, "2026-12-01T03:00:00Z")

	if got := items[1].Links; !slices.Equal(got, []string{"https://example.org/files/2", "https://example.org/alerts/page/2"}) {
		t.Errorf("item 1 links = %v (enclosure first)", got)
	}
	wantTime(t, "item 1 published (dc:date)", items[1].Published, "2026-12-01T05:00:00Z")
	wantTime(t, "item 2 published (EST)", items[2].Published, "2026-12-01T06:00:00Z")
}

func TestParseAtom(t *testing.T) {
	items := ParseFeed(load(t, "atom.xml"))
	if len(items) != 2 {
		t.Fatalf("got %d entries", len(items))
	}
	if got := items[0].Links; !slices.Equal(got, []string{"https://example.org/api/1", "https://example.org/html/1"}) {
		t.Errorf("entry 0 links = %v (cap+xml first)", got)
	}
	wantTime(t, "entry 0 updated", items[0].Published, "2026-12-02T00:30:00Z")
	if items[1].Embedded == nil {
		t.Fatal("entry 1: alert in <content> not found")
	}
	a := NormalizeAlert(items[1].Embedded)
	if a == nil || a.Identifier != "inline-1" || a.Event != "Fog" {
		t.Errorf("entry 1 alert = %+v", a)
	}
	wantTime(t, "entry 1 published", items[1].Published, "2026-12-02T09:00:00Z")
}

func TestBareAlert(t *testing.T) {
	doc := load(t, "alert.xml")
	items := ParseFeed(doc)
	if len(items) != 1 || items[0].Embedded == nil || len(items[0].Links) != 0 {
		t.Fatalf("bare alert as feed = %+v", items)
	}
	wantTime(t, "published", items[0].Published, "2026-12-03T03:00:00Z")

	a := NormalizeAlert(FindAlert(doc))
	if a == nil {
		t.Fatal("alert not normalised")
	}
	if a.Language != "en-US" || a.Event != "Heavy Rain" || a.Headline != "Early warning" {
		t.Errorf("English info not picked: %q %q %q", a.Language, a.Event, a.Headline)
	}
	if a.MsgType != "Update" || a.Status != "Actual" || a.Scope != "Public" || a.SenderName != "BMKG" {
		t.Errorf("alert fields = %+v", a)
	}
	if !slices.Equal(a.Categories, []string{"Met", "Safety"}) {
		t.Errorf("categories = %v", a.Categories)
	}
	if len(a.References) != 2 || a.References[1] != (Reference{"bmkg@example.go.id", "old-2"}) {
		t.Errorf("references = %v", a.References)
	}
	if len(a.Parameters) != 1 || a.Parameters["eventtype"] != "RA" {
		t.Errorf("parameters = %v", a.Parameters)
	}
	if len(a.Geocodes) != 1 || a.Geocodes[0] != (Geocode{"ADM", "31"}) {
		t.Errorf("geocodes = %v", a.Geocodes)
	}
	if a.AreaDesc != "Jakarta; Bogor" {
		t.Errorf("areaDesc = %q", a.AreaDesc)
	}
	wantTime(t, "expires", a.Expires, "2026-12-03T06:00:00Z")
	if a.Effective != nil {
		t.Errorf("effective = %v, want nil", a.Effective)
	}

	if a.Geometry == nil || a.Geometry.Type != "MultiPolygon" || len(a.Geometry.Coordinates) != 2 {
		t.Fatalf("geometry = %+v", a.Geometry)
	}
	poly := a.Geometry.Coordinates[0][0]
	want := []LngLat{{106.7, -6.1}, {106.9, -6.1}, {106.9, -6.3}, {106.7, -6.3}, {106.7, -6.1}}
	if !slices.Equal(poly, want) {
		t.Errorf("polygon ring = %v", poly)
	}
	circle := a.Geometry.Coordinates[1][0]
	if len(circle) != 49 || circle[0] != circle[48] {
		t.Errorf("circle ring has %d points, closed=%v", len(circle), circle[0] == circle[48])
	}
	dLat := 10 / 111.32
	dLon := 10 / (111.32 * math.Cos(-6.6*math.Pi/180))
	if circle[0] != (LngLat{round5(106.8 + dLon), -6.6}) || circle[12] != (LngLat{106.8, round5(-6.6 + dLat)}) {
		t.Errorf("circle points = %v, %v", circle[0], circle[12])
	}
	wantBox := [4]float64{106.7, round5(-6.6 - dLat), 106.9, -6.1}
	if a.BBox == nil || *a.BBox != wantBox {
		t.Errorf("bbox = %v, want %v", a.BBox, wantBox)
	}
}

func TestGDACS(t *testing.T) {
	items := ParseFeed(load(t, "gdacs.xml"))
	if len(items) != 2 {
		t.Fatalf("got %d items", len(items))
	}
	if items[0].Links[0] != "https://www.gdacs.org/report.aspx?eventid=1&eventtype=TC" {
		t.Errorf("links = %v", items[0].Links)
	}
	a := NormalizeAlert(items[0].Embedded)
	if a == nil || a.Identifier != "TC1000001" || a.Sender != "info@gdacs.org" || !isCyclone(a) {
		t.Fatalf("embedded cyclone alert = %+v", a)
	}
	wantTime(t, "sent", &a.Sent, "2026-12-02T06:00:00Z")
	// Radius 0 → 0.5 km disc.
	ring := a.Geometry.Coordinates[0][0]
	if len(ring) != 49 || ring[0] != (LngLat{round5(130.25 + 0.5/(111.32*math.Cos(15.5*math.Pi/180))), 15.5}) {
		t.Errorf("circle ring = %v", ring[:2])
	}
	b := *a.BBox
	if !(b[0] < 130.25 && b[2] > 130.25 && b[1] < 15.5 && b[3] > 15.5) {
		t.Errorf("bbox = %v", b)
	}

	eq := NormalizeAlert(items[1].Embedded)
	if eq == nil || eq.Identifier != "EQ2" || eq.Event != "Earthquake" || isCyclone(eq) || eq.Geometry != nil || eq.BBox != nil {
		t.Errorf("escaped alert = %+v", eq)
	}
}

func TestPolygonAndCircleEdgeCases(t *testing.T) {
	if ParsePolygon("1,2 3,4") != nil {
		t.Error("2-point polygon accepted")
	}
	if r := ParsePolygon("0,0 0,1 1,1 0,0 95,0"); len(r) != 4 {
		t.Errorf("closed polygon with invalid point = %v", r)
	}
	if ParseCircle("1,2") != nil || ParseCircle("a,b 3") != nil || ParseCircle("1.2.3,4 5") != nil {
		t.Error("bad circle accepted")
	}
}

func TestCharsetAndRepeatedTags(t *testing.T) {
	doc, err := ParseXML([]byte("<?xml version=\"1.0\" encoding=\"ISO-8859-1\"?>\n<alert><identifier>caf\xe9</identifier><sent>x</sent><sent>y</sent></alert>"))
	if err != nil {
		t.Fatal(err)
	}
	a := FindAlert(doc)
	if got := a.ChildText("identifier"); got != "café" {
		t.Errorf("latin-1 text = %q", got)
	}
	if a.One("sent") != nil {
		t.Error("repeated non-array tag should read as nothing")
	}
	// Invalid UTF-8 and control characters don't break parsing.
	doc, err = ParseXML([]byte("\xef\xbb\xbf<rss><channel><item><title>a\x01b\xff</title></item></channel></rss>"))
	if err != nil {
		t.Fatal(err)
	}
	if got := ParseFeed(doc)[0].Title; got != "ab�" {
		t.Errorf("title = %q", got)
	}
}

func TestSlug(t *testing.T) {
	if got := slug("https://www.Example.org/cap/rss.xml?x=1"); got != "www-example-org-cap-rss-xml-x-1" {
		t.Errorf("slug = %q", got)
	}
}

// BenchmarkLargeFeed parses a synthetic ~7 MB GDACS-style feed (the real one is about that size).
func BenchmarkLargeFeed(b *testing.B) {
	src, err := os.ReadFile("testdata/gdacs.xml")
	if err != nil {
		b.Fatal(err)
	}
	s := string(src)
	start, end := strings.Index(s, "<item>"), strings.LastIndex(s, "</item>")+len("</item>")
	var sb strings.Builder
	sb.WriteString(s[:start])
	for sb.Len() < 7<<20 {
		sb.WriteString(s[start:end])
	}
	sb.WriteString(s[end:])
	data := []byte(sb.String())
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		doc, err := ParseXML(data)
		if err != nil {
			b.Fatal(err)
		}
		for _, it := range ParseFeed(doc) {
			NormalizeAlert(it.Embedded)
		}
	}
}
