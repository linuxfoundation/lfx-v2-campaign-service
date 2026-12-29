// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package meta

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/identityjson"
)

// Automated rules of one campaign (#1209): Meta checks the conditions on a schedule and pauses the
// campaign, its ad sets or its ads when all of them hold.
//
// SOURCES. Meta's Ad Rules guides (overview, evaluation spec, execution spec, schedule-based rules) and
// the adrules_library and Ad Rule references: POST /act_<id>/adrules_library {name, evaluation_spec,
// execution_spec, schedule_spec, status} answers {"id"}; POST /{rule_id} {"status"} and DELETE /{rule_id}
// answer {"success"}. Money is in the account currency's minor units. A read of the LF ad account
// (29 Dec 2026) showed two rules made in Ads Manager, which fix what the guides leave open: a campaign rule
// is entity_type CAMPAIGN with a campaign.id filter, the lifetime window is MAXIMUM, and values come back as
// text.
//
// NOT live-verified: no rule was created, changed or deleted through this code. That cost_per is the cost
// per result is Meta's name for it, not documented.
//
// SCOPE. The LF ad account is shared by every foundation, so a rule made here always filters on the one
// campaign, and only a rule limited to that campaign is listed, changed or deleted. Pausing is the only
// action made: a rule that spends more or turns something on is not offered.

// Limits of this service, not Meta's.
const (
	RuleNameMax       = 200
	RuleConditionsMax = 5
	// RulesPerCampaignMax bounds the rules one campaign can have when another is added here.
	RulesPerCampaignMax = 10

	ruleListPageSize = 100
	ruleListMaxPages = 20
	maxRuleTextBytes = 4096
)

// Rule levels, operators and statuses. The statuses are Meta's own words.
const (
	RuleGreaterThan = "greater_than"
	RuleLessThan    = "less_than"

	RuleStatusEnabled  = "ENABLED"
	RuleStatusDisabled = "DISABLED"
	RuleStatusDeleted  = "DELETED"

	// RuleActionPause is the only execution_type made or turned on here.
	RuleActionPause = "PAUSE"

	ruleEntityCampaign = "CAMPAIGN"
)

type rulePair struct{ name, meta string }

// The request's words and Meta's, in the order the refusals name them.
var (
	ruleLevels  = []rulePair{{"campaign", ruleEntityCampaign}, {"ad_set", "ADSET"}, {"ad", "AD"}}
	ruleWindows = []rulePair{
		{"today", "TODAY"}, {"last_3_days", "LAST_3_DAYS"}, {"last_7_days", "LAST_7_DAYS"},
		{"last_14_days", "LAST_14_DAYS"}, {"last_30_days", "LAST_30_DAYS"}, {"lifetime", "MAXIMUM"},
	}
	ruleSchedules = []rulePair{{"half_hourly", "SEMI_HOURLY"}, {"hourly", "HOURLY"}, {"daily", "DAILY"}}
	ruleOperators = []rulePair{{RuleGreaterThan, "GREATER_THAN"}, {RuleLessThan, "LESS_THAN"}}
	ruleMetrics   = []rulePair{
		{"spend", "spent"}, {"impressions", "impressions"}, {"reach", "reach"}, {"frequency", "frequency"},
		{"clicks", "clicks"}, {"results", "results"}, {"cost_per_result", "cost_per"},
		{"cost_per_click", "cpc"}, {"cost_per_1000_impressions", "cpm"},
	}
	// ruleMoneyFields are the Meta fields in minor units of the account's currency. lifetime_spent is not
	// offered, but a rule made in Ads Manager can use it.
	ruleMoneyFields = []string{"spent", "lifetime_spent", "today_spent", "yesterday_spent", "cost_per", "cpc", "cpm"}
)

func ruleNames(ps []rulePair) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.name
	}
	return out
}

func ruleMetaValue(ps []rulePair, name string) (string, bool) {
	for _, p := range ps {
		if p.name == name {
			return p.meta, true
		}
	}
	return "", false
}

// ruleName is the request's word for one of Meta's, or Meta's own when the request has none.
func ruleName(ps []rulePair, metaValue string) string {
	for _, p := range ps {
		if p.meta == metaValue {
			return p.name
		}
	}
	return metaValue
}

// RuleLevels, RuleWindows, RuleSchedules, RuleOperators and RuleMetrics are the enums the request takes.
func RuleLevels() []string    { return ruleNames(ruleLevels) }
func RuleWindows() []string   { return ruleNames(ruleWindows) }
func RuleSchedules() []string { return ruleNames(ruleSchedules) }
func RuleOperators() []string { return ruleNames(ruleOperators) }
func RuleMetrics() []string   { return ruleNames(ruleMetrics) }

