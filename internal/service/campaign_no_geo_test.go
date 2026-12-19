// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// #812: a Google Display or Demand Gen resume refused for having no location targeting gets a
// 409 that names that, not the general "not fully provisioned" text, whose remedy (finish the
// ad group) is wrong for a campaign that has one.
func TestToggleCampaignStatus_ResumeWithoutLocationTargetingSaysSo(t *testing.T) {
	// The mapping is platform-neutral; the toggle harness wires its stub as the Reddit dispatcher.
	row := adoptedRow(model.ProviderRedditAds, model.CampaignRunPaused)
	row.Result = json.RawMessage(`{"adGroupId":"333","adId":"777"}`)
	tog := &stubToggler{err: fmt.Errorf("%w: %w: google ads campaign 777 cannot be activated", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting)}
	s, camps := newToggleService(row, tog)
	im := "3"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunActive,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %T %+v, want a 409", err, err)
	}
	if !strings.Contains(conflict.Message, "no location targeting") {
		t.Errorf("message = %q, want it to name the missing location targeting", conflict.Message)
	}
	if strings.Contains(conflict.Message, "777") {
		t.Errorf("the message carries upstream data: %q", conflict.Message)
	}
	if camps.replaced != nil {
		t.Errorf("the row was persisted after a refused resume: %+v", camps.replaced)
	}
}

// r3-f1 follow-up: the fail-closed refusal of a row whose config no longer records its geo is
// not proof the campaign is untargeted, so its 409 says the targeting cannot be confirmed and
// asks the operator to check and re-save the locations, rather than claiming there is none.
func TestToggleCampaignStatus_ResumeWithUnconfirmedLocationTargetingSaysSo(t *testing.T) {
	row := adoptedRow(model.ProviderRedditAds, model.CampaignRunPaused)
	row.Result = json.RawMessage(`{"adGroupId":"333","adId":"777"}`)
	tog := &stubToggler{err: fmt.Errorf("%w: %w: %w: google ads campaign 777 cannot be activated", domain.ErrCampaignNotProvisioned, domain.ErrCampaignNoLocationTargeting, domain.ErrCampaignLocationTargetingUnconfirmed)}
	s, camps := newToggleService(row, tog)
	im := "3"
	_, err := s.ToggleCampaignStatus(context.Background(), &briefs.ToggleCampaignStatusPayload{
		ProjectID: "cncf", BriefID: "b1", CampaignID: "c1", IfMatch: &im, Status: model.CampaignRunActive,
	})
	var conflict *briefs.ConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("err = %T %+v, want a 409", err, err)
	}
	if !strings.Contains(conflict.Message, "cannot be confirmed") || !strings.Contains(conflict.Message, "save them again from LFX") {
		t.Errorf("message = %q, want it to say the targeting cannot be confirmed and how to fix it", conflict.Message)
	}
	if strings.Contains(conflict.Message, "has no location targeting") || strings.Contains(conflict.Message, "777") {
		t.Errorf("message = %q, must not assert missing targeting or carry upstream data", conflict.Message)
	}
	if camps.replaced != nil {
		t.Errorf("the row was persisted after a refused resume: %+v", camps.replaced)
	}
}
