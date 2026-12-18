// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var _ service.RedditTargetingSearcher = (*RedditDispatcher)(nil)

// redditTargetingLookupEnabled reports whether this deployment opted in to the targeting search
// (#870). Read per call, like REDDIT_PIXEL_LIST_ENABLED, so it flips without a rebuild.
func redditTargetingLookupEnabled() bool {
	return os.Getenv(constants.EnvRedditTargetingLookupEnabled) == "true"
}

// SearchRedditTargeting implements service.RedditTargetingSearcher (#870): Reddit locations and
// interests by name, for the create form's subCountryGeoTargets and interests pickers.
//
// It resolves with creds.resolve, the CREATE path's resolution (the project's own connection, the
// LF system fallback, the forced-system redirect), as the other Reddit picker reads do. Reading
// through the LF system credential is safe HERE for the reason Meta's targeting search gives: the
// answer is Reddit's own taxonomy, the same for every token, and names nothing any ad account holds.
//
// A location search reads the country's GET /targeting/geolocations listing once per
// redditGeolocationListingTTL (#884) and, with a query, makes one GET with cities_search=<query>
// (Reddit has no region-name search, so regions and DMAs are matched from the listing here). An
// interest search reads GET /targeting/interests once per redditInterestTTL and filters locally.
// Both caches sit AFTER resolution, so a project that can reach no credential still gets its
// refusal, and concurrent misses of one key share one walk (sharedRedditTaxonomyRead). called is
// always false: every Reddit read records itself through service.UpstreamCallRecorderFrom(ctx),
// once — a shared walk whichever caller started it, the cities read by its own caller — so the
// orchestrator records nothing again. The query is the operator's free text and is never logged.
func (d *RedditDispatcher) SearchRedditTargeting(ctx context.Context, projectID string, platform model.Provider, q model.RedditTargetingQuery) (_ *model.RedditTargetingOptions, called bool, _ error) {
	if !redditTargetingLookupEnabled() {
		return nil, false, fmt.Errorf("the reddit targeting search is disabled (%s is not \"true\") until the shape is exercised against a live ad account: %w",
			constants.EnvRedditTargetingLookupEnabled, domain.ErrTargetingLookupUnsupported)
	}
	search, err := reddit.NormalizeTargetingSearch(q.Kind, q.Country, q.Query, q.Limit)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", domain.ErrTargetingQueryInvalid, err)
	}
	client, _, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.resolve)
	if err != nil {
		return nil, false, err
	}
	if search.Kind == reddit.TargetingSearchInterest {
		// The interest walk records itself (redditInterests), so called stays false here.
		rows, err := d.redditInterests(ctx, client)
		if err != nil {
			return nil, false, err
		}
		out, truncated := filterRedditInterests(rows, search.Query, search.Limit)
		return &model.RedditTargetingOptions{Options: out, Truncated: truncated}, false, nil
	}

	// The listing walk records itself (redditGeolocationListing), and so does the cities read
	// below, so called stays false here too.
	listing, err := d.redditGeolocationListing(ctx, client, search.Country)
	if err != nil {
		return nil, false, err
	}
	var cities []reddit.Geolocation
	citiesCut := false
	if search.Query != "" {
		var dropped int
		start := time.Now()
		cities, citiesCut, dropped, err = client.ListGeolocations(ctx, search.Country, search.Query)
		service.UpstreamCallRecorderFrom(ctx)(err, time.Since(start))
		if err != nil {
			return nil, false, err
		}
		if dropped > 0 {
			// Counts only: the query is never logged.
			slog.DebugContext(ctx, "reddit targeting search dropped postal-code entries from a cities search", "dropped", dropped)
		}
	}
	out, truncated := mergeRedditLocations(listing.rows, cities, search.Query, search.Limit)
	return &model.RedditTargetingOptions{Options: out, Truncated: truncated || listing.cut || citiesCut}, false, nil
}

