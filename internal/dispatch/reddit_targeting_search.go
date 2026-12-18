// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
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
// reach no credential still gets its refusal. called is false for the deployment gate, a local
// refusal and a cache hit. The query is the operator's free text and is never logged.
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
		rows, ok := d.interestCache().get()
		if !ok {
			called = true
			if rows, err = client.ListInterests(ctx); err != nil {
				return nil, true, err
			}
			d.interestCache().put(rows)
		}
		out, truncated := filterRedditInterests(rows, search.Query, search.Limit)
		return &model.RedditTargetingOptions{Options: out, Truncated: truncated}, called, nil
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
// case), in Reddit's order, then the cities Reddit matched with cities_search (any other kind in
// that answer is kept only when its name matches too), de-duplicated by id, first kept. At most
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
			if g.Kind == reddit.GeoKindCity || reddit.NameMatches(g.Name, query) {
				add(g)
			}
		}
	}
	return out, truncated
}

// filterRedditInterests keeps the interests whose name contains query (ignoring case), sorted by
// name ignoring case, then id, at most limit; truncated reports that more matched. It always
// returns a NON-NIL slice.
func filterRedditInterests(rows []reddit.Interest, query string, limit int) ([]model.RedditTargetingOption, bool) {
	matched := make([]reddit.Interest, 0, len(rows))
	for _, r := range rows {
		if reddit.NameMatches(r.Name, query) {
			matched = append(matched, r)
		}
	}
	sort.SliceStable(matched, func(i, j int) bool {
		a, b := strings.ToLower(matched[i].Name), strings.ToLower(matched[j].Name)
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
// rarely, and a retired id is still refused by the create's own interest resolution, so ten minutes
// of staleness is harmless while sparing the shared Targeting Taxonomy rate limit.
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
