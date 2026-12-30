// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/redact"
)

// Several ad sets in one campaign (#1161): metaConfig.adSets, each with its own name, budget and
// audience. Every ad set runs the same ads: each creative is made once and carried by one ad per ad set.

// FieldAdSets is the metaConfig field.
const FieldAdSets = "adSets"

// The bounds of metaConfig.adSets. MaxAdSetNameChars is this service's own, well under Meta's.
const (
	MinAdSets         = 2
	MaxAdSets         = 5
	MaxAdSetNameChars = 100
)

// AdSetInput is one metaConfig.adSets entry. Budget is daily or lifetime as lifetimeBudget says;
// GeoTargets and Targeting follow the rules of the campaign-level fields they replace. It is zero when the
// campaign holds the budget (#1205).
type AdSetInput struct {
	Name       string             `json:"name"`
	Budget     float64            `json:"budget,omitempty"`
	GeoTargets []string           `json:"geoTargets,omitempty"`
	Targeting  *AudienceTargeting `json:"targeting,omitempty"`
}

// AdSetResult is one ad set a create with several made. Budget is zero when the campaign holds the budget.
type AdSetResult struct {
	AdSetID string
	Name    string
	Budget  float64
}

// NormalizeAdSets returns in.AdSets with trimmed names, or a refusal: the count, the names, the
// budgets, a campaign-level field the entries replace, and what cannot run in several ad sets. Each
// entry's targeting is checked on its own. No ad sets is nil.
func NormalizeAdSets(in CampaignInput) ([]AdSetInput, error) {
	if len(in.AdSets) == 0 {
		return nil, nil
	}
	if n := len(in.AdSets); n < MinAdSets || n > MaxAdSets {
		return nil, creativeOptionInvalid(FieldAdSets, "holds %d ad sets; send %d to %d, or omit it for one", n, MinAdSets, MaxAdSets)
	}
	for _, r := range []struct {
		set  bool
		name string
	}{
		{in.Budget != 0 && !in.CampaignBudget, "budget"},
		{len(in.GeoTargets) > 0, "geoTargets"},
		{in.Targeting != nil, "targeting"},
	} {
		if r.set {
			return nil, creativeOptionInvalid(r.name, "cannot be combined with adSets; set it on each entry instead")
		}
	}
	format := strings.TrimSpace(in.Format)
	switch {
	case in.DynamicCreative != nil:
		return nil, creativeOptionInvalid(FieldAdSets, "cannot be combined with dynamicCreative")
	case format != "" && !strings.EqualFold(format, FormatSingle):
		return nil, creativeOptionInvalid(FieldAdSets, "needs format %s: a carousel or a boost runs in one ad set", FormatSingle)
	case in.ReconcileByName:
		return nil, domain.PreflightRefusalf("a Meta campaign with several ad sets cannot be reconciled by name")
	}
	out := slices.Clone(in.AdSets)
	seen := make(map[string]int, len(out))
	for i := range out {
		s := &out[i]
		s.Name = strings.TrimSpace(s.Name)
		if s.Name == "" {
			return nil, AdSetEntryError(i+1, creativeOptionInvalid("name", "is required"))
		}
		if n := utf8.RuneCountInString(s.Name); n > MaxAdSetNameChars {
			return nil, AdSetEntryError(i+1, creativeOptionInvalid("name", "is %d characters; at most %d", n, MaxAdSetNameChars))
		}
		if !utf8.ValidString(s.Name) || strings.ContainsFunc(s.Name, func(r rune) bool { return !unicode.IsPrint(r) }) {
			return nil, AdSetEntryError(i+1, creativeOptionInvalid("name", "contains a character that cannot be printed"))
		}
		key := strings.ToLower(s.Name)
		if first, dup := seen[key]; dup {
			return nil, AdSetEntryError(i+1, creativeOptionInvalid("name", "is the same as entry %d's; each ad set needs its own", first))
		}
		seen[key] = i + 1
		if in.CampaignBudget {
			if s.Budget != 0 {
				return nil, AdSetEntryError(i+1, creativeOptionInvalid("budget", "cannot be combined with campaignBudget; the campaign holds one budget for all ad sets"))
			}
			continue
		}
		if math.IsNaN(s.Budget) || math.IsInf(s.Budget, 0) || s.Budget <= 0 {
			return nil, AdSetEntryError(i+1, creativeOptionInvalid("budget", "must be a positive number"))
		}
	}
	return out, nil
}

