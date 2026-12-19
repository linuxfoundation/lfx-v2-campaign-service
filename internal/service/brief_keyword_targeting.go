// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/googleads"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/twitter"
)

// keywordTargetingPlatform reports whether a campaign's platform carries keywords as TARGETING
// (LFXV2-2665): Reddit (ad group targeting) and X (line item targeting criteria). Google Ads and
// Microsoft Advertising keywords are criteria, reached through apply-keyword-actions instead.
func keywordTargetingPlatform(p model.Provider) bool {
	return p == model.ProviderRedditAds || p == model.ProviderTwitterAds
}

// GetKeywordTargeting reads the keyword targeting of a Reddit or X campaign's one ad group / line
// item. A pure read of the platform; nothing is persisted.
func (s *BriefService) GetKeywordTargeting(ctx context.Context, p *briefs.GetKeywordTargetingPayload) (*briefs.KeywordTargeting, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	// The (project, brief, campaign) triple is the ownership guard, as for every sibling.
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if !keywordTargetingPlatform(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "keyword targeting applies to Reddit and X campaigns only"}
	}
	kt, rerr := orch.ReadKeywordTargeting(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, s.classifyKeywordTargetingError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	out := &briefs.KeywordTargeting{
		CampaignID:        p.CampaignID,
		Platform:          string(existing.Platform),
		TargetingEntityID: kt.EntityID,
		Keywords:          make([]*briefs.KeywordTargetingEntry, 0, len(kt.Keywords)),
		Revision:          optionalString(kt.Revision),
	}
	for _, k := range kt.Keywords {
		out.Keywords = append(out.Keywords, &briefs.KeywordTargetingEntry{
			Keyword:     k.Keyword,
			CriterionID: optionalString(k.CriterionID),
			MatchType:   optionalString(k.MatchType),
		})
	}
	return out, nil
}

