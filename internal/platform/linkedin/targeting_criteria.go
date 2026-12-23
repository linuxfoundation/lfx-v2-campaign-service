// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Per-campaign targeting (#552). Targeting is the caller's own targetingCriteria, in LinkedIn's
// shape: every Include entry is one clause of include.and whose facets are ORed, and Exclude is
// exclude.or. The facet keys and the value URN shapes are LinkedIn's (Targeting Criteria Facet
// URNs, li-lms-2026-10:
// https://learn.microsoft.com/en-us/linkedin/shared/references/v2/ads/targeting-criteria-facet-urns).
//
// When a CampaignInput carries Targeting it REPLACES the profile clause (TargetingProfile and the
// runtime config's TargetingProfiles are not read) and the hard-coded jobFunctions and
// seniorityExclusions. The runtime config's EmployerExclusions are still merged into
// exclude.employers, so the staff exclusions keep applying. The dispatcher builds that runtime
// list from the request's own linkedInConfig.employerExclusions (which the self-serve BFF fills
// from its ConfigMap) and nothing else, so its synchronous pre-flight and CreateCampaign validate
// the same list. Without Targeting, nothing changes.

// Targeting is linkedInConfig.targeting.
type Targeting struct {
	Include []map[string][]string `json:"include"`
	Exclude map[string][]string   `json:"exclude,omitempty"`
}

// ErrTargetingInvalid marks a Targeting refused by ValidateTargeting. Every refusal is
// service-authored apart from the quoted caller value, which goes through domain.CallerValue.
var ErrTargetingInvalid = errors.New("linkedin-ads: invalid targeting")

const (
	// MaxTargetingClauses bounds targeting.include. A local bound, not a documented LinkedIn
	// limit: ten facet clauses is already far narrower than any audience LinkedIn will serve.
	MaxTargetingClauses = 10
	// maxFacetValues is LinkedIn's per-facet cap ("The number of entities per facet is capped to
	// 100 for nearly all facets"); maxEmployerFacetValues is the documented exception for
	// employers.
	maxFacetValues         = 100
	maxEmployerFacetValues = 200
)

// Segment facets name an ad segment (a matched or retargeting audience) on the ad account.
const (
	FacetAudienceMatchingSegments = "audienceMatchingSegments"
	FacetDynamicSegments          = "dynamicSegments"
)

var (
	numericIDTail = `[1-9][0-9]{0,18}`
	// staffCountRanges are an enumerated set: LinkedIn's nine company-size buckets.
	staffCountRangeValues = []string{
		"urn:li:staffCountRange:(1,1)",
		"urn:li:staffCountRange:(2,10)",
		"urn:li:staffCountRange:(11,50)",
		"urn:li:staffCountRange:(51,200)",
		"urn:li:staffCountRange:(201,500)",
		"urn:li:staffCountRange:(501,1000)",
		"urn:li:staffCountRange:(1001,5000)",
		"urn:li:staffCountRange:(5001,10000)",
		"urn:li:staffCountRange:(10001,2147483647)",
	}
)

// Demographic and experience facets (#975), LinkedIn's "Targeting Criteria Facet URNs"
// (li-lms-2026-10). Each is a small fixed value set served only by LinkedIn's adTargetingFacet
// finder, so the values are checked against these lists.
const (
	FacetAgeRanges               = "ageRanges"
	FacetGenders                 = "genders"
	FacetYearsOfExperienceRanges = "yearsOfExperienceRanges"
	// maxYearsOfExperienceValues is LinkedIn's rule for yearsOfExperienceRanges: "Accepts up to 2
	// URNs to set a lower and upper limit. If you provide only 1 URN, it is considered the lower
	// limit and the targeting will have no upper limit."
	maxYearsOfExperienceValues = 2
)

var (
	// ageRangeValues are LinkedIn's four age buckets; 2147483647 means no upper limit.
	ageRangeValues = []string{
		"urn:li:ageRange:(18,24)",
		"urn:li:ageRange:(25,34)",
		"urn:li:ageRange:(35,54)",
		"urn:li:ageRange:(55,2147483647)",
	}
	genderValues = []string{"urn:li:gender:FEMALE", "urn:li:gender:MALE"}
	// yearsOfExperienceValues are urn:li:yearsOfExperience:1 to :12, LinkedIn's documented range
	// ("Range: 1 to 12+ yrs.").
	yearsOfExperienceValues = func() []string {
		out := make([]string, 0, 12)
		for n := 1; n <= 12; n++ {
			out = append(out, "urn:li:yearsOfExperience:"+strconv.Itoa(n))
		}
		return out
	}()
)

