// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"encoding/json"
	"errors"
	"net/http"
	"regexp"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// LinkedIn refuses the groups facet beside an included European Economic Area location (#696).
//
// A campaign POST whose targeting includes any EEA geo AND the groups facet answers 400
// TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED ("Facet urn:li:adTargetingFacet:groups cannot be used
// when inclusively targeting European Economic Area geos: [...]"). Skills, job functions and the
// exclusions are accepted with the same geos (probe on 509430019, 30 Nov 2026). Every LFX
// targeting profile carries groups, and briefs routinely recommend Germany, so every such create
// failed after its campaign group existed.
//
// The refusal is handled by asking LinkedIn rather than by a list of EEA geo ids kept here: the
// included locations can be any geo the location search returns (a region or a city as well as
// a country), and only LinkedIn knows which of those lie in the EEA. A definite 400 creates
// nothing, so the profile create resends the same POST once without groups
// (createSponsoredCampaign), provided the profile has skills to keep. A groups-only profile is
// not resent: it would go out with no interest facet at all. Caller-supplied custom targeting
// (#552) is not changed either: the caller chose those groups. Both refusals stay definite
// failures, now with LinkedIn's code logged (UpstreamErrorCode).
const eeaGroupsRefusedCode = "TARGETING_EEA_GEO_FOR_FACET_NOT_ALLOWED"

// upstreamErrorCodeRE is the only shape of LinkedIn error code this service repeats: an
// enum-style upper-case token. Anything else in the field is upstream text and is dropped.
var upstreamErrorCodeRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]{2,79}$`)

// UpstreamErrorCode returns the top-level `code` of LinkedIn's error envelope on a definite 4xx
// in err's chain, or "" when there is none. It returns the code ONLY — never the message, which
// can echo request input — and only when the code is enum-shaped (upstreamErrorCodeRE) and the
// full body passes identityjson, so a duplicated key cannot pick between two codes. Dispatch
// logs it beside the status, so a refused create names LinkedIn's reason (#696).
func UpstreamErrorCode(err error) string {
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode < 400 || ae.StatusCode > 499 {
		return ""
	}
	if len(ae.raw) == 0 || identityjson.Check(ae.raw) != nil {
		return ""
	}
	var env errorEnvelope
	if json.Unmarshal(ae.raw, &env) != nil || env.Code == nil {
		return ""
	}
	if env.Status != nil && *env.Status != ae.StatusCode {
		return ""
	}
	if !upstreamErrorCodeRE.MatchString(*env.Code) {
		return ""
	}
	return *env.Code
}

// eeaGroupsRefused reports whether err is LinkedIn's definite 400 refusing the groups facet
// beside an EEA location on a mutating request.
func eeaGroupsRefused(err error) bool {
	var ae *apiError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest || !isMutatingMethod(ae.Method) {
		return false
	}
	return UpstreamErrorCode(err) == eeaGroupsRefusedCode
}

// sendsGroups reports whether a built targeting block includes a non-empty groups facet: only
// then can dropping groups change what LinkedIn is asked, so only then is a refused POST resent.
func sendsGroups(targeting map[string]any) bool {
	return includesFacet(targeting, "urn:li:adTargetingFacet:groups")
}

// sendsSkills reports whether a built targeting block includes a non-empty skills facet. The
// resend without groups is sent only when it does, so the campaign keeps an interest facet.
func sendsSkills(targeting map[string]any) bool {
	return includesFacet(targeting, "urn:li:adTargetingFacet:skills")
}

// includesFacet reports whether the include clause of a profile targeting block (as
// buildProfileTargeting builds it) carries a non-empty value list for facet.
func includesFacet(targeting map[string]any, facet string) bool {
	criteria, _ := targeting["targetingCriteria"].(map[string]any)
	include, _ := criteria["include"].(map[string]any)
	and, _ := include["and"].([]any)
	for _, clause := range and {
		m, _ := clause.(map[string]any)
		or, _ := m["or"].(map[string]any)
		if values, ok := or[facet].([]string); ok && len(values) > 0 {
			return true
		}
	}
	return false
}
