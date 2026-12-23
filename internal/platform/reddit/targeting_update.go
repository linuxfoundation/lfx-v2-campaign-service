// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package reddit

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// ---------------------------------------------------------------------------
// Ad-group audience targeting update (#903): communities, interests, geolocations and
// excluded_geolocations of an existing ad group.
//
// The write is the keyword add's (keyword_add.go): one PATCH /ad_groups/{id} of the WHOLE
// targeting object, every member it does not change sent back exactly as read (keywords,
// excluded_keywords, placements, devices, custom audiences, ...), with only the named members
// replaced. A member cleared by the update is LEFT OUT of the object, which clears it under the
// "replaced as a whole object" semantics keyword_targeting.go records; under merge semantics it
// would stay, and the caller's confirming re-read reports that as unconfirmed.
//
// UNVERIFIED against a live account: that Reddit reads back communities, interests and
// geolocations in the form they were written (names, ids, upper-case codes), and that a member
// left out is cleared. The dispatcher keeps the lever behind REDDIT_TARGETING_UPDATE_ENABLED.
// ---------------------------------------------------------------------------

// Targeting members the update writes, as Reddit names them in the ad group's targeting object.
const (
	MemberCommunities          = "communities"
	MemberInterests            = "interests"
	MemberGeolocations         = "geolocations"
	MemberExcludedGeolocations = "excluded_geolocations"
	memberExcludedCommunities  = "excluded_communities"

	// MaxInterestEntryRunes bounds one reddit_targeting.interests entry, as the API schema does.
	MaxInterestEntryRunes = 100
)

// TargetingUpdateRequest is the reddit_targeting of update-campaign-targeting. A nil member is
// left as Reddit holds it; a non-nil one replaces it. An EMPTY Interests or ExcludedGeolocations
// clears that member; Communities and Geolocations cannot be cleared.
type TargetingUpdateRequest struct {
	Communities          []string
	Interests            []string
	Geolocations         []string
	ExcludedGeolocations []string
}

// Members lists the members the request names, in a fixed order.
func (r TargetingUpdateRequest) Members() []string {
	var out []string
	if r.Communities != nil {
		out = append(out, MemberCommunities)
	}
	if r.Interests != nil {
		out = append(out, MemberInterests)
	}
	if r.Geolocations != nil {
		out = append(out, MemberGeolocations)
	}
	if r.ExcludedGeolocations != nil {
		out = append(out, MemberExcludedGeolocations)
	}
	return out
}

// TargetingUpdateError is a refused reddit_targeting member: Field is the request field
// (communities, interests, geolocations, excluded_geolocations) and Msg the service-authored
// reason; any caller value in Msg went through domain.CallerValue.
type TargetingUpdateError struct {
	Field string
	Msg   string
}

func (e *TargetingUpdateError) Error() string {
	if e.Field == "" {
		return "reddit_targeting: " + e.Msg
	}
	return "reddit_targeting." + e.Field + ": " + e.Msg
}

// createFieldWords maps the redditConfig names the shared geo rules use in their messages to the
// update's field names. Longer names first: a Replacer tries its pairs in order.
var createFieldWords = strings.NewReplacer(
	FieldExcludedSubCountryGeoTargets, MemberExcludedGeolocations,
	FieldSubCountryGeoTargets, MemberGeolocations,
	FieldExcludedGeoTargets, MemberExcludedGeolocations,
	"geoTargets", MemberGeolocations,
	"this create", "this update",
)

// geoRuleError turns a shared geo rule's *ExclusionError into the update's wording.
func geoRuleError(field string, err error) error {
	var ex *ExclusionError
	if errors.As(err, &ex) {
		return &TargetingUpdateError{Field: field, Msg: createFieldWords.Replace(ex.Msg)}
	}
	return &TargetingUpdateError{Field: field, Msg: err.Error()}
}

