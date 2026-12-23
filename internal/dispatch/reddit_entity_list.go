// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.RedditEntityLister = (*RedditDispatcher)(nil)

// maxRedditListedEntities bounds the entities one list-reddit-campaign-entities call lists and
// reads (cs#911). A create records at most two ad groups of MaxAdVariants ads each (12), so twice
// that leaves room without letting a malformed row drive an unbounded number of Reddit reads.
const maxRedditListedEntities = 2 * 2 * (reddit.MaxAdVariants + 1)

// Fixed reasons of list-reddit-campaign-entities. Never upstream text.
const (
	redditListNoneRecorded  = "this campaign records no ad groups or ads this service created (an adopted campaign records none), so there is nothing to list; change its ad groups and ads in Reddit Ads Manager"
	redditListInvalidID     = "the recorded id is not a valid Reddit id, so it was not read"
	redditListReadFailed    = "Reddit could not be read for this entity, so its status is unknown; read again later"
	redditListOutOfTime     = "not read: the time allowed for this read ran out; read again"
	redditListUnknownStatus = "Reddit reports a configured_status this service does not recognise, so its status is unknown"
	redditListOtherAccount  = "Reddit reports this entity under another ad account than the connection's, so nothing it reported is shown"
	redditListOtherCampaign = "Reddit reports this entity under another campaign than this one, so nothing it reported is shown"
	redditListOtherAdGroup  = "Reddit reports this ad under an ad group this campaign does not record it in, so nothing it reported is shown"
	redditListNoAccount     = "Reddit did not report which ad account this entity is in, so it cannot be confirmed to be the connection's and its status is unknown; read again later"
	redditListNoCampaign    = "Reddit reports no campaign for this entity, so it cannot be confirmed to be this campaign's and nothing it reported is shown"
	redditListNoAdGroup     = "Reddit reports no ad group for this ad, so it cannot be confirmed to be in one this campaign records it in and nothing it reported is shown"
)

// redditListPlan is one recorded entity to read: the entry it will become, and for an ad the ad
// groups Reddit may legitimately report it under.
type redditListPlan struct {
	entry      model.RedditEntityListEntry
	wantGroups []string
}

