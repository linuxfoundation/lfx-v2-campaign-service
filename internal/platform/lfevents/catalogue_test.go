// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package lfevents

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const sampleListing = `[
  {"id": 31, "name": "Synthetic Summit Japan", "url": "https://events.example.org/synthetic-summit-japan/",
   "date_start": "2027/03/09", "date_end": "2027/03/11",
   "location": {"city": "Tokyo", "region": "", "country": "Japan", "virtual": false}},
  {"id": "12", "name": "Build &amp; Ship Day", "url": "https://events.example.org/build-ship-day/",
   "date_start": "2027/01/20", "date_end": "2027/01/20",
   "location": {"city": "", "region": "", "country": "", "virtual": true}},
  {"id": 40, "name": "", "url": "https://events.example.org/unnamed/", "date_start": "2027/02/01"},
  {"id": 41, "name": "No Page Day", "url": "not a url", "date_start": "2027/02/01"},
  {"id": 42, "name": "Undated Forum", "url": "https://events.example.org/undated-forum/", "location": []}
]`

// fixedClock is a settable clock safe to read from the catalogue while a test moves it.
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newClock() *fixedClock {
	return &fixedClock{t: time.Date(2026, 11, 27, 9, 0, 0, 0, time.UTC)}
}

// listingServer serves body with status, counting reads. Both can be changed between reads.
type listingServer struct {
	*httptest.Server
	hits   atomic.Int32
	mu     sync.Mutex
	status int
	body   string
}

func newListingServer(t *testing.T, body string) *listingServer {
	t.Helper()
	ls := &listingServer{status: http.StatusOK, body: body}
	ls.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		ls.hits.Add(1)
		ls.mu.Lock()
		status, out := ls.status, ls.body
		ls.mu.Unlock()
		w.WriteHeader(status)
		_, _ = w.Write([]byte(out))
	}))
	t.Cleanup(ls.Close)
	return ls
}

func (ls *listingServer) set(status int, body string) {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	ls.status, ls.body = status, body
}

func TestUpcoming_DecodesSortsAndDropsUnusableRows(t *testing.T) {
	srv := newListingServer(t, sampleListing)
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(newClock().now))

	events, stale, err := c.Upcoming(context.Background())
	require.NoError(t, err)
	require.False(t, stale)
	require.Len(t, events, 3, "the unnamed row and the row without a page address are dropped")

	require.Equal(t, Event{
		ID: "12", Name: "Build & Ship Day", URL: "https://events.example.org/build-ship-day/",
		StartDate: "2027-01-20", EndDate: "2027-01-20", Virtual: true,
	}, events[0], "soonest first, entities decoded, dates in ISO form")
	require.Equal(t, "Virtual", events[0].Location())
	require.Equal(t, "2027", events[0].Year())

	require.Equal(t, "Synthetic Summit Japan", events[1].Name)
	require.Equal(t, "31", events[1].ID)
	require.Equal(t, "Tokyo, Japan", events[1].Location())

	require.Equal(t, "Undated Forum", events[2].Name, "an undated event sorts last")
	require.Empty(t, events[2].Year())
	require.Empty(t, events[2].Location())
}

func TestUpcoming_ServesFromCacheWithinTTL(t *testing.T) {
	srv := newListingServer(t, sampleListing)
	clock := newClock()
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(clock.now))

	_, _, err := c.Upcoming(context.Background())
	require.NoError(t, err)
	clock.advance(cacheTTL - time.Minute)
	_, _, err = c.Upcoming(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 1, srv.hits.Load(), "a second read inside the TTL does not reach the site")

	clock.advance(2 * time.Minute)
	_, _, err = c.Upcoming(context.Background())
	require.NoError(t, err)
	require.EqualValues(t, 2, srv.hits.Load(), "a read past the TTL does")
}

func TestUpcoming_ServesStaleCopyWhenTheSiteFails(t *testing.T) {
	srv := newListingServer(t, sampleListing)
	clock := newClock()
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(clock.now))

	_, _, err := c.Upcoming(context.Background())
	require.NoError(t, err)

	srv.set(http.StatusBadGateway, "upstream down")
	clock.advance(cacheTTL + time.Minute)
	events, stale, err := c.Upcoming(context.Background())
	require.NoError(t, err)
	require.True(t, stale)
	require.Len(t, events, 3)
}

