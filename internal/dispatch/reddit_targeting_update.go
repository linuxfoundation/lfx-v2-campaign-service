// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// redditTargetingUpdateEnabled reports whether this deployment opted in to the Reddit targeting
// update lever (#903). Read per call so it flips without a rebuild. Off by default: no such
// targeting write has been sent to a live Reddit account.
func redditTargetingUpdateEnabled() bool {
	return os.Getenv(constants.EnvRedditTargetingUpdateEnabled) == "true"
}

// errRedditTargetingUpdateDisabled is the 400 sentence while the gate is off.
var errRedditTargetingUpdateDisabled = fmt.Sprintf("Reddit targeting updates are disabled on this deployment (%s is not \"true\"); ask an operator to set it, or change the targeting in Reddit Ads Manager",
	constants.EnvRedditTargetingUpdateEnabled)

const opRedditTargetingUpdate = "write reddit campaign targeting"

// redditTargetingRejected is a 400: the request is refused, Reddit unchanged. reason is a
// service-authored sentence.
func redditTargetingRejected(reason string, cause error) error {
	return &rejectedTargetingError{reason: reason, err: fmt.Errorf("%s: %w: %w", opRedditTargetingUpdate, cause, domain.ErrTargetingRejected)}
}

// unwritableTargetingError marks a targeting update refused because of the CAMPAIGN (its state,
// its ad groups, what Reddit reports), with the platform unchanged: a 409 whose reason is a
// service-authored sentence, so the service does not answer with another platform's wording.
type unwritableTargetingError struct {
	reason string
	err    error
}

func (e *unwritableTargetingError) Error() string { return e.err.Error() }
func (e *unwritableTargetingError) Unwrap() error { return e.err }

// TargetingUnwritableReason returns the client-safe explanation of the refusal.
func (e *unwritableTargetingError) TargetingUnwritableReason() string { return e.reason }

// redditTargetingUnknownStatus is the refusal (and the read's not-editable reason) for a campaign
// whose configured_status is blank or not one this service recognises (#910).
const redditTargetingUnknownStatus = "Reddit reported a campaign status this service does not recognise, so whether the campaign is live cannot be established; change the targeting in Reddit Ads Manager"

func redditTargetingUnwritable(reason string, cause error) error {
	return redditTargetingUnwritableOp(opRedditTargetingUpdate, reason, cause)
}

// redditTargetingUnwritableOp is redditTargetingUnwritable for another operation on the same
// targeting (the read, #912), so its log line names that operation.
func redditTargetingUnwritableOp(op, reason string, cause error) error {
	return &unwritableTargetingError{reason: reason, err: fmt.Errorf("%s: %w: %w", op, cause, domain.ErrTargetingUnwritable)}
}

// redditTargetingWrite is one ad group's planned write: the read it is built from, the members it
// sets (an empty list clears one) and the fingerprint of every other member.
type redditTargetingWrite struct {
	id   string
	base *reddit.AdGroupTargeting
	set  map[string][]string
	rest string
}

