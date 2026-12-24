package scraper

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Fay scrapes fayranches.com, a ranch and land broker across the West.
type Fay struct{ site }

var _ Scraper = (*Fay)(nil)

// NewFay returns the scraper for fayranches.com. The site's robots.txt asks for
// ten seconds between requests.
func NewFay(opts Options) (*Fay, error) {
	s, err := newSite("fay", "Fay Ranches", "https://fayranches.com", 10*time.Second, opts)
	if err != nil {
		return nil, err
	}
	return &Fay{s}, nil
}

// ParserVersion implements Scraper.
func (*Fay) ParserVersion() string { return "fay.v1" }

// Discover reads the property sitemaps. The site also has a WordPress API, but
// it redirects automated clients away from any query on properties, so it is
// left alone.
func (f *Fay) Discover(ctx context.Context) ([]ListingRef, error) {
	index, err := f.sitemap(ctx, f.source.BaseURL+"/sitemap.xml")
	if err != nil {
		return nil, err
	}
	var sitemaps []string
	for _, e := range index {
		if strings.HasPrefix(e.Loc, f.source.BaseURL+"/property-sitemap") {
			sitemaps = append(sitemaps, e.Loc)
		}
	}
	return f.discoverSitemap(ctx, "property", sitemaps...)
}

var (
	reTag = regexp.MustCompile(`<[^>]*>`)

	fayBanners = []string{
		"Available", "New Listing", "Updated Price", "Revised Listing",
		"Under Contract", "Recently Sold", "Sold",
	}
)

// Parse implements Scraper. The pages don't name the county.
func (f *Fay) Parse(raw RawFetch) (ParsedListing, error) {
	p, err := parsePage(raw.Body)
	if err != nil {
		return ParsedListing{}, fmt.Errorf("parse HTML: %w", err)
	}
	// The header reads: banner (not always there) / title, sometimes over two
	// lines / price / "City, State" / acres / "± ACRES" (not always there) /
	// media links. The metadata repeats most of it, but is broken on some pages.
	end := slices.IndexFunc(p.Lines, func(s string) bool {
		return strings.HasSuffix(s, "± ACRES") || s == "Watch Video" || s == "View Photo Gallery"
	})
	place := p.ld("Place")
	title := collapse(reTag.ReplaceAllString(ldString(place, "name"), " "))
	if title == "" {
		title = p.H1
	}
	if title == "" || end < 1 {
		return ParsedListing{}, errors.New("fay: listing header not found")
	}
	header := p.Lines[max(0, end-8) : end+1]

	pl := f.parsed(raw)
	pl.Title = title
	pl.SourceStatus = "active"
	pl.PriceCents = amountToCents(ldString(p.ld("Offer"), "price"))
	addr := ldObject(place, "address")
	pl.Address = &Address{City: ldString(addr, "addressLocality"), State: stateCode(ldString(addr, "addressRegion"))}
	for i, line := range header {
		if slices.Contains(fayBanners, line) {
			pl.SourceStatus = normalizeStatus(line)
			pl.StructuredAttrs["source_status"] = line
		}
		if pl.PriceCents == nil {
			pl.PriceCents = dollarsToCents(line)
		}
		if city, state, ok := strings.Cut(line, ", "); ok && pl.Address.State == "" && stateCode(state) != "" {
			pl.Address.City, pl.Address.State = city, stateCode(state)
		}
		if before, ok := strings.CutSuffix(line, "± ACRES"); ok {
			if before == "" && i > 0 {
				before = header[i-1]
			}
			pl.Acres = positiveNumber(before)
		}
	}
	pl.State = strPtr(pl.Address.State)
	geo := ldObject(place, "geo")
	pl.Location = parseLatLng(ldString(geo, "latitude"), ldString(geo, "longitude"))

	if i := p.index("Property Overview", end); i >= 0 {
		pl.Description = p.text(i+1, func(line string) bool { return line == "Share Property" })
	}
	var types, activities []string
	props, _ := place["additionalProperty"].([]any)
	for _, v := range props {
		prop, _ := v.(map[string]any)
		switch ldString(prop, "name") {
		case "property type":
			types = append(types, ldString(prop, "value"))
		case "property activity":
			activities = append(activities, ldString(prop, "value"))
		}
	}
	if types != nil {
		pl.StructuredAttrs["property_types"] = types
	}
	if activities != nil {
		pl.StructuredAttrs["recreation"] = activities
	}

	photos, _ := place["photo"].([]any)
	for _, v := range photos {
		photo, _ := v.(map[string]any)
		if u := ldString(photo, "contentUrl"); u != "" {
			pl.Photos = append(pl.Photos, u)
		}
	}
	if i := p.index("Share Property", end); i >= 0 && i+1 < len(p.Lines) {
		pl.Broker = &Broker{Name: p.Lines[i+1], Phone: firstPhone(p.Lines[i+1 : min(i+12, len(p.Lines))])}
	}
	pl.PostedAt = ldTime(p.ld("WebPage"), "datePublished")
	pl.UpdatedAt = ldTime(p.ld("WebPage"), "dateModified")
	return pl, nil
}

// firstPhone returns the first line written like a phone number: 406.555.0100.
func firstPhone(lines []string) string {
	for _, line := range lines {
		digits := strings.Map(func(r rune) rune {
			if r >= '0' && r <= '9' {
				return r
			}
			return -1
		}, line)
		if len(digits) == 10 && len(line) <= 14 {
			return line
		}
	}
	return ""
}
