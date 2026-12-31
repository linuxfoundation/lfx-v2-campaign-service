// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

const opMetaTargetingRead = "read meta campaign targeting"

func metaTargetingUnreadable(reason string, cause error) error {
	return &unwritableTargetingError{reason: reason, err: fmt.Errorf("%s: %w: %w", opMetaTargetingRead, cause, domain.ErrTargetingUnwritable)}
}

// metaTargetingProbe is two changes to one member: set restricts who is reached, clear lifts the
// member's restriction. metaTargetingEditability asks the update's own rules about both; neither value
// is ever sent or shown.
type metaTargetingProbe struct {
	member     string
	geo        bool
	set, clear meta.TargetingUpdate
}

func metaTargetingProbes() []metaTargetingProbe {
	ageMin, ageMax, on := 25, 54, true
	lowest, highest, off := meta.MinTargetAge, meta.MaxTargetAge, false
	one, none := []string{"1"}, []string{}
	return []metaTargetingProbe{
		{member: "age_min", set: meta.TargetingUpdate{AgeMin: &ageMin}, clear: meta.TargetingUpdate{AgeMin: &lowest}},
		{member: "age_max", set: meta.TargetingUpdate{AgeMax: &ageMax}, clear: meta.TargetingUpdate{AgeMax: &highest}},
		{member: "genders", set: meta.TargetingUpdate{Genders: []string{"female"}}, clear: meta.TargetingUpdate{Genders: none}},
		{member: "custom_audiences", set: meta.TargetingUpdate{CustomAudiences: one}, clear: meta.TargetingUpdate{CustomAudiences: none}},
		{member: "excluded_custom_audiences", set: meta.TargetingUpdate{ExcludedCustomAudiences: one}, clear: meta.TargetingUpdate{ExcludedCustomAudiences: none}},
		{member: "advantage_audience", set: meta.TargetingUpdate{AdvantageAudience: &on}, clear: meta.TargetingUpdate{AdvantageAudience: &off}},
		{member: "locales", set: meta.TargetingUpdate{Locales: []int{1}}, clear: meta.TargetingUpdate{Locales: []int{}}},
		{member: "interests", set: meta.TargetingUpdate{Interests: one}, clear: meta.TargetingUpdate{Interests: none}},
		{member: "behaviors", set: meta.TargetingUpdate{Behaviors: one}, clear: meta.TargetingUpdate{Behaviors: none}},
		{member: "work_positions", set: meta.TargetingUpdate{WorkPositions: one}, clear: meta.TargetingUpdate{WorkPositions: none}},
		{member: "countries", geo: true, set: meta.TargetingUpdate{Countries: []string{"US"}}, clear: meta.TargetingUpdate{Countries: none}},
		{member: "regions", geo: true, set: meta.TargetingUpdate{Regions: one}, clear: meta.TargetingUpdate{Regions: none}},
		{member: "cities", geo: true, set: meta.TargetingUpdate{Cities: one}, clear: meta.TargetingUpdate{Cities: none}},
	}
}

// ReadTargeting implements service.TargetingReader for Meta (#1248): the members
// update-campaign-targeting's meta_targeting writes (WriteTargeting), as each ad set this service created
// for the campaign holds them, so the editor opens on what Meta serves.
//
// STRICTLY READ-ONLY: one GET of the campaign's special ad categories and, per recorded ad set (at most
// meta.MaxAdSets), the campaign, the ad set and its targeting. Nothing is written upstream or to the row.
//
// GUARDS are the update's: META_TARGETING_UPDATE_ENABLED (400 while off, before any credential is
// resolved: the read exists only to feed that update), then openMetaAdSets' identity checks (409). A
// targeting that is no object at all is a 409.
//
// A member the update would refuse to change, or only let be cleared, is listed with why
// (metaTargetingEditability). Any other rule that depends on the new value is the update's to judge.
func (d *MetaDispatcher) ReadTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignTargetingReadback, error) {
	if !metaTargetingUpdateEnabled() {
		return nil, &rejectedTargetingError{
			reason: fmt.Sprintf("Meta targeting updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it, or view the targeting in Meta Ads Manager",
				constants.EnvMetaTargetingUpdateEnabled),
			err: fmt.Errorf("%s: deployment gate off: %w", opMetaTargetingRead, domain.ErrTargetingRejected),
		}
	}
	targets, err := d.openMetaAdSets(ctx, projectID, platform, campaign, metaAdSetEdit{
		op: opMetaTargetingRead, what: "targeting", every: true, refuse: metaTargetingUnreadable,
	})
	if err != nil {
		return nil, err
	}
	categories, _, err := targets[0].client.SpecialAdCategoryOf(ctx, campaign.PlatformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", opMetaTargetingRead, err)
	}

	out := &model.CampaignTargetingReadback{PlatformCampaignID: campaign.PlatformCampaignID, Meta: &model.MetaTargetingReadback{}}
	probes, names := metaTargetingProbes(), metaRecordedAdSetNames(campaign)
	for _, t := range targets {
		current, err := t.client.GetAdSetTargeting(ctx, t.adSetID)
		if errors.Is(err, meta.ErrTargetingUnreadable) {
			return nil, metaTargetingUnreadable("Meta reports the targeting of ad set "+t.adSetID+" in a form this service cannot read; view it in Meta Ads Manager", err)
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", opMetaTargetingRead, err)
		}
		held := current.Held()
		s := metaAdSetTargetingReadback(t.adSetID, held)
		s.Name = names[t.adSetID]
		s.NotEditable, s.ClearOnly = metaTargetingEditability(campaign, t, current, held, len(categories) > 0, probes)
		if len(s.NotEditable) < len(probes) {
			out.Editable = true
		}
		out.Meta.AdSets = append(out.Meta.AdSets, s)
	}
	if !out.Editable {
		out.NotEditableReason = "no part of this campaign's Meta targeting can be changed here; not_editable_reasons on each ad set says why"
	}
	return out, nil
}

