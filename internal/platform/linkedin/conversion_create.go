// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package linkedin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
)

// Conversion rule create (#1073, LinkedIn brief item LC13): create an Insight Tag conversion rule
// with POST /rest/conversions, so a create can attach it (linkedInConfig.conversions) without
// anyone opening Campaign Manager.
//
// SOURCES. LinkedIn Marketing API, li-lms-2026-11, "Conversion Tracking", Create a Conversion,
// consulted 2026-12-23: the schema table (attributionType LAST_TOUCH_BY_CAMPAIGN or
// LAST_TOUCH_BY_CONVERSION; account; enabled, default true; name; the eight type values;
// postClickAttributionWindowSize and viewThroughAttributionWindowSize "Allowed values are 1, 7,
// or 30"; value with currencyCode and amount, "the currency code should be identical to the
// currency set on the advertiser account"; urlMatchRuleExpression, an OR of AND-groups of
// {matchType EXACT, STARTS_WITH or CONTAINS, matchValue}, "There is no need to include the
// protocol"; valueType DYNAMIC, FIXED or NO_VALUE), the sample request, and "A successful response
// returns a 201 Created HTTP status code and the ID in the x-restli-id response header."
// Permissions: rw_ads with an ad account role other than VIEWER.
//
// DECISIONS (#1073). value_type is required, so no rule is created with LinkedIn's DYNAMIC default
// by omission. A value is required with FIXED, refused with NO_VALUE, optional with DYNAMIC (the
// fallback when an event carries none), and its currency is checked against the ad account's,
// read before the POST, so a mismatch is refused with nothing created. LinkedIn documents no limit
// for the name, the number of URL rules or a match value's length; those carry this service's
// caps, named as such. NOT live-probed: the issue records the probe owed.

// Conversion rule create limits. Every one is this service's cap: LinkedIn documents none.
const (
	ConversionRuleNameMax   = 256
	ConversionURLGroupsMax  = 10
	ConversionURLRulesMax   = 10
	ConversionMatchValueMax = 500
)

// ConversionRuleTypes are LinkedIn's conversion types.
var ConversionRuleTypes = []string{"ADD_TO_CART", "DOWNLOAD", "INSTALL", "KEY_PAGE_VIEW", "LEAD", "PURCHASE", "SIGN_UP", "OTHER"}

// ConversionAttributionTypes are LinkedIn's attribution types; the first is LinkedIn's default.
var ConversionAttributionTypes = []string{"LAST_TOUCH_BY_CAMPAIGN", "LAST_TOUCH_BY_CONVERSION"}

// ConversionWindowDays are the attribution window sizes LinkedIn allows, for both windows.
var ConversionWindowDays = []int{1, 7, 30}

// ConversionValueTypes are LinkedIn's value types.
var ConversionValueTypes = []string{"NO_VALUE", "FIXED", "DYNAMIC"}

// ConversionMatchTypes are LinkedIn's URL match types.
var ConversionMatchTypes = []string{"EXACT", "STARTS_WITH", "CONTAINS"}

// LinkedIn's documented window defaults.
const (
	DefaultPostClickWindowDays   = 30
	DefaultViewThroughWindowDays = 7
)

// ErrConversionRuleInvalid marks a conversion rule create this client refuses before any request.
var ErrConversionRuleInvalid = errors.New("linkedin: conversion rule not accepted")

// ErrConversionCurrencyUnknown marks a valued rule refused because the ad account's currency could
// not be read: nothing was sent, and the caller may retry.
var ErrConversionCurrencyUnknown = errors.New("linkedin: the ad account's currency could not be read")

// ConversionValue is a rule's monetary value. Amount is a decimal string.
type ConversionValue struct {
	Amount       string
	CurrencyCode string
}

// ConversionURLRule is one URL match rule.
type ConversionURLRule struct {
	MatchType  string
	MatchValue string
}

// ConversionRuleDraft is a rule to create. Zero windows and an empty attribution type take
// LinkedIn's defaults; Enabled nil is LinkedIn's default (true).
type ConversionRuleDraft struct {
	Name                  string
	Type                  string
	AttributionType       string
	PostClickWindowDays   int
	ViewThroughWindowDays int
	ValueType             string
	Value                 *ConversionValue
	URLRules              [][]ConversionURLRule
	Enabled               *bool
}

// CreatedConversionRule is the rule LinkedIn created.
type CreatedConversionRule struct {
	ID      string
	Name    string
	Type    string
	Enabled bool
}

func conversionInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrConversionRuleInvalid}, args...)...)
}

