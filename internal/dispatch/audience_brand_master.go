// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/audience"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/hubspot"
)

// ---------------------------------------------------------------------------
// Brand master lists
//
// The custom builder's mailability gate is the brand's standing master list.
// When Interpret finds none, the operator picks one of the portal's masters
// (MasterLists) or has the brand's built (PlanBrandMaster, then
// CreateBrandMaster) from the same member lists every existing master is the
// union of -- see audience.BrandMasterComponents.
// ---------------------------------------------------------------------------

// masterListProbes are the searches that find the portal's standing master lists,
// one per spelling the portal uses.
var masterListProbes = []string{"Master-list", "Master list", "Masterlist"}

// MasterLists lists the portal's standing master lists, newest quarter first. Read-only.
func (x *AudienceExplorer) MasterLists(ctx context.Context, projectID string) (rows []audience.ListRow, err error) {
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	seen := map[string]bool{}
	var hits []hubspot.List
	for _, probe := range masterListProbes {
		found, serr := client.SearchLists(ctx, probe)
		if serr != nil {
			return nil, serr
		}
		for i := range found {
			hit := found[i]
			if seen[hit.ListID] || !audience.IsStandingMasterList(hit.Name) {
				continue
			}
			seen[hit.ListID] = true
			hits = append(hits, hit)
		}
	}
	sort.SliceStable(hits, func(i, j int) bool { return newerSuppression(&hits[i], &hits[j]) })
	rows = make([]audience.ListRow, 0, len(hits))
	for i := range hits {
		rows = append(rows, listRow(&hits[i]))
	}
	return rows, nil
}

// PlanBrandMaster finds what brand's master would be built from. Writes nothing.
func (x *AudienceExplorer) PlanBrandMaster(ctx context.Context, projectID, brand string) (plan *audience.BrandMasterPlan, err error) {
	if strings.TrimSpace(brand) == "" {
		return nil, fmt.Errorf("%w: a brand master list needs a brand", audience.ErrInvalidRequest)
	}
	client, fromSystem, err := x.builder.client(ctx, projectID)
	if err != nil {
		return nil, err
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()
	return x.planBrandMaster(ctx, client, brand)
}

// planBrandMaster searches strictly: a failed search is an error, never a missing
// member list, because a master built from fewer lists than exist is the wrong gate
// and an existing master missed would be duplicated.
func (x *AudienceExplorer) planBrandMaster(ctx context.Context, client *hubspot.Client, brand string) (*audience.BrandMasterPlan, error) {
	brand = strings.TrimSpace(brand)
	plan := &audience.BrandMasterPlan{Brand: brand, Name: audience.BrandMasterListName(brand, x.now())}
	existing, eerr := x.bestMatchStrict(ctx, client, audience.BrandMasterProbes(brand), func(name string) bool {
		return audience.MatchesBrandMaster(name, brand)
	})
	if eerr != nil {
		return nil, fmt.Errorf("audience brand master: find %s's master list: %w", brand, eerr)
	}
	if existing != nil {
		row := listRow(existing)
		plan.Existing = &row
	}
	for _, component := range audience.BrandMasterComponents(brand) {
		row := audience.BrandMasterComponentRow{Role: component.Role, Required: component.Required}
		if len(component.Probes) > 0 {
			row.Probe = component.Probes[0]
		}
		list, lerr := x.bestMatchStrict(ctx, client, component.Probes, component.Accept)
		if lerr != nil {
			return nil, fmt.Errorf("audience brand master: find the %s list: %w", component.Role, lerr)
		}
		if list != nil {
			found := listRow(list)
			row.List = &found
		}
		plan.Components = append(plan.Components, row)
	}
	return plan, nil
}

// CreateBrandMaster builds brand's master from its member lists. A master the brand
// already has is returned as it is, never duplicated. NOT idempotent past that: an
// unconfirmed create is a *audience.ComposePartialError carrying the name.
func (x *AudienceExplorer) CreateBrandMaster(ctx context.Context, projectID, brand string) (outcome *audience.BrandMasterOutcome, err error) {
	if strings.TrimSpace(brand) == "" {
		return nil, fmt.Errorf("%w: a brand master list needs a brand", audience.ErrInvalidRequest)
	}
	ctx = x.builder.BeginBuild(ctx)
	client, fromSystem, cerr := x.builder.cachedClient(ctx, projectID)
	if cerr != nil {
		return nil, cerr
	}
	defer func() { err = systemScopedHubSpot(err, fromSystem) }()

	plan, perr := x.planBrandMaster(ctx, client, brand)
	if perr != nil {
		return nil, perr
	}
	if plan.Existing != nil {
		return &audience.BrandMasterOutcome{List: *plan.Existing, Plan: *plan}, nil
	}
	if !plan.Ready() {
		return nil, fmt.Errorf("%w: %s has no master list to build from: create %q in HubSpot first (contacts opted in to the brand's email subscriptions)",
			audience.ErrInvalidRequest, plan.Brand, strings.Join(plan.Missing(), ", "))
	}
	filter, ferr := audience.MasterListFilter(plan.ComponentIDs())
	if ferr != nil {
		return nil, ferr
	}
	list, lerr := x.createList(ctx, projectID, plan.Name, filter)
	if lerr != nil {
		if hubspot.IsUnconfirmed(lerr) {
			return nil, &audience.ComposePartialError{
				MasterName: plan.Name,
				Err:        fmt.Errorf("audience brand master: create list: %w", lerr),
			}
		}
		return nil, fmt.Errorf("audience brand master: create list: %w", lerr)
	}
	slog.InfoContext(ctx, "brand master list created", "list_id", list.ListID, "brand", plan.Brand, "members", len(plan.ComponentIDs()))
	return &audience.BrandMasterOutcome{List: list.ListRow, Created: true, Plan: *plan}, nil
}
