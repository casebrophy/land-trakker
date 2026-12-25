package scraper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// brokerConfig describes a site that needs no code of its own: a sitemap of
// listings, and pages with a header (title, status, price, place, acres) above
// a description. See brokers.go.
type brokerConfig struct {
	name     string
	baseURL  string
	interval time.Duration
	// sitemaps are paths on the site. A sitemap index is followed for the
	// entries that match nested.
	sitemaps []string
	nested   *regexp.Regexp
	// anyDate ignores the sitemap's dates, for sites that don't keep them up.
	anyDate bool
	// listing matches a listing's URL path. The group "id" is the listing ID,
	// and the optional group "state" names the state.
	listing *regexp.Regexp

	// beforeTitle matches the line above the title, for pages whose H1 isn't the
	// title. Without it the title is the H1.
	beforeTitle *regexp.Regexp
	// shortTitle uses only the first line of the H1, where the rest is the place.
	shortTitle bool
	// titleAcres trusts the acreage in the title, and then the first one in the
	// description, over the rest of the header.
	titleAcres bool
	// loose is for sites whose layout isn't known in detail (see local). The page
	// title stands in for a missing H1, and the price, status and acreage may come
	// from anywhere in the listing instead of only from its header.
	loose bool
	// The header runs from this many lines above the title to the description,
	// and at most maxHeader lines below the title.
	above int
	// start holds the lines that may come before the description, in order of
	// preference. lastStart picks the last one on the page instead of the first
	// after the title, for sites that repeat it in a menu.
	start     []string
	lastStart bool
	end       *regexp.Regexp
	// descAt finds the description's first line for sites that have no line
	// before it to go by. It replaces start, and doesn't end the header.
	descAt func(p page, title int) int
	// headerEnd is the first line that is no longer part of the header, for
	// sites with a form or menu between the header and the description.
	headerEnd *regexp.Regexp
	// status matches a status that isn't on a line of its own.
	status *regexp.Regexp
	// price finds a price in the whole text, for sites whose header shows
	// another amount such as a bid.
	price *regexp.Regexp
	// geo finds latitude and longitude in the raw page. Only set it to a pattern
	// that can't match a map of other listings.
	geo *regexp.Regexp
	// facts maps attribute names to the line that comes before their value.
	facts map[string]string
	// state is where the broker works, for listings that don't name a state.
	state string
	// keyValue reads facts written as "KEY = value" on one line.
	keyValue bool
	photo    *regexp.Regexp
}

const maxHeader = 45

// BrokerSite scrapes one site described by a brokerConfig.
type BrokerSite struct {
	site
	cfg    brokerConfig
	states []string
}

var _ Scraper = (*BrokerSite)(nil)

func newBroker(id string, cfg brokerConfig, opts Options) (*BrokerSite, error) {
	s, err := newSite(id, cfg.name, cfg.baseURL, cfg.interval, opts)
	if err != nil {
		return nil, err
	}
	return &BrokerSite{site: s, cfg: cfg, states: opts.States}, nil
}

// ParserVersion implements Scraper.
func (b *BrokerSite) ParserVersion() string { return b.source.ID + ".v1" }

// Discover implements Scraper.
func (b *BrokerSite) Discover(ctx context.Context) ([]ListingRef, error) {
	queue := make([]string, 0, len(b.cfg.sitemaps))
	for _, path := range b.cfg.sitemaps {
		queue = append(queue, b.source.BaseURL+path)
	}
	var refs []ListingRef
	listings := 0
	seen := make(map[string]bool)
	for len(queue) > 0 {
		entries, err := b.sitemap(ctx, queue[0])
		if err != nil {
			return nil, err
		}
		queue = queue[1:]
		for _, e := range entries {
			if seen[e.Loc] {
				continue
			}
			seen[e.Loc] = true
			if b.cfg.nested != nil && b.cfg.nested.MatchString(e.Loc) {
				queue = append(queue, e.Loc)
				continue
			}
			id, state := b.match(e.Loc)
			if id == "" || seen["id:"+id] {
				continue
			}
			seen["id:"+id] = true
			listings++
			// A path that names no state is a section of its own, such as "sold-properties".
			if len(b.states) > 0 && b.cfg.listing.SubexpIndex("state") >= 0 && !slices.Contains(b.states, state) {
				continue
			}
			ref := ListingRef{SourceListingID: id, URL: e.Loc, Summary: map[string]any{}}
			if t, ok := parseLastMod(e.LastMod); ok && !b.cfg.anyDate {
				if t.Before(b.since) {
					continue
				}
				ref.Summary[SummaryModifiedAt] = t
			}
			refs = append(refs, ref)
		}
	}
	if listings == 0 {
		return nil, fmt.Errorf("no listings in the sitemap of %s; the site may have changed", b.source.BaseURL)
	}
	return refs, nil
}

