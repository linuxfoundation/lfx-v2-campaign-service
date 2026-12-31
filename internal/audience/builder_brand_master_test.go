// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package audience

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMatchesBrandOptIn_ReadsTheBrandFromTheLastOrSegment(t *testing.T) {
	cases := []struct {
		name, brand string
		want        bool
	}{
		// The portal's spellings, read 2026-12-30.
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events", "LF", true},
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events or CNCF", "CNCF", true},
		{"26Q1 - Opt-In Contacts For LF newsletter or CNCF", "CNCF", true},
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events or PyTorch Foundation", "PyTorch", true},
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events or OpenSearch Foundation", "OpenSearch", true},
		{"26Q2 - Opt-In Contacts For LF newsletter or FINOS", "FINOS", true},
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events or The Linux Foundation", "LF", true},
		// Another brand's list names LF in its prefix: not LF's.
		{"26Q1 - Opt-In Contacts For LF newsletter or LF Events or CNCF", "LF", false},
		// A slot naming no single brand is nobody's.
		{"26Q1 - Opt-In Contacts For LF newsletter or AAIF or AI_Data OR Events", "AAIF", false},
		{"26Q1 - Opt-In Contacts For LF newsletter or AAIF", "AAIF", true},
		{"26Q2 - CNCF - Foundation - Master-list", "CNCF", false},
		{"26Q1 - Opt-In Contacts For LF newsletter or CNCF [test]", "CNCF", false},
		{"26Q1 - Opt-In Contacts For LF newsletter or CNCF", "", false},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, MatchesBrandOptIn(c.name, c.brand), "%q for %q", c.name, c.brand)
	}
}

func TestIsStandingMasterList_KeepsExclusionsAndEventMastersOut(t *testing.T) {
	assert.True(t, IsStandingMasterList("26Q2 - The Linux Foundation - Master-list"))
	assert.True(t, IsStandingMasterList("26Q2 - CNCF - Foundation - Master-list"))
	assert.True(t, IsStandingMasterList("24Q2 -  Master List for Open 3D Foundation"))
	assert.False(t, IsStandingMasterList("23Q1 - LF - Master Exclusion List"), "an exclusion list is a suppression")
	assert.False(t, IsStandingMasterList("26Q1 - Mass-Send-2-Master-Suppression-List"))
	assert.False(t, IsStandingMasterList("26Q3 - CNCF - KubeCon Japan - Master"), "a per-event master is one event's audience")
	assert.False(t, IsStandingMasterList("26Q4 - CNCF - Master-list [test]"))
}

func TestBrandMasterPlan_ReadyNeedsTheOptInAndNoExistingMaster(t *testing.T) {
	optIn := &ListRow{ListID: "26728", Name: "26Q1 - Opt-In Contacts For LF newsletter or LF Events or CNCF"}
	edu := &ListRow{ListID: "25880", Name: "All Education Enrolled volume"}
	plan := BrandMasterPlan{Brand: "CNCF", Name: "26Q4 - CNCF - Master-list", Components: []BrandMasterComponentRow{
		{Role: BrandMasterOptIn, Required: true, Probe: "Opt-In Contacts For LF newsletter or LF Events or CNCF", List: optIn},
		{Role: BrandMasterEducation, Probe: "All Education Enrolled", List: edu},
		{Role: BrandMasterRegistrations, Probe: "All Event Registrations"},
	}}
	assert.True(t, plan.Ready(), "the optional registrations list may be missing")
	assert.Equal(t, []string{"26728", "25880"}, plan.ComponentIDs())
	assert.Empty(t, plan.Missing())

	plan.Components[0].List = nil
	assert.False(t, plan.Ready(), "no opt-in list, no master of this brand")
	assert.Equal(t, []string{"Opt-In Contacts For LF newsletter or LF Events or CNCF"}, plan.Missing())

	plan.Components[0].List = optIn
	plan.Existing = &ListRow{ListID: "26724", Name: "26Q2 - CNCF - Foundation - Master-list"}
	assert.False(t, plan.Ready(), "an existing master is never duplicated")
}

func TestBrandMasterListName_IsTheShapeTheGateSearchFinds(t *testing.T) {
	now := time.Date(2026, time.December, 30, 0, 0, 0, 0, time.UTC)
	name := BrandMasterListName("CNCF", now)
	require.Equal(t, "26Q4 - CNCF - Master-list", name)
	assert.True(t, MatchesBrandMaster(name, "CNCF"))
	assert.True(t, IsStandingMasterList(name))
}

func TestBrandMasterComponents_ProbeBothOptInSpellingsAndTheAliases(t *testing.T) {
	components := BrandMasterComponents("LF")
	require.Len(t, components, 3)
	assert.Equal(t, []string{
		"Opt-In Contacts For LF newsletter or LF Events or LF",
		"Opt-In Contacts For LF newsletter or LF",
		"Opt-In Contacts For LF newsletter or LF Events or the linux foundation",
		"Opt-In Contacts For LF newsletter or LF Events or linux foundation",
	}, components[0].Probes)
	assert.True(t, components[0].Required)
	assert.True(t, components[0].Accept("26Q1 - Opt-In Contacts For LF newsletter or LF Events"))
	assert.True(t, components[1].Accept("All Education Enrolled volume"))
	assert.False(t, components[1].Required)
	assert.True(t, components[2].Accept("(Segment) 26Q1-All Event Registrations"))
	assert.False(t, components[2].Accept("26Q1 - All Event Registrations - Suppression"))
}