// NormalizeConversionRuleDraft checks a rule against LinkedIn's documented values and returns the
// trimmed copy with LinkedIn's defaults filled in, or an ErrConversionRuleInvalid naming the first
// problem. Nothing is dropped: every input is used as given or refused. The value's currency is
// checked against the account's by CreateConversionRule, which can read it.
func NormalizeConversionRuleDraft(in ConversionRuleDraft) (ConversionRuleDraft, error) {
	out := ConversionRuleDraft{Enabled: in.Enabled}
	out.Name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(out.Name); n < 1 || n > ConversionRuleNameMax {
		return ConversionRuleDraft{}, conversionInvalid("name must be 1 to %d characters after trimming", ConversionRuleNameMax)
	}
	if strings.IndexFunc(out.Name, unicode.IsControl) >= 0 {
		return ConversionRuleDraft{}, conversionInvalid("name must not contain control characters")
	}
	out.Type = strings.TrimSpace(in.Type)
	if !slices.Contains(ConversionRuleTypes, out.Type) {
		return ConversionRuleDraft{}, conversionInvalid("type must be one of %s", strings.Join(ConversionRuleTypes, ", "))
	}
	out.AttributionType = strings.TrimSpace(in.AttributionType)
	if in.AttributionType == "" {
		out.AttributionType = ConversionAttributionTypes[0]
	}
	if !slices.Contains(ConversionAttributionTypes, out.AttributionType) {
		return ConversionRuleDraft{}, conversionInvalid("attribution_type must be one of %s", strings.Join(ConversionAttributionTypes, ", "))
	}
	var err error
	if out.PostClickWindowDays, err = conversionWindow(in.PostClickWindowDays, DefaultPostClickWindowDays, "post_click_window_days"); err != nil {
		return ConversionRuleDraft{}, err
	}
	if out.ViewThroughWindowDays, err = conversionWindow(in.ViewThroughWindowDays, DefaultViewThroughWindowDays, "view_through_window_days"); err != nil {
		return ConversionRuleDraft{}, err
	}
	out.ValueType = strings.TrimSpace(in.ValueType)
	if !slices.Contains(ConversionValueTypes, out.ValueType) {
		return ConversionRuleDraft{}, conversionInvalid("value_type must be one of %s", strings.Join(ConversionValueTypes, ", "))
	}
	switch {
	case out.ValueType == "NO_VALUE" && in.Value != nil:
		return ConversionRuleDraft{}, conversionInvalid("value is not used with value_type NO_VALUE")
	case out.ValueType == "FIXED" && in.Value == nil:
		return ConversionRuleDraft{}, conversionInvalid("value_type FIXED requires a value")
	}
	if v := in.Value; v != nil {
		amount, code := strings.TrimSpace(v.Amount), strings.TrimSpace(v.CurrencyCode)
		if !moneyAmountRE.MatchString(amount) || strings.Trim(amount, "0.") == "" {
			return ConversionRuleDraft{}, conversionInvalid("value.amount must be a positive decimal such as 25.00")
		}
		if !isISOCurrency(code) {
			return ConversionRuleDraft{}, conversionInvalid("value.currency_code must be an ISO 4217 code such as USD")
		}
		out.Value = &ConversionValue{Amount: amount, CurrencyCode: code}
	}
	if out.URLRules, err = normalizeConversionURLRules(in.URLRules); err != nil {
		return ConversionRuleDraft{}, err
	}
	return out, nil
}

// conversionWindow is a window size: 0 takes def, anything else must be an allowed size.
func conversionWindow(n, def int, field string) (int, error) {
	if n == 0 {
		return def, nil
	}
	if !slices.Contains(ConversionWindowDays, n) {
		return 0, conversionInvalid("%s must be 1, 7 or 30", field)
	}
	return n, nil
}

func normalizeConversionURLRules(in [][]ConversionURLRule) ([][]ConversionURLRule, error) {
	if in == nil {
		return nil, nil
	}
	if len(in) == 0 || len(in) > ConversionURLGroupsMax {
		return nil, conversionInvalid("url_match_rules must hold 1 to %d groups; omit it for an event-specific rule", ConversionURLGroupsMax)
	}
	out := make([][]ConversionURLRule, 0, len(in))
	for i, group := range in {
		if len(group) == 0 || len(group) > ConversionURLRulesMax {
			return nil, conversionInvalid("url_match_rules[%d] must hold 1 to %d rules", i, ConversionURLRulesMax)
		}
		g := make([]ConversionURLRule, 0, len(group))
		for j, r := range group {
			field := fmt.Sprintf("url_match_rules[%d][%d]", i, j)
			mt := strings.TrimSpace(r.MatchType)
			if !slices.Contains(ConversionMatchTypes, mt) {
				return nil, conversionInvalid("%s.match_type must be one of %s", field, strings.Join(ConversionMatchTypes, ", "))
			}
			mv := strings.TrimSpace(r.MatchValue)
			if n := utf8.RuneCountInString(mv); n < 1 || n > ConversionMatchValueMax {
				return nil, conversionInvalid("%s.match_value must be 1 to %d characters", field, ConversionMatchValueMax)
			}
			if strings.IndexFunc(mv, unicode.IsControl) >= 0 {
				return nil, conversionInvalid("%s.match_value must not contain control characters", field)
			}
			if strings.Contains(mv, "://") {
				return nil, conversionInvalid("%s.match_value must not include the protocol (http://, https://)", field)
			}
			g = append(g, ConversionURLRule{MatchType: mt, MatchValue: mv})
		}
		out = append(out, g)
	}
	return out, nil
}

