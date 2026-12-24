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

// MetaLeadFormCreator is an OPTIONAL dispatcher capability: build an Instant Form on the Page a Meta
// create for the project uses (#1149). Type-asserted like MetaLeadFormReader.
//
// A successful call MUST return a non-nil result. called reports whether Meta was actually contacted:
// false for every local refusal.
type MetaLeadFormCreator interface {
	CreateMetaLeadForm(ctx context.Context, projectID string, platform model.Provider, spec meta.LeadFormSpec) (res *model.MetaLeadFormCreated, called bool, err error)
}

const opCreateMetaLeadForm = "create_meta_lead_form"

// metaLeadFormCreateCallTimeout bounds the create: the Page read (at most 10 s of it) and one POST.
const metaLeadFormCreateCallTimeout = 30 * time.Second

// CreateMetaLeadForm builds one form through the platform's dispatcher. The POST is never retried;
// nothing is persisted in this service.
func (o *Orchestrator) CreateMetaLeadForm(ctx context.Context, projectID string, platform model.Provider, spec meta.LeadFormSpec) (*model.MetaLeadFormCreated, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(MetaLeadFormCreator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, metaLeadFormCreateCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.CreateMetaLeadForm(callCtx, projectID, platform, spec)
	if called {
		// A refusal after the Page read (lead ads terms not accepted, say) is an answer, not a Meta failure.
		upstreamErr := err
		if _, refused := domain.AsPreflightRefusal(err); refused {
			upstreamErr = nil
		}
		o.recordUpstream(ctx, platform, opCreateMetaLeadForm, start, upstreamErr)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s lead form creator returned a nil result with no error", platform)
	}
	return res, nil
}

var metaAdsLeadFormCreate = accountDiscovery{
	provider:        model.ProviderMetaAds,
	displayName:     "meta ads",
	notUsableRemedy: metaAdsLeadFormLookup.notUsableRemedy,
	operation:       "lead form create",
}

// MetaLeadFormCreateEnabled reports whether this deployment opted in to the Instant Form create
// (constants.EnvMetaLeadFormCreateEnabled is exactly "true"). Read per call.
func MetaLeadFormCreateEnabled() bool {
	return os.Getenv(constants.EnvMetaLeadFormCreateEnabled) == "true"
}

// MetaLeadFormCreateDisabledError is the route's answer while the create is off: its typed 400, the
// same one the HTTP gate writes before the body is decoded.
func MetaLeadFormCreateDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "the meta lead form create is disabled on this deployment (" +
		constants.EnvMetaLeadFormCreateEnabled + " is not \"true\"); ask an operator to enable it"}
}

