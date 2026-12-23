// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedIn extra targeting facets at create time (#975): ageRanges, genders and
// yearsOfExperienceRanges in linkedInConfig.targeting. The value rules live once, in
// linkedin.ValidateTargeting; this file adds the deployment gate. linkedinTargeting runs it, so
// PreflightCreate (synchronous 400) and Dispatch (not-created refusal) both refuse before any
// upstream call.

// linkedinExtraTargetingFacetsEnabled reports whether this deployment opted in. Read per call,
// like linkedinCreativeRotationEnabled, so it flips without a rebuild.
func linkedinExtraTargetingFacetsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsExtraTargetingFacetsEnabled) == "true"
}

// linkedinExtraTargetingFacetsGate refuses a targeting naming any create-only facet, under include
// or exclude, while the deployment gate is off. The refusal is a domain.ErrCreateConfigInvalid
// wrapped as a PreflightRefusal, like every other linkedInConfig.targeting refusal.
func linkedinExtraTargetingFacetsGate(t *linkedin.Targeting) error {
	used := linkedin.ExtraTargetingFacetsUsed(t)
	if len(used) == 0 || linkedinExtraTargetingFacetsEnabled() {
		return nil
	}
	env := constants.EnvLinkedInAdsExtraTargetingFacetsEnabled
	return domain.WrapPreflightRefusal(fmt.Errorf(
		"%w: linkedInConfig.targeting facet %s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
		domain.ErrCreateConfigInvalid, strings.Join(used, ", "), env, env))
}

// linkedinSearchTargetingFacetsEnabled reports whether this deployment opted in to the search-based
// targeting facets (#1015): schools, degrees, fieldsOfStudy, titlesPast, employersPast and
// followedCompanies. Read per call, so it flips without a rebuild.
func linkedinSearchTargetingFacetsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsSearchTargetingFacetsEnabled) == "true"
}

// linkedinSearchTargetingFacetsRefusal names the search-based facets (#1015) t uses while the
// deployment gate is off, as the sentence a create or an update refuses with; "" when t names none
// or the gate is on. where is the field the facets sit in.
func linkedinSearchTargetingFacetsRefusal(t *linkedin.Targeting, where string) string {
	used := linkedin.SearchTargetingFacetsUsed(t)
	if len(used) == 0 || linkedinSearchTargetingFacetsEnabled() {
		return ""
	}
	env := constants.EnvLinkedInAdsSearchTargetingFacetsEnabled
	return fmt.Sprintf("%s facet %s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
		where, strings.Join(used, ", "), env, env)
}

// linkedinSearchTargetingFacetsGate is linkedinExtraTargetingFacetsGate for the search-based
// facets (#1015) at create.
func linkedinSearchTargetingFacetsGate(t *linkedin.Targeting) error {
	if msg := linkedinSearchTargetingFacetsRefusal(t, "linkedInConfig.targeting"); msg != "" {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: %s", domain.ErrCreateConfigInvalid, msg))
	}
	return nil
}

// linkedinListTargetingFacetsEnabled reports whether this deployment opted in to the list-based
// targeting facets (#1047): memberBehaviors, buyerGroups, companyCategory and growthRate. Read per
// call, so it flips without a rebuild.
func linkedinListTargetingFacetsEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsListTargetingFacetsEnabled) == "true"
}

// linkedinListTargetingFacetsRefusal is linkedinSearchTargetingFacetsRefusal for the list-based
// facets (#1047).
func linkedinListTargetingFacetsRefusal(t *linkedin.Targeting, where string) string {
	used := linkedin.ListTargetingFacetsUsed(t)
	if len(used) == 0 || linkedinListTargetingFacetsEnabled() {
		return ""
	}
	env := constants.EnvLinkedInAdsListTargetingFacetsEnabled
	return fmt.Sprintf("%s facet %s disabled on this deployment (%s is not \"true\"); omit it, or ask an operator to set %s to \"true\"",
		where, strings.Join(used, ", "), env, env)
}

// linkedinListTargetingFacetsGate is linkedinSearchTargetingFacetsGate for the list-based facets
// (#1047) at create.
func linkedinListTargetingFacetsGate(t *linkedin.Targeting) error {
	if msg := linkedinListTargetingFacetsRefusal(t, "linkedInConfig.targeting"); msg != "" {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: %s", domain.ErrCreateConfigInvalid, msg))
	}
	return nil
}
