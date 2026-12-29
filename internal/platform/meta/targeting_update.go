// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

var (
	// ErrTargetingRefused marks a targeting Meta itself refused: a definite invalid-parameter
	// answer to the write, so the ad set is unchanged. Meta's text is never surfaced.
	ErrTargetingRefused = errors.New("meta refused the new targeting")
	// ErrTargetingUnreadable marks an ad set targeting this client cannot read safely enough to
	// send back, or a member of it in a shape the update cannot replace. Nothing was written.
	ErrTargetingUnreadable = errors.New("meta reports the ad set's targeting in a shape this service cannot replace")
	// ErrTargetingNarrowed marks detailed targeting with more than one flexible_spec entry
	// ("narrow audience further"), or held outside flexible_spec, so which entry a new list
	// belongs to is unknown.
	ErrTargetingNarrowed = errors.New("the ad set's detailed targeting is narrowed or held outside flexible_spec")
	// ErrTargetingOtherLocations marks geo_locations holding a kind of location the update does not
	// replace (postal codes, DMAs, a radius, a country group), or an ad set that leaves places out:
	// how new locations fit with either is not checked.
	ErrTargetingOtherLocations = errors.New("the ad set targets a kind of location this update does not change, or leaves places out")
)

// TargetingUpdate is a change to an ad set's audience (#981). A nil member is left as Meta holds
// it; a non-nil one replaces it, and an empty list clears it. Ages clear by sending Meta's
// defaults, MinTargetAge and MaxTargetAge.
type TargetingUpdate struct {
	AgeMin, AgeMax          *int
	Genders                 []string
	CustomAudiences         []string
	ExcludedCustomAudiences []string
	AdvantageAudience       *bool
	Locales                 []int
	Interests               []string
	Behaviors               []string
	WorkPositions           []string
	// Countries are ISO 3166-1 alpha-2 codes; Regions and Cities are Meta geo-location keys.
	Countries []string
	Regions   []string
	Cities    []string
}

// IsZero reports whether u names no member at all.
func (u TargetingUpdate) IsZero() bool { return reflect.ValueOf(u).IsZero() }

func (u TargetingUpdate) namesDetailed() bool {
	return u.Interests != nil || u.Behaviors != nil || u.WorkPositions != nil
}

func (u TargetingUpdate) namesGeo() bool {
	return u.Countries != nil || u.Regions != nil || u.Cities != nil
}

// audience is u's members as the create's type, for the create's own rules and lookups.
func (u TargetingUpdate) audience() *AudienceTargeting {
	return &AudienceTargeting{AgeMin: u.AgeMin, AgeMax: u.AgeMax, Genders: u.Genders,
		CustomAudiences: u.CustomAudiences, ExcludedCustomAudiences: u.ExcludedCustomAudiences,
		AdvantageAudience: u.AdvantageAudience, Locales: u.Locales, Interests: u.Interests,
		Behaviors: u.Behaviors, WorkPositions: u.WorkPositions, Regions: u.Regions, Cities: u.Cities}
}

