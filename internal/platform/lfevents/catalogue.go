// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package lfevents reads the Linux Foundation's public list of upcoming events, the one the
// events site itself serves as JSON, so an operator can pick an event by name instead of
// pasting its page URL.
//
// The address read is a constant of this package. No caller supplies a URL, so there is no
// request-forgery surface here beyond the one the guarded client already closes.
package lfevents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// upcomingURL is the events site's own JSON listing. It answers every upcoming event in one
// array: there is no paging, and `status` defaults to upcoming but is stated so a change of
// default upstream cannot quietly add nine hundred past events.
const upcomingURL = "https://events.linuxfoundation.org/wp-json/lfevents/v1/events?status=upcoming"

const (
	// cacheTTL is how long one read is served. The site's own CDN caches the listing for five
	// hours, so an hour here costs nothing in freshness and keeps the picker instant.
	cacheTTL = time.Hour
	// fetchTimeout bounds one read of the listing.
	fetchTimeout = 15 * time.Second
	// retryInterval is how long an earlier copy is served, marked stale, after a read failed
	// before the listing is read again. Without it every request during an outage of the
	// events site would start its own read: each would wait out fetchTimeout while holding a
	// copy it could have served at once, and a fast failure would be retried at request rate.
	retryInterval = time.Minute
	// maxBodyBytes bounds the listing. Today's is well under a megabyte.
	maxBodyBytes = 8 << 20
	// maxEvents bounds what one read keeps, so a listing that grew without limit cannot grow
	// this process with it.
	maxEvents = 1000
	// maxFieldBytes bounds each kept string. The listing is public text this service did not
	// write.
	maxFieldBytes = 512
)

// ErrUnavailable reports that the listing could not be read and no earlier copy is held.
var ErrUnavailable = errors.New("lfevents: the events listing could not be read")

// Event is one upcoming event.
type Event struct {
	// ID is the events site's own id for the event.
	ID string
	// Name is the event's name as the site lists it. It carries no year.
	Name string
	// URL is the event's page.
	URL string
	// StartDate and EndDate are ISO dates (YYYY-MM-DD), empty when the site gave none.
	StartDate string
	EndDate   string
	City      string
	Country   string
	Virtual   bool
}

// Year is the four-digit year the event starts in, or "" when the site gave no start date.
func (e Event) Year() string {
	if len(e.StartDate) >= 4 {
		return e.StartDate[:4]
	}
	return ""
}

// Location is "City, Country", either part alone, "Virtual", or "".
func (e Event) Location() string {
	if e.Virtual && e.City == "" && e.Country == "" {
		return "Virtual"
	}
	switch {
	case e.City != "" && e.Country != "":
		return e.City + ", " + e.Country
	case e.City != "":
		return e.City
	default:
		return e.Country
	}
}

// Catalogue serves the upcoming events from a cached read of the listing.
type Catalogue struct {
	client *http.Client
	url    string
	now    func() time.Time

	mu      sync.Mutex
	events  []Event
	fetched time.Time
	// retryAfter is when the listing may next be read after a failed read. Until then a held
	// copy is served stale without reaching the site. Zero after a successful read.
	retryAfter time.Time
	// lastErr is the cause of the most recent failed read, reported to callers when there is no
	// copy to serve. Empty after a successful read.
	lastErr string
	// inflight is the read in progress, if any. Callers arriving during it wait for it rather
	// than starting their own.
	inflight chan struct{}

	// onWait, when set, is called by each caller about to wait on a read. Tests use it to know
	// that a caller has joined; production leaves it nil.
	onWait func()
}

// Option adjusts a Catalogue. Tests use these; production takes the defaults.
type Option func(*Catalogue)

// WithURL reads the listing from another address.
func WithURL(u string) Option { return func(c *Catalogue) { c.url = u } }

// WithClock replaces the clock.
func WithClock(now func() time.Time) Option { return func(c *Catalogue) { c.now = now } }