// conversionCreateBody is the POST /rest/conversions body for a normalised draft on accountID.
// Optional parts the caller left out are not sent.
func conversionCreateBody(accountID string, d ConversionRuleDraft) map[string]any {
	body := map[string]any{
		"account":                          accountURN(accountID),
		"name":                             d.Name,
		"type":                             d.Type,
		"attributionType":                  d.AttributionType,
		"postClickAttributionWindowSize":   d.PostClickWindowDays,
		"viewThroughAttributionWindowSize": d.ViewThroughWindowDays,
		"valueType":                        d.ValueType,
	}
	if d.Enabled != nil {
		body["enabled"] = *d.Enabled
	}
	if d.Value != nil {
		body["value"] = map[string]any{"amount": d.Value.Amount, "currencyCode": d.Value.CurrencyCode}
	}
	if d.URLRules != nil {
		groups := make([][]map[string]any, 0, len(d.URLRules))
		for _, g := range d.URLRules {
			rules := make([]map[string]any, 0, len(g))
			for _, r := range g {
				rules = append(rules, map[string]any{"matchType": r.MatchType, "matchValue": r.MatchValue})
			}
			groups = append(groups, rules)
		}
		body["urlMatchRuleExpression"] = groups
	}
	return body
}

// CreateConversionRule creates one conversion rule on the client's ad account and returns its id.
// The draft is checked again here (NormalizeConversionRuleDraft). A valued rule first reads the
// account's currency (one GET) and is refused unless the value's currency is the account's: a
// mismatch is ErrConversionRuleInvalid, an unreadable currency ErrConversionCurrencyUnknown, and
// nothing is created either way. A currency read that fails on the connection (an expired or
// rejected credential) or on a definite 4xx (a 403 for a token without the scope) is returned as
// it is, so the caller is told to fix the connection, not to retry.
//
// SENT ONCE. A plain POST is never retried, because POST /rest/conversions has no idempotency key.
// Errors are returned for the caller to classify with IsOutcomeUnconfirmed: a transport failure,
// a 3xx, 429 or 5xx, a 401 answering the POST, or a 2xx without a usable id (a transportError)
// may have created the rule; a definite 4xx created nothing.
func (c *Client) CreateConversionRule(ctx context.Context, draft ConversionRuleDraft) (*CreatedConversionRule, error) {
	if err := c.validateCredentialShape(); err != nil {
		return nil, err
	}
	accountID, err := c.resolveAccountID("")
	if err != nil {
		return nil, err
	}
	d, err := NormalizeConversionRuleDraft(draft)
	if err != nil {
		return nil, err
	}
	if d.Value != nil {
		code, cerr := c.CachedAccountCurrency(ctx, accountID)
		if cerr != nil {
			if !currencyReadRetryable(cerr) {
				return nil, cerr
			}
			return nil, fmt.Errorf("%w: %w", ErrConversionCurrencyUnknown, cerr)
		}
		if code == "" {
			return nil, ErrConversionCurrencyUnknown
		}
		if d.Value.CurrencyCode != code {
			return nil, conversionInvalid("value.currency_code must be the ad account's currency, %s", code)
		}
	}
	resp, err := c.doRequest(ctx, http.MethodPost, "conversions", conversionCreateBody(accountID, d), nil, nil)
	if err != nil {
		return nil, err
	}
	id := resp.ID.String()
	if !isPositiveLong(id) {
		return nil, &transportError{Method: http.MethodPost, Path: "conversions", Err: fmt.Errorf("conversion rule create returned no usable rule id")}
	}
	return &CreatedConversionRule{ID: id, Name: d.Name, Type: d.Type, Enabled: d.Enabled == nil || *d.Enabled}, nil
}

// currencyReadRetryable reports whether a failed account currency read may succeed on a retry: not
// a credential defect, and not a definite 4xx other than 429.
func currencyReadRetryable(err error) bool {
	if errors.Is(err, ErrCredentialsExpired) || errors.Is(err, ErrApplicationCredentialsInvalid) || errors.Is(err, ErrTokenRequestRejected) {
		return false
	}
	if status, ok := domain.UpstreamStatus(err); ok && status >= 400 && status < 500 && status != http.StatusTooManyRequests {
		return false
	}
	return true
}
