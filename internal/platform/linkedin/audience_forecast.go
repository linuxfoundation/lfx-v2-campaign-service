// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Audience size before create (#985, LinkedIn brief LC11). LinkedIn's Audience Counts finder
// (Advertising Targeting › Audience Counts, li-lms-2026-11):
//
//	GET /rest/audienceCounts?q=targetingCriteriaV2&targetingCriteria=(include:(and:List((or:(urn%3Ali%3AadTargetingFacet%3Alocations:List(urn%3Ali%3Ageo%3A102221843))),(or:(urn%3Ali%3AadTargetingFacet%3Askills:List(urn%3Ali%3Askill%3A17))))))
//
// answers {"elements":[{"active":0,"total":25312600}]}. "total" is "a rounded approximation" and
// "To protect member privacy, this value is 0 when the audience size is less than 300", which is
// also "the minimum audience size in order to run a campaign". So a 0 is never reported as a
// count: it is AudienceCount.BelowMinimum.
//
// The criteria are the ones a create sends: ForecastTargetingCriteria renders them through
// customTargetingCriteria, the create's own builder, after the caller has run the create's
// validation (ValidateCreateTargeting, ValidateLocationFacet, ValidateForecastGeoURNs).

// MinAudienceSize is LinkedIn's documented minimum audience for a campaign to run, and the size
// below which audienceCounts answers 0.
const MinAudienceSize = 300

// MaxForecastGeoTargets bounds the geo URNs one forecast names: LinkedIn's per-facet cap
// (maxFacetValues), which the locations clause is under like any other facet.
const MaxForecastGeoTargets = maxFacetValues

// ErrAudienceForecastInvalid marks forecast input refused before any request. Its sentences are
// service-authored; a quoted caller value goes through domain.CallerValue.
var ErrAudienceForecastInvalid = errors.New("linkedin-ads: invalid audience forecast")

// AudienceCount is one audienceCounts answer.
type AudienceCount struct {
	// Total is LinkedIn's rounded member count; 0 when BelowMinimum.
	Total int64
	// BelowMinimum is true when LinkedIn answered 0: fewer than MinAudienceSize members.
	BelowMinimum bool
}

// ValidateForecastGeoURNs checks the forecast's locations as the targeting update does
// (cleanUpdateGeo's rule): at least one, each urn:li:geo:<id>, at most LinkedIn's 100 per facet,
// repeats dropped in first order. That is at least what the create refuses (an empty set, a URN
// of another shape), plus the cap. The create instead drops a blank, unresolved geo and continues;
// here the caller names URNs directly, so a blank one is refused.
func ValidateForecastGeoURNs(urns []string) ([]string, error) {
	if len(urns) == 0 {
		return nil, fmt.Errorf("%w: geo_targets needs at least one urn:li:geo:<id>", ErrAudienceForecastInvalid)
	}
	out := make([]string, 0, len(urns))
	seen := make(map[string]struct{}, len(urns))
	for _, u := range urns {
		if !geoURNRE.MatchString(u) {
			return nil, fmt.Errorf("%w: invalid geo target URN %s: expected urn:li:geo:<id>", ErrAudienceForecastInvalid, quoteValue(u))
		}
		if _, dup := seen[u]; dup {
			continue
		}
		seen[u] = struct{}{}
		out = append(out, u)
	}
	if len(out) > MaxForecastGeoTargets {
		return nil, fmt.Errorf("%w: geo_targets holds %d locations; LinkedIn allows at most %d", ErrAudienceForecastInvalid, len(out), MaxForecastGeoTargets)
	}
	return out, nil
}

// ForecastTargetingCriteria is the audience a create with this targeting would run against:
// customTargetingCriteria, the create's builder, with the request's employer exclusions merged,
// plus the campaign locale. A create never sends interfaceLocales; it sends the campaign locale
// en_US, from which LinkedIn derives it, and audienceCounts takes no locale. So, as
// PrepareTargetingUpdate does for the same reason, when no include clause names interfaceLocales
// one clause {interfaceLocales: [UpdateLocale]} is added, and the count is not widened to every
// interface language. The clause is added even at MaxTargetingClauses: that bound is this
// service's own, the create's clauses are already within it, and the count is not a create. A
// caller that names interfaceLocales gets exactly its own. t is not modified. The caller has
// validated t with the same exclusions, and locationFacet.
func ForecastTargetingCriteria(t *Targeting, geoURNs, employerExclusions []string, locationFacet string) (map[string]any, error) {
	if t == nil {
		return nil, fmt.Errorf("%w: targeting is required", ErrAudienceForecastInvalid)
	}
	audience := &Targeting{Include: t.Include, Exclude: t.Exclude}
	if !namesFacet(t, FacetInterfaceLocales) {
		audience.Include = append(append(make([]map[string][]string, 0, len(t.Include)+1), t.Include...),
			map[string][]string{FacetInterfaceLocales: {UpdateLocale}})
	}
	wrapped, err := customTargetingCriteria(audience, geoURNs, employerExclusions, locationFacet)
	if err != nil {
		return nil, err
	}
	criteria, ok := wrapped["targetingCriteria"].(map[string]any)
	if !ok {
		return nil, errors.New("linkedin-ads: targeting criteria builder returned no targetingCriteria")
	}
	return criteria, nil
}

