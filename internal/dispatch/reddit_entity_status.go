// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RedditEntityStatusToggler = (*RedditDispatcher)(nil)

// ToggleRedditEntityStatus implements service.RedditEntityStatusToggler: pause or resume ONE ad
// group or ONE ad of a Reddit campaign (cs#900), the Reddit counterpart of ToggleMetaAdStatus.
//
// ORDER, every step before the write:
//
//  1. kind, id and status are validated (ErrRedditEntityInvalid, 400) — no connection work.
//  2. The id must be one the create RECORDED on the row (the ad groups of CampaignResult.AdGroups
//     or adGroupId; the ads of adIds, each ad group's adIds, or adId) — ErrRedditEntityNotRecorded
//     (409) with zero requests. Those are exactly the entities the campaign toggle cascades over,
//     so an ADOPTED row, which records none, is refused here too.
//  3. Provenance: verifyRedditAccountMatch (ErrCampaignAccountMismatch, 409).
//  4. The entity is READ (GET /ad_groups/{id} or /ads/{id}) and must be reported under the
//     connection's ad account (ErrCampaignAccountMismatch, 409), under THIS campaign and — for an
//     ad — under the ad group the row records it in (ErrRedditEntityNotInCampaign, 409). ARCHIVED
//     or DELETED is ErrRedditEntityUnwritable (409); a connection account id that cannot address
//     a request is ErrConnectionNotUsable (#910); any other status that is not ACTIVE/PAUSED,
//     or a failed read, is an ordinary error (503). Nothing written.
//  5. expected, when non-empty (the caller's expected_status, #910), must equal the configured_status
//     the read reports, exactly: otherwise ErrRedditEntityStatusChanged (409), beforeWrite does not
//     run and nothing is sent. It is checked after step 4, so an unreadable or unrecognised entity
//     keeps that step's answer. Empty skips the check.
//  6. Already at the requested status: ALREADY_IN_STATE, and NOTHING is sent.
//  7. beforeWrite, when non-nil, runs ONCE, here; if it fails nothing is sent.
//  8. ONE PATCH {configured_status}: nil is APPLIED, an outcome that may have applied is an
//     unconfirmedToggleError, anything else a definite refusal.
func (d *RedditDispatcher) ToggleRedditEntityStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, kind, id, status, expected string, beforeWrite service.MetaAdSetBeforeWrite) (*model.RedditEntityStatusResult, error) {
	const op = "toggle reddit entity status"
	if kind != model.RedditEntityAdGroup && kind != model.RedditEntityAd {
		return nil, fmt.Errorf("%s: unsupported entity kind %q: %w", op, kind, domain.ErrRedditEntityInvalid)
	}
	if err := reddit.ValidateEntityID(id); err != nil {
		return nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrRedditEntityInvalid, err))
	}
	if status != reddit.StatusActive && status != reddit.StatusPaused {
		return nil, fmt.Errorf("%s: unsupported status %q", op, status)
	}
	if expected != "" && expected != reddit.StatusActive && expected != reddit.StatusPaused {
		return nil, fmt.Errorf("%s: unsupported expected status %q", op, expected)
	}
	if campaign == nil || reddit.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid Reddit campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	wantAdGroups, recorded := redditRecordedParents(campaign, kind, id)
	if !recorded {
		return nil, fmt.Errorf("%s: %s %s is not recorded on campaign %s: %w", op, kind, id, campaign.PlatformCampaignID, domain.ErrRedditEntityNotRecorded)
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(op, campaign, client); err != nil {
		return nil, err
	}

	state, err := readRedditEntityStatus(ctx, client, kind, id)
	if err != nil {
		if uerr := redditEntityReadAccountUnusable(res, op, err); uerr != nil {
			return nil, uerr
		}
		if mismatch := redditForeignAccount(err); mismatch != nil {
			return nil, fmt.Errorf("%s: %s %s is reported under ad account %s, not the connection's account %s: %w",
				op, mismatch.Entity, mismatch.ID, mismatch.Reported, mismatch.Expected, domain.ErrCampaignAccountMismatch)
		}
		return nil, fmt.Errorf("%s: %w (nothing was changed)", op, err)
	}
	if state.CampaignID != campaign.PlatformCampaignID {
		return nil, fmt.Errorf("%s: %s %s is reported under campaign %q, not %s: %w",
			op, kind, id, state.CampaignID, campaign.PlatformCampaignID, domain.ErrRedditEntityNotInCampaign)
	}
	if kind == model.RedditEntityAd && !slices.Contains(wantAdGroups, state.AdGroupID) {
		return nil, fmt.Errorf("%s: ad %s is reported under ad group %q, not one this campaign records it in: %w",
			op, id, state.AdGroupID, domain.ErrRedditEntityNotInCampaign)
	}
	switch state.ConfiguredStatus {
	case reddit.StatusActive, reddit.StatusPaused:
	case reddit.StatusArchived, reddit.StatusDeleted:
		return nil, fmt.Errorf("%s: %s %s is %s: %w", op, kind, id, state.ConfiguredStatus, domain.ErrRedditEntityUnwritable)
	default:
		return nil, fmt.Errorf("%s: %s %s reports a configured_status this service does not recognise (%d bytes); nothing was changed", op, kind, id, len(state.ConfiguredStatus))
	}
	if expected != "" && state.ConfiguredStatus != expected {
		return nil, fmt.Errorf("%s: %s %s is %s on Reddit, not the expected %s; nothing was changed: %w",
			op, kind, id, state.ConfiguredStatus, expected, domain.ErrRedditEntityStatusChanged)
	}
	if state.ConfiguredStatus == status {
		return &model.RedditEntityStatusResult{ID: id, PreviousStatus: state.ConfiguredStatus, Outcome: model.MetaAdSetAlreadyInState}, nil
	}

	if beforeWrite != nil {
		if herr := beforeWrite(ctx); herr != nil {
			return nil, fmt.Errorf("%s: recording the change before the write failed, so nothing was sent: %w", op, herr)
		}
	}
	werr := client.SetEntityStatus(ctx, state, status)
	switch {
	case werr == nil:
		return &model.RedditEntityStatusResult{ID: id, PreviousStatus: state.ConfiguredStatus, Outcome: model.MetaAdSetApplied}, nil
	case reddit.IsOutcomeUnconfirmed(werr):
		return nil, &unconfirmedToggleError{err: werr}
	default:
		return nil, fmt.Errorf("%s: Reddit refused the write, so nothing was changed: %w", op, werr)
	}
}