// mergeRedditLocations builds a location answer. With no query it is the country listing. With
// one, it is the listing's countries, regions and DMAs whose name contains the query (ignoring
// case), in Reddit's order, then the cities Reddit matched with cities_search (only its city rows;
// any other kind in that answer is ignored, so it never takes a slot ahead of a city), de-duplicated by id, first kept. At most
// limit are returned; truncated reports that more matched. It always returns a NON-NIL slice.
func mergeRedditLocations(listing, cities []reddit.Geolocation, query string, limit int) ([]model.RedditTargetingOption, bool) {
	out := make([]model.RedditTargetingOption, 0, min(limit, len(listing)+len(cities)))
	seen := map[string]struct{}{}
	truncated := false
	add := func(g reddit.Geolocation) {
		if _, dup := seen[g.ID]; dup {
			return
		}
		seen[g.ID] = struct{}{}
		if len(out) >= limit {
			truncated = true
			return
		}
		o := model.RedditTargetingOption{ID: g.ID, Name: g.Name, Kind: g.Kind, Country: g.Country, Region: g.Region}
		if g.DMA != nil {
			v := *g.DMA
			o.DMA = &v
		}
		out = append(out, o)
	}
	for _, g := range listing {
		if query == "" || (g.Kind != reddit.GeoKindCity && reddit.NameMatches(g.Name, query)) {
			add(g)
		}
	}
	if query != "" {
		for _, g := range cities {
			// Cities only: the country, regions and DMAs come from the listing pass above, so a
			// non-city row cities_search also returned never takes a slot ahead of a city.
			if g.Kind == reddit.GeoKindCity {
				add(g)
			}
		}
	}
	return out, truncated
}

// filterRedditInterests keeps the interests whose name contains query (ignoring case), sorted by
// name ignoring case (textfold.Key, so 'Σ', 'σ' and 'ς' sort as one letter), then id, at most limit; truncated reports that more matched. It always
// returns a NON-NIL slice.
func filterRedditInterests(rows []reddit.Interest, query string, limit int) ([]model.RedditTargetingOption, bool) {
	matched := make([]reddit.Interest, 0, len(rows))
	for _, r := range rows {
		if reddit.NameMatches(r.Name, query) {
			matched = append(matched, r)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := textfold.Key(matched[i].Name), textfold.Key(matched[j].Name)
		if a != b {
			return a < b
		}
		return matched[i].ID < matched[j].ID
	})
	truncated := len(matched) > limit
	if truncated {
		matched = matched[:limit]
	}
	out := make([]model.RedditTargetingOption, 0, len(matched))
	for _, r := range matched {
		out = append(out, model.RedditTargetingOption{ID: r.ID, Name: r.Name})
	}
	return out, truncated
}

// redditInterestTTL bounds how long the interest list is reused. Reddit's interest taxonomy changes
// rarely, and ten minutes of staleness spares the shared Targeting Taxonomy rate limit. A retired id
// picked from a stale list is refused at create only when REDDIT_TARGETING_RESOLUTION_ENABLED turns
// the create's interest resolution on (chart default off); without it the create sends the id as
// given, so operators who need stale picks to fail closed enable that flag too. Even with it on,
// Reddit can still refuse an id when the ad group is created, and the create then retries the ad
// group without interests (client.go), so the flag narrows, not removes, the chance of a create
// running with broader targeting than picked.
const redditInterestTTL = 10 * time.Minute

// redditGeolocationListingTTL bounds how long one country's geolocation listing is reused (#884).
// Every location search with a query read the listing again before its cities_search read, so
// typing in the picker spent two Targeting Taxonomy requests per keystroke, on a quota (100 a
// minute per credential) that creates resolving interests share. The listing (the country, its
// regions, DMAs and the cities Reddit lists without a search) changes as rarely as the interest
// taxonomy, so it is kept as long; a stale region or DMA id is still checked by the create's
// geolocations validation when REDDIT_SUBCOUNTRY_GEO_ENABLED or REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED
// sends it.
const redditGeolocationListingTTL = 10 * time.Minute

// redditTaxonomyFetchTimeout bounds one shared taxonomy walk (the interest list or one country's
// geolocation listing). It equals the service's per-read budget (redditTargetingCallTimeout),
// because the walk runs detached from the caller that started it (see sharedRedditTaxonomyRead)
// and so needs a bound of its own.
const redditTaxonomyFetchTimeout = 10 * time.Second

// redditInterestsFlightKey is the interest list's one cache and singleflight key: the list is the
// same for everyone. A geolocation listing's key is redditGeolocationListingKey(country), and the
// two live in separate caches and singleflight groups, so they cannot collide.
const redditInterestsFlightKey = "interests"

// redditGeolocationListingKey is a country listing's cache and singleflight key: the uppercased ISO
// code NormalizeTargetingSearch accepted, so at most one entry per ISO 3166-1 country exists.
func redditGeolocationListingKey(country string) string { return country }

// redditTaxonomyCache holds the last successful read of a Reddit taxonomy per key, for ttl. Not
// per account: GET /targeting/interests and GET /targeting/geolocations are not scoped to an ad
// account, so the answer is the same for every caller. clone hands each reader its own copy.
// Expired entries are replaced on the next read of their key, not swept: the keys are bounded
// (one interest key, one key per ISO 3166-1 country), so the map is too.
type redditTaxonomyCache[T any] struct {
	mu      sync.Mutex
	now     func() time.Time
	ttl     time.Duration
	clone   func(T) T
	entries map[string]redditTaxonomyEntry[T]
}

