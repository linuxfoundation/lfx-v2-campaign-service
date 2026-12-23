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

// LinkedInConversionRuleCreator is an OPTIONAL dispatcher capability: create a conversion rule on
// the ad account a LinkedIn create for the project uses (#1073). Type-asserted like
// LinkedInLeadFormCreator.
//
// A successful call MUST return a non-nil result. called reports whether LinkedIn was actually
// contacted: false for every refusal made before the client runs.
type LinkedInConversionRuleCreator interface {
	CreateLinkedInConversionRule(ctx context.Context, projectID string, platform model.Provider, draft linkedin.ConversionRuleDraft) (res *model.LinkedInConversionRuleCreated, called bool, err error)
}

const opCreateLinkedInConversionRule = "create_linkedin_conversion_rule"

// linkedInConversionCreateCallTimeout bounds the create: at most one currency read and one POST.
const linkedInConversionCreateCallTimeout = 30 * time.Second

// CreateLinkedInConversionRule creates one rule through the platform's dispatcher. A single,
// never-retried POST; nothing is persisted in this service.
func (o *Orchestrator) CreateLinkedInConversionRule(ctx context.Context, projectID string, platform model.Provider, draft linkedin.ConversionRuleDraft) (*model.LinkedInConversionRuleCreated, error) {
	d, ok := o.dispatchers[platform]
	if !ok {
		return nil, fmt.Errorf("%w: no dispatcher registered for platform %s", ErrTargetingLookupUnsupported, platform)
	}
	c, ok := d.(LinkedInConversionRuleCreator)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrTargetingLookupUnsupported, platform)
	}
	callCtx, cancel := context.WithTimeout(ctx, linkedInConversionCreateCallTimeout)
	defer cancel()
	start := time.Now()
	res, called, err := c.CreateLinkedInConversionRule(callCtx, projectID, platform, draft)
	if called {
		o.recordUpstream(ctx, platform, opCreateLinkedInConversionRule, start, err)
	}
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, fmt.Errorf("%s conversion rule creator returned a nil result with no error", platform)
	}
	return res, nil
}

var linkedInAdsConversionCreate = accountDiscovery{
	provider:        model.ProviderLinkedInAds,
	displayName:     "linkedin ads",
	notUsableRemedy: linkedInAdsConversionLookup.notUsableRemedy,
	operation:       "conversion rule create",
}

// LinkedInConversionCreateEnabled reports whether this deployment opted in to the conversion rule
// create (constants.EnvLinkedInAdsConversionCreateEnabled is exactly "true"). Read per call.
func LinkedInConversionCreateEnabled() bool {
	return os.Getenv(constants.EnvLinkedInAdsConversionCreateEnabled) == "true"
}

// LinkedInConversionCreateDisabledError is the route's answer while the create is off: its typed
// 400, the same one the HTTP gate writes before the body is decoded.
func LinkedInConversionCreateDisabledError() error {
	return &conn.BadRequestError{Code: "400", Message: "the linkedin conversion rule create is disabled on this deployment (" +
		constants.EnvLinkedInAdsConversionCreateEnabled + " is not \"true\"); ask an operator to enable it"}
}

