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

// The display URL (#856): redditConfig.displayUrl, sent as the display_url of every content item
// of the post this service authors for the ad (image, video or carousel). This file adds the
// deployment gate and the raw-key check, and turns a refusal into the synchronous 400 shape
// ("invalid campaign config: redditConfig.displayUrl: ..."). The match against the destination's
// domain needs the brief's registration URL, which PreflightCreate does not have: Dispatch checks
// it (checkRedditDisplayURLDomain) before any Reddit call, and the client checks it again.

// redditDisplayURLEnabled reports whether this deployment opted in. Read per call, like
// redditAllowCommentsEnabled, so it flips without a rebuild.
func redditDisplayURLEnabled() bool {
	return os.Getenv(constants.EnvRedditDisplayURLEnabled) == "true"
}

func redditDisplayURLInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, reddit.FieldDisplayURL, fmt.Sprintf(format, args...)))
}

// checkRedditDisplayURL applies every displayUrl rule that needs no brief, shared by
// PreflightCreate and Dispatch: the RAW redditConfig decides presence and type (only the exact
// key, a non-blank string), a present field then needs the deployment gate, is refused beside a
// postUrl, and must be an absolute http(s) URL with no credentials. An absent field is never
// refused, whatever the gate; null and "" are.
func checkRedditDisplayURL(config json.RawMessage, cfg redditConfig) error {
	raw, present, err := redditConfigField(config, reddit.FieldDisplayURL)
	if err != nil || !present {
		return err
	}
	var display string
	if isJSONNull(raw) || json.Unmarshal(raw, &display) != nil {
		return redditDisplayURLInvalid("must be a string, a URL on the destination's domain; omit it to show the destination URL")
	}
	if strings.TrimSpace(display) == "" {
		return redditDisplayURLInvalid("an empty value is refused; omit the field to show the destination URL")
	}
	if !redditDisplayURLEnabled() {
		env := constants.EnvRedditDisplayURLEnabled
		return redditDisplayURLInvalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, reddit.FieldDisplayURL, env)
	}
	if strings.TrimSpace(cfg.PostURL) != "" {
		return redditDisplayURLInvalid("applies only to a post this service authors (imageUrl, imageAssetId, a video or a carousel); omit it with postUrl, whose post is not changed")
	}
	// No destinations here: this checks the URL's own shape only.
	if err := reddit.ValidateDisplayURL(display, nil); err != nil {
		return redditDisplayURLInvalid("%s", strings.TrimPrefix(err.Error(), reddit.FieldDisplayURL+" "))
	}
	return nil
}

// checkRedditDisplayURLDomain refuses a display URL that is not on the domain of every destination
// the authored post links to: the brief's registration URL, or each carousel card's destination.
// Dispatch runs it before any Reddit call, once the brief is decoded.
func checkRedditDisplayURLDomain(cfg redditConfig, registrationURL string) error {
	if strings.TrimSpace(cfg.DisplayURL) == "" {
		return nil
	}
	destinations := []string{registrationURL}
	if len(cfg.CarouselCards) > 0 {
		destinations = destinations[:0]
		for _, card := range cfg.CarouselCards {
			destinations = append(destinations, card.DestinationURL)
		}
	}
	if err := reddit.ValidateDisplayURL(cfg.DisplayURL, destinations); err != nil {
		return redditDisplayURLInvalid("%s", strings.TrimPrefix(err.Error(), reddit.FieldDisplayURL+" "))
	}
	return nil
}
