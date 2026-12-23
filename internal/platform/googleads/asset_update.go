// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package googleads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/utm"
)

// Live sitelink, callout and structured snippet change (C19 / G32, #1069): read a campaign's
// campaign-level links of those three field types, and set one or more of the types to a new
// full list. Google treats this asset content as fixed, so a changed entry is a NEW asset, a new
// campaignAsset link, and the removal of the old link. Everything goes in ONE atomic
// googleAds:mutate, sent once: the asset creates (by temporary id), then the new links, then the
// removes, so the new entries are added before the old ones go and nothing is half-applied. The
// old assets stay in the account, unlinked, as the create path's comment on createCampaignAssets
// describes.
//
// The full new list of each type sent goes through validateAssetPlan, the create path's rules,
// for the campaign's channel: the caps, the text limits, the duplicates, the sitelink URL rules
// and tagging, and which types the channel takes (Search and Performance Max all three, Demand
// Gen sitelinks only). A type not sent is left exactly as it is. Links whose source is not the
// advertiser (Google's automatically created assets) are reported and never removed.

// ErrAssetsRefused marks an asset googleAds:mutate Google DEFINITELY refused: the request is
// atomic, so nothing was changed. Google's own error codes are not surfaced.
var ErrAssetsRefused = errors.New("google ads refused the campaign asset change")

// assetSourceAdvertiser is campaign_asset.source for a link the advertiser made. Any other
// reported source (AUTOMATICALLY_CREATED) is Google's own and is left alone.
const assetSourceAdvertiser = "ADVERTISER"

// Asset types the live change edits, in the caller vocabulary.
const (
	AssetTypeSitelinks          = "sitelinks"
	AssetTypeCallouts           = "callouts"
	AssetTypeStructuredSnippets = "structured_snippets"
)

// assetTypeFieldTypes maps the caller vocabulary to Google's AssetFieldType.
var assetTypeFieldTypes = map[string]string{
	AssetTypeSitelinks:          assetFieldSitelink,
	AssetTypeCallouts:           assetFieldCallout,
	AssetTypeStructuredSnippets: assetFieldStructuredSnippet,
}

// CampaignAssetLink is one campaign-level SITELINK, CALLOUT or STRUCTURED_SNIPPET link and the
// content of the asset it links.
type CampaignAssetLink struct {
	// ResourceName is the campaignAsset resource name
	// (customers/{cid}/campaignAssets/{campaign}~{asset}~{fieldType}).
	ResourceName string
	// AssetID is the linked asset's id.
	AssetID string
	// FieldType is SITELINK, CALLOUT or STRUCTURED_SNIPPET.
	FieldType string
	// Status is campaign_asset.status (ENABLED, PAUSED); never REMOVED.
	Status string
	// Automatic is true when Google, not the advertiser, made the link. Never removed here.
	Automatic bool
	// Exactly one of these is set, by FieldType. A sitelink's FinalURL is the asset's first
	// final URL.
	Sitelink *Sitelink
	Callout  string
	Snippet  *StructuredSnippet
	// key is the content identity the planner diffs on.
	key string
}

// CampaignAssetState is a campaign's campaign-level sitelink, callout and snippet links, sorted
// by field type and then asset id.
type CampaignAssetState struct {
	Links []CampaignAssetLink
}

// OfType returns the links of one field type, in order.
func (s *CampaignAssetState) OfType(fieldType string) []CampaignAssetLink {
	out := []CampaignAssetLink{}
	if s == nil {
		return out
	}
	for _, l := range s.Links {
		if l.FieldType == fieldType {
			out = append(out, l)
		}
	}
	return out
}

// Automatic is how many links Google made itself.
func (s *CampaignAssetState) Automatic() int {
	n := 0
	if s != nil {
		for _, l := range s.Links {
			if l.Automatic {
				n++
			}
		}
	}
	return n
}

