// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
)

// Change the TEXT of one live ad (C17 step 2, G31, #1101). Google updates an ad in place through
// AdService.MutateAds, keeping its id: "Updating ads is not supported for TextAd,
// ExpandedDynamicSearchAd, GmailAd and ImageAd" (MutateAds, v26), and the Ad resource marks only
// those legacy oneof members Immutable, and LFX never creates any of those, so no ad is replaced.
// This lever edits responsive search, responsive display and Demand Gen multi-asset ads only. Video
// responsive and Demand Gen video responsive ads also carry text LFX wrote, and Google can update
// them in place, but they are out of this lever's scope and refused by name, as every other type is.
// Images, videos, final URLs and calls to action are not part of this change.

// Ad types this lever changes, as ad_group_ad.ad.type reports them.
const (
	AdTypeResponsiveSearch     = "RESPONSIVE_SEARCH_AD"
	AdTypeResponsiveDisplay    = "RESPONSIVE_DISPLAY_AD"
	AdTypeDemandGenMultiAsset  = "DEMAND_GEN_MULTI_ASSET_AD"
	adTextFieldHeadlines       = "headlines"
	adTextFieldDescriptions    = "descriptions"
	adTextFieldLongHeadline    = "long_headline"
	adTextFieldBusinessName    = "business_name"
	adTextFieldPath1           = "path1"
	adTextFieldPath2           = "path2"
	adTextUnspecifiedPinnedFld = "UNSPECIFIED"
)

// ErrAdTextRefused marks an ads:mutate text update that Google DEFINITELY refused as a bad request
// (a 400 that is not only CONCURRENT_MODIFICATION, not after a retried 429): nothing was changed.
var ErrAdTextRefused = errors.New("google ads refused the ad text change")

// adTextFields is, per editable ad type, the request fields it takes, in the order the ad lists
// them. The wire names are the Ad oneof member's: responsive_search_ad.headlines and so on.
var adTextFields = map[string][]string{
	AdTypeResponsiveSearch:    {adTextFieldHeadlines, adTextFieldDescriptions, adTextFieldPath1, adTextFieldPath2},
	AdTypeResponsiveDisplay:   {adTextFieldHeadlines, adTextFieldLongHeadline, adTextFieldDescriptions, adTextFieldBusinessName},
	AdTypeDemandGenMultiAsset: {adTextFieldHeadlines, adTextFieldDescriptions, adTextFieldBusinessName},
}

// adTextOneof is the Ad oneof member's field name per type, for the update mask.
var adTextOneof = map[string]string{
	AdTypeResponsiveSearch:    "responsive_search_ad",
	AdTypeResponsiveDisplay:   "responsive_display_ad",
	AdTypeDemandGenMultiAsset: "demand_gen_multi_asset_ad",
}

// AdTextEditableFields returns the request fields this lever changes on an ad of adType, or nil
// when it does not change that type.
func AdTextEditableFields(adType string) []string {
	return slices.Clone(adTextFields[adType])
}

// AdTextLine is one headline or description. PinnedField is set only on a responsive search ad
// (HEADLINE_1..3, DESCRIPTION_1..2); empty means unpinned.
type AdTextLine struct {
	Text        string
	PinnedField string
}

// AdText is one ad's status and text as Google reports it.
type AdText struct {
	// CampaignStatus and ChannelType are the campaign's.
	CampaignStatus string
	ChannelType    string
	// Found is false when Google lists no such ad under the named ad group of this campaign.
	Found         bool
	AdGroupStatus string
	AdStatus      string
	AdType        string
	Headlines     []AdTextLine
	Descriptions  []AdTextLine
	LongHeadline  string
	BusinessName  string
	Path1         string
	Path2         string
}

// AdTextChange is a requested text change. A nil list or pointer leaves that field as it is; a
// list that is sent replaces the whole list; an empty Path1 or Path2 clears it.
type AdTextChange struct {
	Headlines    []AdTextLine
	Descriptions []AdTextLine
	LongHeadline *string
	BusinessName *string
	Path1        *string
	Path2        *string
}

// Empty reports whether the change names no field.
func (c AdTextChange) Empty() bool {
	return c.Headlines == nil && c.Descriptions == nil && c.LongHeadline == nil && c.BusinessName == nil &&
		c.Path1 == nil && c.Path2 == nil
}

