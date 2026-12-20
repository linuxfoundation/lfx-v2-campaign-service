// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const leadGeneration = `,"objective":"lead_generation"`

// The objective is refused while REDDIT_LEAD_GENERATION_ENABLED is off (a typo fails closed) and
// admitted when it is on; other objectives never see the gate.
func TestRedditLeadGeneration_PreflightGate(t *testing.T) {
	d := NewRedditDispatcher(fakeConnReader{}, identityEncryptor{})
	for _, flag := range []string{"", "TRUE"} {
		t.Setenv(constants.EnvRedditLeadGenerationEnabled, flag)
		requireConversionEventRefusal(t, d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(leadGeneration)), constants.EnvRedditLeadGenerationEnabled)
		if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(`,"objective":"traffic"`)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
			t.Fatalf("traffic with the gate off: want admitted, got %v", err)
		}
	}
	t.Setenv(constants.EnvRedditLeadGenerationEnabled, "true")
	if err := d.PreflightCreate(context.Background(), "cncf", model.ProviderRedditAds, conversionEventCfg(leadGeneration)); !errors.Is(err, domain.ErrPreflightNotApplicable) {
		t.Fatalf("lead_generation with the gate on: want admitted, got %v", err)
	}
}

// Dispatch re-checks the gate before any Reddit request, and sends the objective when it is on.
func TestRedditLeadGeneration_Dispatch(t *testing.T) {
	t.Setenv(constants.EnvRedditLeadGenerationEnabled, "")
	a := &attributionAPI{}
	camp, err := a.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(commentsImage+leadGeneration))
	if camp != nil {
		t.Fatalf("no campaign may be returned, got %+v", camp)
	}
	requirePreCreate(t, err)
	requireConversionEventRefusal(t, err, constants.EnvRedditLeadGenerationEnabled)
	a.mu.Lock()
	if a.requests != 0 {
		t.Fatalf("%d Reddit requests were sent before the refusal", a.requests)
	}
	a.mu.Unlock()

	t.Setenv(constants.EnvRedditLeadGenerationEnabled, "true")
	b := &attributionAPI{}
	if _, err := b.dispatcher(t).Dispatch(context.Background(), testBrief(), model.ProviderRedditAds, conversionEventCfg(commentsImage+leadGeneration)); err != nil {
		t.Fatalf("Dispatch: %v", err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.campaign["objective"] != "LEAD_GENERATION" || b.campaign["optimization_goal"] != "LEAD" {
		t.Fatalf("campaign objective=%v goal=%v, want LEAD_GENERATION LEAD", b.campaign["objective"], b.campaign["optimization_goal"])
	}
}
