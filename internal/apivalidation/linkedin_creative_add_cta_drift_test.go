// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package apivalidation

import (
	"testing"

	brserver "github.com/linuxfoundation/lfx-v2-campaign-service/gen/http/lfx_v2_campaign_service_briefs/server"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// TestAddLinkedinCreativeCallToAction_MatchesTheRuntimeList pins add-linkedin-creative's
// call_to_action Enum (cs#1035) to linkedin.CallToActionLabels, the list ValidateCallToAction
// enforces: every runtime label must pass the generated validator, and a label outside it must not.
func TestAddLinkedinCreativeCallToAction_MatchesTheRuntimeList(t *testing.T) {
	body := func(cta string) *brserver.AddLinkedinCreativeRequestBody {
		intro, headline := "Join us", "Register now"
		return &brserver.AddLinkedinCreativeRequestBody{IntroText: &intro, Headline: &headline, CallToAction: &cta}
	}
	for _, label := range linkedin.CallToActionLabels {
		if err := brserver.ValidateAddLinkedinCreativeRequestBody(body(label)); err != nil {
			t.Errorf("runtime label %q is refused by the design: %v", label, err)
		}
		if err := linkedin.ValidateCallToAction(label); err != nil {
			t.Errorf("runtime label %q is refused by ValidateCallToAction: %v", label, err)
		}
	}
	if err := brserver.ValidateAddLinkedinCreativeRequestBody(body("CLICK_HERE")); err == nil {
		t.Error("a label outside linkedin.CallToActionLabels passed the design's validator")
	}
	if err := linkedin.ValidateCallToAction("CLICK_HERE"); err == nil {
		t.Error("ValidateCallToAction accepted a label outside its list")
	}
}
