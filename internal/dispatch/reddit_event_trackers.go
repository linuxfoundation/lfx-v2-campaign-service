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

// Third-party trackers (#861): redditConfig.eventTrackers, sent as event_trackers on every ad the
// create makes. This file adds the deployment gate and the raw-key check, and turns a refusal into
// the synchronous 400 shape ("invalid campaign config: redditConfig.eventTrackers: ..."). Whether
// Reddit accepts each tracker's domain needs a read, which the client makes before any write.

// redditEventTrackersEnabled reports whether this deployment opted in. Read per call, so it flips
// without a rebuild.
func redditEventTrackersEnabled() bool {
	return os.Getenv(constants.EnvRedditEventTrackersEnabled) == "true"
}

func redditEventTrackersInvalid(format string, args ...any) error {
	return domain.WrapPreflightRefusal(fmt.Errorf("%w: redditConfig.%s: %s", domain.ErrCreateConfigInvalid, reddit.FieldEventTrackers, fmt.Sprintf(format, args...)))
}

// checkRedditEventTrackers applies every eventTrackers rule that needs no read, shared by
// PreflightCreate and Dispatch: the RAW redditConfig decides presence and type (only the exact key,
// an array of {type, url} objects), a present field then needs the deployment gate, and each
// tracker must pass reddit.ValidateEventTrackers. An absent field is never refused, whatever the
// gate; null and [] are, so a field that is sent always means something.
func checkRedditEventTrackers(config json.RawMessage) error {
	raw, present, err := redditConfigField(config, reddit.FieldEventTrackers)
	if err != nil || !present {
		return err
	}
	var trackers []reddit.EventTracker
	if isJSONNull(raw) || json.Unmarshal(raw, &trackers) != nil {
		return redditEventTrackersInvalid("must be an array of {\"type\": \"CLICK\" or \"VIEW\", \"url\": an https URL}")
	}
	if len(trackers) == 0 {
		return redditEventTrackersInvalid("an empty list is refused; omit the field to send no trackers")
	}
	if !redditEventTrackersEnabled() {
		env := constants.EnvRedditEventTrackersEnabled
		return redditEventTrackersInvalid("disabled on this deployment (%s is not \"true\"); omit %s, or ask an operator to set %s to \"true\"", env, reddit.FieldEventTrackers, env)
	}
	if _, err := reddit.ValidateEventTrackers(trackers); err != nil {
		return redditEventTrackersInvalid("%s", strings.TrimSpace(strings.TrimPrefix(err.Error(), reddit.FieldEventTrackers)))
	}
	return nil
}
