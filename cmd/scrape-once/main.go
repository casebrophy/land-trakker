// Command scrape-once runs one source's scraper once.
//
// With DATABASE_URL set, listings are saved to the database and later runs
// fetch only what the site has changed since. -out also writes them as JSON
// lines, and works without a database.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cbrophy/land_trakker/business/domain/listing"
	"github.com/cbrophy/land_trakker/business/domain/source"
	"github.com/cbrophy/land_trakker/business/sdk/listingbus"
	"github.com/cbrophy/land_trakker/business/sdk/sourcebus"
	"github.com/cbrophy/land_trakker/foundation/geocode"
	"github.com/cbrophy/land_trakker/foundation/scraper"
	"github.com/cbrophy/land_trakker/storage/listingdb"
	"github.com/cbrophy/land_trakker/storage/sourcedb"
)

type options struct {
	source    string
	since     time.Duration
	limit     int
	states    []string
	out       string
	timeout   time.Duration
	userAgent string
}

func main() {
	var o options
	var states string
	flag.StringVar(&o.source, "source", "", "source to scrape: fakebroker, "+strings.Join(scraper.SiteScraperIDs(), ", "))
	flag.DurationVar(&o.since, "since", 270*24*time.Hour, "only listings the site changed this recently; 0 for all, which includes years of sold ones")
	flag.IntVar(&o.limit, "limit", 0, "fetch at most this many listings; 0 for no limit")
	flag.StringVar(&states, "states", "", "with -out, write only these states, such as ID,MT,WY; also skips other states' pages on sites whose URLs name the state")
	flag.StringVar(&o.out, "out", "", "write listings to this file as JSON lines")
	flag.DurationVar(&o.timeout, "timeout", 3*time.Hour, "stop after this long")
	flag.StringVar(&o.userAgent, "user-agent", scraper.DefaultUserAgent, "User-Agent header to send")
	flag.Parse()

	if o.source == "" {
		flag.PrintDefaults()
		os.Exit(1)
	}
	for s := range strings.SplitSeq(states, ",") {
		if s = strings.ToUpper(strings.TrimSpace(s)); s != "" {
			o.states = append(o.states, s)
		}
	}

	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	result, err := run(ctx, o, os.Getenv("DATABASE_URL"), log)
	if err != nil {
		log.Error("scrape failed", "source", o.source, "error", err)
		os.Exit(1)
	}
	log.Info("scrape completed",
		"source", o.source,
		"run_id", result.RunID,
		"discovered", result.Discovered,
		"fetched", result.Fetched,
		"parsed", result.Parsed,
		"errors", result.Errors,
		"duration_ms", result.Duration.Milliseconds(),
	)
	if result.Errors > 0 {
		os.Exit(1)
	}
}

func run(ctx context.Context, o options, databaseURL string, log *slog.Logger) (result scraper.RunResult, err error) {
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()

	s, err := newScraper(o)
	if err != nil {
		return scraper.RunResult{}, err
	}

	var sc sourceStore = newMainSourceCore(sourceConfig(s.Source()))
	var lc listingStore = newMainListingCore()
	if databaseURL != "" {
		pool, err := pgxpool.New(ctx, databaseURL)
		if err != nil {
			return scraper.RunResult{}, fmt.Errorf("open database: %w", err)
		}
		defer pool.Close()
		sources := sourcebus.NewCore(sourcedb.NewStore(pool), log)
		if err := ensureSource(ctx, sources, s.Source()); err != nil {
			return scraper.RunResult{}, err
		}
		sc = sources
		lc = listingbus.NewCore(listingdb.NewStore(pool), geocode.CentroidGeocoder{}, log)
	} else if o.out == "" {
		log.Warn("neither DATABASE_URL nor -out is set, so nothing will be saved")
	}

	if o.out != "" {
		f, err := os.Create(o.out)
		if err != nil {
			return scraper.RunResult{}, err
		}
		defer func() { err = errors.Join(err, f.Close()) }()
		lc = &jsonListings{listingStore: lc, out: f, states: o.states}
	}

	// Each run is a new process with nothing to compare against, so the scraper
	// is wrapped to skip what is already stored and unchanged.
	pending := &pendingOnly{Scraper: s, sources: sc, limit: o.limit}
	return scraper.NewOrchestrator(sc, lc, nil, log).RunOnce(ctx, pending, 0)
}