type redditTaxonomyEntry[T any] struct {
	val     T
	expires time.Time
}

func newRedditTaxonomyCache[T any](ttl time.Duration, clone func(T) T) *redditTaxonomyCache[T] {
	return &redditTaxonomyCache[T]{now: time.Now, ttl: ttl, clone: clone, entries: map[string]redditTaxonomyEntry[T]{}}
}

func (c *redditTaxonomyCache[T]) get(key string) (T, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || !c.now().Before(e.expires) {
		var zero T
		return zero, false
	}
	return c.clone(e.val), true
}

func (c *redditTaxonomyCache[T]) put(key string, val T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries[key] = redditTaxonomyEntry[T]{val: c.clone(val), expires: c.now().Add(c.ttl)}
}

// cloneInterests copies an interest list, never returning nil, so a cached empty list is a hit
// that answers an empty, non-nil list.
func cloneInterests(rows []reddit.Interest) []reddit.Interest {
	out := slices.Clone(rows)
	if out == nil {
		out = []reddit.Interest{}
	}
	return out
}

// redditGeolocationListing is one country's listing as SearchRedditTargeting uses it: the rows and
// whether the read stopped at its page cap.
type redditGeolocationListing struct {
	rows []reddit.Geolocation
	cut  bool
}

func cloneGeolocationListing(l redditGeolocationListing) redditGeolocationListing {
	rows := make([]reddit.Geolocation, len(l.rows))
	for i, g := range l.rows {
		if g.DMA != nil {
			v := *g.DMA
			g.DMA = &v
		}
		rows[i] = g
	}
	return redditGeolocationListing{rows: rows, cut: l.cut}
}

// redditTaxonomyReader is one walk of a Reddit taxonomy with the given client: it records its
// upstream outcome and duration through record when it returns, caches its answer when that is
// cacheable, and returns it.
type redditTaxonomyReader[T any] func(ctx context.Context, client *reddit.Client, record service.UpstreamCallRecorder) (T, error)

// sharedRedditTaxonomyRead returns key's entry from cache or, on a miss, from one walk (read)
// shared by every concurrent miss of the same key (singleflight), so a burst of misses is one
// upstream walk, not one per caller. The shared call rechecks the cache first, in case a walk
// finished between this caller's miss and its turn.
//
// The walk runs on a context detached from the starting caller's cancellation
// (context.WithoutCancel) and bounded by redditTaxonomyFetchTimeout, so one caller giving up does
// not fail the walk for the others; any caller whose own ctx ends stops waiting and returns its
// ctx error. Success is shared, and so is any failure that is Reddit's or the answer's (a 429, a
// 5xx, a 403, a malformed list): a retry would only add load, and many callers share the LF
// system connection's token, so a 403 would be retried with the very token Reddit just refused
// (the client clears its token only on a 401). A failure specific to the starting caller's
// credential (redditCredentialSpecific: its token refused, or a 401) is not: a caller that did not
// perform the walk and receives one reads the taxonomy itself with its own client, bounded by its
// own ctx, and caches it on success.
//
// Every walk records its outcome and duration itself, once, through the recorder of the caller
// whose call performed it (service.UpstreamCallRecorderFrom), when the walk returns; so a walk
// that succeeds after its starting caller gave up is recorded as the success it was. The caller
// then reports called=false, so the orchestrator does not record it again. joined, when set, is a
// test hook called once the caller is registered with the singleflight (started or joined).
func sharedRedditTaxonomyRead[T any](ctx context.Context, client *reddit.Client, cache *redditTaxonomyCache[T], flight *singleflight.Group,
	joined func(), key string, read redditTaxonomyReader[T]) (T, error) {
	var zero T
	if v, ok := cache.get(key); ok {
		return v, nil
	}
	record := service.UpstreamCallRecorderFrom(ctx)
	var performed atomic.Bool
	ch := flight.DoChan(key, func() (any, error) {
		if v, ok := cache.get(key); ok {
			return v, nil
		}
		performed.Store(true)
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redditTaxonomyFetchTimeout)
		defer cancel()
		return read(fetchCtx, client, record)
	})
	if joined != nil {
		joined()
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			if performed.Load() || !redditCredentialSpecific(res.Err) {
				return zero, res.Err
			}
			// Another caller's walk failed; that failure may be its credential, not ours.
			if v, ok := cache.get(key); ok {
				return v, nil
			}
			return read(ctx, client, record)
		}
		shared, ok := res.Val.(T)
		if !ok {
			return zero, fmt.Errorf("reddit taxonomy walk returned %T", res.Val)
		}
		// Every waiter gets the same value: hand each its own copy, as the cache does.
		return cache.clone(shared), nil
	}
}

