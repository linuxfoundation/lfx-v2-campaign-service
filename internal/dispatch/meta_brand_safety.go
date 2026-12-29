// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// checkMetaSpendCap refuses a metaConfig.spendCap while META_SPEND_CAP_ENABLED is not exactly
// "true", and otherwise one meta.CheckSpendCap refuses (not positive). Nil is no cap. The minimum
// and the minor-unit encoding need the account currency, so the client checks them before its
// first write.
func checkMetaSpendCap(spendCap *float64) error {
	if spendCap == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaSpendCapEnabled) != "true" {
		return metaCreativeOptionDisabled("spendCap", constants.EnvMetaSpendCapEnabled)
	}
	return meta.CheckSpendCap(spendCap)
}

// checkMetaBrandSafety refuses a metaConfig.brandSafety while META_BRAND_SAFETY_ENABLED is not
// exactly "true", and otherwise one meta.NormalizeBrandSafety refuses. Nil is no block.
func checkMetaBrandSafety(b *meta.BrandSafety) error {
	if b == nil {
		return nil
	}
	if os.Getenv(constants.EnvMetaBrandSafetyEnabled) != "true" {
		return metaCreativeOptionDisabled("brandSafety", constants.EnvMetaBrandSafetyEnabled)
	}
	_, err := meta.NormalizeBrandSafety(b)
	return err
}

// decodeMetaBrandSafety decodes metaConfig.brandSafety on its own, for the same reason as
// decodeMetaTargeting: PreflightCreate's best-effort decode would read a wrong-typed block as
// absent.
func decodeMetaBrandSafety(config json.RawMessage) (*meta.BrandSafety, error) {
	return decodeMetaConfigObject[meta.BrandSafety](config, "brandSafety",
		"contentFilterLevels and excludedPublisherListIds (string lists)")
}

// decodeMetaAmount decodes one money field of metaConfig (spendCap, costCap) on its own: a wrong-typed value (a string, say)
// would decode to nil in PreflightCreate's best-effort decode and pass as absent, so it is a 400
// here instead. Two case-variant keys are refused as decodeMetaConfigObject refuses them. Null or
// absent is no cap.
func decodeMetaAmount(config json.RawMessage, field string) (*float64, error) {
	return decodeMetaNumber(config, field, "an amount in the ad account's currency")
}

// decodeMetaNumber is decodeMetaAmount for a number that is not an amount; what says what it is.
func decodeMetaNumber(config json.RawMessage, field, what string) (*float64, error) {
	if len(config) == 0 {
		return nil, nil
	}
	var envelope map[string]json.RawMessage
	if json.Unmarshal(config, &envelope) != nil {
		return nil, nil
	}
	var platformCfg map[string]json.RawMessage
	if json.Unmarshal(envelope["metaConfig"], &platformCfg) != nil {
		return nil, nil
	}
	keys := make([]string, 0, len(platformCfg))
	for k := range platformCfg {
		if strings.EqualFold(k, field) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > 1 {
		quoted := make([]string, len(keys))
		for i, k := range keys {
			quoted[i] = quoteKey(k)
		}
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: more than one %s key (%s); send exactly one", domain.ErrCreateConfigInvalid, field, strings.Join(quoted, ", ")))
	}
	if len(keys) == 0 || isJSONNull(platformCfg[keys[0]]) {
		return nil, nil
	}
	var v float64
	if err := json.Unmarshal(platformCfg[keys[0]], &v); err != nil {
		return nil, domain.WrapPreflightRefusal(fmt.Errorf("%w: metaConfig: %s must be a number (%s)", domain.ErrCreateConfigInvalid, quoteKey(keys[0]), what))
	}
	return &v, nil
}
