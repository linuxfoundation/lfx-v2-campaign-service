// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// Reddit sub-country exclusions (#865): redditConfig.excludedSubCountryGeoTargets, Reddit region,
// city and DMA geolocation ids excluded inside a country the create targets as a whole, sent after
// the country exclusions in the ad group's targeting.excluded_geolocations. The rules live once, in
// reddit.NormalizeExcludedSubCountryGeoTargets; this file adds the deployment gate and the raw-key
// check. The ids are confirmed by the same geolocations_validations read as subCountryGeoTargets
// (validateRedditSubCountryGeo, one call for both lists).

// redditSubCountryExclusionsEnabled reports whether this deployment opted in. Read per call, so it
// flips without a rebuild.
func redditSubCountryExclusionsEnabled() bool {
	return os.Getenv(constants.EnvRedditSubCountryExclusionsEnabled) == "true"
}

func redditSubCountryExclusionsInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, reddit.FieldExcludedSubCountryGeoTargets, fmt.Sprintf(format, args...)))
}

// checkRedditExcludedSubCountryGeoShape decides presence and type on the RAW redditConfig: only the
// exact key (a case variant is refused, as redditConfigField refuses it), an array of strings, not
// null and not empty, so a field that is sent always means something. An absent field is never
// refused. It runs before the decode, so a wrong type is the field's own refusal rather than the
// generic decode failure.
func checkRedditExcludedSubCountryGeoShape(config json.RawMessage) error {
	raw, present, err := redditConfigField(config, reddit.FieldExcludedSubCountryGeoTargets)
	if err != nil || !present {
		return err
	}
	var ids []string
	if isJSONNull(raw) || json.Unmarshal(raw, &ids) != nil {
		return redditSubCountryExclusionsInvalid("must be an array of strings")
	}
	if len(ids) == 0 {
		return redditSubCountryExclusionsInvalid("an empty list is refused; omit the field to exclude no locations")
	}
	return nil
}

// checkRedditExcludedSubCountryGeo applies every excludedSubCountryGeoTargets rule that needs no
// read, shared by PreflightCreate and Dispatch: the raw-key check above, then the deployment gate,
// then reddit.NormalizeExcludedSubCountryGeoTargets against the decoded geoTargets,
// subCountryGeoTargets and excludedGeoTargets. Every refusal is a domain.ErrCreateConfigInvalid
// wrapped as a PreflightRefusal.
func checkRedditExcludedSubCountryGeo(config json.RawMessage, cfg redditConfig) error {
	if err := checkRedditExcludedSubCountryGeoShape(config); err != nil {
		return err
	}
	if len(cfg.ExcludedSubCountryGeoTargets) == 0 {
		return nil
	}
	if !redditSubCountryExclusionsEnabled() {
		env := constants.EnvRedditSubCountryExclusionsEnabled
		return redditSubCountryExclusionsInvalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, reddit.FieldExcludedSubCountryGeoTargets, env)
	}
	if _, err := reddit.NormalizeExcludedSubCountryGeoTargets(cfg.GeoTargets, cfg.SubCountryGeoTargets, cfg.ExcludedGeoTargets, cfg.ExcludedSubCountryGeoTargets); err != nil {
		var exErr *reddit.ExclusionError
		if errors.As(err, &exErr) {
			return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, exErr.Field, exErr.Msg))
		}
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig: %w", domain.ErrCreateConfigInvalid, err))
	}
	return nil
}
