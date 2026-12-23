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
	_ service.GoogleSearchThemesReader = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleSearchThemesWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsPMaxSearchThemesUpdateEnabled reports whether this deployment opted in to the
// Performance Max search theme change (C20, #1076). Read per call so it flips without a rebuild.
// Off by default: no search theme assetGroupSignals:mutate has been sent to a live Google Ads
// account from this lever.
func googleAdsPMaxSearchThemesUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled) == "true"
}

// searchThemesRefusalError carries a client-safe, service-authored reason for a refusal.
type searchThemesRefusalError struct {
	reason string
	err    error
}

func (e *searchThemesRefusalError) Error() string { return e.err.Error() }
func (e *searchThemesRefusalError) Unwrap() error { return e.err }

// SearchThemesRefusalReason returns the client-safe explanation of the refusal.
func (e *searchThemesRefusalError) SearchThemesRefusalReason() string { return e.reason }

// googleAdsSearchThemesRefused builds a refusal: sentinel is domain.ErrGoogleSearchThemesRejected
// (400), domain.ErrGoogleSearchThemesUnwritable (409) or domain.ErrGoogleAssetGroupAbsent (404).
func googleAdsSearchThemesRefused(reason string, cause, sentinel error) error {
	return &searchThemesRefusalError{reason: reason, err: fmt.Errorf("google ads search themes: %w: %w", cause, sentinel)}
}

// unconfirmedSearchThemesWriteError marks a search theme write that may have been applied.
type unconfirmedSearchThemesWriteError struct{ err error }

