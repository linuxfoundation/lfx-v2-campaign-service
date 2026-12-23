// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

// CheckAutomaticPlacements refuses Advantage+ placements (#1037) together with any chosen placement,
// on or off: Meta decides among all of them, so the choice would be dropped silently.
func CheckAutomaticPlacements(p Placement) error {
	if !p.Automatic {
		return nil
	}
	p.Automatic = false
	if p != (Placement{}) {
		return creativeOptionInvalid("advantagePlacements", "Meta chooses the placements; omit placements or set advantagePlacements to false")
	}
	return nil
}