func TestUpcoming_ReportsUnavailableWithNothingHeld(t *testing.T) {
	cases := map[string]struct {
		status int
		body   string
	}{
		"error status": {http.StatusInternalServerError, "secret-body-text"},
		"not a list":   {http.StatusOK, `{"code": "rest_no_route", "detail": "secret-body-text"}`},
		"not json":     {http.StatusOK, "<html>secret-body-text</html>"},
		"oversized":    {http.StatusOK, "[" + strings.Repeat(" ", maxBodyBytes+1) + "]"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			srv := newListingServer(t, tc.body)
			srv.set(tc.status, tc.body)
			c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(newClock().now))

			events, stale, err := c.Upcoming(context.Background())
			require.ErrorIs(t, err, ErrUnavailable)
			require.False(t, stale)
			require.Nil(t, events)
			require.NotContains(t, err.Error(), "secret-body-text", "the response body never reaches the error")
			require.NotContains(t, err.Error(), srv.URL, "nor does the address")
		})
	}
}

func TestUpcoming_NilClientIsUnavailable(t *testing.T) {
	_, _, err := NewCatalogue(nil).Upcoming(context.Background())
	require.ErrorIs(t, err, ErrUnavailable)

	var none *Catalogue
	_, _, err = none.Upcoming(context.Background())
	require.ErrorIs(t, err, ErrUnavailable)
	_, ok := none.Match("https://events.example.org/synthetic-summit-japan/")
	require.False(t, ok)
}

func TestUpcoming_DropsEventsThatHaveEndedSinceTheRead(t *testing.T) {
	srv := newListingServer(t, sampleListing)
	clock := newClock()
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(clock.now))

	_, _, err := c.Upcoming(context.Background())
	require.NoError(t, err)

	// Past Build & Ship Day (2027-01-20), with the site down so the held copy is what is served.
	srv.set(http.StatusBadGateway, "")
	clock.advance(60 * 24 * time.Hour)
	events, stale, err := c.Upcoming(context.Background())
	require.NoError(t, err)
	require.True(t, stale)
	names := make([]string, 0, len(events))
	for _, e := range events {
		names = append(names, e.Name)
	}
	require.Equal(t, []string{"Synthetic Summit Japan", "Undated Forum"}, names)
}

func TestUpcoming_ConcurrentCallersShareOneRead(t *testing.T) {
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		<-release
		_, _ = w.Write([]byte(sampleListing))
	}))
	t.Cleanup(srv.Close)
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(newClock().now))

	const callers = 8
	var wg sync.WaitGroup
	errs := make([]error, callers)
	counts := make([]int, callers)
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			events, _, err := c.Upcoming(context.Background())
			errs[i], counts[i] = err, len(events)
		}()
	}
	// Let the callers reach the catalogue before the one read is allowed to finish.
	require.Eventually(t, func() bool { return hits.Load() == 1 }, 2*time.Second, 5*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	for i := range callers {
		require.NoError(t, errs[i])
		require.Equal(t, 3, counts[i])
	}
	require.EqualValues(t, 1, hits.Load())
}

func TestUpcoming_WaitingCallerHonoursItsContext(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(sampleListing))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(newClock().now))

	go func() { _, _, _ = c.Upcoming(context.Background()) }()
	<-started

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := c.Upcoming(ctx)
	require.True(t, errors.Is(err, context.Canceled))
}

func TestMatch_ComparesHostAndPathOnly(t *testing.T) {
	srv := newListingServer(t, sampleListing)
	c := NewCatalogue(srv.Client(), WithURL(srv.URL), WithClock(newClock().now))

	_, ok := c.Match("https://events.example.org/synthetic-summit-japan/")
	require.False(t, ok, "nothing is held before the first read, and Match never reads")

	_, _, err := c.Upcoming(context.Background())
	require.NoError(t, err)

	for _, page := range []string{
		"https://events.example.org/synthetic-summit-japan/",
		"http://www.events.example.org/Synthetic-Summit-Japan",
		"  https://EVENTS.example.org/synthetic-summit-japan/?utm_source=x#top ",
	} {
		e, ok := c.Match(page)
		require.True(t, ok, page)
		require.Equal(t, "Synthetic Summit Japan", e.Name)
	}
	for _, page := range []string{
		"",
		"synthetic-summit-japan",
		"ftp://events.example.org/synthetic-summit-japan/",
		"https://events.example.org/synthetic-summit-japan/program/",
		"https://other.example.org/synthetic-summit-japan/",
	} {
		_, ok := c.Match(page)
		require.False(t, ok, page)
	}
}

func TestClip_BoundsOnARuneBoundary(t *testing.T) {
	long := strings.Repeat("é", maxFieldBytes) // two bytes each
	got := clip(long)
	require.LessOrEqual(t, len(got), maxFieldBytes)
	require.True(t, strings.HasPrefix(long, got))
	require.Equal(t, strings.ToValidUTF8(got, ""), got)
}