// sent lists the request fields the change names, in a fixed order.
func (c AdTextChange) sent() []string {
	var out []string
	if c.Headlines != nil {
		out = append(out, adTextFieldHeadlines)
	}
	if c.LongHeadline != nil {
		out = append(out, adTextFieldLongHeadline)
	}
	if c.Descriptions != nil {
		out = append(out, adTextFieldDescriptions)
	}
	if c.BusinessName != nil {
		out = append(out, adTextFieldBusinessName)
	}
	if c.Path1 != nil {
		out = append(out, adTextFieldPath1)
	}
	if c.Path2 != nil {
		out = append(out, adTextFieldPath2)
	}
	return out
}

// AdTextPlan is a validated change: the ad's text after it, and the fields that differ.
type AdTextPlan struct {
	adType  string
	want    AdText
	changed []string
}

// Empty reports whether the ad already reads as asked, so nothing is sent.
func (p AdTextPlan) Empty() bool { return len(p.changed) == 0 }

// Changed returns the request fields the update sends, in the ad's order.
func (p AdTextPlan) Changed() []string { return slices.Clone(p.changed) }

// Want returns the ad's text once the update has landed.
func (p AdTextPlan) Want() AdText { return p.want }

// Matches reports whether a re-read shows every changed field as planned.
func (p AdTextPlan) Matches(after *AdText) bool {
	if after == nil || !after.Found || after.AdType != p.adType {
		return false
	}
	for _, f := range p.changed {
		if !adTextFieldEqual(f, p.want, *after) {
			return false
		}
	}
	return true
}

// PlanAdTextChange checks a change against the ad's type and the create path's text rules, and
// works out which fields differ from what Google holds. Only the fields sent are validated, so text
// set in Google Ads that this service would not write stays readable and unchanged; the rules that
// span fields (pins, path2 after path1) are checked on the result. The error text is
// service-authored and names the field or the rule.
func PlanAdTextChange(current *AdText, ch AdTextChange) (AdTextPlan, error) {
	if current == nil || !current.Found {
		return AdTextPlan{}, errors.New("google-ads: the ad was not read")
	}
	allowed, ok := adTextFields[current.AdType]
	if !ok {
		return AdTextPlan{}, fmt.Errorf("google-ads: this service does not change the text of a %s ad", adTypeLabel(current.AdType))
	}
	sent := ch.sent()
	if len(sent) == 0 {
		return AdTextPlan{}, errors.New("google-ads: the change names no field; send at least one of " + strings.Join(allowed, ", "))
	}
	for _, f := range sent {
		if !slices.Contains(allowed, f) {
			return AdTextPlan{}, fmt.Errorf("google-ads: a %s ad has no %s; it takes %s", adTypeLabel(current.AdType), f, strings.Join(allowed, ", "))
		}
	}
	want := *current
	var err error
	switch current.AdType {
	case AdTypeResponsiveSearch:
		err = planSearchAdText(&want, ch)
	case AdTypeResponsiveDisplay:
		err = planDisplayAdText(&want, ch)
	default:
		err = planDemandGenAdText(&want, ch)
	}
	if err != nil {
		return AdTextPlan{}, err
	}
	plan := AdTextPlan{adType: current.AdType, want: want}
	for _, f := range allowed {
		if slices.Contains(sent, f) && !adTextFieldEqual(f, want, *current) {
			plan.changed = append(plan.changed, f)
		}
	}
	return plan, nil
}