func (e *unconfirmedSearchThemesWriteError) Error() string {
	return "search theme write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedSearchThemesWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedSearchThemesWriteError) Unconfirmed() bool { return true }

// googleAdsSearchThemesClient applies googleAdsLocationsClient's guards with this lever's
// sentinels: provenance (fails closed before the connection is resolved), an addressable campaign
// id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsSearchThemesClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads search themes: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsSearchThemesRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleSearchThemesUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads search themes: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsSearchThemeGroupModel converts one asset group to the model.
func googleAdsSearchThemeGroupModel(g *googleads.SearchThemeAssetGroup) model.GoogleSearchThemeAssetGroup {
	return model.GoogleSearchThemeAssetGroup{ID: g.ID, Name: g.Name, Status: g.Status, Themes: g.ThemeTexts(), AudienceSignals: g.AudienceSignals}
}

// googleAdsSearchThemesCampaignRefusal is the shared campaign check of the read and the change:
// status and channel reported, not REMOVED, Performance Max. nil when the campaign qualifies.
func googleAdsSearchThemesCampaignRefusal(campaignID string, camp *googleads.BidStrategyState) error {
	switch {
	case camp.Status == "":
		return googleAdsSearchThemesRefused("Google Ads did not report the campaign's status, so its search themes cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleSearchThemesUnwritable)
	case strings.EqualFold(camp.Status, googleads.StatusRemoved):
		return googleAdsSearchThemesRefused("the campaign is removed in Google Ads, so its search themes cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleSearchThemesUnwritable)
	case camp.ChannelType != "PERFORMANCE_MAX":
		return googleAdsSearchThemesRefused("search themes belong to Performance Max asset groups, and this campaign is not Performance Max",
			fmt.Errorf("campaign %s is %q", campaignID, camp.ChannelType), domain.ErrGoogleSearchThemesUnwritable)
	}
	return nil
}

// ReadGoogleSearchThemes implements service.GoogleSearchThemesReader (C20, #1076): a Performance
// Max campaign's asset groups that are not REMOVED, each with its search themes and audience
// signal count. Three GAQL reads (the campaign's status and channel, its asset groups, their
// signals) on the creating customer's connection. A pure read, so no deployment gate. A campaign
// that is not Performance Max has no asset groups and is a 409.
func (d *GoogleAdsDispatcher) ReadGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleSearchThemes, error) {
	client, campaignID, err := d.googleAdsSearchThemesClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads search themes: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if camp.ChannelType != "PERFORMANCE_MAX" {
		return nil, googleAdsSearchThemesRefused("search themes belong to Performance Max asset groups, and this campaign is not Performance Max",
			fmt.Errorf("campaign %s is %q", campaignID, camp.ChannelType), domain.ErrGoogleSearchThemesUnwritable)
	}
	groups, err := client.ListSearchThemeAssetGroups(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads search themes: %w", err)
	}
	out := &model.GoogleSearchThemes{
		ChannelType: camp.ChannelType,
		Editable:    googleAdsCampaignCreatedHere(campaign) && googleAdsSearchThemesCampaignRefusal(campaignID, camp) == nil,
		AssetGroups: make([]model.GoogleSearchThemeAssetGroup, 0, len(groups)),
	}
	for i := range groups {
		out.AssetGroups = append(out.AssetGroups, googleAdsSearchThemeGroupModel(&groups[i]))
	}
	return out, nil
}

// WriteGoogleSearchThemes implements service.GoogleSearchThemesWriter (C20, #1076): it sets one
// asset group's search themes in ONE atomic assetGroupSignals:mutate of removes and creates, and
// returns the group read back.
//
// GUARDS, all before any write, in the location change's order: the gate (400); provenance, an
// addressable id and the creating customer (409); no creation evidence (409); the campaign read:
// present (404), status and channel reported, not REMOVED, Performance Max (409); the asset group
// is a live group of this campaign (404); the create path's theme rules (400). A group already
// holding exactly the themes asked for is answered without a write. After the mutate the group is
// re-read; a re-read that fails, loses the group or disagrees with the plan is UNCONFIRMED (503).
// Nothing is persisted on the row.
//
// The audience signal and every asset are left as they are. The row's recorded signal ids (the
// create's AssetGroupSignalIDs step evidence) are not rewritten: they record what the create
// made, and nothing reads them to decide a write.
func (d *GoogleAdsDispatcher) WriteGoogleSearchThemes(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleSearchThemesChange) (*model.GoogleSearchThemesResult, error) {
	if !googleAdsPMaxSearchThemesUpdateEnabled() {
		return nil, googleAdsSearchThemesRefused(fmt.Sprintf("Google Ads search theme changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsPMaxSearchThemesUpdateEnabled), errors.New("deployment gate off"), domain.ErrGoogleSearchThemesRejected)
	}
	groupID := strings.TrimSpace(change.AssetGroupID)
	if err := googleads.ValidateCampaignID(groupID); err != nil {
		return nil, googleAdsSearchThemesRefused("the asset group id must be Google's numeric asset group id",
			err, domain.ErrGoogleSearchThemesRejected)
	}
	client, campaignID, err := d.googleAdsSearchThemesClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsSearchThemesRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its search themes are managed in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleSearchThemesUnwritable)
	}
	camp, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads search themes: read campaign: %w", err)
	}
	if camp == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if rErr := googleAdsSearchThemesCampaignRefusal(campaignID, camp); rErr != nil {
		return nil, rErr
	}
	groups, err := client.ListSearchThemeAssetGroups(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads search themes: read asset groups: %w", err)
	}
	current := findSearchThemeGroup(groups, groupID)
	if current == nil {
		return nil, googleAdsSearchThemesRefused("the campaign has no live asset group with this id in Google Ads",
			fmt.Errorf("campaign %s holds no asset group %s that is not REMOVED", campaignID, groupID), domain.ErrGoogleAssetGroupAbsent)
	}
	plan, err := googleads.PlanSearchThemeChange(current, change.Themes)
	if err != nil {
		// The planner's text is service-authored: it names the theme or the rule.
		return nil, googleAdsSearchThemesRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrGoogleSearchThemesRejected)
	}
	if plan.Empty() {
		return &model.GoogleSearchThemesResult{AssetGroup: googleAdsSearchThemeGroupModel(current)}, nil
	}
	if err := client.UpdateSearchThemes(ctx, campaignID, plan); err != nil {
		werr := fmt.Errorf("write google ads search themes for campaign %s asset group %s: %w", campaignID, groupID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedSearchThemesWriteError{err: werr}
		case errors.Is(err, googleads.ErrSearchThemesRefused):
			return nil, googleAdsSearchThemesRefused("Google Ads refused the new search themes for this asset group; nothing was changed", werr, domain.ErrGoogleSearchThemesRejected)
		}
		return nil, werr
	}
	// The mutate was acknowledged, so a re-read that fails or disagrees leaves the outcome
	// UNCONFIRMED, not refused.
	afterGroups, err := client.ListSearchThemeAssetGroups(ctx, campaignID)
	if err != nil {
		return nil, &unconfirmedSearchThemesWriteError{err: fmt.Errorf("campaign %s asset group %s: the change was acknowledged but the re-read failed: %w", campaignID, groupID, err)}
	}
	after := findSearchThemeGroup(afterGroups, groupID)
	if after == nil {
		return nil, &unconfirmedSearchThemesWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but asset group %s is not found on the re-read", campaignID, groupID)}
	}
	if !plan.Matches(after) {
		return nil, &unconfirmedSearchThemesWriteError{err: fmt.Errorf("campaign %s asset group %s: the change was acknowledged but the group reads back %d theme(s), not the %d planned",
			campaignID, groupID, len(after.ThemeTexts()), len(plan.Want()))}
	}
	return &model.GoogleSearchThemesResult{AssetGroup: googleAdsSearchThemeGroupModel(after), Added: plan.Added(), Removed: plan.Removed()}, nil
}

// findSearchThemeGroup returns the group with id, or nil.
func findSearchThemeGroup(groups []googleads.SearchThemeAssetGroup, id string) *googleads.SearchThemeAssetGroup {
	for i := range groups {
		if groups[i].ID == id {
			return &groups[i]
		}
	}
	return nil
}
