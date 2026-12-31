// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"strconv"
	"strings"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/infrastructure/indexer"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
)

// TargetingUpdateMarketingOpsInputs names the update-campaign-targeting inputs that name a
// resource on the LinkedIn ad account (#666): audienceMatchingSegments and dynamicSegments in any
// include clause or in exclude — the same facets LinkedInMarketingOpsInputs gates at create, for
// the same reason. Any non-empty list counts; every name is service-derived.
func TargetingUpdateMarketingOpsInputs(t *briefs.LinkedinTargetingUpdate) []string {
	if t == nil {
		return nil
	}
	segmentKeys := []string{linkedin.FacetAudienceMatchingSegments, linkedin.FacetDynamicSegments}
	var set []string
	for i, clause := range t.Include {
		for _, k := range segmentKeys {
			if len(clause[k]) > 0 {
				set = append(set, "targeting.include["+strconv.Itoa(i)+"]."+k)
			}
		}
	}
	for _, k := range segmentKeys {
		if len(t.Exclude[k]) > 0 {
			set = append(set, "targeting.exclude."+k)
		}
	}
	return set
}

// MetaTargetingUpdateMarketingOpsInputs names the meta_targeting members that refer to resources of
// the ad account (#981), as MetaMarketingOpsInputs does for the create. An EMPTY list counts: it
// removes an audience, and an exclusion, someone with the role set.
func MetaTargetingUpdateMarketingOpsInputs(t *briefs.MetaTargetingUpdate) []string {
	if t == nil {
		return nil
	}
	var set []string
	if t.CustomAudiences != nil {
		set = append(set, "meta_targeting.custom_audiences")
	}
	if t.ExcludedCustomAudiences != nil {
		set = append(set, "meta_targeting.excluded_custom_audiences")
	}
	return set
}

// UpdateCampaignTargeting REPLACES a campaign's audience targeting ON THE AD PLATFORM, then
// persists the row's config snapshot as the adapter recorded it (#666). It is UpdateCampaignBid's
// twin — the same validation-before-load order, If-Match handling, claim, platform-first-then-
// persist split and error mapping — with the targeting sentinels and the global_marketing_ops
// check the segment facets need. Read UpdateCampaignBudget for the reasoning behind each step.
func (s *BriefService) UpdateCampaignTargeting(ctx context.Context, p *briefs.UpdateCampaignTargetingPayload) (*briefs.Campaign, error) {
	ctx, xs := s.withIndexSync(ctx, p != nil && p.XSync, "update-campaign-targeting")
	res, err := s.updateCampaignTargeting(ctx, p)
	return xs.finishCampaign(ctx, res, err)
}

