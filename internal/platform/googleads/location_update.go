// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"
)

// Live location change (C18 / G30, #1060): read a campaign's location criteria, and set its
// targeted (and optionally its excluded) locations to a new list in ONE campaignCriteria:mutate
// that removes what is no longer wanted and creates what is new. The entries are the create
// path's (resolveGeoList in geo.go): ISO country codes from the map or numeric geo target
// constant ids, at most maxGeoTargets per list, and never one location both targeted and
// excluded. Language, proximity (radius) and every other criterion are left as they are.
//
// Only the channels whose create attaches locations to the CAMPAIGN are changed here: Search,
// Display, Performance Max and Video. Demand Gen keeps them on each ad group (geo.go's central
// warning), so it is refused by name.

// ErrLocationsRefused marks a location campaignCriteria:mutate Google DEFINITELY refused: the
// batch is atomic, so nothing was changed. Google's own error codes are not surfaced.
var ErrLocationsRefused = errors.New("google ads refused the campaign location change")

const (
	criterionTypeLocation  = "LOCATION"
	criterionTypeProximity = "PROXIMITY"
)

// LocationCriterion is one location criterion a campaign holds.
type LocationCriterion struct {
	// CriterionID is campaign_criterion.criterion_id.
	CriterionID string
	// GeoTargetConstant is the geo target constant id (the trailing segment of
	// geoTargetConstants/{id}).
	GeoTargetConstant string
	// Negative is true for an exclusion.
	Negative bool
	// Status is campaign_criterion.status (ENABLED, PAUSED); never REMOVED.
	Status string
}

// Disabled returns the location criteria that are not ENABLED. A paused location bounds
// nothing and a paused exclusion excludes nothing, so the change refuses to plan around them.
func (s *LocationState) Disabled() []LocationCriterion {
	var out []LocationCriterion
	if s == nil {
		return out
	}
	for _, l := range s.Locations {
		if l.Status != StatusEnabled {
			out = append(out, l)
		}
	}
	return out
}

// LocationState is a campaign's location targeting as Google reports it.
type LocationState struct {
	// Locations are the LOCATION criteria, targeted and excluded, sorted by geo target constant.
	Locations []LocationCriterion
	// ProximityCount is how many ENABLED, targeted (not negative) radius (PROXIMITY) criteria the
	// campaign holds; they are
	// never changed here, but one keeps the campaign bounded.
	ProximityCount int
}

// Targeted returns the targeted geo target constant ids, sorted. Never nil.
func (s *LocationState) Targeted() []string { return s.ids(false) }

// Excluded returns the excluded geo target constant ids, sorted. Never nil.
func (s *LocationState) Excluded() []string { return s.ids(true) }

func (s *LocationState) ids(negative bool) []string {
	out := []string{}
	if s == nil {
		return out
	}
	for _, l := range s.Locations {
		if l.Negative == negative {
			out = append(out, l.GeoTargetConstant)
		}
	}
	sort.Strings(out)
	return out
}

// LocationsOnAdGroup reports whether this advertising_channel_type keeps its locations on each
// ad group (Demand Gen), which the live location change does not edit.
func LocationsOnAdGroup(channelType string) bool { return channelType == advertisingChannelDemandGen }

// LocationEditableChannel reports whether the live location change handles this
// advertising_channel_type: the channels whose create attaches locations to the campaign.
func LocationEditableChannel(channelType string) bool {
	switch channelType {
	case advertisingChannelSearch, advertisingChannelDisplay, advertisingChannelPerformanceMax, advertisingChannelVideo:
		return true
	}
	return false
}

// gaqlLocationRow is one row of the location criteria read.
type gaqlLocationRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	CampaignCriterion struct {
		CriterionID string `json:"criterionId"`
		Type        string `json:"type"`
		Status      string `json:"status"`
		Negative    bool   `json:"negative"`
		Location    *struct {
			GeoTargetConstant string `json:"geoTargetConstant"`
		} `json:"location"`
	} `json:"campaignCriterion"`
}