// RemoveKeywordTargeting removes keywords from the keyword targeting of a Reddit or X campaign.
//
// Like ApplyKeywordActions it PERSISTS NOTHING — the targeting lives upstream — so it takes no
// campaign write lock, no If-Match, returns no ETag and publishes no index event. (The Reddit
// dispatcher serializes its whole-targeting write per ad group itself.) The row is read to
// authorize and to reach the platform ids, and never written.
func (s *BriefService) RemoveKeywordTargeting(ctx context.Context, p *briefs.RemoveKeywordTargetingPayload) (*briefs.KeywordTargetingRemovals, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if !keywordTargetingPlatform(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "keyword targeting applies to Reddit and X campaigns only"}
	}
	// Goa enforces MinLength(1) for HTTP callers; repeated for a direct caller.
	if len(p.Keywords) == 0 {
		return nil, &briefs.BadRequestError{Code: "400", Message: "at least one keyword to remove is required"}
	}
	removals := make([]model.KeywordTargetingRemoval, 0, len(p.Keywords))
	for _, k := range p.Keywords {
		if k == nil {
			return nil, &briefs.BadRequestError{Code: "400", Message: "a keyword removal entry is empty"}
		}
		r := model.KeywordTargetingRemoval{}
		if k.Keyword != nil {
			r.Keyword = *k.Keyword
		}
		if k.CriterionID != nil {
			r.CriterionID = *k.CriterionID
		}
		removals = append(removals, r)
	}
	revision := ""
	if p.Revision != nil {
		revision = *p.Revision
	}

	outcomes, rerr := orch.RemoveKeywordTargeting(ctx, p.ProjectID, existing.Platform, existing, removals, revision)
	if rerr != nil {
		return nil, s.classifyKeywordTargetingError(ctx, "remove", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	results := make([]*briefs.KeywordTargetingRemovalResult, 0, len(outcomes))
	applied := 0
	for _, o := range outcomes {
		outcome := o.Outcome
		switch outcome {
		case model.KeywordOutcomeApplied, model.KeywordOutcomeFailed, model.KeywordOutcomeUnconfirmed:
		default:
			// An outcome the adapter did not name is not evidence of success.
			outcome = model.KeywordOutcomeUnconfirmed
		}
		results = append(results, &briefs.KeywordTargetingRemovalResult{
			Keyword:     optionalString(o.Keyword),
			CriterionID: optionalString(o.CriterionID),
			Outcome:     outcome,
			ErrorCode:   optionalString(o.ErrorCode),
		})
		if outcome == model.KeywordOutcomeApplied {
			applied++
		}
	}
	return &briefs.KeywordTargetingRemovals{CampaignID: p.CampaignID, Results: results, AppliedCount: applied}, nil
}

// AddKeywordTargeting adds POSITIVE keywords to the keyword targeting of an X campaign's one line
// item (#564 gap 12, broad keywords) or a Reddit campaign's keyword ad group (#891), or keyword
// criteria to an ad group of a Google Ads Search campaign (G28, addGoogleKeywords): the
// counterpart of RemoveKeywordTargeting, with its guards and its persistence rule — nothing is
// persisted, so no campaign write lock, no If-Match, no ETag and no index event. The X and Reddit
// dispatchers serialize adds per line item or ad group; the Google one takes no lock and relies on
// Google refusing a duplicate criterion. Role gating is the
// removal's: campaign_manager, at the gateway (the route nests under /briefs/**).
func (s *BriefService) AddKeywordTargeting(ctx context.Context, p *briefs.AddKeywordTargetingPayload) (*briefs.KeywordTargetingAdditions, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform == model.ProviderGoogleAds {
		return s.addGoogleKeywords(ctx, p, existing, orch)
	}
	if existing.Platform != model.ProviderTwitterAds && existing.Platform != model.ProviderRedditAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "adding keyword targeting applies to Google Ads, X and Reddit campaigns only"}
	}
	if len(p.KeywordEntries) > 0 || p.AdGroupID != nil {
		return nil, &briefs.BadRequestError{Code: "400", Message: "keyword_entries and ad_group_id apply to Google Ads campaigns only; send keywords"}
	}
	// The create-time keyword rules (#574), applied here so the 400 names the problem before
	// anything is contacted; the adapter applies them again. TargetingError text names the
	// entry index, never the caller's keyword.
	keywords, nerr := twitter.NormalizeKeywordAdditions(p.Keywords)
	if nerr != nil {
		var te *twitter.TargetingError
		if errors.As(nerr, &te) {
			return nil, &briefs.BadRequestError{Code: "400", Message: "the keyword additions are not valid: " + te.Error()}
		}
		return nil, &briefs.BadRequestError{Code: "400", Message: keywordAdditionsInvalidMessage}
	}

	outcomes, aerr := orch.AddKeywordTargeting(ctx, p.ProjectID, existing.Platform, existing, keywords)
	if aerr != nil {
		return nil, s.classifyKeywordTargetingError(ctx, "add", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, aerr)
	}
	results := make([]*briefs.KeywordTargetingAdditionResult, 0, len(outcomes))
	applied := 0
	for i, o := range outcomes {
		outcome := o.Outcome
		switch outcome {
		case model.KeywordOutcomeApplied, model.KeywordOutcomeAlreadyPresent, model.KeywordOutcomeFailed, model.KeywordOutcomeUnconfirmed:
		default:
			// An outcome the adapter did not name is not evidence of success.
			outcome = model.KeywordOutcomeUnconfirmed
		}
		// The keyword is the one this request sent at that position, not the adapter's echo.
		r := &briefs.KeywordTargetingAdditionResult{Keyword: keywords[i], Outcome: outcome, ErrorCode: optionalString(o.ErrorCode)}
		if outcome == model.KeywordOutcomeApplied || outcome == model.KeywordOutcomeAlreadyPresent {
			r.CriterionID = optionalString(o.CriterionID)
			applied++
		}
		results = append(results, r)
	}
	return &briefs.KeywordTargetingAdditions{CampaignID: p.CampaignID, Results: results, AppliedCount: applied}, nil
}

// keywordAdditionsInvalidMessage is the 400 for an add batch the adapter refuses as invalid.
const keywordAdditionsInvalidMessage = "the keyword additions are not valid: send 1 to 20 distinct keywords, each 1-80 characters after trimming with no control character"

// googleKeywordAdditionsInvalidMessage is the Google Ads add's 400 (G28). Fixed text: it never
// echoes a keyword.
const googleKeywordAdditionsInvalidMessage = "the keyword additions are not valid: send keyword_entries with 1 to 20 distinct keywords, each 1-80 characters of letters, digits, spaces and & ' . - with match_type Exact, Phrase or Broad, and any cpc_bid from 0.01 to 100000 (one bid per keyword)"

