// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// RedditTargetingSearcher is an OPTIONAL dispatcher capability: search Reddit's targeting taxonomy
// (locations, interests) by name (#870). Type-asserted like MetaTargetingSearcher; a dispatcher
// without it yields ErrTargetingLookupUnsupported (400) and Reddit is never contacted.
//
// A successful call MUST return a non-nil result with a NON-NIL Options slice. called reports
// whether Reddit was contacted by a call the orchestrator should record: false for the deployment
// gate, a local refusal before any request and a cache hit, and false for a call the searcher
// already recorded itself through UpstreamCallRecorderFrom(ctx) (the shared interest and country
// listing walks, whose outcome must not depend on whichever caller started it, and the cities
// read that follows a cached listing, #884).
type RedditTargetingSearcher interface {
	SearchRedditTargeting(ctx context.Context, projectID string, platform model.Provider, q model.RedditTargetingQuery) (res *model.RedditTargetingOptions, called bool, err error)
}

const opSearchRedditTargeting = "search_reddit_targeting"

// UpstreamCallRecorder records one upstream call's outcome and duration. It is safe to call after
// the request that carried it has ended: it records on a context detached from that request's
// cancellation.
type UpstreamCallRecorder func(err error, elapsed time.Duration)

type upstreamCallRecorderKey struct{}

// WithUpstreamCallRecorder returns ctx carrying rec, for a searcher to record a call itself.
func WithUpstreamCallRecorder(ctx context.Context, rec UpstreamCallRecorder) context.Context {
	return context.WithValue(ctx, upstreamCallRecorderKey{}, rec)
}

// UpstreamCallRecorderFrom returns the recorder ctx carries, or one that records nothing. Never nil.
func UpstreamCallRecorderFrom(ctx context.Context) UpstreamCallRecorder {
	if rec, ok := ctx.Value(upstreamCallRecorderKey{}).(UpstreamCallRecorder); ok && rec != nil {
		return rec
	}
	return func(error, time.Duration) {}
}

// redditTargetingCallTimeout is the total budget of one search: a single deadline covering
// credential resolution and every Reddit read (each paginated walk, every page and any 429 wait
// included). A location search with a query makes up to two reads in sequence (the country listing
// may come from the cache, #884), so its total budget is
// twice this (20s), as Meta's interest search does.
const redditTargetingCallTimeout = 10 * time.Second

// redditTargetingTimeout is the total budget of one search, from credential resolution to the
// last Reddit read.
func redditTargetingTimeout(q model.RedditTargetingQuery) time.Duration {
	if q.Kind == reddit.TargetingSearchLocation && q.Query != nil {
		return 2 * redditTargetingCallTimeout
	}
	return redditTargetingCallTimeout
}

// ReadRedditTargeting runs a Reddit targeting search through the platform's dispatcher. A pure
// read; nothing is persisted.
func (o *Orchestrator) ReadRedditTargeting(ctx context.Context, projectID string, platform model.Provider, q model.RedditTargetingQuery) (*model.RedditTargetingOptions, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	s, ok := d.(RedditTargetingSearcher)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, redditTargetingTimeout(q))
	defer cancel()
	// A call the searcher records itself (a shared taxonomy walk) may finish after this request
	// has returned or been cancelled, so it records on a context detached from that cancellation.
	recordCtx := context.WithoutCancel(ctx)
	callCtx = WithUpstreamCallRecorder(callCtx, func(err error, elapsed time.Duration) {
		o.recordUpstream(recordCtx, platform, opSearchRedditTargeting, time.Now().Add(-elapsed), err)
	})
	start := time.Now()
	res, called, err := s.SearchRedditTargeting(callCtx, projectID, platform, q)
	if called {
		o.recordUpstream(ctx, platform, opSearchRedditTargeting, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil || res.Options == nil {
		return nil, fmt.Errorf("%s targeting searcher returned a nil result with no error", platform)
	}
	return res, nil
}

var redditAdsTargetingSearch = accountDiscovery{
	provider:        model.ProviderRedditAds,
	displayName:     "reddit ads",
	notUsableRemedy: redditAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "targeting search",
}

// SearchRedditAdsTargeting searches Reddit's locations and interests by name for the
// redditConfig.subCountryGeoTargets and interests pickers (#870).
//
// Gated on campaign_manager (the project-api gateway rule), NOT global_marketing_ops like the
// custom-audience and pixel pickers: those list resources ON the shared LF Reddit ad account. This
// read names only Reddit's own taxonomy, identical for every token, as SearchMetaTargetingOptions
// argues for Meta. The reserved LF scope stays unaddressable.
//
// The parameters are checked before anything else, so a bad search is a 400 with no credential
// resolved and no Reddit call. The deployment gate (REDDIT_TARGETING_LOOKUP_ENABLED) is then
// checked here, before any backend is resolved, as SearchMetaTargetingOptions does, with the same
// 400 the dispatcher's own gate yields; the dispatcher keeps its gate for any other caller. The
// query is never logged or echoed.
func (s *ConnectionService) SearchRedditAdsTargeting(ctx context.Context, p *conn.SearchRedditAdsTargetingPayload) (*conn.RedditAdsTargetingOptions, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	// Re-applies the design constraints for a caller that bypasses the generated decoder.
	if _, err := reddit.NormalizeTargetingSearch(p.Type, p.Country, p.Query, p.Limit); err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: redditTargetingSearchInvalidMessage}
	}
	if os.Getenv(constants.EnvRedditTargetingLookupEnabled) != "true" {
		return nil, &conn.BadRequestError{Code: "400", Message: redditAdsTargetingSearch.label() + " is not supported for this platform"}
	}
	_, _, orch, err := s.resolveBackendWithOrch(redditAdsTargetingSearch.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.ReadRedditTargeting(ctx, p.ProjectID, model.ProviderRedditAds,
		model.RedditTargetingQuery{Kind: p.Type, Country: p.Country, Query: p.Query, Limit: p.Limit})
	if rerr != nil {
		if errors.Is(rerr, domain.ErrTargetingQueryInvalid) {
			return nil, &conn.BadRequestError{Code: "400", Message: redditTargetingSearchInvalidMessage}
		}
		return nil, s.classifyTargetingLookupError(ctx, p.ProjectID, redditAdsTargetingSearch, rerr)
	}
	out := make([]*conn.RedditAdsTargetingOption, 0, len(res.Options))
	for _, r := range res.Options {
		out = append(out, &conn.RedditAdsTargetingOption{
			ID: r.ID, Name: r.Name, Kind: optionalString(r.Kind), Country: optionalString(r.Country),
			Region: optionalString(r.Region), Dma: r.DMA,
		})
	}
	return &conn.RedditAdsTargetingOptions{Type: p.Type, Options: out, OptionCount: len(out), Truncated: res.Truncated}, nil
}

// redditTargetingSearchInvalidMessage is the 400 for a bad search. Service-authored; it names the
// rules, never the caller's values.
var redditTargetingSearchInvalidMessage = "the targeting search is not valid: type must be one of " +
	strings.Join(reddit.TargetingSearchKinds(), ", ") + "; country is a required ISO 3166-1 alpha-2 code for location and " +
	"is not accepted for interest; query, when sent, is 1-" + strconv.Itoa(reddit.MaxTargetingQueryLen) +
	" characters after trimming with no control characters; limit is 1-" + strconv.Itoa(reddit.MaxTargetingSearchLimit)
