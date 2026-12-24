package scraper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
)

// LandLeader scrapes landleader.com, a national network of land brokers.
type LandLeader struct{ site }

var _ Scraper = (*LandLeader)(nil)

// NewLandLeader returns the scraper for landleader.com.
func NewLandLeader(opts Options) (*LandLeader, error) {
	s, err := newSite("landleader", "LandLeader", "https://www.landleader.com", time.Second, opts)
	if err != nil {
		return nil, err
	}
	return &LandLeader{s}, nil
}

// ParserVersion implements Scraper.
func (*LandLeader) ParserVersion() string { return "landleader.v1" }

// Discover lists listings through the site's public WordPress API, most
// recently changed first. The API doesn't give a state, price or status.
func (l *LandLeader) Discover(ctx context.Context) ([]ListingRef, error) {
	q := url.Values{
		"per_page": {"100"},
		"orderby":  {"modified"},
		"order":    {"desc"},
		"_fields":  {"link,modified_gmt"},
	}
	if !l.since.IsZero() {
		q.Set("modified_after", l.since.UTC().Format("2006-01-02T15:04:05"))
	}

	var refs []ListingRef
	seen := make(map[string]bool)
	for n, pages := 1, 1; n <= pages; n++ {
		q.Set("page", strconv.Itoa(n))
		resp, err := l.client.Get(ctx, l.source.BaseURL+"/wp-json/wp/v2/listings?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("list page %d: %w", n, err)
		}
		if pages, err = strconv.Atoi(resp.Header.Get("X-WP-TotalPages")); err != nil {
			return nil, fmt.Errorf("list page %d: no page count in the response", n)
		}
		var items []struct {
			Link     string `json:"link"`
			Modified string `json:"modified_gmt"`
		}
		if err := json.Unmarshal(resp.Body, &items); err != nil {
			return nil, fmt.Errorf("list page %d: %w", n, err)
		}
		for _, it := range items {
			// Links look like /listings/<slug>/<listing id>/.
			id := path.Base(it.Link)
			if _, err := strconv.Atoi(id); err != nil || seen[id] {
				continue
			}
			seen[id] = true
			ref := ListingRef{SourceListingID: id, URL: it.Link, Summary: map[string]any{}}
			if t, err := time.Parse("2006-01-02T15:04:05", it.Modified); err == nil {
				ref.Summary[SummaryModifiedAt] = t
			}
			refs = append(refs, ref)
		}
	}
	return refs, nil
}

// Parse implements Scraper.
func (l *LandLeader) Parse(raw RawFetch) (ParsedListing, error) {
	p, err := parsePage(raw.Body)
	if err != nil {
		return ParsedListing{}, fmt.Errorf("parse HTML: %w", err)
	}
	// The facts are "Label:" / value pairs that start at "ID:", after the title.
	start := p.index("ID:", 0)
	if start < 1 || p.index("Status:", start) < 0 {
		return ParsedListing{}, errors.New("landleader: listing facts not found")
	}

	pl := l.parsed(raw)
	pl.Title = p.Lines[start-1]
	status := p.value("Status:", start)
	pl.SourceStatus = normalizeStatus(status)
	pl.PriceCents = dollarsToCents(p.value("Price:", start))
	pl.Acres = positiveNumber(p.value("Acres:", start))

	state := stateCode(p.value("State:", start))
	county := trimCounty(p.value("County:", start))
	pl.State, pl.County = strPtr(state), strPtr(county)
	pl.Address = &Address{
		City:   p.value("City:", start),
		County: county,
		State:  state,
		Zip:    p.value("ZIP Code:", start),
	}
	if lat, lng, ok := strings.Cut(p.value("Lat/Long:", start), ","); ok {
		pl.Location = parseLatLng(lat, lng)
	}
	if name := p.value("Presented By:", start); name != "" && name != "Description" {
		pl.Broker = &Broker{Name: name, Phone: p.value("Phone:", start)}
	}

	pl.StructuredAttrs["source_status"] = status
	if types := p.value("Types:", start); types != "" {
		pl.StructuredAttrs["property_types"] = splitList(types)
	}
	desc := p.index("Description", start)
	for key, label := range map[string]string{
		"bedrooms": "Bedrooms:", "bathrooms": "Bathrooms:", "dwelling_sqft": "Dwelling Sq Ft:",
	} {
		// Below the description these labels are the agent's own free text.
		if i := p.index(label, start); i >= 0 && (desc < 0 || i < desc) {
			if n := positiveNumber(p.value(label, i)); n != nil {
				pl.StructuredAttrs[key] = *n
			}
		}
	}

	if desc >= 0 {
		pl.Description = p.text(desc+1, func(line string) bool {
			return line == "Additional Information" || line == "Maps" || line == "View Full Map"
		})
	}
	if extra := p.index("Additional Information", desc); desc >= 0 && extra >= 0 {
		for key, label := range map[string]string{
			"water_access": "Water Access:", "improvements": "Improvements:",
			"recreation": "Recreation:", "wildlife": "Wildlife:",
		} {
			if v := p.value(label, extra); v != "" {
				pl.StructuredAttrs[key] = splitList(v)
			}
		}
	}

	for _, img := range p.Images {
		if strings.HasPrefix(img.Alt, "Listing Image") {
			pl.Photos = append(pl.Photos, img.Src)
		}
	}
	return pl, nil
}

func splitList(s string) []string {
	var out []string
	for part := range strings.SplitSeq(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}