// WriteTargeting implements service.TargetingWriter for Reddit (#903): it replaces the
// communities, interests, geolocations and excluded geolocations named in change.Reddit on the ad
// groups the create recorded, each by a whole-targeting PATCH of the ad group that sends every
// other member back exactly as read (keywords, excluded keywords, placements, devices, custom
// audiences and the rest).
//
// WHERE EACH MEMBER GOES, as at create: communities and interests to the subreddit ad group of a
// split create (#804), or to the campaign's single ad group; geolocations and excluded
// geolocations to every recorded ad group. Communities are refused (409) when there is no
// subreddit ad group, unless the single ad group already targets communities: adding them to a
// keyword-only ad group would make a mixed one no LFX create makes. Interests are refused when the
// only ad group is a keyword ad group.
//
// GUARDS, all before any write: the gate (400); the request rules (reddit.NormalizeTargetingUpdate,
// and REDDIT_SUBCOUNTRY_GEO_ENABLED / REDDIT_SUBCOUNTRY_EXCLUSIONS_ENABLED /
// REDDIT_TARGETING_EXCLUSIONS_ENABLED for the inputs create gates behind them) (400); provenance;
// at least one recorded ad group, else 409 (adopted); the account; the campaign read (present,
// status reported, not ARCHIVED or DELETED); community and interest resolution behind
// REDDIT_TARGETING_RESOLUTION_ENABLED and sub-country validation, as at create (400 on a value
// Reddit does not offer); then, under each ad group's targeting write lock (the keyword levers'),
// the ad group read: present, in the account, reported under THIS campaign, its targeting legible,
// and the final geography passing create's rules (400). A community both targeted and in the ad
// group's excluded_communities is refused (400).
//
// An ad group already holding every requested value is not written; when none needs a write the
// change is recorded with no write. Otherwise each ad group is PATCHed once (never retried on a
// 429) and re-read: the members written must read back as sent and every other member unchanged.
// A failure on the first write is classified (unconfirmed 503, Reddit's definite refusal 400,
// else 503 not modified); any failure after a write applied is UNCONFIRMED ("partially applied").
// On success the row's config snapshot records the new values.
func (d *RedditDispatcher) WriteTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.TargetingChange) (retErr error) {
	if !redditTargetingUpdateEnabled() {
		return redditTargetingRejected(errRedditTargetingUpdateDisabled, errors.New("deployment gate off"))
	}
	if change.Reddit == nil {
		return redditTargetingRejected("a Reddit campaign's targeting is changed with reddit_targeting (communities, interests, geolocations, excluded_geolocations), not targeting and geo_targets",
			errors.New("no reddit_targeting"))
	}
	req, err := reddit.NormalizeTargetingUpdate(reddit.TargetingUpdateRequest{
		Communities:          change.Reddit.Communities,
		Interests:            change.Reddit.Interests,
		Geolocations:         change.Reddit.Geolocations,
		ExcludedGeolocations: change.Reddit.ExcludedGeolocations,
	})
	if err != nil {
		return redditTargetingRejected(err.Error(), err)
	}
	if err := redditTargetingUpdateGates(req); err != nil {
		return err
	}

	created, campaignID, groups, err := redditTargetingRow(opRedditTargetingUpdate, campaign)
	if err != nil {
		return err
	}
	audienceGroups, err := redditAudienceAdGroups(groups, req)
	if err != nil {
		return err
	}

	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return err
	}
	if err := verifyRedditAccountMatch(opRedditTargetingUpdate, campaign, client); err != nil {
		return err
	}
	current, err := readRedditTargetingCampaign(ctx, client, res, opRedditTargetingUpdate, campaignID)
	if err != nil {
		return err
	}
	if current.ConfiguredStatus == nil {
		return redditTargetingUnwritable("Reddit did not report the campaign's status; change the targeting in Reddit Ads Manager",
			fmt.Errorf("campaign %s reported no configured_status", campaignID))
	}
	// Closed, as the campaign lookup's and the end-date lever's status switches are (#910): only
	// ACTIVE and PAUSED are writable; ARCHIVED and DELETED are refused with their own sentence,
	// and a blank or unrecognised status is refused too, because whether the campaign is live
	// cannot be established.
	switch *current.ConfiguredStatus {
	case reddit.StatusActive, reddit.StatusPaused:
	case reddit.StatusArchived, reddit.StatusDeleted:
		return redditTargetingUnwritable("the campaign is archived or deleted on Reddit, so its targeting cannot be changed",
			fmt.Errorf("campaign %s is %s", campaignID, *current.ConfiguredStatus))
	default:
		return redditTargetingUnwritable(redditTargetingUnknownStatus,
			fmt.Errorf("campaign %s reported configured_status %q", campaignID, *current.ConfiguredStatus))
	}

	// Values Reddit must confirm it offers, as at create; read-only, so a failure is definite.
	if err := resolveRedditTargetingUpdate(ctx, client, &req); err != nil {
		return err
	}

	// Lock every ad group the update touches, in id order so two updates cannot deadlock, and hold
	// the locks through the confirming re-reads.
	touched := groups
	if req.Geolocations == nil && req.ExcludedGeolocations == nil {
		touched = audienceGroups
	}
	ids := make([]string, 0, len(touched))
	for _, g := range touched {
		ids = append(ids, strings.TrimSpace(g.ID))
	}
	lockOrder := append([]string(nil), ids...)
	sort.Strings(lockOrder)
	var holds []domain.KeywordTargetingLockHold
	defer func() {
		unsettled := redditWriteUnsettled(retErr)
		for _, h := range holds {
			d.releaseRedditTargeting(h, unsettled)
		}
	}()
	for _, id := range lockOrder {
		hold, lerr := d.lockRedditTargeting(ctx, opRedditTargetingUpdate, created, id)
		if lerr != nil {
			if errors.Is(lerr, domain.ErrKeywordTargetingWriteInProgress) {
				return redditTargetingUnwritable("another change to this campaign's ad group targeting is still in progress; nothing was changed — retry shortly", lerr)
			}
			return lerr
		}
		holds = append(holds, hold)
	}

	audience := make(map[string]bool, len(audienceGroups))
	for _, g := range audienceGroups {
		audience[strings.TrimSpace(g.ID)] = true
	}
	var writes []redditTargetingWrite
	for _, id := range ids {
		w, perr := planRedditTargetingWrite(ctx, client, campaignID, id, audience[id], req)
		if perr != nil {
			return perr
		}
		if len(w.set) > 0 {
			writes = append(writes, w)
		}
	}

	applied := 0
	for _, w := range writes {
		if werr := writeRedditTargeting(ctx, client, w); werr != nil {
			switch {
			case applied > 0:
				return &unconfirmedTargetingWriteError{err: fmt.Errorf("%d of the campaign's ad group targeting writes were applied before this one failed (partially applied): %w", applied, werr)}
			case reddit.IsOutcomeUnconfirmed(werr), errors.As(werr, new(*unconfirmedTargetingWriteError)):
				return &unconfirmedTargetingWriteError{err: werr}
			case redditForeignAccount(werr) != nil:
				return redditTargetingUnwritable("one of the campaign's ad groups is reported under another ad account; change the targeting in Reddit Ads Manager", werr)
			case reddit.IsPlatformRefusal(werr):
				return redditTargetingRejected("Reddit refused the targeting for this campaign; nothing was changed", werr)
			}
			return werr
		}
		applied++
	}

	if raw, ok := redditSnapshotWithTargeting(campaign.ConfigSnapshot, req); ok {
		campaign.ConfigSnapshot = raw
	}
	return nil
}

