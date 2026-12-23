// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

const opRedditTargetingRead = "read reddit campaign targeting"

// redditMembers is the order the four reddit_targeting members are reported in.
var redditMembers = []string{reddit.MemberCommunities, reddit.MemberInterests, reddit.MemberGeolocations, reddit.MemberExcludedGeolocations}

// redditAdGroupRead is one recorded ad group's members as read, each de-duplicated in Reddit's
// order. communities, interests and excludedCommunities are read only on an audience ad group
// (redditAudienceAdGroups), the one the update writes them to.
type redditAdGroupRead struct {
	audience            bool
	communities         []string
	interests           []string
	excludedCommunities []string
	geos                []string
	excluded            []string
}

// ReadTargeting implements service.TargetingReader for Reddit (#912): the communities, interests,
// geolocations and excluded geolocations update-campaign-targeting's reddit_targeting writes
// (WriteTargeting), as the ad groups the create recorded hold them, in the form the update accepts,
// so the editor opens on what Reddit serves.
//
// STRICTLY READ-ONLY: one GET of the campaign and one GET /ad_groups/{id} per recorded ad group;
// nothing is written upstream or to the row, and no targeting lock is taken (the row version the
// editor sends back as If-Match is what guards the update).
//
// GUARDS are the update's, in its order: REDDIT_TARGETING_UPDATE_ENABLED (400 while off, before
// anything is read: the read exists only to feed that update); the row checks (redditTargetingRow:
// provenance, at least one recorded ad group, addressable ids; 409); the connection's account
// against the row's; the campaign read (absent 404, another account 409); each ad group read
// (readRedditAdGroupTargeting: present, in the account, under THIS campaign, legible; 409).
//
// PLACEMENT is the update's: communities and interests from the audience ad group (the subreddit
// ad group of a split create, or the single untyped ad group), geolocations and excluded
// geolocations from every recorded ad group, as their union in first-seen order, with a *Differ
// flag when the ad groups do not all hold the same list (sending the union back writes it to
// every ad group).
//
// EDITABLE per member says whether the update would accept that member sent back unchanged
// (redditTargetingNotEditable). Any campaign status but exactly ACTIVE or PAUSED — ARCHIVED,
// DELETED, omitted, blank or unrecognised — makes every member not editable, as the update
// refuses it.
func (d *RedditDispatcher) ReadTargeting(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.CampaignTargetingReadback, error) {
	if !redditTargetingUpdateEnabled() {
		return nil, &rejectedTargetingError{reason: errRedditTargetingUpdateDisabled,
			err: fmt.Errorf("%s: deployment gate off: %w", opRedditTargetingRead, domain.ErrTargetingRejected)}
	}
	created, campaignID, groups, err := redditTargetingRow(opRedditTargetingRead, campaign)
	if err != nil {
		return nil, err
	}
	client, res, err := d.resolveRedditClientWithCreds(ctx, projectID, platform, d.creds.existingResolver(created))
	if err != nil {
		return nil, err
	}
	if err := verifyRedditAccountMatch(opRedditTargetingRead, campaign, client); err != nil {
		return nil, err
	}
	current, err := readRedditTargetingCampaign(ctx, client, res, opRedditTargetingRead, campaignID)
	if err != nil {
		return nil, err
	}

	audienceGroups, _ := redditAudienceAdGroups(groups, reddit.TargetingUpdateRequest{})
	audience := make(map[string]bool, len(audienceGroups))
	for _, g := range audienceGroups {
		audience[strings.TrimSpace(g.ID)] = true
	}
	reads := make([]redditAdGroupRead, 0, len(groups))
	for _, g := range groups {
		id := strings.TrimSpace(g.ID)
		t, rerr := readRedditAdGroupTargeting(ctx, client, opRedditTargetingRead, campaignID, id)
		if rerr != nil {
			return nil, rerr
		}
		r, rerr := redditAdGroupMembers(t, audience[id])
		if rerr != nil {
			return nil, rerr
		}
		reads = append(reads, r)
	}

	rb := redditTargetingReadback(reads)
	rb.NotEditable = redditTargetingNotEditable(groups, reads, rb)
	statusReason := ""
	switch {
	case current.ConfiguredStatus == nil:
		statusReason = "Reddit did not report the campaign's status, so an update would be refused; change the targeting in Reddit Ads Manager"
	case *current.ConfiguredStatus == reddit.StatusActive, *current.ConfiguredStatus == reddit.StatusPaused:
	case *current.ConfiguredStatus == reddit.StatusArchived, *current.ConfiguredStatus == reddit.StatusDeleted:
		statusReason = "the campaign is archived or deleted on Reddit, so its targeting cannot be changed"
	default:
		// Blank or unrecognised: the update refuses it, so nothing is editable (#910).
		statusReason = redditTargetingUnknownStatus
	}
	if statusReason != "" {
		for _, m := range redditMembers {
			rb.NotEditable[m] = statusReason
		}
	}
	out := &model.CampaignTargetingReadback{PlatformCampaignID: campaignID, Reddit: rb}
	out.Editable = len(rb.NotEditable) < len(redditMembers)
	switch {
	case out.Editable:
	case statusReason != "":
		out.NotEditableReason = statusReason
	default:
		out.NotEditableReason = "no member of this campaign's Reddit targeting can be changed here; reddit_targeting.not_editable_reasons says why for each"
	}
	return out, nil
}

