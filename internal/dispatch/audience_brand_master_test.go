// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// brandPortal is the portal read on 2026-12-30: LF and CNCF have masters, PyTorch
// has only its member lists, and gRPC has nothing of its own.
func brandPortal() *fakePortal {
	return &fakePortal{lists: map[string]string{
		"26Q2 - The Linux Foundation - Master-list":                                   "26716",
		"26Q2 - CNCF - Foundation - Master-list":                                      "26724",
		"23Q1 - LF - Master Exclusion List":                                           "3732",
		"26Q3 - CNCF - KubeCon Japan - Master":                                        "30001",
		"26Q4 - CNCF - Master-list [test]":                                            "30002",
		"26Q1 - Opt-In Contacts For LF newsletter or LF Events":                       "26717",
		"26Q1 - Opt-In Contacts For LF newsletter or LF Events or CNCF":               "26728",
		"26Q1 - Opt-In Contacts For LF newsletter or LF Events or PyTorch Foundation": "26794",
		"All Education Enrolled volume":                                               "25880",
		"(Segment) 26Q1-All Event Registrations":                                      "24766",
	}}
}

func TestMasterLists_OffersOnlyStandingMasters(t *testing.T) {
	srv := brandPortal().serve(t)
	defer srv.Close()

	rows, err := explorerOver(srv, nil).MasterLists(context.Background(), "proj-1")
	require.NoError(t, err)
	names := make([]string, 0, len(rows))
	for _, r := range rows {
		names = append(names, r.Name)
	}
	assert.ElementsMatch(t, []string{"26Q2 - The Linux Foundation - Master-list", "26Q2 - CNCF - Foundation - Master-list"}, names,
		"exclusion, per-event and test masters are not gates")
}

func TestPlanBrandMaster_FindsTheMemberListsAndAnExistingMaster(t *testing.T) {
	srv := brandPortal().serve(t)
	defer srv.Close()
	x := explorerOver(srv, nil)

	plan, err := x.PlanBrandMaster(context.Background(), "proj-1", "PyTorch")
	require.NoError(t, err)
	assert.Nil(t, plan.Existing)
	assert.Equal(t, "PyTorch", plan.Brand)
	assert.Contains(t, plan.Name, " - PyTorch - Master-list")
	require.Len(t, plan.Components, 3)
	require.NotNil(t, plan.Components[0].List)
	assert.Equal(t, "26794", plan.Components[0].List.ListID)
	assert.Equal(t, "Opt-In Contacts For LF newsletter or LF Events or PyTorch", plan.Components[0].Probe)
	assert.Equal(t, "25880", plan.Components[1].List.ListID)
	assert.Equal(t, "24766", plan.Components[2].List.ListID)
	assert.True(t, plan.Ready())

	plan, err = x.PlanBrandMaster(context.Background(), "proj-1", "CNCF")
	require.NoError(t, err)
	require.NotNil(t, plan.Existing, "CNCF already has a master")
	assert.Equal(t, "26724", plan.Existing.ListID)
	assert.False(t, plan.Ready())

	plan, err = x.PlanBrandMaster(context.Background(), "proj-1", "gRPC")
	require.NoError(t, err)
	assert.Nil(t, plan.Components[0].List, "gRPC has no opt-in list")
	assert.False(t, plan.Ready())
	assert.Equal(t, []string{"Opt-In Contacts For LF newsletter or LF Events or gRPC"}, plan.Missing())
}

