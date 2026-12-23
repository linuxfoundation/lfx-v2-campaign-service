// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Targeting entity lists (#1047): the whole value list of one facet, from LinkedIn's
// adTargetingFacet finder, which LinkedIn recommends for memberBehaviors, buyerGroups,
// companyCategory and growthRate ("Discovering Targeting Entities", li-lms-2026-11):
//
//	GET /rest/adTargetingEntities?q=adTargetingFacet&facet=urn%3Ali%3AadTargetingFacet%3A<key>&queryVersion=QUERY_USES_URNS
//
// The answer is one unpaged list ("paging": {"count": 2147483647, "start": 0}), LinkedIn's own
// taxonomy, the same for every token and every ad account. locale is left to LinkedIn's
// documented default (en, US), as the typeahead leaves it.

// maxListedEntities bounds what one list keeps. LinkedIn documents 56 buyer groups and a
// handful of values for the other three; this only stops an unexpectedly large answer from being
// passed on whole.
const maxListedEntities = 500

// IsListFinderFacet reports whether ListTargetingEntities serves facet: one of the list-gated
// facets (#1047). They are served whatever their deployment gate: the list is a read, and the
// gate refuses them at create and update.
func IsListFinderFacet(facet string) bool {
	f, ok := targetingFacets[facet]
	return ok && f.listGated
}

// ListTargetingEntities runs LinkedIn's adTargetingFacet finder for one list facet and returns
// its entities in LinkedIn's order, de-duplicated by URN. An entry whose URN is not one a create
// accepts for the facet, that carries no name, that LinkedIn marks isTargetable false, or that
// comes past maxListedEntities is dropped and counted in dropped, so the picker never offers a value the create then refuses.
//
// Sent ONCE (withSendOnce), as the typeahead is: a 429 comes back as the error (503), and the
// cache in front of it serves every later read of the facet.
func (c *Client) ListTargetingEntities(ctx context.Context, facet string) (_ []TargetingEntity, dropped int, _ error) {
	if !IsListFinderFacet(facet) {
		return nil, 0, fmt.Errorf("%w: facet must be one of %s", ErrTypeaheadInvalid, strings.Join(ListTargetingFacetKeys(), ", "))
	}
	f := targetingFacets[facet]
	resp, err := c.doRequest(withSendOnce(ctx), http.MethodGet, "adTargetingEntities", nil, map[string]string{
		"q":            "adTargetingFacet",
		"facet":        facetURN(facet),
		"queryVersion": "QUERY_USES_URNS",
	}, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("list linkedin targeting entities: %w", err)
	}
	if resp.Elements == nil {
		return nil, 0, errors.New("list linkedin targeting entities: a 2xx response with no elements field")
	}
	out := make([]TargetingEntity, 0, min(len(*resp.Elements), maxListedEntities))
	seen := make(map[string]struct{}, len(*resp.Elements))
	for _, el := range *resp.Elements {
		urn := strings.TrimSpace(el.URN)
		name := strings.TrimSpace(el.Name)
		valid := slices.Contains(f.enum, urn)
		if f.enum == nil {
			valid = f.pattern.MatchString(urn)
		}
		if !valid || name == "" || (el.IsTargetable != nil && !*el.IsTargetable) {
			dropped++
			continue
		}
		if _, dup := seen[urn]; dup {
			continue
		}
		seen[urn] = struct{}{}
		if len(out) == maxListedEntities {
			dropped++ // past the cap: counted, so the cut is visible in the caller's log
			continue
		}
		out = append(out, TargetingEntity{URN: urn, Name: name})
	}
	return out, dropped, nil
}