func planSearchAdText(want *AdText, ch AdTextChange) error {
	const channel = "responsive search ad"
	if ch.Headlines != nil {
		lines, err := validateAdTextLines(channel, "headline", ch.Headlines, minHeadlines, maxHeadlines, maxHeadlineWeight, headlinePinFields)
		if err != nil {
			return err
		}
		want.Headlines = lines
	}
	if ch.Descriptions != nil {
		lines, err := validateAdTextLines(channel, "description", ch.Descriptions, minDescriptions, maxDescriptions, maxDescriptionWeight, descriptionPinFields)
		if err != nil {
			return err
		}
		want.Descriptions = lines
	}
	// The pin fill rule spans every line of a kind, so it runs on the result whenever that list
	// is sent: Google refuses an ad whose pins leave a position unfillable.
	if ch.Headlines != nil {
		if err := checkAdTextPins("headline", want.Headlines, headlinePinFields); err != nil {
			return err
		}
	}
	if ch.Descriptions != nil {
		if err := checkAdTextPins("description", want.Descriptions, descriptionPinFields); err != nil {
			return err
		}
	}
	if ch.Path1 != nil {
		p, err := validateSearchAdPath("path1", *ch.Path1)
		if err != nil {
			return err
		}
		want.Path1 = p
	}
	if ch.Path2 != nil {
		p, err := validateSearchAdPath("path2", *ch.Path2)
		if err != nil {
			return err
		}
		want.Path2 = p
	}
	if (ch.Path1 != nil || ch.Path2 != nil) && want.Path2 != "" && want.Path1 == "" {
		return errors.New("google-ads search ad display path2 would be left without path1; Google renders path2 only after path1, so set path1 as well or clear path2")
	}
	return nil
}

func planDisplayAdText(want *AdText, ch AdTextChange) error {
	const channel = "responsive display ad"
	if ch.Headlines != nil {
		lines, err := validateAdTextLines(channel, "headline", ch.Headlines, minDisplayHeadlines, maxDisplayHeadlines, maxDisplayHeadlineWeight, nil)
		if err != nil {
			return err
		}
		want.Headlines = lines
	}
	if ch.LongHeadline != nil {
		s := strings.TrimSpace(*ch.LongHeadline)
		if s == "" {
			return errors.New("google-ads responsive display ad requires a long headline (Google marks the field required)")
		}
		if w := textWeight(s); w > maxDisplayLongHeadlineWeight {
			return fmt.Errorf("google-ads responsive display ad long headline %q has a display width of %d, exceeding the %d limit", capForError(s), w, maxDisplayLongHeadlineWeight)
		}
		want.LongHeadline = s
	}
	if ch.Descriptions != nil {
		lines, err := validateAdTextLines(channel, "description", ch.Descriptions, minDisplayDescriptions, maxDisplayDescriptions, maxDisplayDescriptionWeight, nil)
		if err != nil {
			return err
		}
		want.Descriptions = lines
	}
	if ch.BusinessName != nil {
		s, err := validateAdBusinessName("Display", *ch.BusinessName, maxDisplayBusinessNameWeight)
		if err != nil {
			return err
		}
		want.BusinessName = s
	}
	// Google's Display editorial rules, on the sent fields only, as the create checks them.
	check := func(field DisplayCopyField, n int, text string) error {
		why := DisplayCopyPolicyViolation(field, text)
		if why == "" {
			return nil
		}
		label := string(field)
		if n > 0 {
			label = fmt.Sprintf("%s %d", field, n)
		}
		return fmt.Errorf("google-ads responsive display ad %s %q %s; change the copy and send it again", label, capForError(text), why)
	}
	if ch.Headlines != nil {
		for i, h := range want.Headlines {
			if err := check(DisplayCopyHeadline, i+1, h.Text); err != nil {
				return err
			}
		}
	}
	if ch.LongHeadline != nil {
		if err := check(DisplayCopyLongHeadline, 0, want.LongHeadline); err != nil {
			return err
		}
	}
	if ch.Descriptions != nil {
		for i, d := range want.Descriptions {
			if err := check(DisplayCopyDescription, i+1, d.Text); err != nil {
				return err
			}
		}
	}
	if ch.BusinessName != nil {
		return check(DisplayCopyBusinessName, 0, want.BusinessName)
	}
	return nil
}

func planDemandGenAdText(want *AdText, ch AdTextChange) error {
	const channel = "Demand Gen ad"
	if ch.Headlines != nil {
		lines, err := validateAdTextLines(channel, "headline", ch.Headlines, minDemandGenHeadlines, maxDemandGenHeadlines, maxHeadlineWeight, nil)
		if err != nil {
			return err
		}
		want.Headlines = lines
	}
	if ch.Descriptions != nil {
		lines, err := validateAdTextLines(channel, "description", ch.Descriptions, minDemandGenDescriptions, maxDemandGenDescriptions, maxDescriptionWeight, nil)
		if err != nil {
			return err
		}
		want.Descriptions = lines
	}
	if ch.BusinessName != nil {
		s, err := validateAdBusinessName("Demand Gen", *ch.BusinessName, maxDemandGenBusinessNameWeight)
		if err != nil {
			return err
		}
		want.BusinessName = s
	}
	return nil
}