// ErrRuleInvalid marks a rule this client refuses before any request. Its text never holds a caller value.
var ErrRuleInvalid = errors.New("meta: automated rule not accepted")

// ErrRuleListTooLarge reports an ad account with more rules than the read goes through.
var ErrRuleListTooLarge = errors.New("meta automated rule listing exceeds the readable bound")

func ruleInvalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrRuleInvalid}, args...)...)
}

// RuleCondition compares one metric with Value: an amount in whole currency units for a cost or spend.
type RuleCondition struct {
	Metric   string
	Operator string
	Value    float64
}

func (c RuleCondition) money() bool {
	field, _ := ruleMetaValue(ruleMetrics, c.Metric)
	return slices.Contains(ruleMoneyFields, field)
}

// RuleSpec is a rule to create, in the request's words. Every condition must hold.
type RuleSpec struct {
	Name       string
	Level      string
	Window     string
	Schedule   string
	Conditions []RuleCondition
}

// HasMoney reports whether a condition is an amount, which needs the account's currency.
func (s RuleSpec) HasMoney() bool { return slices.ContainsFunc(s.Conditions, RuleCondition.money) }

// NormalizeRuleSpec checks in against every rule and returns it trimmed. Nothing is defaulted.
func NormalizeRuleSpec(in RuleSpec) (RuleSpec, error) {
	out := in
	out.Name = strings.TrimSpace(in.Name)
	if n := utf8.RuneCountInString(out.Name); n < 1 || n > RuleNameMax {
		return out, ruleInvalid("name must be 1 to %d characters after trimming", RuleNameMax)
	}
	if strings.IndexFunc(out.Name, unicode.IsControl) >= 0 {
		return out, ruleInvalid("name must not contain control characters")
	}
	for _, f := range []struct {
		field, value string
		allowed      []rulePair
	}{{"level", in.Level, ruleLevels}, {"window", in.Window, ruleWindows}, {"schedule", in.Schedule, ruleSchedules}} {
		if _, ok := ruleMetaValue(f.allowed, f.value); !ok {
			return out, ruleInvalid("%s must be one of %s", f.field, strings.Join(ruleNames(f.allowed), ", "))
		}
	}
	if n := len(in.Conditions); n < 1 || n > RuleConditionsMax {
		return out, ruleInvalid("conditions must hold 1 to %d conditions", RuleConditionsMax)
	}
	above := false
	seen := map[[2]string]bool{}
	for i, c := range in.Conditions {
		if _, ok := ruleMetaValue(ruleMetrics, c.Metric); !ok {
			return out, ruleInvalid("conditions[%d].metric must be one of %s", i, strings.Join(RuleMetrics(), ", "))
		}
		if _, ok := ruleMetaValue(ruleOperators, c.Operator); !ok {
			return out, ruleInvalid("conditions[%d].operator must be one of %s", i, strings.Join(RuleOperators(), ", "))
		}
		if key := [2]string{c.Metric, c.Operator}; seen[key] {
			return out, ruleInvalid("conditions[%d] repeats an earlier metric and operator", i)
		} else {
			seen[key] = true
		}
		if math.IsNaN(c.Value) || c.Value <= 0 || c.Value > MaxExactMinorUnits {
			return out, ruleInvalid("conditions[%d].value must be above 0 and at most %d", i, int64(MaxExactMinorUnits))
		}
		if c.Metric != "frequency" && !c.money() && c.Value != math.Trunc(c.Value) {
			return out, ruleInvalid("conditions[%d].value must be a whole number for %s", i, c.Metric)
		}
		above = above || c.Operator == RuleGreaterThan
	}
	// A new campaign has no delivery, so "below" alone would pause it at the first check.
	if !above {
		return out, ruleInvalid("conditions must hold at least one %s condition, or the rule would pause a campaign that has not delivered yet", RuleGreaterThan)
	}
	return out, nil
}