// NormalizeTargetingUpdate applies the create's rules (NormalizeAudienceTargeting) to the members
// u names, keeping which were named: an empty list stays empty and non-nil. Unlike the create,
// which drops an ineligible country and goes on with the rest, a country Meta does not allow is a
// refusal: a replacement must not reach fewer places than the caller asked for. Both genders are
// everyone, so they normalize to an empty (cleared) list. Every refusal is a
// domain.PreflightRefusal.
func NormalizeTargetingUpdate(u TargetingUpdate) (TargetingUpdate, error) {
	n, err := NormalizeAudienceTargeting(u.audience())
	if err != nil {
		return TargetingUpdate{}, err
	}
	if len(n.Genders) == len(metaGenderCodes) {
		n.Genders = nil
	}
	out := TargetingUpdate{
		AgeMin: n.AgeMin, AgeMax: n.AgeMax, AdvantageAudience: n.AdvantageAudience,
		Genders:                 named(u.Genders, n.Genders),
		CustomAudiences:         named(u.CustomAudiences, n.CustomAudiences),
		ExcludedCustomAudiences: named(u.ExcludedCustomAudiences, n.ExcludedCustomAudiences),
		Locales:                 named(u.Locales, n.Locales),
		Interests:               named(u.Interests, n.Interests),
		Behaviors:               named(u.Behaviors, n.Behaviors),
		WorkPositions:           named(u.WorkPositions, n.WorkPositions),
		Regions:                 named(u.Regions, n.Regions),
		Cities:                  named(u.Cities, n.Cities),
	}
	if u.Countries == nil {
		return out, nil
	}
	out.Countries = []string{}
	seen := map[string]bool{}
	for _, raw := range u.Countries {
		cc := strings.ToUpper(strings.TrimSpace(raw))
		_, iso := iso3166Alpha2[cc]
		switch {
		case !iso || !geoCodeRE.MatchString(cc):
			return TargetingUpdate{}, targetingInvalid("countries entry %s is not an ISO 3166-1 alpha-2 country code", domain.CallerValue(raw))
		case metaIneligibleCountries[cc]:
			return TargetingUpdate{}, targetingInvalid("country %s is not eligible for Meta ad targeting (sanctioned or excluded)", cc)
		case regulatedCountries[cc]:
			return TargetingUpdate{}, targetingInvalid("country %s requires a regional compliance declaration in Meta Ads Manager and is excluded from API targeting", cc)
		}
		if !seen[cc] {
			seen[cc] = true
			out.Countries = append(out.Countries, cc)
		}
	}
	return out, nil
}

// named returns the normalized list when the caller sent one, never nil, and nil when it did not.
func named[T any](sent, normalized []T) []T {
	if sent == nil {
		return nil
	}
	if normalized == nil {
		return []T{}
	}
	return normalized
}

// AdSetTargeting is an ad set's targeting as Meta reports it, member by member and verbatim, with
// what the update must know beside it.
type AdSetTargeting struct {
	members map[string]json.RawMessage
	// dsaDisclosed: the ad set names both EU DSA disclosures.
	dsaDisclosed bool
}

