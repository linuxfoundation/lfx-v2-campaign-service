// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/reddit"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// RedditRetargetingAudienceCreator is an OPTIONAL dispatcher capability: create a retargeting
// custom audience on the Reddit ad account a create for the project uses (#947). Type-asserted
// like RedditCustomAudienceReader; a dispatcher without it yields ErrTargetingLookupUnsupported
// (400) and Reddit is never contacted.
//
// A successful call MUST return a non-nil result. called reports whether the platform was
// actually contacted: false for the deployment gate and every local refusal before the request,
// so only real upstream calls are recorded.
type RedditRetargetingAudienceCreator interface {
	CreateRedditRetargetingAudience(ctx context.Context, projectID string, platform model.Provider, in model.RedditRetargetingAudienceRequest) (res *model.RedditRetargetingAudience, called bool, err error)
}

const opCreateRedditRetargetingAudience = "create_custom_audience"

// redditAdsAudienceCreate reuses classifyDiscoveryError's connection-state arms under its own
// operation noun, like redditAdsCustomAudienceLookup.
var redditAdsAudienceCreate = accountDiscovery{
	provider:        model.ProviderRedditAds,
	displayName:     "reddit ads",
	notUsableRemedy: redditAdsCustomAudienceLookup.notUsableRemedy,
	operation:       "audience create",
}

// CreateRedditRetargetingAudience creates one retargeting audience through the platform's
// dispatcher. The call is a single, never-retried POST; nothing is persisted in this service.
//
// Like ReadRedditCustomAudiences it is NOT refused on a shared-tenancy platform: the audience is
// made on the shared LF Reddit ad account, so the gateway admits only global_marketing_ops of the
// project to this route (the marketing-ops-write-api rule).
func (o *Orchestrator) CreateRedditRetargetingAudience(ctx context.Context, projectID string, platform model.Provider, in model.RedditRetargetingAudienceRequest) (*model.RedditRetargetingAudience, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(RedditRetargetingAudienceCreator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, accountsCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.CreateRedditRetargetingAudience(callCtx, projectID, platform, in)
	if called {
		o.recordUpstream(ctx, platform, opCreateRedditRetargetingAudience, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s retargeting audience creator returned a nil result with no error", platform)
	}
	return res, nil
}

// RedditAudienceCreateEnabled reports whether this deployment opted in to the retargeting audience
// create (constants.EnvRedditAudienceCreateEnabled is exactly "true"). Read per call, so the flag
// flips without a rebuild.
func RedditAudienceCreateEnabled() bool {
	return os.Getenv(constants.EnvRedditAudienceCreateEnabled) == "true"
}

// RedditAudienceCreateDisabledError is the route's answer while the create is off: its typed 400
// "not supported", the same one the HTTP gate writes before the body is decoded.
func RedditAudienceCreateDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: redditAdsAudienceCreate.label() + " is not supported for this platform"}
}

// CreateRedditAdsRetargetingAudience creates a website-visitor (PIXEL_RETARGETING) or
// campaign-engager (ENGAGEMENT_RETARGETING) audience on the Reddit ad account a create for this
// project uses (#947), so its id can go into redditConfig.customAudienceIds.
//
// The deployment gate answers first, then the input is checked (reddit.NormalizeRetargetingAudience,
// the rules the dispatcher and client apply again), both before any backend or credential is
// resolved, so a refused request contacts nothing. The reserved LF scope stays unaddressable.
func (s *ConnectionService) CreateRedditAdsRetargetingAudience(ctx context.Context, p *conn.CreateRedditAdsRetargetingAudiencePayload) (*conn.RedditAdsRetargetingAudience, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	// Gate first: with the flag off the answer is "not supported" whatever the body holds, as the
	// README and chart values describe. The HTTP route answers it before decoding the body too
	// (cmd/campaign-service gateRedditAudienceCreate); this copy covers every other caller.
	if !RedditAudienceCreateEnabled() {
		return nil, RedditAudienceCreateDisabledError()
	}
	in := model.RedditRetargetingAudienceRequest{
		Name: p.Name, Type: p.Type, LookbackWindowDays: p.LookbackWindowDays,
		ConversionEvents: p.ConversionEvents, TrackingTypes: p.TrackingTypes, CampaignIDs: p.CampaignIds,
	}
	if _, err := reddit.NormalizeRetargetingAudience(reddit.RetargetingAudience{
		Name: in.Name, Type: in.Type, LookbackWindowDays: in.LookbackWindowDays,
		ConversionEvents: in.ConversionEvents, TrackingTypes: in.TrackingTypes, CampaignIDs: in.CampaignIDs,
	}); err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: retargetingAudienceInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(redditAdsAudienceCreate.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateRedditRetargetingAudience(ctx, p.ProjectID, model.ProviderRedditAds, in)
	if rerr != nil {
		return nil, s.classifyRetargetingAudienceError(ctx, p.ProjectID, rerr)
	}
	out := &conn.RedditAdsRetargetingAudience{AccountID: res.AccountID, ID: res.ID, Name: res.Name, Type: res.Type}
	if res.Status != "" {
		st := res.Status
		out.Status = &st
	}
	slog.InfoContext(ctx, "created a reddit retargeting audience",
		"project_id", p.ProjectID, "account_id", res.AccountID, "audience_id", res.ID, "type", res.Type)
	return out, nil
}

// retargetingAudienceInvalidMessage is the 400 for input the rules refuse. The platform's text
// names the field, the 1-based position and the rule, never a caller value, so it is passed on
// without its sentinel prefix.
func retargetingAudienceInvalidMessage(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, reddit.ErrRetargetingAudienceInvalid.Error()+": "); i >= 0 {
		msg = msg[i+len(reddit.ErrRetargetingAudienceInvalid.Error())+2:]
	}
	return "the retargeting audience is not valid: " + msg
}

