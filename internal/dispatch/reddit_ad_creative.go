// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RedditAdCreativeChanger = (*RedditDispatcher)(nil)

// ChangeRedditAdCreative implements service.RedditAdCreativeChanger: point ONE recorded ad of a
// Reddit campaign at a new promoted post authored from change (cs#945), the creative sibling of
// ToggleRedditEntityStatus.
//
// ORDER, every step before the first write:
//
//  1. The ad id (ErrRedditEntityInvalid, 400) and the new creative — headline, call to action, one
//     image source, click URL, the create's rules (ErrRedditAdCreativeInvalid, 400) — are
//     validated. No connection work.
//  2. The ad must be one the create RECORDED on the row (ErrRedditEntityNotRecorded, 409), with
//     zero requests: an ADOPTED row records none.
//  3. A stored image asset must exist for THIS brief, be an image with bytes and be servable at a
//     signed URL (checkRedditAsset; ErrRedditAdCreativeInvalid, 400, or a 503 for a failed read).
//  4. Provenance: verifyRedditAccountMatch (ErrCampaignAccountMismatch, 409).
//  5. The ad is READ (GET /ads/{id}) and must be reported under the connection's ad account
//     (ErrCampaignAccountMismatch, 409), THIS campaign and the ad group the row records it in
//     (ErrRedditEntityNotInCampaign, 409). ARCHIVED or DELETED is ErrRedditEntityUnwritable (409).
//  6. The client authors the new post (a stored asset's signed URL is minted immediately before)
//     and PATCHes the ad {post_id[, click_url]}. An ad with no usable click URL and none supplied
//     is ErrRedditAdCreativeInvalid with nothing written.
//
// A failure at or after the post is authored is a *model.RedditAdCreativeWriteError naming the
// new post; a definite refusal of the post itself is an ordinary error (nothing exists). Every
// minted signed URL is scrubbed from what comes back.
func (d *RedditDispatcher) ChangeRedditAdCreative(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, adID string, change model.RedditAdCreativeChange) (*model.RedditAdCreativeResult, error) {
	const op = "change reddit ad creative"
	if err := reddit.ValidateEntityID(adID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrRedditEntityInvalid, err))
	}
	creative := reddit.AdCreative{
		Headline:     change.Headline,
		CallToAction: change.CallToAction,
		ImageURL:     change.ImageURL,
		ClickURL:     change.ClickURL,
	}
	assetID := strings.TrimSpace(change.ImageAssetID)
	if assetID != "" {
		// A placeholder source, so ValidateAdCreative applies its one-image rule; the real one is
		// bound below, once the asset is proven.
		creative.ImageURLSource = func(context.Context) (string, error) { return "", nil }
	}
	if _, err := reddit.ValidateAdCreative(creative); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrRedditAdCreativeInvalid, err))
	}
	if campaign == nil || reddit.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid Reddit campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	wantAdGroups, recorded := redditRecordedParents(campaign, model.RedditEntityAd, adID)
	if !recorded {
		return nil, fmt.Errorf("%s: ad %s is not recorded on campaign %s: %w", op, adID, campaign.PlatformCampaignID, domain.ErrRedditEntityNotRecorded)
	}
	var minted []string
	if assetID != "" {
		brief := &model.CampaignBrief{ID: campaign.BriefID, ProjectID: campaign.ProjectID}
		canonical, err := d.checkRedditCreativeAsset(ctx, brief, assetID)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		creative.ImageURLSource = d.lateAssetURL(brief, canonical, &minted)
	}

	client, err := d.resolveRedditClient(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(op, campaign, client); err != nil {
		return nil, err
	}
	state, err := client.GetAdStatus(ctx, adID)
	if err != nil {
		if mismatch := redditForeignAccount(err); mismatch != nil {
			return nil, fmt.Errorf("%s: %s %s is reported under ad account %s, not the connection's account %s: %w",
				op, mismatch.Entity, mismatch.ID, mismatch.Reported, mismatch.Expected, domain.ErrCampaignAccountMismatch)
		}
		return nil, fmt.Errorf("%s: %w (nothing was changed)", op, err)
	}
	if state.CampaignID != campaign.PlatformCampaignID {
		return nil, fmt.Errorf("%s: ad %s is reported under campaign %q, not %s: %w",
			op, adID, state.CampaignID, campaign.PlatformCampaignID, domain.ErrRedditEntityNotInCampaign)
	}
	if !slices.Contains(wantAdGroups, state.AdGroupID) {
		return nil, fmt.Errorf("%s: ad %s is reported under ad group %q, not one this campaign records it in: %w",
			op, adID, state.AdGroupID, domain.ErrRedditEntityNotInCampaign)
	}
	if state.ConfiguredStatus == reddit.StatusArchived || state.ConfiguredStatus == reddit.StatusDeleted {
		return nil, fmt.Errorf("%s: ad %s is %s: %w", op, adID, state.ConfiguredStatus, domain.ErrRedditEntityUnwritable)
	}

	res, cerr := client.ChangeAdCreative(ctx, state, creative)
	cerr = scrubRedditOutcome(cerr, nil, minted...)
	if cerr != nil {
		var ce *reddit.AdCreativeError
		if errors.As(cerr, &ce) {
			return nil, &model.RedditAdCreativeWriteError{PostID: ce.PostID, AdUnconfirmed: ce.AdUnconfirmed, Err: cerr}
		}
		var refusal *domain.PreflightRefusal
		if errors.As(cerr, &refusal) {
			return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrRedditAdCreativeInvalid, cerr))
		}
		return nil, fmt.Errorf("%s: nothing was changed: %w", op, cerr)
	}
	return &model.RedditAdCreativeResult{AdID: adID, PostID: res.PostID, PreviousPostID: res.PreviousPostID, ClickURLChanged: res.ClickURLChanged}, nil
}

// checkRedditCreativeAsset is checkRedditAssetChoice and checkRedditAsset for the creative lever's
// image_asset_id: the stored-asset path must be on, the id a uuid, and the asset an image with
// bytes stored for this brief. It returns the canonical id. Every refusal is
// ErrRedditAdCreativeInvalid; a failed read is returned as it is.
func (d *RedditDispatcher) checkRedditCreativeAsset(ctx context.Context, brief *model.CampaignBrief, raw string) (string, error) {
	if d.assetURLs == nil {
		return "", errors.Join(domain.ErrRedditAdCreativeInvalid, domain.PreflightRefusalf("stored creative assets are not enabled for Reddit; supply %s", reddit.FieldCreativeImageURL))
	}
	parsed, err := uuid.Parse(raw)
	if err != nil {
		return "", errors.Join(domain.ErrRedditAdCreativeInvalid, domain.PreflightRefusalf("%s %s is not a valid asset id", reddit.FieldCreativeImageAssetID, domain.CallerValue(raw)))
	}
	id := parsed.String()
	if err := d.checkRedditAssetField(ctx, brief, id, reddit.FieldCreativeImageAssetID); err != nil {
		var refusal *domain.PreflightRefusal
		if errors.As(err, &refusal) {
			return "", errors.Join(domain.ErrRedditAdCreativeInvalid, err)
		}
		return "", err
	}
	return id, nil
}