// redditTargetingUpdateGates refuses (400) a request naming an input that create admits only
// behind a flag this deployment has not set.
func redditTargetingUpdateGates(req reddit.TargetingUpdateRequest) error {
	if reddit.HasSubCountry(req.Geolocations) && !redditSubCountryGeoEnabled() {
		return redditTargetingRejected(fmt.Sprintf("reddit_targeting.geolocations: region, city and DMA geolocation ids are disabled on this deployment (%s is not \"true\"); send countries only", constants.EnvRedditSubCountryGeoEnabled),
			errors.New("sub-country geolocations gate off"))
	}
	if reddit.HasCountry(req.ExcludedGeolocations) && !redditTargetingExclusionsEnabled() {
		return redditTargetingRejected(fmt.Sprintf("reddit_targeting.excluded_geolocations: country exclusions are disabled on this deployment (%s is not \"true\")", constants.EnvRedditTargetingExclusionsEnabled),
			errors.New("targeting exclusions gate off"))
	}
	if reddit.HasSubCountry(req.ExcludedGeolocations) && !redditSubCountryExclusionsEnabled() {
		return redditTargetingRejected(fmt.Sprintf("reddit_targeting.excluded_geolocations: region, city and DMA exclusions are disabled on this deployment (%s is not \"true\")", constants.EnvRedditSubCountryExclusionsEnabled),
			errors.New("sub-country exclusions gate off"))
	}
	return nil
}

