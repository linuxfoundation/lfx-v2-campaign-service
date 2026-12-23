// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Performance Max page feeds (C11 part 2, #1092): the pages Google should use, also called URL
// inclusions. Google models them as PAGE_FEED assets (pageFeedAsset {pageUrl, labels}) grouped
// into an AssetSet of type PAGE_FEED through AssetSetAsset links, with the set linked to the
// campaign by a CampaignAssetSet
// (https://developers.google.com/google-ads/api/performance-max/assets). Google documents that
// the campaign link works only while TEXT_ASSET_AUTOMATION is OPTED_IN or unset; this client's
// Performance Max create sends no TEXT_ASSET_AUTOMATION setting, so that holds.
//
// All four kinds go in ONE atomic googleAds:mutate, named by temporary ids, after the campaign
// criteria and before the asset group. Not yet probed: the validateOnly probe is listed on
// #1092, and the field stays behind GOOGLE_ADS_PMAX_PAGE_FEEDS_ENABLED (the dispatcher's gate).

const (
	// maxPageFeedPages is this client's cap on pages in one create's feed: our bound, not
	// Google's, keeping the one mutate small. A longer feed is managed after create.
	maxPageFeedPages = 100
	// maxPageFeedLabels and maxPageFeedLabelLength bound one page's custom labels.
	maxPageFeedLabels      = 10
	maxPageFeedLabelLength = 100
	// assetSetTypePageFeed is Google's AssetSetType for a page feed.
	assetSetTypePageFeed = "PAGE_FEED"
)

// PageFeedPage is one page of a Performance Max page feed (C11, #1092): a full http(s) URL on
// the advertiser's site, with optional custom labels for later ad group targeting.
type PageFeedPage struct {
	URL    string
	Labels []string
}

// pageFeedPlan is the validated feed: the pages in caller order, labels deduped.
type pageFeedPlan struct {
	pages []PageFeedPage
}

func (p pageFeedPlan) empty() bool { return len(p.pages) == 0 }

// validatePerformanceMaxPageFeed refuses, never drops: the feed on any channel but Performance
// Max, a page that is not a full http(s) URL or carries credentials, a page named twice, and a
// bad label. Called from the preflight, before the budget.
func validatePerformanceMaxPageFeed(kind string, in CampaignInput) (pageFeedPlan, error) {
	pages := in.PerformanceMaxPageFeed
	if len(pages) == 0 {
		return pageFeedPlan{}, nil
	}
	if kind != campaignKindPerformanceMax {
		return pageFeedPlan{}, fmt.Errorf("google-ads: PerformanceMaxPageFeed is not supported on %s (a page feed is a Performance Max asset set); omit it", kind)
	}
	if len(pages) > maxPageFeedPages {
		return pageFeedPlan{}, fmt.Errorf("google-ads: at most %d Performance Max page feed pages are supported at create, got %d", maxPageFeedPages, len(pages))
	}
	seen := make(map[string]struct{}, len(pages))
	out := make([]PageFeedPage, 0, len(pages))
	for i, p := range pages {
		raw := strings.TrimSpace(p.URL)
		if err := validatePageFeedURL(i, raw); err != nil {
			return pageFeedPlan{}, err
		}
		if _, dup := seen[raw]; dup {
			return pageFeedPlan{}, fmt.Errorf("google-ads: Performance Max page feed page %d repeats an earlier page; name each page once and put all its labels on it", i)
		}
		seen[raw] = struct{}{}
		labels, err := validatePageFeedLabels(i, p.Labels)
		if err != nil {
			return pageFeedPlan{}, err
		}
		out = append(out, PageFeedPage{URL: raw, Labels: labels})
	}
	return pageFeedPlan{pages: out}, nil
}

// validatePageFeedURL checks page i's URL. An error names the page by index alone, never its
// text: a caller's URL can carry a token in its path or query.
func validatePageFeedURL(i int, raw string) error {
	if raw == "" {
		return fmt.Errorf("google-ads: Performance Max page feed page %d has an empty url", i)
	}
	if len(raw) > maxURLExclusionLength {
		return fmt.Errorf("google-ads: Performance Max page feed page %d is %d characters long, more than %d", i, len(raw), maxURLExclusionLength)
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("google-ads: Performance Max page feed page %d contains whitespace or a control character; a URL cannot", i)
	}
	if urlExclusionHasUserinfo(raw) {
		return fmt.Errorf("google-ads: Performance Max page feed page %d carries credentials (user info before the host); remove them", i)
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return fmt.Errorf("google-ads: Performance Max page feed page %d must be a full http:// or https:// URL", i)
	}
	return nil
}

