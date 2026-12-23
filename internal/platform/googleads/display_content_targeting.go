// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// ---------------------------------------------------------------------------
// Display content targeting: placements, topics and keywords (C25, G19, #1088).
//
// A Display create could keep its ads OFF a site (ExcludedPlacements) but could not say where
// they should show. These are the three positive "content" criteria a human sets by hand on a
// Display ad group:
//
//   - a placement: a website, by bare domain ({placement: {url}});
//   - a topic: one of Google's topic constants ({topic: {topicConstant}});
//   - a contextual keyword ({keyword: {text, matchType: BROAD}}): on Display a keyword picks the
//     PAGES the ad shows on, not search queries, so it is its own field (DisplayKeywords) rather
//     than the Search Keywords list, and its match type is always BROAD.
//
// Each is a positive criterion on the single Display ad group, created ENABLED in ONE
// adGroupCriteria:mutate after the audience criteria and before the ad, so the set shares one
// atomic outcome and every criteria step still runs before the only step that makes the
// campaign servable.
//
// They RESTRICT, not observe: when any is present the ad group's targetingSetting carries
// PLACEMENT, TOPIC or KEYWORD bidOnly false for each kind present, next to the four
// demographic defaults (and AUDIENCE when audiences are present), for the reason
// displayAdGroupTargetingSetting sends AUDIENCE rather than leaving it to a default.
//
// NOT PROBED. The payloads are Google's documented AdGroupCriterion shapes (PlacementInfo,
// TopicInfo, KeywordInfo) and TargetRestriction dimensions, at v26; no validateOnly call has
// been made. How the kinds combine with each other and with audiences (Google documents that
// targeting dimensions narrow one another) is listed as the probe still needed on #1088. So
// the whole input is behind CampaignInput.DisplayContentTargeting
// (GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED), off by default: while off, any of the three
// fields is refused before the budget, never dropped.
//
// Single ad group only: beside DisplayAdGroups the fields are refused, because there is no
// single group for them to go on (validateDisplayAdGroups). Per-group content targeting is a
// follow-up.
// ---------------------------------------------------------------------------

// maxDisplayPlacements and maxDisplayTopics bound the two lists so the one mutate stays a sane
// size. Broker sanity caps, not Google limits; the keyword list takes Search's maxKeywords.
const (
	maxDisplayPlacements = 100
	maxDisplayTopics     = 50
)

// Targeting dimensions of the three content kinds, as TargetRestriction names them.
const (
	targetingDimensionPlacement = "PLACEMENT"
	targetingDimensionTopic     = "TOPIC"
	targetingDimensionKeyword   = "KEYWORD"
)

// topicInfo is Google's TopicInfo: a `topic` criterion naming a topicConstants/{id} resource.
type topicInfo struct {
	TopicConstant string `json:"topicConstant"`
}

// displayContentCriterionCreate is the create payload for one Display content criterion.
// Exactly one arm is set per operation. Its own type, as displayAudienceCriterionCreate is,
// so neither ever emits an arm the other's step does not create.
type displayContentCriterionCreate struct {
	AdGroup   string         `json:"adGroup"`
	Status    string         `json:"status"`
	Placement *placementInfo `json:"placement,omitempty"`
	Topic     *topicInfo     `json:"topic,omitempty"`
	Keyword   *keywordInfo   `json:"keyword,omitempty"`
}

// contentCount is how many ad-group content criteria the plan creates.
func (p displayTargetingPlan) contentCount() int {
	return len(p.placements) + len(p.topics) + len(p.contentKeywords)
}