// DisabledTypes returns the caller types (sorted) holding an advertiser link that is not
// ENABLED. The change refuses to plan such a type: a paused entry serves nothing, so whether to
// keep it is not this change's call.
func (s *CampaignAssetState) DisabledTypes() []string {
	set := map[string]bool{}
	if s != nil {
		for _, l := range s.Links {
			if !l.Automatic && l.Status != StatusEnabled {
				set[assetTypeFor(l.FieldType)] = true
			}
		}
	}
	out := make([]string, 0, len(set))
	for t := range set {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

func assetTypeFor(fieldType string) string {
	for t, f := range assetTypeFieldTypes {
		if f == fieldType {
			return t
		}
	}
	return ""
}

// AssetEditableTypes is the sorted set of caller types the live change accepts on this
// advertising_channel_type: the create path's per-channel set (validateAssetPlan). nil for a
// channel that takes none of them.
func AssetEditableTypes(channelType string) []string {
	switch channelType {
	case advertisingChannelSearch, advertisingChannelPerformanceMax:
		return []string{AssetTypeCallouts, AssetTypeSitelinks, AssetTypeStructuredSnippets}
	case advertisingChannelDemandGen:
		return []string{AssetTypeSitelinks}
	}
	return nil
}

// assetKey is the content identity of an asset of one field type: two links with the same key
// render the same extension. Fields this service does not set (schedules, URL suffixes) are not
// part of it, so a link carrying them is kept when its text and destination are asked for again.
func assetKey(fieldType string, a assetCreate) string {
	var b strings.Builder
	b.WriteString(fieldType)
	b.WriteByte(0)
	switch {
	case a.SitelinkAsset != nil:
		for _, s := range []string{a.SitelinkAsset.LinkText, a.SitelinkAsset.Description1, a.SitelinkAsset.Description2} {
			b.WriteString(s)
			b.WriteByte(0)
		}
		b.WriteString(strings.Join(a.FinalURLs, "\x01"))
	case a.CalloutAsset != nil:
		b.WriteString(a.CalloutAsset.CalloutText)
	case a.StructuredSnippetAsset != nil:
		b.WriteString(a.StructuredSnippetAsset.Header)
		b.WriteByte(0)
		b.WriteString(strings.Join(a.StructuredSnippetAsset.Values, "\x01"))
	}
	return b.String()
}

// gaqlCampaignAssetRow is one row of the campaign asset read.
type gaqlCampaignAssetRow struct {
	Campaign struct {
		ID string `json:"id"`
	} `json:"campaign"`
	CampaignAsset struct {
		ResourceName string `json:"resourceName"`
		FieldType    string `json:"fieldType"`
		Status       string `json:"status"`
		Source       string `json:"source"`
	} `json:"campaignAsset"`
	Asset struct {
		ID            string   `json:"id"`
		FinalURLs     []string `json:"finalUrls"`
		SitelinkAsset *struct {
			LinkText     string `json:"linkText"`
			Description1 string `json:"description1"`
			Description2 string `json:"description2"`
		} `json:"sitelinkAsset"`
		CalloutAsset *struct {
			CalloutText string `json:"calloutText"`
		} `json:"calloutAsset"`
		StructuredSnippetAsset *struct {
			Header string   `json:"header"`
			Values []string `json:"values"`
		} `json:"structuredSnippetAsset"`
	} `json:"asset"`
}

// campaignAssetQueryFields is the SELECT list of ListCampaignExtensionAssets. VERSION-SCOPED to
// googleAdsAPIVersion (v26). NOT probed live (#1069): the field names are Google's documented
// campaign_asset and asset fields; the probe on the issue checks the query runs.
const campaignAssetQueryFields = "campaign.id, campaign_asset.resource_name, campaign_asset.field_type, " +
	"campaign_asset.status, campaign_asset.source, asset.id, asset.final_urls, " +
	"asset.sitelink_asset.link_text, asset.sitelink_asset.description1, asset.sitelink_asset.description2, " +
	"asset.callout_asset.callout_text, asset.structured_snippet_asset.header, asset.structured_snippet_asset.values"

// ListCampaignExtensionAssets reads a campaign's campaign-level SITELINK, CALLOUT and
// STRUCTURED_SNIPPET links that are not REMOVED. A pure read. Every filter is re-checked on each
// row, and a row this client cannot vouch for (another campaign, another field type, a link name
// that does not name this campaign and asset, missing content, a repeated link) fails the whole
// read: a link read as absent would be created again, and one read as present would never be
// removed.
func (c *Client) ListCampaignExtensionAssets(ctx context.Context, campaignID string) (*CampaignAssetState, error) {
	if err := c.validateAccountIDs(); err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	query := "SELECT " + campaignAssetQueryFields + " FROM campaign_asset WHERE campaign.id = " + campaignID +
		" AND campaign_asset.field_type IN ('" + assetFieldSitelink + "', '" + assetFieldCallout + "', '" + assetFieldStructuredSnippet + "')" +
		" AND campaign_asset.status != '" + StatusRemoved + "'"
	rows, err := c.gaqlSearch(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("google-ads campaign assets: %w", err)
	}
	st := &CampaignAssetState{Links: []CampaignAssetLink{}}
	seen := map[string]bool{}
	for i, raw := range rows {
		if !utf8.Valid(raw) || hasUnpairedSurrogateEscape(raw) || hasDuplicateKeys(raw) {
			return nil, fmt.Errorf("google-ads campaign assets: row %d for campaign %s cannot be decoded intact; refusing to trust it", i, campaignID)
		}
		var row gaqlCampaignAssetRow
		if uErr := json.Unmarshal(raw, &row); uErr != nil {
			return nil, fmt.Errorf("google-ads campaign assets: decode row %d: %w", i, uErr)
		}
		link, lerr := c.campaignAssetLinkFromRow(campaignID, row)
		if lerr != nil {
			return nil, fmt.Errorf("google-ads campaign assets: row %d for campaign %s %s; refusing to trust this response", i, campaignID, lerr)
		}
		if seen[link.ResourceName] {
			return nil, fmt.Errorf("google-ads campaign assets: campaign %s reports link %s twice; refusing to trust this response", campaignID, capForError(link.ResourceName))
		}
		seen[link.ResourceName] = true
		st.Links = append(st.Links, link)
	}
	sort.Slice(st.Links, func(a, b int) bool {
		if st.Links[a].FieldType != st.Links[b].FieldType {
			return st.Links[a].FieldType < st.Links[b].FieldType
		}
		return st.Links[a].AssetID < st.Links[b].AssetID
	})
	return st, nil
}

// campaignAssetLinkFromRow checks one row and converts it. The error text completes "row N for
// campaign X ...".
func (c *Client) campaignAssetLinkFromRow(campaignID string, row gaqlCampaignAssetRow) (CampaignAssetLink, error) {
	ca := row.CampaignAsset
	gotCampaign, gotAsset, gotField := c.campaignAssetID(ca.ResourceName)
	switch {
	case row.Campaign.ID != campaignID:
		return CampaignAssetLink{}, fmt.Errorf("reports campaign %q", capForError(row.Campaign.ID))
	case ca.FieldType != assetFieldSitelink && ca.FieldType != assetFieldCallout && ca.FieldType != assetFieldStructuredSnippet:
		return CampaignAssetLink{}, fmt.Errorf("is a %q link", capForError(ca.FieldType))
	case gotCampaign != campaignID || gotAsset == "" || gotAsset != row.Asset.ID || gotField != ca.FieldType:
		return CampaignAssetLink{}, fmt.Errorf("names link %q, not this campaign's %s link of asset %q", capForError(ca.ResourceName), ca.FieldType, capForError(row.Asset.ID))
	case ca.Status == "" || ca.Status == StatusRemoved:
		return CampaignAssetLink{}, fmt.Errorf("reports status %q", capForError(ca.Status))
	}
	link := CampaignAssetLink{
		ResourceName: ca.ResourceName,
		AssetID:      gotAsset,
		FieldType:    ca.FieldType,
		Status:       ca.Status,
		// An absent source is read as the advertiser's: every link this service makes is, and
		// treating an unknown one as Google's would keep it out of the change for good.
		Automatic: ca.Source != "" && ca.Source != assetSourceAdvertiser,
	}
	var content assetCreate
	switch ca.FieldType {
	case assetFieldSitelink:
		s := row.Asset.SitelinkAsset
		if s == nil || s.LinkText == "" || len(row.Asset.FinalURLs) == 0 {
			return CampaignAssetLink{}, errors.New("is a sitelink with no link text or final URL")
		}
		link.Sitelink = &Sitelink{Text: s.LinkText, Description1: s.Description1, Description2: s.Description2, FinalURL: row.Asset.FinalURLs[0]}
		content = assetCreate{FinalURLs: row.Asset.FinalURLs, SitelinkAsset: &sitelinkAsset{LinkText: s.LinkText, Description1: s.Description1, Description2: s.Description2}}
	case assetFieldCallout:
		s := row.Asset.CalloutAsset
		if s == nil || s.CalloutText == "" {
			return CampaignAssetLink{}, errors.New("is a callout with no text")
		}
		link.Callout = s.CalloutText
		content = assetCreate{CalloutAsset: &calloutAsset{CalloutText: s.CalloutText}}
	default:
		s := row.Asset.StructuredSnippetAsset
		if s == nil || s.Header == "" || len(s.Values) == 0 {
			return CampaignAssetLink{}, errors.New("is a structured snippet with no header or values")
		}
		link.Snippet = &StructuredSnippet{Header: s.Header, Values: append([]string{}, s.Values...)}
		content = assetCreate{StructuredSnippetAsset: &structuredSnippetAsset{Header: s.Header, Values: s.Values}}
	}
	link.key = assetKey(ca.FieldType, content)
	return link, nil
}

// AssetURLTags are what a new sitelink's destination is tagged with, as at create
// (CampaignInput.finalURLTags): the brief's event, the HubSpot token, the project, the bare brief
// id as the utm_campaign fallback, and the campaign's name as utm_term.
type AssetURLTags struct {
	EventName           string
	EventSlug           string
	HSToken             string
	Project             string
	UTMCampaignFallback string
	CampaignName        string
}

// AssetChange is a requested change: for each type in Set, the full new list (empty clears the
// type). A type not in Set is left as it is.
type AssetChange struct {
	Set                map[string]bool
	Sitelinks          []Sitelink
	Callouts           []string
	StructuredSnippets []StructuredSnippet
}

// AssetChangePlan is a validated live asset change.
type AssetChangePlan struct {
	// creates are the new assets, in send order, and fieldTypes their link's field type,
	// positionally paired.
	creates    []assetCreate
	fieldTypes []string
	// remove are the campaignAsset resource names to remove, sorted.
	remove []string
	// want is, for each field type changed, the sorted content keys after the change.
	want map[string][]string
}

// Added is how many links the plan creates.
func (p AssetChangePlan) Added() int { return len(p.creates) }

// Removed is how many links the plan removes.
func (p AssetChangePlan) Removed() int { return len(p.remove) }

// Empty reports whether every type sent is already exactly as asked.
func (p AssetChangePlan) Empty() bool { return p.Added() == 0 && p.Removed() == 0 }

// Matches reports whether a re-read shows, for every type changed, exactly the planned advertiser
// links, each ENABLED.
func (p AssetChangePlan) Matches(st *CampaignAssetState) bool {
	if st == nil {
		return false
	}
	for fieldType, want := range p.want {
		got := []string{}
		for _, l := range st.OfType(fieldType) {
			if l.Automatic {
				continue
			}
			if l.Status != StatusEnabled {
				return false
			}
			got = append(got, l.key)
		}
		sort.Strings(got)
		if !equalStrings(got, want) {
			return false
		}
	}
	return true
}

// PlanAssetChange validates a live change against the create path's rules and diffs it against
// the current links. The returned error's text is service-authored and safe to return to a
// caller.
//
// Refused: a channel that takes none of the three types, a type the channel does not take, a
// type holding a link that is not ENABLED, and anything validateAssetPlan refuses on the full new
// list of a type.
func PlanAssetChange(channelType string, current *CampaignAssetState, change AssetChange, tags AssetURLTags) (AssetChangePlan, error) {
	editable := AssetEditableTypes(channelType)
	kind, ok := campaignKindForChannel(channelType)
	if !ok || editable == nil {
		return AssetChangePlan{}, fmt.Errorf("google-ads: this client does not change the sitelinks, callouts or structured snippets of a %q campaign", capForError(channelType))
	}
	if current == nil {
		return AssetChangePlan{}, errors.New("google-ads: the campaign's current assets were not read")
	}
	types := make([]string, 0, len(change.Set))
	for t, set := range change.Set {
		if !set {
			continue
		}
		if _, known := assetTypeFieldTypes[t]; !known {
			return AssetChangePlan{}, fmt.Errorf("google-ads: %q is not an asset type this change edits", capForError(t))
		}
		types = append(types, t)
	}
	sort.Strings(types)
	if len(types) == 0 {
		return AssetChangePlan{}, errors.New("google-ads: name at least one of sitelinks, callouts or structured_snippets to change")
	}
	for _, t := range types {
		if !containsString(editable, t) {
			return AssetChangePlan{}, fmt.Errorf("google-ads: a %s campaign takes only %s at the campaign level, not %s", strings.ToLower(capForError(channelType)), strings.Join(editable, ", "), t)
		}
	}
	for _, t := range current.DisabledTypes() {
		if containsString(types, t) {
			return AssetChangePlan{}, fmt.Errorf("google-ads: the campaign has %s that are not enabled; enable or remove them in Google Ads first", t)
		}
	}
	// The full new list of each type sent goes through the create path's rules, for this
	// channel. A type not sent contributes nothing, so its current links are not re-judged.
	in := CampaignInput{EventName: tags.EventName, EventSlug: tags.EventSlug, HSToken: tags.HSToken,
		Project: tags.Project, UTMCampaignFallback: tags.UTMCampaignFallback}
	in.utmTerm = utm.CampaignNameTerm(tags.CampaignName)
	if change.Set[AssetTypeSitelinks] {
		in.Sitelinks = change.Sitelinks
	}
	if change.Set[AssetTypeCallouts] {
		in.Callouts = change.Callouts
	}
	if change.Set[AssetTypeStructuredSnippets] {
		in.StructuredSnippets = change.StructuredSnippets
	}
	asked, err := validateAssetPlan(kind, in)
	if err != nil {
		return AssetChangePlan{}, err
	}
	// A sitelink that already names its utm_campaign keeps it byte for byte. At create the
	// HubSpot token replaces any utm_campaign, but here the token on record (the brief's) may not
	// be the one the campaign was created with (an envelope hsToken is not recorded), so applying
	// it would retag an unchanged sitelink and move its clicks to another HubSpot campaign.
	if err := keepSitelinkCampaignTags(kind, in, asked); err != nil {
		return AssetChangePlan{}, err
	}
	wantByType := map[string]map[string]int{} // field type -> key -> index in asked
	for _, t := range types {
		wantByType[assetTypeFieldTypes[t]] = map[string]int{}
	}
	for i := range asked.assets {
		wantByType[asked.fieldTypes[i]][assetKey(asked.fieldTypes[i], asked.assets[i])] = i
	}
	plan := AssetChangePlan{remove: []string{}, want: map[string][]string{}}
	kept := map[int]bool{}
	for _, l := range current.Links {
		want, changed := wantByType[l.FieldType]
		if !changed || l.Automatic {
			continue
		}
		if i, ok := want[l.key]; ok && !kept[i] {
			kept[i] = true
			continue
		}
		// No longer asked for, or a second link with the same content.
		plan.remove = append(plan.remove, l.ResourceName)
	}
	sort.Strings(plan.remove)
	for i := range asked.assets {
		if !kept[i] {
			plan.creates = append(plan.creates, asked.assets[i])
			plan.fieldTypes = append(plan.fieldTypes, asked.fieldTypes[i])
		}
	}
	for fieldType, want := range wantByType {
		keys := make([]string, 0, len(want))
		for k := range want {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		plan.want[fieldType] = keys
	}
	return plan, nil
}

// keepSitelinkCampaignTags re-tags each planned sitelink whose caller URL carries a non-empty
// utm_campaign with that value as the token, so EncodeQuery writes it back unchanged. validateAssetPlan
// plans the sitelinks first and in input order, so asked.assets[i] is in.Sitelinks[i].
func keepSitelinkCampaignTags(kind string, in CampaignInput, asked assetPlan) error {
	for i, s := range in.Sitelinks {
		existing := rawQueryValue(strings.TrimSpace(s.FinalURL), "utm_campaign")
		if existing == "" {
			continue
		}
		tags := in.finalURLTags(utmMediumFor(kind), utmContentSitelink)
		tags.hsToken = existing
		text := strings.TrimSpace(s.Text)
		finalURL, err := buildTaggedFinalURL(fmt.Sprintf("sitelink %q destination URL", text), s.FinalURL, tags)
		if err != nil {
			return fmt.Errorf("google-ads sitelink %d is unservable: %w", i, err)
		}
		if n := len(finalURL); n > maxFinalURLBytes {
			return fmt.Errorf("google-ads sitelink %q destination URL is %d bytes, exceeding the %d limit", text, n, maxFinalURLBytes)
		}
		asked.assets[i].FinalURLs = []string{finalURL}
	}
	return nil
}

// rawQueryValue is the first non-empty value of key in rawURL's query, as written (not decoded).
// "" when the URL does not parse or holds none.
func rawQueryValue(rawURL, key string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(u.RawQuery, "&") {
		k, v, _ := strings.Cut(part, "=")
		if k == key && v != "" {
			return v
		}
	}
	return ""
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// tempAssetCreate is an asset create addressed by a temporary resource name, so a link in the
// same googleAds:mutate can name it.
type tempAssetCreate struct {
	ResourceName string `json:"resourceName"`
	assetCreate
}

// UpdateCampaignExtensionAssets applies plan in ONE atomic googleAds:mutate (partialFailure
// off): every new asset by temporary id, then every new campaignAsset link, then every remove, so
// the new entries exist before the old ones go. Sent once: a create is not idempotent, so a 429
// is never retried. The caller has read the campaign's links on this connection and planned
// against them.
//
// Errors: a definite refusal wraps ErrAssetsRefused (nothing changed); a failure that may have
// been applied, or a 2xx that does not name each operation's result, is UNCONFIRMED
// (IsOutcomeUnconfirmed); nothing sent is NotAttempted.
//
// NOT probed live (#1069): the asset and link creates are the create path's (#461, #474, #477),
// the remove is a campaignAsset resource name, and the deployment gate stays off until the
// validateOnly probe on the issue passes. The dispatcher re-reads the links after this call.
//
// ORDER (PROBE NEEDED): the adds go first, as the C19 brief asks. The request is atomic, so the
// order does not decide what a failure leaves behind; what the probe must settle is whether
// Google checks operations one at a time. If it does, an edit that keeps a sitelink's text (a
// new description or URL) briefly holds two links with the same text, and an edit on a campaign
// at the 20 cap briefly holds 21, and either would come back as a definite refusal (nothing
// changed). Flip the order to removes first if the probe on #1069 shows that.
//
// The outcome markers are the negative keyword edits' (notAttemptedNegativeKeywordError,
// unconfirmedNegativeKeywordError), shared on purpose, as negative_edits.go and
// location_update.go share them: IsOutcomeUnconfirmed keys on their methods, not their names.
func (c *Client) UpdateCampaignExtensionAssets(ctx context.Context, campaignID string, plan AssetChangePlan) error {
	if err := c.validateAccountIDs(); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return &notAttemptedNegativeKeywordError{err: err}
	}
	if plan.Empty() {
		return nil
	}
	linkPrefix := "customers/" + c.account.CustomerID + "/campaignAssets/" + campaignID + "~"
	for _, name := range plan.remove {
		if !strings.HasPrefix(name, linkPrefix) {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads: link %q is not a campaign asset of campaign %s", capForError(name), campaignID)}
		}
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads campaign asset change aborted before any request (context already done; campaign %s unchanged): %w", campaignID, ctxErr)}
	}
	campaignResource := "customers/" + c.account.CustomerID + "/campaigns/" + campaignID
	n := len(plan.creates)
	ops := make([]googleAdsMutateOperation, 0, 2*n+len(plan.remove))
	for i := range plan.creates {
		ops = append(ops, googleAdsMutateOperation{AssetOperation: &mutateOperation{
			Create: tempAssetCreate{ResourceName: c.searchTempAssetName(i), assetCreate: plan.creates[i]},
		}})
	}
	for i := range plan.creates {
		ops = append(ops, googleAdsMutateOperation{CampaignAssetOperation: &mutateOperation{Create: campaignAssetCreate{
			Campaign:  campaignResource,
			Asset:     c.searchTempAssetName(i),
			FieldType: plan.fieldTypes[i],
		}}})
	}
	for _, name := range plan.remove {
		ops = append(ops, googleAdsMutateOperation{CampaignAssetOperation: &mutateOperation{Remove: name}})
	}
	resp, err := c.doRequest(ctx, http.MethodPost, c.customerPath("googleAds:mutate"), googleAdsMutateRequest{MutateOperations: ops}, false)
	if err != nil {
		if ProbeNotSent(err) || RequestNotTransmitted(err) {
			return &notAttemptedNegativeKeywordError{err: fmt.Errorf("google-ads campaign asset change was not sent (campaign %s unchanged): %w", campaignID, err)}
		}
		if createOutcomeAmbiguous(err) {
			return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads campaign asset change UNCONFIRMED (campaign %s; it may have been applied — verify in Google Ads before retrying): %w", campaignID, err)}
		}
		var ae *apiError
		if errors.As(err, &ae) && ae.StatusCode == http.StatusBadRequest && !onlyConcurrentModification(ae.ErrorCodes) {
			return fmt.Errorf("%w: google-ads campaign asset change failed (campaign %s; the request is atomic, so nothing changed): %w", ErrAssetsRefused, campaignID, err)
		}
		return fmt.Errorf("google-ads campaign asset change failed (campaign %s; the request is atomic, so nothing changed): %w", campaignID, err)
	}
	unconfirmed := func(why string) error {
		return &unconfirmedNegativeKeywordError{err: fmt.Errorf("google-ads campaign asset change UNCONFIRMED (campaign %s; %s — verify in Google Ads before retrying)", campaignID, why)}
	}
	if !utf8.Valid(resp) || hasUnpairedSurrogateEscape(resp) || hasDuplicateKeys(resp) {
		return unconfirmed("2xx with an ambiguous mutate response")
	}
	var results googleAdsMutateResponse
	if uErr := json.Unmarshal(resp, &results); uErr != nil || len(results.MutateOperationResponses) != len(ops) {
		return unconfirmed("2xx with a malformed or short mutate response")
	}
	// Each result must name what its operation addressed: an asset of this account (each once,
	// since the planned contents are distinct), its link under this campaign and field type, and
	// each removed link by name.
	assetIDs := make([]string, n)
	seen := newResultIDSet(n)
	for i := 0; i < n; i++ {
		r := results.MutateOperationResponses[i].AssetResult
		id := ""
		if r != nil {
			id = c.assetID(r.ResourceName)
		}
		if id == "" {
			return unconfirmed(fmt.Sprintf("result %d is not an asset of this account", i))
		}
		if dup := seen.repeat(id, i); dup != "" {
			return unconfirmed(dup)
		}
		assetIDs[i] = id
	}
	for i := 0; i < n; i++ {
		r := results.MutateOperationResponses[n+i].CampaignAssetResult
		if r == nil || r.ResourceName != linkPrefix+assetIDs[i]+"~"+plan.fieldTypes[i] {
			return unconfirmed(fmt.Sprintf("result %d is not the %s link of asset %s", n+i, plan.fieldTypes[i], assetIDs[i]))
		}
	}
	for j, name := range plan.remove {
		r := results.MutateOperationResponses[2*n+j].CampaignAssetResult
		if r == nil || r.ResourceName != name {
			return unconfirmed(fmt.Sprintf("result %d does not name the removed link", 2*n+j))
		}
	}
	return nil
}