func newScraper(o options) (scraper.Scraper, error) {
	if o.source == "fakebroker" {
		return scraper.NewFakeBroker(), nil
	}
	opts := scraper.Options{UserAgent: o.userAgent, States: o.states}
	if o.since > 0 {
		opts.Since = time.Now().Add(-o.since)
	}
	return scraper.NewSiteScraper(o.source, opts)
}

// sourceStore and listingStore are what the orchestrator needs. The business
// cores satisfy them, and so do the in-memory versions below.
type sourceStore interface {
	QuerySource(ctx context.Context, id string) (source.Source, error)
	QueryLatestRun(ctx context.Context, sourceID string) (*source.ScrapeRun, error)
	StartRun(ctx context.Context, sourceID string, now time.Time) (source.ScrapeRun, error)
	FinishRun(ctx context.Context, run source.ScrapeRun) error
	CreateRawFetch(ctx context.Context, rf source.RawFetch) (source.RawFetch, error)
	QueryRawFetchesByListing(ctx context.Context, sourceID, sourceListingID string) ([]source.RawFetch, error)
}

type listingStore interface {
	UpsertFromParsed(ctx context.Context, pl scraper.ParsedListing, rawFetchID int64, now time.Time) (listing.Listing, listing.ListingSnapshot, error)
	RecordParseAttempt(ctx context.Context, pa listing.ParseAttempt) (listing.ParseAttempt, error)
	QueryListingBySource(ctx context.Context, sourceID, sourceListingID string) (listing.Listing, error)
}

// ensureSource adds the source's row on its first run. An existing row is left
// as it is, so that a source can be disabled in the database.
func ensureSource(ctx context.Context, sources *sourcebus.Core, src scraper.Source) error {
	_, err := sources.QuerySource(ctx, src.ID)
	if errors.Is(err, pgx.ErrNoRows) {
		_, err = sources.CreateSource(ctx, sourceConfig(src))
	}
	if err != nil {
		return fmt.Errorf("source %q: %w", src.ID, err)
	}
	return nil
}

func sourceConfig(src scraper.Source) source.Source {
	return source.Source{
		ID:                             src.ID,
		DisplayName:                    src.DisplayName,
		BaseURL:                        src.BaseURL,
		Enabled:                        true,
		RateLimitMS:                    int(src.RateLimit.Milliseconds()),
		Concurrency:                    src.Concurrency,
		UserAgent:                      src.UserAgent,
		RespectRobots:                  src.RespectRobots,
		AbsenceDaysBeforeStale:         src.AbsenceDaysBeforeStale,
		AbsenceDaysBeforeInactive:      src.AbsenceDaysBeforeInactive,
		ConsecutiveMissedRunsThreshold: src.ConsecutiveMissedRunsThreshold,
		MinResultRatioForInactivation:  src.MinResultRatioForInactivation,
	}
}

// pendingOnly drops listings that were fetched after the site last changed
// them, then applies the limit.
type pendingOnly struct {
	scraper.Scraper
	sources sourceStore
	limit   int
}

func (p *pendingOnly) Discover(ctx context.Context) ([]scraper.ListingRef, error) {
	refs, err := p.Scraper.Discover(ctx)
	if err != nil {
		return nil, err
	}
	var pending []scraper.ListingRef
	for _, ref := range refs {
		if p.limit > 0 && len(pending) == p.limit {
			break
		}
		if modified, ok := ref.Summary[scraper.SummaryModifiedAt].(time.Time); ok {
			fetches, err := p.sources.QueryRawFetchesByListing(ctx, p.Source().ID, ref.SourceListingID)
			if err != nil {
				return nil, fmt.Errorf("look up earlier fetches: %w", err)
			}
			if slices.ContainsFunc(fetches, func(f source.RawFetch) bool { return f.FetchedAt.After(modified) }) {
				continue
			}
		}
		pending = append(pending, ref)
	}
	return pending, nil
}