// locationQueryFields is the SELECT list of ListCampaignLocations. VERSION-SCOPED to
// googleAdsAPIVersion (v26): every field is the one display_resume.go already reads.
const locationQueryFields = "campaign.id, campaign_criterion.criterion_id, campaign_criterion.type, " +
	"campaign_criterion.status, campaign_criterion.negative, campaign_criterion.location.geo_target_constant"

// ListCampaignLocations reads a campaign's location and proximity criteria. A pure read. Every
// filter in the query is re-checked on each row, and a row this client cannot vouch for (another
// campaign, another type, a malformed id or constant, a repeated location) fails the whole read:
// a location read as absent would be created again (and fail the atomic batch), and one read as
// present would never be removed.
func (c *Client) ListCampaignLocations(ctx context.Context, campaignID string) (*LocationState, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT " + locationQueryFields + " FROM campaign_criterion WHERE campaign.id = " + campaignID +
		" AND campaign_criterion.type IN ('" + criterionTypeLocation + "', '" + criterionTypeProximity + "')" +
		" AND campaign_criterion.status != '" + StatusRemoved + "'"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads campaign locations: %w", err)
	}
	st := &LocationState{Locations: []LocationCriterion{}}
	seen := map[string]bool{}
	for i, raw := range rows {
		if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
			return nil, fmt.Errorf("google-ads campaign locations: row %d for campaign %s cannot be decoded intact; refusing to trust it", i, campaignID)
		}
		var row gaqlLocationRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, fmt.Errorf("google-ads campaign locations: decode row %d: %w", i, uErr)
		}
		cr := row.CampaignCriterion
		switch {
		case row.Campaign.ID != campaignID:
			return nil, fmt.Errorf("google-ads campaign locations: row %d reports campaign %q, not %s; refusing to trust this response", i, capForError(row.Campaign.ID), campaignID)
		case canonicalCampaignID(cr.CriterionID) == "":
			return nil, fmt.Errorf("google-ads campaign locations: row %d for campaign %s carries an unusable criterion id; refusing to trust this response", i, campaignID)
		case cr.Status == "" || cr.Status == StatusRemoved:
			return nil, fmt.Errorf("google-ads campaign locations: row %d for campaign %s reports status %q; refusing to trust this response", i, campaignID, capForError(cr.Status))
		}
		switch cr.Type {
		case criterionTypeProximity:
			// Only an ENABLED, targeted radius bounds where the campaign serves: an excluded one
			// (negative) bounds nothing, as an excluded location does not.
			if cr.Status == StatusEnabled && !cr.Negative {
				st.ProximityCount++
			}
			continue
		case criterionTypeLocation:
		default:
			return nil, fmt.Errorf("google-ads campaign locations: row %d for campaign %s is a %q criterion; refusing to trust this response", i, campaignID, capForError(cr.Type))
		}
		if cr.Location == nil {
			return nil, fmt.Errorf("google-ads campaign locations: location row %d for campaign %s carries no geo target constant; refusing to trust this response", i, campaignID)
		}
		geo := strings.TrimPrefix(cr.Location.GeoTargetConstant, "geoTargetConstants/")
		if geo == cr.Location.GeoTargetConstant || canonicalCampaignID(geo) == "" {
			return nil, fmt.Errorf("google-ads campaign locations: location row %d for campaign %s names %q, not a geo target constant; refusing to trust this response", i, campaignID, capForError(cr.Location.GeoTargetConstant))
		}
		// Google holds one criterion per location and polarity; a repeat (or the same place
		// both targeted and excluded) cannot be diffed safely.
		if seen[geo] {
			return nil, fmt.Errorf("google-ads campaign locations: campaign %s reports location %s twice; refusing to trust this response", campaignID, geo)
		}
		seen[geo] = true
		st.Locations = append(st.Locations, LocationCriterion{CriterionID: cr.CriterionID, GeoTargetConstant: geo, Negative: cr.Negative, Status: cr.Status})
	}
	sort.Slice(st.Locations, func(a, b int) bool { return st.Locations[a].GeoTargetConstant < st.Locations[b].GeoTargetConstant })
	return st, nil
}