// NormalizeTargetingUpdate applies the update's request rules before anything is read or sent:
//
//   - at least one member is named;
//   - communities: CreateCampaign's subreddit rules (trim, optional r/, blanks and
//     case-insensitive duplicates dropped), each a 2-21 character subreddit name, 1 to
//     MaxResolvedSubreddits after normalizing;
//   - interests: trimmed, none blank or over MaxInterestEntryRunes, exact duplicates dropped, at
//     most MaxResolvedInterests;
//     empty clears them;
//   - geolocations: 1 or more, trimmed and upper-cased, each an ISO 3166-1 alpha-2 country or a
//     Reddit region, city or DMA id (subcountry_geo.go), with create's overlap rules;
//   - excluded_geolocations: trimmed and upper-cased countries or sub-country ids; empty clears
//     them. When geolocations is also named the pair is checked with create's rules here; when it
//     is not, the caller checks it against each ad group's current geolocations (CheckGeoPair).
func NormalizeTargetingUpdate(r TargetingUpdateRequest) (TargetingUpdateRequest, error) {
	var out TargetingUpdateRequest
	if r.Communities == nil && r.Interests == nil && r.Geolocations == nil && r.ExcludedGeolocations == nil {
		return out, &TargetingUpdateError{Msg: "name at least one of communities, interests, geolocations or excluded_geolocations"}
	}
	if r.Communities != nil {
		names := NormalizeSubreddits(r.Communities)
		if len(names) == 0 {
			return out, &TargetingUpdateError{Field: MemberCommunities, Msg: "at least one community is required; a subreddit ad group without communities would target by geography alone"}
		}
		if len(names) > MaxResolvedSubreddits {
			return out, &TargetingUpdateError{Field: MemberCommunities, Msg: fmt.Sprintf("at most %d distinct communities are accepted, got %d", MaxResolvedSubreddits, len(names))}
		}
		for _, n := range names {
			if !subredditNameRE.MatchString(n) {
				return out, &TargetingUpdateError{Field: MemberCommunities, Msg: fmt.Sprintf("%s is not a subreddit name (2-21 letters, digits or underscores, optionally prefixed r/)", domain.CallerValue(n))}
			}
		}
		out.Communities = names
	}
	if r.Interests != nil {
		if len(r.Interests) > MaxResolvedInterests {
			return out, &TargetingUpdateError{Field: MemberInterests, Msg: fmt.Sprintf("at most %d entries are accepted, got %d", MaxResolvedInterests, len(r.Interests))}
		}
		out.Interests = []string{}
		seen := map[string]struct{}{}
		for i, raw := range r.Interests {
			v := strings.TrimSpace(raw)
			if v == "" {
				return out, &TargetingUpdateError{Field: MemberInterests, Msg: fmt.Sprintf("entry %d is blank", i+1)}
			}
			// Length only: an entry is an interest id ("technology_v3") or, with resolution on, a
			// name ("Machine Learning"), so no id pattern would admit both.
			if n := utf8.RuneCountInString(v); n > MaxInterestEntryRunes {
				return out, &TargetingUpdateError{Field: MemberInterests, Msg: fmt.Sprintf("entry %d is %d characters; at most %d are accepted", i+1, n, MaxInterestEntryRunes)}
			}
			if _, dup := seen[v]; dup {
				continue
			}
			seen[v] = struct{}{}
			out.Interests = append(out.Interests, v)
		}
	}
	if r.Geolocations != nil {
		geos, err := upperEntries(MemberGeolocations, r.Geolocations)
		if err != nil {
			return out, err
		}
		if len(geos) == 0 {
			return out, &TargetingUpdateError{Field: MemberGeolocations, Msg: "at least one geolocation is required"}
		}
		out.Geolocations = geos
	}
	if r.ExcludedGeolocations != nil {
		excl, err := upperEntries(MemberExcludedGeolocations, r.ExcludedGeolocations)
		if err != nil {
			return out, err
		}
		out.ExcludedGeolocations = excl
	}
	if out.Geolocations != nil {
		excl := out.ExcludedGeolocations
		geos, normExcl, err := CheckGeoPair(out.Geolocations, excl)
		if err != nil {
			return out, err
		}
		out.Geolocations = geos
		if out.ExcludedGeolocations != nil {
			out.ExcludedGeolocations = normExcl
		}
	} else if len(out.ExcludedGeolocations) > 0 {
		// Shape only; the pair is checked against each ad group's own geolocations.
		for _, g := range out.ExcludedGeolocations {
			if !isCountryCode(g) && !isSubCountryID(g) {
				return out, &TargetingUpdateError{Field: MemberExcludedGeolocations, Msg: fmt.Sprintf("%s is not an ISO 3166-1 alpha-2 country code or a Reddit region (US-CA), city (CA:6167865) or DMA (662) geolocation id", domain.CallerValue(g))}
			}
		}
	}
	return out, nil
}