func (s *BriefService) updateCampaignTargeting(ctx context.Context, p *briefs.UpdateCampaignTargetingPayload) (*briefs.Campaign, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	if err := targetingPayloadShape(p); err != nil {
		return nil, err
	}

	if m := p.MetaTargeting; m != nil && m.AdSetID != nil && !metaAdSetIDOK(*m.AdSetID) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "meta_targeting." + metaAdSetIDShape}
	}

	// The ad-segment facets name resources of the ad account: ops-only, before anything is loaded.
	if fields := TargetingUpdateMarketingOpsInputs(p.Targeting); len(fields) > 0 {
		named := strings.Join(fields, ", ")
		unavailable := &briefs.ConnServiceUnavailableError{Code: "503",
			Message: "could not verify the global_marketing_ops role that these targeting inputs require (" + named + "); retry, or omit them"}
		forbidden := &briefs.ForbiddenError{Code: "403",
			Message: "targeting inputs that name a resource on the LinkedIn ad account require the global_marketing_ops role on this project: " + named}
		if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, named, unavailable, forbidden); err != nil {
			return nil, err
		}
	}

	// Meta custom audiences are resources of the shared ad account, as at create.
	if fields := MetaTargetingUpdateMarketingOpsInputs(p.MetaTargeting); len(fields) > 0 {
		named := strings.Join(fields, ", ")
		unavailable := &briefs.ConnServiceUnavailableError{Code: "503",
			Message: "could not verify the global_marketing_ops role that these targeting inputs require (" + named + "); retry, or omit them"}
		forbidden := &briefs.ForbiddenError{Code: "403",
			Message: "targeting inputs that name a resource on the Meta ad account require the global_marketing_ops role on this project: " + named}
		if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, named, unavailable, forbidden); err != nil {
			return nil, err
		}
	}

	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if !model.CampaignStatusToggleable(existing.Status) && existing.Status != model.CampaignStatusCreatedDegraded {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a state where its targeting can be changed (it is still provisioning or needs reconciliation); resolve its status first"}
	}
	if existing.Platform.Kind() == model.ChannelEmail {
		return nil, &briefs.BadRequestError{Code: "400", Message: "targeting changes do not apply to the email channel"}
	}
	if existing.PlatformCampaignID == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so there is no upstream targeting to change"}
	}
	if p.RedditTargeting != nil && existing.Platform != model.ProviderRedditAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "reddit_targeting applies to Reddit campaigns only; send targeting and geo_targets for a LinkedIn campaign"}
	}
	if p.MetaTargeting != nil && existing.Platform != model.ProviderMetaAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "meta_targeting applies to Meta campaigns only"}
	}

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, p.ProjectID, p.BriefID, p.CampaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()

	var change model.TargetingChange
	switch {
	case p.MetaTargeting != nil:
		m := p.MetaTargeting
		change.Meta = &model.MetaTargetingChange{
			AdSetID: derefString(m.AdSetID),
			AgeMin:  m.AgeMin, AgeMax: m.AgeMax, Genders: m.Genders,
			CustomAudiences: m.CustomAudiences, ExcludedCustomAudiences: m.ExcludedCustomAudiences,
			AdvantageAudience: m.AdvantageAudience, Locales: m.Locales,
			Interests: m.Interests, Behaviors: m.Behaviors, WorkPositions: m.WorkPositions,
			Countries: m.Countries, Regions: m.Regions, Cities: m.Cities,
		}
	case p.RedditTargeting != nil:
		change.Reddit = &model.RedditTargetingChange{
			Communities:          p.RedditTargeting.Communities,
			Interests:            p.RedditTargeting.Interests,
			Geolocations:         p.RedditTargeting.Geolocations,
			ExcludedGeolocations: p.RedditTargeting.ExcludedGeolocations,
		}
	default:
		change = model.TargetingChange{Include: p.Targeting.Include, Exclude: p.Targeting.Exclude, GeoTargets: p.GeoTargets}
	}
	// The adapter records what it sent on the row's snapshot; work on a copy so a refusal leaves
	// the loaded row untouched.
	row := *existing
	if werr := orch.WriteCampaignTargeting(ctx, p.ProjectID, existing.Platform, &row, change); werr != nil {
		return nil, targetingWriteError(ctx, p, existing, werr, campaignRepo, lockToken, &releaseNow)
	}

	row.UpdatedBy = attributedActor(ctx, "update campaign targeting")
	persistCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistResultTimeout)
	defer cancel()
	updated, uerr := campaignRepo.ReplaceCampaign(persistCtx, &row, version, lockToken, s.campaignIndexPayload(indexer.ActionUpdated))
	if uerr != nil {
		slog.ErrorContext(ctx, "campaign targeting changed on the platform but the DB row write failed (platform/DB diverged)",
			"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
			"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID, "error", uerr)
		return nil, mapBriefErr(uerr)
	}
	slog.InfoContext(ctx, "campaign targeting replaced on the ad platform and persisted",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
		"include_clauses", len(change.Include), "geo_targets", len(change.GeoTargets), "reddit_targeting", change.Reddit != nil, "meta_targeting", change.Meta != nil, "ad_set_id", metaTargetingAdSet(change))
	return campaignResult(updated), nil
}

func metaTargetingAdSet(c model.TargetingChange) string {
	if c.Meta == nil {
		return ""
	}
	return c.Meta.AdSetID
}

