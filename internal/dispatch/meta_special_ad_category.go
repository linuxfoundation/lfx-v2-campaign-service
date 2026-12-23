// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaSpecialAdCategories refuses metaConfig.specialAdCategories or specialAdCategoryCountries
// (#1029) while META_SPECIAL_AD_CATEGORIES_ENABLED is not exactly "true", and otherwise values
// meta.NormalizeSpecialAdCategories refuses, or targeting t a campaign in a category may not use.
// Empty lists are absent. Whether the countries cover the targeted ones, and whether an audience is
// a lookalike, need a read, so the client checks them before its first write.
func checkMetaSpecialAdCategories(categories, countries []string, t *meta.AudienceTargeting) error {
	if len(categories) == 0 && len(countries) == 0 {
		return nil
	}
	if os.Getenv(constants.EnvMetaSpecialAdCategoriesEnabled) != "true" {
		field := "specialAdCategories"
		if len(categories) == 0 {
			field = "specialAdCategoryCountries"
		}
		return metaCreativeOptionDisabled(field, constants.EnvMetaSpecialAdCategoriesEnabled)
	}
	if _, _, err := meta.NormalizeSpecialAdCategories(categories, countries); err != nil {
		return err
	}
	return meta.CheckSpecialAdCategoryTargeting(t)
}

// decodeMetaStringList decodes the string list at metaConfig.<key> on its own, for the same reason
// as decodeMetaSpendCap: PreflightCreate's best-effort decode would read a wrong-typed one as
// absent. Two case-variant keys are refused. Null or absent is nil.
func decodeMetaStringList(config json.RawMessage, key string) ([]string, error) {
	platformCfg, keys := metaConfigFields(config)
	var (
		out  []string
		seen []string
	)
	for _, k := range keys {
		if !strings.EqualFold(k, key) {
			continue
		}
		if seen = append(seen, quoteKey(k)); len(seen) > 1 {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: more than one %s key (%s); send exactly one", domain.ErrCreateConfigInvalid, key, strings.Join(seen, ", ")))
		}
		if err := json.Unmarshal(platformCfg[k], &out); err != nil {
			return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be a list of strings", domain.ErrCreateConfigInvalid, quoteKey(k)))
		}
	}
	return out, nil
}

// metaInSpecialAdCategory reports whether the campaign's config snapshot records a special ad
// category.
func metaInSpecialAdCategory(campaign *model.Campaign) bool {
	fields, ok := snapshotFields(campaign.ConfigSnapshot)
	if !ok {
		return false
	}
	var categories []string
	return json.Unmarshal(fields["specialAdCategories"], &categories) == nil && len(categories) > 0
}

// checkMetaSpecialAdCategoryUpdate refuses (400) a targeting update that breaks the category's
// rules on a campaign created in one. A location change is refused too: the countries declared for
// the category were fixed at create and may not cover the new ones.
func checkMetaSpecialAdCategoryUpdate(u meta.TargetingUpdate) error {
	if u.Countries != nil || u.Regions != nil || u.Cities != nil {
		return metaTargetingRejected("this campaign is in a special ad category, declared for the locations it was created with; change its locations in Meta Ads Manager",
			errors.New("location change on a special ad category campaign"))
	}
	if err := meta.CheckSpecialAdCategoryTargeting(&meta.AudienceTargeting{
		AgeMin: u.AgeMin, AgeMax: u.AgeMax, Genders: u.Genders, AdvantageAudience: u.AdvantageAudience,
		Interests: u.Interests, Behaviors: u.Behaviors, WorkPositions: u.WorkPositions,
	}); err != nil {
		return metaTargetingFailure(err)
	}
	return nil
}
