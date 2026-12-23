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
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/linkedin"
	"github.com/linuxfoundation/lfx-v2-campaign-service/pkg/constants"
)

// LinkedInLeadFormCreator is an OPTIONAL dispatcher capability: build a Lead Gen Form on the ad
// account a LinkedIn create for the project uses (#1067). Type-asserted like
// LinkedInLeadFormReader.
//
// A successful call MUST return a non-nil result. called reports whether LinkedIn was actually
// contacted: false for every local refusal.
type LinkedInLeadFormCreator interface {
	CreateLinkedInLeadForm(ctx context.Context, projectID string, platform model.Provider, draft linkedin.LeadFormDraft) (res *model.LinkedInLeadFormCreated, called bool, err error)
}

const opCreateLinkedInLeadForm = "create_linkedin_lead_form"

// linkedInLeadFormCreateCallTimeout bounds the create: one POST.
const linkedInLeadFormCreateCallTimeout = 30 * time.Second

// CreateLinkedInLeadForm builds one form through the platform's dispatcher. A single,
// never-retried POST; nothing is persisted in this service.
func (o *Orchestrator) CreateLinkedInLeadForm(ctx context.Context, projectID string, platform model.Provider, draft linkedin.LeadFormDraft) (*model.LinkedInLeadFormCreated, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(LinkedInLeadFormCreator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, linkedInLeadFormCreateCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.CreateLinkedInLeadForm(callCtx, projectID, platform, draft)
	if called {
		o.recordUpstream(ctx, platform, opCreateLinkedInLeadForm, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s lead form creator returned a nil result with no error", platform)
	}
	return res, nil
}

var linkedInAdsLeadFormCreate = accountDiscovery{
	provider:        model.ProviderLinkedInAds,
	displayName:     "linkedin ads",
	notUsableRemedy: linkedInAdsLeadFormLookup.notUsableRemedy,
	operation:       "lead gen form create",
}

// LinkedInLeadFormCreateEnabled reports whether this deployment opted in to the lead form create
// (constants.EnvLinkedInAdsLeadFormCreateEnabled is exactly "true"). Read per call.
func LinkedInLeadFormCreateEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsLeadFormCreateEnabled) == "true"
}

// LinkedInLeadFormCreateDisabledError is the route's answer while the create is off: its typed 400,
// the same one the HTTP gate writes before the body is decoded.
func LinkedInLeadFormCreateDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "the linkedin lead form create is disabled on this deployment (" +
		constants.EnvLinkedInAdsLeadFormCreateEnabled + " is not \"true\"); ask an operator to enable it"}
}

// CreateLinkedinAdsLeadForm builds a Lead Gen Form, in DRAFT, on the LinkedIn ad account a create
// for this project uses (#1067), so its id can go into linkedInConfig.leadGenForm.
//
// ORDER, every step before anything is resolved or sent: the reserved LF scope, the deployment
// gate (400 not supported), the global_marketing_ops check (403, or 503 when it cannot be made),
// then the form itself (linkedin.NormalizeLeadFormDraft, 400). The gateway admits only
// global_marketing_ops to the route as well (marketing-ops-write-api); the check is repeated here
// because the form is written on an account every project without its own connection shares, and
// it outlives any one campaign.
func (s *ConnectionService) CreateLinkedinAdsLeadForm(ctx context.Context, p *conn.CreateLinkedinAdsLeadFormPayload) (*conn.LinkedinAdsLeadFormCreated, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !LinkedInLeadFormCreateEnabled() {
		return nil, LinkedInLeadFormCreateDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a linkedin lead form create", "lead form",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role a linkedin lead form create requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "a linkedin lead form is created on the shared LinkedIn ad account and requires the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	draft, err := linkedInLeadFormDraft(p)
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: leadFormInvalidMessage(err)}
	}
	if _, err := linkedin.NormalizeLeadFormDraft(draft); err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: leadFormInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(linkedInAdsLeadFormCreate.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateLinkedInLeadForm(linkedInPickerContext(ctx, p.AccountID), p.ProjectID, model.ProviderLinkedInAds, draft)
	if rerr != nil {
		return nil, s.classifyLeadFormCreateError(ctx, p.ProjectID, rerr)
	}
	slog.InfoContext(ctx, "created a linkedin lead gen form",
		"project_id", p.ProjectID, "account_id", res.AccountID, "form_id", res.Form.ID)
	return &conn.LinkedinAdsLeadFormCreated{
		AccountID: res.AccountID, ID: res.Form.ID, Urn: res.Form.URN, Name: res.Form.Name, State: res.Form.State,
	}, nil
}