// adSetEntryError re-addresses an error to its adSets entry, keeping it as the cause.
type adSetEntryError struct {
	msg   string
	cause error
}

func (e *adSetEntryError) Error() string { return e.msg }
func (e *adSetEntryError) Unwrap() error { return e.cause }

// AdSetEntryError names the adSets entry (1-based) an error is about. It keeps the error's kind: a
// preflight refusal stays one, and so does a budget or bid amount refusal. Entry 0 is a campaign's only
// ad set, whose errors are returned unchanged.
func AdSetEntryError(entry int, err error) error {
	if err == nil || entry == 0 {
		return err
	}
	address := fmt.Sprintf("metaConfig.%s entry %d: ", FieldAdSets, entry)
	if msg, ok := BidAmountReason(err); ok {
		return &bidAmountError{msg: address + msg}
	}
	if msg, ok := BudgetAmountReason(err); ok {
		return &budgetAmountError{msg: address + msg}
	}
	var refusal *domain.PreflightRefusal
	isRefusal := errors.As(err, &refusal)
	msg := err.Error()
	if isRefusal {
		msg = refusal.OperatorMessage()
	}
	lead := ""
	if errors.Is(err, domain.ErrCreateConfigInvalid) {
		lead = domain.ErrCreateConfigInvalid.Error() + ": "
		msg = strings.TrimPrefix(msg, lead)
	}
	msg = strings.TrimPrefix(strings.TrimPrefix(msg, "metaConfig."), "metaConfig: ")
	var out error = &adSetEntryError{msg: lead + address + msg, cause: err}
	if isRefusal {
		out = domain.WrapPreflightRefusal(out)
	}
	return out
}

// adSetPlan is one ad set a create will make, with what its checks worked out. A campaign's only ad
// set is entry 0, so every per-ad-set check is one loop for both kinds of create.
type adSetPlan struct {
	entry      int
	name       string // "" for entry 0, whose name the create composes
	budget     float64
	geoTargets []string
	targeting  *AudienceTargeting

	audience                               *AudienceTargeting
	geoCountries, droppedGeos, skippedGeos []string
	geoParents                             []string
	budgetMinor                            int64
}

func (p *adSetPlan) refuse(err error) error { return AdSetEntryError(p.entry, err) }

// newAdSetPlans is the ad sets in asks for. in.AdSets must be NormalizeAdSets's output.
func newAdSetPlans(in CampaignInput) []adSetPlan {
	if len(in.AdSets) == 0 {
		return []adSetPlan{{budget: in.Budget, geoTargets: in.GeoTargets, targeting: in.Targeting}}
	}
	plans := make([]adSetPlan, len(in.AdSets))
	for i, s := range in.AdSets {
		plans[i] = adSetPlan{entry: i + 1, name: s.Name, budget: s.Budget, geoTargets: s.GeoTargets, targeting: s.Targeting}
	}
	return plans
}

// plansGeo is the countries the campaign targets: each ad set's whole countries, in order and once.
// withParents adds the parent countries of an ad set that targets no whole country.
func plansGeo(plans []adSetPlan, withParents bool) []string {
	var out []string
	for _, p := range plans {
		geo := p.geoCountries
		if len(geo) == 0 && withParents {
			geo = p.geoParents
		}
		if len(plans) == 1 {
			return geo
		}
		for _, cc := range geo {
			if !slices.Contains(out, cc) {
				out = append(out, cc)
			}
		}
	}
	return out
}

