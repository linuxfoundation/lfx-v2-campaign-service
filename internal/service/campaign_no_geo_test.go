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