// ruleCreateBody is the POST body for a normalized spec, limited to campaignID.
func ruleCreateBody(s RuleSpec, campaignID string, offset int64) (map[string]any, error) {
	level, _ := ruleMetaValue(ruleLevels, s.Level)
	window, _ := ruleMetaValue(ruleWindows, s.Window)
	schedule, _ := ruleMetaValue(ruleSchedules, s.Schedule)
	filter := func(field, operator string, value any) map[string]any {
		return map[string]any{"field": field, "operator": operator, "value": value}
	}
	filters := []any{
		filter("entity_type", "EQUAL", level),
		filter("campaign.id", "IN", []string{campaignID}),
		filter("time_preset", "EQUAL", window),
	}
	for i, c := range s.Conditions {
		field, _ := ruleMetaValue(ruleMetrics, c.Metric)
		operator, _ := ruleMetaValue(ruleOperators, c.Operator)
		var value any = c.Value
		if c.money() {
			minor, verdict := minorUnitsExact(c.Value, offset)
			switch verdict {
			case minorOK:
				value = minor
			case minorFractional:
				return nil, ruleInvalid("conditions[%d].value is not an exact amount in the ad account's currency: %s", i, wholeAmountsAdvice(offset))
			case minorTooSmall:
				return nil, ruleInvalid("conditions[%d].value is below the smallest amount of the ad account's currency", i)
			default:
				return nil, ruleInvalid("conditions[%d].value is too large", i)
			}
		}
		filters = append(filters, filter(field, operator, value))
	}
	return map[string]any{
		"name":            s.Name,
		"status":          RuleStatusEnabled,
		"evaluation_spec": map[string]any{"evaluation_type": "SCHEDULE", "filters": filters},
		"execution_spec":  map[string]any{"execution_type": RuleActionPause},
		"schedule_spec":   map[string]any{"schedule_type": schedule},
	}, nil
}

// AdRuleCondition is one condition of a listed rule. Metric and Operator are the request's words, or Meta's
// own for one the request does not offer. Value is the text Meta holds; Money says it is in minor units.
type AdRuleCondition struct {
	Metric   string
	Operator string
	Value    string
	Money    bool
}

// AdRule is one automated rule. CampaignID is the one campaign its filters limit it to, "" when they do not.
type AdRule struct {
	ID         string
	Name       string
	Status     string
	AccountID  string // act_<digits>
	CampaignID string
	Action     string // Meta's execution_type
	Level      string
	Window     string
	Schedule   string
	Conditions []AdRuleCondition
	// MoreInMeta says Meta holds something this shape does not show: a condition that is not a plain
	// number, a filter on single ad sets or ads, a custom schedule, or a rule that runs on an event.
	MoreInMeta bool
}

const adRuleFields = "id,name,status,account_id,evaluation_spec,execution_spec,schedule_spec"

type adRuleFilterWire struct {
	Field    string          `json:"field"`
	Operator string          `json:"operator"`
	Value    json.RawMessage `json:"value"`
}

type adRuleWire struct {
	ID         graphID `json:"id"`
	Name       string  `json:"name"`
	Status     string  `json:"status"`
	AccountID  graphID `json:"account_id"`
	Evaluation *struct {
		Type    string             `json:"evaluation_type"`
		Filters []adRuleFilterWire `json:"filters"`
	} `json:"evaluation_spec"`
	Execution *struct {
		Type string `json:"execution_type"`
	} `json:"execution_spec"`
	Schedule *struct {
		Type string `json:"schedule_type"`
	} `json:"schedule_spec"`
}

// scalarText is a JSON string's or number's text, "" for anything else.
func scalarText(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return ""
}

// onlyID is the single id a filter value holds, alone or as a list of one, else "".
func onlyID(raw json.RawMessage) string {
	var list []graphID
	if json.Unmarshal(raw, &list) == nil {
		if len(list) == 1 && numericIDRE.MatchString(string(list[0])) {
			return string(list[0])
		}
		return ""
	}
	if s := scalarText(raw); numericIDRE.MatchString(s) {
		return s
	}
	return ""
}