// validatePageFeedLabels checks page i's labels and drops exact repeats.
func validatePageFeedLabels(i int, labels []string) ([]string, error) {
	if len(labels) == 0 {
		return nil, nil
	}
	if len(labels) > maxPageFeedLabels {
		return nil, fmt.Errorf("google-ads: Performance Max page feed page %d has %d labels; at most %d are supported", i, len(labels), maxPageFeedLabels)
	}
	seen := make(map[string]struct{}, len(labels))
	out := make([]string, 0, len(labels))
	for j, l := range labels {
		label := strings.TrimSpace(l)
		if label == "" {
			return nil, fmt.Errorf("google-ads: Performance Max page feed page %d label %d is empty", i, j)
		}
		if utf8.RuneCountInString(label) > maxPageFeedLabelLength {
			return nil, fmt.Errorf("google-ads: Performance Max page feed page %d label %d is longer than %d characters", i, j, maxPageFeedLabelLength)
		}
		if strings.IndexFunc(label, unicode.IsControl) >= 0 {
			return nil, fmt.Errorf("google-ads: Performance Max page feed page %d label %d contains a control character", i, j)
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		out = append(out, label)
	}
	return out, nil
}

// pageFeedAssetInfo is Google's PageFeedAsset.
type pageFeedAssetInfo struct {
	PageURL string   `json:"pageUrl"`
	Labels  []string `json:"labels,omitempty"`
}

// pageFeedAssetCreate is an Asset create carrying the page_feed_asset arm.
type pageFeedAssetCreate struct {
	ResourceName  string            `json:"resourceName"`
	PageFeedAsset pageFeedAssetInfo `json:"pageFeedAsset"`
}

// assetSetCreate, assetSetAssetCreate and campaignAssetSetCreate are the AssetSet, AssetSetAsset
// and CampaignAssetSet creates.
type assetSetCreate struct {
	ResourceName string `json:"resourceName"`
	Name         string `json:"name"`
	Type         string `json:"type"`
}

type assetSetAssetCreate struct {
	AssetSet string `json:"assetSet"`
	Asset    string `json:"asset"`
}

type campaignAssetSetCreate struct {
	Campaign string `json:"campaign"`
	AssetSet string `json:"assetSet"`
}

// pageFeedAssetSetName names the feed's asset set after the campaign's ID: unique in the account,
// and short whatever the campaign's name (an AssetSet name has its own length limit, and a
// campaign name can be far longer), so the name can never fail the mutate after the campaign
// exists.
func pageFeedAssetSetName(campaignID string) string {
	return "LFX page feed " + campaignID
}

// assetSetID parses "customers/{cid}/assetSets/{id}" of this account, or "".
func (c *Client) assetSetID(resourceName string) string {
	p := strings.Split(resourceName, "/")
	if len(p) != 4 || p[0] != "customers" || p[1] != c.account.CustomerID || p[2] != "assetSets" || !numericID(p[3]) {
		return ""
	}
	return p[3]
}

// compositeID parses "customers/{cid}/{collection}/{a}~{b}" of this account into a and b.
func (c *Client) compositeID(resourceName, collection string) (string, string) {
	p := strings.Split(resourceName, "/")
	if len(p) != 4 || p[0] != "customers" || p[1] != c.account.CustomerID || p[2] != collection {
		return "", ""
	}
	a, b, ok := strings.Cut(p[3], "~")
	if !ok || !numericID(a) || !numericID(b) {
		return "", ""
	}
	return a, b
}

// createPerformanceMaxPageFeed creates the feed's page assets, its PAGE_FEED asset set, the
// set's links to the assets and the campaign's link to the set, in ONE atomic googleAds:mutate.
// It returns the asset ids and the asset set id. By the partial-result contract every step past
// the campaign create follows: a definite refusal means none of them exists, an ambiguous
// failure is UNCONFIRMED with no id known, and a 2xx that does not describe every operation as
// asked is UNCONFIRMED with the well-formed ids it did carry.
func (c *Client) createPerformanceMaxPageFeed(ctx context.Context, campaignResource, campaignID string, plan pageFeedPlan) ([]string, string, error) {
	if plan.empty() {
		return nil, "", nil
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, "", fmt.Errorf("google-ads Performance Max page feed aborted before any request (context already done; campaign %s has no page feed): %w", campaignID, ctxErr)
	}
	n := len(plan.pages)
	prefix := "customers/" + c.account.CustomerID
	setName := prefix + "/assetSets/-" + strconv.Itoa(n+1)
	ops := make([]googleAdsMutateOperation, 0, 2*n+2)
	assetNames := make([]string, n)
	for i, p := range plan.pages {
		assetNames[i] = prefix + "/assets/-" + strconv.Itoa(i+1)
		ops = append(ops, googleAdsMutateOperation{AssetOperation: &mutateOperation{Create: pageFeedAssetCreate{
			ResourceName:  assetNames[i],
			PageFeedAsset: pageFeedAssetInfo{PageURL: p.URL, Labels: p.Labels},
		}}})
	}
	ops = append(ops, googleAdsMutateOperation{AssetSetOperation: &mutateOperation{Create: assetSetCreate{
		ResourceName: setName, Name: pageFeedAssetSetName(campaignID), Type: assetSetTypePageFeed,
	}}})
	for i := range plan.pages {
		ops = append(ops, googleAdsMutateOperation{AssetSetAssetOperation: &mutateOperation{Create: assetSetAssetCreate{
			AssetSet: setName, Asset: assetNames[i],
		}}})
	}
	ops = append(ops, googleAdsMutateOperation{CampaignAssetSetOperation: &mutateOperation{Create: campaignAssetSetCreate{
		Campaign: campaignResource, AssetSet: setName,
	}}})

	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("googleAds:mutate"), googleAdsMutateRequest{MutateOperations: ops}, false)
	if err != nil {
		if createOutcomeAmbiguous(err) {
			return nil, "", fmt.Errorf("google-ads Performance Max page feed UNCONFIRMED (campaign %s; the %d page asset(s), the asset set and its links may exist — verify in Google Ads before retrying): %w", campaignID, n, err)
		}
		return nil, "", fmt.Errorf("google-ads Performance Max page feed failed (campaign %s created; the %d page asset(s), the asset set and its links are one atomic request, so none of them exists): %w", campaignID, n, err)
	}
	var results googleAdsMutateResponse
	if uErr := json.Unmarshal(resp, &results); uErr != nil {
		return nil, "", fmt.Errorf("google-ads Performance Max page feed UNCONFIRMED (campaign %s; 2xx with a malformed mutate response — verify in Google Ads before retrying)", campaignID)
	}
	rs := results.MutateOperationResponses
	assetIDs := make([]string, 0, n)
	for i := 0; i < n && i < len(rs); i++ {
		if r := rs[i].AssetResult; r != nil {
			if id := c.assetID(r.ResourceName); id != "" {
				assetIDs = append(assetIDs, id)
			}
		}
	}
	setID := ""
	if len(rs) > n && rs[n].AssetSetResult != nil {
		setID = c.assetSetID(rs[n].AssetSetResult.ResourceName)
	}
	unconfirmed := func(why string) ([]string, string, error) {
		return uniqueIDs(assetIDs), setID, fmt.Errorf("google-ads Performance Max page feed UNCONFIRMED (campaign %s; %s — verify in Google Ads before retrying)", campaignID, why)
	}
	if len(rs) != len(ops) {
		return unconfirmed(fmt.Sprintf("2xx returned %d result(s) for %d operation(s)", len(rs), len(ops)))
	}
	if len(assetIDs) != n {
		return unconfirmed("a page result is not an asset of this account")
	}
	seen := newResultIDSet(n)
	for i, id := range assetIDs {
		if dup := seen.repeat(id, i); dup != "" {
			return unconfirmed(dup)
		}
	}
	if setID == "" {
		return unconfirmed("the asset set result is not an asset set of this account")
	}
	for i := range plan.pages {
		r := rs[n+1+i].AssetSetAssetResult
		gotSet, gotAsset := "", ""
		if r != nil {
			gotSet, gotAsset = c.compositeID(r.ResourceName, "assetSetAssets")
		}
		if gotSet != setID || gotAsset != assetIDs[i] {
			return unconfirmed(fmt.Sprintf("the asset set link at index %d is not asset %s in set %s", i, assetIDs[i], setID))
		}
	}
	r := rs[2*n+1].CampaignAssetSetResult
	gotCampaign, gotSet := "", ""
	if r != nil {
		gotCampaign, gotSet = c.compositeID(r.ResourceName, "campaignAssetSets")
	}
	if gotCampaign != campaignID || gotSet != setID {
		return unconfirmed(fmt.Sprintf("the campaign link is not set %s on this campaign", setID))
	}
	return assetIDs, setID, nil
}

// pageFeedStep summarises the feed for the step list.
func pageFeedStep(assetIDs []string, setID string) string {
	return fmt.Sprintf("Page feed applied: %d page(s) in asset set %s, linked to the campaign", len(assetIDs), setID)
}
