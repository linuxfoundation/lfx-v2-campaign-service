// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
)

// Add an ad group to a live SEARCH campaign (C17 step 3, G31, #1116). The group is created PAUSED,
// with its responsive search ads and keywords, by the create's own cascade (createAdGroupAndAd),
// after the create's own validation (PlanSearchAdGroupAddition). Its ads are created ENABLED: a
// PAUSED group serves none of them, and the group's own resume (#1111) is then all that brings it
// live. Display and Demand Gen are
// follow-ups: their groups carry creatives and audiences this does not build.

// ErrAdGroupAddRefused marks an add that Google DEFINITELY refused before the ad group existed (a
// definite 4xx on the adGroups:mutate, not a 429): nothing was created. Google's own error codes
// are not surfaced.
var ErrAdGroupAddRefused = errors.New("google ads refused the ad group")

// ErrAdGroupAddNotSent marks an add whose ad group mutate was never sent (the context was done
// first, or the request did not leave this process): nothing was created.
var ErrAdGroupAddNotSent = errors.New("the ad group create was not sent")

// SearchAdGroupAddition is one ad group to add to a live Search campaign.
type SearchAdGroupAddition struct {
	// Name is the theme label, sent as the whole ad group name (as a convention-named campaign's
	// groups are, #766). Required; the caller checks it is distinct within the campaign.
	Name string
	// CPCBid is the group's bid in whole units of the ad account's currency; 0 sends none.
	CPCBid float64
	// Keywords are the group's positive keywords; at least one, by the create's rules.
	Keywords []Keyword
	// Ads are the group's responsive search ads, 1..maxAdsPerAdGroup, by the create's rules. Each
	// brings Google's minimum itself (3 headlines, 2 descriptions): unlike the create, the add pads
	// no copy, because the brief's event lines it would pad from are not the campaign's live copy.
	Ads []AdSpec
}

// SearchAdGroupPlan is a validated SearchAdGroupAddition, ready to send.
type SearchAdGroupPlan struct {
	plan adGroupPlan
}

// Name is the ad group name the plan sends.
func (p SearchAdGroupPlan) Name() string { return p.plan.name }

// AdCount is how many ads the plan creates.
func (p SearchAdGroupPlan) AdCount() int { return len(p.plan.ads) }

// HasCPCBid reports whether the plan sends a group CPC bid.
func (p SearchAdGroupPlan) HasCPCBid() bool { return p.plan.cpcBidMicros > 0 }

// KeywordCount is how many keywords the plan creates.
func (p SearchAdGroupPlan) KeywordCount() int { return len(p.plan.keywords) }

// PlanSearchAdGroupAddition validates an addition by the Search create's rules — the name's length
// (namedAdGroupNameTooLong), the bid (validateCPCBid), the keywords (validateKeywords, at least
// one) and each ad's copy, pins and display paths (validateAdSpecs, 1..maxAdsPerAdGroup) — and
// sends nothing. Every refusal is the caller's input.
func PlanSearchAdGroupAddition(a SearchAdGroupAddition) (SearchAdGroupPlan, error) {
	p, err := planSearchAdGroupAddition(a)
	if err != nil {
		return SearchAdGroupPlan{}, adGroupAddPlanError(err)
	}
	return p, nil
}