// targetingPayloadShape refuses (400) a request that names no platform's targeting or mixes them: a
// LinkedIn campaign takes targeting and geo_targets, both required; a Reddit campaign takes
// reddit_targeting (#903); a Meta campaign takes meta_targeting (#981). Which one the campaign needs
// is checked once the row is loaded.
func targetingPayloadShape(p *briefs.UpdateCampaignTargetingPayload) error {
	// By PRESENCE, not length: {"geo_targets":[],"reddit_targeting":{...}} names both shapes.
	linkedIn := p.Targeting != nil || p.GeoTargets != nil
	shapes := 0
	for _, named := range []bool{linkedIn, p.RedditTargeting != nil, p.MetaTargeting != nil} {
		if named {
			shapes++
		}
	}
	switch {
	case shapes > 1:
		return &briefs.BadRequestError{Code: "400", Message: "send only one of: targeting and geo_targets (LinkedIn), reddit_targeting (Reddit), meta_targeting (Meta)"}
	case shapes == 0:
		return &briefs.BadRequestError{Code: "400", Message: "targeting and geo_targets (LinkedIn), reddit_targeting (Reddit) or meta_targeting (Meta) is required"}
	case !linkedIn:
		return nil
	case p.Targeting == nil:
		return &briefs.BadRequestError{Code: "400", Message: "targeting is required"}
	case len(p.GeoTargets) == 0:
		return &briefs.BadRequestError{Code: "400", Message: "geo_targets is required"}
	}
	return nil
}