// validateDisplayContentTargeting resolves the three content lists onto plan. Called from
// validateDisplayTargeting after the placement exclusions are resolved, so a domain both
// targeted and excluded can be refused. Off Display the lists are refused; on Display, with the
// flag off, too.
func validateDisplayContentTargeting(kind string, in CampaignInput, plan *displayTargetingPlan) error {
	fields := []struct {
		field string
		n     int
	}{
		{"DisplayPlacements", len(in.DisplayPlacements)},
		{"DisplayTopics", len(in.DisplayTopics)},
		{"DisplayKeywords", len(in.DisplayKeywords)},
	}
	for _, f := range fields {
		if f.n == 0 {
			continue
		}
		if kind != campaignKindDisplay {
			return fmt.Errorf("google-ads: %s are not supported on %s (placement, topic and keyword content targeting goes on the Display ad group only); omit %s, or create a Display campaign", f.field, kind, f.field)
		}
		if !in.DisplayContentTargeting {
			return fmt.Errorf("google-ads: %s are not enabled on this deployment (Display content targeting is off: GOOGLE_ADS_DISPLAY_CONTENT_TARGETING_ENABLED); omit %s", f.field, f.field)
		}
	}
	if kind != campaignKindDisplay {
		return nil
	}
	var err error
	if plan.placements, err = validatePlacementDomains("display placement", in.DisplayPlacements, maxDisplayPlacements); err != nil {
		return err
	}
	for _, d := range plan.placements {
		for _, ex := range plan.excludedPlacements {
			if d == ex {
				return fmt.Errorf("google-ads: placement %q is both targeted (DisplayPlacements) and excluded (ExcludedPlacements); keep it in one list", d)
			}
		}
	}
	if plan.topics, err = validateDisplayTopics(in.DisplayTopics); err != nil {
		return err
	}
	if plan.contentKeywords, err = validateDisplayKeywords(in.DisplayKeywords); err != nil {
		return err
	}
	return nil
}

// validateDisplayTopics checks each entry is exactly topicConstants/{id}, the id canonical
// base-10, and drops duplicates. Topic constants are Google's, not account resources, so there
// is no account to check.
func validateDisplayTopics(topics []string) ([]string, error) {
	if len(topics) == 0 {
		return nil, nil
	}
	if len(topics) > maxDisplayTopics {
		return nil, fmt.Errorf("google-ads: at most %d DisplayTopics entries are supported, got %d", maxDisplayTopics, len(topics))
	}
	seen := make(map[string]struct{}, len(topics))
	out := make([]string, 0, len(topics))
	for _, raw := range topics {
		name := strings.TrimSpace(raw)
		if name == "" {
			return nil, fmt.Errorf("google-ads: DisplayTopics entry must not be empty")
		}
		id, ok := strings.CutPrefix(name, "topicConstants/")
		if !ok || canonicalCampaignID(id) == "" || canonicalCampaignID(id) != id {
			return nil, fmt.Errorf("google-ads: DisplayTopics entry %q is not a topicConstants/{id} resource name (a positive id with no leading zeros)", name)
		}
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out, nil
}

// validateDisplayKeywords checks the contextual keywords by the Search keyword text rules
// (validateKeywordList: non-empty, MaxKeywordTextRunes, case-folded de-duplication, the
// maxKeywords cap), every one BROAD, none with a bid.
func validateDisplayKeywords(texts []string) ([]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	kws := make([]Keyword, len(texts))
	for i, t := range texts {
		kws[i] = Keyword{Text: t, MatchType: MatchTypeBroad}
	}
	valid, err := validateKeywordList("display keyword", kws, maxKeywords, false)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(valid))
	for i, kw := range valid {
		out[i] = kw.Text
	}
	return out, nil
}

// displayContentStep summarises the content criteria for the step list, naming only the kinds
// that were asked for.
func displayContentStep(plan displayTargetingPlan) string {
	parts := make([]string, 0, 3)
	if n := len(plan.placements); n > 0 {
		parts = append(parts, fmt.Sprintf("%d placement(s)", n))
	}
	if n := len(plan.topics); n > 0 {
		parts = append(parts, fmt.Sprintf("%d topic(s)", n))
	}
	if n := len(plan.contentKeywords); n > 0 {
		parts = append(parts, fmt.Sprintf("%d keyword(s)", n))
	}
	return strings.Join(parts, "; ")
}

