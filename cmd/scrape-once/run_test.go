package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cbrophy/land_trakker/business/domain/source"
	"github.com/cbrophy/land_trakker/foundation/scraper"
)

// refScraper is a Scraper whose Discover returns fixed refs.
type refScraper struct {
	scraper.Scraper
	refs []scraper.ListingRef
}

func (r refScraper) Discover(context.Context) ([]scraper.ListingRef, error) { return r.refs, nil }

func TestPendingOnly(t *testing.T) {
	ctx := context.Background()
	fetched := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	ref := func(id string, modified time.Time) scraper.ListingRef {
		return scraper.ListingRef{SourceListingID: id, Summary: map[string]any{scraper.SummaryModifiedAt: modified}}
	}
	store := newMainSourceCore(source.Source{})
	for _, id := range []string{"unchanged", "changed", "undated"} {
		if _, err := store.CreateRawFetch(ctx, source.RawFetch{SourceID: "fakebroker", SourceListingID: id, FetchedAt: fetched}); err != nil {
			t.Fatal(err)
		}
	}
	p := &pendingOnly{
		Scraper: refScraper{scraper.NewFakeBroker(), []scraper.ListingRef{
			ref("unchanged", fetched.Add(-time.Hour)),
			ref("changed", fetched.Add(time.Hour)),
			ref("new", fetched.Add(-time.Hour)),
			{SourceListingID: "undated"},
		}},
		sources: store,
	}
	for limit, want := range map[int]string{0: "changed,new,undated", 2: "changed,new"} {
		p.limit = limit
		refs, err := p.Discover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, r := range refs {
			ids = append(ids, r.SourceListingID)
		}
		if got := strings.Join(ids, ","); got != want {
			t.Errorf("limit %d: got %s, want %s", limit, got, want)
		}
	}
}

func TestRun_WritesListings(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, tt := range []struct {
		states []string
		want   int
	}{{nil, 3}, {[]string{"HI"}, 0}} {
		out := filepath.Join(t.TempDir(), "listings.jsonl")
		o := options{source: "fakebroker", out: out, states: tt.states, timeout: time.Minute}
		if _, err := run(context.Background(), o, "", log); err != nil {
			t.Fatal(err)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatal(err)
		}
		if got := bytes.Count(b, []byte("\n")); got != tt.want {
			t.Errorf("states %v: %d lines, want %d", tt.states, got, tt.want)
		}
	}
}
