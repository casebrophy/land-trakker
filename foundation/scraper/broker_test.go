package scraper

import (
	"cmp"
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

// brokerPages holds one made-up page for each layout, in the shape of the real site's.
var brokerPages = map[string]struct {
	path, body string
	head       string // the page's title, if it isn't just the listing's

	title, city, county, state, status string
	dollars                            int64 // 0 for none
	acres                              float64
	descHas, descNot                   string
	geo                                bool
}{
	"sierrathreerivers": { // the price has no dollar sign, and the MLS notice isn't the description
		path:  "/listings/12-oak-dr/",
		body:  `<h1>12 Oak Dr</h1><p>Active</p><p>269,000</p><p>` + strings.Repeat("The data relating to real estate for sale here comes from the MLS. ", 4) + `</p><p>` + strings.Repeat("Oaks, a spring and a $3,000 credit. ", 6) + `</p><p>Price:</p><p>269,000</p><p>City:</p><p>Three Rivers</p><p>County:</p><p>Tulare</p><p>Acres:</p><p>2.5</p>`,
		title: "12 Oak Dr", city: "Three Rivers", county: "Tulare", state: "CA", status: "active", dollars: 269_000, acres: 2.5, descHas: "Oaks", descNot: "MLS",
	},
	"thermopolis": { // the heading is the company's name, and the acreage is in square feet
		path:  "/properties/204-hwy-20/",
		head:  "204 Hwy 20 – Properties West Real Estate.",
		body:  `<h1>Properties West Real Estate.</h1><p>204 Hwy 20 Thermopolis, WY 82443</p><p>$1,500,000</p><p>Acres</p><p>308966</p><p>Inactive</p>`,
		title: "204 Hwy 20", state: "WY", status: "withdrawn", dollars: 1_500_000, acres: 7.09,
	},
	"schuil": { // the price per acre is on the same line
		path:  "/property/160-acres-open-land/",
		body:  `<h1>160 Acres - Open Land - Lost Hills, CA</h1><p>For Sale - New</p><p>$960,000 (+/-$6,000 per acre)</p><p>160 Acres</p>`,
		title: "160 Acres - Open Land - Lost Hills, CA", city: "Lost Hills", state: "CA", status: "active", dollars: 960_000, acres: 160,
	},
	"landzero": { // sold out only in the markup
		path:  "/product/five-acres/",
		body:  `<h1>Five Acres</h1><p>$7,245</p><p>5 Acres</p><p>County</p><p>Socorro</p><p>State</p><p>New Mexico</p><script type="application/ld+json">{"availability":"http://schema.org/OutOfStock"}</script>`,
		title: "Five Acres", county: "Socorro", state: "NM", status: "sold", dollars: 7_245, acres: 5,
	},
	"beaverhead": {
		path:  "/ranches/willow-bench/",
		body:  `<p>Sold</p><h1>Willow Bench</h1><p>Dillon, Montana</p><p>$450,000</p><p>40 Acres</p><h2>Property Description</h2><p>Hay meadow.</p><h2>Broker Information</h2><p>Call us.</p>`,
		title: "Willow Bench", city: "Dillon", state: "MT", status: "sold", dollars: 450_000, acres: 40, descHas: "Hay meadow", descNot: "Call us",
	},
	"billyland": {
		path:  "/Colorado-Land-for-Sale/Auctions/123/ViewAuction",
		body:  `<h1>Next Auction</h1><p>Parcel# 123</p><p>** Colorado Land 5.2 Acres **</p><p>$99.00</p><h2>Property Information</h2><p>Sage flat. The buyer will assume a balance of $4,900 at closing.</p><p>County:</p><p>Costilla</p><p>Latitude/Longitude: 37.4012, -105.3321</p><p>Please read the following before you bid!</p><p>Rules.</p>`,
		title: "Colorado Land 5.2 Acres", county: "Costilla", state: "CO", status: "active", dollars: 4_900, acres: 5.2, descHas: "Sage flat", descNot: "Rules", geo: true,
	},
	"clark": {
		path:  "/property-listings/pine-ridge",
		body:  `<h1>Pine Ridge</h1><p>Hulett, Wyoming</p><p>$189,000</p><p>35 deeded</p><h2>Other Info</h2><p>Pines and a power line.</p><p>CONTACT BROKER</p><p>Phone.</p>`,
		title: "Pine Ridge", city: "Hulett", state: "WY", status: "active", dollars: 189_000, acres: 35, descHas: "Pines", descNot: "Phone",
	},
	"hallhall": {
		path:  "/ranches-for-sale/montana/big-timber/a0123456789abcdef/",
		body:  `<h1>Otter Creek</h1><p>Big Timber, Montana</p><p>$2,500,000</p><p>320 acres</p><h2>Executive Summary</h2><p>Creek bottom.</p><p>This auction was on May 1.</p><p>Similar Properties</p><p>Other ranch</p>`,
		title: "Otter Creek", city: "Big Timber", state: "MT", status: "sold", dollars: 2_500_000, acres: 320, descHas: "Creek bottom", descNot: "Other ranch",
	},
	"hayden": {
		path:  "/land-for-sale/sandhill/",
		body:  `<h1>Sandhill Forty</h1><p>Yuma, Colorado</p><p>` + strings.Repeat("Open grass with a windmill. ", 5) + `</p><p>Price</p><p>$80,000</p><p>40 acres</p><p>Website Terms of Use</p><p>$5</p><script>{"lat":"40.1234","lng":"-102.7221"}</script>`,
		title: "Sandhill Forty", city: "Yuma", state: "CO", status: "active", dollars: 80_000, acres: 40, descHas: "windmill", descNot: "80,000", geo: true,
	},
	"horizon": {
		path:  "/property/juniper-5/",
		body:  `<h1>5.01 Acres in Apache County, AZ</h1><p>$9,500</p><h2>Description</h2><p>Junipers.</p><h2>Property Attributes</h2><p>Well</p><p>None</p><p>Similar Properties</p><p>$1</p>`,
		title: "5.01 Acres in Apache County, AZ", county: "Apache", state: "AZ", status: "active", dollars: 9_500, acres: 5.01, descHas: "Junipers", descNot: "$1",
	},
	"landcentral": {
		path:  "/land-for-sale/new-mexico/mesa-ten",
		body:  `<h1>Mesa Ten</h1><p>$12,000</p><p>10 acres</p><p>High desert, dirt road.</p><p>Land Specifics</p><p>County</p><p>Valencia</p>`,
		title: "Mesa Ten", county: "Valencia", state: "NM", status: "active", dollars: 12_000, acres: 10, descHas: "High desert", descNot: "Valencia",
	},
	"landequities": {
		path:  "/oregon/lot-nine",
		body:  `<h1>2.5 ACRES NEAR CHILOQUIN, OREGON</h1><p>$15,995</p><p>Tumblr</p><p>2.5 ACRES NEAR CHILOQUIN, OREGON</p><p>Tall pines.</p><p>PURCHASE OPTIONS:</p><p>Card</p>`,
		title: "2.5 ACRES NEAR CHILOQUIN, OREGON", state: "OR", status: "active", dollars: 15_995, acres: 2.5, descHas: "Tall pines", descNot: "Card",
	},
	"landsforyou": {
		path:  "/property/holbrook-20/",
		body:  `<h1>20 Acres near Holbrook</h1><p>$19,999</p><p>` + strings.Repeat("Painted desert views. ", 4) + `</p><p>APN = 1</p><p>County = Navajo</p><p>State = Arizona</p><p>Closest City = Holbrook</p>`,
		title: "20 Acres near Holbrook", county: "Navajo", state: "AZ", status: "active", dollars: 19_999, acres: 20, descHas: "Painted", descNot: "APN",
	},
	"livewater": {
		path:  "/properties/riffle/",
		body:  `<p>Under Contract</p><h1>Riffle House<br>Ennis, Montana</h1><p>$900,000</p><p>12 acres</p><h2>Details &amp; Features</h2><p>River frontage.</p><p>Similar Properties</p><p>More</p>`,
		title: "Riffle House", city: "Ennis", state: "MT", status: "under-contract", dollars: 900_000, acres: 12, descHas: "River frontage", descNot: "More",
	},
	"mirr": {
		path:  "/ranches/badger/",
		body:  `<h1>Badger Ranch</h1><p>Westcliffe, Colorado</p><p>$700,000</p><p>70 acres</p><h2>About This Ranch</h2><p>Aspen draws.</p><p>Meet Your Broker</p><p>Bio</p>`,
		title: "Badger Ranch", city: "Westcliffe", state: "CO", status: "active", dollars: 700_000, acres: 70, descHas: "Aspen", descNot: "Bio",
	},
	"ranchland": {
		path:  "/ranches-for-sale/utah/red-rim-101",
		body:  `<h1>Red Rim</h1><p>Kanab, Utah</p><p>$600,000</p><p>60 Acres Sold</p><h2>Property Information</h2><p>Red cliffs.</p><p>Close Details</p><p>End</p><script>{"latitude": "37.0475", "longitude": "-112.5263"}</script>`,
		title: "Red Rim", city: "Kanab", state: "UT", status: "sold", dollars: 600_000, acres: 60, descHas: "Red cliffs", descNot: "End", geo: true,
	},
	"swan": {
		path:  "/properties/elk-park",
		body:  `<p>Overview</p><p>Menu</p><h1>Elk Park</h1><p>Salmon, Idaho</p><p>$1,200,000</p><p>160 acres</p><h2>Overview</h2><p>Timber and springs.</p><p>LOCALE</p><p>Town</p>`,
		title: "Elk Park", city: "Salmon", state: "ID", status: "active", dollars: 1_200_000, acres: 160, descHas: "Timber", descNot: "Town",
	},
	// The rest share one loose layout.
	"coffman": {
		path:  "/property/blue-grouse/",
		body:  `<h1>Blue Grouse Lot</h1><p>Status: Pending</p><p>Acres: 5.5</p><p>List Price: $75,000</p><p>City: Davenport</p><p>Lincoln County, Washington</p><p>` + strings.Repeat("Well drilled and tested, power in the road. ", 5) + `</p><h3>More Properties</h3><p>$1,695,000</p><p>69 acres</p>`,
		title: "Blue Grouse Lot", city: "Davenport", county: "Lincoln", state: "WA", status: "under-contract", dollars: 75_000, acres: 5.5, descHas: "Well drilled", descNot: "69 acres",
	},
	"hciutah": { // the status is only in the title
		path:  "/property/monviso/",
		body:  `<h1>CLOSED: Monviso Lot 24</h1><p>Price: $90,000</p><p>Acres: 5</p><p>Utah</p>`,
		title: "CLOSED: Monviso Lot 24", state: "UT", status: "sold", dollars: 90_000, acres: 5,
	},
	"catron": { // names no state
		path:  "/property/lance-lane/",
		body:  `<h1>Lance Lane</h1><p>Taxes: $310</p><p>Price: $69,900</p><p>Acreage: 11.37</p>`,
		title: "Lance Lane", state: "NM", status: "active", dollars: 69_900, acres: 11.37,
	},
	"buymontana": {
		path:  "/crowbar-property/",
		body:  `<p>Post navigation</p><p>Crowbar Property</p><p>20 acres</p><p>$59,000</p><p>County:</p><p>Jefferson</p><p>Power:</p><p>At the road</p><p>Montana</p>`,
		title: "Crowbar Property", county: "Jefferson", state: "MT", status: "active", dollars: 59_000, acres: 20,
	},
}

func TestBrokerSite_Parse(t *testing.T) {
	for id, want := range brokerPages {
		t.Run(id, func(t *testing.T) {
			s, err := NewSiteScraper(id, Options{})
			if err != nil {
				t.Fatal(err)
			}
			pl, err := s.Parse(RawFetch{
				URL:  brokers[id].baseURL + want.path,
				Body: []byte("<html><head><title>" + cmp.Or(want.head, want.title) + "</title></head><body>" + want.body + "</body></html>"),
			})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct{ field, got, want string }{
				{"title", pl.Title, want.title}, {"city", pl.Address.City, want.city}, {"county", pl.Address.County, want.county},
				{"state", pl.Address.State, want.state}, {"status", pl.SourceStatus, want.status},
			} {
				if c.got != c.want {
					t.Errorf("%s = %q, want %q", c.field, c.got, c.want)
				}
			}
			if pl.PriceCents == nil || *pl.PriceCents != want.dollars*100 {
				t.Errorf("price = %v, want $%d", pl.PriceCents, want.dollars)
			}
			if pl.Acres == nil || *pl.Acres != want.acres {
				t.Errorf("acres = %v, want %v", pl.Acres, want.acres)
			}
			if !strings.Contains(pl.Description, want.descHas) || (want.descNot != "" && strings.Contains(pl.Description, want.descNot)) {
				t.Errorf("description = %q, want %q in it and not %q", pl.Description, want.descHas, want.descNot)
			}
			if want.geo != (pl.Location != nil) {
				t.Errorf("location = %v", pl.Location)
			}
			if _, err := s.Parse(RawFetch{Body: []byte("<html><body><p>Page not found</p></body></html>")}); err == nil {
				t.Error("a page without a listing parsed without an error")
			}
		})
	}
}

func TestBrokers_Config(t *testing.T) {
	for id, cfg := range brokers {
		if cfg.name == "" || !strings.HasPrefix(cfg.baseURL, "https://") || strings.HasSuffix(cfg.baseURL, "/") {
			t.Errorf("%s: bad name or base URL %q", id, cfg.baseURL)
		}
		if cfg.interval < time.Second {
			t.Errorf("%s: requests only %v apart", id, cfg.interval)
		}
		if len(cfg.sitemaps) == 0 || cfg.listing.SubexpIndex("id") < 0 || cfg.end == nil {
			t.Errorf("%s: needs a sitemap, a listing pattern with an id, and an end", id)
		}
		if _, ok := brokerPages[id]; !ok && !cfg.loose {
			t.Errorf("%s: no page in brokerPages", id)
		}
	}
}

func TestBrokerSite_DiscoverSkipsOtherStates(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sitemap.xml" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`<urlset>
<url><loc>` + srv.URL + `/ranches-for-sale/utah/red-rim-101</loc></url>
<url><loc>` + srv.URL + `/ranches-for-sale/texas/flat-102</loc></url>
<url><loc>` + srv.URL + `/ranches-for-sale/sold-properties/old-103</loc></url>
<url><loc>` + srv.URL + `/about</loc></url></urlset>`))
	}))
	defer srv.Close()
	for _, tc := range []struct {
		states []string
		want   []string
	}{
		{nil, []string{"red-rim-101", "flat-102", "old-103"}},
		{[]string{"UT", "MT"}, []string{"red-rim-101"}},
	} {
		cfg := brokers["ranchland"]
		cfg.baseURL, cfg.interval = srv.URL, time.Millisecond
		s, err := newBroker("ranchland", cfg, Options{States: tc.states})
		if err != nil {
			t.Fatal(err)
		}
		refs, err := s.Discover(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, r := range refs {
			got = append(got, r.SourceListingID)
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("states %v: got %v, want %v", tc.states, got, tc.want)
		}
	}
}