// retargetingAudienceMayExist is the 503 for a create whose outcome is unknown. The audience may
// exist, and a blind retry could make a second one.
const retargetingAudienceMayExist = "the reddit audience create could not be confirmed and the audience may have been created; " +
	"check list-reddit-ads-custom-audiences before trying again"

// classifyRetargetingAudienceError maps a create failure. Order matters:
//
//   - local refusals that sent nothing: the gate (400 not supported), invalid input, a defect of
//     the LF system connection (the connection-state arms, before the pixel arm, so a pixel missing
//     from the system row is never blamed on the project), a connection without a usable pixel;
//   - an UNCONFIRMED outcome (a transport error, a 5xx, a 429, a 2xx this service cannot believe):
//     503 saying the audience may exist, before any arm that would call it a clean failure;
//   - a definite refusal by Reddit (any other 4xx but 401 and 403): 400 with Reddit's status and,
//     when Reddit gave one, the identifier-shaped reason (domain.UpstreamReason), never Reddit's
//     body;
//   - anything else, a 401 or 403 included: the connection-state arms of classifyDiscoveryError,
//     as for every other Reddit lookup. A 401/403 is the credential's or its scope's, not the
//     caller's input, so it is not answered as a refusal of the audience.
func (s *ConnectionService) classifyRetargetingAudienceError(ctx context.Context, projectID string, err error) error {
	switch {
	case errors.Is(err, ErrTargetingLookupUnsupported):
		return RedditAudienceCreateDisabledError()
	case errors.Is(err, reddit.ErrRetargetingAudienceInvalid):
		return &conn.BadRequestError{Code: "400", Message: retargetingAudienceInvalidMessage(err)}
	case errors.Is(err, domain.ErrSystemConnectionNotUsable):
		// ABOVE the pixel arm: a pixel missing from the LF system row is the operator's to fix,
		// and the pixel 400 would send the caller to a project connection this create never used.
		return s.classifyTargetingLookupError(ctx, projectID, redditAdsAudienceCreate, err)
	case errors.Is(err, reddit.ErrConnectionPixelMissing):
		return &conn.BadRequestError{Code: "400", Message: "the project's reddit ads connection has no usable conversion_pixel_id; " +
			"set one on the connection to create a PIXEL_RETARGETING audience"}
	case errors.Is(err, reddit.ErrRetargetingAudienceUnconfirmed), reddit.IsOutcomeUnconfirmed(err):
		slog.WarnContext(ctx, "a reddit audience create could not be confirmed; the audience may exist",
			"project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: retargetingAudienceMayExist}
	}
	if status, ok := domain.UpstreamStatus(err); ok && status >= 400 && status < 500 &&
		status != http.StatusTooManyRequests && status != http.StatusUnauthorized && status != http.StatusForbidden {
		msg := "reddit refused the audience (HTTP " + strconv.Itoa(status) + ")"
		if reason, ok := domain.UpstreamReason(err); ok {
			msg += ": " + reason
		}
		slog.WarnContext(ctx, "reddit refused a retargeting audience create", "project_id", projectID, "status", status)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	return s.classifyTargetingLookupError(ctx, projectID, redditAdsAudienceCreate, err)
}