// redditInterests returns the interest list, cached for redditInterestTTL and shared between
// concurrent misses (sharedRedditTaxonomyRead).
func (d *RedditDispatcher) redditInterests(ctx context.Context, client *reddit.Client) ([]reddit.Interest, error) {
	return sharedRedditTaxonomyRead(ctx, client, d.interestCache(), &d.interestsFlight, d.interestsFlightJoined,
		redditInterestsFlightKey, d.readInterests)
}

// redditGeolocationListing returns country's geolocation listing (GET /targeting/geolocations with
// no cities_search), cached for redditGeolocationListingTTL per country and shared between
// concurrent misses of the same country (sharedRedditTaxonomyRead, #884).
func (d *RedditDispatcher) redditGeolocationListing(ctx context.Context, client *reddit.Client, country string) (redditGeolocationListing, error) {
	return sharedRedditTaxonomyRead(ctx, client, d.geolocationListingCache(), &d.geoListingFlight, d.geoListingFlightJoined,
		redditGeolocationListingKey(country), func(ctx context.Context, client *reddit.Client, record service.UpstreamCallRecorder) (redditGeolocationListing, error) {
			return d.readGeolocationListing(ctx, client, record, country)
		})
}

// redditCredentialSpecific reports whether err is a failure of the credential that made the call,
// not of Reddit or its answer: the token endpoint refused the credential, or the API answered 401.
// Another caller's credential may well succeed where this one failed. A 403 is not included: it
// leaves the cached token in place, so a waiter on the same connection would only repeat it.
func redditCredentialSpecific(err error) bool {
	if errors.Is(err, reddit.ErrCredentialRejected) {
		return true
	}
	var st interface{ UpstreamStatus() int }
	if errors.As(err, &st) {
		code := st.UpstreamStatus()
		return code == http.StatusUnauthorized
	}
	return false
}

// readInterests is one GET /targeting/interests walk: recorded through record when it returns,
// and cached on success.
func (d *RedditDispatcher) readInterests(ctx context.Context, client *reddit.Client, record service.UpstreamCallRecorder) ([]reddit.Interest, error) {
	start := time.Now()
	rows, err := client.ListInterests(ctx)
	record(err, time.Since(start))
	if err != nil {
		return nil, err
	}
	d.interestCache().put(redditInterestsFlightKey, rows)
	return rows, nil
}

// readGeolocationListing is one GET /targeting/geolocations?country=<country> walk: recorded
// through record when it returns, and cached on success unless it stopped at its page cap. A cut
// listing is still answered, marked truncated, but not kept: a later search reads it again rather
// than serving the cut for the whole TTL.
func (d *RedditDispatcher) readGeolocationListing(ctx context.Context, client *reddit.Client, record service.UpstreamCallRecorder, country string) (redditGeolocationListing, error) {
	start := time.Now()
	rows, cut, dropped, err := client.ListGeolocations(ctx, country, "")
	record(err, time.Since(start))
	if err != nil {
		return redditGeolocationListing{}, err
	}
	if dropped > 0 {
		// Counts only.
		slog.DebugContext(ctx, "reddit targeting search dropped postal-code entries from a country listing", "dropped", dropped)
	}
	l := redditGeolocationListing{rows: rows, cut: cut}
	if !cut {
		d.geolocationListingCache().put(redditGeolocationListingKey(country), l)
	}
	return l, nil
}

// interestCache returns the dispatcher's interest cache, building it on first use so a dispatcher
// built by NewRedditDispatcher or directly gets one either way.
func (d *RedditDispatcher) interestCache() *redditTaxonomyCache[[]reddit.Interest] {
	d.interestsOnce.Do(func() {
		if d.interests == nil {
			d.interests = newRedditTaxonomyCache(redditInterestTTL, cloneInterests)
		}
	})
	return d.interests
}

// geolocationListingCache returns the dispatcher's per-country geolocation listing cache, built on
// first use like interestCache.
func (d *RedditDispatcher) geolocationListingCache() *redditTaxonomyCache[redditGeolocationListing] {
	d.geoListingOnce.Do(func() {
		if d.geoListings == nil {
			d.geoListings = newRedditTaxonomyCache(redditGeolocationListingTTL, cloneGeolocationListing)
		}
	})
	return d.geoListings
}
