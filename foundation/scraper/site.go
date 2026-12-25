package scraper

import (
	"context"
	"encoding/xml"
	"fmt"
	"slices"
	"strings"
	"time"
)

// SummaryModifiedAt is the ListingRef.Summary key that holds when the site last
// changed the listing (a time.Time).
const SummaryModifiedAt = "modified_at"

// Options configures the scrapers for real sites.
type Options struct {
	// UserAgent defaults to DefaultUserAgent.
	UserAgent string
	// Since limits Discover to listings the site changed after this time. Zero
	// means all of them, which includes years of sold listings.
	Since time.Time
	// States limits Discover to these two-letter codes, on the sites whose URLs
	// name the state. Listings from the other sites are not filtered.
	States []string
}

var siteScrapers = map[string]func(Options) (Scraper, error){
	"fay":        func(o Options) (Scraper, error) { return NewFay(o) },
	"knipe":      func(o Options) (Scraper, error) { return NewKnipe(o) },
	"landleader": func(o Options) (Scraper, error) { return NewLandLeader(o) },
}

// NewSiteScraper returns the scraper for a real listing site by source ID.
func NewSiteScraper(id string, opts Options) (Scraper, error) {
	build, ok := siteScrapers[id]
	if cfg, found := brokers[id]; !ok && found {
		return newBroker(id, cfg, opts)
	}
	if !ok {
		return nil, fmt.Errorf("unknown source %q (have %s)", id, strings.Join(SiteScraperIDs(), ", "))
	}
	return build(opts)
}

// SiteScraperIDs lists the source IDs that NewSiteScraper accepts.
func SiteScraperIDs() []string {
	ids := make([]string, 0, len(siteScrapers)+len(brokers))
	for id := range siteScrapers {
		ids = append(ids, id)
	}
	for id := range brokers {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// site holds what the site scrapers share: configuration, client and Fetch.
type site struct {
	source Source
	client *SiteClient
	since  time.Time
}

func newSite(id, name, baseURL string, interval time.Duration, opts Options) (site, error) {
	client, err := NewSiteClient(baseURL, opts.UserAgent, interval)
	if err != nil {
		return site{}, err
	}
	return site{
		source: Source{
			ID:                             id,
			DisplayName:                    name,
			BaseURL:                        baseURL,
			RateLimit:                      interval,
			Concurrency:                    1,
			UserAgent:                      client.userAgent,
			RespectRobots:                  true,
			AbsenceDaysBeforeStale:         7,
			AbsenceDaysBeforeInactive:      21,
			ConsecutiveMissedRunsThreshold: 3,
			MinResultRatioForInactivation:  0.5,
		},
		client: client,
		since:  opts.Since,
	}, nil
}

// Source implements Scraper.
func (s site) Source() Source { return s.source }

// Fetch implements Scraper. The client paces it, so RateLimiter isn't needed.
func (s site) Fetch(ctx context.Context, ref ListingRef) (RawFetch, error) {
	resp, err := s.client.Get(ctx, ref.URL)
	if err != nil {
		return RawFetch{}, err
	}
	return RawFetch{
		SourceID:        s.source.ID,
		SourceListingID: ref.SourceListingID,
		URL:             ref.URL,
		FetchedAt:       resp.FetchedAt,
		StatusCode:      resp.StatusCode,
		ContentType:     resp.Header.Get("Content-Type"),
		Body:            resp.Body,
		Headers:         resp.Header,
	}, nil
}

// parsed returns a ParsedListing with the fields that come from the request.
func (s site) parsed(raw RawFetch) ParsedListing {
	return ParsedListing{
		SourceID:        s.source.ID,
		SourceListingID: raw.SourceListingID,
		URL:             raw.URL,
		StructuredAttrs: map[string]any{},
	}
}

// discoverSitemap reads sitemaps whose listings live at <base>/<section>/<slug>/
// and uses the slug as the listing ID.
func (s site) discoverSitemap(ctx context.Context, section string, sitemaps ...string) ([]ListingRef, error) {
	prefix := s.source.BaseURL + "/" + section + "/"
	var refs []ListingRef
	seen := make(map[string]bool)
	for _, u := range sitemaps {
		entries, err := s.sitemap(ctx, u)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			slug := strings.TrimSuffix(strings.TrimPrefix(e.Loc, prefix), "/")
			if !strings.HasPrefix(e.Loc, prefix) || slug == "" || strings.Contains(slug, "/") || seen[slug] {
				continue
			}
			seen[slug] = true
			ref := ListingRef{SourceListingID: slug, URL: e.Loc, Summary: map[string]any{}}
			if t, err := time.Parse(time.RFC3339, e.LastMod); err == nil {
				if t.Before(s.since) {
					continue
				}
				ref.Summary[SummaryModifiedAt] = t.UTC()
			}
			refs = append(refs, ref)
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("no listings under %s in the sitemap; the site may have changed", prefix)
	}
	return refs, nil
}

type sitemapEntry struct {
	Loc     string `xml:"loc"`
	LastMod string `xml:"lastmod"`
}

func (s site) sitemap(ctx context.Context, u string) ([]sitemapEntry, error) {
	resp, err := s.client.Get(ctx, u)
	if err != nil {
		return nil, fmt.Errorf("get sitemap: %w", err)
	}
	var doc struct {
		URLs     []sitemapEntry `xml:"url"`
		Sitemaps []sitemapEntry `xml:"sitemap"`
	}
	if err := xml.Unmarshal(resp.Body, &doc); err != nil {
		return nil, fmt.Errorf("parse sitemap %s: %w", u, err)
	}
	entries := append(doc.URLs, doc.Sitemaps...)
	for i := range entries {
		entries[i].Loc = strings.TrimSpace(entries[i].Loc)
		entries[i].LastMod = strings.TrimSpace(entries[i].LastMod)
	}
	return entries, nil
}
