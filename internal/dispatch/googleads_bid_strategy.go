// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"encoding/json"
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
	_ service.BidStrategyReader = (*GoogleAdsDispatcher)(nil)
	_ service.BidStrategyWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsBidStrategyUpdateEnabled reports whether this deployment opted in to the Google Ads
// bid strategy lever (G27, #954). Read per call so it flips without a rebuild. Off by default: no
// bid strategy campaigns:mutate has been sent to a live Google Ads account.
func googleAdsBidStrategyUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsBidStrategyUpdateEnabled) == "true"
}

// bidStrategyRefusalError carries a client-safe, service-authored reason for a refusal.
type bidStrategyRefusalError struct {
	reason string
	err    error
}

func (e *bidStrategyRefusalError) Error() string { return e.err.Error() }
func (e *bidStrategyRefusalError) Unwrap() error { return e.err }

// BidStrategyRefusalReason returns the client-safe explanation of the refusal.
func (e *bidStrategyRefusalError) BidStrategyRefusalReason() string { return e.reason }

// googleAdsBidStrategyRefused builds a refusal: sentinel is domain.ErrBidStrategyRejected (400)
// or domain.ErrBidStrategyUnwritable (409).
func googleAdsBidStrategyRefused(reason string, cause, sentinel error) error {
	return &bidStrategyRefusalError{reason: reason, err: fmt.Errorf("google ads campaign bid strategy: %w: %w", cause, sentinel)}
}

// unconfirmedBidStrategyWriteError marks a bid strategy write that may have been applied.
type unconfirmedBidStrategyWriteError struct{ err error }

func (e *unconfirmedBidStrategyWriteError) Error() string {
	return "bid strategy write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedBidStrategyWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedBidStrategyWriteError) Unconfirmed() bool { return true }

// googleAdsBidStrategyClient applies the guards shared by the read and the write, in the order
// ReadSearchTerms uses: provenance (fails closed before the connection is resolved), an
// addressable campaign id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsBidStrategyClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*googleads.Client, string, error) {
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads campaign bid strategy: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsBidStrategyRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrBidStrategyUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads campaign bid strategy: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsCampaignCreatedHere reports whether the row carries positive evidence that this
// service created the campaign: no adoption marker AND a recorded campaign budget id. Only the
// create path makes a budget; both adoption paths record none (adopt-campaign's blob is the
// customer scope, and a dispatch-time adoption of an existing campaign records no budget), and a
// row adopted before the marker existed carries no marker either. An unreadable blob is not
// evidence.
func googleAdsCampaignCreatedHere(campaign *model.Campaign) bool {
	if campaign == nil || len(campaign.Result) == 0 || model.CampaignAdopted(campaign) {
		return false
	}
	var blob struct {
		CampaignBudgetID string `json:"campaignBudgetId"`
	}
	if err := json.Unmarshal(campaign.Result, &blob); err != nil {
		return false
	}
	return strings.TrimSpace(blob.CampaignBudgetID) != ""
}

// googleAdsBidStrategyModel converts a read to the model, with the channel's allowed set.
func googleAdsBidStrategyModel(st *googleads.BidStrategyState) *model.GoogleBidStrategy {
	out := &model.GoogleBidStrategy{
		ChannelType: st.ChannelType,
		GoogleType:  st.GoogleType,
		Strategy:    st.Strategy,
		Portfolio:   st.Portfolio,
		TargetCPA:   float64(st.TargetCPAMicros) / 1_000_000,
		TargetROAS:  st.TargetROAS,
	}
	if !st.Portfolio && !strings.EqualFold(st.Status, googleads.StatusRemoved) {
		out.AllowedStrategies = googleads.AllowedBidStrategies(st.ChannelType, googleAdsDGTargetROASEnabled())
	}
	return out
}

// ReadBidStrategy implements service.BidStrategyReader for Google Ads (G27, #954): the campaign's
// current bidding strategy and target, and the strategies the create path offers on its channel.
// A pure read, so no deployment gate (as ReadSearchTerms).
func (d *GoogleAdsDispatcher) ReadBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleBidStrategy, error) {
	client, campaignID, err := d.googleAdsBidStrategyClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	st, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("read google ads campaign bid strategy: %w", err)
	}
	if st == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	out := googleAdsBidStrategyModel(st)
	if !googleAdsCampaignCreatedHere(campaign) {
		out.AllowedStrategies = nil
	}
	return out, nil
}