// validateAdTextLines applies validateCreativeText's count, width and duplicate rules to the
// lines, and checks each pin names a position of its kind. pinFields nil means the type takes no
// pin. A pin is upper-cased; the fill rule is checkAdTextPins's.
func validateAdTextLines(channel, label string, in []AdTextLine, min, max, maxWeight int, pinFields []string) ([]AdTextLine, error) {
	texts := make([]string, len(in))
	for i, l := range in {
		texts[i] = l.Text
	}
	clean, err := validateCreativeText(channel, label, texts, min, max, maxWeight)
	if err != nil {
		return nil, err
	}
	out := make([]AdTextLine, len(clean))
	for i, t := range clean {
		pin := strings.ToUpper(strings.TrimSpace(in[i].PinnedField))
		if pin != "" {
			if pinFields == nil {
				return nil, fmt.Errorf("google-ads %s %s %q has a pinned_field; only responsive search ads take pins", channel, label, capForError(t))
			}
			if !slices.Contains(pinFields, pin) {
				return nil, fmt.Errorf("google-ads: %s %q has pinned_field %q, which a %s cannot take (want one of %s)",
					label, capForError(t), capForError(in[i].PinnedField), label, strings.Join(pinFields, ", "))
			}
		}
		out[i] = AdTextLine{Text: t, PinnedField: pin}
	}
	return out, nil
}

// checkAdTextPins applies resolvePins's fill rule to lines that carry their own pins.
func checkAdTextPins(label string, lines []AdTextLine, fields []string) error {
	texts := make([]string, len(lines))
	var pins []TextPin
	for i, l := range lines {
		texts[i] = l.Text
		if l.PinnedField != "" {
			pins = append(pins, TextPin{Text: l.Text, PinnedField: l.PinnedField})
		}
	}
	_, err := resolvePins(label, texts, pins, fields)
	return err
}

func validateAdBusinessName(channel, raw string, maxWeight int) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("google-ads %s business name cannot be empty (Google marks the field required)", channel)
	}
	if w := textWeight(s); w > maxWeight {
		return "", fmt.Errorf("google-ads %s business name %q has a display width of %d, exceeding the %d limit", channel, capForError(s), w, maxWeight)
	}
	return s, nil
}

func adTypeLabel(t string) string {
	if t == "" {
		return "unreported type of"
	}
	return strings.ToLower(strings.ReplaceAll(t, "_", " "))
}

func adTextFieldEqual(field string, a, b AdText) bool {
	switch field {
	case adTextFieldHeadlines:
		return slices.Equal(a.Headlines, b.Headlines)
	case adTextFieldDescriptions:
		return slices.Equal(a.Descriptions, b.Descriptions)
	case adTextFieldLongHeadline:
		return a.LongHeadline == b.LongHeadline
	case adTextFieldBusinessName:
		return a.BusinessName == b.BusinessName
	case adTextFieldPath1:
		return a.Path1 == b.Path1
	case adTextFieldPath2:
		return a.Path2 == b.Path2
	}
	return false
}

// ---------------------------------------------------------------------------
// The read
// ---------------------------------------------------------------------------

type gaqlAdTextLine struct {
	Text        string `json:"text"`
	PinnedField string `json:"pinnedField"`
}

type gaqlAdTextRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	AdGroup struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	} `json:"adGroup"`
	AdGroupAd struct {
		Status string `json:"status"`
		Ad     struct {
			ID                 string `json:"id"`
			Type               string `json:"type"`
			ResponsiveSearchAd *struct {
				Headlines    []gaqlAdTextLine `json:"headlines"`
				Descriptions []gaqlAdTextLine `json:"descriptions"`
				Path1        string           `json:"path1"`
				Path2        string           `json:"path2"`
			} `json:"responsiveSearchAd"`
			ResponsiveDisplayAd *struct {
				Headlines    []gaqlAdTextLine `json:"headlines"`
				LongHeadline *gaqlAdTextLine  `json:"longHeadline"`
				Descriptions []gaqlAdTextLine `json:"descriptions"`
				BusinessName string           `json:"businessName"`
			} `json:"responsiveDisplayAd"`
			DemandGenMultiAssetAd *struct {
				Headlines    []gaqlAdTextLine `json:"headlines"`
				Descriptions []gaqlAdTextLine `json:"descriptions"`
				BusinessName string           `json:"businessName"`
			} `json:"demandGenMultiAssetAd"`
		} `json:"ad"`
	} `json:"adGroupAd"`
}