// match returns the listing ID in a URL, or "" if it isn't a listing, and the
// two-letter state if the URL names one.
func (b *BrokerSite) match(u string) (id, state string) {
	path, ok := strings.CutPrefix(u, b.source.BaseURL)
	if !ok {
		return "", ""
	}
	m := b.cfg.listing.FindStringSubmatch(path)
	if m == nil {
		return "", ""
	}
	if i := b.cfg.listing.SubexpIndex("state"); i >= 0 {
		state = stateFromSlug(m[i])
	}
	return m[b.cfg.listing.SubexpIndex("id")], state
}

// stateFromSlug reads "new-mexico", "NewMexico" or "newmexico".
func stateFromSlug(s string) string {
	squash := func(s string) string {
		return strings.ToLower(strings.NewReplacer("-", "", "_", "", " ", "").Replace(s))
	}
	for name, code := range stateCodes {
		if squash(name) == squash(s) {
			return code
		}
	}
	return ""
}

func parseLastMod(s string) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339, "2006-01-02T15:04Z07:00", time.DateOnly} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

var (
	reGenericTitle  = regexp.MustCompile(`(?i)^(?:— specializing in .*|property details?|listings?|for sale|details|properties|home|.{0,2})$`)
	reTitleSuffix   = regexp.MustCompile(` +[|–—»] .*$| - [^-]*(?:Realty|Real Estate|Land Co|Properties|Brokers)[^-]*$`)
	reOtherListings = regexp.MustCompile(`(?i)^(?:more properties|(?:similar|related|other|more|nearby|recent|featured|suggested|you may also like).{0,12}(?:propert|listing|homes|land).*|you may also like.*)$`)
	reStatusValue   = regexp.MustCompile(`(?i)sold|closed|pending|contract|active|available|for sale|off market|contingent|withdrawn|expired`)

	reTitleStatus = regexp.MustCompile(`(?i)^closed\b|\b(?:sold|under contract|sale pending|pending|off market)\b`)

	reAnyGeo = regexp.MustCompile(`"latitude":\s*"?(-?\d+\.\d{3,})"?,\s*"longitude":\s*"?(-?\d+\.\d{3,})|data-lat="(-?\d+\.\d{3,})"\s+data-(?:lng|long|lon|longitude)="(-?\d+\.\d{3,})"`)

	// reBanner matches a whole line that gives a listing's status.
	reBanner = regexp.MustCompile(`(?i)^(?:- )?(?:(?:just |recently )?sold(?: out| property)?(?:[:!]? ?\d{4})?[:!]?|(?:sale |offer )?pending\b.{0,20}|(?:under|in) (?:contract|escrow).{0,20}|off[ -]market|on hold|withdrawn|inactive|no longer available)$`)

	reHeaderPrice = regexp.MustCompile(`\$\s*\d[\d,]*(?:\.\d+)?`)
	reNotPrice    = regexp.MustCompile(`(?i)/\s*mo|month|down|per acre|/\s*acre|deposit|tax|original|dues|hoa|save\b`)
	reBarePrice   = regexp.MustCompile(`^(\d{1,3}(?:,\d{3})+)(?: USD)?$`)
	reDeeded      = regexp.MustCompile(`(?i)^\s*(\d[\d,]*(?:\.\d+)?)\s*(?:±|\+/-)?\s*(?:deeded|total)$`)

	stateNames = func() string {
		names := make([]string, 0, 2*len(stateCodes))
		for name, code := range stateCodes {
			names = append(names, strings.ToUpper(name[:1])+name[1:], code)
		}
		for i, n := range names {
			// "new mexico" is written "New Mexico".
			if first, second, ok := strings.Cut(n, " "); ok {
				names[i] = first + " " + strings.ToUpper(second[:1]) + second[1:]
			}
		}
		// Longest first, so that "West Virginia" isn't read as "Virginia".
		slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
		return strings.Join(names, "|")
	}()

	reCityState   = regexp.MustCompile(`(?:^|[,|(-] ?|\b(?i:near|in|of) )((?:[A-Z][\w.'’]*)(?: [A-Z][\w.'’]*){0,3}), ?(` + stateNames + `)\b`)
	reCountyLine  = regexp.MustCompile(`^(?:[A-Z][\w .]+ \| )?\(?((?:[A-Z][\w.']*)(?: (?:and )?[A-Z][\w.']*){0,3}) County\b`)
	reCountyState = regexp.MustCompile(`(?:\b(?:Area|Acreage|Scenic|Central|Northern|Southern|Eastern|Western|Beautiful|Remote|Rural|Ranch) )?((?:[A-Z][\w.']*)(?: [A-Z][\w.']*){0,2}) (?:County|Co\.?),? ?(` + stateNames + `)\b`)
	reCountyText  = regexp.MustCompile(`\b(?:in|of|to|[Aa]rea) ((?:[A-Z][\w.']*)(?: [A-Z][\w.']*){0,2}) County\b`)
	reZipOnly     = regexp.MustCompile(`\b\d{5}\b`)
	reZip         = regexp.MustCompile(`(?:` + stateNames + `),? (\d{5})\b`)
	reSlugZip     = regexp.MustCompile(`-[a-z]{2}-(\d{5})/?$`)
	// reStreet matches a street that runs into the city, as in "LINN ST. CHILOQUIN".
	reStreet     = regexp.MustCompile(`(?i)^.+ (?:st|dr|rd|ave|ln|ct|way|blvd|hwy|loop|trl|trail|cir|pl)\b\.? *`)
	reStreetCity = regexp.MustCompile(`(?i)\b(?:st|dr|rd|ave|ln|ct|way|blvd|hwy|loop|trl|trail|cir|circle|pl|ter)\b\.? ([a-z ]+), ?(` + stateNames + `)$`)
	reNamedState = regexp.MustCompile(`\b(` + stateNames + `)\b`)
)