// CreateMetaAdsLeadForm builds an Instant Form on the Page a Meta create for this project uses
// (#1149), so its id can go into metaConfig.leadFormId.
//
// ORDER, every step before anything is resolved or sent: the reserved LF scope, the deployment gate
// (400), the global_marketing_ops check (403, or 503 when it cannot be made), then the form itself
// (meta.NormalizeLeadFormSpec, 400). The gateway admits only global_marketing_ops to the route as
// well (marketing-ops-write-api); the check is repeated here because the form goes live on a Page
// every project without its own connection shares, and it can never be deleted.
func (s *ConnectionService) CreateMetaAdsLeadForm(ctx context.Context, p *conn.CreateMetaAdsLeadFormPayload) (*conn.MetaAdsLeadFormCreated, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !MetaLeadFormCreateEnabled() {
		return nil, MetaLeadFormCreateDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a meta lead form create", "lead form",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role a meta lead form create requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "a meta lead form is created on the shared Facebook Page and requires the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	spec, err := metaLeadFormSpec(p)
	if err == nil {
		_, err = meta.NormalizeLeadFormSpec(spec)
	}
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: metaLeadFormInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(metaAdsLeadFormCreate.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateMetaLeadForm(ctx, p.ProjectID, model.ProviderMetaAds, spec)
	if rerr != nil {
		return nil, s.classifyMetaLeadFormCreateError(ctx, p.ProjectID, rerr)
	}
	slog.InfoContext(ctx, "created a meta instant form", "project_id", p.ProjectID, "page_id", res.PageID, "form_id", res.ID)
	return &conn.MetaAdsLeadFormCreated{PageID: res.PageID, ID: res.ID, Name: res.Name}, nil
}

// metaLeadFormSpec copies the payload into the platform's form. A null list element (which the
// generated decoder leaves nil) and an optional text sent as "" are refused here, where they still
// differ from an omitted one: a form can never be edited, so nothing the caller sent is dropped.
func metaLeadFormSpec(p *conn.CreateMetaAdsLeadFormPayload) (meta.LeadFormSpec, error) {
	var blank error
	text := func(field string, v *string) string {
		if v != nil && strings.TrimSpace(*v) == "" && blank == nil {
			blank = fmt.Errorf("%w: %s must not be blank; omit it instead", meta.ErrLeadFormInvalid, field)
		}
		return deref(v)
	}
	f := meta.LeadFormSpec{
		Name: p.Name, Locale: text("locale", p.Locale), PrivacyPolicyURL: p.PrivacyPolicyURL, PrivacyPolicyText: text("privacy_policy_link_text", p.PrivacyPolicyLinkText),
		FollowUpURL: text("follow_up_url", p.FollowUpURL), OptimizedForQuality: p.OptimizedForQuality,
	}
	for i, q := range p.Questions {
		if q == nil {
			return f, fmt.Errorf("%w: questions[%d] is null", meta.ErrLeadFormInvalid, i)
		}
		f.Questions = append(f.Questions, meta.LeadFormQuestion{
			PredefinedField: text(fmt.Sprintf("questions[%d].predefined_field", i), q.PredefinedField),
			Type:            text(fmt.Sprintf("questions[%d].type", i), q.Type),
			Label:           text(fmt.Sprintf("questions[%d].label", i), q.Label), Options: q.Options,
		})
	}
	if in := p.Intro; in != nil {
		f.Intro = &meta.LeadFormIntro{Title: in.Title, Style: text("intro.style", in.Style), Content: in.Content, ButtonText: text("intro.button_text", in.ButtonText)}
	}
	if d := p.Disclaimer; d != nil {
		f.Disclaimer = &meta.LeadFormDisclaimer{Title: d.Title, Body: d.Body}
		for i, c := range d.Consents {
			if c == nil {
				return f, fmt.Errorf("%w: disclaimer.consents[%d] is null", meta.ErrLeadFormInvalid, i)
			}
			f.Disclaimer.Consents = append(f.Disclaimer.Consents, meta.LeadFormConsent{Text: c.Text, Required: c.Required})
		}
	}
	if t := p.ThankYou; t != nil {
		f.ThankYou = &meta.LeadFormThankYou{Title: t.Title, Message: text("thank_you.message", t.Message), ButtonType: t.ButtonType,
			ButtonText: text("thank_you.button_text", t.ButtonText), WebsiteURL: text("thank_you.website_url", t.WebsiteURL)}
	}
	return f, blank
}

// metaLeadFormInvalidMessage is the 400 for a form the rules refuse. The platform's text names the
// field, its position and the rule, never a caller value, so it is passed on without its prefix.
func metaLeadFormInvalidMessage(err error) string {
	return "the lead form is not valid: " + strings.TrimPrefix(err.Error(), meta.ErrLeadFormInvalid.Error()+": ")
}

// metaLeadFormMayExist is the 503 for a create whose outcome is unknown: the form may exist, and a
// blind retry could make a second one that can never be deleted.
const metaLeadFormMayExist = "the meta lead form create could not be confirmed and the form may have been created; " +
	"check list-meta-lead-forms before trying again"

// classifyMetaLeadFormCreateError maps a create failure. Order matters:
//
//   - an invalid form or a refusal after the Page read (another Page, no Page token, lead ads terms
//     not accepted): a 400 with this service's own sentence; nothing was sent;
//   - the Page read failed, or there was no time to send: a 400 when Meta definitely refused the
//     read, else a 503; nothing was sent either way, and the message says so;
//   - an UNCONFIRMED outcome (meta.IsOutcomeUnconfirmed): 503 saying the form may exist;
//   - a definite refusal of the form by Meta: 400 with only Meta's status and codes;
//   - anything else: the connection-state arms, as for the lead form picker.
func (s *ConnectionService) classifyMetaLeadFormCreateError(ctx context.Context, projectID string, err error) error {
	if errors.Is(err, meta.ErrLeadFormInvalid) {
		return &conn.BadRequestError{Code: "400", Message: metaLeadFormInvalidMessage(err)}
	}
	if msg, ok := domain.AsPreflightRefusal(err); ok {
		slog.WarnContext(ctx, "refused a meta lead form create after reading the Page", "project_id", projectID, "reason", msg)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	var notCreated *meta.LeadFormNotCreatedError
	if errors.As(err, &notCreated) {
		slog.WarnContext(ctx, "a meta lead form create stopped before the form was sent", "project_id", projectID, "error", notCreated)
		if notCreated.Definite {
			return &conn.BadRequestError{Code: "400", Message: notCreated.Error() + "; check the connection's access to the Page"}
		}
		return &conn.ConnServiceUnavailableError{Code: "503", Message: notCreated.Error() + "; retry"}
	}
	if meta.IsOutcomeUnconfirmed(err) {
		slog.WarnContext(ctx, "a meta lead form create could not be confirmed; the form may exist", "project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: metaLeadFormMayExist}
	}
	var refused *meta.APIError
	if errors.As(err, &refused) {
		slog.WarnContext(ctx, "meta refused a lead form create", "project_id", projectID, "refusal", refused.RefusalCodes())
		return &conn.BadRequestError{Code: "400", Message: "meta refused the lead form (" + refused.RefusalCodes() + "); no form was created"}
	}
	return s.classifyTargetingLookupError(ctx, projectID, metaAdsLeadFormCreate, err)
}
