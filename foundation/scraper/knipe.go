package scraper

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Knipe scrapes knipeland.com, a land broker in Boise that covers Idaho,
// Oregon and the states around them.
type Knipe struct{ site }

var _ Scraper = (*Knipe)(nil)

// NewKnipe returns the scraper for knipeland.com.
func NewKnipe(opts Options) (*Knipe, error) {
	s, err := newSite("knipe", "Knipe Land Company", "https://www.knipeland.com", 2*time.Second, opts)
	if err != nil {
		return nil, err
	}
	return &Knipe{s}, nil
}

// ParserVersion implements Scraper.
func (*Knipe) ParserVersion() string { return "knipe.v1" }

// Discover implements Scraper.
func (k *Knipe) Discover(ctx context.Context) ([]ListingRef, error) {
	return k.discoverSitemap(ctx, "listing", k.source.BaseURL+"/listing-sitemap.xml")
}

// knipeDescriptionEnd matches the line that follows the property description.
var knipeDescriptionEnd = regexp.MustCompile(`^(?:Agents? (?:&|and) Brokers?|A buyers? broker|Agency Disclosure|Showings)`)

// Parse implements Scraper. The pages have no coordinates or ZIP code, and give
// the acreage only in the description.
func (k *Knipe) Parse(raw RawFetch) (ParsedListing, error) {
	p, err := parsePage(raw.Body)
	if err != nil {
		return ParsedListing{}, fmt.Errorf("parse HTML: %w", err)
	}
	// The header reads: title / "City," / state / county / "Status:" / status /
	// price. City and county are sometimes missing.
	at := p.index("Status:", 0)
	if at < 2 || at+2 >= len(p.Lines) {
		return ParsedListing{}, errors.New("knipe: listing header not found")
	}
	// Search downwards: Idaho and Washington are also names of Idaho counties.
	stateAt := -1
	for i := max(at-3, 1); i < at; i++ {
		if stateCode(p.Lines[i]) != "" {
			stateAt = i
			break
		}
	}
	if stateAt < 0 {
		return ParsedListing{}, errors.New("knipe: state not found")
	}

	pl := k.parsed(raw)
	pl.Title = p.H1
	if pl.Title == "" {
		pl.Title = ldString(p.ld("WebPage"), "name")
	}
	addr := &Address{State: stateCode(p.Lines[stateAt])}
	if stateAt < at-1 {
		addr.County = trimCounty(p.Lines[at-1])
	}
	if city, ok := strings.CutSuffix(p.Lines[stateAt-1], ","); ok {
		addr.City = strings.TrimSpace(city)
	}
	pl.Address, pl.State, pl.County = addr, strPtr(addr.State), strPtr(addr.County)

	status := p.Lines[at+1]
	pl.SourceStatus = normalizeStatus(status)
	pl.StructuredAttrs["source_status"] = status
	pl.PriceCents = dollarsToCents(p.Lines[at+2])
	if strings.Contains(strings.ToLower(p.Lines[at+2]), "auction") {
		pl.StructuredAttrs["auction"] = true
	}

	// "Property Description" is also the text of two menu links above it.
	desc := -1
	for i := p.index("Property Description", at); i >= 0; i = p.index("Property Description", i+1) {
		desc = i
	}
	if desc >= 0 {
		pl.Description = p.text(desc+1, knipeDescriptionEnd.MatchString)
	}
	pl.Acres = acresFromText(pl.Description)
	if pl.Acres == nil {
		pl.Acres = acresFromText(ldString(p.ld("WebPage"), "description"))
	}
	pl.PostedAt = ldTime(p.ld("WebPage"), "datePublished")
	pl.UpdatedAt = ldTime(p.ld("WebPage"), "dateModified")

	for _, img := range p.Images {
		if strings.Contains(img.Src, "/elementor/thumbs/") {
			pl.Photos = append(pl.Photos, img.Src)
		}
	}
	return pl, nil
}

const acresAbout = `(?:(?:approximately|about|roughly|over)\s+|±\s*)?`

const acresExpr = `(\d[\d,]*(?:\.\d+)?|\.\d+)\s*(?:±|\+/-|\+/−|\+)?\s*-?(?:(?:total|deeded|contiguous|gross)\s+)*(?:±\s*)?acre(?:s|age)?\b`

var (
	// In order of trust. "The N acres" isn't here: it is as often a part.
	reTotalAcres = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\b(?:consists? of|spanning|spans|totaling|totals)\s+` + acresAbout + acresExpr),
		regexp.MustCompile(`(?i)\bthis\s+(?:\w+\s+)?` + acresAbout + acresExpr),
	}
	reAnyAcres  = regexp.MustCompile(`(?i)` + acresExpr)
	rePartAcres = regexp.MustCompile(`(?i)(?:as small as|minimum of|every|per|each|less than|miles? (?:to|from)[^.]*)\s*$`)
)

// acresFromText picks the acreage of the whole property out of prose: the first
// figure, unless it is worded as a part, or a larger one worded as the total.
func acresFromText(s string) *float64 {
	var acres *float64
	for _, m := range reAnyAcres.FindAllStringSubmatchIndex(s, -1) {
		if !rePartAcres.MatchString(s[max(0, m[0]-60):m[0]]) {
			acres = positiveNumber(s[m[2]:m[3]])
			break
		}
	}
	for _, re := range reTotalAcres {
		m := re.FindStringSubmatch(s)
		if m == nil {
			continue
		}
		if total := positiveNumber(m[1]); total != nil && (acres == nil || *total > *acres) {
			acres = total
		}
		break
	}
	return acres
}