// addGoogleKeywords is AddKeywordTargeting for a Google Ads campaign (G28, #926): keyword_entries
// (text, match type, optional bid) added to one ad group of a live Search campaign. The batch is
// validated here with the adapter's rules (googleads.ValidateKeywordAdditions) so a malformed one
// is 400 before anything is contacted, and the answer is sized from that same list. Persistence
// and role gating are the X/Reddit add's.
func (s *BriefService) addGoogleKeywords(ctx context.Context, p *briefs.AddKeywordTargetingPayload, existing *model.Campaign, orch *Orchestrator) (*briefs.KeywordTargetingAdditions, error) {
	if len(p.Keywords) > 0 {
		return nil, &briefs.BadRequestError{Code: "400", Message: "on Google Ads send keyword_entries (text, match_type, optional cpc_bid), not keywords"}
	}
	adds := make([]model.KeywordAddition, 0, len(p.KeywordEntries))
	in := make([]googleads.Keyword, 0, len(p.KeywordEntries))
	for _, e := range p.KeywordEntries {
		if e == nil {
			return nil, &briefs.BadRequestError{Code: "400", Message: googleKeywordAdditionsInvalidMessage}
		}
		a := model.KeywordAddition{Text: e.Text, MatchType: e.MatchType}
		if e.CpcBid != nil {
			a.CPCBid = *e.CpcBid
		}
		adds = append(adds, a)
		in = append(in, googleads.Keyword{Text: a.Text, MatchType: strings.ToUpper(a.MatchType), CPCBid: a.CPCBid})
	}
	validated, verr := googleads.ValidateKeywordAdditions(in)
	if verr != nil {
		return nil, &briefs.BadRequestError{Code: "400", Message: googleKeywordAdditionsInvalidMessage}
	}
	adGroupID := ""
	if p.AdGroupID != nil {
		adGroupID = *p.AdGroupID
	}

	written, outcomes, aerr := orch.AddGoogleKeywords(ctx, p.ProjectID, existing.Platform, existing, adGroupID, adds, len(validated))
	if aerr != nil {
		return nil, s.classifyKeywordTargetingError(ctx, "add", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, aerr)
	}
	results := make([]*briefs.KeywordTargetingAdditionResult, 0, len(outcomes))
	applied := 0
	for i, o := range outcomes {
		outcome := o.Outcome
		switch outcome {
		case model.KeywordOutcomeApplied, model.KeywordOutcomeAlreadyPresent, model.KeywordOutcomeFailed, model.KeywordOutcomeUnconfirmed:
		default:
			outcome = model.KeywordOutcomeUnconfirmed
		}
		// Text and match type are the ones this request validated at that position.
		mt := googleKeywordMatchTypeLabel(validated[i].MatchType)
		r := &briefs.KeywordTargetingAdditionResult{Keyword: validated[i].Text, MatchType: &mt, Outcome: outcome, ErrorCode: optionalString(o.ErrorCode)}
		if outcome == model.KeywordOutcomeApplied || outcome == model.KeywordOutcomeAlreadyPresent {
			r.CriterionID = optionalString(o.CriterionID)
			applied++
		}
		results = append(results, r)
	}
	return &briefs.KeywordTargetingAdditions{CampaignID: p.CampaignID, AdGroupID: optionalString(written), Results: results, AppliedCount: applied}, nil
}

// googleKeywordMatchTypeLabel is the request's spelling (Exact, Phrase, Broad) of a Google match type.
func googleKeywordMatchTypeLabel(gmt string) string {
	switch gmt {
	case googleads.MatchTypeExact:
		return "Exact"
	case googleads.MatchTypePhrase:
		return "Phrase"
	}
	return "Broad"
}

// keywordTargetingPlatformLabel names the platform in a caller-facing message.
func keywordTargetingPlatformLabel(platform model.Provider) string {
	switch platform {
	case model.ProviderTwitterAds:
		return "x ads"
	case model.ProviderGoogleAds:
		return "google ads"
	}
	return "reddit ads"
}

