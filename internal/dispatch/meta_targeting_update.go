// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const opMetaTargetingUpdate = "write meta campaign targeting"

// metaTargetingUpdateEnabled reports whether this deployment opted in to the Meta targeting lever
// (#981). Read per call so it flips without a rebuild. Off by default: no targeting update has been
// sent to a live Meta ad account.
func metaTargetingUpdateEnabled() bool {
	return os.Getenv(constants.EnvMetaTargetingUpdateEnabled) == "true"
}

// metaTargetingRejected is a 400: the request is refused, Meta unchanged. metaTargetingUnwritable is
// a 409: the campaign's state refuses it. reason is a service-authored sentence in both.
func metaTargetingRejected(reason string, cause error) error {
	return &rejectedTargetingError{reason: reason, err: fmt.Errorf("%s: %w: %w", opMetaTargetingUpdate, cause, domain.ErrTargetingRejected)}
}

func metaTargetingUnwritable(reason string, cause error) error {
	return &unwritableTargetingError{reason: reason, err: fmt.Errorf("%s: %w: %w", opMetaTargetingUpdate, cause, domain.ErrTargetingUnwritable)}
}

// metaUpdateWording turns the create's refusal sentences into the update's: the request members'
// names, and "changed" for "created".
var metaUpdateWording = strings.NewReplacer(
	"metaConfig.targeting: ", "", "meta targeting: ", "", domain.ErrCreateConfigInvalid.Error()+": ", "",
	"nothing was created", "nothing was changed",
	"so dsaBeneficiary and dsaPayor are required", "and this ad set has no DSA beneficiary and payor; add them in Meta Ads Manager first",
	"excludedCustomAudiences", "excluded_custom_audiences", "customAudiences", "custom_audiences",
	"advantageAudience", "advantage_audience", "ageMin", "age_min", "ageMax", "age_max", "workPositions", "work_positions",
	"targeting.regions", "regions", "geoTargets", "countries",
)

// WriteTargeting implements service.TargetingWriter for Meta (#981): it replaces the audience
// members change.Meta names on the ad set this service created for the campaign, or on the one of
// several that change.Meta.AdSetID names (#1163). Every rule is judged on that ad set's own targeting.
//
// Meta replaces an ad set's whole targeting object on every update, so the ad set's current
// targeting is read first and every member the request does not name (placements, devices, operating
// systems, brand safety, anything set in Ads Manager) goes back as read. On Graph v27.0 the Instagram
// Explore feed is the exception (#1223): it is left out, and refused as the only Instagram position.
//
// GUARDS, all before the write: the gate, the flags create gates each member behind, and create's
// rules (400); openMetaAdSet's identity checks; the campaign and the ad set reported and neither
// DELETED nor ARCHIVED (409); a targeting this service can replace without losing something (409);
// the rules on the RESULT (meta.PlanTargetingUpdate) and the create's read-only lookups
// (meta.CheckPlannedTargeting) (400).
//
// A targeting the ad set already has is recorded without a write and without the status rule, the
// special ad category's rules or the lookups, so a retry after a confirmed change whose row update failed reconciles.
//
// ONE POST, targeting only, never retried in-call. Meta's definite refusal is a 400 with nothing
// changed; an unconfirmed outcome is a 503.
func (d *MetaDispatcher) WriteTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.TargetingChange) error {
	if !metaTargetingUpdateEnabled() {
		return metaTargetingRejected(fmt.Sprintf("Meta targeting updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it, or change the targeting in Meta Ads Manager",
			constants.EnvMetaTargetingUpdateEnabled), errors.New("deployment gate off"))
	}
	if change.Meta == nil {
		return metaTargetingRejected("a Meta campaign's targeting is changed with meta_targeting, not targeting, geo_targets or reddit_targeting",
			errors.New("no meta_targeting"))
	}
	req := metaTargetingRequest(change.Meta)
	if req.IsZero() {
		return metaTargetingRejected("meta_targeting names nothing to change", errors.New("empty meta_targeting"))
	}
	if err := metaTargetingUpdateGates(req); err != nil {
		return err
	}
	req, err := meta.NormalizeTargetingUpdate(req)
	if err != nil {
		return metaTargetingFailure(err)
	}
	if err := checkMetaCallTargetingUpdate(campaign, change.Meta); err != nil {
		return err
	}
	target, err := d.openMetaAdSet(ctx, projectID, platform, campaign, metaAdSetEdit{
		op: opMetaTargetingUpdate, what: "targeting", adSetID: change.Meta.AdSetID, refuse: metaTargetingUnwritable,
	})
	if err != nil {
		return err
	}
	// A campaign in a special ad category keeps that category's targeting rules (#1029). The category
	// is read from Meta: update-campaign can replace the config snapshot, and a category can be added
	// in Ads Manager.
	categories, categoryCountries, err := target.client.SpecialAdCategoryOf(ctx, campaign.PlatformCampaignID)
	if err != nil {
		return metaTargetingFailure(err)
	}
	current, err := target.client.GetAdSetTargeting(ctx, target.adSetID)
	if err != nil {
		return metaTargetingFailure(err)
	}
	planned, err := meta.PlanTargetingUpdate(current, req)
	if err != nil {
		return metaTargetingFailure(err)
	}
	if !planned.Changed {
		recordMetaTargeting(campaign, target.adSetID, req)
		return nil
	}
	if len(categories) > 0 {
		if err := checkMetaSpecialAdCategoryUpdate(req, planned.LocationsChanged); err != nil {
			return err
		}
	}
	if reason, cause := metaClosedStatus(target.settings, "targeting"); reason != "" {
		return metaTargetingUnwritable(reason, cause)
	}
	if err := target.client.CheckPlannedTargeting(ctx, target.accountID, current, planned, req, categories, categoryCountries); err != nil {
		return metaTargetingFailure(err)
	}

	// The lookups can take many requests, and the write replaces the whole object: read again so a
	// change made in Ads Manager meanwhile is not undone. This narrows the window; Meta offers no
	// conditional write to close it.
	latest, err := target.client.GetAdSetTargeting(ctx, target.adSetID)
	if err != nil {
		return metaTargetingFailure(err)
	}
	if moved, err := latest.Differs(current); err != nil {
		return metaTargetingFailure(err)
	} else if moved {
		return metaTargetingUnwritable("the ad set's targeting was changed on Meta while this change was being checked; nothing was changed — retry",
			errors.New("targeting changed between the read and the write"))
	}

	if err := target.client.UpdateAdSetTargeting(ctx, target.adSetID, planned); err != nil {
		werr := fmt.Errorf("%s for campaign %s: %w", opMetaTargetingUpdate, campaign.PlatformCampaignID, err)
		switch {
		case meta.ClassifyAdSetWrite(err) == meta.AdSetWriteUnconfirmed:
			return &unconfirmedTargetingWriteError{err: werr}
		case errors.Is(err, meta.ErrTargetingRefused):
			return metaTargetingRejected("Meta refused the new targeting for this ad set; nothing was changed", werr)
		}
		return werr
	}
	recordMetaTargeting(campaign, target.adSetID, req)
	return nil
}