// Parse implements Scraper.
func (b *BrokerSite) Parse(raw RawFetch) (ParsedListing, error) {
	p, err := parsePage(raw.Body)
	if err != nil {
		return ParsedListing{}, fmt.Errorf("parse HTML: %w", err)
	}
	title, at := p.H1, p.h1At
	if b.cfg.beforeTitle != nil {
		title = ""
		if i := slices.IndexFunc(p.Lines, b.cfg.beforeTitle.MatchString); i >= 0 && i+1 < len(p.Lines) {
			title, at = strings.Trim(p.Lines[i+1], "* "), i+1
		}
	}
	if b.cfg.loose && (at < 0 || reGenericTitle.MatchString(title)) && len(p.Lines) > 1 {
		title, at = strings.TrimSpace(reTitleSuffix.ReplaceAllString(p.Lines[0], "")), 0
		// Skip the menu if the title is repeated below it.
		if i := p.index(title, 1); i > 0 {
			at = i
		}
	}
	if at < 0 || title == "" {
		return ParsedListing{}, fmt.Errorf("%s: title not found", b.source.ID)
	}
	if name, ok := strings.CutSuffix(p.Lines[0], title); ok && b.cfg.loose && len(name) > 5 {
		title = strings.TrimRight(name, " |–—-") // the heading is the company's name
	}
	if b.cfg.shortTitle {
		title = p.Lines[at]
	}

	desc := b.descriptionAt(p, at)
	limit := min(at+maxHeader, len(p.Lines))
	if desc >= 0 && b.cfg.descAt == nil {
		limit = min(limit, desc)
	}
	if b.cfg.loose {
		b.cfg.headerEnd = reOtherListings
	}
	if b.cfg.headerEnd != nil {
		for i := at + 1; i < limit; i++ {
			if b.cfg.headerEnd.MatchString(p.Lines[i]) {
				limit = i
			}
		}
	}
	header := p.Lines[max(0, at-b.cfg.above):limit]

	pl := b.parsed(raw)
	pl.Title = title
	pl.SourceStatus = "active"
	for _, line := range header {
		if reBanner.MatchString(line) {
			pl.SourceStatus = normalizeStatus(line)
			pl.StructuredAttrs["source_status"] = line
			break
		}
	}
	if b.cfg.status != nil {
		if m := b.cfg.status.FindString(strings.Join(p.Lines, " ")); m != "" {
			pl.SourceStatus = normalizeStatus(m)
			pl.StructuredAttrs["source_status"] = m
		}
	}
	// Shops say it only in the page's markup.
	if b.cfg.loose && pl.SourceStatus == "active" && bytes.Contains(raw.Body, []byte("schema.org/OutOfStock")) && !bytes.Contains(raw.Body, []byte("schema.org/InStock")) {
		pl.SourceStatus = "sold"
		pl.StructuredAttrs["source_status"] = "OutOfStock"
	}
	if desc >= 0 {
		pl.Description = p.text(desc, b.cfg.end.MatchString)
	}
	b.price(&pl, p, header)
	b.acres(&pl, header)
	var city, zip string
	if b.cfg.loose {
		city, zip = b.looseFields(&pl, p, at)
	}
	for name, label := range b.cfg.facts {
		if v := b.fact(p, label, at); v != "" {
			pl.StructuredAttrs[name] = v
		}
	}
	_, state := b.match(raw.URL)
	if state == "" {
		state = stateCode(attrString(pl, "state"))
	}
	if m := reCountyValue.FindStringSubmatch(attrString(pl, "county")); m != nil {
		pl.Address = &Address{State: state, County: trimCounty(m[1])}
		if state == "" {
			pl.Address.State = stateCode(m[2])
		}
	}
	place(&pl, header, state)
	if city != "" {
		pl.Address.City = city
	}
	if zip != "" {
		pl.Address.Zip = zip
	}
	if m := reSlugZip.FindStringSubmatch(raw.URL); b.cfg.loose && m != nil && pl.Address.Zip == "" {
		pl.Address.Zip = m[1]
	}
	if pl.Address.State == "" && b.cfg.state != "" {
		pl.Address.State = b.cfg.state
		pl.State = strPtr(b.cfg.state)
	}

	if b.cfg.geo != nil {
		if m := b.cfg.geo.FindSubmatch(raw.Body); m != nil {
			pl.Location = parseLatLng(string(m[1]), string(m[2]))
		}
	}
	if b.cfg.loose {
		// The last pair on the page: an office's own position comes first.
		if all := reAnyGeo.FindAllSubmatch(raw.Body, -1); all != nil {
			m := all[len(all)-1]
			pl.Location = parseLatLng(string(m[1])+string(m[3]), string(m[2])+string(m[4]))
		}
	}
	if b.cfg.photo != nil {
		for _, img := range p.Images {
			if b.cfg.photo.MatchString(img.Src) {
				pl.Photos = append(pl.Photos, img.Src)
			}
		}
	}
	if pl.PriceCents == nil && pl.Acres == nil {
		return ParsedListing{}, errors.New(b.source.ID + ": page has neither price nor acres; not a listing")
	}
	return pl, nil
}