// classifyKeywordTargetingError maps an orchestrator failure onto this service's error set. The
// arms and their order are classifyKeywordActionError's, plus the targeting-specific
// refusals. verb is "read", "remove" or "add". Adapter text is logged, never returned.
func (s *BriefService) classifyKeywordTargetingError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb + "_keyword_targeting"}
	var unconfirmed interface{ Unconfirmed() bool }
	failed := "the keyword targeting could not be read"
	nothing := "nothing was removed"
	switch verb {
	case "remove":
		failed = "the keywords could not be removed"
	case "add":
		failed = "the keywords could not be added"
		nothing = "nothing was added"
	}
	switch {
	case verb == "add" && errors.Is(aerr, domain.ErrKeywordTargetingInvalid):
		slog.WarnContext(ctx, "keyword targeting addition refused as invalid; nothing was changed",
			append(logFields, "error", safeErrSummary(aerr))...)
		if platform == model.ProviderGoogleAds {
			return &briefs.BadRequestError{Code: "400", Message: googleKeywordAdditionsInvalidMessage}
		}
		return &briefs.BadRequestError{Code: "400", Message: keywordAdditionsInvalidMessage}
	case verb == "add" && platform == model.ProviderGoogleAds && errors.Is(aerr, domain.ErrKeywordAddAdGroupNotOwned):
		return &briefs.BadRequestError{Code: "400", Message: "ad_group_id does not name an ad group this service created for the campaign; nothing was added"}
	case verb == "add" && platform == model.ProviderGoogleAds && errors.Is(aerr, domain.ErrKeywordAddNotSearch):
		return &briefs.ConflictError{Code: "409", Message: "keywords can be added to a Google Ads Search campaign only; nothing was added"}
	case verb == "add" && platform == model.ProviderGoogleAds && errors.Is(aerr, domain.ErrKeywordAddBidNotManualCPC):
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not bid Manual CPC, so a keyword CPC bid would never be used — nothing was added; send the keywords without cpc_bid"}
	case verb == "add" && platform == model.ProviderGoogleAds && errors.Is(aerr, domain.ErrPlatformCampaignAbsent):
		return &briefs.NotFoundError{Code: "404", Message: "the campaign no longer exists in the ad platform; nothing was added"}
	case platform == model.ProviderGoogleAds && errors.Is(aerr, domain.ErrCampaignSeveralAdGroups):
		return &briefs.ConflictError{Code: "409", Message: "this campaign has several ad groups — name one with ad_group_id; nothing was added"}
	case errors.Is(aerr, domain.ErrKeywordTargetingLimit):
		slog.WarnContext(ctx, "keyword targeting addition refused: the platform's targeting cap",
			append(logFields, "error", safeErrSummary(aerr))...)
		if platform == model.ProviderRedditAds {
			return &briefs.ConflictError{Code: "409", Message: "the ad group would hold more than 1000 keywords, counting those it already has — nothing was added; remove keywords first or add fewer"}
		}
		return &briefs.ConflictError{Code: "409", Message: "the line item would hold more than 60 targeting criteria, counting those it already has — nothing was added; remove criteria first or add fewer keywords"}
	case errors.Is(aerr, domain.ErrNoKeywordAdGroup):
		// Checked BEFORE ErrKeywordTargetingUnaddressable, which it is joined with (#891).
		return &briefs.ConflictError{Code: "409", Message: "this campaign has no keyword-targeted ad group, so keywords cannot be added to it; nothing was changed"}
	case verb == "add" && errors.As(aerr, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "keyword targeting addition is UNCONFIRMED (the platform may or may not reflect it)",
			append(logFields, "error", safeErrSummary(aerr))...)
		if platform == model.ProviderGoogleAds {
			return &briefs.ConnServiceUnavailableError{
				Code:    "503",
				Message: "the keyword additions are unconfirmed — they may or may not have been applied on Google Ads; read the campaign's keywords again before retrying",
			}
		}
		return &briefs.ConnServiceUnavailableError{
			Code:    "503",
			Message: "the keyword additions are unconfirmed — they may or may not have been applied on the ad platform; read the keyword targeting again before retrying",
		}
	case errors.Is(aerr, domain.ErrKeywordTargetingUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "keyword targeting changes are not supported or not enabled for this campaign's platform"}
	case errors.Is(aerr, domain.ErrKeywordTargetingInvalid):
		slog.WarnContext(ctx, "keyword targeting removal refused as invalid; nothing was changed",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.BadRequestError{
			Code:    "400",
			Message: "the keyword removals are not valid: send 1 to 20, each naming a keyword the campaign currently targets at most once — `keyword` with the read's revision on Reddit, `criterion_id` and no revision on X",
		}
	case errors.Is(aerr, ErrCampaignNotProvisioned), errors.Is(aerr, domain.ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id, so it has no keyword targeting"}
	case errors.Is(aerr, domain.ErrKeywordTargetingChanged):
		return &briefs.ConflictError{Code: "409", Message: "the ad group's targeting changed since it was read — nothing was removed; read the keyword targeting again and resend with its revision"}
	case errors.Is(aerr, domain.ErrKeywordTargetingWriteInProgress):
		if verb == "add" {
			target := "line item"
			if platform == model.ProviderRedditAds {
				target = "ad group"
			}
			return &briefs.ConflictError{Code: "409", Message: "another change to this " + target + "'s keyword targeting is still in progress — " + nothing + "; read the keyword targeting again and resend"}
		}
		return &briefs.ConflictError{Code: "409", Message: "another change to this ad group's keyword targeting is still in progress — nothing was removed; read the keyword targeting again and resend with its revision"}
	case errors.Is(aerr, domain.ErrKeywordTargetingWouldEmpty):
		return &briefs.ConflictError{Code: "409", Message: "this would remove every keyword, which stops keyword targeting and widens delivery — nothing was removed; keep at least one keyword, or remove the last one in the ad platform"}
	case errors.Is(aerr, domain.ErrCampaignSeveralAdGroups):
		// Checked BEFORE ErrKeywordTargetingUnaddressable, which it is joined with (#804).
		return &briefs.ConflictError{Code: "409", Message: "this campaign has several ad groups and none of them is recorded as its keyword ad group, so its keyword targeting cannot be addressed — nothing was changed; change it in the ad platform"}
	case errors.Is(aerr, domain.ErrKeywordTargetingUnaddressable):
		slog.WarnContext(ctx, "keyword targeting cannot be addressed",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign's keyword targeting cannot be addressed: this service has no recorded ad group or line item for it, the platform no longer holds it or reports it under another campaign, or its targeting could not be read — nothing was changed"}
	case errors.Is(aerr, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "keyword targeting blocked: campaign does not record which ad account it was created under",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its keyword targeting cannot be changed safely — it must be re-dispatched first"}
	case errors.Is(aerr, ErrCampaignAccountMismatch), errors.Is(aerr, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "keyword targeting blocked: campaign belongs to a different ad account than the current connection",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account first"}
	case errors.Is(aerr, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; keyword targeting is failing for every project without its own connection",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrCredentialDecryptionFailed):
		// Attributed to the row that failed (credentialOwnerProject), not to the requester.
		slog.ErrorContext(ctx, "stored credentials failed authenticated decryption; keyword targeting cannot proceed",
			"project_id", credentialOwnerProject(aerr, projectID), "requested_by_project_id", projectID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(aerr, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "no " + keywordTargetingPlatformLabel(platform) + " connection is configured for this project"}
	case errors.Is(aerr, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "connection is not usable for keyword targeting",
			"project_id", projectID, "platform", platform, "reason", unusableConnectionReason(aerr))
		return &briefs.ConflictError{Code: "409", Message: "the stored " + keywordTargetingPlatformLabel(platform) + " connection cannot be used as configured: check that it is active, that its stored credential is complete, and that an ad account is selected"}
	case errors.As(aerr, &unconfirmed) && unconfirmed.Unconfirmed():
		// Above the default: an outcome that MAY have applied must not get the "retry" answer
		// a definite failure gets.
		slog.WarnContext(ctx, "keyword targeting removal is UNCONFIRMED (the platform may or may not reflect it)",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{
			Code:    "503",
			Message: "the keyword removals are unconfirmed — they may or may not have been applied on the ad platform; read the keyword targeting again before retrying",
		}
	default:
		slog.WarnContext(ctx, "keyword targeting failed upstream",
			append(logFields, "error", safeErrSummary(aerr))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