// redditAdGroupMembers reads the members the update writes from one ad group's targeting. A
// member that is not an array of strings is the update's 409: it could not write that ad group
// back safely either.
func redditAdGroupMembers(t *reddit.AdGroupTargeting, audience bool) (redditAdGroupRead, error) {
	r := redditAdGroupRead{audience: audience}
	read := func(member string) ([]string, error) {
		v, _, err := t.StringMember(member)
		if err != nil {
			return nil, redditTargetingUnwritableOp(opRedditTargetingRead, "Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager",
				fmt.Errorf("ad group %s %s: %w", t.AdGroupID, member, err))
		}
		return v, nil
	}
	var err error
	if audience {
		var raw []string
		if raw, err = read(reddit.MemberCommunities); err != nil {
			return r, err
		}
		r.communities = reddit.NormalizeSubreddits(raw)
		if raw, err = read(reddit.MemberInterests); err != nil {
			return r, err
		}
		r.interests = distinct(raw, strings.TrimSpace)
		ex, exErr := t.ExcludedCommunities()
		if exErr != nil {
			return r, redditTargetingUnwritableOp(opRedditTargetingRead, "Reddit reports one of the campaign's ad groups with a targeting this service cannot read back safely; change the targeting in Reddit Ads Manager", exErr)
		}
		r.excludedCommunities = ex
	}
	var raw []string
	if raw, err = read(reddit.MemberGeolocations); err != nil {
		return r, err
	}
	r.geos = distinct(raw, upperTrim)
	if raw, err = read(reddit.MemberExcludedGeolocations); err != nil {
		return r, err
	}
	r.excluded = distinct(raw, upperTrim)
	return r, nil
}

func upperTrim(v string) string { return strings.ToUpper(strings.TrimSpace(v)) }

