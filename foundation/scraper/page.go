package scraper

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

// page is the part of an HTML document that the site parsers read. The sites
// are built with page builders whose class names carry no meaning, so the
// parsers go by the visible text and by schema.org metadata instead.
type page struct {
	Lines  []string // visible text, one entry per text node, whitespace collapsed
	Images []image  // <img> elements in document order, without repeated sources
	H1     string
	h1At   int              // index in Lines of the H1's first line, or -1
	Links  []string         // <a href> and <iframe src> values, in document order
	LD     []map[string]any // JSON-LD objects, with any @graph flattened
}

type image struct{ Src, Alt string }

func parsePage(body []byte) (page, error) {
	p := page{h1At: -1}
	z := html.NewTokenizer(bytes.NewReader(body))
	skip := "" // raw-text element being skipped
	jsonLD, inH1 := false, false
	seen := make(map[string]bool)
	for {
		switch z.Next() {
		case html.ErrorToken:
			if err := z.Err(); !errors.Is(err, io.EOF) {
				return page{}, err
			}
			return p, nil
		case html.StartTagToken, html.SelfClosingTagToken:
			tok := z.Token()
			switch tok.Data {
			case "script", "style", "noscript":
				if tok.Type == html.StartTagToken {
					skip = tok.Data
					jsonLD = attr(tok, "type") == "application/ld+json"
				}
			case "h1":
				inH1 = p.H1 == ""
			case "a":
				p.Links = append(p.Links, attr(tok, "href"))
			case "iframe":
				p.Links = append(p.Links, attr(tok, "src"))
			case "img":
				if src := strings.TrimSpace(attr(tok, "src")); src != "" && !seen[src] {
					seen[src] = true
					p.Images = append(p.Images, image{Src: src, Alt: attr(tok, "alt")})
				}
			}
		case html.EndTagToken:
			switch name := z.Token().Data; name {
			case skip:
				skip, jsonLD = "", false
			case "h1":
				inH1 = false
			}
		case html.TextToken:
			if skip != "" {
				if jsonLD {
					p.LD = append(p.LD, decodeLD(z.Raw())...)
				}
				continue
			}
			text := collapse(z.Token().Data)
			if text == "" {
				continue
			}
			p.Lines = append(p.Lines, text)
			if inH1 {
				if p.H1 == "" {
					p.h1At = len(p.Lines) - 1
				}
				p.H1 = collapse(p.H1 + " " + text)
			}
		}
	}
}

func attr(t html.Token, key string) string {
	for _, a := range t.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

// decodeLD ignores invalid JSON-LD: it is one source of facts among several.
func decodeLD(raw []byte) []map[string]any {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	var out []map[string]any
	var walk func(any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			if graph, ok := v["@graph"]; ok {
				walk(graph)
				return
			}
			out = append(out, v)
		}
	}
	walk(v)
	return out
}

// ld returns the first JSON-LD object of the given @type, or nil. Reading a key
// of a nil map is safe.
func (p page) ld(typ string) map[string]any {
	for _, o := range p.LD {
		if o["@type"] == typ {
			return o
		}
	}
	return nil
}

func ldObject(o map[string]any, key string) map[string]any {
	m, _ := o[key].(map[string]any)
	return m
}

func ldString(o map[string]any, key string) string {
	s, _ := o[key].(string)
	return collapse(html.UnescapeString(s))
}