// minLoosePrice is $1,000, below which a dollar amount isn't a land price.
const minLoosePrice = 1000_00

// looseFields fills in what the header didn't have from labels further down.
func (b *BrokerSite) looseFields(pl *ParsedListing, p page, at int) (city, zip string) {
	if m := reTitleStatus.FindString(pl.Title); m != "" {
		pl.SourceStatus = normalizeStatus(m)
		pl.StructuredAttrs["source_status"] = m
	}
	if pl.PriceCents != nil && *pl.PriceCents < minLoosePrice {
		pl.PriceCents = nil // a tax or a payment
	}
	end := min(at+400, len(p.Lines))
	for i := at + 1; i < end; i++ {
		if reOtherListings.MatchString(p.Lines[i]) {
			end = i
		}
	}
	for i := at; i < end; i++ {
		label, value, _ := strings.Cut(p.Lines[i], ":")
		value = strings.TrimSpace(value)
		if value == "" && i+1 < end {
			value = strings.TrimLeft(p.Lines[i+1], ": ")
		}
		switch strings.ToLower(strings.TrimSpace(label)) {
		case "city", "city/town":
			if len(value) < 30 && !strings.ContainsAny(value, ",:$") {
				city = value
			}
		case "zip", "zip code", "state/zip", "postal code":
			zip = reZipOnly.FindString(value)
		case "price", "list price", "listing price", "asking price", "offered at":
			if value == "$" && i+2 < end {
				value = p.Lines[i+2] // the sign is its own element
			}
			if pl.PriceCents == nil {
				pl.PriceCents = dollarsToCents(value)
			}
			if m := reBarePrice.FindStringSubmatch(value); pl.PriceCents == nil && m != nil {
				pl.PriceCents = amountToCents(m[1])
			}
			if m := reTitleStatus.FindString(value); m != "" {
				pl.SourceStatus = normalizeStatus(m)
				pl.StructuredAttrs["source_status"] = m
			}
		case "status", "property status", "listing status":
			if reStatusValue.MatchString(value) {
				pl.SourceStatus = normalizeStatus(value)
				pl.StructuredAttrs["source_status"] = value
			}
		case "acres", "acreage", "lot size", "total acres", "lot size (acres)", "land area", "lot acres", "property size", "size":
			if n := positiveNumber(value); n != nil && (strings.HasPrefix(strings.ToLower(label), "acre") || strings.HasSuffix(strings.ToLower(label), "acres") || reAnyAcres.MatchString(value)) {
				pl.Acres = n
			}
		case "county", "county/area":
			if m := reCountyValue.FindStringSubmatch(value); m != nil && len(value) < 40 && !reStatusValue.MatchString(value) {
				pl.StructuredAttrs["county"] = value
			}
		}
	}
	for i := at; i < end && pl.PriceCents == nil; i++ {
		if line := p.Lines[i]; len(line) < 60 && reHeaderPrice.MatchString(line) && !reNotPrice.MatchString(line) &&
			(i == at || len(p.Lines[i-1]) > 40 || !reNotPrice.MatchString(p.Lines[i-1])) {
			if cents := dollarsToCents(line); cents != nil && *cents >= minLoosePrice {
				pl.PriceCents = cents
			}
		}
	}
	// Some sites put square feet in the acreage field.
	if pl.Acres != nil && pl.PriceCents != nil && *pl.Acres > 5000 && float64(*pl.PriceCents)/100 < 50**pl.Acres {
		acres := math.Round(*pl.Acres/435.60) / 100
		pl.Acres = &acres
	}
	return city, zip
}

