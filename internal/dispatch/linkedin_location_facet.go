// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// LinkedIn location facet (#837): linkedInConfig.locationFacet chooses the facet geoTargets are
// sent under — "locations" (a member's recent or permanent location, LinkedIn's default and what
// every create sent before #837) or "profileLocations" (permanent location only). One value, so a
// create never sends both; the geoTargets URN rules are the same for either. See
// linkedin.ValidateLocationFacet for the LinkedIn sources.

// locationFacetShapeRefusal is the one sentence a wrong-typed or unknown locationFacet gets.
func locationFacetShapeRefusal() error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: linkedInConfig.locationFacet must be the string %q (recent or permanent location, the default) or %q (permanent location only); omit it for the default",
		domain.ErrCreateConfigInvalid, linkedin.FacetLocations, linkedin.FacetProfileLocations))
}

// checkLocationFacetShape refuses a linkedInConfig.locationFacet that is not a non-empty JSON
// string, explicit null and "" included: the best-effort pre-flight decode skips a wrong-typed
// field, and a skipped facet would read as omitted and target recent locations too. The value
// itself is checked by linkedinLocationFacet.
func checkLocationFacetShape(config json.RawMessage) error {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["linkedInConfig"], &platformCfg) != nil {
		return nil
	}
	for k, raw := range platformCfg {
		if !strings.EqualFold(k, "locationFacet") {
			continue
		}
		var str string
		if isJSONNull(raw) || json.Unmarshal(raw, &str) != nil || str == "" {
			return locationFacetShapeRefusal()
		}
	}
	return nil
}

// linkedinLocationFacet checks linkedInConfig.locationFacet before any job or request and returns
// it unchanged: "" (the default, so the stored snapshot of a create without it is unchanged),
// "locations" or "profileLocations". Anything else is a pre-flight refusal.
func linkedinLocationFacet(cfg linkedinConfig) (string, error) {
	if cfg.LocationFacet == "" {
		return "", nil
	}
	if _, err := linkedin.ValidateLocationFacet(cfg.LocationFacet); err != nil {
		return "", locationFacetShapeRefusal()
	}
	return cfg.LocationFacet, nil
}

// linkedinRecordedLocationFacet returns the location facet the create recorded in the row's
// service-owned result blob (CampaignResult.LocationFacet, #837), for the targeting update: "" —
// the default locations facet — when none is recorded, which is every row created before #837 or
// with the default. Read from the result blob, never config_snapshot, which a caller's campaign
// update can replace. A recorded value that is not a location facet is an error, so the update is
// refused rather than sent under a guessed facet.
func linkedinRecordedLocationFacet(campaign *model.Campaign) (string, error) {
	var blob struct {
		LocationFacet string `json:"locationFacet"`
	}
	if len(campaign.Result) == 0 || json.Unmarshal(campaign.Result, &blob) != nil {
		return "", nil
	}
	if _, err := linkedin.ValidateLocationFacet(blob.LocationFacet); err != nil {
		return "", errors.New("the campaign row records a location facet this service does not send, so an update cannot keep it; change the targeting in LinkedIn Campaign Manager")
	}
	return blob.LocationFacet, nil
}