// targetingFacet describes one accepted facet key.
type targetingFacet struct {
	// pattern is the full value shape.
	pattern *regexp.Regexp
	// enum, when set, is the closed value set instead of pattern.
	enum []string
	// includeOnly facets cannot appear in exclude (LinkedIn's "Special Note").
	includeOnly bool
	// max is the per-facet value cap.
	max int
	// shape is the value shape named in a refusal.
	shape string
	// createOnly facets (#975) are accepted by ValidateTargeting, a create's rule, and refused by
	// PrepareTargetingUpdate as unknown, exactly as before they existed: the targeting update
	// lever is not extended to them.
	createOnly bool
	// searchGated facets (#1015) are accepted only where the caller's deployment gate
	// (LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED) is on; with it off they are unknown, and the
	// dispatcher refuses them by name before any request.
	searchGated bool
	// listGated facets (#1047) are accepted only where the caller's deployment gate
	// (LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED) is on, exactly like searchGated ones; LinkedIn
	// recommends its adTargetingFacet list finder for them, which ListTargetingEntities runs.
	listGated bool
}

var targetingFacets = map[string]targetingFacet{
	"skills":           {pattern: regexp.MustCompile(`^urn:li:skill:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:skill:<id>"},
	"groups":           {pattern: regexp.MustCompile(`^urn:li:group:` + numericIDTail + `$`), includeOnly: true, max: maxFacetValues, shape: "urn:li:group:<id>"},
	"industries":       {pattern: regexp.MustCompile(`^urn:li:industry:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:industry:<id>"},
	"titles":           {pattern: regexp.MustCompile(`^urn:li:title:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:title:<id>"},
	"seniorities":      {pattern: regexp.MustCompile(`^urn:li:seniority:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:seniority:<id>"},
	"jobFunctions":     {pattern: regexp.MustCompile(`^urn:li:function:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:function:<id>"},
	"employers":        {pattern: regexp.MustCompile(`^urn:li:(organization|company):` + numericIDTail + `$`), max: maxEmployerFacetValues, shape: "urn:li:organization:<id> or urn:li:company:<id>"},
	"staffCountRanges": {enum: staffCountRangeValues, max: maxFacetValues, shape: "one of LinkedIn's staffCountRange values, e.g. urn:li:staffCountRange:(201,500)"},
	"interfaceLocales": {pattern: regexp.MustCompile(`^urn:li:locale:[a-z]{2}_[A-Z]{2}$`), includeOnly: true, max: maxFacetValues, shape: "urn:li:locale:<ll>_<CC>"},
	// Member interests (#585). Not on LinkedIn's include-only list, so it may be excluded too.
	"interests":                   {pattern: regexp.MustCompile(`^urn:li:interest:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:interest:<id>"},
	FacetAudienceMatchingSegments: {pattern: regexp.MustCompile(`^urn:li:adSegment:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:adSegment:<id>"},
	FacetDynamicSegments:          {pattern: regexp.MustCompile(`^urn:li:adSegment:` + numericIDTail + `$`), max: maxFacetValues, shape: "urn:li:adSegment:<id>"},
	// #975. ageRanges and genders are on LinkedIn's include-only list; yearsOfExperienceRanges is
	// not, so it may be excluded too.
	FacetAgeRanges:               {enum: ageRangeValues, includeOnly: true, createOnly: true, max: len(ageRangeValues), shape: "one of LinkedIn's ageRange values, e.g. urn:li:ageRange:(25,34)"},
	FacetGenders:                 {enum: genderValues, includeOnly: true, createOnly: true, max: len(genderValues), shape: "urn:li:gender:FEMALE or urn:li:gender:MALE"},
	FacetYearsOfExperienceRanges: {enum: yearsOfExperienceValues, createOnly: true, max: maxYearsOfExperienceValues, shape: "urn:li:yearsOfExperience:<1 to 12>"},
	// Education, work history and followed companies (#1015, LC9): LinkedIn's typeahead serves
	// each ("Discovering Targeting Entities", li-lms-2026-11), and none is on the include-only list.
	// Schools and followed companies are organizations in "Targeting Criteria Facet URNs".
	FacetSchools:           {pattern: organizationURNRE, searchGated: true, max: maxFacetValues, shape: "urn:li:organization:<id>"},
	FacetDegrees:           {pattern: regexp.MustCompile(`^urn:li:degree:` + numericIDTail + `$`), searchGated: true, max: maxFacetValues, shape: "urn:li:degree:<id>"},
	FacetFieldsOfStudy:     {pattern: regexp.MustCompile(`^urn:li:fieldOfStudy:` + numericIDTail + `$`), searchGated: true, max: maxFacetValues, shape: "urn:li:fieldOfStudy:<id>"},
	FacetTitlesPast:        {pattern: regexp.MustCompile(`^urn:li:title:` + numericIDTail + `$`), searchGated: true, max: maxFacetValues, shape: "urn:li:title:<id>"},
	FacetEmployersPast:     {pattern: organizationURNRE, searchGated: true, max: maxFacetValues, shape: "urn:li:organization:<id>"},
	FacetFollowedCompanies: {pattern: organizationURNRE, searchGated: true, max: maxFacetValues, shape: "urn:li:organization:<id>"},
	// Member behaviors, buyer groups, company category and company growth rate (#1047, LC9 part
	// 2): value shapes from "Targeting Criteria Facet URNs" (li-lms-2026-11); none is on the
	// include-only list. buyerGroups needs version 202603 or later (this service sends 202611).
	FacetMemberBehaviors: {pattern: regexp.MustCompile(`^urn:li:memberBehavior:` + numericIDTail + `$`), listGated: true, max: maxFacetValues, shape: "urn:li:memberBehavior:<id>"},
	FacetBuyerGroups:     {pattern: regexp.MustCompile(`^urn:li:standardizedProductCategory:` + numericIDTail + `$`), listGated: true, max: maxFacetValues, shape: "urn:li:standardizedProductCategory:<id>"},
	FacetCompanyCategory: {pattern: regexp.MustCompile(`^urn:li:organizationRankingList:` + numericIDTail + `$`), listGated: true, max: maxFacetValues, shape: "urn:li:organizationRankingList:<id>"},
	FacetGrowthRate:      {enum: growthRateValues, listGated: true, max: len(growthRateValues), shape: "one of LinkedIn's growthRate values, e.g. urn:li:growthRate:(3,10)"},
}

// The list-based facets (#1047), gated by LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED.
const (
	FacetMemberBehaviors = "memberBehaviors"
	FacetBuyerGroups     = "buyerGroups"
	FacetCompanyCategory = "companyCategory"
	FacetGrowthRate      = "growthRate"
)

// growthRateValues are LinkedIn's company growth rate ranges, in percent ("Targeting Criteria
// Facet URNs"); 2147483647 is its "no limit".
var growthRateValues = []string{
	"urn:li:growthRate:(-2147483647,0)",
	"urn:li:growthRate:(0,3)",
	"urn:li:growthRate:(3,10)",
	"urn:li:growthRate:(10,20)",
	"urn:li:growthRate:(20,2147483647)",
}

// ListTargetingFacetKeys lists, sorted, the facets (#1047) that
// LINKEDIN_ADS_LIST_TARGETING_FACETS_ENABLED gates.
func ListTargetingFacetKeys() []string {
	keys := make([]string, 0, 4)
	for k, f := range targetingFacets {
		if f.listGated {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// ListTargetingFacetsUsed returns, sorted and once each, the list-gated facets (#1047) t names
// under include or exclude; nil when t is nil or names none.
func ListTargetingFacetsUsed(t *Targeting) []string {
	return facetsUsed(t, func(f targetingFacet) bool { return f.listGated })
}

// The search-based facets (#1015), gated by LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED.
const (
	FacetSchools           = "schools"
	FacetDegrees           = "degrees"
	FacetFieldsOfStudy     = "fieldsOfStudy"
	FacetTitlesPast        = "titlesPast"
	FacetEmployersPast     = "employersPast"
	FacetFollowedCompanies = "followedCompanies"
)

// organizationURNRE is an organization URN, the value of schools, employersPast and
// followedCompanies (#1015).
var organizationURNRE = regexp.MustCompile(`^urn:li:organization:` + numericIDTail + `$`)

// SearchTargetingFacetKeys lists, sorted, the facets (#1015) that
// LINKEDIN_ADS_SEARCH_TARGETING_FACETS_ENABLED gates.
func SearchTargetingFacetKeys() []string {
	keys := make([]string, 0, 6)
	for k, f := range targetingFacets {
		if f.searchGated {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// SearchTargetingFacetsUsed returns, sorted and once each, the gated facets (#1015) t names under
// include or exclude; nil when t is nil or names none.
func SearchTargetingFacetsUsed(t *Targeting) []string {
	return facetsUsed(t, func(f targetingFacet) bool { return f.searchGated })
}

// ExtraTargetingFacetKeys lists, sorted, the create-only facets (#975) that
// LINKEDIN_ADS_EXTRA_TARGETING_FACETS_ENABLED gates.
func ExtraTargetingFacetKeys() []string {
	keys := make([]string, 0, 3)
	for k, f := range targetingFacets {
		if f.createOnly {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// ExtraTargetingFacetsUsed returns, sorted and once each, the create-only facets (#975) t names
// under include or exclude; nil when t is nil or names none. Facet keys are matched exactly, as
// ValidateTargeting matches them.
func ExtraTargetingFacetsUsed(t *Targeting) []string {
	return facetsUsed(t, func(f targetingFacet) bool { return f.createOnly })
}

// facetsUsed returns, sorted and once each, the facets t names under include or exclude whose
// definition matches; nil when t is nil or names none. Keys are matched exactly, as
// ValidateTargeting matches them.
func facetsUsed(t *Targeting, match func(targetingFacet) bool) []string {
	if t == nil {
		return nil
	}
	used := map[string]struct{}{}
	note := func(k string) {
		if f, ok := targetingFacets[k]; ok && match(f) {
			used[k] = struct{}{}
		}
	}
	for _, clause := range t.Include {
		for k := range clause {
			note(k)
		}
	}
	for k := range t.Exclude {
		note(k)
	}
	if len(used) == 0 {
		return nil
	}
	out := make([]string, 0, len(used))
	for k := range used {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// facetScope is which gated facets a validation accepts: the createOnly ones (#975) on a create,
// the searchGated ones (#1015) and the listGated ones (#1047) where their deployment gate is on.
// Every other facet is always accepted.
type facetScope struct {
	create, search, list bool
}

// allFacets accepts every facet: ValidateTargeting's, and the docs' list.
var allFacets = facetScope{create: true, search: true, list: true}

// accepts reports whether f is a known facet in this scope.
func (s facetScope) accepts(f targetingFacet) bool {
	return (s.create || !f.createOnly) && (s.search || !f.searchGated) && (s.list || !f.listGated)
}

// TargetingFacetKeys lists the accepted facet keys, sorted, for messages and docs: a create's,
// so the create-only facets (#975), the search-gated ones (#1015) and the list-gated ones (#1047)
// included.
func TargetingFacetKeys() []string {
	return facetKeys(allFacets)
}

// facetKeys lists the facet keys scope accepts, sorted.
func facetKeys(scope facetScope) []string {
	keys := make([]string, 0, len(targetingFacets))
	for k, f := range targetingFacets {
		if scope.accepts(f) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// excludableFacetKeys lists, sorted, the facet keys accepted under exclude: every facet scope
// accepts but the includeOnly ones, the same rule cleanFacet applies (#557 review 2).
func excludableFacetKeys(scope facetScope) []string {
	keys := make([]string, 0, len(targetingFacets))
	for _, k := range facetKeys(scope) {
		if !targetingFacets[k].includeOnly {
			keys = append(keys, k)
		}
	}
	return keys
}

func targetingInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTargetingInvalid, fmt.Sprintf(format, args...))
}

// quoteValue renders a caller value for a refusal through domain.CallerValue, which every
// caller value in a PreflightRefusal must pass through.
func quoteValue(v string) string { return domain.CallerValue(v) }

// cleanFacet validates and de-duplicates one facet list. where names the list in a refusal.
// A facet scope does not accept (a createOnly one off a create, #975; a searchGated one with the
// gate off, #1015) is unknown, as before it existed.
func cleanFacet(key string, values []string, where string, exclude bool, scope facetScope) ([]string, error) {
	f, ok := targetingFacets[key]
	if ok && !scope.accepts(f) {
		ok = false
	}
	if !ok && (key == FacetLocations || key == FacetProfileLocations) {
		// Locations come from geoTargets, sent under the one facet locationFacet names (#837), so
		// a clause naming either facet would send locations twice, or under both facets.
		return nil, targetingInvalid("%s: %s is not a targeting facet here; locations come from geoTargets, and locationFacet chooses %s or %s", where, key, FacetLocations, FacetProfileLocations)
	}
	if !ok {
		accepted := facetKeys(scope)
		if exclude {
			accepted = excludableFacetKeys(scope)
		}
		return nil, targetingInvalid("%s: unknown facet %s; accepted: %s", where, quoteValue(key), strings.Join(accepted, ", "))
	}
	if exclude && f.includeOnly {
		return nil, targetingInvalid("%s: LinkedIn accepts %s only under include", where, key)
	}
	if len(values) == 0 {
		return nil, targetingInvalid("%s.%s is empty; omit the facet instead", where, key)
	}
	// A set, and a stop at the first value past the cap, keep this linear in the input however
	// long the caller's list is: it runs in the synchronous pre-flight.
	//
	// Employers are de-duplicated by employerKey, keeping the first URN: urn:li:company:<n> and
	// urn:li:organization:<n> are one employer to mergeEmployersCapped and to the wire, so the cap
	// counts identities, not spellings (#557 review).
	out := make([]string, 0, min(len(values), f.max+1))
	seen := make(map[string]struct{}, min(len(values), f.max+1))
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			return nil, targetingInvalid("%s.%s holds a blank value", where, key)
		}
		if v != strings.TrimSpace(v) {
			return nil, targetingInvalid("%s.%s value %s has surrounding whitespace", where, key, quoteValue(v))
		}
		if f.enum != nil {
			if !slices.Contains(f.enum, v) {
				return nil, targetingInvalid("%s.%s value %s is not %s", where, key, quoteValue(v), f.shape)
			}
		} else if !f.pattern.MatchString(v) {
			return nil, targetingInvalid("%s.%s value %s is not %s", where, key, quoteValue(v), f.shape)
		}
		k := v
		if key == "employers" {
			k = employerKey(v)
		}
		if _, dup := seen[k]; dup {
			if key == FacetYearsOfExperienceRanges {
				// A repeated endpoint would collapse a bounded range into an open one (3 to 3 into 3+).
				return nil, targetingInvalid("%s.%s repeats %s; send one value for a lower limit only, or two different values for a range", where, key, quoteValue(v))
			}
			continue
		}
		seen[k] = struct{}{}
		out = append(out, v)
		if len(out) > f.max {
			return nil, targetingInvalid("%s.%s holds more than %d distinct values; LinkedIn allows at most %d", where, key, f.max, f.max)
		}
	}
	if key == FacetYearsOfExperienceRanges {
		// The pair is a lower and an upper limit; send it lowest first whatever order the caller used.
		slices.SortFunc(out, func(a, b string) int { return yearsOfExperienceRank(a) - yearsOfExperienceRank(b) })
	}
	return out, nil
}

// yearsOfExperienceRank is the number in a validated urn:li:yearsOfExperience:<n> value.
func yearsOfExperienceRank(v string) int {
	n, _ := strconv.Atoi(strings.TrimPrefix(v, "urn:li:yearsOfExperience:"))
	return n
}

// ValidateJobFunctions checks linkedInConfig.jobFunctions (#585), the job functions that replace
// the default three in the profile's jobFunctions clause, under the same rules as the
// targeting facet: urn:li:function:<id> values, at most 100, duplicates dropped. Nil means the
// default and is returned as nil; an explicit empty list is refused, since it would otherwise
// read as the default. It makes no request, so the dispatcher's pre-flight and CreateCampaign
// share it.
func ValidateJobFunctions(fns []string) ([]string, error) {
	if fns == nil {
		return nil, nil
	}
	return cleanFacet("jobFunctions", fns, "linkedInConfig", false, facetScope{})
}

// ValidateTargeting checks t and returns its normalised copy (duplicates within a list
// dropped). It makes no request, so the dispatcher's pre-flight and CreateCampaign share it.
//
// employerExclusions is the config's employerExclusions list, which buildCustomTargetingCriteria
// merges into exclude.employers. It is checked HERE, merged, so nothing the build adds can break
// a rule after the campaign group exists: its values must be well formed, the merged employers
// list must fit LinkedIn's cap, and no included employer may be in it. Employers are compared by
// id, so urn:li:company:<n> and urn:li:organization:<n> are the same employer.
//
// Besides the per-value shapes it refuses the facet combinations LinkedIn documents as invalid:
// titles with seniorities or jobFunctions, and employers with industries or staffCountRanges,
// when both are INCLUDED — wherever they sit. The docs forbid only ANDing them (separate
// clauses); refusing them inside one ORed clause too is deliberately stricter until a live probe
// shows that form is accepted. It also refuses staffCountRanges both included and excluded
// ("targeted either inclusively or exclusively, but not both"), and any value both included
// and excluded under the same facet, where audienceMatchingSegments and dynamicSegments count as
// one facet: both take urn:li:adSegment:<id>, so one segment included under either and excluded
// under the other is refused too (segKey). Clauses and facets are walked in sorted key order, so
// the first refusal, and its message, is the same on every attempt.
func ValidateTargeting(t *Targeting, employerExclusions []string) (*Targeting, error) {
	return validateTargeting(t, employerExclusions, allFacets)
}

// ValidateCreateTargeting is ValidateTargeting with the create-only facets (#975) accepted only
// when extraFacets is set, the search-gated ones (#1015) only when searchFacets is, and the
// list-gated ones (#1047) only when listFacets is: the dispatcher passes its deployment gates, so
// while a gate is off an unknown-facet refusal does not offer facets the gate would then refuse.
func ValidateCreateTargeting(t *Targeting, employerExclusions []string, extraFacets, searchFacets, listFacets bool) (*Targeting, error) {
	return validateTargeting(t, employerExclusions, facetScope{create: extraFacets, search: searchFacets, list: listFacets})
}

// validateTargeting is ValidateTargeting over the facets scope accepts; an update's scope
// (scope.create false) refuses the createOnly facets (#975) as unknown.
func validateTargeting(t *Targeting, employerExclusions []string, scope facetScope) (*Targeting, error) {
	if t == nil {
		return nil, nil
	}
	if len(t.Include) == 0 {
		return nil, targetingInvalid("include needs at least one clause")
	}
	if len(t.Include) > MaxTargetingClauses {
		return nil, targetingInvalid("include holds %d clauses; at most %d", len(t.Include), MaxTargetingClauses)
	}
	out := &Targeting{Include: make([]map[string][]string, 0, len(t.Include))}
	included := map[string][]string{}
	for i, clause := range t.Include {
		where := "include[" + strconv.Itoa(i) + "]"
		if len(clause) == 0 {
			return nil, targetingInvalid("%s is empty; every clause needs at least one facet", where)
		}
		clean := make(map[string][]string, len(clause))
		for _, key := range sortedKeys(clause) {
			vs, err := cleanFacet(key, clause[key], where, false, scope)
			if err != nil {
				return nil, err
			}
			clean[key] = vs
			included[segKey(key)] = append(included[segKey(key)], vs...)
		}
		out.Include = append(out.Include, clean)
	}
	if len(t.Exclude) > 0 {
		out.Exclude = make(map[string][]string, len(t.Exclude))
		for _, key := range sortedKeys(t.Exclude) {
			vs, err := cleanFacet(key, t.Exclude[key], "exclude", true, scope)
			if err != nil {
				return nil, err
			}
			out.Exclude[key] = vs
		}
	}
	has := func(k string) bool { return len(included[k]) > 0 }
	// LinkedIn lists the same rules on titlesPast and employersPast (#1015) as on titles and
	// employers, so they are refused the same way.
	for _, k := range []string{"titles", FacetTitlesPast} {
		if has(k) && (has("seniorities") || has("jobFunctions")) {
			return nil, targetingInvalid("LinkedIn does not accept included %s together with included seniorities or jobFunctions", k)
		}
	}
	for _, k := range []string{"employers", FacetEmployersPast} {
		if has(k) && (has("industries") || has("staffCountRanges")) {
			return nil, targetingInvalid("LinkedIn does not accept included %s together with included industries or staffCountRanges", k)
		}
	}
	if has("staffCountRanges") && len(out.Exclude["staffCountRanges"]) > 0 {
		return nil, targetingInvalid("staffCountRanges can be included or excluded, not both")
	}
	for _, key := range sortedKeys(out.Exclude) {
		for _, v := range out.Exclude[key] {
			if facetContains(key, included[segKey(key)], v) {
				return nil, targetingInvalid("%s value %s is both included and excluded", key, quoteValue(v))
			}
		}
	}
	configured, err := targetingEmployerExclusions(employerExclusions)
	if err != nil {
		return nil, err
	}
	includedEmployers := make(map[string]struct{}, len(included["employers"]))
	for _, v := range included["employers"] {
		includedEmployers[employerKey(v)] = struct{}{}
	}
	for _, v := range configured {
		if _, ok := includedEmployers[employerKey(v)]; ok {
			return nil, targetingInvalid("employers value %s is included but is in employerExclusions", quoteValue(v))
		}
	}
	if _, over := mergeEmployersCapped(out.Exclude["employers"], configured, maxEmployerFacetValues); over {
		return nil, targetingInvalid("exclude.employers with employerExclusions holds more than %d employers; LinkedIn allows at most %d", maxEmployerFacetValues, maxEmployerFacetValues)
	}
	return out, nil
}

// targetingEmployerExclusions is the config's employerExclusions as the targeting path uses them:
// validFacets (non-blank, trimmed, company or organization namespace), then cleanFacet's
// employers rule, so a configured exclusion meets the same bar as exclude.employers. Without the
// second step urn:li:company:01111 passed (validFacets takes any digits) although exclude.employers
// refuses it, and it slipped past the include overlap check, which compares ids as strings, beside
// an included urn:li:organization:1111 (#557 review). cleanFacet also drops an alias of an employer
// already listed, keeping the first URN. ValidateTargeting and buildCustomTargetingCriteria both
// read the list through here, so what is checked is what is merged. The profile path keeps reading
// it through validFacets alone, unchanged.
func targetingEmployerExclusions(raw []string) ([]string, error) {
	configured, err := validFacets("employer-exclusions", raw)
	if err != nil {
		return nil, targetingInvalid("employerExclusions: %v", err)
	}
	if len(configured) == 0 {
		return nil, nil
	}
	return cleanFacet("employers", configured, "employerExclusions", true, facetScope{})
}

// adSegmentNamespace is the key under which ValidateTargeting collects the included values of
// both segment facets for the include/exclude overlap check.
const adSegmentNamespace = "adSegment"

// segKey is the overlap-check namespace of a facet key: audienceMatchingSegments and
// dynamicSegments share adSegmentNamespace, since both take urn:li:adSegment:<id> and one segment
// is one audience whichever facet names it; every other facet is its own namespace.
func segKey(key string) string {
	if key == FacetAudienceMatchingSegments || key == FacetDynamicSegments {
		return adSegmentNamespace
	}
	return key
}

// employerKey is the id an employer URN names; company and organization URNs of one id are the
// same employer.
func employerKey(v string) string { return trailingID(v) }

// facetContains reports whether list holds v, comparing employers by id.
func facetContains(key string, list []string, v string) bool {
	if key != "employers" {
		return slices.Contains(list, v)
	}
	for _, x := range list {
		if employerKey(x) == employerKey(v) {
			return true
		}
	}
	return false
}

// mergeEmployers appends extra to base, skipping an employer already present by id.
func mergeEmployers(base, extra []string) []string {
	out, _ := mergeEmployersCapped(base, extra, -1)
	return out
}

// mergeEmployersCapped is mergeEmployers with a set of ids, so it is linear, and an optional cap
// (negative for none): it stops and reports over as soon as the merged list passes it.
func mergeEmployersCapped(base, extra []string, limit int) (out []string, over bool) {
	seen := make(map[string]struct{}, len(base))
	add := func(v string) bool {
		k := employerKey(v)
		if _, dup := seen[k]; dup {
			return true
		}
		seen[k] = struct{}{}
		out = append(out, v)
		return limit < 0 || len(out) <= limit
	}
	for _, v := range base {
		if !add(v) {
			return nil, true
		}
	}
	for _, v := range extra {
		if !add(v) {
			return nil, true
		}
	}
	return out, false
}

func sortedKeys(m map[string][]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func facetURN(key string) string { return "urn:li:adTargetingFacet:" + key }

// Location facets (#837). Every create sends its geoTargets as one include.and clause under exactly
// one of them; LinkedIn's "Targeting Criteria Facet URNs"
// (https://learn.microsoft.com/en-us/linkedin/shared/references/v2/ads/targeting-criteria-facet-urns):
//
//   - locations: "Targeting by location implies that either a member's current IP location or
//     his/her profile location can be used for matching" — Campaign Manager's "Recent or
//     permanent location", and the default, what every create sent before #837.
//   - profileLocations: "The values are the same as 'locations' facet. Targeting by
//     profileLocation implies that only the member's profile location should be used for
//     matching" — Campaign Manager's "Permanent location".
//
// The values are the same, so the same geoTargets URN rules apply to both. FacetLocations is
// declared with the typeahead (targeting_entities.go), which serves both.
const FacetProfileLocations = "profileLocations"

// ErrLocationFacetInvalid marks a locationFacet that is neither location facet.
var ErrLocationFacetInvalid = errors.New("linkedin: location facet not acceptable")

// ValidateLocationFacet returns the location facet a create sends: FacetLocations for "" (the
// default) or FacetLocations, FacetProfileLocations as asked, and a refusal for anything else.
// One value, so a create never sends both.
func ValidateLocationFacet(facet string) (string, error) {
	switch facet {
	case "", FacetLocations:
		return FacetLocations, nil
	case FacetProfileLocations:
		return FacetProfileLocations, nil
	}
	return "", fmt.Errorf("%w: locationFacet must be %q (recent or permanent location, the default) or %q (permanent location only)", ErrLocationFacetInvalid, FacetLocations, FacetProfileLocations)
}

// locationClause is the include.and clause that carries the geo URNs under facet ("" is
// FacetLocations). The caller has validated facet.
func locationClause(geoURNs []string, facet string) map[string]any {
	if facet == "" {
		facet = FacetLocations
	}
	if geoURNs == nil {
		geoURNs = []string{}
	}
	return map[string]any{"or": map[string]any{facetURN(facet): geoURNs}}
}

// buildCustomTargetingCriteria renders a validated Targeting as the campaign's
// targetingCriteria: the geo clause first (under locationFacet, #837; "" is FacetLocations), then
// one include.and clause per Include entry, and exclude.or from Exclude plus the runtime config's
// employer exclusions. The caller has already run ValidateTargeting with the same employer
// exclusions, and ValidateLocationFacet on locationFacet.
func (c *Client) buildCustomTargetingCriteria(t *Targeting, geoURNs []string, locationFacet string) (map[string]any, error) {
	return customTargetingCriteria(t, geoURNs, c.cfg.EmployerExclusions, locationFacet)
}

// customTargetingCriteria is buildCustomTargetingCriteria with the employer exclusions passed in
// rather than read from the client's runtime config, so the targeting update (#666), whose cached
// client carries none, merges the row's own list through the same code.
func customTargetingCriteria(t *Targeting, geoURNs, rawEmployerExclusions []string, locationFacet string) (map[string]any, error) {
	employerExclusions, err := targetingEmployerExclusions(rawEmployerExclusions)
	if err != nil {
		return nil, err
	}
	and := []any{locationClause(geoURNs, locationFacet)}
	for _, clause := range t.Include {
		or := make(map[string]any, len(clause))
		for _, key := range sortedKeys(clause) {
			or[facetURN(key)] = clause[key]
		}
		and = append(and, map[string]any{"or": or})
	}
	excl := map[string][]string{}
	for k, v := range t.Exclude {
		excl[k] = append([]string(nil), v...)
	}
	if merged := mergeEmployers(excl["employers"], employerExclusions); len(merged) > 0 {
		excl["employers"] = merged
	}
	criteria := map[string]any{"include": map[string]any{"and": and}}
	if len(excl) > 0 {
		or := make(map[string]any, len(excl))
		for _, key := range sortedKeys(excl) {
			or[facetURN(key)] = excl[key]
		}
		criteria["exclude"] = map[string]any{"or": or}
	}
	return map[string]any{"targetingCriteria": criteria}, nil
}