// distinct maps each value through norm and drops blanks and exact duplicates, keeping order.
func distinct(in []string, norm func(string) string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, v := range in {
		v = norm(v)
		if _, dup := seen[v]; v == "" || dup {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// redditTargetingReadback merges the ad groups' members: communities and interests over the
// audience ad groups (one in every LFX create), geolocations and excluded geolocations over every
// ad group, each a union in first-seen order, with the *Differ flags.
func redditTargetingReadback(reads []redditAdGroupRead) *model.RedditTargetingReadback {
	rb := &model.RedditTargetingReadback{
		Communities: []string{}, Interests: []string{}, Geolocations: []string{}, ExcludedGeolocations: []string{},
	}
	var communities, interests, geos, excluded []string
	for i, r := range reads {
		if r.audience {
			communities = append(communities, r.communities...)
			interests = append(interests, r.interests...)
		}
		geos = append(geos, r.geos...)
		excluded = append(excluded, r.excluded...)
		if i > 0 {
			rb.GeolocationsDiffer = rb.GeolocationsDiffer || !reddit.SameMemberValues(reddit.MemberGeolocations, reads[0].geos, r.geos)
			rb.ExcludedGeolocationsDiffer = rb.ExcludedGeolocationsDiffer || !reddit.SameMemberValues(reddit.MemberExcludedGeolocations, reads[0].excluded, r.excluded)
		}
	}
	rb.Communities = append(rb.Communities, reddit.NormalizeSubreddits(communities)...)
	rb.Interests = append(rb.Interests, distinct(interests, strings.TrimSpace)...)
	rb.Geolocations = append(rb.Geolocations, distinct(geos, upperTrim)...)
	rb.ExcludedGeolocations = append(rb.ExcludedGeolocations, distinct(excluded, upperTrim)...)
	return rb
}

// redditTargetingNotEditable returns, for each member the update would refuse sent back unchanged
// (alone, with the row and campaign accepted), its reason. Each check is the update's own:
// redditAudienceAdGroups for a campaign with no audience ad group; planRedditTargetingWrite's
// community checks (the audience ad group targets none; a community also excluded on it);
// NormalizeTargetingUpdate's rules and the create gates (redditTargetingUpdateGates); and
// CheckGeoPair against each ad group's other geography member, as the update pairs them.
func redditTargetingNotEditable(groups []reddit.AdGroupResult, reads []redditAdGroupRead, rb *model.RedditTargetingReadback) map[string]string {
	ne := map[string]string{}
	var audience []redditAdGroupRead
	for _, r := range reads {
		if r.audience {
			audience = append(audience, r)
		}
	}
	if len(audience) == 0 {
		_, err := redditAudienceAdGroups(groups, reddit.TargetingUpdateRequest{Interests: []string{}})
		reason := targetingReason(err)
		if reason == "" {
			reason = "this campaign has no ad group communities and interests go to; change them in Reddit Ads Manager"
		}
		ne[reddit.MemberCommunities], ne[reddit.MemberInterests] = reason, reason
	} else {
		if reason := redditCommunitiesNotEditable(audience, rb.Communities); reason != "" {
			ne[reddit.MemberCommunities] = reason
		}
		if reason := redditMemberRuleReason(reddit.TargetingUpdateRequest{Interests: rb.Interests}); reason != "" {
			ne[reddit.MemberInterests] = reason
		}
	}

	if reason := redditMemberRuleReason(reddit.TargetingUpdateRequest{Geolocations: rb.Geolocations}); reason != "" {
		ne[reddit.MemberGeolocations] = reason
	} else {
		for _, r := range reads {
			if _, _, err := reddit.CheckGeoPair(rb.Geolocations, r.excluded); err != nil {
				ne[reddit.MemberGeolocations] = err.Error()
				break
			}
		}
	}
	if reason := redditMemberRuleReason(reddit.TargetingUpdateRequest{ExcludedGeolocations: rb.ExcludedGeolocations}); reason != "" {
		ne[reddit.MemberExcludedGeolocations] = reason
	} else {
		for _, r := range reads {
			if _, _, err := reddit.CheckGeoPair(r.geos, rb.ExcludedGeolocations); err != nil {
				ne[reddit.MemberExcludedGeolocations] = err.Error()
				break
			}
		}
	}
	return ne
}

// redditCommunitiesNotEditable is planRedditTargetingWrite's community checks on every audience ad
// group, then the request rules.
func redditCommunitiesNotEditable(audience []redditAdGroupRead, communities []string) string {
	for _, r := range audience {
		if len(r.communities) == 0 {
			return "the campaign's ad group targets no community, so adding communities would turn it into a different kind of ad group; change it in Reddit Ads Manager"
		}
	}
	if reason := redditMemberRuleReason(reddit.TargetingUpdateRequest{Communities: communities}); reason != "" {
		return reason
	}
	for _, r := range audience {
		ex := make(map[string]bool, len(r.excludedCommunities))
		for _, e := range r.excludedCommunities {
			ex[strings.ToLower(strings.TrimSpace(e))] = true
		}
		for _, c := range communities {
			if ex[strings.ToLower(c)] {
				return fmt.Sprintf("reddit_targeting.communities: %s is excluded on the campaign's ad group; a community cannot be both targeted and excluded", domain.CallerValue(c))
			}
		}
	}
	return ""
}

// redditMemberRuleReason is the update's request rules and create gates on a request naming one
// member: "" when it would pass them.
func redditMemberRuleReason(req reddit.TargetingUpdateRequest) string {
	norm, err := reddit.NormalizeTargetingUpdate(req)
	if err != nil {
		return err.Error()
	}
	return targetingReason(redditTargetingUpdateGates(norm))
}

// targetingReason is the service-authored sentence a targeting refusal carries; "" for nil.
func targetingReason(err error) string {
	var rejected *rejectedTargetingError
	var unwritable *unwritableTargetingError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &rejected):
		return rejected.TargetingRejectedReason()
	case errors.As(err, &unwritable):
		return unwritable.TargetingUnwritableReason()
	}
	return err.Error()
}
