// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	conn "github.com/linuxfoundation/lfx-v2-campaign-service/gen/lfx_v2_campaign_service_connections"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// MetaCustomAudienceCreator is an OPTIONAL dispatcher capability: make a custom audience in the ad account
// a Meta create for the project uses (#1207). A successful call MUST return a non-nil result. called
// reports whether Meta was contacted: false for every local refusal.
type MetaCustomAudienceCreator interface {
	CreateMetaCustomAudience(ctx context.Context, projectID string, platform model.Provider, spec meta.CustomAudienceSpec) (res *model.MetaCustomAudienceCreated, called bool, err error)
}

const opCreateMetaCustomAudience = "create_meta_custom_audience"

// metaCustomAudienceCreateCallTimeout bounds the create: one read (at most 10 s of it) and one POST.
const metaCustomAudienceCreateCallTimeout = 30 * time.Second

// CreateMetaCustomAudience makes one audience through the platform's dispatcher. The POST is never retried;
// nothing is persisted in this service.
func (o *Orchestrator) CreateMetaCustomAudience(ctx context.Context, projectID string, platform model.Provider, spec meta.CustomAudienceSpec) (*model.MetaCustomAudienceCreated, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(MetaCustomAudienceCreator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaCustomAudienceCreateCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.CreateMetaCustomAudience(callCtx, projectID, platform, spec)
	if called {
		// A refusal after the read (another account's audience, say) is an answer, not a Meta failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opCreateMetaCustomAudience, start, upstreamErr)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s custom audience creator returned a nil result with no error", platform)
	}
	return res, nil
}

var metaAdsCustomAudienceCreate = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsCustomAudienceLookup.notUsableRemedy + "; an audience of the Page or of a lead form also needs a numeric page_id",
	operation:       "custom audience create",
}

// MetaAudienceCreateEnabled reports whether this deployment opted in to the custom audience create
// (constants.EnvMetaAudienceCreateEnabled is exactly "true"). Read per call.
func MetaAudienceCreateEnabled() bool {
	return os.Getenv(constants.EnvMetaAudienceCreateEnabled) == "true"
}

// MetaAudienceCreateDisabledError is the route's answer while the create is off: its typed 400, the same
// one the HTTP gate writes before the body is decoded.
func MetaAudienceCreateDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "the meta custom audience create is disabled on this deployment (" +
		constants.EnvMetaAudienceCreateEnabled + " is not \"true\"); ask an operator to enable it"}
}

