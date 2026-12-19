// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ---------------------------------------------------------------------------
// Targeting readback for the Optimize editor (#851)
//
// ParseTargetingCriteria reads a campaign's live targetingCriteria (GetCampaignSettings records
// it raw) into update-campaign-targeting's request shape, so an editor can open on what LinkedIn
// serves and send it back. It is the inverse of customTargetingCriteria:
//
//   - the one include.and clause whose only facet is a location facet becomes GeoURNs and
//     LocationFacet (locations or profileLocations);
//   - every other include.and clause becomes one Include entry, in LinkedIn's order, with each
//     facet URN (urn:li:adTargetingFacet:<key>) shortened to <key>;
//   - exclude.or becomes Exclude.
//
// An empty facet list is dropped, and a clause left with no facet is dropped too: the profile
// create sends `groups: []` beside skills, and the update refuses an empty facet.
//
// Facet names are NOT checked against the update's accepted set here. A campaign edited in
// Campaign Manager can carry facets this service does not write (ageRanges, genders...); they
// are returned as read, and PrepareTargetingUpdate's refusal of them tells the caller the
// targeting cannot be edited here. What this function refuses (ErrTargetingUnreadable) is a
// SHAPE it cannot represent: not the and/or nesting create writes, a facet key that is not a
// facet URN, a value that is not a list of strings, no location clause, more than one, or a
// location facet sharing a clause with another facet.
// ---------------------------------------------------------------------------

// ErrTargetingUnreadable marks a targetingCriteria whose shape the update's request cannot
// represent. Its sentence is service-authored; LinkedIn's values never appear in it.
var ErrTargetingUnreadable = errors.New("linkedin: the campaign's targetingCriteria cannot be represented as an update")

// facetURNPrefix is the key prefix of every facet in a targetingCriteria.
const facetURNPrefix = "urn:li:adTargetingFacet:"

// CurrentTargeting is a campaign's live targeting in update-campaign-targeting's shape.
type CurrentTargeting struct {
	// GeoURNs are the location clause's values, in LinkedIn's order.
	GeoURNs []string
	// LocationFacet is the location clause's facet: FacetLocations or FacetProfileLocations.
	LocationFacet string
	// Targeting holds the remaining include clauses and the exclusions.
	Targeting *Targeting
	// InterfaceLocales are the interfaceLocales values named in any include clause, de-duplicated
	// in order; nil when no clause names one.
	InterfaceLocales []string
}

func targetingUnreadable(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTargetingUnreadable, fmt.Sprintf(format, args...))
}

// strictObject decodes raw as a JSON object and refuses any key outside allowed.
func strictObject(raw json.RawMessage, where string, allowed ...string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, targetingUnreadable("%s is not an object", where)
	}
	for k := range obj {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			return nil, targetingUnreadable("%s holds a key other than %s", where, strings.Join(allowed, ", "))
		}
	}
	return obj, nil
}

// parseFacetMap reads one {"<facet URN>": [values]} map into {<key>: values}, dropping empty lists.
func parseFacetMap(raw json.RawMessage, where string) (map[string][]string, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, targetingUnreadable("%s is not an object of facets", where)
	}
	out := make(map[string][]string, len(obj))
	for urn, rawValues := range obj {
		key, ok := strings.CutPrefix(urn, facetURNPrefix)
		if !ok || key == "" || strings.Contains(key, ":") {
			return nil, targetingUnreadable("%s names a facet that is not a %s<name> URN", where, facetURNPrefix)
		}
		var values []string
		if err := json.Unmarshal(rawValues, &values); err != nil {
			return nil, targetingUnreadable("%s.%s is not a list of strings", where, key)
		}
		if len(values) == 0 {
			continue
		}
		out[key] = values
	}
	return out, nil
}

// isLocationFacet reports whether key is one of the two location facets (#837).
func isLocationFacet(key string) bool { return key == FacetLocations || key == FacetProfileLocations }