// redditTargetingRow makes the row checks the targeting update and read share (#903, #912), before
// any request: the row records the ad account it was created under (else provenance unknown, 409),
// at least one ad group (else adopted, 409), and a campaign id and ad group ids that can address a
// Reddit request (409). It returns the creation account, the trimmed campaign id and the ad groups.
func redditTargetingRow(op string, campaign *model.Campaign) (created, campaignID string, groups []reddit.AdGroupResult, err error) {
	created = redditCreationAccountID(campaign)
	if created == "" {
		return "", "", nil, fmt.Errorf("%s: campaign %s does not record which ad account it was created under, so its id cannot be resolved against any account: %w",
			op, campaign.PlatformCampaignID, errors.Join(domain.ErrCampaignProvenanceUnknown, domain.ErrCampaignAccountMismatch))
	}
	groups = redditAdGroups(campaign)
	if len(groups) == 0 {
		return "", "", nil, redditTargetingUnwritableOp(op, "this campaign records no ad group created by this service (it was adopted, or never fully provisioned), so its targeting cannot be changed here; change it in Reddit Ads Manager",
			fmt.Errorf("campaign %s records no ad group", campaign.PlatformCampaignID))
	}
	campaignID = strings.TrimSpace(campaign.PlatformCampaignID)
	if err := reddit.ValidateCampaignID(campaignID); err != nil {
		return "", "", nil, redditTargetingUnwritableOp(op, "this campaign's recorded Reddit campaign id cannot address a Reddit request, so its targeting cannot be changed here; change it in Reddit Ads Manager",
			fmt.Errorf("the campaign row's platform campaign id cannot address a reddit request: %w", err))
	}
	for _, g := range groups {
		if err := reddit.CheckAdGroupID(g.ID); err != nil {
			return "", "", nil, redditTargetingUnwritableOp(op, "one of this campaign's recorded Reddit ad group ids cannot address a Reddit request, so its targeting cannot be changed here; change it in Reddit Ads Manager",
				fmt.Errorf("the campaign row's recorded ad group id cannot address a reddit request: %w", err))
		}
	}
	return created, campaignID, groups, nil
}

// readRedditTargetingCampaign reads the campaign for the targeting update and read: an unusable
// connection account id is the connection's fault, a campaign reported under another account is a
// mismatch (409), and an absent one is ErrPlatformCampaignAbsent (404). Never nil without error.
func readRedditTargetingCampaign(ctx context.Context, client *reddit.Client, res *resolved, op, campaignID string) (*reddit.CampaignSettings, error) {
	current, err := client.GetCampaignSettings(ctx, campaignID)
	if err != nil {
		if errors.Is(err, reddit.ErrInvalidAccountID) {
			return nil, res.systemScoped(fmt.Errorf("%w: %w: %s: the connection's ad account id cannot address a reddit request: %w",
				domain.ErrConnectionNotUsable, domain.ErrProviderConfigInvalid, op, err))
		}
		if mismatch := redditForeignAccount(err); mismatch != nil {
			return nil, fmt.Errorf("%s: campaign %s is reported under ad account %s, not the connection's account %s: %w",
				op, campaignID, mismatch.Reported, client.AccountID(), domain.ErrCampaignAccountMismatch)
		}
		return nil, fmt.Errorf("%s: read campaign: %w", op, err)
	}
	if current == nil {
		return nil, fmt.Errorf("%w: reddit campaign %s", domain.ErrPlatformCampaignAbsent, campaignID)
	}
	return current, nil
}

// readRedditAdGroupTargeting reads one recorded ad group's targeting for the targeting update and
// read, and proves it is this campaign's: present, in the connection's account (GetAdGroupTargeting
// checks it), reported under campaignID, and legible. Each failure but a plain read error is a 409
// with a Reddit sentence.
func readRedditAdGroupTargeting(ctx context.Context, client *reddit.Client, op, campaignID, adGroupID string) (*reddit.AdGroupTargeting, error) {
	t, err := client.GetAdGroupTargeting(ctx, adGroupID)
	if err != nil {
		switch {
		case errors.Is(err, reddit.ErrTargetingUnreadable):
			return nil, redditTargetingUnwritableOp(op, "Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager", err)
		case redditForeignAccount(err) != nil:
			return nil, redditTargetingUnwritableOp(op, "one of the campaign's ad groups is reported under another ad account; change the targeting in Reddit Ads Manager", err)
		}
		return nil, fmt.Errorf("%s: read ad group %s targeting: %w", op, adGroupID, err)
	}
	if t == nil {
		return nil, redditTargetingUnwritableOp(op, "Reddit no longer holds one of the ad groups this service created for the campaign (it may have been deleted upstream); change the targeting in Reddit Ads Manager",
			fmt.Errorf("ad group %s absent", adGroupID))
	}
	if t.CampaignID == "" || t.CampaignID != campaignID {
		return nil, redditTargetingUnwritableOp(op, "one of the recorded ad groups is not reported under this campaign, so it cannot be established that it is this campaign's; change the targeting in Reddit Ads Manager",
			fmt.Errorf("ad group %s reported under campaign %q, not %s", adGroupID, t.CampaignID, campaignID))
	}
	return t, nil
}

