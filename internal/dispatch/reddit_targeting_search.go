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
// A location search is one GET /targeting/geolocations for the country listing and, with a query,
// a second with cities_search=<query> (Reddit has no region-name search, so regions and DMAs are
// matched from the listing here). An interest search reads GET /targeting/interests once per
// redditInterestTTL and filters locally; the cache sits AFTER resolution, so a project that can
// reach no credential still gets its refusal, and concurrent misses share one walk
// (redditInterests). called is false for the deployment gate, a local refusal and every interest
// search: an interest walk records itself through service.UpstreamCallRecorderFrom(ctx), once,
// whichever caller started it. The query is the operator's free text and is never logged.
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

	listing, listingCut, dropped, err := client.ListGeolocations(ctx, search.Country, "")
	if err != nil {
		return nil, true, err
	}
	var cities []reddit.Geolocation
	citiesCut := false
	if search.Query != "" {
		var n int
		if cities, citiesCut, n, err = client.ListGeolocations(ctx, search.Country, search.Query); err != nil {
			return nil, true, err
		}
		dropped += n
	}
	if dropped > 0 {
		// Counts only: the query is never logged.
		slog.DebugContext(ctx, "reddit targeting search dropped postal-code entries", "dropped", dropped)
	}
	out, truncated := mergeRedditLocations(listing, cities, search.Query, search.Limit)
	return &model.RedditTargetingOptions{Options: out, Truncated: truncated || listingCut || citiesCut}, true, nil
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

// redditInterestCache holds the last successful interest list. One entry, not per account: GET
// /targeting/interests is not scoped to an ad account, so the answer is the same for every caller.
type redditInterestCache struct {
	mu      sync.Mutex
	now     func() time.Time
	rows    []reddit.Interest
	expires time.Time
}

func (c *redditInterestCache) get() ([]reddit.Interest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rows == nil || !c.now().Before(c.expires) {
		return nil, false
	}
	return slices.Clone(c.rows), true
}

func (c *redditInterestCache) put(rows []reddit.Interest) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows = slices.Clone(rows)
	if c.rows == nil {
		c.rows = []reddit.Interest{}
	}
	c.expires = c.now().Add(redditInterestTTL)
}

// redditInterestFetchTimeout bounds one shared interest walk. It equals the service's per-search
// budget for an interest search (redditTargetingCallTimeout), because the walk runs detached from
// the caller that started it (see redditInterests) and so needs a bound of its own.
const redditInterestFetchTimeout = 10 * time.Second

// redditInterestsFlightKey is the one singleflight key: the interest list is the same for everyone.
const redditInterestsFlightKey = "interests"

// redditInterests returns the interest list from the cache or, on a miss, from one GET
// /targeting/interests walk shared by every concurrent miss (singleflight), so a burst of misses
// is one upstream walk, not one per caller. The shared call rechecks the cache first, in case a
// walk finished between this caller's miss and its turn.
//
// The walk runs on a context detached from the starting caller's cancellation
// (context.WithoutCancel) and bounded by redditInterestFetchTimeout, so one caller giving up does
// not fail the walk for the others; any caller whose own ctx ends stops waiting and returns its
// ctx error. Success is shared, and so is any failure that is Reddit's or the answer's (a 429, a
// 5xx, a 403, a malformed list): a retry would only add load, and many callers share the LF
// system connection's token, so a 403 would be retried with the very token Reddit just refused
// (the client clears its token only on a 401). A failure specific to the starting caller's
// credential (redditCredentialSpecific: its token refused, or a 401) is not: a caller that did not perform the walk and receives one reads the list itself with its
// own client, bounded by its own ctx, and caches it on success.
//
// Every walk records its outcome and duration itself, once, through the recorder of the caller
// whose call performed it (service.UpstreamCallRecorderFrom), when ListInterests returns; so a
// walk that succeeds after its starting caller gave up is recorded as the success it was. The
// caller then reports called=false, so the orchestrator does not record it again.
func (d *RedditDispatcher) redditInterests(ctx context.Context, client *reddit.Client) ([]reddit.Interest, error) {
	cache := d.interestCache()
	if rows, ok := cache.get(); ok {
		return rows, nil
	}
	record := service.UpstreamCallRecorderFrom(ctx)
	var performed atomic.Bool
	ch := d.interestsFlight.DoChan(redditInterestsFlightKey, func() (any, error) {
		if rows, ok := cache.get(); ok {
			return rows, nil
		}
		performed.Store(true)
		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), redditInterestFetchTimeout)
		defer cancel()
		return d.readInterests(fetchCtx, client, record)
	})
	if d.interestsFlightJoined != nil {
		d.interestsFlightJoined()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			if performed.Load() || !redditCredentialSpecific(res.Err) {
				return nil, res.Err
			}
			// Another caller's walk failed; that failure may be its credential, not ours.
			if rows, ok := cache.get(); ok {
				return rows, nil
			}
			return d.readInterests(ctx, client, record)
		}
		shared, ok := res.Val.([]reddit.Interest)
		if !ok {
			return nil, fmt.Errorf("reddit interest walk returned %T", res.Val)
		}
		// Every waiter gets the same slice: hand each its own copy, as the cache does.
		return slices.Clone(shared), nil
	}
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
	d.interestCache().put(rows)
	return rows, nil
}

// interestCache returns the dispatcher's interest cache, building it on first use so a dispatcher
// built by NewRedditDispatcher or directly gets one either way.
func (d *RedditDispatcher) interestCache() *redditInterestCache {
	d.interestsOnce.Do(func() {
		if d.interests == nil {
			d.interests = &redditInterestCache{now: time.Now}
		}
	})
	return d.interests
}