// checkPlanReads is checkTargetingReads for every planned ad set, before the first write. What all ad
// sets share is read once, and the special ad category countries cover the targets of all of them,
// since Meta takes the declaration on the campaign. It fills each plan's geoParents.
func (c *Client) checkPlanReads(ctx context.Context, accountID string, plans []adSetPlan, shared targetingReads) (adCategoryCountries []string, err error) {
	reads := func(p *adSetPlan) targetingReads {
		r := shared
		r.audience, r.geoCountries = p.audience, p.geoCountries
		return r
	}
	if len(plans) == 1 {
		plans[0].geoParents, adCategoryCountries, err = c.checkTargetingReads(ctx, accountID, reads(&plans[0]))
		return adCategoryCountries, plans[0].refuse(err)
	}
	for i := range plans {
		if err := c.checkAudienceReads(ctx, accountID, reads(&plans[i])); err != nil {
			return nil, plans[i].refuse(err)
		}
	}
	if err := c.checkSharedReads(ctx, accountID, shared); err != nil {
		return nil, err
	}
	var targeted []string
	for i := range plans {
		p := &plans[i]
		if p.geoParents, err = c.checkGeoLocations(ctx, p.audience, p.geoCountries, shared.dsaDisclosed); err != nil {
			return nil, p.refuse(err)
		}
		targeted = slices.Concat(targeted, p.geoCountries, p.geoParents)
	}
	if len(shared.adCategories) == 0 {
		return shared.adCategoryCountries, nil
	}
	if adCategoryCountries, err = specialAdCategoryCountries(shared.adCategoryCountries, targeted); err != nil {
		return nil, err
	}
	for i := range plans {
		if err := c.checkAudiencesForSpecialAdCategory(ctx, accountID, plans[i].audience, shared.adCategories, adCategoryCountries); err != nil {
			return nil, plans[i].refuse(err)
		}
	}
	return adCategoryCountries, nil
}

// createAdSet sends one ad set create and returns its id. what names the ad set in an error, and
// existing the objects made before it, for the operator who finishes or removes them.
func (c *Client) createAdSet(ctx context.Context, accountID string, body map[string]any, what, existing, name string) (string, error) {
	created, err := c.createForID(ctx, "/"+accountID+"/adsets", body)
	if err != nil {
		// An AMBIGUOUS failure (transport/timeout, an unfollowed 3xx, a 5xx or a 2xx whose id is unclear) can occur AFTER Meta
		// committed the ad set, so it is UNCONFIRMED (verify before retrying): a retry could create a
		// DUPLICATE. A clear 4xx rejection means nothing was created.
		if createOutcomeAmbiguous(err) {
			return "", fmt.Errorf("%s creation UNCONFIRMED (%s; an ad set may exist — verify in Meta Ads Manager before retrying): %w", what, existing, err)
		}
		return "", fmt.Errorf("%s creation failed (%s): %w", what, existing, err)
	}
	if created == "" {
		// A malformed SUCCESS: Meta may have created the ad set but returned no usable id.
		return "", fmt.Errorf("%s creation UNCONFIRMED (%s; Meta returned a 2xx with no ad set ID — an ad set may exist; verify in Meta Ads Manager before retrying)", what, existing)
	}
	// As for the campaign id: a freshly created id is the only one that reaches the result ungated.
	id := strings.TrimSpace(created)
	if !numericIDRE.MatchString(id) {
		return "", fmt.Errorf("%s creation UNCONFIRMED (%s; Meta returned a 2xx with a non-numeric ad set ID %q — an ad set named %q may exist; verify in Meta Ads Manager before retrying)", what, existing, id, name)
	}
	return id, nil
}