// decodeAdRule validates one rule. Errors never echo an upstream value.
func decodeAdRule(raw json.RawMessage) (AdRule, error) {
	var w adRuleWire
	if json.Unmarshal(raw, &w) != nil {
		return AdRule{}, errors.New("not an ad rule object of the expected shape")
	}
	if !numericIDRE.MatchString(string(w.ID)) {
		return AdRule{}, errors.New("no canonical rule id")
	}
	account := canonicalAccountID(string(w.AccountID))
	if account == "" {
		return AdRule{}, errors.New("no readable account_id")
	}
	if !statusTokenRE.MatchString(w.Status) {
		return AdRule{}, errors.New("no readable status")
	}
	if len(w.Name) > maxRuleTextBytes {
		return AdRule{}, fmt.Errorf("name exceeds %d bytes", maxRuleTextBytes)
	}
	if w.Evaluation == nil || w.Execution == nil || !statusTokenRE.MatchString(w.Execution.Type) {
		return AdRule{}, errors.New("no readable evaluation_spec and execution_spec")
	}
	r := AdRule{ID: string(w.ID), Name: w.Name, Status: w.Status, AccountID: account, Action: w.Execution.Type,
		Conditions: []AdRuleCondition{}, MoreInMeta: w.Evaluation.Type != "SCHEDULE"}
	if w.Schedule != nil && statusTokenRE.MatchString(w.Schedule.Type) {
		r.Schedule = ruleName(ruleSchedules, w.Schedule.Type)
	}
	r.MoreInMeta = r.MoreInMeta || r.Schedule == "" || r.Schedule == "CUSTOM"
	entity, idFilter, idFiltered := "", "", false
	for _, f := range w.Evaluation.Filters {
		exact := f.Operator == "EQUAL" || f.Operator == "IN"
		switch {
		case f.Field == "entity_type":
			entity = scalarText(f.Value)
		case f.Field == "time_preset":
			r.Window = ruleName(ruleWindows, scalarText(f.Value))
		case f.Field == "campaign.id" && exact:
			// Every filter must hold, so one exact campaign filter is enough to limit the rule.
			if id := onlyID(f.Value); id != "" {
				r.CampaignID = id
			}
		case f.Field == "id" && exact:
			idFilter, idFiltered = onlyID(f.Value), true
		default:
			value := scalarText(f.Value)
			if value == "" || len(f.Field) > 128 || len(value) > 128 || !statusTokenRE.MatchString(f.Operator) {
				r.MoreInMeta = true
				continue
			}
			r.Conditions = append(r.Conditions, AdRuleCondition{Metric: ruleName(ruleMetrics, f.Field),
				Operator: ruleName(ruleOperators, f.Operator), Value: value, Money: slices.Contains(ruleMoneyFields, f.Field)})
		}
	}
	if r.CampaignID == "" && entity == ruleEntityCampaign {
		r.CampaignID = idFilter
	}
	// An id filter that is not the campaign itself narrows the rule to some of its ad sets or ads.
	if idFiltered && (entity != ruleEntityCampaign || idFilter != r.CampaignID) {
		r.MoreInMeta = true
	}
	if statusTokenRE.MatchString(entity) {
		r.Level = ruleName(ruleLevels, entity)
	}
	if !statusTokenRE.MatchString(strings.ToUpper(r.Window)) {
		r.Window = ""
	}
	return r, nil
}

