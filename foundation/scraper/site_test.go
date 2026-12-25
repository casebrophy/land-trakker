package scraper

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// recordSleeps makes c wait on a fake clock, and returns the waits it asked for.
func recordSleeps(c *SiteClient) *[]time.Duration {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	waits := &[]time.Duration{}
	c.now = func() time.Time { return now }
	c.sleep = func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		now = now.Add(d)
		return nil
	}
	return waits
}

func serve(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

func testSite(t *testing.T, id, baseURL string, opts Options) site {
	t.Helper()
	s, err := newSite(id, id, baseURL, time.Second, opts)
	if err != nil {
		t.Fatal(err)
	}
	recordSleeps(s.client)
	return s
}

func TestSiteScraperFixtures(t *testing.T) {
	for _, id := range []string{"fay", "knipe", "landleader"} { // broker_test.go covers the rest
		t.Run(id, func(t *testing.T) {
			s, err := NewSiteScraper(id, Options{})
			if err != nil {
				t.Fatal(err)
			}
			results := TestFixtures(t, s)
			if len(results) == 0 {
				t.Fatal("no fixtures")
			}
			for _, r := range results {
				if !r.Matched {
					t.Errorf("%s: %s", r.Name, r.Error)
				}
			}
			if _, err := s.Parse(RawFetch{Body: []byte("<html><body><p>Page not found</p></body></html>")}); err == nil {
				t.Error("a page without a listing parsed without an error")
			}
		})
	}
	if _, err := NewSiteScraper("landwatch", Options{}); err == nil {
		t.Error("unknown source accepted")
	}
}

func TestParseRobots(t *testing.T) {
	const body = `# comment
User-agent: *
Disallow: /wp-admin/
Allow: /wp-admin/admin-ajax.php
Disallow: /files/*.pdf$
Crawl-delay: 10

User-agent: OtherBot
User-agent: land-trakker
Disallow: /private
`
	star := parseRobots(body, "something/1.0")
	if star.crawlDelay != 10*time.Second {
		t.Errorf("crawl delay = %v", star.crawlDelay)
	}
	for path, want := range map[string]bool{
		"/": true, "/wp-admin/x": false, "/wp-admin/admin-ajax.php?a=1": true,
		"/files/a.pdf": false, "/files/a.pdf.html": true, "/private": true,
	} {
		if got := star.allowed(path); got != want {
			t.Errorf("allowed(%q) = %v, want %v", path, got, want)
		}
	}
	named := parseRobots(body, DefaultUserAgent)
	if named.allowed("/private/x") || !named.allowed("/wp-admin/x") || named.crawlDelay != 0 {
		t.Error("the group naming the user agent was not used on its own")
	}
	if !parseRobots("User-agent: *\nDisallow:\n", "x").allowed("/any") {
		t.Error("an empty Disallow should allow everything")
	}
}

func TestSiteClient_HonoursRobotsAndCrawlDelay(t *testing.T) {
	var paths []string
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		if r.UserAgent() != DefaultUserAgent {
			t.Errorf("User-Agent = %q", r.UserAgent())
		}
		switch r.URL.Path {
		case "/robots.txt":
			fmt.Fprint(w, "User-agent: *\nCrawl-delay: 7\nDisallow: /private/")
		case "/hop":
			http.Redirect(w, r, "/private/x", http.StatusFound)
		case "/removed":
			http.Redirect(w, r, "/home", http.StatusFound)
		}
	})
	c, err := NewSiteClient(serve(t, mux), "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	waits := recordSleeps(c)
	ctx := context.Background()

	for _, path := range []string{"/a", "/b"} {
		if _, err := c.Get(ctx, c.base.String()+path); err != nil {
			t.Fatal(err)
		}
	}
	if want := []time.Duration{7 * time.Second, 7 * time.Second}; !slices.Equal(*waits, want) {
		t.Errorf("waits = %v, want %v", *waits, want)
	}
	for _, path := range []string{"/private/x", "/hop"} {
		if _, err := c.Get(ctx, c.base.String()+path); !errors.Is(err, ErrRobotsDisallowed) {
			t.Errorf("%s: err = %v, want ErrRobotsDisallowed", path, err)
		}
	}
	if slices.Contains(paths, "/private/x") {
		t.Error("a disallowed path was requested")
	}
	if _, err := c.Get(ctx, c.base.String()+"/removed"); err == nil {
		t.Error("a redirect to another page was accepted")
	}
	if _, err := c.Get(ctx, "https://elsewhere.example/a"); !errors.Is(err, errOffSite) {
		t.Errorf("another host: err = %v", err)
	}
}

