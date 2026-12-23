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
	_ service.GoogleAdTextReader = (*GoogleAdsDispatcher)(nil)
	_ service.GoogleAdTextWriter = (*GoogleAdsDispatcher)(nil)
)

// googleAdsAdTextUpdateEnabled reports whether this deployment opted in to the Google Ads ad text
// change (C17 step 2, #1101). Read per call so it flips without a rebuild. Off by default: no
// ads:mutate has been sent to a live Google Ads account from this lever.
func googleAdsAdTextUpdateEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdTextUpdateEnabled) == "true"
}

// adTextRefusalError carries a client-safe, service-authored reason for a refusal.
type adTextRefusalError struct {
	reason string
	err    error
}

func (e *adTextRefusalError) Error() string { return e.err.Error() }
func (e *adTextRefusalError) Unwrap() error { return e.err }

// AdTextRefusalReason returns the client-safe explanation of the refusal.
func (e *adTextRefusalError) AdTextRefusalReason() string { return e.reason }

// googleAdsAdTextRefused builds a refusal: sentinel is domain.ErrGoogleAdTextRejected (400) or
// domain.ErrGoogleAdTextUnwritable (409).
func googleAdsAdTextRefused(reason string, cause, sentinel error) error {
	return &adTextRefusalError{reason: reason, err: fmt.Errorf("google ads ad text: %w: %w", cause, sentinel)}
}

// unconfirmedAdTextWriteError marks an ad text write that may have been applied.
type unconfirmedAdTextWriteError struct{ err error }

func (e *unconfirmedAdTextWriteError) Error() string {
	return "ad text write outcome is unconfirmed (it may have been applied): " + e.err.Error()
}
func (e *unconfirmedAdTextWriteError) Unwrap() error     { return e.err }
func (e *unconfirmedAdTextWriteError) Unconfirmed() bool { return true }