// redditAudienceAdGroups returns the ad groups communities and interests go to: the subreddit ad
// group of a split create, or an ad group with no targeting type — the single ad group of a create
// that did not split, which carries interests even when it targets keywords only, as create sends
// them there. Only a "keywords"-typed ad group (a split create whose subreddit ad group was not
// created) never takes them: when the request names communities or interests and the campaign
// records no other ad group it is refused (409). Communities additionally need the ad group to
// target communities already (planRedditTargetingWrite).
func redditAudienceAdGroups(groups []reddit.AdGroupResult, req reddit.TargetingUpdateRequest) ([]reddit.AdGroupResult, error) {
	var out []reddit.AdGroupResult
	for _, g := range groups {
		if g.Targeting == "" || g.Targeting == reddit.AdGroupTargetingCommunities {
			out = append(out, g)
		}
	}
	if len(out) == 0 && (req.Communities != nil || req.Interests != nil) {
		return nil, redditTargetingUnwritable("this campaign has only a keyword ad group (its subreddit ad group was not created), so communities and interests have no ad group to go to; change them in Reddit Ads Manager",
			errors.New("no subreddit ad group recorded"))
	}
	return out, nil
}

// redditTargetingFieldNames renames the create-path fields a shared refusal names to the PATCH
// body's: a resolution refusal names redditConfig's subreddits or interests, and a sub-country
// validation refusal its subCountryGeoTargets or excludedSubCountryGeoTargets (#910), none of
// which is in the update's request.
var redditTargetingFieldNames = strings.NewReplacer(
	"redditConfig.subreddits", "reddit_targeting.communities",
	"redditConfig.interests", "reddit_targeting.interests",
	"redditConfig."+reddit.FieldSubCountryGeoTargets, "reddit_targeting.geolocations",
	"redditConfig."+reddit.FieldExcludedSubCountryGeoTargets, "reddit_targeting.excluded_geolocations",
)

// resolveRedditTargetingUpdate confirms the request's values the way create does: communities in
// Reddit's spelling and interests as ids behind REDDIT_TARGETING_RESOLUTION_ENABLED, and
// sub-country geolocation ids (already gated) with one validations read. A value Reddit does not
// offer is a 400; a lookup that cannot be completed is a plain error (503, nothing changed).
func resolveRedditTargetingUpdate(ctx context.Context, client *reddit.Client, req *reddit.TargetingUpdateRequest) error {
	refused := func(err error) error {
		var refusal *domain.PreflightRefusal
		if errors.As(err, &refusal) {
			msg := redditTargetingFieldNames.Replace(refusal.OperatorMessage())
			return redditTargetingRejected(msg, err)
		}
		return fmt.Errorf("%s: targeting lookup: %w", opRedditTargetingUpdate, err)
	}
	if redditTargetingResolutionEnabled() {
		if len(req.Communities) > 0 {
			entries := make([]reddit.SubredditEntry, len(req.Communities))
			for i, n := range req.Communities {
				entries[i] = reddit.SubredditEntry{Name: n, Entry: i + 1}
			}
			names, err := client.ResolveCommunities(ctx, entries)
			if err != nil {
				return refused(err)
			}
			req.Communities = names
		}
		if len(req.Interests) > 0 {
			ids, err := client.ResolveInterests(ctx, req.Interests)
			if err != nil {
				return refused(err)
			}
			req.Interests = ids
		}
	}
	targeted, excluded := reddit.SubCountryEntries(req.Geolocations), reddit.SubCountryEntries(req.ExcludedGeolocations)
	if len(targeted) > 0 || len(excluded) > 0 {
		if err := client.ValidateGeolocations(ctx, targeted, excluded); err != nil {
			return refused(err)
		}
	}
	return nil
}