func TestSiteClient_Retries(t *testing.T) {
	hits := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", http.NotFound)
	mux.HandleFunc("/busy", func(w http.ResponseWriter, _ *http.Request) {
		if hits["busy"]++; hits["busy"] == 1 {
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(http.StatusTooManyRequests)
		}
	})
	mux.HandleFunc("/gone", func(w http.ResponseWriter, _ *http.Request) {
		hits["gone"]++
		w.WriteHeader(http.StatusGone)
	})
	c, err := NewSiteClient(serve(t, mux), "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	waits := recordSleeps(c)
	if _, err := c.Get(context.Background(), c.base.String()+"/busy"); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{time.Second, 30 * time.Second}; !slices.Equal(*waits, want) {
		t.Errorf("waits = %v, want %v", *waits, want)
	}
	if _, err := c.Get(context.Background(), c.base.String()+"/gone"); err == nil || hits["gone"] != 1 {
		t.Errorf("410: err = %v after %d requests, want an error after 1", err, hits["gone"])
	}
}

func TestSiteClient_RefusesWhenRobotsUnreadable(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/a", func(http.ResponseWriter, *http.Request) { t.Error("page requested") })
	c, err := NewSiteClient(serve(t, mux), "", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	recordSleeps(c)
	if _, err := c.Get(context.Background(), c.base.String()+"/a"); err == nil {
		t.Error("want an error")
	}
}

func TestLandLeader_Discover(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", http.NotFound)
	mux.HandleFunc("/wp-json/wp/v2/listings", func(w http.ResponseWriter, r *http.Request) {
		if got := r.FormValue("modified_after"); got != "2026-12-01T00:00:00" {
			t.Errorf("modified_after = %q", got)
		}
		w.Header().Set("X-WP-TotalPages", "2")
		if r.FormValue("page") == "1" {
			fmt.Fprint(w, `[{"link":"https://x.example/listings/a/11/","modified_gmt":"2026-12-20T01:02:03"},{"link":"https://x.example/listings/draft/","modified_gmt":""}]`)
			return
		}
		fmt.Fprint(w, `[{"link":"https://x.example/listings/a/11/"},{"link":"https://x.example/listings/b/12/"}]`)
	})
	opts := Options{Since: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	refs, err := (&LandLeader{testSite(t, "landleader", serve(t, mux), opts)}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(refs) != 2 || refs[0].SourceListingID != "11" || refs[1].SourceListingID != "12" {
		t.Fatalf("refs = %+v", refs)
	}
	if got := refs[0].Summary[SummaryModifiedAt]; got != time.Date(2026, 12, 20, 1, 2, 3, 0, time.UTC) {
		t.Errorf("modified = %v", got)
	}
}

func TestFay_Discover(t *testing.T) {
	mux := http.NewServeMux()
	base := serve(t, mux)
	mux.HandleFunc("/robots.txt", http.NotFound)
	mux.HandleFunc("/sitemap.xml", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<sitemapindex><sitemap><loc><![CDATA[%[1]s/post-sitemap.xml]]></loc></sitemap><sitemap><loc><![CDATA[%[1]s/property-sitemap.xml]]></loc></sitemap></sitemapindex>`, base)
	})
	mux.HandleFunc("/property-sitemap.xml", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9">
<url><loc><![CDATA[%[1]s/property/]]></loc><lastmod>2026-12-20T00:00:00+00:00</lastmod></url>
<url><loc><![CDATA[%[1]s/property/new-idaho/]]></loc><lastmod><![CDATA[2026-12-20T00:00:00+00:00]]></lastmod></url>
<url><loc>%[1]s/property/old-idaho/</loc><lastmod>2020-01-01T00:00:00+00:00</lastmod></url>
<url><loc>%[1]s/property/undated-idaho/</loc></url></urlset>`, base)
	})
	opts := Options{Since: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	refs, err := (&Fay{testSite(t, "fay", base, opts)}).Discover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range refs {
		ids = append(ids, r.SourceListingID)
	}
	if want := []string{"new-idaho", "undated-idaho"}; !slices.Equal(ids, want) {
		t.Errorf("ids = %v, want %v", ids, want)
	}
}

func TestDiscoverSitemap_NoListingsIsAnError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/robots.txt", http.NotFound)
	mux.HandleFunc("/listing-sitemap.xml", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "<urlset></urlset>") })
	if _, err := (&Knipe{testSite(t, "knipe", serve(t, mux), Options{})}).Discover(context.Background()); err == nil {
		t.Error("an empty sitemap should be an error, not zero listings")
	}
}

func TestNormalizeStatus(t *testing.T) {
	for in, want := range map[string]string{
		"new listing": "active", "Updated Price": "active", "": "active",
		"Recently Sold": "sold", "under contract": "under-contract", "Pending": "under-contract",
		"off market": "withdrawn", "unavailable": "withdrawn", "Cancelled": "cancelled",
	} {
		if got := normalizeStatus(in); got != want {
			t.Errorf("normalizeStatus(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAcresFromText(t *testing.T) {
	for in, want := range map[string]float64{
		"The parcel of land is .19 acres, or 8,276 square feet":              .19,
		"The property consists of 241± total deeded acres. 231± acres":       241,
		"offered at $2,200,000 for 568± acres. This 1,259± deeded acre farm": 1259,
		"The 280± acre farm consists of 16± acres of pasture":                280,
		"This 13.3± acreage parcel":                                          13.3,
		"divided into parcels as small as 5 acres":                           0,
		"no figure here": 0,
	} {
		got := acresFromText(in)
		if (got == nil) != (want == 0) || (got != nil && *got != want) {
			t.Errorf("acresFromText(%q) = %v, want %v", in, got, want)
		}
	}
}