// contentRestrictions are the TargetRestriction entries the plan's content kinds add, each
// bidOnly false, in the order placement, topic, keyword.
func contentRestrictions(plan displayTargetingPlan) []targetRestriction {
	var out []targetRestriction
	if len(plan.placements) > 0 {
		out = append(out, targetRestriction{TargetingDimension: targetingDimensionPlacement})
	}
	if len(plan.topics) > 0 {
		out = append(out, targetRestriction{TargetingDimension: targetingDimensionTopic})
	}
	if len(plan.contentKeywords) > 0 {
		out = append(out, targetRestriction{TargetingDimension: targetingDimensionKeyword})
	}
	return out
}

// createDisplayContentCriteria attaches the plan's placements, topics and keywords to a
// just-created Display ad group as ONE adGroupCriteria:mutate, under the same partial-result
// and UNCONFIRMED contract as createDisplayAudienceCriteria.
func (c *Client) createDisplayContentCriteria(ctx context.Context, adGroupResource, adGroupID string, plan displayTargetingPlan) ([]string, error) {
	if plan.contentCount() == 0 {
		return nil, nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, fmt.Errorf("google-ads display content targeting aborted before any request (context already done; ad group %s has no placement, topic or keyword criteria yet): %w", adGroupID, ctxErr)
	}

	ops := make([]mutateOperation, 0, plan.contentCount())
	for _, domain := range plan.placements {
		ops = append(ops, mutateOperation{Create: displayContentCriterionCreate{
			AdGroup: adGroupResource, Status: StatusEnabled, Placement: &placementInfo{URL: domain},
		}})
	}
	for _, topic := range plan.topics {
		ops = append(ops, mutateOperation{Create: displayContentCriterionCreate{
			AdGroup: adGroupResource, Status: StatusEnabled, Topic: &topicInfo{TopicConstant: topic},
		}})
	}
	for _, text := range plan.contentKeywords {
		ops = append(ops, mutateOperation{Create: displayContentCriterionCreate{
			AdGroup: adGroupResource, Status: StatusEnabled, Keyword: &keywordInfo{Text: text, MatchType: MatchTypeBroad},
		}})
	}

	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("adGroupCriteria:mutate"), mutateRequest{Operations: ops}, false)
	if err != nil {
		if createOutcomeAmbiguous(err) {
			return nil, fmt.Errorf("google-ads display content targeting UNCONFIRMED (ad group %s; placement, topic or keyword criteria may exist — verify in Google Ads before retrying): %w", adGroupID, err)
		}
		return nil, fmt.Errorf("google-ads display content targeting failed (ad group %s created; it has NO placement, topic or keyword criteria and, if enabled, would serve on every page its other targeting allows): %w", adGroupID, err)
	}

	var mr mutateResponse
	if uErr := json.Unmarshal(resp, &mr); uErr != nil || len(mr.Results) != len(ops) {
		return nil, fmt.Errorf("google-ads display content targeting UNCONFIRMED (ad group %s; 2xx with a malformed/short mutate response — criteria may exist — verify in Google Ads before retrying)", adGroupID)
	}
	ids := make([]string, 0, len(ops))
	seen := newResultIDSet(len(mr.Results))
	for i, r := range mr.Results {
		returnedAdGroupID, critID := c.adGroupCriterionID(r.ResourceName)
		if critID == "" || returnedAdGroupID == "" {
			return nil, fmt.Errorf("google-ads display content targeting UNCONFIRMED (ad group %s; malformed/wrong-kind/wrong-account criterion resource name %q at index %d — verify in Google Ads before retrying)", adGroupID, r.ResourceName, i)
		}
		if returnedAdGroupID != adGroupID {
			return nil, fmt.Errorf("google-ads display content targeting UNCONFIRMED (ad group %s; adGroupCriterion resource name %q reports a different ad group id %q — verify in Google Ads before retrying)", adGroupID, r.ResourceName, returnedAdGroupID)
		}
		if dup := seen.repeat(critID, i); dup != "" {
			return nil, fmt.Errorf("google-ads display content targeting UNCONFIRMED "+
				"(ad group %s; %s — verify in Google Ads before retrying)", adGroupID, dup)
		}
		ids = append(ids, critID)
	}
	return ids, nil
}
