// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// GoogleAdGroupAdder is an OPTIONAL dispatcher capability (C17 step 3, G31, #1116, Google Ads
// only): add ONE ad group to a live Search campaign. Every refusal is decided before the first
// create; the create is sent once. A nil error carries the created group. An outcome that is not
// definite is an error implementing Unconfirmed() bool, returned BESIDE a result carrying the
// confirmed part (AdGroupID empty when the group itself is unconfirmed; Group set when it is not).
type GoogleAdGroupAdder interface {
	AddGoogleSearchAdGroup(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, add model.GoogleSearchAdGroupAdd) (*model.GoogleAdGroupAddResult, error)
}

// opAddGoogleAdGroup is the upstream latency label (recordUpstream).
const opAddGoogleAdGroup = "add_google_ad_group"

// addGoogleAdGroupCallTimeout bounds the add's reads and its three creates.
const addGoogleAdGroupCallTimeout = 90 * time.Second

// SupportsGoogleAdGroupAdd reports whether platform's dispatcher implements GoogleAdGroupAdder.
func (o *Orchestrator) SupportsGoogleAdGroupAdd(platform model.Provider) bool {
	d, ok := o.dispatchers[platform]
	if !ok {
		return false
	}
	_, ok = d.(GoogleAdGroupAdder)
	return ok
}

// AddGoogleSearchAdGroup adds one ad group through the dispatcher's GoogleAdGroupAdder. A result
// returned beside an error is passed through: it is what the caller records.
func (o *Orchestrator) AddGoogleSearchAdGroup(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, add model.GoogleSearchAdGroupAdd) (*model.GoogleAdGroupAddResult, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	adder, ok := d.(GoogleAdGroupAdder)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrGoogleAdStatusUnsupported, platform)
	}
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	callCtx, cancel := context.WithTimeout(ctx, addGoogleAdGroupCallTimeout)
	defer cancel()
	start := time.Now()
	res, aerr := adder.AddGoogleSearchAdGroup(callCtx, projectID, platform, campaign, add)
	o.recordUpstream(ctx, platform, opAddGoogleAdGroup, start, aerr)
	if aerr == nil && res == nil {
		return nil, fmt.Errorf("%s ad group adder returned a nil result with no error", platform)
	}
	return res, aerr
}

// googleAdGroupAddEnabled reports whether this deployment opted in to the add (#1116). Read per
// call; only the exact value "true" enables it.
func googleAdGroupAddEnabled() bool {
	return os.Getenv(constants.EnvGoogleAdsAdGroupAddEnabled) == "true"
}

// googleAddedAdGroupRecord records an added group on the row: in its adGroups list, so the
// campaign's pause and resume, the keyword add and the ad group lever see it, and on the
// deliberate-pause record, so a campaign resume leaves it PAUSED until its own resume.
func googleAddedAdGroupRecord(adGroupID string, group json.RawMessage) metaPauseRecord {
	return metaPauseRecord{
		apply: func(r json.RawMessage) (json.RawMessage, error) {
			return model.WithGoogleAddedAdGroup(r, adGroupID, group)
		},
		holds: func(r json.RawMessage) bool {
			return model.GoogleResultRecordsAdGroup(r, adGroupID) && model.GoogleAdGroupHeldPaused(r, adGroupID)
		},
		actor: "add google ad group",
	}
}

// googleAdGroupAddFromPayload maps the request onto the dispatcher's input.
func googleAdGroupAddFromPayload(p *briefs.AddGoogleAdGroupPayload) model.GoogleSearchAdGroupAdd {
	add := model.GoogleSearchAdGroupAdd{Name: p.Name}
	if p.CpcBid != nil {
		add.CPCBid = *p.CpcBid
	}
	for _, k := range p.Keywords {
		if k != nil {
			add.Keywords = append(add.Keywords, model.KeywordAddition{Text: k.Text, MatchType: k.MatchType})
		}
	}
	for _, a := range p.Ads {
		if a == nil {
			continue
		}
		ad := model.GoogleSearchAdSpec{Headlines: a.Headlines, Descriptions: a.Descriptions}
		if a.Path1 != nil {
			ad.Path1 = *a.Path1
		}
		if a.Path2 != nil {
			ad.Path2 = *a.Path2
		}
		add.Ads = append(add.Ads, ad)
	}
	return add
}