// CreateMetaAdsCustomAudience makes a custom audience in the ad account a Meta create for this project uses
// (#1207), so its id can go into metaConfig.targeting.customAudiences.
//
// Every step comes before anything is resolved or sent, in this order: the reserved LF scope, the
// deployment gate (400), the global_marketing_ops check (403, or 503 when it cannot be made), then the
// audience itself (400). The gateway admits only global_marketing_ops too; the check is repeated here
// because the LF ad account is shared by every project without its own connection, and the caller can name a
// pixel or an audience of any of them.
func (s *ConnectionService) CreateMetaAdsCustomAudience(ctx context.Context, p *conn.CreateMetaAdsCustomAudiencePayload) (*conn.MetaAdsCustomAudienceCreated, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !MetaAudienceCreateEnabled() {
		return nil, MetaAudienceCreateDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a meta custom audience create", "custom audience",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role a meta custom audience create requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "a meta custom audience is created in the shared ad account and requires the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	spec, err := metaCustomAudienceSpec(p)
	if err == nil {
		_, err = meta.NormalizeCustomAudienceSpec(spec)
	}
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: metaAudienceInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsCustomAudienceCreate.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateMetaCustomAudience(ctx, p.ProjectID, model.ProviderMetaAds, spec)
	if rerr != nil {
		return nil, s.classifyMetaAudienceCreateError(ctx, p.ProjectID, rerr)
	}
	slog.InfoContext(ctx, "created a meta custom audience", "project_id", p.ProjectID, "account_id", res.AccountID, "audience_id", res.ID, "kind", spec.Kind)
	return &conn.MetaAdsCustomAudienceCreated{AccountID: res.AccountID, ID: res.ID, Name: res.Name}, nil
}

// metaCustomAudienceSpec copies the payload. An optional text sent blank or a number sent as 0 is refused
// here, where it still differs from an omitted one.
func metaCustomAudienceSpec(p *conn.CreateMetaAdsCustomAudiencePayload) (meta.CustomAudienceSpec, error) {
	var bad error
	refuse := func(field, rule string) {
		if bad == nil {
			bad = fmt.Errorf("%w: %s %s; omit it instead", meta.ErrAudienceInvalid, field, rule)
		}
	}
	text := func(field string, v *string) string {
		if v != nil && strings.TrimSpace(*v) == "" {
			refuse(field, "must not be blank")
		}
		return deref(v)
	}
	number := func(field string, v *int) int {
		if v == nil {
			return 0
		}
		if *v == 0 {
			refuse(field, "must not be 0")
		}
		return *v
	}
	spec := meta.CustomAudienceSpec{
		Name: p.Name, Kind: p.Kind, Description: text("description", p.Description),
		RetentionDays: number("retention_days", p.RetentionDays),
		PixelID:       text("pixel_id", p.PixelID), URLContains: p.URLContains,
		Event: text("event", p.Event), InstagramUserID: text("instagram_user_id", p.InstagramUserID), LeadFormID: text("lead_form_id", p.LeadFormID),
		OriginAudienceID: text("origin_audience_id", p.OriginAudienceID), Countries: p.Countries,
		RatioPercent: number("ratio_percent", p.RatioPercent), StartingRatioPercent: number("starting_ratio_percent", p.StartingRatioPercent),
	}
	return spec, bad
}

// metaAudienceInvalidMessage is the 400 for an audience the rules refuse. The platform's text never holds a
// caller value, so it is passed on without its prefix.
func metaAudienceInvalidMessage(err error) string {
	return "the custom audience is not valid: " + strings.TrimPrefix(err.Error(), meta.ErrAudienceInvalid.Error()+": ")
}

// metaAudienceMayExist is the 503 for a create whose outcome is unknown.
const metaAudienceMayExist = "the meta custom audience create could not be confirmed and the audience may have been created; " +
	"check list-meta-custom-audiences before trying again"

// classifyMetaAudienceCreateError maps a create failure as classifyMetaLeadFormCreateError does, and in its
// order: an invalid audience or a refusal after the read (400), a create that stopped before the POST (400
// when Meta refused the read, else 503), an unconfirmed outcome (503, the audience may exist), a definite
// refusal by Meta (400 with only its status and codes), then the connection-state arms.
func (s *ConnectionService) classifyMetaAudienceCreateError(ctx context.Context, projectID string, err error) error {
	if errors.Is(err, meta.ErrAudienceInvalid) {
		return &conn.BadRequestError{Code: "400", Message: metaAudienceInvalidMessage(err)}
	}
	if msg, ok := domain.AsPreflightRefusal(err); ok {
		slog.WarnContext(ctx, "refused a meta custom audience create after a read", "project_id", projectID, "reason", msg)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	var notCreated *meta.CustomAudienceNotCreatedError
	if errors.As(err, &notCreated) {
		slog.WarnContext(ctx, "a meta custom audience create stopped before the audience was sent", "project_id", projectID, "error", notCreated)
		if notCreated.Definite {
			return &conn.BadRequestError{Code: "400", Message: notCreated.Error() + "; check the id and the connection's access to it"}
		}
		return &conn.ConnServiceUnavailableError{Code: "503", Message: notCreated.Error() + "; retry"}
	}
	if meta.IsOutcomeUnconfirmed(err) {
		slog.WarnContext(ctx, "a meta custom audience create could not be confirmed; the audience may exist", "project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: metaAudienceMayExist}
	}
	var refused *meta.APIError
	if errors.As(err, &refused) {
		slog.WarnContext(ctx, "meta refused a custom audience create", "project_id", projectID, "refusal", refused.RefusalCodes())
		return &conn.BadRequestError{Code: "400", Message: "meta refused the custom audience (" + refused.RefusalCodes() + "); no audience was created"}
	}
	return s.classifyTargetingLookupError(ctx, projectID, metaAdsCustomAudienceCreate, err)
}