// NewCatalogue builds a catalogue that reads through client. A nil client is refused with a
// catalogue that always reports ErrUnavailable, so a miswired deployment answers rather than
// reaching the network through http.DefaultClient, which has no address guard.
func NewCatalogue(client *http.Client, opts ...Option) *Catalogue {
	c := &Catalogue{client: client, url: upcomingURL, now: time.Now}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Upcoming returns the upcoming events, soonest first.
//
// stale is true when the listing could not be re-read and an earlier copy is served instead:
// the picker stays usable through an outage of the events site, and the caller can say the
// list may be out of date. An error means there is nothing to serve at all.
//
// One read is shared by every caller that arrives while it runs, and it belongs to the
// catalogue rather than to the caller that happened to start it: each caller, the first
// included, waits on the shared outcome under its own context. A caller that gives up
// therefore stops only its own wait, and the read carries on for the others.
func (c *Catalogue) Upcoming(ctx context.Context) (events []Event, stale bool, err error) {
	if c == nil || c.client == nil {
		return nil, false, ErrUnavailable
	}
	c.mu.Lock()
	now := c.now()
	if c.events != nil && now.Sub(c.fetched) < cacheTTL {
		out := c.upcomingLocked()
		c.mu.Unlock()
		return out, false, nil
	}
	if now.Before(c.retryAfter) {
		// The last read failed a moment ago: serve the held copy, or with none held report that
		// failure, rather than read again. A cold start during an outage would otherwise retry
		// at request rate.
		defer c.mu.Unlock()
		return c.servedLocked(), c.events != nil, c.unavailableLocked()
	}
	wait := c.inflight
	if wait == nil {
		wait = make(chan struct{})
		c.inflight = wait
		// Detached from this caller's cancellation, keeping its values. fetch bounds the read.
		go c.refresh(context.WithoutCancel(ctx), wait)
	}
	onWait := c.onWait
	c.mu.Unlock()
	if onWait != nil {
		onWait()
	}

	select {
	case <-wait:
		// The read this caller waited on has finished: serve what it left, fresh or not.
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.events == nil {
			return nil, false, c.unavailableLocked()
		}
		return c.upcomingLocked(), c.now().Sub(c.fetched) >= cacheTTL, nil
	case <-ctx.Done():
		return nil, false, ctx.Err()
	}
}

// refresh reads the listing, records the outcome and releases the callers waiting on done.
func (c *Catalogue) refresh(ctx context.Context, done chan struct{}) {
	fetched, ferr := c.fetch(ctx)

	c.mu.Lock()
	if ferr == nil {
		c.events = fetched
		c.fetched = c.now()
		c.retryAfter = time.Time{}
		c.lastErr = ""
	} else {
		c.retryAfter = c.now().Add(retryInterval)
		c.lastErr = ferr.Error()
	}
	c.inflight = nil
	c.mu.Unlock()
	close(done)
}

// servedLocked is upcomingLocked, or nil when nothing is held. The caller holds c.mu.
func (c *Catalogue) servedLocked() []Event {
	if c.events == nil {
		return nil
	}
	return c.upcomingLocked()
}

// unavailableLocked is the error for a caller with no copy to serve: nil when one is held,
// otherwise ErrUnavailable carrying the last read's cause. The caller holds c.mu.
func (c *Catalogue) unavailableLocked() error {
	switch {
	case c.events != nil:
		return nil
	case c.lastErr != "":
		return fmt.Errorf("%w: %s", ErrUnavailable, c.lastErr)
	default:
		return ErrUnavailable
	}
}

// upcomingLocked copies the held events, dropping any that ended before today. The listing is
// held for an hour and served stale through an outage, so "upcoming" is re-judged on every
// read rather than trusted from the moment of the fetch. The caller holds c.mu.
func (c *Catalogue) upcomingLocked() []Event {
	today := c.today()
	out := make([]Event, 0, len(c.events))
	for _, e := range c.events {
		if !e.endedBefore(today) {
			out = append(out, e)
		}
	}
	return out
}

// today is the date "ended" is judged against, as YYYY-MM-DD: the calendar date twelve hours
// behind UTC, the last place on Earth still in a given day. An event's dates are local calendar
// days with no zone, so its last day is over only once it has ended everywhere; judged in UTC,
// an event in the Americas was dropped from the picker in the afternoon of its last day.
func (c *Catalogue) today() string { return c.now().UTC().Add(-12 * time.Hour).Format("2006-01-02") }

// endedBefore reports whether the event's last day (its end date, else its start date) is
// before today, a YYYY-MM-DD date. An undated event has not ended.
func (e Event) endedBefore(today string) bool {
	last := e.EndDate
	if last == "" {
		last = e.StartDate
	}
	return last != "" && last < today
}

// Match finds the upcoming event whose page is pageURL, comparing host and path only and
// ignoring scheme, "www.", case and a trailing slash. It reads the cache and never the
// network: a caller enriching an event page wants a quick answer or none. An event that has
// ended since the read is no match, as Upcoming would not list it: an event site reuses one
// page for every edition, and the held copy's past dates must not stand in for the page's.
func (c *Catalogue) Match(pageURL string) (Event, bool) {
	if c == nil {
		return Event{}, false
	}
	key := urlKey(pageURL)
	if key == "" {
		return Event{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	today := c.today()
	for _, e := range c.events {
		if urlKey(e.URL) == key && !e.endedBefore(today) {
			return e, true
		}
	}
	return Event{}, false
}

// Lookup is Match after making sure the listing is held, reading it if it is not. A listing
// that cannot be read is no match, and its error is returned so the caller can tell a failed
// read from a page the listing does not hold: only the second is a final answer.
func (c *Catalogue) Lookup(ctx context.Context, pageURL string) (Event, bool, error) {
	if c == nil || urlKey(pageURL) == "" {
		return Event{}, false, nil
	}
	if _, _, err := c.Upcoming(ctx); err != nil {
		return Event{}, false, err
	}
	e, ok := c.Match(pageURL)
	return e, ok, nil
}

// urlKey reduces a page address to "host/path" for comparison, or "" when it is not an http
// address with a host.
func urlKey(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	if host == "" {
		return ""
	}
	return host + "/" + strings.Trim(strings.ToLower(u.Path), "/")
}

// wireEvent is the listing's row, with only the fields kept.
type wireEvent struct {
	ID        json.RawMessage `json:"id"`
	Name      string          `json:"name"`
	URL       string          `json:"url"`
	DateStart string          `json:"date_start"`
	DateEnd   string          `json:"date_end"`
	Location  json.RawMessage `json:"location"`
}

type wireLocation struct {
	City    string `json:"city"`
	Country string `json:"country"`
	Virtual bool   `json:"virtual"`
}

// fetch reads and decodes the listing. Its errors name a cause and never the response body.
func (c *Catalogue) fetch(ctx context.Context) ([]Event, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return nil, errors.New("invalid request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; LFX-CampaignService/1.0)")

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, errors.New("request failed")
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Drain a bounded amount so the connection can return to the idle pool.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	// One byte past the limit, so an oversized listing is refused rather than cut in half
	// and decoded as a shorter one.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, errors.New("response could not be read")
	}
	if len(body) > maxBodyBytes {
		return nil, errors.New("response exceeds size limit")
	}
	return decode(body)
}

// decode turns the listing into events, soonest first. A row without a name or a usable page
// address is dropped: it could not be shown or acted on.
func decode(body []byte) ([]Event, error) {
	var rows []wireEvent
	if err := json.Unmarshal(body, &rows); err != nil {
		return nil, errors.New("response is not the expected list")
	}
	out := make([]Event, 0, min(len(rows), maxEvents))
	for _, row := range rows {
		name := clip(row.Name)
		page := clip(row.URL)
		if name == "" || urlKey(page) == "" {
			continue
		}
		e := Event{
			ID:        clip(strings.Trim(string(row.ID), `"`)),
			Name:      name,
			URL:       page,
			StartDate: isoDate(row.DateStart),
			EndDate:   isoDate(row.DateEnd),
		}
		// The location is an object on every row seen, but a row with none (or with another
		// shape) is still an event worth listing.
		var loc wireLocation
		if len(row.Location) > 0 && json.Unmarshal(row.Location, &loc) == nil {
			e.City, e.Country, e.Virtual = clip(loc.City), clip(loc.Country), loc.Virtual
		}
		out = append(out, e)
		if len(out) == maxEvents {
			break
		}
	}
	// Undated events sort last; the name breaks ties so the order is stable between reads.
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.StartDate == "") != (b.StartDate == "") {
			return a.StartDate != ""
		}
		if a.StartDate != b.StartDate {
			return a.StartDate < b.StartDate
		}
		return a.Name < b.Name
	})
	return out, nil
}

// isoDate converts the listing's YYYY/MM/DD to YYYY-MM-DD, or returns "" for anything else.
func isoDate(raw string) string {
	raw = strings.TrimSpace(raw)
	for _, layout := range []string{"2006/01/02", "2006-01-02"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.Format("2006-01-02")
		}
	}
	return ""
}

// clip decodes HTML entities (the listing is WordPress output, where "&" arrives as "&amp;"),
// trims the string and bounds it, cutting on a rune boundary.
func clip(s string) string {
	s = strings.TrimSpace(html.UnescapeString(s))
	if len(s) <= maxFieldBytes {
		return s
	}
	cut := maxFieldBytes
	for cut > 0 && !isRuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func isRuneStart(b byte) bool { return b&0xC0 != 0x80 }