func planSearchAdGroupAddition(a SearchAdGroupAddition) (SearchAdGroupPlan, error) {
	name := sanitizeNamePart(a.Name)
	if name == "" {
		return SearchAdGroupPlan{}, errors.New("the ad group needs a name (its theme label)")
	}
	if err := namedAdGroupNameTooLong(1, name, ""); err != nil {
		return SearchAdGroupPlan{}, err
	}
	plan := adGroupPlan{name: name, adsEnabled: true}
	if a.CPCBid != 0 {
		micros, err := validateCPCBid(a.CPCBid)
		if err != nil {
			return SearchAdGroupPlan{}, err
		}
		plan.cpcBidMicros = micros
	}
	if len(a.Keywords) == 0 {
		return SearchAdGroupPlan{}, errors.New("the ad group needs at least one keyword: a Search ad group with none serves nothing")
	}
	// The create's list drops a repeat silently; the add refuses it, so the keywords created are
	// the keywords sent.
	seen := make(map[string]bool, len(a.Keywords))
	for _, k := range a.Keywords {
		key := k.MatchType + "\x00" + textfold.Key(strings.TrimSpace(k.Text))
		if seen[key] {
			return SearchAdGroupPlan{}, fmt.Errorf("keyword %q (%s) is listed more than once; keep one entry", strings.TrimSpace(k.Text), k.MatchType)
		}
		seen[key] = true
	}
	keywords, err := validateKeywords(a.Keywords)
	if err != nil {
		return SearchAdGroupPlan{}, err
	}
	plan.keywords = keywords
	if len(a.Ads) == 0 {
		return SearchAdGroupPlan{}, fmt.Errorf("the ad group needs 1 to %d responsive search ads", maxAdsPerAdGroup)
	}
	// An empty CampaignInput: no event name to pad copy from, no campaign-level paths to inherit,
	// no countdown headline.
	ads, err := validateAdSpecs(name, a.Ads, CampaignInput{}, adPlan{})
	if err != nil {
		return SearchAdGroupPlan{}, err
	}
	plan.ads = ads
	return SearchAdGroupPlan{plan: plan}, nil
}

// adGroupAddPlanError restates a create-path refusal for the add: the create's own wording says
// the campaign's creation was aborted, which is not what happened here. The rule it names stays.
func adGroupAddPlanError(err error) error {
	msg := err.Error()
	msg = strings.TrimPrefix(msg, "google-ads campaign creation aborted before any request ")
	msg = strings.TrimPrefix(msg, "google-ads ")
	if strings.HasPrefix(msg, "(") {
		if i := strings.Index(msg, ")"); i == len(msg)-1 {
			msg = msg[1:i]
		}
	}
	return errors.New(msg)
}

type gaqlSearchAdFinalURLRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroupAd struct {
		Ad struct {
			FinalUrls []string `json:"finalUrls"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

// ListCampaignSearchAdFinalURLs reads the distinct final URLs of a campaign's responsive search
// ads that are not REMOVED, in the order first seen. A pure read. Every row must name the
// requested campaign; a read past maxCampaignAds is refused rather than cut short.
//
// VERSION-SCOPED to googleAdsAPIVersion: ad_group_ad.ad.final_urls is Selectable at v26.
func (c *Client) ListCampaignSearchAdFinalURLs(ctx context.Context, campaignID string) ([]string, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	const op = "campaign search ad final urls"
	rows, err := c.gaqlSearch(ctx, fmt.Sprintf("SELECT campaign.id, ad_group_ad.ad.final_urls FROM ad_group_ad WHERE campaign.id = %s "+
		"AND ad_group_ad.ad.type = 'RESPONSIVE_SEARCH_AD' AND ad_group_ad.status IN ('ENABLED', 'PAUSED') "+
		"AND ad_group.status IN ('ENABLED', 'PAUSED') LIMIT %d", campaignID, maxCampaignAds+1))
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(rows) > maxCampaignAds {
		return nil, fmt.Errorf("google-ads %s: campaign %s has more than %d ads; refusing to act on a partial list", op, campaignID, maxCampaignAds)
	}
	seen := map[string]bool{}
	var out []string
	for i, raw := range rows {
		var row gaqlSearchAdFinalURLRow
		if err := c.decodeGuardedRow(raw, i, op, "ad", &row); err != nil {
			return nil, err
		}
		if row.Campaign.ID != campaignID {
			return nil, fmt.Errorf("google-ads %s: ad row %d reports campaign %q, not %s; the campaign filter was not honoured", op, i, row.Campaign.ID, campaignID)
		}
		for _, u := range row.AdGroupAd.Ad.FinalUrls {
			if u = strings.TrimSpace(u); u != "" && !seen[u] {
				seen[u] = true
				out = append(out, u)
			}
		}
	}
	return out, nil
}

// AdGroupAddIncompleteError is an add whose outcome is not a definite refusal: the ad group may
// exist (an ambiguous answer), or it does and its ads or keywords were not all confirmed. Group is
// what was confirmed created (ID empty when the group itself is unconfirmed). Unconfirmed() is true.
type AdGroupAddIncompleteError struct {
	Group AdGroupResult
	err   error
}

func (e *AdGroupAddIncompleteError) Error() string     { return e.err.Error() }
func (e *AdGroupAddIncompleteError) Unwrap() error     { return e.err }
func (e *AdGroupAddIncompleteError) Unconfirmed() bool { return true }

// AddSearchAdGroup creates the planned ad group PAUSED under the Search campaign, with its ads
// (ENABLED inside the paused group) and its keywords, through the create's own cascade (createAdGroupAndAd): one
// adGroups:mutate, one adGroupAds:mutate, then one adGroupCriteria:mutate. finalURL is the
// destination every ad carries; the caller copies it from the campaign's existing ads so
// attribution matches them.
//
// On success it returns the group as created and the create's step lines. A definite refusal of
// the ad group itself wraps ErrAdGroupAddRefused, and a group mutate that was never sent wraps
// ErrAdGroupAddNotSent: in both, nothing was created. Anything else is an
// *AdGroupAddIncompleteError carrying what was confirmed.
func (c *Client) AddSearchAdGroup(ctx context.Context, campaignID, finalURL string, p SearchAdGroupPlan) (AdGroupResult, []string, error) {
	if err := c.validateAccountIDs(); err != nil {
		return AdGroupResult{}, nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return AdGroupResult{}, nil, err
	}
	if p.plan.name == "" || len(p.plan.ads) == 0 || len(p.plan.keywords) == 0 {
		return AdGroupResult{}, nil, errors.New("google-ads: ad group add: the plan is empty; build it with PlanSearchAdGroupAddition")
	}
	u, err := url.Parse(finalURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || len(finalURL) > maxFinalURLBytes {
		return AdGroupResult{}, nil, fmt.Errorf("google-ads: ad group add: the final URL is not an http(s) URL of at most %d bytes", maxFinalURLBytes)
	}
	res := &CampaignResult{}
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	cerr := c.createAdGroupAndAd(ctx, campaignResource, campaignID, finalURL, p.plan, res)
	var group AdGroupResult
	if len(res.AdGroups) > 0 {
		group = res.AdGroups[0]
	}
	if cerr == nil {
		if group.ID == "" || len(group.AdIDs) != len(p.plan.ads) || len(group.KeywordCriteriaIDs) != len(p.plan.keywords) {
			return group, res.Steps, &AdGroupAddIncompleteError{Group: group, err: errors.New("google-ads ad group add: the create reported success without every ad and keyword")}
		}
		return group, res.Steps, nil
	}
	if group.ID == "" && !createOutcomeAmbiguous(cerr) {
		// Nothing was sent: the context was done before the group's mutate, or the request never
		// left this process. A definite "not created", never an unconfirmed outcome.
		if ProbeNotSent(cerr) || RequestNotTransmitted(cerr) || errors.Is(cerr, context.Canceled) || errors.Is(cerr, context.DeadlineExceeded) {
			return AdGroupResult{}, res.Steps, fmt.Errorf("%w: %w", ErrAdGroupAddNotSent, cerr)
		}
		// Google definitely refused the group. 401 and 403 are left to the connection's own
		// classification rather than called a refusal of this ad group.
		var ae *apiError
		if errors.As(cerr, &ae) && isDefiniteClientError(ae) && ae.StatusCode != http.StatusUnauthorized && ae.StatusCode != http.StatusForbidden {
			return AdGroupResult{}, res.Steps, fmt.Errorf("%w: %w", ErrAdGroupAddRefused, cerr)
		}
	}
	return group, res.Steps, &AdGroupAddIncompleteError{Group: group, err: cerr}
}