func ldTime(o map[string]any, key string) *time.Time {
	t, err := time.Parse(time.RFC3339, ldString(o, key))
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

// index returns the position of the first line at or after from that equals
// text, or -1.
func (p page) index(text string, from int) int {
	for i := max(from, 0); i < len(p.Lines); i++ {
		if p.Lines[i] == text {
			return i
		}
	}
	return -1
}

// value returns the line after the given "Label:" line. It returns "" when the
// label is missing, or has no value and is followed by the next label.
func (p page) value(label string, from int) string {
	i := p.index(label, from)
	if i < 0 || i+1 >= len(p.Lines) || strings.HasSuffix(p.Lines[i+1], ":") {
		return ""
	}
	return p.Lines[i+1]
}

// text joins the lines after from, up to the first line that stop accepts.
func (p page) text(from int, stop func(string) bool) string {
	var b strings.Builder
	for i := from; i < len(p.Lines) && !stop(p.Lines[i]); i++ {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(p.Lines[i])
	}
	return b.String()
}

var (
	reDollars = regexp.MustCompile(`\$\s*([\d,]+(?:\.\d+)?)`)
	reNumber  = regexp.MustCompile(`\d[\d,]*(?:\.\d+)?|\.\d+`)
)

// dollarsToCents reads the first dollar amount in s. Zero means that the site
// has no price, as in "$0" for "call for price".
func dollarsToCents(s string) *int64 {
	m := reDollars.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	return amountToCents(m[1])
}

func amountToCents(s string) *int64 {
	f := positiveNumber(s)
	if f == nil {
		return nil
	}
	cents := int64(*f*100 + 0.5)
	return &cents
}

// positiveNumber reads the first number in s, or returns nil if there is none
// or it is zero.
func positiveNumber(s string) *float64 {
	f, err := strconv.ParseFloat(strings.ReplaceAll(reNumber.FindString(s), ",", ""), 64)
	if err != nil || f <= 0 {
		return nil
	}
	return &f
}

// parseLatLng returns nil unless both values are numbers in range and not 0,0.
func parseLatLng(lat, lng string) *LatLng {
	la, err1 := strconv.ParseFloat(strings.TrimSpace(lat), 64)
	ln, err2 := strconv.ParseFloat(strings.TrimSpace(lng), 64)
	if err1 != nil || err2 != nil || la < -90 || la > 90 || ln < -180 || ln > 180 || (la == 0 && ln == 0) {
		return nil
	}
	return &LatLng{Lat: la, Lng: ln}
}

// normalizeStatus maps a site's wording to the SourceStatus values that
// listingbus understands. Wording it doesn't know counts as active.
func normalizeStatus(s string) string {
	s = strings.ToLower(s)
	has := func(subs ...string) bool {
		return slices.ContainsFunc(subs, func(sub string) bool { return strings.Contains(s, sub) })
	}
	switch {
	case has("under contract", "pending", "in escrow", "on hold", "contingent"):
		return "under-contract"
	case has("sold", "auction was on", "closed"):
		return "sold"
	case has("cancel"):
		return "cancelled"
	case has("off market", "off-market", "unavailable", "withdrawn", "expired", "inactive", "no longer available"):
		return "withdrawn"
	}
	return "active"
}

func strPtr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// trimCounty drops the word "County", which the schema leaves out.
func trimCounty(s string) string {
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), " County"))
}

// stateCode returns the two-letter code for a state's full name or code, or "".
func stateCode(name string) string {
	name = collapse(name)
	if code, ok := stateCodes[strings.ToLower(name)]; ok {
		return code
	}
	for _, code := range stateCodes {
		if code == name {
			return code
		}
	}
	return ""
}

var stateCodes = map[string]string{
	"alabama": "AL", "alaska": "AK", "arizona": "AZ", "arkansas": "AR", "california": "CA",
	"colorado": "CO", "connecticut": "CT", "delaware": "DE", "florida": "FL", "georgia": "GA",
	"hawaii": "HI", "idaho": "ID", "illinois": "IL", "indiana": "IN", "iowa": "IA",
	"kansas": "KS", "kentucky": "KY", "louisiana": "LA", "maine": "ME", "maryland": "MD",
	"massachusetts": "MA", "michigan": "MI", "minnesota": "MN", "mississippi": "MS", "missouri": "MO",
	"montana": "MT", "nebraska": "NE", "nevada": "NV", "new hampshire": "NH", "new jersey": "NJ",
	"new mexico": "NM", "new york": "NY", "north carolina": "NC", "north dakota": "ND", "ohio": "OH",
	"oklahoma": "OK", "oregon": "OR", "pennsylvania": "PA", "rhode island": "RI", "south carolina": "SC",
	"south dakota": "SD", "tennessee": "TN", "texas": "TX", "utah": "UT", "vermont": "VT",
	"virginia": "VA", "washington": "WA", "west virginia": "WV", "wisconsin": "WI", "wyoming": "WY",
}