// restliValue renders a targetingCriteria value in Rest.li 2.0 query syntax: an object is
// (key:value,...) with keys in sorted order, a list is List(a,b), and a string is restliEncode'd
// whole. Keys go through restliEncode too, so a facet URN key is urn%3Ali%3AadTargetingFacet%3A...
// exactly as LinkedIn's encoded sample shows, and no value can break out of its literal. Only the
// shapes customTargetingCriteria builds are accepted.
func restliValue(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return restliEncode(x), nil
	case []string:
		parts := make([]string, len(x))
		for i, s := range x {
			parts[i] = restliEncode(s)
		}
		return "List(" + strings.Join(parts, ",") + ")", nil
	case []any:
		parts := make([]string, len(x))
		for i, el := range x {
			s, err := restliValue(el)
			if err != nil {
				return "", err
			}
			parts[i] = s
		}
		return "List(" + strings.Join(parts, ",") + ")", nil
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, len(keys))
		for i, k := range keys {
			s, err := restliValue(x[k])
			if err != nil {
				return "", err
			}
			parts[i] = restliEncode(k) + ":" + s
		}
		return "(" + strings.Join(parts, ",") + ")", nil
	}
	return "", fmt.Errorf("linkedin-ads: targeting criteria value of type %T cannot be rendered", v)
}

// audienceCountResponse is the audienceCounts body. total is read as raw JSON so wholeCount can
// refuse a fraction, a negative or an exponent rather than round it into a count.
type audienceCountResponse struct {
	Elements *[]struct {
		Total json.RawMessage `json:"total"`
	} `json:"elements"`
}

// parseAudienceCount reads an audienceCounts body. A repeated key anywhere refuses it. It needs at
// least one element (LinkedIn
// returns one per criteria) whose total is a whole, non-negative count; anything else is an error,
// never a zero, so an unexpected answer cannot read as "under 300".
func parseAudienceCount(body []byte) (AudienceCount, error) {
	// encoding/json keeps the last of two repeated keys, so {"total":48000,"total":0} would read as
	// under 300: a repeated key, exact or differing only in case, makes the answer untrusted.
	if err := identityjson.Check(body); err != nil {
		return AudienceCount{}, fmt.Errorf("linkedin audience count: %w", err)
	}
	var parsed audienceCountResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return AudienceCount{}, fmt.Errorf("decode linkedin audience count: %w", err)
	}
	if parsed.Elements == nil || len(*parsed.Elements) == 0 {
		return AudienceCount{}, errors.New("linkedin audience count: a 2xx response with no elements")
	}
	total, ok := wholeCount((*parsed.Elements)[0].Total)
	if !ok {
		return AudienceCount{}, errors.New("linkedin audience count: elements[0].total is not a whole count")
	}
	if total == 0 {
		return AudienceCount{BelowMinimum: true}, nil
	}
	return AudienceCount{Total: total}, nil
}

// AudienceCount asks LinkedIn how many members match criteria (ForecastTargetingCriteria's
// output). Sent ONCE (withSendOnce), as the typeahead is: the forecast is one read the create
// screen makes while the operator edits, so a 429 fails fast (503) rather than holding the screen
// through a backoff on the shared LF token. A pure read.
func (c *Client) AudienceCount(ctx context.Context, criteria map[string]any) (AudienceCount, error) {
	encoded, err := restliValue(criteria)
	if err != nil {
		return AudienceCount{}, err
	}
	resp, err := c.doRequest(withSendOnce(ctx), http.MethodGet, "audienceCounts", nil, map[string]string{
		"q":                 "targetingCriteriaV2",
		"targetingCriteria": encoded,
	}, nil)
	if err != nil {
		return AudienceCount{}, fmt.Errorf("read linkedin audience count: %w", err)
	}
	return parseAudienceCount(resp.raw)
}
