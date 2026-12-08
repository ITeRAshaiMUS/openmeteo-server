// Package cap ingests CAP 1.2 (Common Alerting Protocol) alerts from RSS/Atom feeds
// (port of server/src/cap/{parse,feeds,ingest}.ts).
package cap

// A small generic XML tree on top of encoding/xml, standing in for fast-xml-parser as the TS
// configures it: namespace prefixes dropped (cap:alert → alert), attributes kept (also without
// prefix, xmlns declarations dropped), values kept as trimmed strings, children in order.
//
// fast-xml-parser turns a repeated tag into an array, except for the tags it is told to always
// make arrays ("item", "entry", "link", "info", "area", "polygon", "circle", "geocode",
// "parameter", "category", "eventCode", "resource"). The walkers mirror that: forced-array tags
// are read with All, every other tag with One, which (like `obj.tag` on an accidental array)
// gives nothing when the tag is repeated.

import (
	"bytes"
	"encoding/xml"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/htmlindex"
	"golang.org/x/text/encoding/unicode"
)

// Node is one XML element.
type Node struct {
	Name     string // local name, prefix dropped
	Attrs    []Attr
	Children []*Node
	text     strings.Builder
}

// Attr is one attribute (local name, prefix dropped).
type Attr struct {
	Name  string
	Value string
}

// All returns the children with this name (a forced-array tag; asArray(node.tag)).
func (n *Node) All(name string) []*Node {
	if n == nil {
		return nil
	}
	var out []*Node
	for _, c := range n.Children {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

// One returns the child with this name if there is exactly one (node.tag as an object).
func (n *Node) One(name string) *Node {
	if n == nil {
		return nil
	}
	var found *Node
	for _, c := range n.Children {
		if c.Name == name {
			if found != nil {
				return nil
			}
			found = c
		}
	}
	return found
}

// Text is the element's own text (its #text), trimmed; "" stands for null.
func (n *Node) Text() string {
	if n == nil {
		return ""
	}
	return strings.TrimSpace(n.text.String())
}

// ChildText is text(node.name) for a non-array tag.
func (n *Node) ChildText(name string) string { return n.One(name).Text() }

// Attr returns an attribute value, trimmed ("" when missing).
func (n *Node) Attr(name string) string {
	if n == nil {
		return ""
	}
	for _, a := range n.Attrs {
		if a.Name == name {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

// Elements a sloppy feed may leave unclosed inside descriptions (HTML void elements that never
// occur in CAP/RSS/Atom; "area" and "link" are deliberately not here).
var autoClose = []string{"br", "hr", "img"}

// ParseXML parses a document into a synthetic root node whose children are the top-level
// elements. The charset declared in the prolog (or a UTF-16 BOM) is honoured.
func ParseXML(data []byte) (*Node, error) {
	return parseString(DecodeText(data))
}

func parseString(s string) (*Node, error) {
	d := xml.NewDecoder(strings.NewReader(s))
	d.Strict = false
	d.AutoClose = autoClose
	// DecodeText already converted the document to UTF-8, whatever the prolog says.
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }

	root := &Node{}
	stack := []*Node{root}
	for {
		tok, err := d.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		switch t := tok.(type) {
		case xml.StartElement:
			n := &Node{Name: t.Name.Local}
			for _, a := range t.Attr {
				if a.Name.Space == "xmlns" || (a.Name.Space == "" && a.Name.Local == "xmlns") {
					continue
				}
				n.Attrs = append(n.Attrs, Attr{Name: a.Name.Local, Value: a.Value})
			}
			top := stack[len(stack)-1]
			top.Children = append(top.Children, n)
			stack = append(stack, n)
		case xml.EndElement:
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 1 {
				// trimValues: each text segment is trimmed, then they are joined.
				if seg := bytes.TrimSpace(t); len(seg) > 0 {
					stack[len(stack)-1].text.Write(seg)
				}
			}
		}
	}
	return root, nil
}

var prologEncodingRE = regexp.MustCompile(`^\s*<\?xml[^>]*?encoding\s*=\s*["']([^"']+)["']`)

// DecodeText converts a fetched document to a valid UTF-8 string: BOMs are handled, a non-UTF-8
// charset declared in the XML prolog is decoded (WHATWG labels via htmlindex), invalid bytes become
// U+FFFD and characters XML forbids (control characters, NUL) are dropped.
func DecodeText(data []byte) string {
	var s string
	switch {
	case bytes.HasPrefix(data, []byte{0xEF, 0xBB, 0xBF}):
		s = string(data[3:])
	case bytes.HasPrefix(data, []byte{0xFE, 0xFF}), bytes.HasPrefix(data, []byte{0xFF, 0xFE}):
		b, err := unicode.UTF16(unicode.BigEndian, unicode.ExpectBOM).NewDecoder().Bytes(data)
		if err == nil {
			s = string(b)
		} else {
			s = string(data)
		}
	default:
		s = string(data)
		head := data
		if len(head) > 512 {
			head = head[:512]
		}
		if m := prologEncodingRE.FindSubmatch(head); m != nil {
			label := strings.ToLower(strings.TrimSpace(string(m[1])))
			if label != "utf-8" && label != "utf8" {
				if enc, err := htmlindex.Get(label); err == nil {
					if b, err := enc.NewDecoder().Bytes(data); err == nil {
						s = string(b)
					}
				}
			}
		}
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	return stripInvalidXMLChars(strings.TrimPrefix(s, "\uFEFF"))
}

func stripInvalidXMLChars(s string) string {
	bad := func(r rune) bool {
		return (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xFFFE || r == 0xFFFF
	}
	if strings.IndexFunc(s, bad) < 0 {
		return s
	}
	return strings.Map(func(r rune) rune {
		if bad(r) {
			return -1
		}
		return r
	}, s)
}
