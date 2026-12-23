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

// A rule the checks refuse is refused before any credential is resolved, and is not counted as an
// upstream call. The zero dispatcher has no credential store, so reaching it would panic.
func TestCreateLinkedInConversionRule_InvalidRuleSendsNothing(t *testing.T) {
	d := &LinkedInDispatcher{}
	_, called, err := d.CreateLinkedInConversionRule(context.Background(), "cncf", model.ProviderLinkedInAds,
		linkedin.ConversionRuleDraft{Name: "n", Type: "LEAD", ValueType: "FIXED"})
	if called || !errors.Is(err, linkedin.ErrConversionRuleInvalid) {
		t.Fatalf("called = %v, err = %v; want a local ErrConversionRuleInvalid", called, err)
	}
}