// redditRecordedParents reports whether the row records the kind's id, and for an ad the ad groups
// it may legitimately be reported under: the recorded ad group whose adIds list it, else (a row
// whose ads are not listed per ad group) every recorded ad group.
func redditRecordedParents(campaign *model.Campaign, kind, id string) (adGroups []string, recorded bool) {
	groups := redditAdGroups(campaign)
	if kind == model.RedditEntityAdGroup {
		for _, g := range groups {
			if g.ID == id {
				return nil, true
			}
		}
		return nil, false
	}
	_, ads := redditChildIDs(campaign)
	if !slices.Contains(ads, id) {
		return nil, false
	}
	for _, g := range groups {
		if slices.Contains(g.AdIDs, id) {
			return []string{g.ID}, true
		}
	}
	for _, g := range groups {
		adGroups = append(adGroups, g.ID)
	}
	return adGroups, len(adGroups) > 0
}

// redditEntityReadAccountUnusable maps an entity read refused because the connection's stored ad
// account id cannot address a Reddit request (reddit.ErrInvalidAccountID) to
// domain.ErrConnectionNotUsable + ErrProviderConfigInvalid (#910), as every other Reddit lever
// does, tagged for the LF system row when the connection is that row's. Nil for any other error,
// so the caller's own classification runs.
func redditEntityReadAccountUnusable(res *resolved, op string, err error) error {
	if !errors.Is(err, reddit.ErrInvalidAccountID) {
		return nil
	}
	return res.systemScoped(fmt.Errorf("%w: %w: %s: the connection's ad account id cannot address a reddit request: %w",
		domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, op, err))
}