// AddGoogleAdGroup adds ONE ad group to a live Google Ads Search campaign (#1116). The campaign's
// claim is held through the dispatcher's reads and creates and the row update. A created group is
// recorded on the row (googleAddedAdGroupRecord) whatever else happened, so a campaign pause
// reaches it; an outcome that is not definite holds the claim for the cooldown.
func (s *BriefService) AddGoogleAdGroup(ctx context.Context, p *briefs.AddGoogleAdGroupPayload) (*briefs.GoogleAdGroupAdded, error) {
	projectID, briefID, campaignID := p.ProjectID, p.BriefID, p.CampaignID
	if !googleAdGroupAddEnabled() {
		return nil, &briefs.BadRequestError{Code: "400", Message: fmt.Sprintf("adding ad groups to Google Ads campaigns is disabled on this deployment (%s is not \"true\"); add it in Google Ads, or ask an operator to enable it", constants.EnvGoogleAdsAdGroupAddEnabled)}
	}
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	version, err := parseBriefIfMatch(p.IfMatch)
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, projectID, briefID, campaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Version != version {
		return nil, &briefs.PreconditionFailedError{Code: "412", Message: "the supplied ETag does not match the current version"}
	}
	if existing.Platform != model.ProviderGoogleAds || !orch.SupportsGoogleAdGroupAdd(existing.Platform) {
		return nil, &briefs.BadRequestError{Code: "400", Message: "ad groups are added here to Google Ads campaigns only"}
	}
	if !model.CampaignStatusToggleable(existing.Status) {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not in a toggleable state (it is still provisioning or needs reconciliation); resolve its status before adding an ad group"}
	}
	if strings.TrimSpace(existing.PlatformCampaignID) == "" {
		return nil, &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	}

	_, lockToken, cerr := campaignRepo.ClaimCampaignVersion(ctx, projectID, briefID, campaignID, version)
	if cerr != nil {
		return nil, mapBriefErr(cerr)
	}
	releaseNow := true
	defer func() {
		if releaseNow {
			_ = campaignRepo.ReleaseCampaignLock(ctx, lockToken)
		}
	}()
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID}

	res, aerr := orch.AddGoogleSearchAdGroup(ctx, projectID, existing.Platform, existing, googleAdGroupAddFromPayload(p))
	var unconfirmed interface{ Unconfirmed() bool }
	isUnconfirmed := aerr != nil && errors.As(aerr, &unconfirmed) && unconfirmed.Unconfirmed()
	if aerr != nil && !isUnconfirmed {
		return nil, s.classifyGoogleAdGroupAddError(ctx, projectID, briefID, campaignID, existing.Platform, aerr)
	}

	// From here an ad group may exist on Google. A confirmed one is recorded, whatever else is true.
	var (
		row, recErr = existing, error(nil)
		groupID     string
	)
	if res != nil && res.AdGroupID != "" && len(res.Group) > 0 {
		groupID = res.AdGroupID
		logFields = append(logFields, "ad_group_id", groupID)
		pctx, cancel := persistCtxFor(ctx)
		updated, perr := s.writeMetaAdSetRecord(pctx, campaignRepo, existing, googleAddedAdGroupRecord(groupID, res.Group), version, &lockToken)
		cancel()
		if perr != nil {
			recErr = perr
			slog.ErrorContext(ctx, "google ad group was created but recording it on the campaign row failed; it stays PAUSED and outside the campaign's pause and resume",
				append(logFields, "error", perr)...)
		} else {
			row = updated
		}
	}
	if isUnconfirmed {
		slog.WarnContext(ctx, "google ad group add is incomplete or UNCONFIRMED", append(logFields, "recorded", groupID != "" && recErr == nil, "error", safeErrSummary(aerr))...)
		releaseNow = false
		campaignRepo.ReleaseCampaignLockAfterCooldown(lockToken, unconfirmedLockCooldown)
		if groupID == "" {
			return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: "the ad group add is UNCONFIRMED: Google Ads may or may not have created the ad group (it would be PAUSED). Check the campaign in Google Ads before retrying — a retry with the same name is refused if it exists"}
		}
		msg := fmt.Sprintf("the ad group %s was created on Google Ads (PAUSED), but not every ad and keyword was confirmed; check it in Google Ads and complete or remove it there before resuming it", groupID)
		if recErr != nil {
			msg += ". It may not have been recorded on the campaign either, in which case the campaign's pause and resume do not reach it"
		}
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: msg}
	}
	if recErr != nil {
		what := "recording it on the campaign failed"
		if errors.Is(recErr, errMetaAdSetRecordUnknown) {
			what = "whether it was recorded on the campaign could not be confirmed"
		}
		return nil, &briefs.ConnServiceUnavailableError{Code: "503", Message: fmt.Sprintf("the ad group %s was created on Google Ads (PAUSED, so it serves nothing), but %s; while it is not recorded, the campaign's pause and resume do not reach it — re-read list-google-ads, and manage it in Google Ads if it is not shown", groupID, what)}
	}
	adIDs := res.AdIDs
	if adIDs == nil {
		adIDs = []string{}
	}
	steps := res.Steps
	if steps == nil {
		steps = []string{}
	}
	slog.InfoContext(ctx, "google ad group added PAUSED and recorded on the campaign", logFields...)
	return &briefs.GoogleAdGroupAdded{
		CampaignID:         campaignID,
		AdGroupID:          res.AdGroupID,
		Name:               res.Name,
		Status:             "PAUSED",
		AdIds:              adIDs,
		KeywordCount:       len(res.KeywordCriteriaIDs),
		FinalURL:           res.FinalURL,
		Steps:              steps,
		DeliberatelyPaused: model.GoogleAdGroupHeldPaused(row.Result, res.AdGroupID),
		Etag:               optStr(briefETag(row.Version)),
	}, nil
}

// classifyGoogleAdGroupAddError maps a definite add failure (nothing was created) onto this
// service's error set: the add's own refusals with their reasons, everything else as
// classifyGoogleAdError maps it.
func (s *BriefService) classifyGoogleAdGroupAddError(ctx context.Context, projectID, briefID, campaignID string, platform model.Provider, aerr error) error {
	var refused interface{ AdGroupAddRefusalReason() string }
	reason := ""
	if errors.As(aerr, &refused) {
		reason = ": " + refused.AdGroupAddRefusalReason()
	}
	switch {
	case errors.Is(aerr, domain.ErrGoogleAdStatusUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "ad groups are added here to Google Ads campaigns only"}
	case errors.Is(aerr, domain.ErrGoogleAdGroupAddRejected):
		return &briefs.BadRequestError{Code: "400", Message: "the ad group was refused" + reason + " — nothing was created"}
	case errors.Is(aerr, domain.ErrGoogleAdGroupAddUnwritable):
		slog.InfoContext(ctx, "google ad group add refused", "project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "error", safeErrSummary(aerr))
		return &briefs.ConflictError{Code: "409", Message: "an ad group cannot be added to this campaign" + reason + " — nothing was created"}
	default:
		return s.classifyGoogleAdError(ctx, "add_ad_group", projectID, briefID, campaignID, platform, aerr)
	}
}