// linkedInLeadFormDraft copies the payload into the platform's draft. A null list element (which
// the generated decoder leaves nil) is refused here, never skipped.
func linkedInLeadFormDraft(p *conn.CreateLinkedinAdsLeadFormPayload) (linkedin.LeadFormDraft, error) {
	d := linkedin.LeadFormDraft{
		Name: p.Name, Headline: p.Headline, PrivacyPolicyURL: p.PrivacyPolicyURL,
		Locale: deref(p.Locale), Description: deref(p.Description), LegalDisclaimer: deref(p.LegalDisclaimer),
	}
	for i, c := range p.Consents {
		if c == nil {
			return d, fmt.Errorf("%w: consents[%d] is null", linkedin.ErrLeadFormDraftInvalid, i)
		}
		d.Consents = append(d.Consents, linkedin.LeadFormConsent{Text: c.Text, Required: c.Required})
	}
	for i, q := range p.Questions {
		if q == nil {
			return d, fmt.Errorf("%w: questions[%d] is null", linkedin.ErrLeadFormDraftInvalid, i)
		}
		d.Questions = append(d.Questions, linkedin.LeadFormQuestion{
			PredefinedField: deref(q.PredefinedField), Type: deref(q.Type), Question: q.Question, Options: q.Options,
			MaxResponseLength: q.MaxResponseLength, ResponseRequired: q.ResponseRequired,
		})
	}
	for i, h := range p.HiddenFields {
		if h == nil {
			return d, fmt.Errorf("%w: hidden_fields[%d] is null", linkedin.ErrLeadFormDraftInvalid, i)
		}
		d.HiddenFields = append(d.HiddenFields, linkedin.LeadFormHiddenField{Name: h.Name, Value: h.Value})
	}
	if t := p.ThankYou; t != nil {
		d.ThankYou = &linkedin.LeadFormThankYou{Message: t.Message, LandingPageURL: t.LandingPageURL, CallToAction: deref(t.CallToAction)}
	}
	return d, nil
}

// deref is a string pointer's value, or "" for nil.
func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// leadFormInvalidMessage is the 400 for a form the rules refuse. The platform's text names the
// field, its position and the rule, never a caller value, so it is passed on without its prefix.
func leadFormInvalidMessage(err error) string {
	msg := err.Error()
	if i := strings.Index(msg, linkedin.ErrLeadFormDraftInvalid.Error()+": "); i >= 0 {
		msg = msg[i+len(linkedin.ErrLeadFormDraftInvalid.Error())+2:]
	}
	return "the lead form is not valid: " + msg
}

// leadFormMayExist is the 503 for a create whose outcome is unknown: the form may exist, and a
// blind retry could make a second one.
const leadFormMayExist = "the linkedin lead form create could not be confirmed and the form may have been created; " +
	"check list-linkedin-ads-lead-forms before trying again"

// leadFormCreateForbidden is the answer to LinkedIn's 403 on the create: the connection's token or
// its member's ad account role does not allow it, which no retry fixes. A 403 is a definite 4xx,
// so nothing was created.
const leadFormCreateForbidden = "linkedin refused the lead form create (HTTP 403): the connection's token needs " +
	"rw_ads and its member an ad account role other than VIEWER; fix the connection before trying again"

// classifyLeadFormCreateError maps a create failure. Order matters:
//
//   - a local refusal that sent nothing: an invalid form (the gate is answered before this runs;
//     a dispatcher without the capability falls to the last arm's "not supported" 400);
//   - an UNCONFIRMED outcome (a transport error, a 3xx, 429 or 5xx, a 401 answering the POST, a
//     2xx without a usable id): 503 saying the form may exist, before any arm that would call it a
//     clean failure;
//   - LinkedIn's 403 (a token without rw_ads, or a member whose ad account role is VIEWER): a 400
//     naming the fix, since a retry cannot succeed (#1084; the 503 of the arms below said retry);
//   - a definite refusal by LinkedIn (any other 4xx but 401): 400 with LinkedIn's status and, when
//     it gave one, the identifier-shaped reason, never LinkedIn's body;
//   - anything else (a 401 or an expired credential included): the connection-state arms, as for
//     the lead form picker.
func (s *ConnectionService) classifyLeadFormCreateError(ctx context.Context, projectID string, err error) error {
	switch {
	case errors.Is(err, linkedin.ErrLeadFormDraftInvalid):
		return &conn.BadRequestError{Code: "400", Message: leadFormInvalidMessage(err)}
	case linkedin.IsOutcomeUnconfirmed(err):
		slog.WarnContext(ctx, "a linkedin lead form create could not be confirmed; the form may exist",
			"project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: leadFormMayExist}
	}
	if status, ok := domain.UpstreamStatus(err); ok && status == http.StatusForbidden {
		slog.WarnContext(ctx, "linkedin forbade a lead form create", "project_id", projectID)
		return &conn.BadRequestError{Code: "400", Message: leadFormCreateForbidden}
	}
	if status, ok := domain.UpstreamStatus(err); ok && status >= 400 && status < 500 &&
		status != http.StatusTooManyRequests && status != http.StatusUnauthorized && status != http.StatusForbidden {
		msg := "linkedin refused the lead form (HTTP " + strconv.Itoa(status) + ")"
		if reason, ok := domain.UpstreamReason(err); ok {
			msg += ": " + reason
		}
		slog.WarnContext(ctx, "linkedin refused a lead form create", "project_id", projectID, "status", status)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	return s.classifyTargetingLookupError(ctx, projectID, linkedInAdsLeadFormCreate, err)
}