// ListRedditCampaignEntities implements service.RedditEntityLister (cs#911): the ad groups and ads
// the create RECORDED on the row — exactly the ones toggle-reddit-ad-group-status and
// toggle-reddit-ad-status accept — each read with the levers' top-level GET /ad_groups/{id} or
// /ads/{id} and the levers' ownership checks. A PURE READ: nothing is written anywhere.
//
//   - The stored campaign id must be a valid Reddit id (ErrStoredPlatformIDInvalid, 409).
//   - A row recording none (an adopted campaign) is an empty list with a reason, and no request
//     is made at all.
//   - At most maxRedditListedEntities are listed and read; Truncated reports the rest.
//   - Provenance (verifyRedditAccountMatch) refuses the whole read (ErrCampaignAccountMismatch),
//     and so does a connection account id that cannot address a request
//     (ErrConnectionNotUsable, #910): that is the connection's fault, not any one entity's.
//   - Each entity is then read on its own: a failed read, a timeout, a response naming no ad
//     account or an unrecognised status is an "unknown" entry; one Reddit reports under another
//     ad account, under another or no campaign, or (for an ad) under another or no ad group is a
//     "conflict" entry carrying nothing Reddit reported — exactly the cases its lever refuses
//     with a 409. One entity never fails the others.
func (d *RedditDispatcher) ListRedditCampaignEntities(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.RedditCampaignEntities, error) {
	const op = "list reddit campaign entities"
	if campaign == nil || reddit.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid Reddit campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	out := &model.RedditCampaignEntities{PlatformCampaignID: campaign.PlatformCampaignID, Entities: []model.RedditEntityListEntry{}}
	plan := redditListPlanFor(campaign, maxRedditListedEntities)
	if len(plan) == 0 {
		out.ReadAt = time.Now().UTC()
		out.Reason = redditListNoneRecorded
		return out, nil
	}
	if len(plan) > maxRedditListedEntities {
		plan, out.Truncated = plan[:maxRedditListedEntities], true
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(op, campaign, client); err != nil {
		return nil, err
	}
	for _, p := range plan {
		e := readRedditListEntry(ctx, client, campaign.PlatformCampaignID, p)
		// The connection's own account id cannot address a request: every entity would fail the
		// same way, and it is the connection's fault, not the entity's, so the whole read is
		// refused as the levers refuse it (#910).
		if uerr := redditEntityReadAccountUnusable(res, op, e.Err); uerr != nil {
			return nil, uerr
		}
		out.Entities = append(out.Entities, e)
	}
	out.ReadAt = time.Now().UTC()
	return out, nil
}

// redditListPlanFor lists the entities the row records, in creation order: each recorded ad group
// followed by the ads the row records in it, then any recorded ad the row lists under no ad group.
// Each id appears once. An ad the levers would refuse as not recorded (a row recording no ad
// group) is left out, so every entry is one a lever accepts.
//
// The row is decoded ONCE into its ad groups, its recorded ads, each ad's recorded ad group and
// its deliberate-pause records; each entity is then planned with map lookups giving the same
// answers as redditRecordedParents and model.RedditEntityHeldPaused. Planning stops at limit+1
// entries, enough for the caller to report Truncated, so a malformed row costs no more than that.
func redditListPlanFor(campaign *model.Campaign, limit int) []redditListPlan {
	groups := redditAdGroups(campaign)
	_, recordedAds := redditChildIDs(campaign)
	isRecordedAd := make(map[string]bool, len(recordedAds))
	for _, id := range recordedAds {
		isRecordedAd[id] = true
	}
	// An ad's recorded ad group is the first one whose adIds list it; an ad no ad group lists may
	// be reported under any recorded ad group.
	adParent := map[string]string{}
	allGroups := make([]string, 0, len(groups))
	for _, g := range groups {
		allGroups = append(allGroups, g.ID)
		for _, id := range g.AdIDs {
			if _, ok := adParent[id]; !ok {
				adParent[id] = g.ID
			}
		}
	}
	heldGroups, heldAds := map[string]bool{}, map[string]bool{}
	for _, id := range model.RedditUserPausedAdGroupIDs(campaign.Result) {
		heldGroups[id] = true
	}
	for _, id := range model.RedditUserPausedAdIDs(campaign.Result) {
		heldAds[id] = true
	}

	var plan []redditListPlan
	full := func() bool { return len(plan) > limit }
	seenGroups, seenAds := map[string]bool{}, map[string]bool{}
	addAd := func(id string) {
		if id == "" || seenAds[id] || !isRecordedAd[id] || len(allGroups) == 0 {
			return
		}
		seenAds[id] = true
		want, parent := allGroups, ""
		if g, ok := adParent[id]; ok {
			want, parent = []string{g}, g
		} else if len(allGroups) == 1 {
			parent = allGroups[0]
		}
		plan = append(plan, redditListPlan{
			entry: model.RedditEntityListEntry{ID: id, Kind: model.RedditEntityAd, ParentAdGroupID: parent,
				DeliberatelyPaused: heldAds[id]},
			wantGroups: want,
		})
	}
	for _, g := range groups {
		if full() {
			return plan
		}
		if seenGroups[g.ID] {
			continue
		}
		seenGroups[g.ID] = true
		plan = append(plan, redditListPlan{entry: model.RedditEntityListEntry{ID: g.ID, Kind: model.RedditEntityAdGroup,
			Targeting: g.Targeting, DeliberatelyPaused: heldGroups[g.ID]}})
		for _, id := range g.AdIDs {
			if full() {
				return plan
			}
			addAd(id)
		}
	}
	for _, id := range recordedAds {
		if full() {
			return plan
		}
		addAd(id)
	}
	return plan
}

// readRedditListEntry reads one planned entity and classifies the answer. It never fails: every
// fault becomes the entry's read state and a fixed reason, and a failed read's error rides on the
// entry (Err) for the service to log.
func readRedditListEntry(ctx context.Context, client *reddit.Client, campaignID string, p redditListPlan) model.RedditEntityListEntry {
	e := p.entry
	unknown := func(reason string) model.RedditEntityListEntry {
		e.ReadState, e.Reason = model.RedditEntityReadUnknown, reason
		return e
	}
	conflict := func(reason string) model.RedditEntityListEntry {
		e.ReadState, e.Reason = model.RedditEntityReadConflict, reason
		return e
	}
	if reddit.ValidateEntityID(e.ID) != nil {
		return unknown(redditListInvalidID)
	}
	if ctx.Err() != nil {
		return unknown(redditListOutOfTime)
	}
	state, err := readRedditEntityStatus(ctx, client, e.Kind, e.ID)
	e.Err = err
	// Each verdict is the one the entity's lever (ToggleRedditEntityStatus) gives the same answer,
	// so the list never promises what the lever then refuses:
	//   - another ad account is a 409 there (redditForeignAccount), so a conflict here; NO
	//     ad_account_id is an ordinary 503 there (the account cannot be confirmed), so unknown here;
	//   - a campaign_id, or an ad's ad_group_id, that is not this campaign's is a 409 there
	//     (ErrRedditEntityNotInCampaign) whether it differs or is MISSING, so both are conflicts
	//     here — a missing one with its own reason, since Reddit named no other campaign or ad group.
	switch {
	case err != nil && redditForeignAccount(err) != nil:
		return conflict(redditListOtherAccount)
	case err != nil && errors.Is(err, reddit.ErrEntityAccountMismatch):
		return unknown(redditListNoAccount)
	case err != nil && ctx.Err() != nil:
		return unknown(redditListOutOfTime)
	case err != nil:
		return unknown(redditListReadFailed)
	case state.CampaignID == "":
		return conflict(redditListNoCampaign)
	case state.CampaignID != campaignID:
		return conflict(redditListOtherCampaign)
	case e.Kind == model.RedditEntityAd && state.AdGroupID == "":
		return conflict(redditListNoAdGroup)
	case e.Kind == model.RedditEntityAd && !slices.Contains(p.wantGroups, state.AdGroupID):
		return conflict(redditListOtherAdGroup)
	}
	e.Name = state.Name
	if e.Kind == model.RedditEntityAd {
		e.ParentAdGroupID = state.AdGroupID
	}
	switch state.ConfiguredStatus {
	case reddit.StatusActive, reddit.StatusPaused, reddit.StatusArchived, reddit.StatusDeleted:
		e.ReadState, e.ConfiguredStatus = model.RedditEntityReadOK, state.ConfiguredStatus
		return e
	default:
		return unknown(redditListUnknownStatus)
	}
}
