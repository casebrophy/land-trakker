package scraper

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

const (
	// DefaultUserAgent identifies the scraper honestly as an automated client.
	// Set [scraper] default_user_agent, or scrape-once -user-agent, to add a
	// contact address.
	DefaultUserAgent = "land-trakker/1.0 (personal land search)"

	maxBodyBytes  = 20 << 20
	maxAttempts   = 3
	maxRetryDelay = 2 * time.Minute
)

var (
	// ErrRobotsDisallowed is returned for a URL that the site's robots.txt disallows.
	ErrRobotsDisallowed = errors.New("disallowed by robots.txt")
	errOffSite          = errors.New("URL is not on the source's site")
)

// SiteClient fetches pages from one site. It reads the site's robots.txt before
// anything else, never requests a disallowed path, and leaves at least
// max(interval, Crawl-delay) between requests, retries included.
type SiteClient struct {
	base      *url.URL
	userAgent string
	interval  time.Duration
	http      *http.Client
	now       func() time.Time
	sleep     func(ctx context.Context, d time.Duration) error

	mu     sync.Mutex
	last   time.Time
	robots *robotsRules
}

// SiteResponse is a successful (200) response.
type SiteResponse struct {
	StatusCode int
	Header     http.Header
	Body       []byte
	FetchedAt  time.Time
}

// NewSiteClient returns a client for the site at baseURL.
func NewSiteClient(baseURL, userAgent string, interval time.Duration) (*SiteClient, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("parse base URL: %w", err)
	}
	if userAgent == "" {
		userAgent = DefaultUserAgent
	}
	c := &SiteClient{
		base:      base,
		userAgent: userAgent,
		interval:  interval,
		now:       time.Now,
		sleep:     sleepContext,
	}
	c.http = &http.Client{
		Timeout: 60 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return c.check(req.URL)
		},
	}
	return c, nil
}

// Get fetches rawURL. Any status other than 200 is an error, as is a redirect
// to a different page: sites often redirect removed listings, or requests they
// would rather not serve, to a page that is not the one asked for.
func (c *SiteClient) Get(ctx context.Context, rawURL string) (SiteResponse, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return SiteResponse{}, fmt.Errorf("parse URL: %w", err)
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.robots == nil {
		if err := c.loadRobots(ctx); err != nil {
			return SiteResponse{}, err
		}
	}
	if err := c.check(u); err != nil {
		return SiteResponse{}, fmt.Errorf("%s: %w", rawURL, err)
	}
	return c.do(ctx, u)
}

// check reports whether u is on this site and allowed by its robots.txt.
func (c *SiteClient) check(u *url.URL) error {
	if u.Host != c.base.Host {
		return errOffSite
	}
	if c.robots != nil && !c.robots.allowed(u.RequestURI()) {
		return ErrRobotsDisallowed
	}
	return nil
}

func (c *SiteClient) loadRobots(ctx context.Context) error {
	resp, err := c.do(ctx, c.base.ResolveReference(&url.URL{Path: "/robots.txt"}))
	var status *StatusError
	switch {
	case err == nil:
		rules := parseRobots(string(resp.Body), c.userAgent)
		c.robots = &rules
	case errors.As(err, &status) && (status.Code == http.StatusNotFound || status.Code == http.StatusGone):
		c.robots = &robotsRules{} // no robots.txt: nothing is disallowed
	default:
		// The rules are unknown, so do not guess that crawling is allowed.
		return fmt.Errorf("read robots.txt: %w", err)
	}
	c.interval = max(c.interval, c.robots.crawlDelay)
	return nil
}

// StatusError is returned for a response other than 200.
type StatusError struct {
	URL        string
	Code       int
	retryAfter time.Duration
}

func (e *StatusError) Error() string { return fmt.Sprintf("GET %s: status %d", e.URL, e.Code) }

func (e *StatusError) temporary() bool {
	return e.Code == http.StatusTooManyRequests || e.Code >= 500
}

// do performs a paced GET, retrying only network errors, 429 and 5xx.
func (c *SiteClient) do(ctx context.Context, u *url.URL) (SiteResponse, error) {
	var lastErr error
	backoff := 5 * time.Second
	for attempt := range maxAttempts {
		wait := c.last.Add(c.interval).Sub(c.now())
		if attempt > 0 {
			wait = max(wait, backoff)
			backoff *= 3
			var status *StatusError
			if errors.As(lastErr, &status) {
				wait = max(wait, min(status.retryAfter, maxRetryDelay))
			}
		}
		if wait > 0 {
			if err := c.sleep(ctx, wait); err != nil {
				return SiteResponse{}, err
			}
		}
		resp, err := c.once(ctx, u)
		c.last = c.now()
		if err == nil {
			return resp, nil
		}
		lastErr = err

		var status *StatusError
		var transport *url.Error
		retry := (errors.As(err, &status) && status.temporary()) ||
			(errors.As(err, &transport) && !errors.Is(err, ErrRobotsDisallowed) && !errors.Is(err, errOffSite))
		if !retry || ctx.Err() != nil {
			break
		}
	}
	return SiteResponse{}, lastErr
}

func (c *SiteClient) once(ctx context.Context, u *url.URL) (SiteResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return SiteResponse{}, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.http.Do(req)
	if err != nil {
		return SiteResponse{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		secs, _ := strconv.Atoi(resp.Header.Get("Retry-After"))
		return SiteResponse{}, &StatusError{URL: u.String(), Code: resp.StatusCode, retryAfter: time.Duration(secs) * time.Second}
	}
	if final := resp.Request.URL; final.RequestURI() != u.RequestURI() {
		return SiteResponse{}, fmt.Errorf("GET %s: redirected to a different page, %s", u, final)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return SiteResponse{}, fmt.Errorf("GET %s: read body: %w", u, err)
	}
	if len(body) > maxBodyBytes {
		return SiteResponse{}, fmt.Errorf("GET %s: body is over %d bytes", u, maxBodyBytes)
	}
	header := resp.Header.Clone()
	header.Del("Set-Cookie")
	return SiteResponse{StatusCode: resp.StatusCode, Header: header, Body: body, FetchedAt: c.now()}, nil
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