// GetAdSetTargeting reads one ad set's targeting and DSA disclosures: GET
// /{ad_set_id}?fields=id,targeting,dsa_beneficiary,dsa_payor. A pure read, so every failure is
// definite. The id must be echoed; a missing or non-object targeting is ErrTargetingUnreadable,
// since every ad set has one and a whole-object write built on "none" would erase it.
func (c *Client) GetAdSetTargeting(ctx context.Context, adSetID string) (*AdSetTargeting, error) {
	adSetID, err := validAdSetID(adSetID)
	if err != nil {
		return nil, err
	}
	raw, err := c.getChecked(ctx, "/"+adSetID+"?fields=id,targeting,dsa_beneficiary,dsa_payor")
	if err != nil {
		return nil, fmt.Errorf("read meta ad set %s targeting: %w", adSetID, err)
	}
	var w struct {
		ID          *string         `json:"id"`
		Targeting   json.RawMessage `json:"targeting"`
		Beneficiary string          `json:"dsa_beneficiary"`
		Payor       string          `json:"dsa_payor"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("read meta ad set %s targeting: the response is not an ad set object", adSetID)
	}
	if w.ID == nil || *w.ID != adSetID {
		return nil, fmt.Errorf("read meta ad set %s targeting: the response does not describe the requested ad set", adSetID)
	}
	out := &AdSetTargeting{dsaDisclosed: strings.TrimSpace(w.Beneficiary) != "" && strings.TrimSpace(w.Payor) != ""}
	if err := json.Unmarshal(w.Targeting, &out.members); err != nil || len(out.members) == 0 {
		return nil, fmt.Errorf("read meta ad set %s targeting: %w", adSetID, ErrTargetingUnreadable)
	}
	return out, nil
}

// PlannedTargeting is the whole targeting an update would send.
type PlannedTargeting struct {
	// Changed is false when the ad set already holds every value the update names.
	Changed bool
	// LocationsChanged is false when the ad set already targets the resulting locations.
	LocationsChanged bool
	members          map[string]json.RawMessage
}

// PlanTargetingUpdate merges u, which must be NormalizeTargetingUpdate's output, into cur and
// returns the whole targeting to send. Meta REPLACES the targeting object on every update, so each
// member u does not name (placements, devices, brand safety, anything set in Ads Manager) is kept
// as Meta reported it, and an entry that stays (an interest, a region) keeps the object Meta reported.
//
// The rules that span members are checked on the RESULT, not on u alone: the age range, Meta's
// limits while Advantage+ audience is on, an audience both included and excluded, at least one
// location. An audience restriction with no Advantage+ setting gets the explicit "off" the create
// sends. It contacts nothing.
func PlanTargetingUpdate(cur *AdSetTargeting, u TargetingUpdate) (*PlannedTargeting, error) {
	// age_range is Meta's suggested ages while Advantage+ audience is on. This service never sends
	// it, and new ages or a new Advantage+ setting beside an old one would contradict it.
	if _, ok := cur.members["age_range"]; ok && (u.AgeMin != nil || u.AgeMax != nil || u.AdvantageAudience != nil) {
		return nil, ErrTargetingUnreadable
	}
	next := make(map[string]json.RawMessage, len(cur.members))
	for k, v := range cur.members {
		next[k] = v
	}
	if u.AgeMin != nil {
		next["age_min"] = mustJSON(*u.AgeMin)
	}
	if u.AgeMax != nil {
		next["age_max"] = mustJSON(*u.AgeMax)
	}
	if u.Genders != nil {
		codes := make([]int, len(u.Genders))
		for i, g := range u.Genders {
			codes[i] = metaGenderCodes[g]
		}
		putList(next, "genders", codes)
	}
	if u.Locales != nil {
		putList(next, "locales", u.Locales)
	}
	for _, l := range []struct {
		member string
		ids    []string
	}{{"custom_audiences", u.CustomAudiences}, {"excluded_custom_audiences", u.ExcludedCustomAudiences}} {
		if l.ids != nil {
			if err := replaceRefs(next, l.member, "id", l.ids); err != nil {
				return nil, err
			}
		}
	}
	if u.namesDetailed() {
		if err := planDetailed(next, u); err != nil {
			return nil, err
		}
	}
	if u.namesGeo() {
		if err := planGeo(next, u); err != nil {
			return nil, err
		}
	}
	if err := planAdvantage(next, u); err != nil {
		return nil, err
	}
	if err := checkPlannedAudience(next); err != nil {
		return nil, err
	}
	changed, err := targetingDiffers(cur.members, next)
	if err != nil {
		return nil, err
	}
	moved, err := targetingDiffers(locationMembers(cur.members), locationMembers(next))
	if err != nil {
		return nil, err
	}
	return &PlannedTargeting{Changed: changed, LocationsChanged: moved, members: next}, nil
}

// locationMembers returns the members of a targeting that say where it reaches.
func locationMembers(m map[string]json.RawMessage) map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	for _, k := range []string{"geo_locations", "excluded_geo_locations"} {
		if v, ok := m[k]; ok {
			out[k] = v
		}
	}
	return out
}

// detailedMembers are Meta's detailed-targeting members. Held at the top level of the targeting, any
// of them is ANDed with flexible_spec, so a list added there would narrow the audience.
var detailedMembers = []string{"interests", "behaviors", "work_positions", "work_employers", "industries", "income",
	"life_events", "family_statuses", "relationship_statuses", "education_statuses", "education_schools", "education_majors",
	"college_years", "user_adclusters"}

// planDetailed replaces the named lists inside the ad set's single flexible_spec entry, keeping the
// entry's other keys. More than one entry, or detailed targeting outside flexible_spec, is refused.
func planDetailed(next map[string]json.RawMessage, u TargetingUpdate) error {
	for _, k := range detailedMembers {
		if _, ok := next[k]; ok {
			return ErrTargetingNarrowed
		}
	}
	var specs []map[string]json.RawMessage
	if raw, ok := next["flexible_spec"]; ok && json.Unmarshal(raw, &specs) != nil {
		return ErrTargetingUnreadable
	}
	if len(specs) > 1 {
		return ErrTargetingNarrowed
	}
	entry := map[string]json.RawMessage{}
	if len(specs) == 1 && specs[0] != nil {
		entry = specs[0]
	}
	for _, l := range []struct {
		member string
		ids    []string
	}{{"interests", u.Interests}, {"behaviors", u.Behaviors}, {"work_positions", u.WorkPositions}} {
		if l.ids != nil {
			if err := replaceRefs(entry, l.member, "id", l.ids); err != nil {
				return err
			}
		}
	}
	if len(entry) == 0 {
		delete(next, "flexible_spec")
		return nil
	}
	next["flexible_spec"] = mustJSON([]map[string]json.RawMessage{entry})
	return nil
}

// plannedGeoKeys are the geo_locations members the update understands: the three it replaces, and
// location_types, which says who counts as "in" a location and is kept.
var plannedGeoKeys = map[string]bool{"countries": true, "regions": true, "cities": true, "location_types": true}

// planGeo replaces the named location lists, refusing any other kind of location, an ad set that
// leaves places out (new locations could contradict them) and an update that would leave none.
func planGeo(next map[string]json.RawMessage, u TargetingUpdate) error {
	geo := map[string]json.RawMessage{}
	if raw, ok := next["geo_locations"]; ok && (json.Unmarshal(raw, &geo) != nil || geo == nil) {
		return ErrTargetingUnreadable
	}
	for k := range geo {
		if !plannedGeoKeys[k] {
			return ErrTargetingOtherLocations
		}
	}
	excluded := map[string]json.RawMessage{}
	if raw, ok := next["excluded_geo_locations"]; ok && json.Unmarshal(raw, &excluded) != nil {
		return ErrTargetingUnreadable
	}
	for k, v := range excluded {
		if list := string(bytes.TrimSpace(v)); k != "location_types" && list != "[]" && list != "null" {
			return ErrTargetingOtherLocations
		}
	}
	if u.Countries != nil {
		putList(geo, "countries", u.Countries)
	}
	for _, l := range []struct {
		member string
		keys   []string
	}{{"regions", u.Regions}, {"cities", u.Cities}} {
		if l.keys != nil {
			if err := replaceRefs(geo, l.member, "key", l.keys); err != nil {
				return err
			}
		}
	}
	countries, regions, cities, err := geoLists(geo)
	if err != nil {
		return err
	}
	if len(countries)+len(regions)+len(cities) == 0 {
		return targetingInvalid("the ad set would target no location; keep at least one country, region or city")
	}
	next["geo_locations"] = mustJSON(geo)
	return nil
}

// planAdvantage sets targeting_automation.advantage_audience when u names it, or when the result
// restricts who is reached and says nothing about it: Meta refuses that combination, and the create
// answers it with an explicit 0. Other targeting_automation keys are kept.
func planAdvantage(next map[string]json.RawMessage, u TargetingUpdate) error {
	automation := map[string]json.RawMessage{}
	if raw, ok := next["targeting_automation"]; ok && (json.Unmarshal(raw, &automation) != nil || automation == nil) {
		return ErrTargetingUnreadable
	}
	flag := 0
	switch _, said := automation["advantage_audience"]; {
	case u.AdvantageAudience != nil:
		if *u.AdvantageAudience {
			// Turning it on makes the included audiences a suggestion. Those are gated on
			// global_marketing_ops, which the service checks only when the request names them.
			if _, held := next["custom_audiences"]; held && u.CustomAudiences == nil && string(automation["advantage_audience"]) != "1" {
				return targetingInvalid("the ad set targets custom audiences, and advantageAudience true would let Meta reach beyond them; send customAudiences in the same request to turn it on")
			}
			flag = 1
		}
	case said:
		return nil
	default:
		restricts, err := restrictsAudience(next)
		if err != nil || !restricts {
			return err
		}
	}
	automation["advantage_audience"] = mustJSON(flag)
	next["targeting_automation"] = mustJSON(automation)
	return nil
}

// restrictsAudience is AudienceTargeting.inclusion over a targeting as Meta holds it.
func restrictsAudience(m map[string]json.RawMessage) (bool, error) {
	ageMin, ageMax, err := ages(m)
	if err != nil {
		return false, err
	}
	var genders []int
	if raw, ok := m["genders"]; ok && json.Unmarshal(raw, &genders) != nil {
		return false, ErrTargetingUnreadable
	}
	return ageMin != MinTargetAge || ageMax != MaxTargetAge || len(genders) == 1 ||
		len(m["custom_audiences"]) > 0 || len(m["flexible_spec"]) > 0, nil
}

// checkPlannedAudience applies the rules that span members to the whole result.
func checkPlannedAudience(m map[string]json.RawMessage) error {
	ageMin, ageMax, err := ages(m)
	if err != nil {
		return err
	}
	if ageMin > ageMax {
		return targetingInvalid("ageMin %d is above ageMax %d", ageMin, ageMax)
	}
	var automation struct {
		AdvantageAudience int `json:"advantage_audience"`
	}
	if raw, ok := m["targeting_automation"]; ok && json.Unmarshal(raw, &automation) != nil {
		return ErrTargetingUnreadable
	}
	if automation.AdvantageAudience == 1 && (ageMin > maxAdvantageAgeMin || ageMax < MaxTargetAge) {
		return targetingInvalid("with advantageAudience on, Meta accepts an ageMin of at most %d and fixes ageMax at %d (they would be %d and %d); change the ages or set advantageAudience false",
			maxAdvantageAgeMin, MaxTargetAge, ageMin, ageMax)
	}
	included, err := refKeys(m, "custom_audiences", "id")
	if err != nil {
		return err
	}
	excluded, err := refKeys(m, "excluded_custom_audiences", "id")
	if err != nil {
		return err
	}
	in := make(map[string]bool, len(included))
	for _, id := range included {
		in[id] = true
	}
	for _, id := range excluded {
		if in[id] {
			return targetingInvalid("custom audience %s would be in both customAudiences and excludedCustomAudiences", domain.CallerValue(id))
		}
	}
	return nil
}

// ages reads the targeting's age range, Meta's defaults when a bound is not reported.
func ages(m map[string]json.RawMessage) (lo, hi int, err error) {
	lo, hi = MinTargetAge, MaxTargetAge
	for _, b := range []struct {
		member string
		dst    *int
	}{{"age_min", &lo}, {"age_max", &hi}} {
		if raw, ok := m[b.member]; ok && json.Unmarshal(raw, b.dst) != nil {
			return 0, 0, ErrTargetingUnreadable
		}
	}
	return lo, hi, nil
}

// Differs reports whether t is not the targeting other was, by PlanTargetingUpdate's comparison.
func (t *AdSetTargeting) Differs(other *AdSetTargeting) (bool, error) {
	return targetingDiffers(t.members, other.members)
}

// CheckPlannedTargeting runs the create's read-only lookups for what u names: the custom
// audiences belong to accountID, and Meta offers the interests, behaviors and work positions. When
// u names a location, the WHOLE resulting location list is checked: each region and city against
// the country rules and for overlaps, and the EU countries for the ad set's DSA disclosures, which
// this update cannot add. A broken rule is a domain.PreflightRefusal; any other error is a failed
// read. categories and categoryCountries are the campaign's special ad category (#1029, none when
// empty): a named audience must then be one Meta allows for it. On Graph v27.0 it also takes the Instagram
// Explore feed out of planned (dropExplore). Nothing is written.
func (c *Client) CheckPlannedTargeting(ctx context.Context, accountID string, cur *AdSetTargeting, planned *PlannedTargeting, u TargetingUpdate, categories, categoryCountries []string) error {
	if c.graphV27 {
		if err := planned.dropExplore(); err != nil {
			return err
		}
	}
	t := u.audience()
	if err := c.checkCustomAudiences(ctx, accountID, t, len(categories) > 0); err != nil {
		return err
	}
	if err := c.checkAudiencesForSpecialAdCategory(ctx, accountID, t, categories, categoryCountries); err != nil {
		return err
	}
	if err := c.checkInterests(ctx, t); err != nil {
		return err
	}
	if err := c.checkDetailedTargeting(ctx, accountID, t); err != nil {
		return err
	}
	if !u.namesGeo() {
		return nil
	}
	var geo map[string]json.RawMessage
	if err := json.Unmarshal(planned.members["geo_locations"], &geo); err != nil {
		return ErrTargetingUnreadable
	}
	countries, regions, cities, err := geoLists(geo)
	if err != nil {
		return err
	}
	if !cur.dsaDisclosed {
		for _, cc := range countries {
			if dsaTerritories[cc] {
				return targetingInvalid("country %s is an EU territory and this ad set has no DSA beneficiary and payor; add them in Meta Ads Manager first", cc)
			}
		}
	}
	_, err = c.checkGeoLocations(ctx, &AudienceTargeting{Regions: regions, Cities: cities}, countries, cur.dsaDisclosed)
	return err
}

// dropExplore takes the Instagram Explore feed out of the targeting to send. Meta removed the placement in
// Graph v26.0 and refuses a request naming it, but ad sets made before still report it (#1223). An ad set
// with no other Instagram position is refused: without a position, Meta would use all of them.
func (p *PlannedTargeting) dropExplore() error {
	raw, ok := p.members["instagram_positions"]
	if !ok {
		return nil
	}
	var held []string
	if json.Unmarshal(raw, &held) != nil {
		return ErrTargetingUnreadable
	}
	kept := slices.DeleteFunc(slices.Clone(held), func(s string) bool { return s == positionExplore })
	switch {
	case len(kept) == len(held):
		return nil
	case len(kept) == 0:
		return targetingInvalid("the ad set's only Instagram placement is the Explore feed, which Meta removed; choose another placement in Meta Ads Manager first")
	}
	p.members["instagram_positions"] = mustJSON(kept)
	return nil
}

// UpdateAdSetTargeting replaces an ad set's targeting with planned via POST /{ad_set_id}
// {"targeting": …}, targeting ONLY (#981). The caller has established that the ad set is this
// campaign's and may be changed. Sent once and judged as UpdateAdSetEndDate's write is: only a 2xx
// with success:true is applied, and a definite code 100 other than subcode 33 is also
// ErrTargetingRefused. Classify the error with ClassifyAdSetWrite.
func (c *Client) UpdateAdSetTargeting(ctx context.Context, adSetID string, planned *PlannedTargeting) error {
	adSetID, err := validAdSetID(adSetID)
	if err != nil {
		return err
	}
	err = c.postConfirmedOnce(ctx, "/"+adSetID, map[string]any{"targeting": planned.members})
	if err == nil {
		return nil
	}
	werr := fmt.Errorf("meta: update ad set %s targeting: %w", adSetID, err)
	if refusedParameter(err) {
		return fmt.Errorf("%w: %w", ErrTargetingRefused, werr)
	}
	return werr
}

// geoLists reads the countries, region keys and city keys of a geo_locations object.
func geoLists(geo map[string]json.RawMessage) (countries, regions, cities []string, err error) {
	if raw, ok := geo["countries"]; ok && json.Unmarshal(raw, &countries) != nil {
		return nil, nil, nil, ErrTargetingUnreadable
	}
	if regions, err = refKeys(geo, "regions", "key"); err != nil {
		return nil, nil, nil, err
	}
	if cities, err = refKeys(geo, "cities", "key"); err != nil {
		return nil, nil, nil, err
	}
	return countries, regions, cities, nil
}

// refList reads a list of `{"<idKey>": …, …}` objects as their ids and their verbatim objects.
func refList(m map[string]json.RawMessage, member, idKey string) (ids []string, objects []json.RawMessage, err error) {
	raw, ok := m[member]
	if !ok {
		return nil, nil, nil
	}
	if json.Unmarshal(raw, &objects) != nil {
		return nil, nil, ErrTargetingUnreadable
	}
	for _, o := range objects {
		var fields map[string]json.RawMessage
		var id graphID
		if json.Unmarshal(o, &fields) != nil || json.Unmarshal(fields[idKey], &id) != nil || !numericIDRE.MatchString(string(id)) {
			return nil, nil, ErrTargetingUnreadable
		}
		ids = append(ids, string(id))
	}
	return ids, objects, nil
}

func refKeys(m map[string]json.RawMessage, member, idKey string) ([]string, error) {
	ids, _, err := refList(m, member, idKey)
	return ids, err
}

// replaceRefs sets member to the objects named by ids, reusing the object Meta reported for an id
// already there (a city keeps its radius), and removes the member when ids is empty.
func replaceRefs(m map[string]json.RawMessage, member, idKey string, ids []string) error {
	have, objects, err := refList(m, member, idKey)
	if err != nil {
		return err
	}
	held := make(map[string]json.RawMessage, len(have))
	for i, id := range have {
		held[id] = objects[i]
	}
	list := make([]json.RawMessage, len(ids))
	for i, id := range ids {
		if o, ok := held[id]; ok {
			list[i] = o
			continue
		}
		list[i] = mustJSON(map[string]string{idKey: id})
	}
	putList(m, member, list)
	return nil
}

// putList sets a list member, removing it when empty: Meta reads an absent member as unrestricted.
func putList[T any](m map[string]json.RawMessage, member string, list []T) {
	if len(list) == 0 {
		delete(m, member)
		return
	}
	m[member] = mustJSON(list)
}

// mustJSON encodes a value built here from ints, strings and already decoded raw JSON, which
// cannot fail to encode.
func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("meta targeting: encode %T: %v", v, err))
	}
	return b
}

// setLists are the list members whose order means nothing to Meta.
var setLists = map[string]bool{"genders": true, "locales": true, "custom_audiences": true, "excluded_custom_audiences": true,
	"interests": true, "behaviors": true, "work_positions": true, "countries": true, "regions": true, "cities": true}

// targetingDiffers reports whether two targetings differ, ignoring key order, the order of setLists,
// and a default the current targeting leaves out (ages 18 and 65).
func targetingDiffers(cur, next map[string]json.RawMessage) (bool, error) {
	a, err := comparableTargeting(cur)
	if err != nil {
		return false, err
	}
	b, err := comparableTargeting(next)
	if err != nil {
		return false, err
	}
	return !reflect.DeepEqual(a, b), nil
}

func comparableTargeting(m map[string]json.RawMessage) (map[string]any, error) {
	out := map[string]any{}
	for k, raw := range m {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			return nil, ErrTargetingUnreadable
		}
		out[k] = sortSets(k, v)
	}
	lo, hi, err := ages(m)
	if err != nil {
		return nil, err
	}
	out["age_min"], out["age_max"] = lo, hi
	return out, nil
}

// sortSets orders every setLists member of v, at any depth, by its encoded entries.
func sortSets(member string, v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, e := range t {
			t[k] = sortSets(k, e)
		}
	case []any:
		for i, e := range t {
			t[i] = sortSets("", e)
		}
		if setLists[member] {
			sort.Slice(t, func(i, j int) bool { return string(mustJSON(t[i])) < string(mustJSON(t[j])) })
		}
	}
	return v
}
