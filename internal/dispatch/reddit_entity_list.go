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
//   - Provenance (verifyRedditAccountMatch) refuses the whole read (ErrCampaignAccountMismatch).
//   - Each entity is then read on its own: a failed read, a timeout or an unrecognised status is
//     an "unknown" entry; one Reddit reports under another ad account, campaign or (for an ad)
//     ad group is a "conflict" entry carrying nothing Reddit reported. One entity never fails the
//     others.
func (d *RedditDispatcher) ListRedditCampaignEntities(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.RedditCampaignEntities, error) {
	const op = "list reddit campaign entities"
	if campaign == nil || reddit.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, fmt.Errorf("%s: the campaign's stored platform id is not a valid Reddit campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	out := &model.RedditCampaignEntities{PlatformCampaignID: campaign.PlatformCampaignID, Entities: []model.RedditEntityListEntry{}}
	plan := redditListPlanFor(campaign)
	if len(plan) == 0 {
		out.ReadAt = time.Now().UTC()
		out.Reason = redditListNoneRecorded
		return out, nil
	}
	if len(plan) > maxRedditListedEntities {
		plan, out.Truncated = plan[:maxRedditListedEntities], true
	}
	client, err := d.resolveRedditClient(ctx, projectID, platform, d.creds.existingResolver(redditCreationAccountID(campaign)))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(op, campaign, client); err != nil {
		return nil, err
	}
	for _, p := range plan {
		out.Entities = append(out.Entities, readRedditListEntry(ctx, client, campaign.PlatformCampaignID, p))
	}
	out.ReadAt = time.Now().UTC()
	return out, nil
}

// redditListPlanFor lists the entities the row records, in creation order: each recorded ad group
// followed by the ads the row records in it, then any recorded ad the row lists under no ad group.
// Each id appears once. An ad the levers would refuse as not recorded (a row recording no ad
// group) is left out, so every entry is one a lever accepts.
func redditListPlanFor(campaign *model.Campaign) []redditListPlan {
	var plan []redditListPlan
	seenGroups, seenAds := map[string]bool{}, map[string]bool{}
	entry := func(kind, id, parent, targeting string) model.RedditEntityListEntry {
		return model.RedditEntityListEntry{ID: id, Kind: kind, ParentAdGroupID: parent, Targeting: targeting,
			DeliberatelyPaused: model.RedditEntityHeldPaused(campaign.Result, kind, id)}
	}
	addAd := func(id string) {
		if id == "" || seenAds[id] {
			return
		}
		want, ok := redditRecordedParents(campaign, model.RedditEntityAd, id)
		if !ok {
			return
		}
		seenAds[id] = true
		parent := ""
		if len(want) == 1 {
			parent = want[0]
		}
		plan = append(plan, redditListPlan{entry: entry(model.RedditEntityAd, id, parent, ""), wantGroups: want})
	}
	for _, g := range redditAdGroups(campaign) {
		if seenGroups[g.ID] {
			continue
		}
		seenGroups[g.ID] = true
		plan = append(plan, redditListPlan{entry: entry(model.RedditEntityAdGroup, g.ID, "", g.Targeting)})
		for _, id := range g.AdIDs {
			addAd(id)
		}
	}
	_, ads := redditChildIDs(campaign)
	for _, id := range ads {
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
	switch {
	case err != nil && errors.Is(err, reddit.ErrEntityAccountMismatch):
		return conflict(redditListOtherAccount)
	case err != nil && ctx.Err() != nil:
		return unknown(redditListOutOfTime)
	case err != nil:
		return unknown(redditListReadFailed)
	case state.CampaignID != campaignID:
		return conflict(redditListOtherCampaign)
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