func TestCreateBrandMaster_BuildsTheUnionOfTheMemberLists(t *testing.T) {
	portal := brandPortal()
	srv := portal.serve(t)
	defer srv.Close()

	out, err := explorerOver(srv, nil).CreateBrandMaster(context.Background(), "proj-1", "PyTorch")
	require.NoError(t, err)
	assert.True(t, out.Created)
	assert.Equal(t, "7777", out.List.ListID)
	creates := portal.createsSnapshot()
	require.Len(t, creates, 1)
	assert.Contains(t, creates[0]["name"], " - PyTorch - Master-list")
	assert.Equal(t, "DYNAMIC", creates[0]["processingType"])

	branch, _ := json.Marshal(creates[0]["filterBranch"])
	var root struct {
		Type     string `json:"filterBranchType"`
		Branches []struct {
			Filters []struct {
				Type   string `json:"filterType"`
				ListID string `json:"listId"`
			} `json:"filters"`
		} `json:"filterBranches"`
	}
	require.NoError(t, json.Unmarshal(branch, &root))
	assert.Equal(t, "OR", root.Type, "a contact in ANY member list is in the master")
	ids := make([]string, 0, 3)
	for _, b := range root.Branches {
		require.Len(t, b.Filters, 1)
		assert.Equal(t, "IN_LIST", b.Filters[0].Type)
		ids = append(ids, b.Filters[0].ListID)
	}
	assert.Equal(t, []string{"26794", "25880", "24766"}, ids)
}

func TestCreateBrandMaster_NeverDuplicatesAndNeverGuessesTheOptIn(t *testing.T) {
	portal := brandPortal()
	srv := portal.serve(t)
	defer srv.Close()
	x := explorerOver(srv, nil)

	out, err := x.CreateBrandMaster(context.Background(), "proj-1", "CNCF")
	require.NoError(t, err)
	assert.False(t, out.Created)
	assert.Equal(t, "26724", out.List.ListID, "the existing master is returned as it is")
	assert.Empty(t, portal.createsSnapshot())

	_, err = x.CreateBrandMaster(context.Background(), "proj-1", "gRPC")
	require.ErrorIs(t, err, audience.ErrInvalidRequest)
	assert.Contains(t, err.Error(), "Opt-In Contacts For LF newsletter or LF Events or gRPC")
	assert.Empty(t, portal.createsSnapshot(), "no opt-in list, nothing is built")

	_, err = x.CreateBrandMaster(context.Background(), "proj-1", "  ")
	require.ErrorIs(t, err, audience.ErrInvalidRequest)
}

// A multiword brand, as the operator spells it, finds the master the portal already files under
// that name: before, the brand was held against single tokens, "The Linux Foundation", "PyTorch
// Foundation" and "LF AI & Data" found nothing, and a create would have built a second master
// beside the one that exists.
func TestPlanAndCreateBrandMaster_MultiwordBrandFindsTheExistingMaster(t *testing.T) {
	portal := brandPortal()
	portal.lists["26Q2 - PyTorch Foundation - Master-list"] = "26790"
	portal.lists["26Q2 - LF AI & Data - Master-list"] = "26801"
	portal.lists["26Q1 - Opt-In Contacts For LF newsletter or LF Events or LF AI & Data"] = "26802"
	srv := portal.serve(t)
	defer srv.Close()
	x := explorerOver(srv, nil)

	for brand, want := range map[string]string{
		"The Linux Foundation": "26716",
		"PyTorch Foundation":   "26790",
		"LF AI & Data":         "26801",
	} {
		plan, err := x.PlanBrandMaster(context.Background(), "proj-1", brand)
		require.NoError(t, err, brand)
		require.NotNil(t, plan.Existing, "%s already has a master", brand)
		assert.Equal(t, want, plan.Existing.ListID, brand)
		assert.False(t, plan.Ready(), brand)
		require.NotNil(t, plan.Components[0].List, "%s's opt-in list is found under the same canonical brand", brand)

		out, err := x.CreateBrandMaster(context.Background(), "proj-1", brand)
		require.NoError(t, err, brand)
		assert.False(t, out.Created, "%s: the existing master is returned, never a second one", brand)
		assert.Equal(t, want, out.List.ListID, brand)
	}
	assert.Empty(t, portal.createsSnapshot(), "nothing is built while a master exists")
}