// CreateLinkedinAdsConversionRule creates a conversion rule on the LinkedIn ad account a create
// for this project uses (#1073), so its id can go into linkedInConfig.conversions.
//
// ORDER, every step before anything is resolved or sent: the reserved LF scope, the deployment
// gate (400), the global_marketing_ops check (403, or 503 when it cannot be made), then the rule
// itself (linkedin.NormalizeConversionRuleDraft, 400). The gateway admits only
// global_marketing_ops to the route as well (marketing-ops-write-api); the check is repeated here
// because the rule is written on an account every project without its own connection shares, and
// it outlives any one campaign.
func (s *ConnectionService) CreateLinkedinAdsConversionRule(ctx context.Context, p *conn.CreateLinkedinAdsConversionRulePayload) (*conn.LinkedinAdsConversionRuleCreated, error) {
	if err := rejectSystemScope(p.ProjectID); err != nil {
		return nil, err
	}
	if !LinkedInConversionCreateEnabled() {
		return nil, LinkedInConversionCreateDisabledError()
	}
	if err := s.requireGlobalMarketingOps(ctx, p.ProjectID, "a linkedin conversion rule create", "conversion rule",
		&conn.ConnServiceUnavailableError{Code: "503", Message: "could not verify the global_marketing_ops role a linkedin conversion rule create requires; retry"},
		&conn.ForbiddenError{Code: "403", Message: "a linkedin conversion rule is created on the shared LinkedIn ad account and requires the global_marketing_ops role on this project"},
	); err != nil {
		return nil, err
	}
	draft, err := linkedInConversionRuleDraft(p)
	if err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: conversionRuleInvalidMessage(err)}
	}
	if _, err := linkedin.NormalizeConversionRuleDraft(draft); err != nil {
		return nil, &conn.BadRequestError{Code: "400", Message: conversionRuleInvalidMessage(err)}
	}
	_, _, orch, err := s.resolveBackendWithOrch(linkedInAdsConversionCreate.label())
	if err != nil {
		return nil, err
	}
	res, rerr := orch.CreateLinkedInConversionRule(linkedInPickerContext(ctx, p.AccountID), p.ProjectID, model.ProviderLinkedInAds, draft)
	if rerr != nil {
		return nil, s.classifyConversionCreateError(ctx, p.ProjectID, rerr)
	}
	slog.InfoContext(ctx, "created a linkedin conversion rule",
		"project_id", p.ProjectID, "account_id", res.AccountID, "conversion_id", res.ID)
	return &conn.LinkedinAdsConversionRuleCreated{
		AccountID: res.AccountID, ID: res.ID, Urn: res.URN, Name: res.Name, Type: res.Type, Enabled: res.Enabled,
	}, nil
}

// linkedInConversionRuleDraft copies the payload into the platform's draft. A null list element
// (which the generated decoder leaves nil) is refused here, never skipped.
func linkedInConversionRuleDraft(p *conn.CreateLinkedinAdsConversionRulePayload) (linkedin.ConversionRuleDraft, error) {
	d := linkedin.ConversionRuleDraft{
		Name: p.Name, Type: p.Type, AttributionType: deref(p.AttributionType), ValueType: p.ValueType, Enabled: p.Enabled,
	}
	if p.PostClickWindowDays != nil {
		d.PostClickWindowDays = *p.PostClickWindowDays
	}
	if p.ViewThroughWindowDays != nil {
		d.ViewThroughWindowDays = *p.ViewThroughWindowDays
	}
	if v := p.Value; v != nil {
		d.Value = &linkedin.ConversionValue{Amount: v.Amount, CurrencyCode: v.CurrencyCode}
	}
	if p.URLMatchRules != nil {
		d.URLRules = make([][]linkedin.ConversionURLRule, 0, len(p.URLMatchRules))
		for i, group := range p.URLMatchRules {
			g := make([]linkedin.ConversionURLRule, 0, len(group))
			for j, r := range group {
				if r == nil {
					return d, fmt.Errorf("%w: url_match_rules[%d][%d] is null", linkedin.ErrConversionRuleInvalid, i, j)
				}
				g = append(g, linkedin.ConversionURLRule{MatchType: r.MatchType, MatchValue: r.MatchValue})
			}
			d.URLRules = append(d.URLRules, g)
		}
	}
	return d, nil
}

// conversionRuleInvalidMessage is the 400 for a rule the checks refuse. The platform's text names
// the field, its position and the rule (and, for a currency mismatch, the account's currency
// code), never a caller value, so it is passed on without its prefix.
func conversionRuleInvalidMessage(err error) string {
	msg := err.Error()
	prefix := linkedin.ErrConversionRuleInvalid.Error() + ": "
	if i := strings.Index(msg, prefix); i >= 0 {
		msg = msg[i+len(prefix):]
	}
	return "the conversion rule is not valid: " + msg
}