// fact returns the value of a label at or after from, or "".
func (b *BrokerSite) fact(p page, label string, from int) string {
	if b.cfg.keyValue {
		for _, line := range p.Lines[from:] {
			if v, ok := strings.CutPrefix(line, label+" ="); ok {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	if i := p.index(label, from); i >= 0 && i+1 < len(p.Lines) {
		return strings.TrimLeft(p.Lines[i+1], ": ")
	}
	return ""
}

func attrString(pl ParsedListing, key string) string {
	s, _ := pl.StructuredAttrs[key].(string)
	return s
}

// descriptionAt returns the index of the description's first line, or -1.
func (b *BrokerSite) descriptionAt(p page, title int) int {
	if b.cfg.descAt != nil {
		return b.cfg.descAt(p, title)
	}
	for _, label := range b.cfg.start {
		found := -1
		for i := p.index(label, title+1); i >= 0; i = p.index(label, i+1) {
			found = i
			if !b.cfg.lastStart {
				break
			}
		}
		if found >= 0 {
			return found + 1
		}
	}
	return -1
}

func (b *BrokerSite) price(pl *ParsedListing, p page, header []string) {
	if b.cfg.price != nil {
		if m := b.cfg.price.FindStringSubmatch(strings.Join(p.Lines, " ")); m != nil {
			pl.PriceCents = amountToCents(m[1])
		}
		return
	}
	for i, line := range header {
		next := ""
		if i+1 < len(header) {
			next = header[i+1]
		}
		line, _, _ = strings.Cut(line, "(") // "$960,000 (+/-$6,000 per acre)"
		if b.cfg.loose && len(line) > 120 {
			continue // prose that mentions an amount
		}
		if !reHeaderPrice.MatchString(line) || reNotPrice.MatchString(line) || strings.HasPrefix(next, "/") {
			continue
		}
		if i > 0 && strings.HasSuffix(header[i-1], ":") && reNotPrice.MatchString(header[i-1]) {
			continue
		}
		pl.PriceCents = dollarsToCents(line)
		return
	}
}

func (b *BrokerSite) acres(pl *ParsedListing, header []string) {
	if b.cfg.titleAcres {
		if pl.Acres = acresFromText(pl.Title); pl.Acres != nil {
			return
		}
		if m := reAnyAcres.FindStringSubmatch(pl.Description); m != nil {
			pl.Acres = positiveNumber(m[1])
			return
		}
	}
	for i, line := range header {
		if m := reDeeded.FindStringSubmatch(line); m != nil {
			pl.Acres = positiveNumber(m[1])
			return
		}
		if (line == "Acres" || line == "Acres:" || line == "Acreage:") && i+1 < len(header) {
			if n := positiveNumber(header[i+1]); n != nil {
				pl.Acres = n
				return
			}
		}
		// A long line is prose that mentions acres, not the acreage field.
		if m := reAnyAcres.FindStringSubmatch(line); m != nil && len(line) < 120 {
			pl.Acres = positiveNumber(m[1])
			return
		}
	}
	if pl.Acres = acresFromText(pl.Title); pl.Acres == nil {
		pl.Acres = acresFromText(pl.Description)
	}
}

// place fills in the location from the most reliable text that has it: the
// header's own lines, then the title and description. state is what the URL says.
func place(pl *ParsedListing, header []string, state string) {
	if pl.Address == nil {
		pl.Address = &Address{State: state}
	}
	a := pl.Address
	set := func(city, county, st string) {
		if st = stateCode(st); st != "" && a.State != "" && st != a.State {
			return // names a place in another state
		}
		if a.State == "" {
			a.State = st
		}
		if a.City == "" && !strings.HasSuffix(city, " County") {
			a.City = strings.TrimSpace(reStreet.ReplaceAllString(city, ""))
		}
		if a.County == "" {
			a.County = trimCounty(county)
		}
	}
	for i, line := range header {
		if i+1 < len(header) {
			value := strings.TrimLeft(header[i+1], ": ")
			switch strings.TrimSuffix(line, ":") {
			case "County":
				if m := reCountyValue.FindStringSubmatch(value); m != nil && !reStatusValue.MatchString(value) {
					set("", m[1], m[2])
				}
			case "COUNTY": // the label is below the value
				if i > 0 && len(header[i-1]) < 25 {
					set("", header[i-1], "")
				}
			case "State":
				set("", "", value)
			}
		}
		if len(line) > 160 || strings.Contains(line, "COORDINATES") {
			continue
		}
		if m := reCountyState.FindStringSubmatch(line); m != nil {
			set("", m[1], m[2])
		} else if m := reCountyLine.FindStringSubmatch(line); m != nil {
			set("", m[1], "")
		} else if m := reCityState.FindStringSubmatch(line); m != nil {
			set(m[1], "", m[2])
		} else if code := stateCode(line); code != "" && len(line) > 2 {
			set("", "", line)
		}
		if m := reZip.FindStringSubmatch(line); m != nil && a.Zip == "" {
			a.Zip = m[1]
		}
	}
	if m := reStreetCity.FindStringSubmatch(pl.Title); m != nil && a.City == "" {
		set(m[1], "", strings.ToUpper(m[2]))
	}
	for _, text := range []string{pl.Title, pl.Description} {
		if a.County == "" {
			if m := reCountyState.FindStringSubmatch(text); m != nil {
				set("", m[1], m[2])
			} else if m := reCountyText.FindStringSubmatch(text); m != nil {
				set("", m[1], "")
			}
		}
		if a.City == "" || a.State == "" {
			if m := reCityState.FindStringSubmatch(text); m != nil {
				set(m[1], "", m[2])
			}
		}
	}
	if a.State == "" {
		if m := reNamedState.FindStringSubmatch(pl.Title + " " + pl.Description); m != nil && len(m[1]) > 2 {
			a.State = stateCode(m[1])
		}
	}
	pl.State, pl.County = strPtr(a.State), strPtr(a.County)
}

var reCountyValue = regexp.MustCompile(`^([A-Z][\w.' ]*?)(?: County)?(?:, ?(` + stateNames + `))?$`)

// reBoilerplate matches long lines that aren't about the property.
var reBoilerplate = regexp.MustCompile(`(?i)cookie|consent|personal information|privacy|opt out|newsletter|data relating to|sources deemed|owning a home is a great|premiere real estate`)

var reLooseEnd = regexp.MustCompile(`(?i)^(?:more properties.*|contact(?: us| agent| broker| the .*| me)?|request (?:more )?info.*|schedule .*|send(?: message)?|share.*|print.*|similar .*|related .*|nearby .*|other (?:listings|properties).*|mortgage calculator.*|location|map|property (?:map|location|details|features)|features|amenities|listing agent.*|listed by.*|presented by.*|courtesy of.*|disclaimer.*|address|video.*|gallery|photos?|documents?|downloads?|leave a (?:reply|comment).*|privacy policy|name ?\*?|first name ?\*?|email ?\*?|back to .*|©.*|copyright.*|.*all rights reserved.*|posted in|tagged)$`)

// local describes a small brokerage's site whose layout wasn't studied: listings
// are at base + the pattern listing, and the sitemaps name them.
func local(name, base, listing string, sitemaps ...string) brokerConfig {
	return brokerConfig{
		name:     name,
		baseURL:  base,
		interval: 2 * time.Second,
		sitemaps: sitemaps,
		nested:   regexp.MustCompile(`\.xml(?:\.gz)?(?:\?.*)?$`),
		listing:  regexp.MustCompile(listing),
		loose:    true,
		above:    1,
		descAt: func(p page, title int) int {
			for i := title + 1; i < min(title+250, len(p.Lines)); i++ {
				if reOtherListings.MatchString(p.Lines[i]) {
					return -1
				}
				if len(p.Lines[i]) > 140 && !reBoilerplate.MatchString(p.Lines[i]) {
					return i
				}
			}
			return -1
		},
		end: reLooseEnd,
	}
}

// in sets the state for listings that don't name one.
func (c brokerConfig) in(state string) brokerConfig {
	c.state = state
	return c
}

// soldWhen names the page text that means a listing is gone.
func (c brokerConfig) soldWhen(pattern string) brokerConfig {
	c.status = regexp.MustCompile(pattern)
	return c
}

// with sets the attributes to read and the line above the title.
func (c brokerConfig) with(beforeTitle string, facts map[string]string) brokerConfig {
	c.beforeTitle = regexp.MustCompile(beforeTitle)
	c.facts = facts
	return c
}