// ListCampaignRules lists accountID's automated rules that are limited to campaignID, all or nothing. Any
// other rule of the account is left out: it can belong to another foundation.
func (c *Client) ListCampaignRules(ctx context.Context, accountID, campaignID string) ([]AdRule, error) {
	const op = "list meta automated rules"
	if err := ValidateAccountID(accountID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	out := []AdRule{}
	ids := map[string]bool{}
	cursors := map[string]struct{}{}
	after := ""
	for page := 0; page < ruleListMaxPages; page++ {
		path := "/" + accountID + "/adrules_library?fields=" + adRuleFields + "&limit=" + strconv.Itoa(ruleListPageSize)
		if after != "" {
			path += "&after=" + url.QueryEscape(after)
		}
		raw, err := c.getChecked(ctx, path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		p, err := decodePage(raw, path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		for i, row := range *p.Data {
			r, rerr := decodeAdRule(row)
			if rerr == nil && r.AccountID != accountID {
				rerr = errors.New("not reported under the requested ad account")
			}
			if rerr == nil && ids[r.ID] {
				rerr = errors.New("the same rule is listed twice")
			}
			if rerr != nil {
				return nil, &transportError{Method: http.MethodGet, Path: path, Err: fmt.Errorf("page %d row %d: %w", page, i, rerr)}
			}
			ids[r.ID] = true
			if r.CampaignID == campaignID && r.Status != RuleStatusDeleted {
				out = append(out, r)
			}
		}
		next, done, cerr := nextCursor(p, cursors)
		if cerr != nil {
			return nil, fmt.Errorf("%s: %w", op, cerr)
		}
		if done {
			return out, nil
		}
		after = next
	}
	return nil, fmt.Errorf("%s: more than %d pages: %w", op, ruleListMaxPages, ErrRuleListTooLarge)
}

// ValidateRuleID checks an id before it goes into a Graph path.
func ValidateRuleID(id string) error {
	if ValidateAdID(id) != nil {
		return errors.New("meta: rule id must be a Meta id: 1-32 digits without a leading zero")
	}
	return nil
}

// GetAdRule reads one rule. The caller compares its AccountID and CampaignID.
func (c *Client) GetAdRule(ctx context.Context, ruleID string) (*AdRule, error) {
	if err := ValidateRuleID(ruleID); err != nil {
		return nil, err
	}
	raw, err := c.getChecked(ctx, "/"+ruleID+"?fields="+adRuleFields)
	if err != nil {
		return nil, fmt.Errorf("read meta automated rule %s: %w", ruleID, err)
	}
	r, err := decodeAdRule(raw)
	if err != nil {
		return nil, fmt.Errorf("read meta automated rule %s: %w", ruleID, err)
	}
	if r.ID != ruleID {
		return nil, fmt.Errorf("read meta automated rule %s: the response does not describe the requested rule", ruleID)
	}
	return &r, nil
}

// PrepareRule builds the create's body for campaignID, reading the account's currency when a condition is an
// amount. Nothing is written.
func (c *Client) PrepareRule(ctx context.Context, accountID, campaignID string, spec RuleSpec) (map[string]any, error) {
	s, err := NormalizeRuleSpec(spec)
	if err != nil {
		return nil, err
	}
	if err := ValidateCampaignID(campaignID); err != nil {
		return nil, err
	}
	offset := int64(1)
	if s.HasMoney() {
		var known bool
		if offset, known, err = c.accountCurrencyOffset(ctx, accountID); err != nil {
			return nil, err
		}
		if !known {
			return nil, ErrAccountCurrencyUnresolvable
		}
	}
	return ruleCreateBody(s, campaignID, offset)
}

// accountCurrencyOffset reads the minor units in one unit of the account's currency; known is false for a
// currency this service has no scale for.
func (c *Client) accountCurrencyOffset(ctx context.Context, accountID string) (offset int64, known bool, err error) {
	if err := ValidateAccountID(accountID); err != nil {
		return 0, false, err
	}
	currency, err := c.accountCurrency(ctx, accountID)
	if err != nil {
		return 0, false, err
	}
	offset, known = currencyOffsetFor(currency)
	return offset, known, nil
}

// RuleCurrencyOffset is accountCurrencyOffset for the caller that renders a listed amount.
func (c *Client) RuleCurrencyOffset(ctx context.Context, accountID string) (int64, bool, error) {
	return c.accountCurrencyOffset(ctx, accountID)
}

// CreateRule sends a PrepareRule body ONCE and returns the rule's id. Classify an error with
// ClassifyAdSetWrite: an unclear outcome means the rule may exist.
func (c *Client) CreateRule(ctx context.Context, accountID string, body map[string]any) (string, error) {
	if err := ValidateAccountID(accountID); err != nil {
		return "", err
	}
	path := "/" + accountID + "/adrules_library"
	var answer rawBody
	if err := c.doCreate(ctx, path, body, &answer); err != nil {
		return "", err
	}
	var created struct {
		ID graphID `json:"id"`
	}
	if identityjson.Check(answer.b) != nil || json.Unmarshal(answer.b, &created) != nil || ValidateRuleID(string(created.ID)) != nil {
		return "", &transportError{Method: http.MethodPost, Path: path, Err: errors.New("the answer to the rule create held no usable rule id")}
	}
	return string(created.ID), nil
}

// UpdateRuleStatusOnce turns a rule on or off with ONE POST /{rule_id}.
func (c *Client) UpdateRuleStatusOnce(ctx context.Context, ruleID, status string) error {
	if err := ValidateRuleID(ruleID); err != nil {
		return err
	}
	if status != RuleStatusEnabled && status != RuleStatusDisabled {
		return fmt.Errorf("meta: rule status must be %s or %s", RuleStatusEnabled, RuleStatusDisabled)
	}
	return c.postConfirmedOnce(ctx, "/"+ruleID, map[string]any{"status": status})
}

// DeleteRuleOnce deletes a rule with ONE DELETE /{rule_id}.
func (c *Client) DeleteRuleOnce(ctx context.Context, ruleID string) error {
	if err := ValidateRuleID(ruleID); err != nil {
		return err
	}
	return c.confirmedOnce(ctx, http.MethodDelete, "/"+ruleID, nil)
}

// ruleCostConditionCode is Meta's documented refusal "Rules that turn off ads can't have cost conditions."
const ruleCostConditionCode = 2703

// IsRuleConditionRefusal reports Meta's definite refusal of the rule's conditions for its action.
func IsRuleConditionRefusal(err error) bool {
	var ae *APIError
	return errors.As(err, &ae) && ae.Code == ruleCostConditionCode
}