// ParseTargetingCriteria reads a campaign's targetingCriteria (the raw value of that key, as
// CampaignSettings.TargetingCriteria holds it) into CurrentTargeting. It makes no request.
func ParseTargetingCriteria(raw json.RawMessage) (*CurrentTargeting, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil, targetingUnreadable("the campaign reports no targetingCriteria")
	}
	top, err := strictObject(raw, "targetingCriteria", "include", "exclude")
	if err != nil {
		return nil, err
	}
	rawInclude, ok := top["include"]
	if !ok {
		return nil, targetingUnreadable("targetingCriteria has no include")
	}
	include, err := strictObject(rawInclude, "include", "and")
	if err != nil {
		return nil, err
	}
	var clauses []json.RawMessage
	if err := json.Unmarshal(include["and"], &clauses); err != nil {
		return nil, targetingUnreadable("include.and is not a list of clauses")
	}

	out := &CurrentTargeting{Targeting: &Targeting{Include: []map[string][]string{}}}
	seenLocale := map[string]struct{}{}
	for i, rawClause := range clauses {
		where := "include.and[" + strconv.Itoa(i) + "]"
		clause, err := strictObject(rawClause, where, "or")
		if err != nil {
			return nil, err
		}
		facets, err := parseFacetMap(clause["or"], where+".or")
		if err != nil {
			return nil, err
		}
		if len(facets) == 0 {
			continue
		}
		if loc, isLoc := locationOnlyClause(facets); isLoc {
			if out.LocationFacet != "" {
				return nil, targetingUnreadable("include.and holds more than one location clause")
			}
			out.LocationFacet = loc
			// De-duplicated in order: the update drops duplicates too, but its HTTP contract caps
			// the raw geo_targets array, so a repeated URN could push a readback past it.
			out.GeoURNs = dedupe(facets[loc])
			continue
		}
		for key := range facets {
			if isLocationFacet(key) {
				return nil, targetingUnreadable("%s names a location facet beside other facets", where)
			}
		}
		for _, v := range facets[FacetInterfaceLocales] {
			if _, dup := seenLocale[v]; !dup {
				seenLocale[v] = struct{}{}
				out.InterfaceLocales = append(out.InterfaceLocales, v)
			}
		}
		out.Targeting.Include = append(out.Targeting.Include, facets)
	}
	if out.LocationFacet == "" {
		return nil, targetingUnreadable("include.and holds no location clause")
	}

	if rawExclude, ok := top["exclude"]; ok && !bytes.Equal(bytes.TrimSpace(rawExclude), []byte("null")) {
		exclude, err := strictObject(rawExclude, "exclude", "or")
		if err != nil {
			return nil, err
		}
		facets, err := parseFacetMap(exclude["or"], "exclude.or")
		if err != nil {
			return nil, err
		}
		if len(facets) > 0 {
			out.Targeting.Exclude = facets
		}
	}
	return out, nil
}

// locationOnlyClause reports whether a clause names exactly one facet and it is a location facet,
// returning that facet.
func locationOnlyClause(facets map[string][]string) (string, bool) {
	if len(facets) != 1 {
		return "", false
	}
	for key := range facets {
		if isLocationFacet(key) {
			return key, true
		}
	}
	return "", false
}

// WithoutEmployerExclusions returns a copy of t whose exclude.employers no longer holds the given
// employer exclusions (compared by id, as the merge compares them). The update merges those back
// on every write, so an editor that shows them as editable would offer a removal that cannot take
// effect. An employers list left empty is dropped, and an exclude left empty is nil.
func WithoutEmployerExclusions(t *Targeting, employerExclusions []string) *Targeting {
	if t == nil {
		return nil
	}
	out := &Targeting{Include: t.Include}
	if len(t.Exclude) == 0 {
		return out
	}
	// Trimmed as the write trims them (validFacets): a create accepts a padded exclusion, sends it
	// trimmed, and records it as given.
	drop := make(map[string]struct{}, len(employerExclusions))
	for _, v := range employerExclusions {
		if v = strings.TrimSpace(v); v != "" {
			drop[employerKey(v)] = struct{}{}
		}
	}
	excl := make(map[string][]string, len(t.Exclude))
	for k, vs := range t.Exclude {
		if k != "employers" {
			excl[k] = vs
			continue
		}
		var kept []string
		for _, v := range vs {
			if _, d := drop[employerKey(v)]; !d {
				kept = append(kept, v)
			}
		}
		if len(kept) > 0 {
			excl[k] = kept
		}
	}
	if len(excl) > 0 {
		out.Exclude = excl
	}
	return out
}

// dedupe returns values without repeats, keeping the first of each in order.
func dedupe(values []string) []string {
	out := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, v := range values {
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}
