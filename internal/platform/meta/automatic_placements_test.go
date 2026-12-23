// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"errors"
	"strings"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

func TestAutomaticPlacements(t *testing.T) {
	got, err := buildPlacementTargeting(Placement{Automatic: true})
	if err != nil || len(got) != 0 {
		t.Errorf("targeting = %v, %v; want no placement field", got, err)
	}
	if !UsesInstagram(Placement{Automatic: true}) {
		t.Error("automatic placements include Instagram")
	}
	for _, on := range []bool{true, false} {
		if _, err := buildPlacementTargeting(Placement{Automatic: true, Reels: &on}); !errors.Is(err, domain.ErrCreateConfigInvalid) ||
			!strings.Contains(err.Error(), "metaConfig.advantagePlacements: Meta chooses the placements") {
			t.Errorf("reels %v beside automatic: %v, want a config-invalid refusal", on, err)
		}
	}
}