// metaTargetingFailure maps a failure before the write: a rule the request breaks is a 400 in the
// update's wording, a targeting this service cannot replace safely a 409, and anything else (a
// failed read) is returned as it is, a 503 with nothing changed.
func metaTargetingFailure(err error) error {
	var refusal *domain.PreflightRefusal
	switch {
	case errors.As(err, &refusal):
		return metaTargetingRejected(metaUpdateWording.Replace(refusal.Error()), err)
	case errors.Is(err, meta.ErrTargetingNarrowed):
		return metaTargetingUnwritable("the ad set's interests, behaviors or work positions are narrowed (a person must match more than one group), so replacing them here could change who it reaches; change them in Meta Ads Manager", err)
	case errors.Is(err, meta.ErrTargetingOtherLocations):
		return metaTargetingUnwritable("the ad set targets postal codes, a radius or another kind of location this endpoint does not change, or it excludes places; change its locations in Meta Ads Manager", err)
	case errors.Is(err, meta.ErrTargetingUnreadable):
		return metaTargetingUnwritable("Meta reports the ad set's targeting in a form this service cannot replace safely; change it in Meta Ads Manager", err)
	}
	return fmt.Errorf("%s: %w", opMetaTargetingUpdate, err)
}

func metaTargetingRequest(c *model.MetaTargetingChange) meta.TargetingUpdate {
	return meta.TargetingUpdate{
		AgeMin: c.AgeMin, AgeMax: c.AgeMax, Genders: c.Genders,
		CustomAudiences: c.CustomAudiences, ExcludedCustomAudiences: c.ExcludedCustomAudiences,
		AdvantageAudience: c.AdvantageAudience, Locales: c.Locales,
		Interests: c.Interests, Behaviors: c.Behaviors, WorkPositions: c.WorkPositions,
		Countries: c.Countries, Regions: c.Regions, Cities: c.Cities,
	}
}