func adTextLines(in []gaqlAdTextLine) []AdTextLine {
	out := make([]AdTextLine, 0, len(in))
	for _, l := range in {
		pin := strings.TrimSpace(l.PinnedField)
		if pin == adTextUnspecifiedPinnedFld || pin == "UNKNOWN" {
			pin = ""
		}
		out = append(out, AdTextLine{Text: l.Text, PinnedField: pin})
	}
	return out
}

// GetAdText reads a campaign's status and channel, then ONE ad of it with its text. A pure read.
// Returns (nil, nil) when Google holds no such campaign, and Found false when the campaign holds
// no such ad under the named ad group. REMOVED campaigns, ad groups and ads are included so the
// caller can refuse them by status.
//
// VERSION-SCOPED to googleAdsAPIVersion: the text fields are Selectable on ad_group_ad at v26.
func (c *Client) GetAdText(ctx context.Context, campaignID, adGroupID, adID string) (*AdText, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	if !numericID(adGroupID) || !numericID(adID) {
		return nil, fmt.Errorf("google-ads: ad group id %q and ad id %q must be numeric", adGroupID, adID)
	}
	const op = "ad text"
	campRows, err := c.gaqlSearch(ctx, "SELECT campaign.id, campaign.status, campaign.advertising_channel_type FROM campaign WHERE campaign.id = "+campaignID+
		" AND campaign.status IN ('"+StatusEnabled+"', '"+StatusPaused+"', '"+StatusRemoved+"')")
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(campRows) == 0 {
		return nil, nil
	}
	if len(campRows) > 1 {
		return nil, fmt.Errorf("google-ads %s: expected at most 1 campaign row for campaign %s, got %d; refusing to trust this response", op, campaignID, len(campRows))
	}
	var camp gaqlAdStatusCampaignRow
	if err := c.decodeGuardedRow(campRows[0], 0, op, "campaign", &camp); err != nil {
		return nil, err
	}
	if camp.Campaign.ID != campaignID {
		return nil, fmt.Errorf("google-ads %s: asked for campaign %s, the row reports %q", op, campaignID, camp.Campaign.ID)
	}
	out := &AdText{
		CampaignStatus: strings.TrimSpace(camp.Campaign.Status),
		ChannelType:    strings.TrimSpace(camp.Campaign.AdvertisingChannelType),
	}
	rows, err := c.gaqlSearch(ctx, "SELECT campaign.id, ad_group.id, ad_group.status, ad_group_ad.status, ad_group_ad.ad.id, ad_group_ad.ad.type, "+
		"ad_group_ad.ad.responsive_search_ad.headlines, ad_group_ad.ad.responsive_search_ad.descriptions, "+
		"ad_group_ad.ad.responsive_search_ad.path1, ad_group_ad.ad.responsive_search_ad.path2, "+
		"ad_group_ad.ad.responsive_display_ad.headlines, ad_group_ad.ad.responsive_display_ad.long_headline, "+
		"ad_group_ad.ad.responsive_display_ad.descriptions, ad_group_ad.ad.responsive_display_ad.business_name, "+
		"ad_group_ad.ad.demand_gen_multi_asset_ad.headlines, ad_group_ad.ad.demand_gen_multi_asset_ad.descriptions, "+
		"ad_group_ad.ad.demand_gen_multi_asset_ad.business_name FROM ad_group_ad WHERE campaign.id = "+campaignID+
		" AND ad_group.id = "+adGroupID+" AND ad_group_ad.ad.id = "+adID+
		" AND ad_group.status IN ('ENABLED', 'PAUSED', 'REMOVED') AND ad_group_ad.status IN ('ENABLED', 'PAUSED', 'REMOVED')")
	if err != nil {
		return nil, fmt.Errorf("google-ads %s: %w", op, err)
	}
	if len(rows) == 0 {
		return out, nil
	}
	if len(rows) > 1 {
		return nil, fmt.Errorf("google-ads %s: ad %s~%s is reported %d times; refusing to trust this response", op, adGroupID, adID, len(rows))
	}
	var row gaqlAdTextRow
	if err := c.decodeGuardedRow(rows[0], 0, op, "ad", &row); err != nil {
		return nil, err
	}
	if row.Campaign.ID != campaignID || row.AdGroup.ID != adGroupID || row.AdGroupAd.Ad.ID != adID {
		return nil, fmt.Errorf("google-ads %s: asked for ad %s~%s of campaign %s, the row reports %q~%q of %q; the filter was not honoured",
			op, adGroupID, adID, campaignID, row.AdGroup.ID, row.AdGroupAd.Ad.ID, row.Campaign.ID)
	}
	out.Found = true
	out.AdGroupStatus = strings.TrimSpace(row.AdGroup.Status)
	out.AdStatus = strings.TrimSpace(row.AdGroupAd.Status)
	out.AdType = strings.TrimSpace(row.AdGroupAd.Ad.Type)
	ad := row.AdGroupAd.Ad
	switch out.AdType {
	case AdTypeResponsiveSearch:
		if a := ad.ResponsiveSearchAd; a != nil {
			out.Headlines, out.Descriptions = adTextLines(a.Headlines), adTextLines(a.Descriptions)
			out.Path1, out.Path2 = a.Path1, a.Path2
		}
	case AdTypeResponsiveDisplay:
		if a := ad.ResponsiveDisplayAd; a != nil {
			out.Headlines, out.Descriptions = adTextLines(a.Headlines), adTextLines(a.Descriptions)
			if a.LongHeadline != nil {
				out.LongHeadline = a.LongHeadline.Text
			}
			out.BusinessName = a.BusinessName
		}
	case AdTypeDemandGenMultiAsset:
		if a := ad.DemandGenMultiAssetAd; a != nil {
			out.Headlines, out.Descriptions = adTextLines(a.Headlines), adTextLines(a.Descriptions)
			out.BusinessName = a.BusinessName
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// The write
// ---------------------------------------------------------------------------

type searchAdTextUpdate struct {
	Headlines    []adTextAsset `json:"headlines,omitempty"`
	Descriptions []adTextAsset `json:"descriptions,omitempty"`
	// An empty path in the mask clears it, so omitempty is what clearing sends.
	Path1 string `json:"path1,omitempty"`
	Path2 string `json:"path2,omitempty"`
}

type displayAdTextUpdate struct {
	Headlines    []adTextAsset `json:"headlines,omitempty"`
	LongHeadline *adTextAsset  `json:"longHeadline,omitempty"`
	Descriptions []adTextAsset `json:"descriptions,omitempty"`
	BusinessName string        `json:"businessName,omitempty"`
}

type demandGenAdTextUpdate struct {
	Headlines    []adTextAsset `json:"headlines,omitempty"`
	Descriptions []adTextAsset `json:"descriptions,omitempty"`
	BusinessName string        `json:"businessName,omitempty"`
}

// adTextUpdate is the Ad sent in an ads:mutate update. Only the changed fields are set, and the
// update mask names exactly those, so images, URLs and every other field are left as they are.
type adTextUpdate struct {
	ResourceName          string                 `json:"resourceName"`
	ResponsiveSearchAd    *searchAdTextUpdate    `json:"responsiveSearchAd,omitempty"`
	ResponsiveDisplayAd   *displayAdTextUpdate   `json:"responsiveDisplayAd,omitempty"`
	DemandGenMultiAssetAd *demandGenAdTextUpdate `json:"demandGenMultiAssetAd,omitempty"`
}

func adTextAssets(lines []AdTextLine) []adTextAsset {
	out := make([]adTextAsset, len(lines))
	for i, l := range lines {
		out[i] = adTextAsset{Text: l.Text, PinnedField: l.PinnedField}
	}
	return out
}

// adTextOperation builds the one update operation for plan.
func (c *Client) adTextOperation(adID string, plan AdTextPlan) (mutateOperation, string) {
	name := "customers/" + c.account.CustomerID + "/ads/" + adID
	upd := adTextUpdate{ResourceName: name}
	w := plan.want
	has := func(f string) bool { return slices.Contains(plan.changed, f) }
	lines := func(f string, l []AdTextLine) []adTextAsset {
		if !has(f) {
			return nil
		}
		return adTextAssets(l)
	}
	scalar := func(f, v string) string {
		if !has(f) {
			return ""
		}
		return v
	}
	switch plan.adType {
	case AdTypeResponsiveSearch:
		upd.ResponsiveSearchAd = &searchAdTextUpdate{
			Headlines: lines(adTextFieldHeadlines, w.Headlines), Descriptions: lines(adTextFieldDescriptions, w.Descriptions),
			Path1: scalar(adTextFieldPath1, w.Path1), Path2: scalar(adTextFieldPath2, w.Path2),
		}
	case AdTypeResponsiveDisplay:
		d := &displayAdTextUpdate{
			Headlines: lines(adTextFieldHeadlines, w.Headlines), Descriptions: lines(adTextFieldDescriptions, w.Descriptions),
			BusinessName: scalar(adTextFieldBusinessName, w.BusinessName),
		}
		if has(adTextFieldLongHeadline) {
			d.LongHeadline = &adTextAsset{Text: w.LongHeadline}
		}
		upd.ResponsiveDisplayAd = d
	case AdTypeDemandGenMultiAsset:
		upd.DemandGenMultiAssetAd = &demandGenAdTextUpdate{
			Headlines: lines(adTextFieldHeadlines, w.Headlines), Descriptions: lines(adTextFieldDescriptions, w.Descriptions),
			BusinessName: scalar(adTextFieldBusinessName, w.BusinessName),
		}
	}
	mask := make([]string, 0, len(plan.changed))
	for _, f := range plan.changed {
		mask = append(mask, adTextOneof[plan.adType]+"."+f)
	}
	return mutateOperation{Update: upd, UpdateMask: strings.Join(mask, ",")}, name
}

// UpdateAdText sends ONE ads:mutate update of the plan's changed fields. The caller has read the
// ad on this connection, checked it belongs to the campaign, and planned the change against that
// read. Sent idempotent: the update sets whole fields, so re-applying it converges. A definite 400
// wraps ErrAdTextRefused; a failure after a 429 retry, a transport failure, or a 2xx that does not
// name the ad is UNCONFIRMED (IsOutcomeUnconfirmed).
//
// NOT probed live: built to the documented AdService.MutateAds shape. The deployment gate stays off
// until a validateOnly probe per ad type passes (#1101).
func (c *Client) UpdateAdText(ctx context.Context, adID string, plan AdTextPlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return err
	}
	adID = strings.TrimSpace(adID)
	if !numericID(adID) {
		return fmt.Errorf("google-ads: ad id %q must be numeric", adID)
	}
	if plan.Empty() {
		return errors.New("google-ads: the ad text plan changes nothing; nothing to send")
	}
	if _, ok := adTextOneof[plan.adType]; !ok {
		return fmt.Errorf("google-ads: this service does not change the text of a %s ad", adTypeLabel(plan.adType))
	}
	op, name := c.adTextOperation(adID, plan)
	body, retries, err := c.doRequestCounted(ctx, http.MethodPost, c.customerPath("ads:mutate"), mutateRequest{Operations: []mutateOperation{op}}, true)
	if err != nil {
		err = retriedUnconfirmed("ad text update", retries, fmt.Errorf("google-ads ad %s text update failed: %w", adID, err))
		var ae *apiError
		if !IsOutcomeUnconfirmed(err) && errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest &&
			!onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: %w", ErrAdTextRefused, err)
		}
		return err
	}
	if hasDuplicateKeys(body) {
		return &unconfirmedAdStatusMutateError{err: fmt.Errorf("google-ads ad %s text update was acknowledged with a response that declares a key twice", adID)}
	}
	if cerr := c.checkStatusMutateResults(body, "ads", "ad text", []string{name}, false); cerr != nil {
		return &unconfirmedAdStatusMutateError{err: cerr}
	}
	return nil
}