// WriteBidStrategy implements service.BidStrategyWriter for Google Ads (G27, #954): it switches a
// live campaign this service created to change.Strategy, with its optional target, in ONE
// campaigns:mutate, and returns the campaign's bidding as written.
//
// GUARDS, all before any write: the gate (400); provenance, an addressable id and the creating
// customer (409); no creation evidence, as on an adopted campaign (409); the campaign read on the
// connection: present (404), not REMOVED, not on a portfolio strategy, its channel reported
// (409); the create path's strategy set and target rules for that channel (400). A campaign
// already bidding exactly as asked is answered without a write. After the mutate the campaign is
// re-read and the re-read is returned; one that fails or disagrees with the plan is UNCONFIRMED.
// Google's definite refusal is a 400; a 429-retried, transport or unusable-2xx failure is
// UNCONFIRMED (503). Nothing is persisted.
//
// An ad group's or keyword's stored CPC bid is left as it is: Google keeps it under an automated
// strategy and bids it again after a switch back to manual-cpc.
func (d *GoogleAdsDispatcher) WriteBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.BidStrategyChange) (*model.GoogleBidStrategy, error) {
	if !googleAdsBidStrategyUpdateEnabled() {
		return nil, googleAdsBidStrategyRefused(fmt.Sprintf("Google Ads bid strategy changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsBidStrategyUpdateEnabled), errors.New("deployment gate off"), domain.ErrBidStrategyRejected)
	}
	client, campaignID, err := d.googleAdsBidStrategyClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsBidStrategyRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its bid strategy is managed in Google Ads",
			errors.New("no creation evidence"), domain.ErrBidStrategyUnwritable)
	}
	st, err := client.GetCampaignBidStrategy(ctx, campaignID)
	if err != nil {
		return nil, fmt.Errorf("write google ads campaign bid strategy: read campaign: %w", err)
	}
	if st == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	switch {
	case st.Status == "":
		return nil, googleAdsBidStrategyRefused("Google Ads did not report the campaign's status, so its bid strategy cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrBidStrategyUnwritable)
	case strings.EqualFold(st.Status, googleads.StatusRemoved):
		return nil, googleAdsBidStrategyRefused("the campaign is removed in Google Ads, so its bid strategy cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrBidStrategyUnwritable)
	case st.Portfolio:
		return nil, googleAdsBidStrategyRefused("the campaign uses a portfolio bid strategy shared with other campaigns; change it in Google Ads",
			fmt.Errorf("campaign %s is on a portfolio strategy", campaignID), domain.ErrBidStrategyUnwritable)
	case st.ChannelType == "":
		return nil, googleAdsBidStrategyRefused("Google Ads did not report the campaign's type, so which strategies it takes cannot be established",
			fmt.Errorf("campaign %s reported no advertising_channel_type", campaignID), domain.ErrBidStrategyUnwritable)
	}
	plan, err := googleads.PlanBidStrategyChange(st.ChannelType, change.Strategy, change.TargetCPA, change.TargetROAS,
		googleAdsDGTargetROASEnabled())
	if err != nil {
		// The planner's text is service-authored: it names the strategy, the channel and the bound.
		return nil, googleAdsBidStrategyRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrBidStrategyRejected)
	}
	written := &googleads.BidStrategyState{
		Status:          st.Status,
		ChannelType:     st.ChannelType,
		GoogleType:      st.GoogleType,
		Strategy:        plan.Strategy(),
		TargetCPAMicros: plan.TargetCPAMicros(),
		TargetROAS:      plan.TargetROAS(),
	}
	if plan.Matches(st) {
		return googleAdsBidStrategyModel(written), nil
	}
	if err := client.UpdateCampaignBidStrategy(ctx, campaignID, plan); err != nil {
		werr := fmt.Errorf("write google ads campaign bid strategy for campaign %s: %w", campaignID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedBidStrategyWriteError{err: werr}
		case errors.Is(err, googleads.ErrBidStrategyRefused):
			return nil, googleAdsBidStrategyRefused("Google Ads refused the new bid strategy for this campaign; nothing was changed", werr, domain.ErrBidStrategyRejected)
		}
		return nil, werr
	}
	// Re-read rather than report the plan: a mask Google accepts without selecting the new
	// strategy would otherwise be reported as written. The mutate was acknowledged, so a read
	// that fails or disagrees leaves the outcome UNCONFIRMED, not refused.
	after, err := client.GetCampaignBidStrategy(ctx, campaignID)
	switch {
	case err != nil:
		return nil, &unconfirmedBidStrategyWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the re-read failed: %w", campaignID, err)}
	case after == nil:
		return nil, &unconfirmedBidStrategyWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the campaign no longer reads back", campaignID)}
	case !plan.Matches(after):
		return nil, &unconfirmedBidStrategyWriteError{err: fmt.Errorf("campaign %s: the change was acknowledged but the campaign reads back as %q (%s), not %q",
			campaignID, after.Strategy, after.GoogleType, plan.Strategy())}
	}
	return googleAdsBidStrategyModel(after), nil
}