func readRedditEntityStatus(ctx context.Context, client *reddit.Client, kind, id string) (*reddit.EntityStatus, error) {
	if kind == model.RedditEntityAdGroup {
		return client.GetAdGroupStatus(ctx, id)
	}
	return client.GetAdStatus(ctx, id)
}

// redditHeldEntities returns the recorded ad groups and ads the row holds as deliberately paused
// (cs#900). An id on record that the row no longer records as its own is ignored: the cascade
// never addresses it, so there is nothing to hold.
func redditHeldEntities(campaign *model.Campaign, adGroupIDs, adIDs []string) (heldAdGroups, heldAds []string) {
	for _, id := range model.RedditUserPausedAdGroupIDs(campaign.Result) {
		if slices.Contains(adGroupIDs, id) && !slices.Contains(heldAdGroups, id) {
			heldAdGroups = append(heldAdGroups, id)
		}
	}
	for _, id := range model.RedditUserPausedAdIDs(campaign.Result) {
		if slices.Contains(adIDs, id) && !slices.Contains(heldAds, id) {
			heldAds = append(heldAds, id)
		}
	}
	return heldAdGroups, heldAds
}

// verifyRedditHeldPaused reads every ad group and ad the row holds as deliberately paused before a
// campaign ACTIVATE that leaves them paused, exactly as verifyMetaHeldAdsPaused does on Meta: the
// record is the row's, not Reddit's, so one Reddit reports ACTIVE (its pause never applied, or it
// was re-activated in Reddit Ads Manager) would serve the moment the campaign is activated. Each
// one's CONFIGURED status decides:
//
//   - PAUSED, ARCHIVED or DELETED → it may be held;
//   - ACTIVE → domain.ErrRedditHeldAdGroupActive / ErrRedditHeldAdActive (409), nothing written;
//   - another campaign → domain.ErrRedditEntityNotInCampaign (409), nothing written;
//   - a connection account id that cannot address a request → domain.ErrConnectionNotUsable
//     (redditEntityReadAccountUnusable), nothing written;
//   - a failed read, another account, or an unrecognised status → an ordinary error (503, the
//     campaign not modified). The read error is wrapped (%w), so its classification survives.
func verifyRedditHeldPaused(ctx context.Context, client *reddit.Client, res *resolved, campaign *model.Campaign, heldAdGroups, heldAds []string) error {
	const op = "verify the held reddit ad groups and ads before activating their campaign"
	check := func(kind, id string, active error) error {
		state, err := readRedditEntityStatus(ctx, client, kind, id)
		if err != nil {
			if uerr := redditEntityReadAccountUnusable(res, op, err); uerr != nil {
				return uerr
			}
			return fmt.Errorf("%s: %w (nothing was changed)", op, err)
		}
		if state.CampaignID != campaign.PlatformCampaignID {
			return fmt.Errorf("%s: %s %s is reported under campaign %q, not %s; nothing was changed: %w", op, kind, id, state.CampaignID, campaign.PlatformCampaignID, domain.ErrRedditEntityNotInCampaign)
		}
		switch state.ConfiguredStatus {
		case reddit.StatusPaused, reddit.StatusArchived, reddit.StatusDeleted:
			return nil
		case reddit.StatusActive:
			return fmt.Errorf("%s: %s %s is ACTIVE on Reddit although this service holds it as deliberately paused: %w", op, kind, id, active)
		default:
			return fmt.Errorf("%s: %s %s reports a configured_status this service does not recognise (%d bytes); nothing was changed", op, kind, id, len(state.ConfiguredStatus))
		}
	}
	for _, id := range heldAdGroups {
		if err := check(model.RedditEntityAdGroup, id, domain.ErrRedditHeldAdGroupActive); err != nil {
			return err
		}
	}
	for _, id := range heldAds {
		if err := check(model.RedditEntityAd, id, domain.ErrRedditHeldAdActive); err != nil {
			return err
		}
	}
	return nil
}