// metaTargetingUpdateGates refuses (400) a member that create admits only behind a flag this
// deployment has not set. Clearing a list needs only the update's own flag.
func metaTargetingUpdateGates(u meta.TargetingUpdate) error {
	for _, g := range []struct {
		member string
		sent   bool
		env    string
	}{
		{"age_min", u.AgeMin != nil, constants.EnvMetaAudienceTargetingEnabled},
		{"age_max", u.AgeMax != nil, constants.EnvMetaAudienceTargetingEnabled},
		{"genders", len(u.Genders) > 0, constants.EnvMetaAudienceTargetingEnabled},
		{"custom_audiences", len(u.CustomAudiences) > 0, constants.EnvMetaAudienceTargetingEnabled},
		{"excluded_custom_audiences", len(u.ExcludedCustomAudiences) > 0, constants.EnvMetaAudienceTargetingEnabled},
		{"advantage_audience", u.AdvantageAudience != nil, constants.EnvMetaAudienceTargetingEnabled},
		{"locales", len(u.Locales) > 0, constants.EnvMetaLocaleTargetingEnabled},
		{"interests", len(u.Interests) > 0, constants.EnvMetaInterestTargetingEnabled},
		{"behaviors", len(u.Behaviors) > 0, constants.EnvMetaBehaviorTargetingEnabled},
		{"work_positions", len(u.WorkPositions) > 0, constants.EnvMetaBehaviorTargetingEnabled},
		{"regions", len(u.Regions) > 0, constants.EnvMetaRegionTargetingEnabled},
		{"cities", len(u.Cities) > 0, constants.EnvMetaRegionTargetingEnabled},
	} {
		if g.sent && os.Getenv(g.env) != "true" {
			return metaTargetingRejected(fmt.Sprintf("meta_targeting.%s is disabled on this deployment (%s is not \"true\")", g.member, g.env),
				fmt.Errorf("%s gate off", g.member))
		}
	}
	return nil
}

// radiusStillCovers reports whether a recorded cityRadius, which stands for every recorded city, is
// still true of cities: an update sends an added city without a radius, and an empty list has none.
func radiusStillCovers(recorded json.RawMessage, cities []string) bool {
	var held []string
	if json.Unmarshal(recorded, &held) != nil || len(cities) == 0 {
		return false
	}
	for _, c := range cities {
		// The snapshot keeps the caller's own strings; create and the update both trim them.
		if !slices.ContainsFunc(held, func(h string) bool { return strings.TrimSpace(h) == strings.TrimSpace(c) }) {
			return false
		}
	}
	return true
}

// recordMetaTargeting records a confirmed targeting on the row's config snapshot in metaConfig's
// keys: geoTargets for the countries, and every other member under targeting. A snapshot that
// cannot be read is left alone. One of several ad sets has them in its own entry of adSets.
func recordMetaTargeting(campaign *model.Campaign, adSetID string, u meta.TargetingUpdate) {
	if metaSeveralAdSets(campaign) {
		recordMetaAdSetTargeting(campaign, adSetID, u)
		return
	}
	fields, ok := snapshotFields(campaign.ConfigSnapshot)
	if !ok || !setMetaTargetingFields(fields, u) {
		return
	}
	if raw, err := jsonMarshalNoEscape(fields); err == nil {
		campaign.ConfigSnapshot = raw
	}
}

// setMetaTargetingFields sets the update's members on fields, metaConfig or one of its adSets entries.
// A recorded cityRadius goes when it no longer holds for every city. False means fields must not be used.
func setMetaTargetingFields(fields map[string]json.RawMessage, u meta.TargetingUpdate) bool {
	targeting := map[string]json.RawMessage{}
	if raw, held := fields["targeting"]; held && (json.Unmarshal(raw, &targeting) != nil || targeting == nil) {
		targeting = map[string]json.RawMessage{}
	}
	if u.Cities != nil && !radiusStillCovers(targeting["cities"], u.Cities) {
		delete(targeting, "cityRadius")
	}
	for _, m := range []struct {
		key  string
		sent bool
		v    any
	}{
		{"ageMin", u.AgeMin != nil, u.AgeMin},
		{"ageMax", u.AgeMax != nil, u.AgeMax},
		{"genders", u.Genders != nil, u.Genders},
		{"customAudiences", u.CustomAudiences != nil, u.CustomAudiences},
		{"excludedCustomAudiences", u.ExcludedCustomAudiences != nil, u.ExcludedCustomAudiences},
		{"advantageAudience", u.AdvantageAudience != nil, u.AdvantageAudience},
		{"locales", u.Locales != nil, u.Locales},
		{"interests", u.Interests != nil, u.Interests},
		{"behaviors", u.Behaviors != nil, u.Behaviors},
		{"workPositions", u.WorkPositions != nil, u.WorkPositions},
		{"regions", u.Regions != nil, u.Regions},
		{"cities", u.Cities != nil, u.Cities},
	} {
		if !m.sent {
			continue
		}
		raw, err := jsonMarshalNoEscape(m.v)
		if err != nil {
			return false
		}
		targeting[m.key] = raw
	}
	if len(targeting) > 0 {
		raw, err := jsonMarshalNoEscape(targeting)
		if err != nil {
			return false
		}
		fields["targeting"] = raw
	}
	if u.Countries != nil {
		raw, err := jsonMarshalNoEscape(u.Countries)
		if err != nil {
			return false
		}
		fields["geoTargets"] = raw
	}
	return true
}