// conversionRuleMayExist is the 503 for a create whose outcome is unknown: the rule may exist, and
// a blind retry could make a second one.
const conversionRuleMayExist = "the linkedin conversion rule create could not be confirmed and the rule may have been created; " +
	"check list-linkedin-ads-conversions before trying again"

// conversionCurrencyUnknown is the 503 for a valued rule whose account currency could not be read:
// nothing was created, and a retry is safe.
const conversionCurrencyUnknown = "could not read the linkedin ad account's currency to check the rule's value; nothing was created, retry"

// conversionCreateForbidden is the answer to LinkedIn's 403, on the currency read or the POST: the
// connection's token or its member's ad account role does not allow it, which no retry fixes.
const conversionCreateForbidden = "linkedin refused the conversion rule create (HTTP 403): the connection's token needs " +
	"rw_ads and its member an ad account role other than VIEWER; fix the connection before trying again"

// classifyConversionCreateError maps a create failure. Order matters:
//
//   - refusals that created nothing: an invalid rule or a value in another currency (400), and an
//     unreadable account currency (503, safe to retry), before the unconfirmed arm, since the
//     currency read is not the POST;
//   - an UNCONFIRMED outcome (a transport error, a 3xx, 429 or 5xx, a 401 answering the POST, a
//     2xx without a usable id): 503 saying the rule may exist;
//   - LinkedIn's 403 (a token without the scope, or a member whose ad account role is VIEWER): a
//     400 naming the fix, since a retry cannot succeed;
//   - a definite refusal by LinkedIn (any other 4xx but 401): 400 with LinkedIn's status and, when
//     it gave one, the identifier-shaped reason, never LinkedIn's body;
//   - anything else (a 401 or an expired credential included): the connection-state arms, as for
//     the conversion picker; a dispatcher without the capability is "not supported" there.
func (s *ConnectionService) classifyConversionCreateError(ctx context.Context, projectID string, err error) error {
	switch {
	case errors.Is(err, linkedin.ErrConversionRuleInvalid):
		return &conn.BadRequestError{Code: "400", Message: conversionRuleInvalidMessage(err)}
	case errors.Is(err, linkedin.ErrConversionCurrencyUnknown):
		slog.WarnContext(ctx, "a linkedin conversion rule create could not read the account currency; nothing was created",
			"project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: conversionCurrencyUnknown}
	case linkedin.IsOutcomeUnconfirmed(err):
		slog.WarnContext(ctx, "a linkedin conversion rule create could not be confirmed; the rule may exist",
			"project_id", projectID, "error", err)
		return &conn.ConnServiceUnavailableError{Code: "503", Message: conversionRuleMayExist}
	}
	if status, ok := domain.UpstreamStatus(err); ok && status == http.StatusForbidden {
		slog.WarnContext(ctx, "linkedin forbade a conversion rule create", "project_id", projectID)
		return &conn.BadRequestError{Code: "400", Message: conversionCreateForbidden}
	}
	if status, ok := domain.UpstreamStatus(err); ok && status >= 400 && status < 500 &&
		status != http.StatusTooManyRequests && status != http.StatusUnauthorized && status != http.StatusForbidden {
		msg := "linkedin refused the conversion rule (HTTP " + strconv.Itoa(status) + ")"
		if reason, ok := domain.UpstreamReason(err); ok {
			msg += ": " + reason
		}
		slog.WarnContext(ctx, "linkedin refused a conversion rule create", "project_id", projectID, "status", status)
		return &conn.BadRequestError{Code: "400", Message: msg}
	}
	return s.classifyTargetingLookupError(ctx, projectID, linkedInAdsConversionCreate, err)
}