// LocationPlan is a validated live location change: the criteria to remove and to create.
type LocationPlan struct {
	// remove are the criterion ids to remove, sorted.
	remove []string
	// addTargeted and addExcluded are the geo target constant ids to create, in caller order.
	addTargeted []string
	addExcluded []string
	// wantTargeted and wantExcluded are the full sets after the change, sorted.
	wantTargeted []string
	wantExcluded []string
}

// Removed is how many criteria the plan removes.
func (p LocationPlan) Removed() int { return len(p.remove) }

// Added is how many criteria the plan creates.
func (p LocationPlan) Added() int { return len(p.addTargeted) + len(p.addExcluded) }

// Empty reports whether the campaign already targets exactly as asked.
func (p LocationPlan) Empty() bool { return p.Removed() == 0 && p.Added() == 0 }

// WantTargeted is the targeted set after the change, sorted.
func (p LocationPlan) WantTargeted() []string { return append([]string{}, p.wantTargeted...) }

// WantExcluded is the excluded set after the change, sorted.
func (p LocationPlan) WantExcluded() []string { return append([]string{}, p.wantExcluded...) }

// Matches reports whether a re-read shows exactly the planned locations, every one ENABLED.
func (p LocationPlan) Matches(st *LocationState) bool {
	return st != nil && len(st.Disabled()) == 0 && equalStrings(st.Targeted(), p.wantTargeted) && equalStrings(st.Excluded(), p.wantExcluded)
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// PlanLocationChange validates a live change against the create path's geo rules and diffs it
// against the current state. targeted is the full new targeted list. excluded is the full new
// excluded list when keepExcluded is false; when it is true the current exclusions are kept and
// excluded must be empty. The returned error's text is service-authored and safe to return to a
// caller.
//
// Refused: a channel this change does not handle (Demand Gen by name), and a result with no
// targeted location and no radius target, which would let the campaign serve worldwide.
func PlanLocationChange(channelType string, current *LocationState, targeted, excluded []string, keepExcluded bool) (LocationPlan, error) {
	if LocationsOnAdGroup(channelType) {
		return LocationPlan{}, errors.New("google-ads: Demand Gen campaigns keep their locations on each ad group, which this change does not edit yet; change them in Google Ads")
	}
	kind, ok := campaignKindForChannel(channelType)
	if !ok || !LocationEditableChannel(channelType) {
		return LocationPlan{}, fmt.Errorf("google-ads: this client does not change the locations of a %q campaign", capForError(channelType))
	}
	if current == nil {
		return LocationPlan{}, errors.New("google-ads: the campaign's current locations were not read")
	}
	if off := current.Disabled(); len(off) > 0 {
		return LocationPlan{}, fmt.Errorf("google-ads: the campaign has a location criterion that is not enabled (geo target constant %s is %s); enable or remove it in Google Ads first", off[0].GeoTargetConstant, capForError(off[0].Status))
	}
	if keepExcluded {
		if len(excluded) > 0 {
			return LocationPlan{}, errors.New("google-ads: excluded locations were both given and kept")
		}
		excluded = current.Excluded()
	}
	geo, err := validateGeoPlan(kind, CampaignInput{GeoTargets: targeted, ExcludedGeoTargets: excluded})
	if err != nil {
		if keepExcluded {
			// The kept exclusions went through the same rules, so say a clash or a cap may be
			// with the campaign's CURRENT exclusions, which the caller did not send.
			return LocationPlan{}, fmt.Errorf("%w (the campaign's current exclusions were kept; send excluded_geo_targets to change them)", err)
		}
		return LocationPlan{}, err
	}
	if len(geo.included) == 0 && current.ProximityCount == 0 {
		return LocationPlan{}, errors.New("google-ads: the change would leave the campaign with no location, so it could serve worldwide; name at least one location to target")
	}
	want := make(map[string]bool, len(geo.included)+len(geo.excluded)) // geo id -> negative
	for _, id := range geo.included {
		want[id] = false
	}
	for _, id := range geo.excluded {
		want[id] = true
	}
	have := make(map[string]bool, len(current.Locations))
	plan := LocationPlan{remove: []string{}}
	for _, l := range current.Locations {
		have[l.GeoTargetConstant] = l.Negative
		if neg, kept := want[l.GeoTargetConstant]; !kept || neg != l.Negative {
			// Gone, or moved between targeted and excluded: the old criterion is removed (a
			// flip is a remove of one polarity and a create of the other).
			plan.remove = append(plan.remove, l.CriterionID)
		}
	}
	sort.Strings(plan.remove)
	for _, id := range geo.included {
		if neg, held := have[id]; !held || neg {
			plan.addTargeted = append(plan.addTargeted, id)
		}
	}
	for _, id := range geo.excluded {
		if neg, held := have[id]; !held || !neg {
			plan.addExcluded = append(plan.addExcluded, id)
		}
	}
	plan.wantTargeted = append([]string{}, geo.included...)
	plan.wantExcluded = append([]string{}, geo.excluded...)
	sort.Strings(plan.wantTargeted)
	sort.Strings(plan.wantExcluded)
	return plan, nil
}

// UpdateCampaignLocations applies plan in ONE atomic campaignCriteria:mutate (partialFailure
// off): every remove first, then every create, so a location moving between targeted and
// excluded frees its criterion before the other polarity is created. Sent once: a create is not
// idempotent, so a 429 is never retried. The caller has read the campaign's locations on this
// connection and planned against them.
//
// Errors: a definite refusal wraps ErrLocationsRefused (nothing changed); a failure that may
// have been applied, or a 2xx that does not name each operation's criterion, is UNCONFIRMED
// (IsOutcomeUnconfirmed); nothing sent is NotAttempted.
//
// NOT probed live (#1060): the payload is the create path's location criterion plus the
// negative keyword removal's remove, and the deployment gate stays off until a validateOnly
// probe on a paused campaign passes. The dispatcher re-reads the locations after this call.
func (c *Client) UpdateCampaignLocations(ctx context.Context, campaignID string, plan LocationPlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if plan.Empty() {
		return nil
	}
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	criterionPrefix := "customers/" + c.account.CustomerID + "/campaignCriteria/" + campaignID + "~"
	ops := make([]negativeEditOperation, 0, plan.Removed()+plan.Added())
	removed := make([]string, 0, plan.Removed())
	for _, id := range plan.remove {
		if canonicalCampaignID(id) == "" {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: criterion id %q is not the base-10 spelling of a positive integer", capForError(id))}
		}
		removed = append(removed, criterionPrefix+id)
		ops = append(ops, negativeEditOperation{Remove: criterionPrefix + id})
	}
	for _, id := range plan.addTargeted {
		ops = append(ops, negativeEditOperation{Create: campaignCriterionCreate{
			Campaign: campaignResource,
			Location: &locationInfo{GeoTargetConstant: geoTargetResource(id)},
		}})
	}
	for _, id := range plan.addExcluded {
		ops = append(ops, negativeEditOperation{Create: campaignCriterionCreate{
			Campaign: campaignResource,
			Negative: true,
			Location: &locationInfo{GeoTargetConstant: geoTargetResource(id)},
		}})
	}
	err := c.sendNegativeEdit(ctx, "campaignCriteria:mutate", "location change", campaignID, ops,
		func(i int, resourceName string) bool {
			if i < len(removed) {
				return resourceName == removed[i]
			}
			// A created criterion's id is Google's to assign; it must be a criterion of this
			// campaign under this customer.
			returnedCampaignID, critID := c.campaignCriterionID(resourceName)
			return returnedCampaignID == campaignID && critID != ""
		})
	if err == nil || IsOutcomeUnconfirmed(err) {
		return err
	}
	var na interface{ NotAttempted() bool }
	if errors.As(err, &na) && na.NotAttempted() {
		return err
	}
	var ae *apiError
	if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && !onlyConcurrentModification(ae.ErrorCodes) {
		return fmt.Errorf("%w: %w", ErrLocationsRefused, err)
	}
	return err
}