// jsonListings writes each listing as a line of JSON before storing it.
type jsonListings struct {
	listingStore
	out    io.Writer
	states []string // empty for all
}

func (j *jsonListings) UpsertFromParsed(ctx context.Context, pl scraper.ParsedListing, rawFetchID int64, now time.Time) (listing.Listing, listing.ListingSnapshot, error) {
	if len(j.states) == 0 || (pl.State != nil && slices.Contains(j.states, *pl.State)) {
		if err := json.NewEncoder(j.out).Encode(pl); err != nil {
			return listing.Listing{}, listing.ListingSnapshot{}, fmt.Errorf("write listing: %w", err)
		}
	}
	return j.listingStore.UpsertFromParsed(ctx, pl, rawFetchID, now)
}

// In-memory stores for runs without a database.

type mainSourceCore struct {
	src         source.Source
	runs        []source.ScrapeRun
	rawFetches  []source.RawFetch
	nextRunID   int64
	nextFetchID int64
}

func newMainSourceCore(src source.Source) *mainSourceCore {
	return &mainSourceCore{src: src}
}

func (f *mainSourceCore) QuerySource(_ context.Context, _ string) (source.Source, error) {
	return f.src, nil
}

func (f *mainSourceCore) QueryLatestRun(_ context.Context, _ string) (*source.ScrapeRun, error) {
	return nil, nil
}

func (f *mainSourceCore) StartRun(_ context.Context, sourceID string, now time.Time) (source.ScrapeRun, error) {
	f.nextRunID++
	run := source.ScrapeRun{ID: f.nextRunID, SourceID: sourceID, StartedAt: now, Status: source.RunStatusRunning}
	f.runs = append(f.runs, run)
	return run, nil
}

func (f *mainSourceCore) FinishRun(_ context.Context, run source.ScrapeRun) error {
	for i := range f.runs {
		if f.runs[i].ID == run.ID {
			f.runs[i] = run
			return nil
		}
	}
	return nil
}

func (f *mainSourceCore) CreateRawFetch(_ context.Context, rf source.RawFetch) (source.RawFetch, error) {
	f.nextFetchID++
	rf.ID = f.nextFetchID
	rf.Body = nil // nothing reads it back, and a full run would hold gigabytes
	f.rawFetches = append(f.rawFetches, rf)
	return rf, nil
}

func (f *mainSourceCore) QueryRawFetchesByListing(_ context.Context, sourceID, sourceListingID string) ([]source.RawFetch, error) {
	var out []source.RawFetch
	for _, rf := range f.rawFetches {
		if rf.SourceID == sourceID && rf.SourceListingID == sourceListingID {
			out = append(out, rf)
		}
	}
	return out, nil
}

type mainListingCore struct {
	snapIDSeq int64
}

func newMainListingCore() *mainListingCore {
	return &mainListingCore{}
}

func (f *mainListingCore) UpsertFromParsed(_ context.Context, pl scraper.ParsedListing, rawFetchID int64, _ time.Time) (listing.Listing, listing.ListingSnapshot, error) {
	f.snapIDSeq++
	l := listing.Listing{ID: pl.SourceListingID + "-id", SourceID: pl.SourceID, SourceListingID: pl.SourceListingID}
	snap := listing.ListingSnapshot{ID: f.snapIDSeq, ListingID: l.ID, RawFetchID: rawFetchID}
	return l, snap, nil
}

func (f *mainListingCore) RecordParseAttempt(_ context.Context, pa listing.ParseAttempt) (listing.ParseAttempt, error) {
	return pa, nil
}

func (f *mainListingCore) QueryListingBySource(_ context.Context, _, _ string) (listing.Listing, error) {
	return listing.Listing{}, nil
}