// upperEntries trims and upper-cases each entry, refusing a blank one and dropping duplicates.
func upperEntries(field string, in []string) ([]string, error) {
	out := make([]string, 0, len(in))
	seen := map[string]struct{}{}
	for i, raw := range in {
		v := strings.ToUpper(strings.TrimSpace(raw))
		if v == "" {
			return nil, &TargetingUpdateError{Field: field, Msg: fmt.Sprintf("entry %d is blank", i+1)}
		}
		if _, dup := seen[v]; dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out, nil
}

func isCountryCode(v string) bool { return geoCodeRE.MatchString(v) && iso3166Alpha2[v] }

func isSubCountryID(v string) bool {
	c := subCountryCountry(v)
	return c != "" && iso3166Alpha2[c]
}

// splitGeos separates whole countries (two letters) from sub-country ids, in order.
func splitGeos(in []string) (countries, sub []string) {
	for _, g := range in {
		if geoCodeRE.MatchString(g) {
			countries = append(countries, g)
		} else {
			sub = append(sub, g)
		}
	}
	return countries, sub
}

// CheckGeoPair applies create's geography rules to the FINAL geolocations and
// excluded_geolocations of one ad group (each already trimmed and upper-cased): countries are
// assigned ISO 3166-1 alpha-2 codes; sub-country ids are region, city or DMA ids not inside a
// country targeted or excluded as a whole (NormalizeSubCountryGeoTargets); an excluded country is
// not targeted (NormalizeTargetingExclusions); an excluded sub-country id lies inside a country
// targeted as a whole (NormalizeExcludedSubCountryGeoTargets). It returns the lists as they are
// sent: countries first, then sub-country ids, as at create.
func CheckGeoPair(geos, excluded []string) ([]string, []string, error) {
	countries, sub := splitGeos(geos)
	for _, c := range countries {
		if !iso3166Alpha2[c] {
			return nil, nil, &TargetingUpdateError{Field: MemberGeolocations, Msg: fmt.Sprintf("%s is not an ISO 3166-1 alpha-2 country code", domain.CallerValue(c))}
		}
	}
	exclCountries, exclSub := splitGeos(excluded)
	subGeo, err := NormalizeSubCountryGeoTargets(countries, exclCountries, sub)
	if err != nil {
		return nil, nil, geoRuleError(MemberGeolocations, err)
	}
	ex, err := NormalizeTargetingExclusions(nil, countries, sub, nil, exclCountries)
	if err != nil {
		return nil, nil, geoRuleError(MemberExcludedGeolocations, err)
	}
	exSub, err := NormalizeExcludedSubCountryGeoTargets(countries, sub, exclCountries, exclSub)
	if err != nil {
		return nil, nil, geoRuleError(MemberExcludedGeolocations, err)
	}
	outGeos := append(append([]string{}, countries...), subCountryGeoIDs(subGeo)...)
	outExcl := append(append([]string{}, ex.Geolocations...), subCountryGeoIDs(exSub)...)
	return outGeos, outExcl, nil
}

// SubCountryEntries returns the sub-country ids in a normalized geolocation list as SubCountryGeo
// entries, for ValidateGeolocations.
func SubCountryEntries(geos []string) []SubCountryGeo {
	_, sub := splitGeos(geos)
	out := make([]SubCountryGeo, 0, len(sub))
	for i, id := range sub {
		out = append(out, SubCountryGeo{ID: id, Country: subCountryCountry(id), Entry: i + 1})
	}
	return out
}

// HasSubCountry reports whether a normalized geolocation list holds a sub-country id.
func HasSubCountry(geos []string) bool {
	_, sub := splitGeos(geos)
	return len(sub) > 0
}

// HasCountry reports whether a normalized geolocation list holds a whole country.
func HasCountry(geos []string) bool {
	c, _ := splitGeos(geos)
	return len(c) > 0
}

// StringMember returns a targeting member that is an array of strings, as read: its values, and
// whether the member is present (a null member is absent). A member of any other shape is
// ErrTargetingUnreadable.
func (t *AdGroupTargeting) StringMember(name string) ([]string, bool, error) {
	raw, ok := t.members[name]
	if !ok || string(bytes.TrimSpace(raw)) == "null" {
		return []string{}, false, nil
	}
	values, _, err := decodeStringArray(raw)
	if err != nil {
		return nil, true, err
	}
	return values, true, nil
}

// ExcludedCommunities is the excluded_communities member as read; empty when absent.
func (t *AdGroupTargeting) ExcludedCommunities() ([]string, error) {
	v, _, err := t.StringMember(memberExcludedCommunities)
	return v, err
}

// FingerprintExceptMembers fingerprints every targeting member except the named ones, so a
// re-read after a write of those members can prove nothing else moved.
func (t *AdGroupTargeting) FingerprintExceptMembers(names ...string) (string, error) {
	skip := make(map[string]bool, len(names))
	for _, n := range names {
		skip[n] = true
	}
	rest := make(map[string]json.RawMessage, len(t.members))
	for k, v := range t.members {
		if !skip[k] {
			rest[k] = v
		}
	}
	return targetingFingerprint(rest)
}

// SameMemberValues reports whether a member read back holds the values written: the same
// multiset, in any order, compared ignoring case for communities and geolocations (Reddit may
// echo its own spelling) and exactly for interest ids.
func SameMemberValues(member string, got, want []string) bool {
	if member == MemberInterests {
		return SameKeywords(got, want)
	}
	fold := func(in []string) []string {
		out := make([]string, len(in))
		for i, v := range in {
			out[i] = strings.ToLower(strings.TrimSpace(v))
		}
		sort.Strings(out)
		return out
	}
	return SameKeywords(fold(got), fold(want))
}

// ReplaceAdGroupTargetingMembers writes base's targeting back with each member in set replaced
// (an EMPTY list removes the member), via PATCH /ad_groups/{id} with {"data":{"targeting":{...}}}.
// Every other member is sent exactly as base read it (compacted, never re-escaped). base MUST be
// the read of this same ad group, in this client's account, that the caller validated.
//
// The PATCH is sent ONCE and a 429 is NOT retried, for RemoveAdGroupKeywords' reason: the write
// replaces the whole targeting from a pre-read snapshot. A 429, transport failure, 3xx or 5xx is
// UNCONFIRMED (IsOutcomeUnconfirmed); any other 4xx is a definite refusal (IsPlatformRefusal). A
// 2xx echo naming another ad group or account, or a written member other than the one sent, is
// UNCONFIRMED.
func (c *Client) ReplaceAdGroupTargetingMembers(ctx context.Context, adGroupID string, base *AdGroupTargeting, set map[string][]string) error {
	path, adGroupID, err := c.adGroupBidPath(adGroupID)
	if err != nil {
		return err
	}
	if base == nil || base.members == nil || base.AdGroupID != adGroupID || base.accountID != strings.TrimSpace(c.account.AccountID) {
		return fmt.Errorf("reddit: update ad group %s targeting: no targeting read of this ad group to write back: %w", adGroupID, ErrTargetingUnreadable)
	}
	if len(set) == 0 {
		return fmt.Errorf("reddit: update ad group %s targeting: nothing to change", adGroupID)
	}
	targeting := make(map[string]json.RawMessage, len(base.members)+len(set))
	for k, v := range base.members {
		targeting[k] = v
	}
	for k, values := range set {
		if len(values) == 0 {
			delete(targeting, k)
			continue
		}
		e, eerr := encodeNoEscape(values)
		if eerr != nil {
			return fmt.Errorf("reddit: update ad group %s targeting: %w", adGroupID, eerr)
		}
		targeting[k] = e
	}
	encoded, err := encodeNoEscape(map[string]any{"data": map[string]any{"targeting": targeting}})
	if err != nil {
		return fmt.Errorf("reddit: update ad group %s targeting: %w", adGroupID, err)
	}

	resp, err := c.requestNoThrottleRetry(ctx, http.MethodPatch, path, preEncodedBody(encoded))
	if err != nil {
		return fmt.Errorf("reddit: update ad group %s targeting: %w", adGroupID, err)
	}
	if resp == nil {
		return nil
	}
	// The raw echo, before any decode and BEFORE the absent/null-data fast path below (#910), as
	// GetAdGroupTargeting checks its read: a duplicated key (the envelope's "data", the id, or a
	// member inside targeting) would resolve last-wins and could confirm a write from one of two
	// answers — {"data":{...},"data":null} would otherwise read as a bare acknowledgement — so an
	// ambiguous echo stays unconfirmed.
	if err := identityjson.Check(resp.raw); err != nil {
		return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update response for ad group %s cannot be trusted: %w", adGroupID, err)}
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return nil
	}
	var echo adGroupTargetingWire
	if jerr := json.Unmarshal(resp.Data, &echo); jerr != nil {
		return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("decode 2xx targeting update response for ad group %s: not an ad group object", adGroupID)}
	}
	if got := strings.TrimSpace(echo.ID); got != "" && got != adGroupID {
		return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged for ad group %s", adGroupID, got)}
	}
	if got := strings.TrimSpace(echo.AdAccountID); got != "" && got != strings.TrimSpace(c.account.AccountID) {
		return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged under another ad account", adGroupID)}
	}
	if t := bytes.TrimSpace(echo.Targeting); len(t) > 0 && string(t) != "null" {
		members, _, _, derr := decodeTargeting(t)
		if derr != nil {
			return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged with a targeting that cannot be read", adGroupID)}
		}
		echoed := &AdGroupTargeting{members: members}
		for k, want := range set {
			got, _, gerr := echoed.StringMember(k)
			if gerr != nil || !SameMemberValues(k, got, want) {
				return &transportError{Method: http.MethodPatch, Path: "ad group targeting", Err: fmt.Errorf("targeting update for ad group %s was acknowledged with a %s other than the one sent", adGroupID, k)}
			}
		}
	}
	return nil
}
