// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	briefs "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_briefs"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
)

// BidStrategyReader is an OPTIONAL dispatcher capability (G27, #954, Google Ads only): read a
// campaign's bidding strategy and target. Type-asserted, so a dispatcher without it yields
// ErrBidStrategyUnsupported → 400.
type BidStrategyReader interface {
	ReadBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleBidStrategy, error)
}

// BidStrategyWriter is an OPTIONAL dispatcher capability (G27, #954, Google Ads only): switch a
// live campaign's bidding strategy, or change its target, and return the bidding as written.
// An unconfirmed write carries Unconfirmed() true; a refusal carries BidStrategyRefusalReason()
// and wraps domain.ErrBidStrategyRejected (400) or domain.ErrBidStrategyUnwritable (409).
type BidStrategyWriter interface {
	WriteBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.BidStrategyChange) (*model.GoogleBidStrategy, error)
}

// Upstream latency labels (recordUpstream).
const (
	opReadBidStrategy  = "read_bid_strategy"
	opWriteBidStrategy = "write_bid_strategy"
)

// ReadCampaignBidStrategy reads one campaign's bid strategy through its dispatcher. A pure read,
// with the metrics timeout.
func (o *Orchestrator) ReadCampaignBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) (*model.GoogleBidStrategy, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrBidStrategyUnsupported, platform)
	}
	reader, ok := d.(BidStrategyReader)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrBidStrategyUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metricsCallTimeout)
	defer cancel()
	start := time.Now()
	st, rerr := reader.ReadBidStrategy(callCtx, projectID, platform, campaign)
	o.recordUpstream(ctx, platform, opReadBidStrategy, start, rerr)
	if rerr != nil {
		return nil, rerr
	}
	if st == nil {
		return nil, fmt.Errorf("%s bid strategy reader returned a nil result with no error", platform)
	}
	return st, nil
}

// WriteCampaignBidStrategy routes a bid strategy change to its dispatcher, with the toggle
// timeout (a mutation on a live campaign).
func (o *Orchestrator) WriteCampaignBidStrategy(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, change model.BidStrategyChange) (*model.GoogleBidStrategy, error) {
	if campaign == nil || strings.TrimSpace(campaign.PlatformCampaignID) == "" {
		return nil, ErrCampaignNotProvisioned
	}
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", domain.ErrBidStrategyUnsupported, platform)
	}
	writer, ok := d.(BidStrategyWriter)
	if !ok {
		return nil, fmt.Errorf("%w: %s", domain.ErrBidStrategyUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, toggleCallTimeout)
	defer cancel()
	start := time.Now()
	st, werr := writer.WriteBidStrategy(callCtx, projectID, platform, campaign, change)
	o.recordUpstream(ctx, platform, opWriteBidStrategy, start, werr)
	if werr != nil {
		return nil, werr
	}
	if st == nil {
		return nil, fmt.Errorf("%s bid strategy writer returned a nil result with no error", platform)
	}
	return st, nil
}

// bidStrategyReadFailed is the client message for every failure an operator cannot act on
// beyond a retry; the specifics go to the log only.
const bidStrategyReadFailed = "the campaign's bid strategy could not be read"

// bidStrategyWriteFailed is the write's counterpart.
const bidStrategyWriteFailed = "the campaign's bid strategy could not be changed; the campaign was not modified"

// GetGoogleBidStrategy reads a Google Ads campaign's bid strategy and target (G27, #954). A pure
// read: nothing is written to the platform or persisted.
func (s *BriefService) GetGoogleBidStrategy(ctx context.Context, p *briefs.GetGoogleBidStrategyPayload) (*briefs.GoogleBidStrategy, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "bid strategies apply to Google Ads campaigns only"}
	}
	st, rerr := orch.ReadCampaignBidStrategy(ctx, p.ProjectID, existing.Platform, existing)
	if rerr != nil {
		return nil, classifyBidStrategyError(ctx, "read", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, rerr)
	}
	return bidStrategyToAPI(existing, st), nil
}

