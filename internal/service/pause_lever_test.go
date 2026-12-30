// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import "testing"

// The levers share one body (#907); what a lever tells the caller to do next still follows how its entity
// can be read.
func TestPauseLeverAdviceByNoun(t *testing.T) {
	const repeat = "read the campaign for a fresh ETag and repeat this call: its 200 reports deliberately_paused (a call already in the requested state sends nothing); or read list-reddit-campaign-entities, which reports deliberately_paused with an ETag"
	for _, tc := range []struct {
		noun                   metaLeverNoun
		reread, reported, find string
	}{
		{adSetLeverNoun, "read the campaign before retrying", "shown", "read the ad sets before retrying"},
		{adLeverNoun, "read the campaign before retrying", "shown", "read the ads before retrying"},
		{redditAdGroupLever, "read the campaign for a fresh ETag before retrying", "held", repeat},
		{redditAdLeverNoun, "read the campaign for a fresh ETag before retrying", "held", repeat},
	} {
		if n := tc.noun; n.rereadCampaign() != tc.reread || n.reportedVerb() != tc.reported || n.checkAdvice() != tc.find {
			t.Errorf("%s %s: %q, %q, %q", n.platform, n.one, n.rereadCampaign(), n.reportedVerb(), n.checkAdvice())
		}
	}
}