// planRedditTargetingWrite reads one ad group under its lock, proves it is this campaign's, and
// returns the members that differ from the request (none when it already holds them).
func planRedditTargetingWrite(ctx context.Context, client *reddit.Client, campaignID, adGroupID string, audience bool, req reddit.TargetingUpdateRequest) (redditTargetingWrite, error) {
	w := redditTargetingWrite{id: adGroupID, set: map[string][]string{}}
	t, err := readRedditAdGroupTargeting(ctx, client, opRedditTargetingUpdate, campaignID, adGroupID)
	if err != nil {
		return w, err
	}
	read := func(member string) ([]string, error) {
		v, _, merr := t.StringMember(member)
		if merr != nil {
			return nil, redditTargetingUnwritable("Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager",
				fmt.Errorf("ad group %s %s: %w", adGroupID, member, merr))
		}
		return v, nil
	}

	if audience && req.Communities != nil {
		have, rerr := read(reddit.MemberCommunities)
		if rerr != nil {
			return w, rerr
		}
		if len(have) == 0 {
			return w, redditTargetingUnwritable("the campaign's ad group targets no community, so adding communities would turn it into a different kind of ad group; change it in Reddit Ads Manager",
				fmt.Errorf("ad group %s has no communities", adGroupID))
		}
		excluded, eerr := t.ExcludedCommunities()
		if eerr != nil {
			return w, redditTargetingUnwritable("Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager", eerr)
		}
		ex := make(map[string]bool, len(excluded))
		for _, e := range excluded {
			ex[strings.ToLower(strings.TrimSpace(e))] = true
		}
		for _, c := range req.Communities {
			if ex[strings.ToLower(c)] {
				return w, redditTargetingRejected(fmt.Sprintf("reddit_targeting.communities: %s is excluded on the campaign's ad group; a community cannot be both targeted and excluded", domain.CallerValue(c)),
					errors.New("community also excluded"))
			}
		}
		if !reddit.SameMemberValues(reddit.MemberCommunities, have, req.Communities) {
			w.set[reddit.MemberCommunities] = req.Communities
		}
	}
	if audience && req.Interests != nil {
		have, rerr := read(reddit.MemberInterests)
		if rerr != nil {
			return w, rerr
		}
		if !reddit.SameMemberValues(reddit.MemberInterests, have, req.Interests) {
			w.set[reddit.MemberInterests] = req.Interests
		}
	}
	if req.Geolocations != nil || req.ExcludedGeolocations != nil {
		haveGeo, rerr := read(reddit.MemberGeolocations)
		if rerr != nil {
			return w, rerr
		}
		haveExcl, rerr := read(reddit.MemberExcludedGeolocations)
		if rerr != nil {
			return w, rerr
		}
		geos, excl := req.Geolocations, req.ExcludedGeolocations
		if geos == nil {
			geos = upperAll(haveGeo)
		}
		if excl == nil {
			excl = upperAll(haveExcl)
		}
		geos, excl, gerr := reddit.CheckGeoPair(geos, excl)
		if gerr != nil {
			return w, redditTargetingRejected(gerr.Error(), gerr)
		}
		if req.Geolocations != nil && !reddit.SameMemberValues(reddit.MemberGeolocations, haveGeo, geos) {
			w.set[reddit.MemberGeolocations] = geos
		}
		if req.ExcludedGeolocations != nil && !reddit.SameMemberValues(reddit.MemberExcludedGeolocations, haveExcl, excl) {
			w.set[reddit.MemberExcludedGeolocations] = excl
		}
	}
	if len(w.set) == 0 {
		return w, nil
	}
	names := make([]string, 0, len(w.set))
	for k := range w.set {
		names = append(names, k)
	}
	rest, ferr := t.FingerprintExceptMembers(names...)
	if ferr != nil {
		return w, redditTargetingUnwritable("Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager", ferr)
	}
	w.base, w.rest = t, rest
	return w, nil
}