// UpdateGoogleBidStrategy changes a live Google Ads campaign's bid strategy and/or target (G27,
// #954). Nothing is persisted on the row, so there is no campaign write lock, If-Match, ETag or
// index event; Google's campaigns:mutate is the record. Role gating is the gateway's
// (campaign_manager, under /briefs/**).
func (s *BriefService) UpdateGoogleBidStrategy(ctx context.Context, p *briefs.UpdateGoogleBidStrategyPayload) (*briefs.GoogleBidStrategy, error) {
	_, campaignRepo, _, orch, err := s.ready()
	if err != nil {
		return nil, err
	}
	change := model.BidStrategyChange{Strategy: p.Strategy}
	if p.TargetCpa != nil {
		change.TargetCPA = *p.TargetCpa
	}
	if p.TargetRoas != nil {
		change.TargetROAS = *p.TargetRoas
	}
	// The design bounds both; NaN and Inf are re-checked because they slip past ordered checks.
	for _, v := range []float64{change.TargetCPA, change.TargetROAS} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return nil, &briefs.BadRequestError{Code: "400", Message: "target_cpa and target_roas must be finite, non-negative numbers"}
		}
	}
	existing, gerr := campaignRepo.GetCampaign(ctx, p.ProjectID, p.BriefID, p.CampaignID)
	if gerr != nil {
		return nil, mapBriefErr(gerr)
	}
	if existing.Platform != model.ProviderGoogleAds {
		return nil, &briefs.BadRequestError{Code: "400", Message: "bid strategies apply to Google Ads campaigns only"}
	}
	st, werr := orch.WriteCampaignBidStrategy(ctx, p.ProjectID, existing.Platform, existing, change)
	if werr != nil {
		return nil, classifyBidStrategyError(ctx, "write", p.ProjectID, p.BriefID, p.CampaignID, existing.Platform, werr)
	}
	slog.InfoContext(ctx, "google ads campaign bid strategy changed",
		"project_id", p.ProjectID, "brief_id", p.BriefID, "campaign_id", p.CampaignID,
		"platform_campaign_id", existing.PlatformCampaignID, "strategy", st.Strategy,
		"target_cpa", st.TargetCPA, "target_roas", st.TargetROAS)
	return bidStrategyToAPI(existing, st), nil
}

// bidStrategyToAPI converts the model to the wire shape. allowed_strategies is never null.
func bidStrategyToAPI(c *model.Campaign, st *model.GoogleBidStrategy) *briefs.GoogleBidStrategy {
	out := &briefs.GoogleBidStrategy{
		CampaignID:         c.ID,
		PlatformCampaignID: c.PlatformCampaignID,
		ChannelType:        st.ChannelType,
		GoogleType:         optionalString(st.GoogleType),
		Strategy:           optionalString(st.Strategy),
		Portfolio:          st.Portfolio,
		AllowedStrategies:  append([]string{}, st.AllowedStrategies...),
	}
	if st.TargetCPA != 0 {
		v := st.TargetCPA
		out.TargetCpa = &v
	}
	if st.TargetROAS != 0 {
		v := st.TargetROAS
		out.TargetRoas = &v
	}
	return out
}