// googleAdsAdTextClient applies the ad schedule change's guards with this lever's sentinels: the
// ids are numeric, provenance (fails closed before the connection is resolved), an addressable
// campaign id, then a connection that resolves to the creating customer.
func (d *GoogleAdsDispatcher) googleAdsAdTextClient(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID string) (*googleads.Client, string, error) {
	if !googleAdsNumericID(adGroupID) || !googleAdsNumericID(adID) {
		return nil, "", googleAdsAdTextRefused("the ad group id and ad id must be Google's numeric ids",
			fmt.Errorf("ad group %q, ad %q", adGroupID, adID), domain.ErrGoogleAdTextRejected)
	}
	created := googleAdsCreationCustomerID(campaign)
	if created == "" {
		return nil, "", fmt.Errorf("google ads ad text: campaign %s does not record which customer it was created under: %w",
			campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	campaignID := strings.TrimSpace(campaign.PlatformCampaignID)
	if err := googleads.ValidateCampaignID(campaignID); err != nil {
		return nil, "", googleAdsAdTextRefused("the campaign's recorded Google Ads id cannot address a request",
			err, domain.ErrGoogleAdTextUnwritable)
	}
	client, err := d.resolveGoogleAdsClient(ctx, projectID, platform, campaign)
	if err != nil {
		return nil, "", err
	}
	if created != client.CustomerID() {
		return nil, "", fmt.Errorf("google ads ad text: campaign %s was created under customer %s but the project's current connection resolves to customer %s: %w",
			campaignID, created, client.CustomerID(), domain.ErrCampaignAccountMismatch)
	}
	return client, campaignID, nil
}

// googleAdsAdTextEditable reports whether the change would accept this ad, from the read.
func googleAdsAdTextEditable(campaign *model.Campaign, t *googleads.AdText) bool {
	return googleAdsCampaignCreatedHere(campaign) && t.Found && t.CampaignStatus != "" &&
		t.CampaignStatus != googleads.StatusRemoved && t.AdStatus != googleads.StatusRemoved &&
		t.AdGroupStatus != googleads.StatusRemoved && len(googleads.AdTextEditableFields(t.AdType)) > 0
}

func googleAdsAdTextLinesModel(in []googleads.AdTextLine) []model.GoogleAdTextLine {
	out := make([]model.GoogleAdTextLine, 0, len(in))
	for _, l := range in {
		out = append(out, model.GoogleAdTextLine{Text: l.Text, PinnedField: l.PinnedField})
	}
	return out
}

func googleAdsAdTextLines(in []model.GoogleAdTextLine) []googleads.AdTextLine {
	if in == nil {
		return nil
	}
	out := make([]googleads.AdTextLine, 0, len(in))
	for _, l := range in {
		out = append(out, googleads.AdTextLine{Text: l.Text, PinnedField: l.PinnedField})
	}
	return out
}

// googleAdsAdTextModel converts a read to the model.
func googleAdsAdTextModel(adGroupID, adID string, t *googleads.AdText, editable bool) *model.GoogleAdText {
	fields := googleads.AdTextEditableFields(t.AdType)
	if fields == nil {
		fields = []string{}
	}
	return &model.GoogleAdText{
		AdGroupID: adGroupID, AdID: adID, AdType: t.AdType, Status: t.AdStatus, AdGroupStatus: t.AdGroupStatus,
		Editable: editable, EditableFields: fields,
		Headlines: googleAdsAdTextLinesModel(t.Headlines), Descriptions: googleAdsAdTextLinesModel(t.Descriptions),
		LongHeadline: t.LongHeadline, BusinessName: t.BusinessName, Path1: t.Path1, Path2: t.Path2,
		UpdatedFields: []string{},
	}
}

// readGoogleAdText reads the ad and refuses an absent campaign (404) or an ad Google does not list
// under the named ad group of this campaign (409).
func readGoogleAdText(ctx context.Context, client *googleads.Client, campaignID, adGroupID, adID string) (*googleads.AdText, error) {
	t, err := client.GetAdText(ctx, campaignID, adGroupID, adID)
	if err != nil {
		return nil, fmt.Errorf("google ads ad text: read: %w", err)
	}
	if t == nil {
		return nil, fmt.Errorf("%w: google-ads campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	if !t.Found {
		return nil, googleAdsAdTextRefused(fmt.Sprintf("Google Ads lists no ad %s under ad group %s of this campaign", adID, adGroupID),
			fmt.Errorf("ad %s~%s not under campaign %s", adGroupID, adID, campaignID), domain.ErrGoogleAdTextUnwritable)
	}
	return t, nil
}

// ReadGoogleAdText implements service.GoogleAdTextReader (C17 step 2, #1101): one ad's text and
// whether the change accepts it. Two GAQL reads on the creating customer's connection. A pure
// read, so no deployment gate.
func (d *GoogleAdsDispatcher) ReadGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adGroupID, adID string) (*model.GoogleAdText, error) {
	client, campaignID, err := d.googleAdsAdTextClient(ctx, projectID, platform, campaign, adGroupID, adID)
	if err != nil {
		return nil, err
	}
	t, err := readGoogleAdText(ctx, client, campaignID, adGroupID, adID)
	if err != nil {
		return nil, err
	}
	return googleAdsAdTextModel(adGroupID, adID, t, googleAdsAdTextEditable(campaign, t)), nil
}

// WriteGoogleAdText implements service.GoogleAdTextWriter (C17 step 2, #1101): it changes ONE
// live ad's text in ONE ads:mutate update and returns the ad read back. The ad keeps its id.
//
// GUARDS, all before any write, in the ad schedule change's order: the gate (400); numeric ids
// (400); provenance, an addressable id and the creating customer (409); no creation evidence
// (409); the read: campaign present (404), its status reported and not REMOVED, the ad listed
// under the named ad group of this campaign, neither it nor its ad group REMOVED, and of a type
// this lever edits (409); the create path's text rules for that type (400). An ad already reading
// as asked is answered without a write. After the mutate the ad is re-read; a re-read that fails
// or disagrees with the plan is UNCONFIRMED (503). Nothing is persisted on the row.
func (d *GoogleAdsDispatcher) WriteGoogleAdText(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.GoogleAdTextChange) (*model.GoogleAdText, error) {
	if !googleAdsAdTextUpdateEnabled() {
		return nil, googleAdsAdTextRefused(fmt.Sprintf("Google Ads ad text changes are disabled on this deployment (%s is not \"true\"); ask an operator to set it",
			constants.EnvGoogleAdsAdTextUpdateEnabled), errors.New("deployment gate off"), domain.ErrGoogleAdTextRejected)
	}
	adGroupID, adID := strings.TrimSpace(change.AdGroupID), strings.TrimSpace(change.AdID)
	client, campaignID, err := d.googleAdsAdTextClient(ctx, projectID, platform, campaign, adGroupID, adID)
	if err != nil {
		return nil, err
	}
	if !googleAdsCampaignCreatedHere(campaign) {
		return nil, googleAdsAdTextRefused("this campaign was not created by this service (it was adopted, or its record shows no budget this service made), so its ads are changed in Google Ads",
			errors.New("no creation evidence"), domain.ErrGoogleAdTextUnwritable)
	}
	current, err := readGoogleAdText(ctx, client, campaignID, adGroupID, adID)
	if err != nil {
		return nil, err
	}
	switch {
	case current.CampaignStatus == "":
		return nil, googleAdsAdTextRefused("Google Ads did not report the campaign's status, so its ads cannot be changed safely",
			fmt.Errorf("campaign %s reported no status", campaignID), domain.ErrGoogleAdTextUnwritable)
	case current.CampaignStatus == googleads.StatusRemoved:
		return nil, googleAdsAdTextRefused("the campaign is removed in Google Ads, so its ads cannot be changed",
			fmt.Errorf("campaign %s is REMOVED", campaignID), domain.ErrGoogleAdTextUnwritable)
	case current.AdStatus == googleads.StatusRemoved || current.AdGroupStatus == googleads.StatusRemoved:
		return nil, googleAdsAdTextRefused("the ad or its ad group is removed in Google Ads, so its text cannot be changed",
			fmt.Errorf("ad %s~%s is %s, its ad group %s", adGroupID, adID, current.AdStatus, current.AdGroupStatus), domain.ErrGoogleAdTextUnwritable)
	case len(googleads.AdTextEditableFields(current.AdType)) == 0:
		label := strings.ToLower(strings.ReplaceAll(current.AdType, "_", " "))
		if label == "" {
			label = "unreported type of"
		}
		return nil, googleAdsAdTextRefused(fmt.Sprintf("this service does not change the text of a %s ad; it changes responsive search, responsive display and Demand Gen image ads", label),
			fmt.Errorf("ad %s~%s is %q", adGroupID, adID, current.AdType), domain.ErrGoogleAdTextUnwritable)
	}
	plan, err := googleads.PlanAdTextChange(current, googleads.AdTextChange{
		Headlines: googleAdsAdTextLines(change.Headlines), Descriptions: googleAdsAdTextLines(change.Descriptions),
		LongHeadline: change.LongHeadline, BusinessName: change.BusinessName, Path1: change.Path1, Path2: change.Path2,
	})
	if err != nil {
		// The planner's text is service-authored: it names the field or the rule.
		return nil, googleAdsAdTextRefused(strings.TrimPrefix(err.Error(), "google-ads: "), err, domain.ErrGoogleAdTextRejected)
	}
	if plan.Empty() {
		return googleAdsAdTextModel(adGroupID, adID, current, true), nil
	}
	if err := client.UpdateAdText(ctx, adID, plan); err != nil {
		werr := fmt.Errorf("write google ads ad text for ad %s~%s: %w", adGroupID, adID, err)
		switch {
		case googleads.IsOutcomeUnconfirmed(err):
			return nil, &unconfirmedAdTextWriteError{err: werr}
		case errors.Is(err, googleads.ErrAdTextRefused):
			return nil, googleAdsAdTextRefused("Google Ads refused the new text for this ad; nothing was changed", werr, domain.ErrGoogleAdTextRejected)
		}
		return nil, werr
	}
	// The mutate was acknowledged, so a re-read that fails or disagrees leaves the outcome
	// UNCONFIRMED, not refused.
	after, err := client.GetAdText(ctx, campaignID, adGroupID, adID)
	switch {
	case err != nil:
		return nil, &unconfirmedAdTextWriteError{err: fmt.Errorf("ad %s~%s: the change was acknowledged but the re-read failed: %w", adGroupID, adID, err)}
	case !plan.Matches(after):
		return nil, &unconfirmedAdTextWriteError{err: fmt.Errorf("ad %s~%s: the change was acknowledged but the ad does not read back as planned", adGroupID, adID)}
	}
	out := googleAdsAdTextModel(adGroupID, adID, after, true)
	out.UpdatedFields = plan.Changed()
	return out, nil
}