// targetingWriteError maps a WriteCampaignTargeting failure to the API error, logging each. An
// UNCONFIRMED outcome keeps the claim for the cooldown, as the bid lever does.
func targetingWriteError(ctx context.Context, p *briefs.UpdateCampaignTargetingPayload, existing *model.Campaign, werr error, campaignRepo domain.CampaignRepository, lockToken domain.CampaignLockToken, releaseNow *bool) error {
	const failed = "the campaign targeting could not be changed"
	logArgs := []any{
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform, "platform_campaign_id", existing.PlatformCampaignID,
	}
	var unconfirmed interface{ Unconfirmed() bool }
	var rejected interface{ TargetingRejectedReason() string }
	var unwritable interface{ TargetingUnwritableReason() string }
	switch {
	case errors.Is(werr, ErrTargetingUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "targeting changes are supported for LinkedIn, Reddit and Meta campaigns only"}
	case errors.Is(werr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet, so there is no upstream targeting to change"}
	case errors.As(werr, &rejected):
		slog.InfoContext(ctx, "campaign targeting change refused: the requested targeting is not accepted",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested targeting is not accepted: " + safeErrSummary(errors.New(rejected.TargetingRejectedReason()))}
	case errors.Is(werr, ErrTargetingRejected):
		return &briefs.BadRequestError{Code: "400", Message: "the requested targeting is not accepted"}
	case errors.Is(werr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "campaign targeting change blocked: campaign does not record which ad account it was created under",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its targeting cannot be changed safely — it must be re-dispatched first"}
	case errors.Is(werr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "campaign targeting change blocked: campaign belongs to a different ad account than the current connection",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to change its targeting"}
	case errors.As(werr, &unwritable):
		slog.WarnContext(ctx, "campaign targeting change refused: the targeting cannot be replaced here",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's targeting cannot be changed here: " + safeErrSummary(errors.New(unwritable.TargetingUnwritableReason()))}
	case errors.Is(werr, domain.ErrTargetingLocationFacetUnknown):
		slog.WarnContext(ctx, "campaign targeting change refused: the row records an unknown location facet",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's targeting cannot be changed here: its row records a location facet (recent or permanent location vs permanent only) this service does not send, so an update could change who it reaches — change it in LinkedIn Campaign Manager"}
	case errors.Is(werr, ErrTargetingUnwritable):
		slog.WarnContext(ctx, "campaign targeting change refused: the targeting cannot be replaced here",
			append(logArgs, "error", safeErrSummary(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's targeting cannot be changed here: it was adopted, its row does not record the employer exclusions it was created with (rows created before this lever, or whose create reused an existing campaign), or LinkedIn reports it ended or omits its account or status — change it in LinkedIn Campaign Manager"}
	case errors.Is(werr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "campaign targeting change refused: the platform holds no such campaign", logArgs...)
		return &briefs.NotFoundError{Code: "404", Message: "the platform holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(werr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; campaign targeting changes are failing for every project without its own connection",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; campaign targeting changes are failing while force-system mode is on", logArgs...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrCredentialDecryptionFailed):
		// Attributed to the row that FAILED (the LF system row when the error says so), with the
		// requester beside it, as the bid, budget and keyword handlers log it. NO error text: the
		// chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "campaign targeting change blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
			"project_id", credentialOwnerProject(werr, p.ProjectID), "requested_by_project_id", p.ProjectID,
			"brief_id", p.BriefID, "campaign_id", p.CampaignID, "platform", existing.Platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrServiceDefect):
		slog.ErrorContext(ctx, "campaign targeting change blocked by a defect in this service, not in the connection",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(werr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before changing a campaign's targeting"}
	case errors.Is(werr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "campaign targeting change blocked: the project's connection is not usable",
			append(logArgs, "reason", unusableConnectionReason(werr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection is not ready — repair the connection before changing a campaign's targeting"}
	case errors.Is(werr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's channel; connect it before changing a campaign's targeting"}
	case errors.As(werr, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "campaign targeting change outcome is UNCONFIRMED (the platform may or may not reflect the new targeting)",
			append(logArgs, "error", werr)...)
		*releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		if existing.Platform == model.ProviderRedditAds {
			return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign targeting change is unconfirmed — it may or may not have been applied on Reddit, and some ad groups may hold the new targeting while others do not; verify the targeting in Reddit Ads Manager before retrying"}
		}
		if existing.Platform == model.ProviderMetaAds {
			return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign targeting change is unconfirmed — it may or may not have been applied on Meta; verify the targeting in Meta Ads Manager before retrying"}
		}
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign targeting change is unconfirmed — it may or may not have been applied on LinkedIn; verify the targeting in Campaign Manager before retrying"}
	default:
		slog.WarnContext(ctx, "campaign targeting change failed on the ad platform", append(logArgs, "error", werr)...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the campaign targeting could not be changed on the ad platform; the campaign was not modified"}
	}
}

// GetCampaignTargeting reads a LinkedIn campaign's CURRENT audience targeting from LinkedIn in
// update-campaign-targeting's request shape, with the row's version for If-Match (#851). A pure
// read: the platform is only read and the row is never written. A Reddit campaign (#912) answers
// reddit_targeting instead, in the update's reddit_targeting shape, and a Meta campaign (#1248)
// meta_targeting, one entry per ad set.
//
// MARKETING-OPS ONLY, EXCEPT ON A REDDIT ROW. The row is loaded first (project-scoped), then every
// row that is not Reddit's — LinkedIn's and any unsupported platform's alike — takes the
// global_marketing_ops check BEFORE anything resolves credentials or reads the platform, with the
// same 403/503 update-campaign-targeting gives its segment facets: LinkedIn's targeting names
// resources of the ad account (segments, the staff exclusions), and Meta's its custom audiences. A Reddit row skips it because
// update-campaign-targeting never applies it to reddit_targeting — its only ops check is
// TargetingUpdateMarketingOpsInputs, over the LinkedIn targeting member — so a caller who may write
// a Reddit campaign's targeting may also read it.
func (s *BriefService) GetCampaignTargeting(ctx context.Context, p *briefs.GetCampaignTargetingPayload) (*briefs.LinkedinCampaignTargeting, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	const named = "campaign targeting readback"
	unavailable := &briefs.ConnServiceUnavailableError{Code: "503",
		Message: "could not verify the global_marketing_ops role that reading a campaign's targeting requires; retry"}
	forbidden := &briefs.ForbiddenError{Code: "403",
		Message: "reading a campaign's targeting requires the global_marketing_ops role on this project"}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	// Deny by default: only a Reddit row skips the check, and nothing below runs before it.
	if existing.Platform != model.ProviderRedditAds {
		if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, named, unavailable, forbidden); err != nil {
			return nil, err
		}
	}
	rb, rerr := orch.ReadCampaignTargeting(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, targetingReadError(ctx, p, existing, rerr)
	}
	return targetingReadbackResult(existing, rb), nil
}

// targetingReadbackResult renders the readback with the row's identity and version.
func targetingReadbackResult(c *model.Campaign, rb *model.CampaignTargetingReadback) *briefs.LinkedinCampaignTargeting {
	if rb.Reddit != nil {
		return redditTargetingReadbackResult(c, rb)
	}
	if rb.Meta != nil {
		return metaTargetingReadbackResult(c, rb)
	}
	include := rb.Include
	if include == nil {
		include = []map[string][]string{}
	}
	geo := rb.GeoTargets
	if geo == nil {
		geo = []string{}
	}
	out := &briefs.LinkedinCampaignTargeting{
		CampaignID:         c.ID,
		PlatformCampaignID: rb.PlatformCampaignID,
		Version:            c.Version,
		Etag:               optStr(briefETag(c.Version)),
		GeoTargets:         geo,
		LocationFacet:      optStr(rb.LocationFacet),
		Targeting:          &briefs.LinkedinTargetingRead{Include: include, Exclude: rb.Exclude},
		InterfaceLocales:   rb.InterfaceLocales,
		EmployerExclusions: rb.EmployerExclusions,
		Editable:           rb.Editable,
	}
	if rb.CampaignLocale != "" {
		out.CampaignLocale = optStr(rb.CampaignLocale)
	}
	// The row check update-campaign-targeting makes before anything else.
	if rowReason := rowTargetingNotEditable(c); rowReason != "" {
		out.Editable = false
		out.NotEditableReason = optStr(rowReason)
	} else if !rb.Editable {
		out.NotEditableReason = optStr(rb.NotEditableReason)
	}
	return out
}

// rowTargetingNotEditable is the row check update-campaign-targeting makes before anything else: a
// campaign still provisioning or needing reconciliation is refused 409 there, so it is not
// editable here. "" when the row allows an update.
func rowTargetingNotEditable(c *model.Campaign) string {
	if !model.CampaignStatusToggleable(c.Status) && c.Status != model.CampaignStatusCreatedDegraded {
		return "this campaign is still provisioning or needs reconciliation; resolve its status before changing its targeting"
	}
	return ""
}

// redditTargetingReadbackResult renders a Reddit readback (#912): the identity and version as for
// LinkedIn, reddit_targeting in place of every LinkedIn member, and each member's editable flag.
// editable and its reason are the dispatcher's (editable when at least one member is); the only
// thing added here is the row check, which makes every member not editable.
func redditTargetingReadbackResult(c *model.Campaign, rb *model.CampaignTargetingReadback) *briefs.LinkedinCampaignTargeting {
	r := rb.Reddit
	nonNil := func(v []string) []string {
		if v == nil {
			return []string{}
		}
		return v
	}
	reasons := make(map[string]string, len(r.NotEditable))
	for k, v := range r.NotEditable {
		reasons[k] = v
	}
	editable, notEditable := rb.Editable, rb.NotEditableReason
	if rowReason := rowTargetingNotEditable(c); rowReason != "" {
		for _, m := range []string{reddit.MemberCommunities, reddit.MemberInterests, reddit.MemberGeolocations, reddit.MemberExcludedGeolocations} {
			reasons[m] = rowReason
		}
		editable, notEditable = false, rowReason
	}
	memberEditable := func(m string) bool { _, off := reasons[m]; return !off }
	rt := &briefs.RedditTargetingRead{
		Communities:                  nonNil(r.Communities),
		Interests:                    nonNil(r.Interests),
		Geolocations:                 nonNil(r.Geolocations),
		ExcludedGeolocations:         nonNil(r.ExcludedGeolocations),
		GeolocationsDiffer:           r.GeolocationsDiffer,
		ExcludedGeolocationsDiffer:   r.ExcludedGeolocationsDiffer,
		CommunitiesEditable:          memberEditable(reddit.MemberCommunities),
		InterestsEditable:            memberEditable(reddit.MemberInterests),
		GeolocationsEditable:         memberEditable(reddit.MemberGeolocations),
		ExcludedGeolocationsEditable: memberEditable(reddit.MemberExcludedGeolocations),
	}
	if len(reasons) > 0 {
		rt.NotEditableReasons = reasons
	}
	out := &briefs.LinkedinCampaignTargeting{
		CampaignID:         c.ID,
		PlatformCampaignID: rb.PlatformCampaignID,
		Version:            c.Version,
		Etag:               optStr(briefETag(c.Version)),
		Editable:           editable,
		RedditTargeting:    rt,
	}
	if !out.Editable {
		if notEditable == "" {
			notEditable = "no member of this campaign's Reddit targeting can be changed here"
		}
		out.NotEditableReason = optStr(notEditable)
	}
	return out
}

// metaTargetingReadbackResult renders a Meta readback (#1248): the identity and version as for LinkedIn
// and meta_targeting in place of every LinkedIn member. editable and its reason are the dispatcher's,
// with the row check on top.
func metaTargetingReadbackResult(c *model.Campaign, rb *model.CampaignTargetingReadback) *briefs.LinkedinCampaignTargeting {
	refs := func(in []model.MetaTargetingRef) []*briefs.MetaTargetingRef {
		out := make([]*briefs.MetaTargetingRef, len(in))
		for i, r := range in {
			out[i] = &briefs.MetaTargetingRef{ID: r.ID}
			if r.Name != "" {
				out[i].Name = optStr(r.Name)
			}
		}
		return out
	}
	mt := &briefs.MetaTargetingRead{AdSets: make([]*briefs.MetaAdSetTargetingRead, len(rb.Meta.AdSets))}
	for i, s := range rb.Meta.AdSets {
		r := &briefs.MetaAdSetTargetingRead{
			AdSetID: s.AdSetID, AgeMin: s.AgeMin, AgeMax: s.AgeMax, AdvantageAudience: s.AdvantageAudience,
			Genders: append([]string{}, s.Genders...), Locales: append([]int{}, s.Locales...), Countries: append([]string{}, s.Countries...),
			CustomAudiences: refs(s.CustomAudiences), ExcludedCustomAudiences: refs(s.ExcludedCustomAudiences),
			Interests: refs(s.Interests), Behaviors: refs(s.Behaviors), WorkPositions: refs(s.WorkPositions),
			Regions: refs(s.Regions), Cities: refs(s.Cities),
		}
		if s.Name != "" {
			r.Name = optStr(s.Name)
		}
		if len(s.NotEditable) > 0 {
			r.NotEditableReasons = s.NotEditable
		}
		if len(s.ClearOnly) > 0 {
			r.ClearOnlyReasons = s.ClearOnly
		}
		mt.AdSets[i] = r
	}
	out := &briefs.LinkedinCampaignTargeting{
		CampaignID:         c.ID,
		PlatformCampaignID: rb.PlatformCampaignID,
		Version:            c.Version,
		Etag:               optStr(briefETag(c.Version)),
		Editable:           rb.Editable,
		MetaTargeting:      mt,
	}
	if rowReason := rowTargetingNotEditable(c); rowReason != "" {
		out.Editable, out.NotEditableReason = false, optStr(rowReason)
	} else if !rb.Editable {
		out.NotEditableReason = optStr(rb.NotEditableReason)
	}
	return out
}

// targetingReadError maps a ReadCampaignTargeting failure to the API error, logging each, with
// GetCampaignSettings' arms and order (see there for why each sits where it does).
func targetingReadError(ctx context.Context, p *briefs.GetCampaignTargetingPayload, existing *model.Campaign, rerr error) error {
	const failed = "the campaign targeting could not be read"
	logArgs := []any{
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform", existing.Platform,
	}
	// Reddit's (#912) and Meta's (#1248) refusals carry a service-authored sentence, as the update's do; LinkedIn's
	// readback never returns one, so its arms below are unchanged.
	var rejected interface{ TargetingRejectedReason() string }
	var unwritable interface{ TargetingUnwritableReason() string }
	switch {
	case errors.Is(rerr, domain.ErrTargetingReadUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "targeting readback is supported for LinkedIn, Reddit and Meta campaigns only"}
	case errors.Is(rerr, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.As(rerr, &rejected):
		slog.InfoContext(ctx, "campaign targeting readback refused", append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.BadRequestError{Code: "400", Message: "the campaign targeting cannot be read: " + safeErrSummary(errors.New(rejected.TargetingRejectedReason()))}
	case errors.As(rerr, &unwritable):
		slog.WarnContext(ctx, "campaign targeting readback refused: the targeting cannot be changed here",
			append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's targeting cannot be changed here: " + safeErrSummary(errors.New(unwritable.TargetingUnwritableReason()))}
	case errors.Is(rerr, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "campaign targeting readback: the platform holds no such campaign", logArgs...)
		return &briefs.NotFoundError{Code: "404", Message: "the platform holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(rerr, domain.ErrTargetingUnreadable):
		slog.WarnContext(ctx, "campaign targeting readback: the platform reports a targeting shape the update cannot represent",
			append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "LinkedIn reports this campaign's targeting in a shape this service cannot represent — view or change it in LinkedIn Campaign Manager"}
	case errors.Is(rerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "campaign targeting readback blocked: campaign does not record which ad account it was created under",
			append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its targeting cannot be read safely — it must be re-dispatched first"}
	case errors.Is(rerr, domain.ErrCampaignUpstreamIdentityMismatch):
		slog.WarnContext(ctx, "campaign targeting readback blocked: the platform's record of the campaign no longer matches the identity this service recorded",
			append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the platform's record of this campaign no longer matches what this service created, so its targeting cannot be read safely — re-dispatch the campaign"}
	case errors.Is(rerr, ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "campaign targeting readback blocked: campaign belongs to a different ad account than the current connection",
			append(logArgs, "error", safeErrSummary(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account to read its targeting"}
	case errors.Is(rerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; campaign targeting readbacks are failing for every project without its own connection",
			append(logArgs, "reason", unusableConnectionReason(rerr))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; campaign targeting readbacks are failing while force-system mode is on", logArgs...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrNotFound):
		slog.WarnContext(ctx, "campaign targeting readback blocked: no connection configured for this project and provider", logArgs...)
		return &briefs.NotFoundError{Code: "404", Message: "this project has no connection for the campaign's channel; connect it before reading its targeting"}
	case errors.Is(rerr, domain.ErrCredentialDecryptionFailed):
		// NO error text: the chain ends in the Encryptor's own error.
		slog.ErrorContext(ctx, "campaign targeting readback blocked: stored credentials could not be decrypted (key mismatch or corrupted row)",
			"project_id", credentialOwnerProject(rerr, p.ProjectID), "requested_by_project_id", p.ProjectID,
			"brief_id", p.BriefID, "campaign_id", p.CampaignID, "platform", existing.Platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(rerr, domain.ErrAccountNotSelected):
		return &briefs.ConflictError{Code: "409", Message: "this project's ad-platform connection has no ad account selected — save an ad account id on the connection before reading a campaign's targeting"}
	case errors.Is(rerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "campaign targeting readback blocked: the project's connection is not usable",
			append(logArgs, "reason", unusableConnectionReason(rerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's connection for the campaign's channel is not usable — reconnect it before reading its targeting"}
	}
	slog.WarnContext(ctx, "campaign targeting readback failed", append(logArgs, "error", safeErrSummary(rerr))...)
	if existing.Platform == model.ProviderRedditAds {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "this campaign's targeting could not be read from Reddit"}
	}
	if existing.Platform == model.ProviderMetaAds {
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "this campaign's targeting could not be read from Meta"}
	}
	return &briefs.ConnServiceUnavailableError{Code: "503", Message: "this campaign's targeting could not be read from LinkedIn"}
}