// classifyBidStrategyError maps a read or write failure to the declared statuses. The connection
// arms are classifySearchTermsError's.
func classifyBidStrategyError(ctx context.Context, verb, projectID, briefID, campaignID string, platform model.Provider, err error) error {
	logFields := []any{"project_id", projectID, "brief_id", briefID, "campaign_id", campaignID, "platform", platform, "op", verb}
	failed := bidStrategyReadFailed
	if verb == "write" {
		failed = bidStrategyWriteFailed
	}
	var refused interface{ BidStrategyRefusalReason() string }
	var unconfirmed interface{ Unconfirmed() bool }
	reason := func() string {
		if errors.As(err, &refused) {
			return ": " + safeErrSummary(errors.New(refused.BidStrategyRefusalReason()))
		}
		return ""
	}
	switch {
	case errors.Is(err, domain.ErrBidStrategyUnsupported):
		return &briefs.BadRequestError{Code: "400", Message: "bid strategy changes are not supported for this campaign's platform"}
	case errors.Is(err, ErrCampaignNotProvisioned):
		return &briefs.ConflictError{Code: "409", Message: "campaign is not fully provisioned — it has no platform campaign id yet"}
	case errors.Is(err, domain.ErrBidStrategyRejected):
		slog.InfoContext(ctx, "google ads bid strategy change refused", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.BadRequestError{Code: "400", Message: "the requested bid strategy is not accepted" + reason()}
	case errors.Is(err, domain.ErrBidStrategyUnwritable):
		slog.WarnContext(ctx, "google ads bid strategy cannot be changed here", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign's bid strategy cannot be changed here" + reason()}
	case errors.Is(err, domain.ErrPlatformCampaignAbsent):
		slog.WarnContext(ctx, "google ads bid strategy: google holds no campaign with this id", logFields...)
		return &briefs.NotFoundError{Code: "404", Message: "Google holds no campaign with this id — it may have been deleted upstream"}
	case errors.Is(err, domain.ErrCampaignProvenanceUnknown):
		slog.WarnContext(ctx, "google ads bid strategy blocked: campaign does not record which customer it was created under",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this campaign does not record which ad account it was created under, so its bid strategy cannot be used safely — it must be re-dispatched first"}
	case errors.Is(err, ErrCampaignAccountMismatch), errors.Is(err, domain.ErrCampaignAccountMismatch):
		slog.WarnContext(ctx, "google ads bid strategy blocked: campaign belongs to a different customer than the current connection",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConflictError{Code: "409", Message: "the campaign belongs to a different ad account than this project's current connection — reconnect the original account"}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		slog.ErrorContext(ctx, "the LF system connection is not usable; google ads bid strategy calls are failing for every project without its own connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrSystemConnectionMissing):
		slog.ErrorContext(ctx, "the LF system connection is not installed; google ads bid strategy calls are failing while force-system mode is on", logFields...)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrNotFound):
		return &briefs.NotFoundError{Code: "404", Message: "this project has no Google Ads connection; connect it first"}
	case errors.Is(err, domain.ErrCredentialDecryptionFailed):
		slog.ErrorContext(ctx, "google ads bid strategy blocked: stored credentials could not be decrypted",
			"project_id", credentialOwnerProject(err, projectID), "requested_by_project_id", projectID,
			"brief_id", briefID, "campaign_id", campaignID, "platform", platform)
		return &briefs.InternalServerError{Code: "500", Message: failed}
	case errors.Is(err, domain.ErrAccountNotSelected):
		slog.WarnContext(ctx, "google ads bid strategy blocked: no ad account selected on the connection",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection has no ad account selected — save one first"}
	case errors.Is(err, domain.ErrConnectionNotUsable):
		slog.WarnContext(ctx, "google ads bid strategy blocked: the connection is not usable",
			append(logFields, "reason", unusableConnectionReason(err))...)
		return &briefs.ConflictError{Code: "409", Message: "this project's Google Ads connection is not usable — reconnect it first"}
	case verb == "write" && errors.As(err, &unconfirmed) && unconfirmed.Unconfirmed():
		slog.WarnContext(ctx, "google ads bid strategy change is UNCONFIRMED (Google may or may not reflect it)",
			append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: "the bid strategy change is unconfirmed — it may or may not have been applied on Google Ads; read the bid strategy again before retrying"}
	default:
		slog.WarnContext(ctx, "google ads bid strategy call failed upstream", append(logFields, "error", safeErrSummary(err))...)
		return &briefs.ConnServiceUnavailableError{Code: "503", Message: failed}
	}
}