// metaTargetingEditability asks the update's own checks, in its order, about each member. notEditable
// holds those whose change is refused either way, clearOnly those that can still be cleared but not
// given a restricting value, each with why. A member held in a shape this service cannot show is
// notEditable too, although the update might replace it: the editor could not say what it replaces.
func metaTargetingEditability(campaign *model.Campaign, t *metaAdSetTarget, current *meta.AdSetTargeting, held meta.HeldTargeting, specialAds bool, probes []metaTargetingProbe) (notEditable, clearOnly map[string]string) {
	notEditable, clearOnly = map[string]string{}, map[string]string{}
	closed, _ := metaClosedStatus(t.settings, "targeting")
	refusal := func(p metaTargetingProbe, u meta.TargetingUpdate) error {
		if err := metaTargetingUpdateGates(u); err != nil {
			return err
		}
		if p.geo {
			if err := checkMetaCallTargetingUpdate(campaign, &model.MetaTargetingChange{Countries: u.Countries, Regions: u.Regions, Cities: u.Cities}); err != nil {
				return err
			}
		}
		if specialAds {
			if err := checkMetaSpecialAdCategoryUpdate(u, p.geo); err != nil {
				return err
			}
		}
		if err := current.Accepts(u); err != nil {
			return metaTargetingFailure(err)
		}
		return nil
	}
	for _, p := range probes {
		if closed != "" {
			notEditable[p.member] = closed
			continue
		}
		if slices.Contains(held.Unreadable, p.member) {
			notEditable[p.member] = metaTargetingReason(metaTargetingFailure(meta.ErrTargetingUnreadable))
			continue
		}
		err := refusal(p, p.set)
		if err == nil {
			continue
		}
		if refusal(p, p.clear) == nil {
			clearOnly[p.member] = metaTargetingReason(err)
		} else {
			notEditable[p.member] = metaTargetingReason(err)
		}
	}
	return notEditable, clearOnly
}

// metaRecordedAdSetNames is the name each of several ad sets was created with (#1161), by id. A campaign
// with one ad set records none.
func metaRecordedAdSetNames(campaign *model.Campaign) map[string]string {
	var result meta.CampaignResult
	// Best effort: a result that does not decode names nothing.
	_ = json.Unmarshal(campaign.Result, &result)
	names := make(map[string]string, len(result.AdSets))
	for _, s := range result.AdSets {
		names[s.AdSetID] = strings.TrimSpace(s.Name)
	}
	return names
}

// metaTargetingReason is the service-authored sentence a refusal of the update carries.
func metaTargetingReason(err error) string {
	var rejected *rejectedTargetingError
	var unwritable *unwritableTargetingError
	switch {
	case errors.As(err, &rejected):
		return rejected.reason
	case errors.As(err, &unwritable):
		return unwritable.reason
	}
	return "this cannot be changed here; change it in Meta Ads Manager"
}

func metaAdSetTargetingReadback(adSetID string, h meta.HeldTargeting) model.MetaAdSetTargetingReadback {
	refs := func(in []meta.TargetingRef) []model.MetaTargetingRef {
		out := make([]model.MetaTargetingRef, len(in))
		for i, r := range in {
			out[i] = model.MetaTargetingRef{ID: r.ID, Name: r.Name}
		}
		return out
	}
	return model.MetaAdSetTargetingReadback{
		AdSetID: adSetID, AgeMin: h.AgeMin, AgeMax: h.AgeMax, Genders: h.Genders,
		CustomAudiences: refs(h.CustomAudiences), ExcludedCustomAudiences: refs(h.ExcludedCustomAudiences),
		AdvantageAudience: h.AdvantageAudience, Locales: h.Locales,
		Interests: refs(h.Interests), Behaviors: refs(h.Behaviors), WorkPositions: refs(h.WorkPositions),
		Countries: h.Countries, Regions: refs(h.Regions), Cities: refs(h.Cities),
	}
}