// writeRedditTargeting sends one ad group's PATCH and confirms it with a re-read: the members
// written read back as sent (a cleared one absent or empty) and every other member unchanged. A
// re-read that cannot confirm it is UNCONFIRMED.
func writeRedditTargeting(ctx context.Context, client *reddit.Client, w redditTargetingWrite) error {
	if err := client.ReplaceAdGroupTargetingMembers(ctx, w.id, w.base, w.set); err != nil {
		return fmt.Errorf("%s for ad group %s: %w", opRedditTargetingUpdate, w.id, err)
	}
	unconfirmed := func(format string, args ...any) error {
		return &unconfirmedTargetingWriteError{err: fmt.Errorf("%s: ad group %s: "+format, append([]any{opRedditTargetingUpdate, w.id}, args...)...)}
	}
	after, err := client.GetAdGroupTargeting(ctx, w.id)
	if err != nil || after == nil {
		if err == nil {
			err = errors.New("the ad group was not found on re-read")
		}
		return unconfirmed("confirm the targeting after the write: %w", err)
	}
	// The same parent the planning read proved: an omitted or different campaign on the re-read
	// cannot confirm the write was this campaign's.
	if after.CampaignID == "" || after.CampaignID != w.base.CampaignID {
		return unconfirmed("the re-read reports the ad group under campaign %q, not %s", after.CampaignID, w.base.CampaignID)
	}
	names := make([]string, 0, len(w.set))
	for member, want := range w.set {
		names = append(names, member)
		got, _, gerr := after.StringMember(member)
		if gerr != nil || !reddit.SameMemberValues(member, got, want) {
			return unconfirmed("the re-read reports a %s other than the one written", member)
		}
	}
	rest, ferr := after.FingerprintExceptMembers(names...)
	if ferr != nil || rest != w.rest {
		return unconfirmed("targeting changed outside the members written across the write")
	}
	return nil
}

func upperAll(in []string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = strings.ToUpper(strings.TrimSpace(v))
	}
	return out
}

// redditSnapshotWithTargeting returns the row's config_snapshot (redditConfig) with the members
// the request named recorded in create's keys: subreddits, interests, geoTargets and
// subCountryGeoTargets, excludedGeoTargets and excludedSubCountryGeoTargets. Every other key is
// kept. A snapshot that is missing or not an object (a caller may have replaced it) starts from an
// empty object, as linkedinTargetingSnapshot does (#910), so a confirmed update is never left
// unrecorded; false only when a value cannot be encoded.
func redditSnapshotWithTargeting(raw json.RawMessage, req reddit.TargetingUpdateRequest) (json.RawMessage, bool) {
	fields, ok := snapshotFields(raw)
	if !ok {
		fields = map[string]json.RawMessage{}
	}
	put := func(key string, v []string) bool {
		if v == nil {
			v = []string{}
		}
		b, err := jsonMarshalNoEscape(v)
		if err != nil {
			return false
		}
		fields[key] = b
		return true
	}
	split := func(in []string) (countries, sub []string) {
		countries, sub = []string{}, []string{}
		for _, g := range in {
			if len(g) == 2 {
				countries = append(countries, g)
			} else {
				sub = append(sub, g)
			}
		}
		return countries, sub
	}
	if req.Communities != nil && !put("subreddits", req.Communities) {
		return nil, false
	}
	if req.Interests != nil && !put("interests", req.Interests) {
		return nil, false
	}
	if req.Geolocations != nil {
		countries, sub := split(req.Geolocations)
		if !put("geoTargets", countries) {
			return nil, false
		}
		if len(sub) > 0 {
			if !put("subCountryGeoTargets", sub) {
				return nil, false
			}
		} else {
			delete(fields, "subCountryGeoTargets")
		}
	}
	if req.ExcludedGeolocations != nil {
		countries, sub := split(req.ExcludedGeolocations)
		if !put("excludedGeoTargets", countries) {
			return nil, false
		}
		if len(sub) > 0 {
			if !put("excludedSubCountryGeoTargets", sub) {
				return nil, false
			}
		} else {
			delete(fields, "excludedSubCountryGeoTargets")
		}
	}
	out, err := jsonMarshalNoEscape(fields)
	if err != nil {
		return nil, false
	}
	return out, true
}

// snapshotFields decodes a config snapshot that is a JSON object; false when it is missing or not
// one (a caller may have replaced it).
func snapshotFields(raw json.RawMessage) (map[string]json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

// jsonMarshalNoEscape is json.Marshal without HTML escaping or the Encoder's trailing newline, so
// the snapshot keeps the bytes it was read with.
func jsonMarshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
