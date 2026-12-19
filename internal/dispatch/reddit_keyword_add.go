// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/textfold"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/twitter"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditKeywordAddEnabled reports whether this deployment opted in to the positive keyword add.
// It needs BOTH gates: its own (an add widens delivery) and the whole-targeting write's. Read per
// call, so either flips without a rebuild.
func redditKeywordAddEnabled() bool {
	return os.Getenv(constants.EnvRedditKeywordAddEnabled) == "true" && redditKeywordTargetingWritesEnabled()
}

// redditKeywordKey is the text an already-present lookup compares: case-folded with the key the
// X add uses, whitespace runs collapsed, so "Cloud  Native" is the keyword "cloud native" already
// targeted and is not sent a second time.
func redditKeywordKey(k string) string {
	return textfold.Key(strings.Join(strings.Fields(k), " "))
}

// AddKeywordTargeting implements service.KeywordTargetingAdder for Reddit (#891): it appends
// keywords to the `keywords` of the campaign's keyword ad group, by writing the whole targeting
// back with only that member changed — RemoveKeywordTargeting's write in the other direction.
//
// Guard order — every refusal before the PATCH changes nothing:
//
//  0. REDDIT_KEYWORD_ADD_ENABLED and REDDIT_KEYWORD_TARGETING_WRITES_ENABLED must both be "true".
//     Off is ErrKeywordTargetingUnsupported (400).
//  1. The batch (twitter.NormalizeKeywordAdditions, the shared add rules: trimmed, 1-80
//     characters, no control character, folded duplicates dropped, 1..20 keywords).
//  2. The campaign must be provisioned and have a KEYWORD ad group: the keyword ad group of a create
//     that split subreddits and keywords (#804), or its one ad group. A campaign whose one ad
//     group is a subreddit ad group, or targets no keyword when read, is refused
//     (ErrNoKeywordAdGroup with ErrKeywordTargetingUnaddressable, 409): adding keywords there would turn a subreddit ad
//     group into a keyword one, which no LFX create makes. Nothing creates an ad group here.
//  3. PROVENANCE FAILS CLOSED; then the account must match the connection.
//  4. The ad group's write lock (lockRedditTargeting), held through the confirming re-read and
//     shared with the removal and the negative add.
//  5. The ad group is read and must report THIS campaign; its keywords must be legible.
//  6. Keywords it already targets (redditKeywordKey) are ALREADY_PRESENT and not sent; the rest
//     must fit Reddit's 1000 array elements, null elements kept from the read included
//     (ErrKeywordTargetingLimit, 409).
//
// No revision is taken: an add's result does not depend on what the caller saw — every keyword
// either ends up targeted or is reported otherwise — and the read under the lock is the fresh one
// a compare-and-set would compare with. An edit made outside LFX between that read and the PATCH
// is the window keyword_targeting.go states for every Reddit targeting write.
//
// Then ONE PATCH, sent once and never retried on a 429, carries every new keyword, and a re-read
// must show exactly the keyword list written and no other member moved; any doubt is UNCONFIRMED.
// New keywords share the PATCH's outcome — APPLIED, FAILED (REJECTED by Reddit, or NOT_SENT) or
// UNCONFIRMED — and ALREADY_PRESENT ones keep theirs. The call errors only when no item has a
// definite outcome. Reddit keywords have no id, so no outcome carries a criterion id.
func (d *RedditDispatcher) AddKeywordTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, keywords []string) (retOut []model.KeywordTargetingOutcome, retErr error) {
	const op = "add reddit keyword targeting"
	if !redditKeywordAddEnabled() {
		return nil, fmt.Errorf("%w: %s: %s and %s must both be \"true\"", domain.ErrKeywordTargetingUnsupported, op,
			constants.EnvRedditKeywordAddEnabled, constants.EnvRedditKeywordTargetingWritesEnabled)
	}
	kws, err := twitter.NormalizeKeywordAdditions(keywords)
	if err != nil {
		return nil, err
	}
	if groups := redditAdGroups(campaign); len(groups) == 1 && groups[0].Targeting == reddit.AdGroupTargetingCommunities {
		return nil, fmt.Errorf("%s: campaign %s records only its subreddit ad group, so it has no keyword ad group to add to: %w: %w",
			op, campaignPlatformID(campaign), domain.ErrNoKeywordAdGroup, domain.ErrKeywordTargetingUnaddressable)
	}
	adGroupID, err := redditTargetingAdGroup(op, campaign)
	if err != nil {
		return nil, err
	}
	created := redditCreationAccountID(campaign)
	if created == "" {
		return nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so its ad group cannot be resolved against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(op, campaign, client); err != nil {
		return nil, err
	}
	hold, err := d.lockRedditTargeting(ctx, op, created, adGroupID)
	if err != nil {
		return nil, err
	}
	// Released by OUTCOME: at once when settled, after a cooldown when the PATCH was sent and is
	// UNCONFIRMED — which settle can report PER ITEM with a nil error, so the outcomes count too.
	defer func() {
		outcomes := make([]string, 0, len(retOut))
		for _, o := range retOut {
			outcomes = append(outcomes, o.Outcome)
		}
		d.releaseRedditTargeting(hold, redditWriteUnsettled(retErr, outcomes...))
	}()
	current, err := readOwnedRedditTargeting(ctx, op, client, res, campaign, adGroupID)
	if err != nil {
		return nil, err
	}
	if len(current.Keywords) == 0 {
		return nil, fmt.Errorf("%s: ad group %s targets no keyword, so it is not a keyword ad group: %w: %w",
			op, adGroupID, domain.ErrNoKeywordAdGroup, domain.ErrKeywordTargetingUnaddressable)
	}

	present := make(map[string]bool, len(current.Keywords))
	for _, k := range current.Keywords {
		present[redditKeywordKey(k)] = true
	}
	out := make([]model.KeywordTargetingOutcome, len(kws))
	var add []string
	for i, k := range kws {
		out[i] = model.KeywordTargetingOutcome{Keyword: k}
		if present[redditKeywordKey(k)] {
			out[i].Outcome = model.KeywordOutcomeAlreadyPresent
			continue
		}
		add = append(add, k)
	}
	if len(add) == 0 {
		// Nothing to write: every keyword is already targeted, so the requested state holds.
		return out, nil
	}
	if n := current.KeywordElements() + len(add); n > reddit.MaxKeywords {
		return nil, fmt.Errorf("%s: ad group %s would hold %d keywords, over Reddit's %d: %w",
			op, adGroupID, n, reddit.MaxKeywords, domain.ErrKeywordTargetingLimit)
	}
	before, err := current.OtherDimensionsFingerprint()
	if err != nil {
		return nil, fmt.Errorf("%s: %w: %w", op, reddit.ErrTargetingUnreadable, domain.ErrKeywordTargetingUnaddressable)
	}

	// From here the ALREADY_PRESENT results are KNOWN whatever happens to the write, so a failed or
	// doubtful write does not discard them: settle gives every NEW keyword the write's outcome. The
	// call errors only when every item rode on the write and the write is UNCONFIRMED.
	settle := func(outcome, code string, cause error) ([]model.KeywordTargetingOutcome, error) {
		if len(add) == len(out) && outcome == model.KeywordOutcomeUnconfirmed {
			return nil, &unconfirmedKeywordLeverError{err: cause}
		}
		slog.WarnContext(ctx, "reddit keyword add did not apply cleanly; already-targeted keywords are reported, the new ones carry the write's outcome",
			"project_id", projectID, "campaign_id", campaign.ID, "ad_group_id", adGroupID, "outcome", outcome, "error_code", code)
		for i := range out {
			if out[i].Outcome == "" {
				out[i].Outcome, out[i].ErrorCode = outcome, code
			}
		}
		return out, nil
	}

	written, err := client.AddAdGroupKeywords(ctx, adGroupID, current, add)
	if err != nil {
		werr := fmt.Errorf("%s for ad group %s: %w", op, adGroupID, err)
		switch {
		case reddit.IsOutcomeUnconfirmed(err):
			return settle(model.KeywordOutcomeUnconfirmed, "", werr)
		case reddit.IsPlatformRefusal(err):
			return settle(model.KeywordOutcomeFailed, model.KeywordTargetingErrRejected, werr)
		default:
			// Definite and not Reddit's answer: the PATCH never reached Reddit.
			return settle(model.KeywordOutcomeFailed, model.KeywordTargetingErrNotSent, werr)
		}
	}

	// CONFIRM: the PATCH was acknowledged; the re-read shows it did what was meant and nothing else.
	after, err := client.GetAdGroupTargeting(ctx, adGroupID)
	if err != nil || after == nil {
		if err == nil {
			err = errors.New("the ad group was not found on re-read")
		}
		return settle(model.KeywordOutcomeUnconfirmed, "", fmt.Errorf("%s: confirm ad group %s targeting after the write: %w", op, adGroupID, err))
	}
	if !reddit.SameKeywords(after.Keywords, written) {
		return settle(model.KeywordOutcomeUnconfirmed, "", fmt.Errorf("%s: ad group %s reports a keyword list other than the one written", op, adGroupID))
	}
	if afterRest, ferr := after.OtherDimensionsFingerprint(); ferr != nil || afterRest != before {
		slog.ErrorContext(ctx, "reddit ad group targeting changed outside keywords across a keyword add; verify its targeting in Reddit Ads Manager",
			"project_id", projectID, "campaign_id", campaign.ID, "ad_group_id", adGroupID)
		return settle(model.KeywordOutcomeUnconfirmed, "", fmt.Errorf("%s: ad group %s targeting changed outside keywords across the write", op, adGroupID))
	}
	for i := range out {
		if out[i].Outcome == "" {
			out[i].Outcome = model.KeywordOutcomeApplied
		}
	}
	return out, nil
}

// campaignPlatformID is the campaign's platform id for a message, "" for a nil campaign.
func campaignPlatformID(c *model.Campaign) string {
	if c == nil {
		return ""
	}
	return c.PlatformCampaignID
}
