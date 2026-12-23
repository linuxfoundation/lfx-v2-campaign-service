// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

var (
	_ service.GoogleCampaignAssetsReader = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleCampaignAssetsWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsAssetUpdateEnabled reports whether this deployment opted in to the Google Ads
// sitelink, callout and snippet change (C19, #1069). Read per call so it flips without a rebuild.
// Off by default: no such googleAds:mutate has been sent to a live account from this lever.
func googleAdsAssetUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAssetUpdateEnabled) == "true"
}

// assetsRefusalError carries a client-safe, service-authored reason for a refusal.
type assetsRefusalError struct {
	reason string
	err    error
}

func (e *assetsRefusalError) Error() string { return e.err.Error() }
func (e *assetsRefusalError) Unwrap() error { return e.err }

// AssetsRefusalReason returns the client-safe explanation of the refusal.
func (e *assetsRefusalError) AssetsRefusalReason() string { return e.reason }

// googleAdsAssetsRefused builds a refusal: sentinel is domain.ErrGoogleAssetsRejected (400) or
// domain.ErrGoogleAssetsUnwritable (409).
func googleAdsAssetsRefused(reason string, cause, sentinel error) error {
	return &assetsRefusalError{reason: reason, err: fmt.Errorf("google ads campaign assets: %w: %w", cause, sentinel)}
}

// unconfirmedAssetsWriteError marks an asset write that may have been applied.
type unconfirmedAssetsWriteError struct{ err error }

func (e *unconfirmedAssetsWriteError) Error() string {
	return "asset write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedAssetsWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedAssetsWriteError) Unconfirmed() bool { return true }

// googleAdsAssetsClient applies googleAdsLocationsClient's guards with this lever's sentinels:
// provenance (fails closed before the connection is resolved), an addressable campaign id, then
// a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsAssetsClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads campaign assets: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsAssetsRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleAssetsUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads campaign assets: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsCampaignAssetsModel converts a read to the model. editable is whether the campaign
// itself accepts the change; the types holding a paused link are left out of EditableTypes.
func googleAdsCampaignAssetsModel(channelType string, st *googleads.CampaignAssetState, editable bool) *model.GoogleCampaignAssets {
	out := &model.GoogleCampaignAssets{
		ChannelType:        channelType,
		Sitelinks:          []model.GoogleSitelink{},
		Callouts:           []model.GoogleCallout{},
		StructuredSnippets: []model.GoogleStructuredSnippet{},
		AutomaticLinks:     st.Automatic(),
		EditableTypes:      []string{},
	}
	for _, l := range st.Links {
		if l.Automatic {
			continue
		}
		switch {
		case l.Sitelink != nil:
			out.Sitelinks = append(out.Sitelinks, model.GoogleSitelink{AssetID: l.AssetID, Text: l.Sitelink.Text,
				Description1: l.Sitelink.Description1, Description2: l.Sitelink.Description2, FinalURL: l.Sitelink.FinalURL, Status: l.Status})
		case l.Snippet != nil:
			out.StructuredSnippets = append(out.StructuredSnippets, model.GoogleStructuredSnippet{AssetID: l.AssetID,
				Header: l.Snippet.Header, Values: append([]string{}, l.Snippet.Values...), Status: l.Status})
		default:
			out.Callouts = append(out.Callouts, model.GoogleCallout{AssetID: l.AssetID, Text: l.Callout, Status: l.Status})
		}
	}
	if editable {
		disabled := st.DisabledTypes()
		for _, t := range googleads.AssetEditableTypes(channelType) {
			if !containsAssetType(disabled, t) {
				out.EditableTypes = append(out.EditableTypes, t)
			}
		}
	}
	out.Editable = len(out.EditableTypes) > 0
	return out
}

func containsAssetType(list []string, t string) bool {
	for _, v := range list {
		if v == t {
			return true
		}
	}
	return false
}

// googleAdsCampaignAssetsEditable reports whether the change would accept this campaign, from
// what the read already holds.
func googleAdsCampaignAssetsEditable(campaign *model.Campaign, camp *googleads.BidStrategyState) bool {
	return googleAdsCampaignCreatedHere(campaign) && camp.Status != "" &&
		!strings.EqualFold(camp.Status, googleads.StatusRemoved) && googleads.AssetEditableTypes(camp.ChannelType) != nil
}

// ReadGoogleCampaignAssets implements service.GoogleCampaignAssetsReader (C19, #1069): the
// campaign's campaign-level sitelinks, callouts and structured snippets. Two GAQL reads (the
// campaign's status and channel, then its links) on the creating customer's connection. A pure
// read, so no deployment gate.
func (d *GoogleAdsDispatcher) ReadGoogleCampaignAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleCampaignAssets, error) {
	client, campaignID, err := d.googleAdsAssetsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign assets: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	st, err := client.ListCampaignExtensionAssets(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign assets: %w", err)
	}
	return googleAdsCampaignAssetsModel(camp.ChannelType, st, googleAdsCampaignAssetsEditable(campaign, camp)), nil
}

