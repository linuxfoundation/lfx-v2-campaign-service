// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// metaTargetingProbe is a change to one member that restricts who is reached. metaTargetingNotEditable
// asks the update's own rules about it; the value is never sent and never shown.
type metaTargetingProbe struct {
	member string
	geo    bool
	u      meta.TargetingUpdate
}

func metaTargetingProbes() []metaTargetingProbe {
	ageMin, ageMax, advantage := 25, 54, true
	one := []string{"1"}
	return []metaTargetingProbe{
		{member: "age_min", u: meta.TargetingUpdate{AgeMin: &ageMin}},
		{member: "age_max", u: meta.TargetingUpdate{AgeMax: &ageMax}},
		{member: "genders", u: meta.TargetingUpdate{Genders: []string{"female"}}},
		{member: "custom_audiences", u: meta.TargetingUpdate{CustomAudiences: one}},
		{member: "excluded_custom_audiences", u: meta.TargetingUpdate{ExcludedCustomAudiences: one}},
		{member: "advantage_audience", u: meta.TargetingUpdate{AdvantageAudience: &advantage}},
		{member: "locales", u: meta.TargetingUpdate{Locales: []int{1}}},
		{member: "interests", u: meta.TargetingUpdate{Interests: one}},
		{member: "behaviors", u: meta.TargetingUpdate{Behaviors: one}},
		{member: "work_positions", u: meta.TargetingUpdate{WorkPositions: one}},
		{member: "countries", geo: true, u: meta.TargetingUpdate{Countries: []string{"US"}}},
		{member: "regions", geo: true, u: meta.TargetingUpdate{Regions: one}},
		{member: "cities", geo: true, u: meta.TargetingUpdate{Cities: one}},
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
// A member the update would refuse to change is listed with why (metaTargetingNotEditable). A rule that
// depends on the new value is the update's to judge.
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
		s.NotEditable = metaTargetingNotEditable(campaign, t, current, held, len(categories) > 0, probes)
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

// metaTargetingNotEditable maps each member whose change the update would refuse whatever its new value
// to why, by asking the update's own checks in its order.
func metaTargetingNotEditable(campaign *model.Campaign, t *metaAdSetTarget, current *meta.AdSetTargeting, held meta.HeldTargeting, specialAds bool, probes []metaTargetingProbe) map[string]string {
	out := map[string]string{}
	unreadable := map[string]bool{}
	for _, m := range held.Unreadable {
		unreadable[m] = true
	}
	closed, _ := metaClosedStatus(t.settings, "targeting")
	for _, p := range probes {
		if closed != "" {
			out[p.member] = closed
			continue
		}
		err := metaTargetingUpdateGates(p.u)
		if err == nil && p.geo {
			err = checkMetaCallTargetingUpdate(campaign, &model.MetaTargetingChange{Countries: p.u.Countries, Regions: p.u.Regions, Cities: p.u.Cities})
		}
		if err == nil && specialAds {
			err = checkMetaSpecialAdCategoryUpdate(p.u, p.geo)
		}
		if err == nil {
			planErr := current.Accepts(p.u)
			if planErr == nil && unreadable[p.member] {
				planErr = meta.ErrTargetingUnreadable
			}
			if planErr != nil {
				err = metaTargetingFailure(planErr)
			}
		}
		if err != nil {
			out[p.member] = metaTargetingReason(err)
		}
	}
	return out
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
