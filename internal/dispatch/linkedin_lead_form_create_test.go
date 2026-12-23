// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
)

// A form the rules refuse is refused before any credential is resolved, and is not counted as an
// upstream call. The zero dispatcher has no credential store, so reaching it would panic.
func TestCreateLinkedInLeadForm_InvalidDraftSendsNothing(t *testing.T) {
	d := &LinkedInDispatcher{}
	_, called, err := d.CreateLinkedInLeadForm(context.Background(), "cncf", model.ProviderLinkedInAds,
		linkedin.LeadFormDraft{Name: "n", Headline: "h", Questions: []linkedin.LeadFormQuestion{{PredefinedField: "EMAIL", Question: "Email"}}})
	if called || !errors.Is(err, linkedin.ErrLeadFormDraftInvalid) {
		t.Fatalf("called = %v, err = %v; want a local ErrLeadFormDraftInvalid", called, err)
	}
}