// googleAdsAssetChange converts the model change to the client's.
func googleAdsAssetChange(change model.GoogleCampaignAssetsChange) googleads.AssetChange {
	out := googleads.AssetChange{Set: map[string]bool{}, Callouts: change.Callouts}
	for t, set := range change.Set {
		out.Set[t] = set
	}
	for _, s := range change.Sitelinks {
		out.Sitelinks = append(out.Sitelinks, googleads.Sitelink{Text: s.Text, Description1: s.Description1, Description2: s.Description2, FinalURL: s.FinalURL})
	}
	for _, s := range change.StructuredSnippets {
		out.StructuredSnippets = append(out.StructuredSnippets, googleads.StructuredSnippet{Header: s.Header, Values: s.Values})
	}
	return out
}

// WriteGoogleCampaignAssets implements service.GoogleCampaignAssetsWriter (C19, #1069): for each
// type named, it sets a live campaign's campaign-level links of that type to the full new list,
// in ONE atomic googleAds:mutate of asset creates, link creates and link removes (adds first), and
// returns the links read back.
//
// GUARDS, all before any write, in the location change's order: the gate (400); provenance, an
// addressable id and the creating customer (409); no creation evidence (409); the brief's fields
// for the sitelink URL tags (400); the campaign read: present (404), status and channel
// reported, not REMOVED, a channel that takes some of these types (409); a paused link of a type
// being changed (409); the create path's asset rules for the channel (400). A campaign already
// holding exactly what was asked is answered without a write. After the mutate the links are
// re-read; a re-read that fails or disagrees with the plan is UNCONFIRMED (503). Nothing is
// persisted on the row.
//
// A new sitelink's destination is tagged as at create: the brief's event slug or name, its
// HubSpot token (an envelope hsToken sent only with the create request is not on record), the
// project, the bare brief id as fallback, and the campaign's recorded name as utm_term. A
// destination that already carries a utm_campaign, utm_term or utm_content keeps it byte for
// byte (the HubSpot token included), so a sitelink read back and sent again is unchanged. The
// brief's event details are read only when sitelinks are sent.
func (d *GoogleAdsDispatcher) WriteGoogleCampaignAssets(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, brief *model.CampaignBrief, change model.GoogleCampaignAssetsChange) (*model.GoogleCampaignAssets, error) {
	if !googleAdsAssetUpdateEnabled() {
		return nil, googleAdsAssetsRefused(fmt.Sprintf("Google Ads sitelink, callout and snippet changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsAssetUpdateEnabled), errors.New("deployment gate off"), domain.ErrGoogleAssetsRejected)
	}
	client, campaignID, err := d.googleAdsAssetsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsAssetsRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its sitelinks, callouts and snippets are managed in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleAssetsUnwritable)
	}
	if brief == nil {
		return nil, fmt.Errorf("write google ads campaign assets: campaign %s: no brief was given", campaignID)
	}
	// The brief's event fields only tag new sitelinks, so they are read only when sitelinks are
	// sent: a callout or snippet change, or a clear, does not depend on them.
	var bf briefFields
	if len(change.Sitelinks) > 0 {
		if bf, err = decodeBriefFields(brief); err != nil {
			return nil, googleAdsAssetsRefused("the brief's event details could not be read, so the new sitelinks cannot be tagged; save the brief's event details again", err, domain.ErrGoogleAssetsRejected)
		}
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign assets: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case camp.Status == "":
		return nil, googleAdsAssetsRefused("Google Ads did not report the campaign's status, so its assets cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleAssetsUnwritable)
	case strings.EqualFold(camp.Status, googleads.StatusRemoved):
		return nil, googleAdsAssetsRefused("the campaign is removed in Google Ads, so its assets cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleAssetsUnwritable)
	case camp.ChannelType == "":
		return nil, googleAdsAssetsRefused("Google Ads did not report the campaign's type, so which assets it takes cannot be established",
			fmt.Errorf("campaign %s reported no advertising_channel_type", campaignID), domain.ErrGoogleAssetsUnwritable)
	case googleads.AssetEditableTypes(camp.ChannelType) == nil:
		return nil, googleAdsAssetsRefused(fmt.Sprintf("this service does not change the sitelinks, callouts or snippets of a %s campaign", strings.ToLower(camp.ChannelType)),
			fmt.Errorf("campaign %s is %s", campaignID, camp.ChannelType), domain.ErrGoogleAssetsUnwritable)
	}
	current, err := client.ListCampaignExtensionAssets(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign assets: read assets: %w", err)
	}
	clientChange := googleAdsAssetChange(change)
	for _, t := range current.DisabledTypes() {
		if clientChange.Set[t] {
			return nil, googleAdsAssetsRefused(fmt.Sprintf("the campaign has %s that are paused in Google Ads, so the full list cannot be planned safely; enable or remove them there first", strings.ReplaceAll(t, "_", " ")),
				fmt.Errorf("campaign %s has a non-ENABLED %s link", campaignID, t), domain.ErrGoogleAssetsUnwritable)
		}
	}
	tags := googleads.AssetURLTags{EventName: bf.EventName, EventSlug: brief.EventSlug, HSToken: bf.HSToken,
		Project: brief.ProjectID, UTMCampaignFallback: brief.ID, CampaignName: campaign.CampaignName}
	plan, err := googleads.PlanAssetChange(camp.ChannelType, current, clientChange, tags)
	if err != nil {
		// The planner's and validateAssetPlan's text is service-authored: it names the entry, the
		// type or the rule.
		return nil, googleAdsAssetsRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrGoogleAssetsRejected)
	}
	if plan.Empty() {
		return googleAdsCampaignAssetsModel(camp.ChannelType, current, true), nil
	}
	if err := client.UpdateCampaignExtensionAssets(ctx, campaignID, plan); err != nil {
		werr := fmt.Errorf("write google ads campaign assets for campaign %s: %w", campaignID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedAssetsWriteError{err: werr}
		case errors.Is(err, googleads.ErrAssetsRefused):
			return nil, googleAdsAssetsRefused("Google Ads refused the new sitelinks, callouts or snippets for this campaign; nothing was changed", werr, domain.ErrGoogleAssetsRejected)
		}
		return nil, werr
	}
	// The mutate was acknowledged, so a re-read that fails or disagrees leaves the outcome
	// UNCONFIRMED, not refused.
	after, err := client.ListCampaignExtensionAssets(ctx, campaignID)
	switch {
	case err != nil:
		return nil, &unconfirmedAssetsWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the re-read failed: %w", campaignID, err)}
	case !plan.Matches(after):
		return nil, &unconfirmedAssetsWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the re-read does not show exactly the planned links", campaignID)}
	}
	out := googleAdsCampaignAssetsModel(camp.ChannelType, after, true)
	out.Added, out.Removed = plan.Added(), plan.Removed()
	return out, nil
}
