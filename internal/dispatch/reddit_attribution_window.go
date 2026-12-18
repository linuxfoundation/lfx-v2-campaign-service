// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// The attribution window (#854): redditConfig.attributionWindow, sent as a conversions campaign's
// view_through_conversion_type in place of the fixed SEVEN_DAY_CLICKS_ONE_DAY_VIEW. This file adds
// the deployment gate and the raw-key check, and turns a refusal into the synchronous 400 shape
// ("invalid campaign config: redditConfig.attributionWindow: ...").

// redditAttributionWindowKey is redditConfig's attribution-window field.
const redditAttributionWindowKey = "attributionWindow"

// redditAttributionWindowEnabled reports whether this deployment opted in. Read per call, like
// redditConversionEventEnabled, so it flips without a rebuild.
func redditAttributionWindowEnabled() bool {
	return os.Getenv(constants.EnvRedditAttributionWindowEnabled) == "true"
}

// checkRedditAttributionWindow applies every attributionWindow rule, shared by PreflightCreate and
// Dispatch, the way checkRedditConversionEvent does: the RAW redditConfig decides presence and
// type (only the exact key, a non-blank string), a present field then needs the deployment gate,
// and its value must be one Reddit documents and suit the objective (reddit.
// ResolveAttributionWindow). An absent field is never refused, whatever the gate; null and "" are.
func checkRedditAttributionWindow(config json.RawMessage, cfg redditConfig) error {
	raw, present, err := redditConfigField(config, redditAttributionWindowKey)
	if err != nil || !present {
		return err
	}
	invalid := func(format string, args ...any) error {
		return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, redditAttributionWindowKey, fmt.Sprintf(format, args...)))
	}
	var window string
	if isJSONNull(raw) || json.Unmarshal(raw, &window) != nil {
		return invalid("must be a string, one of %s; omit it for the default, SEVEN_DAY_CLICKS_ONE_DAY_VIEW", strings.Join(reddit.AttributionWindows(), ", "))
	}
	if strings.TrimSpace(window) == "" {
		return invalid("an empty value is refused; omit the field for the default, SEVEN_DAY_CLICKS_ONE_DAY_VIEW")
	}
	if !redditAttributionWindowEnabled() {
		env := constants.EnvRedditAttributionWindowEnabled
		return invalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, redditAttributionWindowKey, env)
	}
	if _, err := reddit.ResolveAttributionWindow(cfg.Objective, window); err != nil {
		return invalid("%s", err.Error())
	}
	return nil
}
