// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"fmt"
	"strings"
)

// FrequencyCap is googleAdsConfig.frequencyCap (G13): at most Impressions impressions of this
// campaign's ads to one user per TimeUnit ("day", "week" or "month"). It is sent as the Display
// (or Demand Gen) campaign's frequencyCaps, one FrequencyCapEntry keyed CAMPAIGN / IMPRESSION / <unit> with
// timeLength 1 (Campaign.frequency_caps, FrequencyCapKey in the Google Ads API reference).
//
// Display, and Demand Gen while CampaignInput.DemandGenFrequencyCap is set (C16, #1106). Google's
// API reference documents the field on Campaign without naming the channels that take it, its
// Demand Gen guides do not mention it, and Google's help center describes frequency capping for
// Display and Video campaigns only. So the Demand Gen flag stays off until a validateOnly probe
// shows a Demand Gen campaign accepts it; until then the cap is refused there before the budget
// exists, as on every other channel.
type FrequencyCap struct {
	Impressions int
	TimeUnit    string
}

// MinFrequencyCapImpressions and MaxFrequencyCapImpressions bound FrequencyCap.Impressions.
// Google documents cap only as an int32 "maximum number of events allowed during the time
// range"; the floor is that a cap of zero would stop the campaign serving, and the ceiling is
// this service's own: past 1000 a month (about 33 a day) a cap no longer limits anything a
// marketer would set one for, so a larger value is more likely a typo than an intent.
const (
	MinFrequencyCapImpressions = 1
	MaxFrequencyCapImpressions = 1000
)

// frequencyCapTimeUnits maps each accepted FrequencyCap.TimeUnit to Google's
// FrequencyCapTimeUnit enum value.
var frequencyCapTimeUnits = map[string]string{
	"day":   "DAY",
	"week":  "WEEK",
	"month": "MONTH",
}

// frequencyCapEntry is one Campaign.frequencyCaps element on the wire (REST JSON names).
type frequencyCapEntry struct {
	Key frequencyCapKey `json:"key"`
	Cap int             `json:"cap"`
}

// frequencyCapKey is a FrequencyCapEntry's key. Level CAMPAIGN caps the campaign's ads as a
// whole, the one level the Display UI and the brief both mean by "a frequency cap"; timeLength 1
// makes the window one unit long.
type frequencyCapKey struct {
	Level      string `json:"level"`
	EventType  string `json:"eventType"`
	TimeUnit   string `json:"timeUnit"`
	TimeLength int    `json:"timeLength"`
}

// envDemandGenFrequencyCap names the flag behind DemandGenFrequencyCap. It must equal
// constants.EnvGoogleAdsDemandGenFrequencyCapEnabled; this package does not import constants, and
// a dispatch test pins the two together.
const envDemandGenFrequencyCap = "GOOGLE_ADS_DEMAND_GEN_FREQUENCY_CAP_ENABLED"

const (
	frequencyCapLevelCampaign    = "CAMPAIGN"
	frequencyCapEventImpressions = "IMPRESSION"
)

// validateFrequencyCap refuses a frequency cap the create cannot send: one on any channel but
// Display (and Demand Gen while demandGen is set, C16 #1106), an Impressions outside MinFrequencyCapImpressions..MaxFrequencyCapImpressions (a
// missing field reads as 0 and is refused too), or a TimeUnit other than day, week or month. It
// returns the frequencyCaps list to send: nil for no cap, so the campaign create is
// byte-identical to the one sent before G13.
func validateFrequencyCap(kind string, f *FrequencyCap, demandGen bool) ([]frequencyCapEntry, error) {
	if f == nil {
		return nil, nil
	}
	if kind == campaignKindDemandGen && !demandGen {
		return nil, fmt.Errorf("google-ads: frequencyCap is not enabled on %s on this deployment (%s is not \"true\"); omit it", kind, envDemandGenFrequencyCap)
	}
	if kind != campaignKindDisplay && kind != campaignKindDemandGen {
		return nil, fmt.Errorf("google-ads: frequencyCap is not supported on %s (it is sent as a Display or Demand Gen campaign's frequencyCaps); omit it", kind)
	}
	if f.Impressions < MinFrequencyCapImpressions || f.Impressions > MaxFrequencyCapImpressions {
		return nil, fmt.Errorf("google-ads: frequencyCap impressions %d is out of range; use %d to %d", f.Impressions, MinFrequencyCapImpressions, MaxFrequencyCapImpressions)
	}
	unit, ok := frequencyCapTimeUnits[f.TimeUnit]
	if !ok {
		// The value is not echoed: it is caller text, and the three accepted values say enough.
		return nil, fmt.Errorf("google-ads: frequencyCap timeUnit must be one of day, week or month")
	}
	return []frequencyCapEntry{{
		Key: frequencyCapKey{
			Level:      frequencyCapLevelCampaign,
			EventType:  frequencyCapEventImpressions,
			TimeUnit:   unit,
			TimeLength: 1,
		},
		Cap: f.Impressions,
	}}, nil
}

// frequencyCapStep is the step line for a Display or Demand Gen campaign created with a frequency
// cap.
func frequencyCapStep(caps []frequencyCapEntry) string {
	if len(caps) == 0 {
		return ""
	}
	c := caps[0]
	return fmt.Sprintf("Frequency cap: at most %d impressions per user per %s", c.Cap, strings.ToLower(c.Key.TimeUnit))
}
