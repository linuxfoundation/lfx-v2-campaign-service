// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package dispatch

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/domain/model"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/platform/meta"
	"github.com/linuxfoundation/lfx-v2-campaign-service/internal/service"
)

var _ service.MetaRuleManager = (*MetaDispatcher)(nil)

// metaRuleScope resolves the campaign's client and ad account by the ad set levers' ownership rules
// (metaAdSetScope), after checking the stored campaign id every rule is limited to.
func (d *MetaDispatcher) metaRuleScope(ctx context.Context, op, projectID string, platform model.Provider, campaign *model.Campaign) (*meta.Client, string, error) {
	if campaign == nil || meta.ValidateCampaignID(campaign.PlatformCampaignID) != nil {
		return nil, "", fmt.Errorf("%s: the campaign's stored platform id is not a canonical Meta campaign id: %w", op, domain.ErrStoredPlatformIDInvalid)
	}
	return d.metaAdSetScope(ctx, op, projectID, platform, campaign)
}

// ReadMetaRules implements service.MetaRuleManager: the automated rules limited to this campaign (#1209).
// GETs only.
func (d *MetaDispatcher) ReadMetaRules(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign) ([]model.MetaRule, error) {
	const op = "read meta automated rules"
	client, accountID, err := d.metaRuleScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, err
	}
	rules, err := client.ListCampaignRules(ctx, accountID, campaign.PlatformCampaignID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	offset, known := int64(0), false
	if metaRulesHoldMoney(rules) {
		if offset, known, err = client.RuleCurrencyOffset(ctx, accountID); err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
	}
	out := make([]model.MetaRule, 0, len(rules))
	for _, r := range rules {
		row := model.MetaRule{ID: r.ID, Name: r.Name, Status: r.Status, Action: r.Action, Level: r.Level, Window: r.Window,
			Schedule: r.Schedule, MoreInMeta: r.MoreInMeta, Conditions: make([]model.MetaRuleCondition, 0, len(r.Conditions))}
		for _, c := range r.Conditions {
			cond := model.MetaRuleCondition{Metric: c.Metric, Operator: c.Operator, Value: c.Value, Minor: c.Money}
			if minor, perr := strconv.ParseInt(c.Value, 10, 64); c.Money && known && perr == nil && minor >= 0 && minor <= meta.MaxExactMinorUnits {
				cond.Value, cond.Minor = formatMinorUnits(minor, offset), false
			}
			row.Conditions = append(row.Conditions, cond)
		}
		out = append(out, row)
	}
	return out, nil
}

func metaRulesHoldMoney(rules []meta.AdRule) bool {
	for _, r := range rules {
		for _, c := range r.Conditions {
			if c.Money {
				return true
			}
		}
	}
	return false
}

// CreateMetaRule implements service.MetaRuleManager: one rule that pauses this campaign, its ad sets or its
// ads (#1209). The rule, the campaign's ownership, the account's currency and the campaign's present rules
// are all checked before the one POST. A name the campaign already uses is refused, so repeating a create
// whose outcome was unclear does not add a second rule.
func (d *MetaDispatcher) CreateMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, in meta.RuleSpec) (string, error) {
	const op = "create meta automated rule"
	spec, err := meta.NormalizeRuleSpec(in)
	if err != nil {
		return "", err
	}
	client, accountID, err := d.metaRuleScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return "", err
	}
	body, err := client.PrepareRule(ctx, accountID, campaign.PlatformCampaignID, spec)
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	rules, err := client.ListCampaignRules(ctx, accountID, campaign.PlatformCampaignID)
	if err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	for _, r := range rules {
		if r.Name == spec.Name {
			return "", fmt.Errorf("%s: %w", op, domain.ErrMetaRuleNameTaken)
		}
	}
	if len(rules) >= meta.RulesPerCampaignMax {
		return "", fmt.Errorf("%s: %w", op, domain.ErrMetaRuleLimit)
	}
	id, err := client.CreateRule(ctx, accountID, body)
	if err != nil {
		return "", metaRuleWriteError(err)
	}
	return id, nil
}

// SetMetaRuleStatus implements service.MetaRuleManager: turn one of the campaign's rules on or off. Only a
// rule that pauses can be turned on here: one made in Ads Manager could raise a budget.
func (d *MetaDispatcher) SetMetaRuleStatus(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID, status string) (string, error) {
	const op = "set meta automated rule status"
	client, rule, err := d.ownMetaRule(ctx, op, projectID, platform, campaign, ruleID)
	if err != nil {
		return "", err
	}
	if rule.Status == status {
		return model.MetaRuleAlreadyInState, nil
	}
	if status == meta.RuleStatusEnabled && rule.Action != meta.RuleActionPause {
		return "", fmt.Errorf("%s: %w", op, domain.ErrMetaRuleNotPausing)
	}
	if err := client.UpdateRuleStatusOnce(ctx, ruleID, status); err != nil {
		return "", metaRuleWriteError(err)
	}
	return model.MetaRuleApplied, nil
}

// DeleteMetaRule implements service.MetaRuleManager: delete one of the campaign's rules.
func (d *MetaDispatcher) DeleteMetaRule(ctx context.Context, projectID string, platform model.Provider, campaign *model.Campaign, ruleID string) error {
	const op = "delete meta automated rule"
	client, _, err := d.ownMetaRule(ctx, op, projectID, platform, campaign, ruleID)
	if err != nil {
		return err
	}
	if err := client.DeleteRuleOnce(ctx, ruleID); err != nil {
		return metaRuleWriteError(err)
	}
	return nil
}

// ownMetaRule reads the rule and proves it is limited to this campaign in the connection's ad account and
// not already deleted.
func (d *MetaDispatcher) ownMetaRule(ctx context.Context, op, projectID string, platform model.Provider, campaign *model.Campaign, ruleID string) (*meta.Client, *meta.AdRule, error) {
	if err := meta.ValidateRuleID(ruleID); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, errors.Join(domain.ErrMetaRuleInvalid, err))
	}
	client, accountID, err := d.metaRuleScope(ctx, op, projectID, platform, campaign)
	if err != nil {
		return nil, nil, err
	}
	rule, err := client.GetAdRule(ctx, ruleID)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	if rule.CampaignID != campaign.PlatformCampaignID || rule.AccountID != accountID {
		return nil, nil, fmt.Errorf("%s: %w", op, domain.ErrMetaRuleNotOwned)
	}
	if rule.Status == meta.RuleStatusDeleted {
		return nil, nil, fmt.Errorf("%s: %w", op, domain.ErrMetaRuleDeleted)
	}
	return client, rule, nil
}

// metaRuleWriteError classifies a failed write; Meta's text stays in the cause.
func metaRuleWriteError(err error) error {
	we := model.MetaRuleWriteError{}
	switch meta.ClassifyAdSetWrite(err) {
	case meta.AdSetWriteUnconfirmed:
		we.OutcomeUnknown = true
	case meta.AdSetWriteRejected:
		we.Refused, we.Conditions = true, meta.IsRuleConditionRefusal(err)
		var ae *meta.APIError
		if errors.As(err, &ae) {
			we.Codes = ae.RefusalCodes()
		}
	}
	return model.NewMetaRuleWriteError(we, err)
}