// createSeveralAdSets makes every planned ad set, then each variant's creative once and one ad per ad
// set carrying it, all PAUSED, recording each object in r as soon as it exists. shared is the ad set
// body without what differs per ad set.
//
// An error means the create stopped and r holds what exists. A refused or unclear ad set stops it
// before any ad, so no ad set runs without its siblings. A failed creative or ad is a Step, as with
// one ad set.
func (c *Client) createSeveralAdSets(ctx context.Context, in CampaignInput, accountID string, shared map[string]any, plans []adSetPlan, brandSafety, placements map[string]any, r *CampaignResult) error {
	budgetLabel := "daily"
	if in.LifetimeBudget {
		budgetLabel = "lifetime"
	}
	for i := range plans {
		p := &plans[i]
		// Meta gets the name as sent. Results, Steps and errors are stored, so they get the copy without
		// a pasted link's secrets, as the config snapshot does.
		name := redact.SnapshotText(p.name)
		body := maps.Clone(shared)
		body["name"] = p.name
		body["targeting"] = adSetTargeting(p.geoCountries, p.audience, placements, brandSafety, holdsUserOS(in.Objective, in.SpecialAdCategories))
		budget := "budget on the campaign"
		if !in.CampaignBudget {
			body[budgetField(in.LifetimeBudget)] = p.budgetMinor
			budget = fmt.Sprintf("%.2f %s budget", p.budget, budgetLabel)
		}
		existing := fmt.Sprintf("campaign %s created, PAUSED", r.CampaignID)
		if i > 0 {
			ids := make([]string, len(r.AdSets))
			for j, s := range r.AdSets {
				ids[j] = s.AdSetID
			}
			existing += "; ad sets already created, PAUSED: " + strings.Join(ids, ", ")
		}
		id, err := c.createAdSet(ctx, accountID, body, fmt.Sprintf("meta ad set %d of %d (%q)", p.entry, len(plans), name), existing, name)
		if err != nil {
			return err
		}
		r.AdSets = append(r.AdSets, AdSetResult{AdSetID: id, Name: name, Budget: p.budget})
		r.Steps = append(r.Steps, fmt.Sprintf("Ad set %d of %d created: %s (%q, %s, geo: %s)", p.entry, len(plans), id, name, budget, geoSummary(p.geoCountries, p.audience)))
	}
	state, stateSteps := c.advantageStateStep(ctx, in, r.CampaignID)
	r.AdvantageState, r.Steps = state, append(r.Steps, stateSteps...)

	uploads := newUploadCache()
	videoIDs := map[string]string{}
	videos, err := c.prepareVideos(ctx, in.Variants, uploads, &r.Steps, videoIDs)
	if len(videoIDs) > 0 {
		r.VideoIDs = videoIDs
	}
	if err != nil {
		return fmt.Errorf("meta campaign aborted while preparing videos (campaign %s created, PAUSED): %w", r.CampaignID, err)
	}
	for i, variant := range in.Variants {
		video := videos[i]
		if video.err != nil {
			r.Steps = append(r.Steps, videoFailureStep(i, video.err))
			continue
		}
		creativeID, imageHash, err := c.createVariantCreative(ctx, in, variant, buildUTMURL(in, i), i, uploads, video)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("meta campaign aborted while creating the creative of variant %d (campaign %s created, PAUSED): %w", i+1, r.CampaignID, ctx.Err())
			}
			r.Steps = append(r.Steps, variantFailureStep(i, variant, video, "", err))
			continue
		}
		used := 0
		for _, s := range r.AdSets {
			adID, err := c.createCreativeAd(ctx, in, s.AdSetID, creativeID, i)
			if err != nil {
				if ctx.Err() != nil {
					return fmt.Errorf("meta campaign aborted while creating ad %d in ad set %s (campaign %s created, PAUSED; its creative: %s): %w", i+1, s.AdSetID, r.CampaignID, creativeID, ctx.Err())
				}
				errText := variantStepErrText(variant, video, err)
				if adOutcomeUnclear(err) {
					r.Steps = append(r.Steps, fmt.Sprintf("Ad creation outcome UNCONFIRMED for variant %d in ad set %s; it may have been created — verify in Meta Ads Manager before recreating (creative: %s): %s", i+1, s.AdSetID, creativeID, errText))
					used++ // the creative may be in use, so it is not reported as unused
				} else {
					r.Steps = append(r.Steps, fmt.Sprintf("Ad %d failed in ad set %s (creative: %s): %s", i+1, s.AdSetID, creativeID, errText))
				}
				continue
			}
			used++
			r.AdCount++
			r.Ads = append(r.Ads, AdResult{Variant: i + 1, AdSetID: s.AdSetID, AdID: adID, CreativeID: creativeID, ImageHash: imageHash, VideoID: video.videoID, StoryImageHash: uploads.storyHash(variant)})
			r.Steps = append(r.Steps, fmt.Sprintf("Ad %d created in ad set %s: %s (creative: %s) → %s", i+1, s.AdSetID, adID, creativeID, displayDestination(in, i, video)))
		}
		if used == 0 {
			r.Steps = append(r.Steps, fmt.Sprintf("Orphaned creative of variant %d: %s (no ad carries it)", i+1, creativeID))
		}
	}
	if r.AdCount == 0 {
		r.Steps = append(r.Steps, noAdConfirmedStep)
	}
	return nil
}
