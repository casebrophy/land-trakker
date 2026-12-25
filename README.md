# land_trakker

Personal tool for scraping and aggregating land listings across the Intermountain West (starting with Idaho). Combines deal-finding (daily alerts on new listings and price drops) and comps (historical sales analysis).

## Stack

- Go + Postgres 16 + PostGIS
- Ardan Labs domain-driven layering (`cmd / business / foundation / storage`)
- pgx + sqlc for DB access; goose for migrations
- chi + html/template + HTMX for the web UI

## Quick start

```bash
# Build
make build

# Unit tests
make test

# Integration tests (requires Docker)
make test-integration

# Lint
make lint

# Regenerate sqlc output
make sqlc-generate
```

## Layout

```
cmd/             binaries (api, scraperd, scrape-once, backfill)
business/        domain types + business-logic SDK
foundation/      scraper plugin interface, parsers, geocoding, web infra
storage/         SQL implementations (pgx+sqlc), migrations, query files
docs/            planning documents
```

## Tools

goose and sqlc are pinned as Go tool dependencies — no global install needed:

```bash
go tool goose ...
go tool sqlc ...
```
# land-trakker

## Scraping

```sh
# Save to the database. Run it daily: later runs fetch only what changed.
DATABASE_URL=postgres://... go run ./cmd/scrape-once -source knipe

# Or write JSON lines, with no database.
go run ./cmd/scrape-once -source landleader -states ID,MT,WY,OR,WA -out listings.jsonl
```

`go run ./cmd/scrape-once` with no arguments lists the sources: 3 with their own
scraper, and 45 land companies and local realtors described in
`foundation/scraper/brokers.go`. Most take a few minutes. A first run of `fay` takes
about an hour, because the site asks for ten seconds between requests, and `hayden`
takes about as long.

[docs/SOURCES.md](docs/SOURCES.md) lists the sites whose terms ban scraping or that
block automated readers. Check it, and a site's current terms, before adding a source.
